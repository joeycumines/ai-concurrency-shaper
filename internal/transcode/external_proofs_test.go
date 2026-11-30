package transcode

import (
	"bytes"
	"context"
	"encoding/json"
	"flag"
	"fmt"
	"math/bits"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/joeycumines/ai-concurrency-shaper/internal/transcode/verification"
)

// The external proof layer is enabled only by the --integration flag owned by
// TestMain. It detects system tools on PATH and skips visibly when they are
// absent, unless -require-external-tools makes their absence a failure; it
// never changes production behavior and adds no Go dependency.
var requireExternalTools = flag.Bool("require-external-tools", false, "fail instead of skipping when an external proof tool is missing")

const (
	externalProofTimeout = 120 * time.Second
	quintSpecName        = "lifecycle.qnt"
	guardsSMTName        = "lifecycle_guards.smt2"
	invariantsSMTName    = "lifecycle_invariants.smt2"
	quintVerificationDir = "verification"

	// A pinned seed makes the replayed traces identical on every run. Quint
	// reduces the sample count to one when a seed is given, so the sample
	// count is always passed explicitly.
	quintTraceSeed  = "0x1"
	quintTraceCount = "100"
)

// smtQueries names every query each SMT artifact must answer, in order. A
// query that is dropped or renamed fails the proof instead of passing silently.
var smtQueries = map[string][]string{
	guardsSMTName:     {"Q1 totality: expect unsat", "Q2 pairwise determinism: expect unsat"},
	invariantsSMTName: {"Q_INIT: expect unsat", "Q_STEP: expect unsat", "Q_ARGS: expect unsat", "Q_SYNTHESIS: expect unsat"},
}

var quintInvariants = strings.Split("InvGuardTotality,InvGuardDeterminism,InvClosedOpened,InvOneOpen,InvNoSuccessOpen,InvOneTerminal,InvOrdinalsDense,InvOrdinalsCanonical,InvZeroArgSynthesis,InvWithinBudget,InvActiveOpenAgree,InvTerminalCount", ",")

func externalProofsEnabled() bool { return *integrationFlag }

// skipMissingTool skips the calling test, or fails it under
// -require-external-tools.
func skipMissingTool(t *testing.T, format string, args ...any) {
	t.Helper()
	if *requireExternalTools {
		t.Fatalf(format, args...)
	}
	t.Skipf(format, args...)
}

type smtVerdict struct {
	query   string
	verdict string
}

// parseSMTVerdicts pairs each echoed query label with the solver answer on the
// line that follows it.
func parseSMTVerdicts(stdout string) []smtVerdict {
	var out []smtVerdict
	query := ""
	for line := range strings.SplitSeq(stdout, "\n") {
		switch line = strings.TrimSpace(line); line {
		case "":
		case "sat", "unsat", "unknown":
			out = append(out, smtVerdict{query: query, verdict: line})
			query = ""
		default:
			query = line
		}
	}
	return out
}

func copyExternalProofFiles(t *testing.T, dir string) {
	t.Helper()
	for _, name := range []string{quintSpecName, guardsSMTName, invariantsSMTName} {
		src := filepath.Join(quintVerificationDir, name)
		data, err := os.ReadFile(src)
		if err != nil {
			t.Fatalf("read %s: %v", src, err)
		}
		if err := os.WriteFile(filepath.Join(dir, name), data, 0o600); err != nil {
			t.Fatalf("stage %s: %v", name, err)
		}
	}
}

func runExternalTool(t *testing.T, dir string, name string, args ...string) (string, string, error) {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), externalProofTimeout)
	defer cancel()
	cmd := exec.CommandContext(ctx, name, args...)
	cmd.Dir = dir
	var stdout, stderr bytes.Buffer
	cmd.Stdout = &stdout
	cmd.Stderr = &stderr
	err := cmd.Run()
	if ctx.Err() != nil {
		return stdout.String(), stderr.String(), fmt.Errorf("%s timed out: %w", name, ctx.Err())
	}
	return stdout.String(), stderr.String(), err
}

type externalMutant struct {
	name     string
	artifact string
	from     string
	to       string
	// For z3, the answer that proves the detector fired; for quint, the
	// invariant name that must appear in the counterexample report.
	detector string
}

func externalMutants() []externalMutant {
	return []externalMutant{
		{
			name: "quint_open_block_at_success", artifact: quintSpecName,
			from:     "i == \"success\" and s.started and s.terminal == \"none\" and\n      s.active < 0 and canCharge(s, 1, 0, 0, 0, 0)",
			to:       "i == \"success\" and s.started and s.terminal == \"none\" and\n      canCharge(s, 1, 0, 0, 0, 0)",
			detector: "InvNoSuccessOpen",
		},
		{
			name: "quint_close_unopened", artifact: quintSpecName,
			from:     "i == \"block_end\" and s.started and s.terminal == \"none\" and\n      s.active >= 0 and canCharge(s, 1, 0, 0, 0, 0)",
			to:       "i == \"block_end\" and s.started and s.terminal == \"none\" and\n      canCharge(s, 1, 0, 0, 0, 0)",
			detector: "InvClosedOpened",
		},
		{
			name: "quint_double_terminal", artifact: quintSpecName,
			from:     "i == \"success\" and s.started and s.terminal == \"none\" and\n      s.active < 0 and canCharge(s, 1, 0, 0, 0, 0)",
			to:       "i == \"success\" and s.started and s.active < 0 and\n      canCharge(s, 1, 0, 0, 0, 0)",
			detector: "InvOneTerminal",
		},
		{
			// Removing the fallback from guardCount makes Q1 (totality) genuinely
			// sat: states/inputs with no primary guard now have zero transitions.
			name: "z3_totality_hole", artifact: guardsSMTName,
			from:     "(define-fun guardCount () Int (+ guardCountPrimary (ite gFallback 1 0)))",
			to:       "(define-fun guardCount () Int guardCountPrimary)",
			detector: "Q1 totality: expect unsat",
		},
		{
			// Removing the Domain strengthening from Inv makes the one-step
			// induction query Q_STEP genuinely sat over symbolic states.
			name: "z3_induction_not_inductive", artifact: invariantsSMTName,
			from:     "(define-fun Inv ((x State)) Bool\n  (and (Domain x)",
			to:       "(define-fun Inv ((x State)) Bool\n  (and true",
			detector: "Q_STEP: expect unsat",
		},
		{
			// An error before the start frame enables two rules at once.
			name: "z3_guard_overlap", artifact: guardsSMTName,
			from:     "(and (not started) (not (= in 0)) (not (= in 9)) (= terminal 0))",
			to:       "(and (not started) (not (= in 0)) (= terminal 0))",
			detector: "Q2 pairwise determinism: expect unsat",
		},
		{
			// An initial state that claims block 0 is active violates S1.
			name: "z3_bad_initial_state", artifact: invariantsSMTName,
			from:     "false false false -1 0 0 false false 0 0 0 0 0 0 0 0 0 0 0 0 0 0))",
			to:       "false false false 0 0 0 false false 0 0 0 0 0 0 0 0 0 0 0 0 0 0))",
			detector: "Q_INIT: expect unsat",
		},
		{
			// Tool deltas are no longer counted.
			name: "z3_tool_delta_uncounted", artifact: invariantsSMTName,
			from:     "(ite (and (= input 4) (= (s-active x) 1)) (+ (s-arg1 x) 1) (s-arg1 x))",
			to:       "(s-arg1 x)",
			detector: "Q_ARGS: expect unsat",
		},
		{
			name: "z3_switch_synthesis_dropped", artifact: invariantsSMTName,
			from:     "(ite (gSwitchBlock x) (ite (closesEmptyTool x) 5 6)",
			to:       "(ite (gSwitchBlock x) 6",
			detector: "Q_SYNTHESIS: expect unsat",
		},
		{
			name: "z3_block_end_synthesis_dropped", artifact: invariantsSMTName,
			from:     "(ite (gBlockEnd x) (ite (closesEmptyTool x) 5 6)",
			to:       "(ite (gBlockEnd x) 6",
			detector: "Q_SYNTHESIS: expect unsat",
		},
	}
}

// TestIntegrationExternalMutants verifies that each external proof fails on a
// deliberately corrupted artifact, naming the correct detector. A mutant that
// fails to parse or fails a different check does not count as detected.
func TestIntegrationExternalMutants(t *testing.T) {
	if !externalProofsEnabled() {
		return
	}
	z3Path, z3Err := exec.LookPath("z3")
	quintPath, quintErr := exec.LookPath("quint")
	_, javaErr := exec.LookPath("java")
	if z3Err != nil && quintErr != nil {
		skipMissingTool(t, "neither z3 nor quint installed; skipping external proof mutation checks")
	}
	for _, m := range externalMutants() {
		if strings.HasPrefix(m.artifact, "lifecycle.qnt") && (quintErr != nil || javaErr != nil) {
			t.Run(m.name, func(t *testing.T) { skipMissingTool(t, "quint or java unavailable") })
			continue
		}
		if strings.HasPrefix(m.artifact, "lifecycle_") && z3Err != nil {
			t.Run(m.name, func(t *testing.T) { skipMissingTool(t, "z3 unavailable") })
			continue
		}
		t.Run(m.name, func(t *testing.T) {
			dir := t.TempDir()
			copyExternalProofFiles(t, dir)
			path := filepath.Join(dir, m.artifact)
			content, err := os.ReadFile(path)
			if err != nil {
				t.Fatal(err)
			}
			if !bytes.Contains(content, []byte(m.from)) {
				t.Fatalf("mutant target not found in %s: %q", m.artifact, m.from)
			}
			if err := os.WriteFile(path, bytes.Replace(content, []byte(m.from), []byte(m.to), 1), 0o600); err != nil {
				t.Fatal(err)
			}

			if m.artifact == quintSpecName {
				args := []string{"verify", "--backend", "tlc", "--step", "stepAction",
					"--invariant", m.detector, quintSpecName}
				stdout, stderr, err := runExternalTool(t, dir, quintPath, args...)
				if err == nil {
					t.Fatalf("mutant %s did not fail TLC", m.name)
				}
				combined := stdout + stderr
				// Only m.detector is checked, and quint's TLC backend reports
				// it as q_inv; any other failure is not a detection.
				if !strings.Contains(combined, "Invariant q_inv is violated") {
					t.Fatalf("mutant %s failed but not with a violation: %s", m.name, combined)
				}
				t.Logf("mutant %s caught by %s", m.name, m.detector)
				return
			}

			stdout, stderr, err := runExternalTool(t, dir, z3Path, "-smt2", m.artifact)
			if err != nil {
				t.Fatalf("z3 mutant failed to run: %v\n%s", err, stderr)
			}
			if !slices.Contains(parseSMTVerdicts(stdout), smtVerdict{m.detector, "sat"}) {
				t.Fatalf("mutant %s did not turn its named query %q sat: %s", m.name, m.detector, stdout)
			}
			t.Logf("mutant %s caught by %s", m.name, m.detector)
		})
	}
}

// TestIntegrationExternalProofs orchestrates Quint/TLC and Z3 verification.
// It is skipped with a visible notice when either tool is unavailable.
func TestIntegrationExternalProofs(t *testing.T) {
	if !externalProofsEnabled() {
		return
	}
	t.Run("z3", func(t *testing.T) {
		z3Path, err := exec.LookPath("z3")
		if err != nil {
			skipMissingTool(t, "z3 not installed; skipping symbolic lifecycle proofs (see README, External proof tools)")
		}
		t.Logf("using z3 at %s", z3Path)
		dir := t.TempDir()
		copyExternalProofFiles(t, dir)

		for _, name := range []string{guardsSMTName, invariantsSMTName} {
			stdout, stderr, err := runExternalTool(t, dir, z3Path, "-smt2", filepath.Join(dir, name))
			if err != nil {
				t.Fatalf("z3 %s failed: %v\nstdout:\n%s\nstderr:\n%s", name, err, stdout, stderr)
			}
			var want []smtVerdict
			for _, query := range smtQueries[name] {
				want = append(want, smtVerdict{query, "unsat"})
			}
			if got := parseSMTVerdicts(stdout); !slices.Equal(got, want) {
				t.Fatalf("z3 %s verdicts = %v, want %v; stdout:\n%s", name, got, want, stdout)
			}
			t.Logf("z3 %s: %d queries, all unsat", name, len(want))
		}
	})

	t.Run("quint", func(t *testing.T) {
		quintPath, err := exec.LookPath("quint")
		if err != nil {
			skipMissingTool(t, "quint not installed; skipping exhaustive TLC lifecycle proof (see README, External proof tools)")
		}
		if _, err := exec.LookPath("java"); err != nil {
			skipMissingTool(t, "java not installed; Quint's TLC backend requires a JVM")
		}
		t.Logf("using quint at %s", quintPath)
		dir := t.TempDir()
		copyExternalProofFiles(t, dir)

		args := []string{"verify", "--backend", "tlc", "--step", "stepAction",
			"--invariant", strings.Join(quintInvariants, ","), quintSpecName}
		stdout, stderr, err := runExternalTool(t, dir, quintPath, args...)
		if err != nil {
			t.Fatalf("quint TLC verification failed: %v\nstdout:\n%s\nstderr:\n%s", err, stdout, stderr)
		}
		if !strings.Contains(stdout, "No violation found") {
			t.Fatalf("quint TLC did not confirm all invariants; stdout:\n%s\nstderr:\n%s", stdout, stderr)
		}
		t.Logf("quint TLC verified %d named invariants", len(quintInvariants))

		// Model-based testing: generate ITF traces and replay every transition
		// against the Go model. This binds the independent encoding to the
		// original abstraction rather than trusting both separately.
		itfArgs := []string{"run", "--mbt", "--seed", quintTraceSeed,
			"--n-traces", quintTraceCount, "--max-samples", quintTraceCount,
			"--max-steps", "12", "--step", "stepAction", "--out-itf", "trace.itf.json", quintSpecName}
		stdout, stderr, err = runExternalTool(t, dir, quintPath, itfArgs...)
		if err != nil {
			t.Fatalf("quint MBT trace generation failed: %v\nstdout:\n%s\nstderr:\n%s", err, stdout, stderr)
		}
		traceFiles, err := filepath.Glob(filepath.Join(dir, "trace*.itf.json"))
		if err != nil || len(traceFiles) == 0 {
			t.Fatalf("quint MBT produced no ITF traces: files=%v err=%v stdout=%s stderr=%s", traceFiles, err, stdout, stderr)
		}
		replayed := 0
		outputs := map[string]bool{}
		for _, traceFile := range traceFiles {
			replayed += replayITFTrace(t, traceFile, outputs)
		}
		if replayed == 0 {
			t.Fatal("no ITF transitions were replayed against the Go model")
		}
		// Comparing outputs proves nothing about a label no trace emits.
		for _, label := range []string{"start", "block_start", "tool_start", "delta", "tool_delta_empty",
			"block_end", "deferred", "success", "error", "reject"} {
			if !outputs[label] {
				t.Errorf("no replayed ITF transition emitted %q", label)
			}
		}
		t.Logf("replayed %d ITF transitions against the Go lifecycle model", replayed)
	})
}

// itfValue decodes the #bigint / #set wrappers used by Quint's ITF format.
func itfBigInt(t *testing.T, value any) int64 {
	t.Helper()
	obj, ok := value.(map[string]any)
	if !ok {
		t.Fatalf("ITF integer is %T, want object", value)
	}
	raw, ok := obj["#bigint"].(string)
	if !ok {
		t.Fatalf("ITF integer missing #bigint: %v", value)
	}
	n, err := strconv.ParseInt(raw, 10, 64)
	if err != nil {
		t.Fatalf("ITF integer %q: %v", raw, err)
	}
	return n
}

func itfSet(t *testing.T, value any) []any {
	t.Helper()
	obj, ok := value.(map[string]any)
	if !ok {
		t.Fatalf("ITF set is %T, want object", value)
	}
	items, ok := obj["#set"].([]any)
	if !ok {
		t.Fatalf("ITF set missing #set: %v", value)
	}
	return items
}

func itfLabels(t *testing.T, value any) []string {
	t.Helper()
	var out []string
	for _, item := range itfSet(t, value) {
		label, ok := item.(string)
		if !ok {
			t.Fatalf("ITF label is %T, want string", item)
		}
		out = append(out, label)
	}
	slices.Sort(out)
	return out
}

func itfMask(t *testing.T, value any) uint16 {
	t.Helper()
	var out uint16
	for _, item := range itfSet(t, value) {
		n := itfBigInt(t, item)
		if n < 0 || n > 15 {
			t.Fatalf("ITF block index %d out of range", n)
		}
		out |= uint16(1) << uint(n)
	}
	return out
}

func itfState(t *testing.T, value any) verification.ModelState {
	t.Helper()
	fields, ok := value.(map[string]any)
	if !ok {
		t.Fatalf("ITF state is %T, want object", value)
	}
	get := func(name string) any { return fields[name] }
	s := verification.ModelState{
		Started:         get("started").(bool),
		OpenMask:        itfMask(t, get("open")),
		OpenedMask:      itfMask(t, get("opened")),
		ClosedMask:      itfMask(t, get("closed")),
		ToolMask:        itfMask(t, get("toolblks")),
		Active:          int8(itfBigInt(t, get("active"))),
		NextBlock:       int8(itfBigInt(t, get("nextBlock"))),
		DeferredFinish:  get("deferredFinish").(bool),
		DeferredUsage:   get("deferredUsage").(bool),
		NextToolOrdinal: int8(itfBigInt(t, get("nextToolOrdinal"))),
		Events:          int8(itfBigInt(t, get("events"))),
		Parts:           int8(itfBigInt(t, get("parts"))),
		ToolCalls:       int8(itfBigInt(t, get("toolCalls"))),
		StateEntries:    int8(itfBigInt(t, get("stateEntries"))),
		Semantic:        int8(itfBigInt(t, get("semantic"))),
	}
	// ActiveKind and Terminal are strings in the Quint encoding.
	switch kind := get("activeKind"); kind {
	case "none":
	case "text":
		s.ActiveKind = 1
	case "reasoning":
		s.ActiveKind = 2
	case "tool":
		s.ActiveKind = 3
	default:
		t.Fatalf("ITF activeKind %v is not part of the model", kind)
	}
	switch terminal := get("terminal"); terminal {
	case "none":
	case "success":
		s.Terminal = 1
	case "error":
		s.Terminal = 2
	default:
		t.Fatalf("ITF terminal %v is not part of the model", terminal)
	}
	s.TerminalsEmitted = uint8(itfBigInt(t, get("terminalsEmitted")))
	ordinals := []any{get("ord0"), get("ord1"), get("ord2")}
	for i, value := range ordinals {
		s.ToolOrdinals[i] = int8(itfBigInt(t, value))
	}
	args := []any{get("arg0"), get("arg1"), get("arg2")}
	for i, value := range args {
		s.ArgBytes[i] = int8(itfBigInt(t, value))
	}
	return s
}

// replayITFTrace replays one trace, comparing the initial state and every
// transition's successor, emitted labels and closed block. Labels seen are
// added to outputs.
func replayITFTrace(t *testing.T, path string, outputs map[string]bool) int {
	t.Helper()
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("read ITF trace %s: %v", path, err)
	}
	var trace struct {
		States []struct {
			ActionTaken string         `json:"mbt::actionTaken"`
			NondetPicks map[string]any `json:"mbt::nondetPicks"`
			State       map[string]any `json:"s"`
		} `json:"states"`
	}
	if err := json.Unmarshal(data, &trace); err != nil {
		t.Fatalf("decode ITF trace %s: %v", path, err)
	}
	if len(trace.States) == 0 {
		t.Fatalf("ITF trace %s has no states", path)
	}
	if got := itfState(t, trace.States[0].State); got != verification.NewInitialState() {
		t.Fatalf("ITF initial state differs from the Go model: %+v", got)
	}
	for i, step := range trace.States[1:] {
		if step.ActionTaken != "stepAction" {
			t.Fatalf("ITF step %d took unknown action %q", i, step.ActionTaken)
		}
		before := itfState(t, trace.States[i].State)
		want := itfState(t, step.State)
		pick, ok := step.NondetPicks["input"].(map[string]any)
		if !ok {
			t.Fatalf("ITF step %d has no nondeterministic input pick", i)
		}
		inputName, ok := pick["value"].(string)
		if !ok {
			t.Fatalf("ITF step %d picked no input: %v", i, pick)
		}
		inputIndex, ok := verification.InputIndex(inputName)
		if !ok {
			t.Fatalf("ITF step %d unknown input %q", i, inputName)
		}
		got, emitted := verification.FireNamed(before, inputIndex)
		if len(emitted) == 0 {
			t.Fatalf("ITF step %d input %q produced no Go transition", i, inputName)
		}
		if got != want {
			t.Fatalf("ITF step %d input %q: Go successor differs from Quint spec state\ngot:  %+v\nwant: %+v", i, inputName, got, want)
		}
		// Quint records the labels as a set, so order is not compared here.
		labels := slices.Sorted(slices.Values(emitted))
		if wantLabels := itfLabels(t, step.State["lastOut"]); !slices.Equal(labels, wantLabels) {
			t.Fatalf("ITF step %d input %q: Go emits %v, Quint emits %v", i, inputName, labels, wantLabels)
		}
		closed := int64(-1)
		if mask := got.ClosedMask &^ before.ClosedMask; mask != 0 {
			closed = int64(bits.TrailingZeros16(mask))
		}
		if wantClosed := itfBigInt(t, step.State["lastClosed"]); closed != wantClosed {
			t.Fatalf("ITF step %d input %q: Go closes block %d, Quint closes %d", i, inputName, closed, wantClosed)
		}
		for _, label := range emitted {
			outputs[label] = true
		}
	}
	return len(trace.States) - 1
}
