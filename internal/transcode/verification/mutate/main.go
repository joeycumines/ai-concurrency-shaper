// Command mutate runs mutation analysis over the production converters.
//
//	mutate [-root dir] -table mutations.json [flags]
//	mutate [-root dir] -generate internal/transcode[,...] [flags]
//
// Every mutant of a package is compiled into one test binary behind a
// dispatcher and selected at run time, and each mutant is tried only against
// the tests that call the function it changes, cheapest first. A mutant counts
// as caught only when a test fails or panics after the unmutated tests passed.
//
// Any survivor, uncovered mutant, timeout or harness error fails the run unless
// -accepted names it with a written argument.
package main

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"os/signal"
	"path/filepath"
	"regexp"
	"runtime"
	"slices"
	"strings"
	"sync"
	"syscall"
	"time"
)

func main() {
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	os.Exit(run(ctx, os.Args[1:], os.Stdout, os.Stderr))
}

type options struct {
	root     string
	table    string
	generate string
	changed  string
	filter   string
	results  string
	accepted string
	workers    int
	timeout    time.Duration
	skipSlower time.Duration
	list       bool
	verbose    bool
}

func run(ctx context.Context, args []string, stdout, stderr io.Writer) int {
	var o options
	flags := flag.NewFlagSet("mutate", flag.ContinueOnError)
	flags.SetOutput(stderr)
	flags.StringVar(&o.root, "root", ".", "repository root")
	flags.StringVar(&o.table, "table", "", "hand-written mutation table")
	flags.StringVar(&o.generate, "generate", "", "comma-separated packages to generate mutants for")
	flags.StringVar(&o.changed, "changed", "", "only mutate declarations that differ from this git revision")
	flags.StringVar(&o.filter, "filter", "", "only mutants whose \"file name\" matches this regexp")
	flags.StringVar(&o.results, "results", "", "append-only verdict file; finished verdicts are not rerun")
	flags.StringVar(&o.accepted, "accepted", "", "survivors with a written equivalence argument")
	flags.IntVar(&o.workers, "workers", runtime.GOMAXPROCS(0), "concurrent test processes")
	flags.DurationVar(&o.timeout, "timeout", 10*time.Second, "per-process test timeout, before adding ten times its baseline")
	flags.DurationVar(&o.skipSlower, "skip-slower", 0, "skip covering tests whose baseline duration exceeds this bound (0 disables)")
	flags.BoolVar(&o.list, "list", false, "list the mutants without running them")
	flags.BoolVar(&o.verbose, "v", false, "print every verdict")
	if err := flags.Parse(args); err != nil {
		return 2
	}
	if flags.NArg() != 0 || (o.table == "") == (o.generate == "") || o.workers < 1 {
		fmt.Fprintln(stderr, "usage: mutate [-root dir] (-table file | -generate packages) [flags]")
		return 2
	}
	ok, err := analyse(ctx, o, stdout)
	if err != nil {
		fmt.Fprintf(stderr, "mutate: %v\n", err)
		return 2
	}
	if !ok {
		return 1
	}
	return 0
}

func analyse(ctx context.Context, o options, stdout io.Writer) (bool, error) {
	root, err := filepath.Abs(o.root)
	if err != nil {
		return false, err
	}
	// The compiler reports resolved paths.
	if root, err = filepath.EvalSymlinks(root); err != nil {
		return false, err
	}
	mutants, err := collect(ctx, root, o)
	if err != nil {
		return false, err
	}
	if len(mutants) == 0 {
		fmt.Fprintln(stdout, "no mutants selected")
		return o.changed != "", nil
	}
	if o.list {
		for _, m := range mutants {
			fmt.Fprintf(stdout, "%s %s %s\n", m.file, m.fn, m.name)
		}
		return true, nil
	}
	accepted, err := loadAccepted(o.accepted)
	if err != nil {
		return false, err
	}
	store, err := openResults(o.results)
	if err != nil {
		return false, err
	}

	var testPkgs []string
	for _, m := range mutants {
		testPkgs = append(testPkgs, m.testPkg...)
	}
	slices.Sort(testPkgs)
	testPkgs = slices.Compact(testPkgs)
	environment, err := environmentDigest(ctx, root)
	if err != nil {
		return false, err
	}
	digests := map[string]string{"": environment}
	for _, pkg := range testPkgs {
		if digests[pkg], err = sourcesDigest(ctx, root, pkg); err != nil {
			return false, err
		}
	}
	verdicts := make([]verdict, 0, len(mutants))
	var pending []*mutant
	for _, m := range mutants {
		if v, ok := store.lookup(resultKey(m, digests, o.skipSlower)); ok {
			v.Name = m.name
			verdicts = append(verdicts, v)
			continue
		}
		pending = append(pending, m)
	}
	fmt.Fprintf(stdout, "%d mutants, %d already decided\n", len(mutants), len(verdicts))
	if len(pending) > 0 {
		decided, err := decide(ctx, o, root, pending, digests, store, stdout)
		if err != nil {
			return false, err
		}
		verdicts = append(verdicts, decided...)
	}
	return report(verdicts, accepted, o.verbose, stdout), nil
}

func collect(ctx context.Context, root string, o options) ([]*mutant, error) {
	var mutants []*mutant
	if o.table != "" {
		table, err := loadTable(o.table)
		if err != nil {
			return nil, err
		}
		if mutants, err = tableMutants(root, table); err != nil {
			return nil, err
		}
	} else {
		var err error
		if mutants, err = generateMutants(root, strings.Split(o.generate, ",")); err != nil {
			return nil, err
		}
	}
	if o.filter != "" {
		re, err := regexp.Compile(o.filter)
		if err != nil {
			return nil, fmt.Errorf("-filter: %w", err)
		}
		mutants = slices.DeleteFunc(mutants, func(m *mutant) bool { return !re.MatchString(m.file + " " + m.name) })
		if len(mutants) == 0 {
			return nil, fmt.Errorf("-filter %q matches no mutants", o.filter)
		}
	}
	if o.changed != "" {
		var err error
		if mutants, err = changedMutants(ctx, root, o.changed, mutants); err != nil {
			return nil, err
		}
	}
	for i, m := range mutants {
		m.id = i + 1
	}
	return mutants, nil
}

func resultKey(m *mutant, digests map[string]string, skipSlower time.Duration) string {
	h := sha256.New()
	io.WriteString(h, m.digest()+" "+m.only+" "+digests[""])
	if skipSlower > 0 {
		io.WriteString(h, " skip="+skipSlower.String())
	}
	for _, pkg := range m.testPkg {
		io.WriteString(h, " "+pkg+" "+digests[pkg])
	}
	return hex.EncodeToString(h.Sum(nil))
}

func decide(ctx context.Context, o options, root string, pending []*mutant, digests map[string]string, store *results, stdout io.Writer) ([]verdict, error) {
	dir, err := os.MkdirTemp("", "mutate-")
	if err != nil {
		return nil, err
	}
	defer os.RemoveAll(dir)
	if dir, err = filepath.EvalSymlinks(dir); err != nil {
		return nil, err
	}
	var testPkgs []string
	for _, m := range pending {
		testPkgs = append(testPkgs, m.testPkg...)
	}
	slices.Sort(testPkgs)
	testPkgs = slices.Compact(testPkgs)

	start := time.Now()
	s, err := buildSchemata(ctx, root, dir, pending, testPkgs)
	if err != nil {
		return nil, err
	}
	for _, r := range s.rejected {
		r.m.reason = r.reason
	}
	fmt.Fprintf(stdout, "compiled %d packages in %s, %d mutants do not compile\n", len(testPkgs), time.Since(start).Round(time.Second), len(s.rejected))
	tests, err := s.reach(ctx, testPkgs, o.workers, 5*time.Minute)
	if err != nil {
		return nil, err
	}
	fmt.Fprintf(stdout, "traced the baseline in %s\n", time.Since(start).Round(time.Second))

	e := &executor{s: s, tests: tests, timeout: o.timeout, skipSlower: o.skipSlower, killers: map[string]map[string]bool{}}
	out := make([]verdict, len(pending))
	var mu sync.Mutex
	var recordErr error
	done := 0
	parallel(o.workers, len(pending), func(i int) {
		if ctx.Err() != nil {
			return
		}
		v := e.run(ctx, pending[i])
		v.Key = resultKey(pending[i], digests, o.skipSlower)
		out[i] = v
		err := store.record(v)
		mu.Lock()
		defer mu.Unlock()
		recordErr = errors.Join(recordErr, err)
		if done++; done%500 == 0 {
			fmt.Fprintf(stdout, "%d/%d after %s\n", done, len(pending), time.Since(start).Round(time.Second))
		}
	})
	return out, errors.Join(ctx.Err(), recordErr)
}

// acceptance is a survivor somebody argued cannot change behaviour.
type acceptance struct {
	Digest   string `json:"digest"`
	Name     string `json:"name"`
	Argument string `json:"argument"`
}

func loadAccepted(name string) (map[string]acceptance, error) {
	out := map[string]acceptance{}
	if name == "" {
		return out, nil
	}
	data, err := os.ReadFile(name)
	if err != nil {
		return nil, err
	}
	var list []acceptance
	if err := json.Unmarshal(data, &list); err != nil {
		return nil, fmt.Errorf("%s: %w", name, err)
	}
	for _, a := range list {
		if a.Digest == "" || strings.TrimSpace(a.Argument) == "" {
			return nil, fmt.Errorf("%s: %q has no digest or no argument", name, a.Name)
		}
		out[a.Digest] = a
	}
	return out, nil
}

func report(verdicts []verdict, accepted map[string]acceptance, verbose bool, stdout io.Writer) bool {
	slices.SortFunc(verdicts, func(a, b verdict) int {
		return strings.Compare(a.File+"\x00"+a.Func+"\x00"+a.Name, b.File+"\x00"+b.Func+"\x00"+b.Name)
	})
	counts := map[status]int{}
	argued := 0
	ok := true
	for _, v := range verdicts {
		counts[v.Status]++
		if v.Status == caught {
			if verbose {
				fmt.Fprintf(stdout, "caught %s %s by %s\n", v.File, v.Name, v.Test)
			}
			continue
		}
		if _, argues := accepted[v.Digest]; argues && v.Status != broken {
			argued++
			continue
		}
		// A generated mutant that does not compile is no mutant. A hand-written
		// one is a mistake in the table.
		if v.Status == rejected && strings.HasPrefix(v.Name, generatedPrefix) {
			continue
		}
		ok = false
		fmt.Fprintf(stdout, "%s %s %s %s [%s] %s\n", v.Status, v.File, v.Func, v.Name, v.Digest[:12], v.Detail)
	}
	fmt.Fprintf(stdout, "mutants=%d caught=%d survived=%d uncovered=%d timeout=%d rejected=%d error=%d accepted=%d\n",
		len(verdicts), counts[caught], counts[survived], counts[uncovered], counts[timedOut], counts[rejected], counts[broken], argued)
	return ok
}
