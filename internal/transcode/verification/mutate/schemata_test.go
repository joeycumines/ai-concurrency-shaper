package main

import (
	"bytes"
	"context"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"
)

// writeModule creates a module whose package p holds the given files.
func writeModule(t *testing.T, files map[string]string) string {
	t.Helper()
	root := t.TempDir()
	files["go.mod"] = "module example.test/m\n\ngo 1.26\n"
	for name, content := range files {
		file := filepath.Join(root, name)
		if err := os.MkdirAll(filepath.Dir(file), 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(file, []byte(content), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	return root
}

const tricky = `package p

import "errors"

type box[T any] struct{ v []T }

func (b *box[T]) add(_ int, vs ...T) int {
	b.v = append(b.v, vs...)
	return len(b.v)
}

func (box[T]) name() string { return "box" }

func pick[T any, U any](t T, _ U) (T, error) { return t, nil }

func named(fail bool) (n int, err error) {
	defer func() {
		if err != nil {
			n = -1
		}
	}()
	n, err = 1, nil
	if fail {
		n, err = 2, errors.New("x")
	}
	return
}

func labelled(in []int) (sum int) {
outer:
	for _, v := range in {
		for range 2 {
			if v < 0 {
				continue outer
			}
			sum += v
		}
	}
	return sum
}

func fact(n int) int {
	if n <= 1 {
		return 1
	}
	return n * fact(n-1)
}

func guarded() (msg string) {
	defer rescue(&msg)
	panic("boom")
}

func rescue(msg *string) {
	if v := recover(); v != nil {
		*msg = v.(string)
	}
}

var table = map[string]int{"a": 1}

var paired = [...]int{1, 2}

var initial = fact(4)

func unreached() int { return 1 }

func noResult(p *int) { *p = 7 }
`

const trickyTests = `package p

import "testing"

func TestBox(t *testing.T) {
	t.Parallel()
	var b box[int]
	if b.add(0, 1, 2) != 2 || b.name() != "box" {
		t.Fatal(b)
	}
}

func TestPick(t *testing.T) {
	t.Parallel()
	if v, err := pick("a", 1); v != "a" || err != nil {
		t.Fatal(v, err)
	}
}

func TestNamed(t *testing.T) {
	t.Parallel()
	if n, err := named(true); n != -1 || err == nil {
		t.Fatal(n, err)
	}
	if n, err := named(false); n != 1 || err != nil {
		t.Fatal(n, err)
	}
}

func TestLabelled(t *testing.T) {
	t.Parallel()
	if got := labelled([]int{1, -1, 2}); got != 6 {
		t.Fatal(got)
	}
}

func TestInit(t *testing.T) {
	t.Parallel()
	if initial != 24 {
		t.Fatal(initial)
	}
}

func TestGuarded(t *testing.T) {
	t.Parallel()
	if guarded() != "boom" {
		t.Fatal()
	}
}

func TestTable(t *testing.T) {
	t.Parallel()
	if table["a"] != 1 || paired[1] != 2 {
		t.Fatal()
	}
}

func TestNoResult(t *testing.T) {
	t.Parallel()
	var v int
	noResult(&v)
	if v != 7 {
		t.Fatal(v)
	}
}
`

func analyseTable(t *testing.T, root, table string, extra ...string) (string, int) {
	t.Helper()
	name := filepath.Join(root, "table.json")
	if err := os.WriteFile(name, []byte(table), 0o600); err != nil {
		t.Fatal(err)
	}
	var out bytes.Buffer
	code := run(t.Context(), append([]string{"-root", root, "-table", name, "-v"}, extra...), &out, &out)
	return out.String(), code
}

func TestMutantsOfEveryFunctionShapeAreCaught(t *testing.T) {
	t.Parallel()
	root := writeModule(t, map[string]string{"p/p.go": tricky, "p/p_test.go": trickyTests})
	out, code := analyseTable(t, root, `[
		{"name":"variadic","pkg":"p","file":"p.go","scope":"box.add","from":"return len(b.v)","to":"return 0"},
		{"name":"unnamed receiver","pkg":"p","file":"p.go","scope":"box.name","from":"\"box\"","to":"\"tin\""},
		{"name":"generic","pkg":"p","file":"p.go","scope":"pick","from":"return t, nil","to":"var zero T; return zero, nil"},
		{"name":"named result","pkg":"p","file":"p.go","scope":"named","from":"n = -1","to":"n = -2"},
		{"name":"label","pkg":"p","file":"p.go","scope":"labelled","from":"v < 0","to":"v > 1"},
		{"name":"recursion during initialization","pkg":"p","file":"p.go","scope":"fact","from":"n * fact","to":"n + fact"},
		{"name":"recover","pkg":"p","file":"p.go","scope":"rescue","from":"*msg = v.(string)","to":"*msg = \"\""},
		{"name":"array of inferred length","pkg":"p","file":"p.go","scope":"paired","from":"2","to":"3"},
		{"name":"outside functions","pkg":"p","file":"p.go","scope":"table","from":"\"a\": 1","to":"\"a\": 2"},
		{"name":"no result","pkg":"p","file":"p.go","scope":"noResult","from":"= 7","to":"= 8"}
	]`)
	if code != 0 || !strings.Contains(out, "mutants=10 caught=10 ") {
		t.Fatalf("exit %d\n%s", code, out)
	}
	for _, want := range []string{"variadic by p TestBox", "named result by p TestNamed", "recover by p TestGuarded", "initialization by p TestInit"} {
		if !strings.Contains(out, want) {
			t.Errorf("no %q in\n%s", want, out)
		}
	}
}

func TestUnmutatedSchemataBehaveLikeTheSource(t *testing.T) {
	t.Parallel()
	// The mutants are equivalent, so any catch would be the rewrite's fault.
	root := writeModule(t, map[string]string{"p/p.go": tricky, "p/p_test.go": trickyTests})
	out, code := analyseTable(t, root, `[
		{"name":"a","pkg":"p","file":"p.go","scope":"named","from":"n = -1","to":"n = -1 + 0"},
		{"name":"b","pkg":"p","file":"p.go","scope":"labelled","from":"return sum","to":"return sum + 0"},
		{"name":"c","pkg":"p","file":"p.go","scope":"rescue","from":"*msg = v.(string)","to":"*msg = v.(string) + \"\""}
	]`)
	if code != 1 || !strings.Contains(out, "survived=3 ") {
		t.Fatalf("exit %d\n%s", code, out)
	}
}

func TestFailuresThatAreNotDetectionsFailTheRun(t *testing.T) {
	t.Parallel()
	root := writeModule(t, map[string]string{
		"p/p.go":      "package p\n\nfunc a() int { return 1 }\n\nfunc b() int { return 2 }\n\nfunc c(n int) int {\n\tfor n > 0 {\n\t\tn--\n\t}\n\treturn n\n}\n",
		"p/p_test.go": "package p\n\nimport \"testing\"\n\nfunc TestAC(t *testing.T) {\n\tif a() == 3 || c(2) != 0 {\n\t\tt.Fatal()\n\t}\n}\n",
	})
	out, code := analyseTable(t, root, `[
		{"name":"survivor","pkg":"p","file":"p.go","scope":"a","from":"1","to":"2"},
		{"name":"unreached","pkg":"p","file":"p.go","scope":"b","from":"2","to":"3"},
		{"name":"uncompilable","pkg":"p","file":"p.go","scope":"a","from":"return 1","to":"return nope"},
		{"name":"hang","pkg":"p","file":"p.go","scope":"c","from":"n--","to":"n += 0"}
	]`, "-timeout", "1s")
	if code != 1 {
		t.Fatalf("exit %d\n%s", code, out)
	}
	for _, want := range []string{"survived=1", "uncovered=1", "rejected=1", "timeout=1"} {
		if !strings.Contains(out, want) {
			t.Errorf("no %q in\n%s", want, out)
		}
	}
}

func TestHangDoesNotHideADetector(t *testing.T) {
	t.Parallel()
	root := writeModule(t, map[string]string{
		"p/p.go":      "package p\n\nfunc c(n int) int {\n\tfor n > 0 {\n\t\tn--\n\t}\n\treturn n\n}\n",
		"p/p_test.go": "package p\n\nimport \"testing\"\n\nfunc TestHangs(t *testing.T) {\n\tt.Run(\"sub\", func(t *testing.T) { c(2) })\n}\n\nfunc TestHangsToo(t *testing.T) { c(3) }\n\nfunc TestNegative(t *testing.T) {\n\tif c(-1) != -1 {\n\t\tt.Fatal()\n\t}\n}\n",
	})
	out, code := analyseTable(t, root, `[{"name":"x","pkg":"p","file":"p.go","scope":"c","from":"for n > 0 {\n\t\tn--\n\t}","to":"for n > 0 {\n\t}\n\tn--"}]`, "-timeout", "1s")
	if code != 0 || !strings.Contains(out, "by p TestNegative") {
		t.Fatalf("exit %d\n%s", code, out)
	}
}

func TestBaselineFailureIsAnError(t *testing.T) {
	t.Parallel()
	root := writeModule(t, map[string]string{
		"p/p.go":      "package p\n\nfunc a() int { return 1 }\n",
		"p/p_test.go": "package p\n\nimport \"testing\"\n\nfunc TestA(t *testing.T) {\n\tif a() != 5 {\n\t\tt.Fatal()\n\t}\n}\n",
	})
	out, code := analyseTable(t, root, `[{"name":"x","pkg":"p","file":"p.go","scope":"a","from":"1","to":"2"}]`)
	if code != 2 || !strings.Contains(out, "fails without a mutation") {
		t.Fatalf("exit %d\n%s", code, out)
	}
}

func TestFinishedVerdictsAreReusedUntilASourceChanges(t *testing.T) {
	t.Parallel()
	files := map[string]string{
		"p/p.go":      "package p\n\nfunc a() int { return 1 }\n",
		"p/p_test.go": "package p\n\nimport \"testing\"\n\nfunc TestA(t *testing.T) {\n\tif a() != 1 {\n\t\tt.Fatal()\n\t}\n}\n",
	}
	root := writeModule(t, files)
	table := `[{"name":"x","pkg":"p","file":"p.go","scope":"a","from":"1","to":"2"}]`
	store := filepath.Join(root, "results.jsonl")
	if out, code := analyseTable(t, root, table, "-results", store); code != 0 || !strings.Contains(out, " 0 already decided") {
		t.Fatalf("exit %d\n%s", code, out)
	}
	// A killed run leaves a partial line behind.
	f, err := os.OpenFile(store, os.O_APPEND|os.O_WRONLY, 0)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := f.WriteString(`{"name":"y","sta`); err != nil {
		t.Fatal(err)
	}
	if err := f.Close(); err != nil {
		t.Fatal(err)
	}
	if out, code := analyseTable(t, root, table, "-results", store); code != 0 || !strings.Contains(out, " 1 already decided") {
		t.Fatalf("exit %d\n%s", code, out)
	}
	test := filepath.Join(root, "p/p_test.go")
	if err := os.WriteFile(test, []byte(strings.Replace(files["p/p_test.go"], "a() != 1", "a() > 5", 1)), 0o600); err != nil {
		t.Fatal(err)
	}
	if out, code := analyseTable(t, root, table, "-results", store); code != 1 || !strings.Contains(out, "survived=1") {
		t.Fatalf("a weakened test kept its old verdict: exit %d\n%s", code, out)
	}
}

func TestAcceptedSurvivorNeedsAnArgumentAndItsExactBody(t *testing.T) {
	t.Parallel()
	root := writeModule(t, map[string]string{
		"p/p.go":      "package p\n\nfunc a() int { return 1 }\n",
		"p/p_test.go": "package p\n\nimport \"testing\"\n\nfunc TestA(t *testing.T) { a() }\n",
	})
	table := `[{"name":"x","pkg":"p","file":"p.go","scope":"a","from":"1","to":"2"}]`
	src, err := os.ReadFile(filepath.Join(root, "p/p.go"))
	if err != nil {
		t.Fatal(err)
	}
	m := mutant{file: "p/p.go", mutated: bytes.Replace(src, []byte("1"), []byte("2"), 1)}
	if err := m.locate(src); err != nil {
		t.Fatal(err)
	}
	write := func(content string) string {
		name := filepath.Join(root, "accepted.json")
		if err := os.WriteFile(name, []byte(content), 0o600); err != nil {
			t.Fatal(err)
		}
		return name
	}
	if out, code := analyseTable(t, root, table, "-accepted", write(`[{"digest":"`+m.digest()+`","name":"x","argument":"unused"}]`)); code != 0 || !strings.Contains(out, "accepted=1") {
		t.Fatalf("exit %d\n%s", code, out)
	}
	if out, code := analyseTable(t, root, table, "-accepted", write(`[{"digest":"00","name":"x","argument":"unused"}]`)); code != 1 {
		t.Fatalf("exit %d\n%s", code, out)
	}
	if out, code := analyseTable(t, root, table, "-accepted", write(`[{"digest":"`+m.digest()+`","name":"x","argument":" "}]`)); code != 2 {
		t.Fatalf("exit %d\n%s", code, out)
	}
}

func TestTableRejectsAmbiguousDuplicateAndNoOpTargets(t *testing.T) {
	t.Parallel()
	root := writeModule(t, map[string]string{
		"p/p.go": "package p\n\nfunc a(x *int) bool { return x == nil }\n\nfunc b(x *int) bool { return x == nil }\n",
	})
	for name, table := range map[string]string{
		"ambiguous":   `[{"name":"x","pkg":"p","file":"p.go","from":"x == nil","to":"true"}]`,
		"absent":      `[{"name":"x","pkg":"p","file":"p.go","scope":"a","from":"y","to":"z"}]`,
		"unknown":     `[{"name":"x","pkg":"p","file":"p.go","scope":"c","from":"x == nil","to":"true"}]`,
		"no-op":       `[{"name":"x","pkg":"p","file":"p.go","scope":"a","from":"x == nil","to":"x == nil"}]`,
		"duplicate":   `[{"name":"x","pkg":"p","file":"p.go","scope":"a","from":"x == nil","to":"true"},{"name":"y","pkg":"p","file":"p.go","scope":"a","from":"x == nil","to":"true"}]`,
		"unknown key": `[{"name":"x","pkg":"p","file":"p.go","scope":"a","from":"x == nil","to":"true","detektor":"T"}]`,
	} {
		if out, code := analyseTable(t, root, table); code != 2 {
			t.Errorf("%s: exit %d\n%s", name, code, out)
		}
	}
}

func TestGeneratedMutantsAreParsableDistinctAndLocated(t *testing.T) {
	t.Parallel()
	src := []byte(`package p

import "fmt"

func f(report *r, in []string) (out []string, err error) {
	if err := report.Lose("x", "path"); err != nil {
		return nil, err
	}
	for i, s := range in {
		if s == "" || i > 3 && len(in) < 9 {
			continue
		}
		out = append(out, s)
		out = append(out, "b")
	}
	switch len(out) {
	case 1, 2:
		return out, fmt.Errorf("wording %s", "only")
	}
	v := t{A: 1, B: true}
	use(v, fmt.Sprintf("call_%d", len(in)))
	if v.B {
		return nil, &PayloadError{Code: "rate_limit", Message: "wording"}
	}
	return out, nil
}
`)
	mutants, err := generateFile("p/p.go", src)
	if err != nil {
		t.Fatal(err)
	}
	ops := map[string]bool{}
	for _, m := range mutants {
		if _, err := parseFile(m.mutated); err != nil {
			t.Errorf("%s: %v\n%s", m.name, err, m.mutated)
		}
		if _, err := parseFile([]byte("package p\n" + strings.Replace(string(m.decl), copyName, "x", 1))); err != nil {
			t.Errorf("%s copy: %v\n%s", m.name, err, m.decl)
		}
		if bytes.Contains(m.mutated, []byte("mutated_wording")) {
			t.Errorf("%s mutates the wording of an error", m.name)
		}
		_, op, _ := strings.Cut(m.name, "f:")
		op, _, _ = strings.Cut(op, "#")
		ops[op] = true
	}
	for _, want := range []string{"drop", "if-negate", "if-false", "op", "operand", "swap", "case", "field", "string", "bool", "return-nil"} {
		if !ops[want] {
			t.Errorf("no %s mutant in %v", want, ops)
		}
	}
	for _, want := range []string{`"mutated_call_%d"`, `"mutated_rate_limit"`} {
		if !slices.ContainsFunc(mutants, func(m *mutant) bool { return bytes.Contains(m.mutated, []byte(want)) }) {
			t.Errorf("no mutant %s", want)
		}
	}
	names := map[string]bool{}
	for _, m := range mutants {
		if names[m.name] {
			t.Errorf("duplicate name %s", m.name)
		}
		names[m.name] = true
	}
}

func TestChangedSelectsOnlyFunctionsThatDiffer(t *testing.T) {
	t.Parallel()
	root := writeModule(t, map[string]string{"p/p.go": "package p\n\nfunc a() bool { return true }\n\nfunc b() int { return 2 }\n"})
	for _, args := range [][]string{{"init", "-q"}, {"add", "."}, {"-c", "user.name=t", "-c", "user.email=t@example.test", "commit", "-qm", "x"}} {
		if out, err := output(t.Context(), root, "git", args...); err != nil {
			t.Fatalf("git %v: %v\n%s", args, err, out)
		}
	}
	// a moves to another file without changing.
	for name, content := range map[string]string{
		"p/p.go": "package p\n\nfunc b() int { return 5 }\n\nfunc isNew() bool { return true }\n",
		"p/q.go": "package p\n\nfunc a() bool { return true }\n",
	} {
		if err := os.WriteFile(filepath.Join(root, name), []byte(content), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	var out bytes.Buffer
	if code := run(t.Context(), []string{"-root", root, "-generate", "p", "-changed", "HEAD", "-list"}, &out, &out); code != 0 {
		t.Fatalf("exit %d\n%s", code, out.String())
	}
	if s := out.String(); strings.Contains(s, " a ") || !strings.Contains(s, "p.go isNew ") {
		t.Fatalf("unchanged function selected, or a new one missed:\n%s", s)
	}
}

func TestClassify(t *testing.T) {
	t.Parallel()
	exit := io.ErrUnexpectedEOF
	for _, tc := range []struct {
		name    string
		out     string
		runErr  error
		caught  bool
		wantErr bool
	}{
		{name: "pass", out: "ok"},
		{name: "test failure", out: "--- FAIL: TestX (0.00s)\nFAIL", runErr: exit, caught: true},
		{name: "panic", out: "panic: boom", runErr: exit, caught: true},
		{name: "failure text that resembles a compile error", out: "--- FAIL: TestX\n too many items", runErr: exit, caught: true},
		{name: "build failure", out: "x.go:1:1: undefined: y\nFAIL\tp [build failed]", runErr: exit, wantErr: true},
		{name: "timeout", out: "panic: test timed out after 10m0s", runErr: exit, wantErr: true},
		{name: "unexplained exit", out: "no space left on device", runErr: exit, wantErr: true},
	} {
		hit, err := classify(tc.out, tc.runErr)
		if hit != tc.caught || (err != nil) != tc.wantErr {
			t.Errorf("%s: caught=%v err=%v, want caught=%v err=%v", tc.name, hit, err, tc.caught, tc.wantErr)
		}
	}
}

func TestPlanPutsKnownKillersThenCheapTestsFirst(t *testing.T) {
	t.Parallel()
	tests := []*testRun{
		{pkg: "p", name: "slow", took: time.Second, reached: map[int]bool{1: true}},
		{pkg: "p", name: "other", took: 1, reached: map[int]bool{2: true}},
		{pkg: "p", name: "fast", took: time.Millisecond, reached: map[int]bool{1: true}},
		{pkg: "p", name: "killer", took: time.Minute, reached: map[int]bool{1: true}},
	}
	var got []string
	for _, r := range plan(tests, 1, map[string]bool{"pkiller": true}) {
		got = append(got, r.name)
	}
	if want := []string{"killer", "fast", "slow"}; !slices.Equal(got, want) {
		t.Fatalf("got %v, want %v", got, want)
	}
}

func TestFailureAfterNoisyOutputIsSeen(t *testing.T) {
	t.Parallel()
	var b limitedBuffer
	line := strings.Repeat("log ", 256) + "\n"
	for range 2048 {
		if _, err := b.Write([]byte(line)); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := b.Write([]byte("--- FAIL: TestX (0.00s)\n")); err != nil {
		t.Fatal(err)
	}
	if hit, err := classify(b.String(), io.ErrUnexpectedEOF); !hit || err != nil {
		t.Fatalf("caught=%v err=%v", hit, err)
	}
	if n := len(b.String()); n > 4*maxOutput {
		t.Fatalf("kept %d bytes", n)
	}
}

func TestOrderDependentAndFlakyFailuresAreNotDetections(t *testing.T) {
	t.Parallel()
	root := writeModule(t, map[string]string{
		"p/p.go": "package p\n\nfunc a() int { return 1 }\n",
		"p/p_test.go": "package p\n\nimport \"testing\"\n\nvar dirty bool\n\n" +
			"func TestA(t *testing.T) {\n\ta()\n\tdirty = true\n}\n\n" +
			"func TestC(t *testing.T) {\n\ta()\n\tif dirty {\n\t\tt.Fatal()\n\t}\n}\n",
	})
	out, code := analyseTable(t, root, `[{"name":"equivalent","pkg":"p","file":"p.go","scope":"a","from":"1","to":"1 + 0"}]`)
	if code != 1 || !strings.Contains(out, "caught=0 ") || !strings.Contains(out, "fail together") {
		t.Fatalf("exit %d\n%s", code, out)
	}
}

func TestOnlyTheNamedDetectorCounts(t *testing.T) {
	t.Parallel()
	root := writeModule(t, map[string]string{
		"p/p.go":      "package p\n\nfunc a() int { return 1 }\n",
		"p/p_test.go": "package p\n\nimport \"testing\"\n\nfunc TestA(t *testing.T) { a() }\n\nfunc TestB(t *testing.T) {\n\tif a() != 1 {\n\t\tt.Fatal()\n\t}\n}\n",
	})
	for detector, want := range map[string]string{"TestA": "survived=1", "TestB": "caught=1", "TestNone": "no test named TestNone"} {
		out, code := analyseTable(t, root, `[{"name":"x","pkg":"p","file":"p.go","scope":"a","from":"1","to":"2","detector":"`+detector+`"}]`)
		if (code == 0) != (detector == "TestB") || !strings.Contains(out, want) {
			t.Errorf("%s: exit %d\n%s", detector, code, out)
		}
	}
}

func TestOnlyNonDispatchableMutants(t *testing.T) {
	t.Parallel()
	root := writeModule(t, map[string]string{
		"p/p.go":      "package p\n\nconst c = 1\n",
		"p/p_test.go": "package p\n\nimport \"testing\"\n\nfunc TestC(t *testing.T) {\n\tif c != 1 {\n\t\tt.Fatal()\n\t}\n}\n",
	})
	if out, code := analyseTable(t, root, `[{"name":"x","pkg":"p","file":"p.go","scope":"c","from":"1","to":"2"}]`); code != 0 || !strings.Contains(out, "caught=1 ") {
		t.Fatalf("exit %d\n%s", code, out)
	}
}

func TestInterruptedRunRecordsNothingFalse(t *testing.T) {
	t.Parallel()
	root := writeModule(t, map[string]string{
		"p/p.go":      "package p\n\nconst c = 1\n",
		"p/p_test.go": "package p\n\nimport \"testing\"\n\nfunc TestC(t *testing.T) {\n\tif c != 1 {\n\t\tt.Fatal()\n\t}\n}\n",
	})
	m := &mutant{id: 1, name: "x", file: "p/p.go", testPkg: []string{"p"}, mutated: []byte("package p\n\nconst c = 2\n"), compile: true}
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	e := &executor{
		s:     &schemata{root: root, dir: t.TempDir()},
		tests: map[string][]*testRun{"p": {{pkg: "p", name: "TestC"}}},
	}
	v := e.run(ctx, m)
	if v.Status != broken {
		t.Fatalf("%+v", v)
	}
	store, err := openResults(filepath.Join(t.TempDir(), "r.jsonl"))
	if err != nil {
		t.Fatal(err)
	}
	v.Key = "k"
	if err := store.record(v); err != nil {
		t.Fatal(err)
	}
	if _, ok := store.lookup("k"); ok {
		t.Fatal("an interrupted verdict was recorded")
	}
}

func TestChangedKeepsEveryKindOfDeclaration(t *testing.T) {
	t.Parallel()
	before := "package p\n\nconst c = 1\n\nvar v = []int{1}\n\nvar same = []int{1}\n\nfunc r() (n int) {\n\tdefer func() { n = 1 }()\n\trecover()\n\treturn 0\n}\n"
	root := writeModule(t, map[string]string{"p/p.go": before})
	for _, args := range [][]string{{"init", "-q"}, {"add", "."}, {"-c", "user.name=t", "-c", "user.email=t@example.test", "commit", "-qm", "x"}} {
		if out, err := output(t.Context(), root, "git", args...); err != nil {
			t.Fatalf("git %v: %v\n%s", args, err, out)
		}
	}
	after := strings.NewReplacer("const c = 1", "const c = 10", "var v = []int{1}", "var v = []int{10}", "n = 1 ", "n = 10 ").Replace(before)
	if err := os.WriteFile(filepath.Join(root, "p/p.go"), []byte(after), 0o600); err != nil {
		t.Fatal(err)
	}
	out, code := analyseTable(t, root, `[
		{"name":"const","pkg":"p","file":"p.go","scope":"c","from":"10","to":"2"},
		{"name":"literal","pkg":"p","file":"p.go","scope":"v","from":"10","to":"2"},
		{"name":"recovers","pkg":"p","file":"p.go","scope":"r","from":"10","to":"2"},
		{"name":"unchanged","pkg":"p","file":"p.go","scope":"same","from":"1","to":"2"}
	]`, "-changed", "HEAD", "-list")
	if code != 0 {
		t.Fatalf("exit %d\n%s", code, out)
	}
	for _, name := range []string{"const", "literal", "recovers"} {
		if !strings.Contains(out, " "+name+"\n") {
			t.Errorf("no %s in\n%s", name, out)
		}
	}
	if strings.Contains(out, "unchanged") {
		t.Errorf("unchanged declaration selected:\n%s", out)
	}
}

func TestManyUncompilableMutantsOfADependency(t *testing.T) {
	t.Parallel()
	root := writeModule(t, map[string]string{
		"p/p.go":      "package p\n\nimport \"example.test/m/q\"\n\nfunc A() int { return q.A() }\n",
		"p/p_test.go": "package p\n\nimport \"testing\"\n\nfunc TestA(t *testing.T) {\n\tif A() != 1 {\n\t\tt.Fatal()\n\t}\n}\n",
		"q/q.go":      "package q\n\nfunc A() int { return 1 }\n",
	})
	var rows []string
	for i := range 150 {
		rows = append(rows, fmt.Sprintf(`{"name":"m%d","pkg":"p","file":"q/q.go","scope":"A","from":"1","to":"undefined%d"}`, i, i))
	}
	out, code := analyseTable(t, root, "["+strings.Join(rows, ",")+"]")
	if code != 1 || !strings.Contains(out, "rejected=150") || !strings.Contains(out, "undefined: undefined7") {
		t.Fatalf("exit %d\n%s", code, out)
	}
}

func TestWorkersMustBePositive(t *testing.T) {
	t.Parallel()
	if out, code := analyseTable(t, writeModule(t, map[string]string{"p/p.go": "package p\n"}), "[]", "-workers", "0"); code != 2 {
		t.Fatalf("exit %d\n%s", code, out)
	}
}
