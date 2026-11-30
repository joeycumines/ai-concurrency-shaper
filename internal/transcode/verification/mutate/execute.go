package main

import (
	"context"
	"errors"
	"fmt"
	"os"
	"regexp"
	"slices"
	"strings"
	"sync"
	"time"
)

type status string

const (
	caught    status = "caught"
	survived  status = "survived"
	uncovered status = "uncovered" // no test calls the mutated function
	rejected  status = "rejected"  // does not compile
	timedOut  status = "timeout"   // hung or exhausted memory: not evidence of detection
	broken    status = "error"
)

type verdict struct {
	Name   string `json:"name"`
	File   string `json:"file"`
	Func   string `json:"func,omitempty"`
	Digest string `json:"digest"`
	Status status `json:"status"`
	Test   string `json:"test,omitempty"`
	Detail string `json:"detail,omitempty"`
	Key    string `json:"key"`
}

// classify decides what a finished test run says about a mutant. Only a
// reported test failure or a panic is a detection; a timeout, a build failure
// or any other exit is not.
func classify(out string, runErr error) (caughtIt bool, err error) {
	switch {
	case runErr == nil:
		return false, nil
	case strings.Contains(out, "[build failed]") || strings.Contains(out, "[setup failed]"):
		return false, fmt.Errorf("did not compile: %w", runErr)
	case strings.Contains(out, "panic: test timed out"):
		return false, errTimedOut
	case strings.Contains(out, "--- FAIL: ") || strings.Contains(out, "panic: ") || strings.Contains(out, "fatal error: "):
		return true, nil
	default:
		return false, fmt.Errorf("failed without a test failure: %w", runErr)
	}
}

var errTimedOut = errors.New("timed out before a detector could fail")

var failedTest = regexp.MustCompile(`(?m)^--- FAIL: (\w+)`)

type executor struct {
	s          *schemata
	tests      map[string][]*testRun // by package
	timeout    time.Duration
	skipSlower time.Duration

	mu      sync.Mutex
	killers map[string]map[string]bool // reach key -> tests that caught a mutant of it
}

// Batches bound how many cheap tests share one process, so a survivor of the
// cheap tests never drags the slow ones along.
const (
	batchTests = 60
	batchTime  = 3 * time.Second
)

func (e *executor) run(ctx context.Context, m *mutant) verdict {
	v := verdict{Name: m.name, File: m.file, Func: m.fn, Digest: m.digest()}
	if !m.compile {
		v.Status, v.Detail = rejected, m.reason
		return v
	}
	var tests []*testRun
	key := reachKey(m)
	for _, pkg := range m.testPkg {
		switch {
		case m.only != "":
			tests = append(tests, e.named(pkg, m.only)...)
		case m.fn == "":
			tests = append(tests, plan(everyTest(e.tests[pkg]), 0, nil)...)
		default:
			e.mu.Lock()
			tests = append(tests, plan(e.tests[pkg], e.s.reachIDs[key], e.killers[key])...)
			e.mu.Unlock()
		}
	}
	if e.skipSlower > 0 && m.only == "" {
		tests = slices.DeleteFunc(tests, func(t *testRun) bool { return t.took > e.skipSlower })
	}
	if len(tests) == 0 {
		v.Status = uncovered
		if m.only != "" {
			v.Status, v.Detail = broken, "no test named "+m.only
		}
		return v
	}
	binaries, args := e.s.binaries, []string{fmt.Sprintf("-mutant=%d", m.id)}
	if m.fn == "" {
		binaries, args = map[string]string{}, nil
		for _, pkg := range m.testPkg {
			bin, err := buildSingle(ctx, e.s.root, e.s.dir, m, pkg)
			switch {
			case ctx.Err() != nil:
				v.Status, v.Detail = broken, ctx.Err().Error()
				return v
			case err != nil && compileError.MatchString(err.Error()):
				v.Status, v.Detail = rejected, err.Error()
				return v
			case err != nil:
				v.Status, v.Detail = broken, err.Error()
				return v
			}
			defer os.Remove(bin)
			binaries[pkg] = bin
		}
	}
	return e.runBatches(ctx, m, v, tests, binaries, args)
}

func (e *executor) named(pkg, name string) []*testRun {
	for _, t := range e.tests[pkg] {
		if t.name == name {
			return []*testRun{t}
		}
	}
	return nil
}

// maxHangs bounds how many hanging tests are excluded for one mutant.
const maxHangs = 12

var runningTest = regexp.MustCompile(`(?m)^\s+(\w+)[/\w]* \(`)

// runBatches stops at the first batch that catches the mutant. A test that
// hangs is excluded and the rest of its batch runs again: a hang is not a
// detection, and it hides a detector that would have failed.
func (e *executor) runBatches(ctx context.Context, m *mutant, v verdict, tests []*testRun, binaries map[string]string, args []string) verdict {
	v.Status = survived
	hangs := 0
	for len(tests) > 0 {
		n, total := 0, time.Duration(0)
		for n < len(tests) && tests[n].pkg == tests[0].pkg && n < batchTests && (n == 0 || total+tests[n].took < batchTime) {
			total += tests[n].took
			n++
		}
		names := make([]string, n)
		for i := range names {
			names[i] = tests[i].name
		}
		pkg := tests[0].pkg
		timeout := e.timeout + 10*total
		out, err := runTests(ctx, e.s.root, pkg, binaries[pkg], names, timeout, args...)
		if ctx.Err() != nil {
			v.Status, v.Detail = broken, ctx.Err().Error()
			return v
		}
		hit, err := classify(out, err)
		switch {
		case errors.Is(err, errTimedOut):
			v.Status = timedOut
			if hangs++; hangs > maxHangs {
				return v
			}
			hung := hungTest(out, tests[:n])
			v.Detail = "hung in " + tests[hung].name
			tests = slices.Delete(slices.Clone(tests), hung, hung+1)
			continue
		case err != nil:
			v.Status, v.Detail = broken, err.Error()+"\n"+out
			return v
		case hit:
			if err := e.confirm(ctx, pkg, binaries[pkg], names, timeout, args); err != nil {
				v.Status, v.Detail = broken, err.Error()
				return v
			}
			v.Status, v.Detail = caught, ""
			v.Test = pkg + " " + names[0]
			if match := failedTest.FindStringSubmatch(out); match != nil {
				v.Test = pkg + " " + match[1]
				e.remember(m, pkg+match[1])
			}
			return v
		}
		tests = tests[n:]
	}
	return v
}

// confirm rules out that the batch failed for a reason other than the mutant:
// the same tests in the same process must pass on the unmutated code, and fail
// again on the mutant. The baseline ran each test alone, so it says nothing
// about tests that disturb each other, and a flaky test fails anywhere.
func (e *executor) confirm(ctx context.Context, pkg, bin string, names []string, timeout time.Duration, args []string) error {
	if out, err := runTests(ctx, e.s.root, pkg, e.s.binaries[pkg], names, timeout); err != nil {
		return fmt.Errorf("unmutated tests %v fail together: %w\n%s", names, err, out)
	}
	out, err := runTests(ctx, e.s.root, pkg, bin, names, timeout, args...)
	hit, err := classify(out, err)
	if err != nil {
		return fmt.Errorf("a detection did not repeat: %w", err)
	}
	if !hit {
		return fmt.Errorf("a detection by %v did not repeat", names)
	}
	return nil
}

// hungTest returns the index of the batch test the timeout report names, or
// the last one when it names none.
func hungTest(out string, batch []*testRun) int {
	_, report, _ := strings.Cut(out, "running tests:")
	for _, match := range runningTest.FindAllStringSubmatch(report, -1) {
		for i, t := range batch {
			if t.name == match[1] {
				return i
			}
		}
	}
	return len(batch) - 1
}

func (e *executor) remember(m *mutant, test string) {
	e.mu.Lock()
	defer e.mu.Unlock()
	key := reachKey(m)
	if e.killers[key] == nil {
		e.killers[key] = map[string]bool{}
	}
	e.killers[key][test] = true
}

// everyTest treats all tests as reaching a mutant that has no dispatcher.
func everyTest(tests []*testRun) []*testRun {
	all := make([]*testRun, 0, len(tests))
	for _, t := range tests {
		c := *t
		c.reached = map[int]bool{0: true}
		all = append(all, &c)
	}
	return all
}
