package main

import (
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"
)

// testRun is one top-level test of a package, run alone on unmutated code.
type testRun struct {
	pkg     string
	name    string
	took    time.Duration
	reached map[int]bool
}

// reach records which mutated functions each test calls and how long the test
// takes. A test that fails alone proves nothing about a mutant, so it is an
// error here.
func (s *schemata) reach(ctx context.Context, pkgs []string, workers int, timeout time.Duration) (map[string][]*testRun, error) {
	var runs []*testRun
	for _, pkg := range pkgs {
		names, err := listTests(ctx, s.root, pkg, s.binaries[pkg])
		if err != nil {
			return nil, err
		}
		for _, name := range names {
			runs = append(runs, &testRun{pkg: pkg, name: name})
		}
	}
	errs := make([]error, len(runs))
	parallel(workers, len(runs), func(i int) {
		errs[i] = s.trace(ctx, runs[i], filepath.Join(s.dir, fmt.Sprintf("trace%d", i)), timeout)
	})
	out := map[string][]*testRun{}
	for _, run := range runs {
		out[run.pkg] = append(out[run.pkg], run)
	}
	return out, errors.Join(errs...)
}

func (s *schemata) trace(ctx context.Context, run *testRun, file string, timeout time.Duration) error {
	start := time.Now()
	out, err := runTests(ctx, s.root, run.pkg, s.binaries[run.pkg], []string{run.name}, timeout, "-mutant-trace="+file)
	run.took, run.reached = time.Since(start), map[int]bool{}
	if err != nil {
		return fmt.Errorf("baseline %s %s fails without a mutation: %w\n%s", run.pkg, run.name, err, out)
	}
	data, err := os.ReadFile(file)
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	if err != nil {
		return err
	}
	for field := range strings.FieldsSeq(string(data)) {
		id, err := strconv.Atoi(field)
		if err != nil {
			return err
		}
		run.reached[id] = true
	}
	return os.Remove(file)
}

func listTests(ctx context.Context, root, pkg, bin string) ([]string, error) {
	cmd := exec.CommandContext(ctx, bin, "-test.list", ".")
	cmd.Dir = filepath.Join(root, filepath.FromSlash(pkg))
	out, err := cmd.Output()
	if err != nil {
		return nil, fmt.Errorf("list tests of %s: %w", pkg, err)
	}
	var names []string
	for line := range strings.Lines(string(out)) {
		line = strings.TrimSpace(line)
		for _, prefix := range []string{"Test", "Example", "Fuzz"} {
			if strings.HasPrefix(line, prefix) {
				names = append(names, line)
			}
		}
	}
	return names, nil
}

// runTests runs the named tests of a prebuilt binary in its package directory.
func runTests(ctx context.Context, root, pkg, bin string, names []string, timeout time.Duration, args ...string) (string, error) {
	// The binary's own timeout fires first and reports the hang; the context
	// bounds a process that ignores it.
	ctx, cancel := context.WithTimeout(ctx, timeout+10*time.Second)
	defer cancel()
	quoted := make([]string, len(names))
	for i, name := range names {
		quoted[i] = regexp.QuoteMeta(name)
	}
	args = append([]string{
		"-test.run", "^(" + strings.Join(quoted, "|") + ")$",
		"-test.failfast", "-test.timeout", timeout.String(),
	}, args...)
	cmd := exec.CommandContext(ctx, bin, args...)
	cmd.Dir = filepath.Join(root, filepath.FromSlash(pkg))
	cmd.WaitDelay = 5 * time.Second
	var out limitedBuffer
	cmd.Stdout, cmd.Stderr = &out, &out
	if err := cmd.Start(); err != nil {
		return "", err
	}
	stop := watchMemory(cmd.Process, &out)
	err := cmd.Wait()
	stop()
	if ctx.Err() != nil {
		err = errors.Join(err, ctx.Err())
		out.note("panic: test timed out\n")
	}
	return out.String(), err
}

const maxTestRSS = 4 << 30

// watchMemory kills a mutant that allocates without bound.
func watchMemory(p *os.Process, out *limitedBuffer) (stop func()) {
	done := make(chan struct{})
	var wg sync.WaitGroup
	wg.Go(func() {
		ticker := time.NewTicker(time.Second)
		defer ticker.Stop()
		for {
			select {
			case <-done:
				return
			case <-ticker.C:
			}
			rss, err := exec.Command("ps", "-o", "rss=", "-p", strconv.Itoa(p.Pid)).Output()
			if err != nil {
				continue
			}
			kib, err := strconv.Atoi(strings.TrimSpace(string(rss)))
			if err == nil && kib > maxTestRSS>>10 {
				out.note("panic: test timed out: memory limit exceeded\n")
				_ = p.Kill()
				return
			}
		}
	})
	return func() {
		close(done)
		wg.Wait()
	}
}

// limitedBuffer keeps the head and the tail of a test's output: a panic is
// named early and a failed test after whatever it logged.
type limitedBuffer struct {
	mu         sync.Mutex
	head, tail []byte
}

const maxOutput = 128 << 10

func (b *limitedBuffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	n := min(maxOutput-len(b.head), len(p))
	b.head = append(b.head, p[:n]...)
	b.tail = append(b.tail, p[n:]...)
	if len(b.tail) > 2*maxOutput {
		b.tail = append([]byte(nil), b.tail[len(b.tail)-maxOutput:]...)
	}
	return len(p), nil
}

// note records a harness observation.
func (b *limitedBuffer) note(s string) {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.tail = append(b.tail, s...)
}

func (b *limitedBuffer) String() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return string(b.head) + string(b.tail)
}

// parallel calls fn for every index with bounded concurrency.
func parallel(workers, n int, fn func(int)) {
	jobs := make(chan int)
	var wg sync.WaitGroup
	for range min(workers, n) {
		wg.Go(func() {
			for i := range jobs {
				fn(i)
			}
		})
	}
	for i := range n {
		jobs <- i
	}
	close(jobs)
	wg.Wait()
}

// plan orders the tests that can observe a mutant: cheapest first, with those
// that already caught a mutant of the same function in front.
func plan(tests []*testRun, reachID int, killers map[string]bool) []*testRun {
	rank := func(t *testRun) int {
		if killers[t.pkg+t.name] {
			return 0
		}
		return 1
	}
	var out []*testRun
	for _, t := range tests {
		if t.reached[reachID] {
			out = append(out, t)
		}
	}
	slices.SortStableFunc(out, func(a, b *testRun) int {
		if ra, rb := rank(a), rank(b); ra != rb {
			return ra - rb
		}
		return int(a.took - b.took)
	})
	return out
}
