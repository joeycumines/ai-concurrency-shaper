package transcode

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/joeycumines/ai-concurrency-shaper/internal/transcode/verification"
)

// The external proof layer is enabled only by the --integration flag owned by
// TestMain. It detects system tools on PATH and skips visibly when they are
// absent; it never changes production behavior and adds no Go dependency.
const (
	externalProofTimeout = 120 * time.Second
	quintSpecName        = "lifecycle.qnt"
	guardsSMTName        = "lifecycle_guards.smt2"
	invariantsSMTName    = "lifecycle_invariants.smt2"
	quintVerificationDir = "verification"
)

var quintInvariants = strings.Split("InvGuardTotality,InvGuardDeterminism,InvClosedOpened,InvOneOpen,InvNoSuccessOpen,InvOneTerminal,InvOrdinalsDense,InvOrdinalsCanonical,InvZeroArgSynthesis,InvWithinBudget,InvActiveOpenAgree,InvTerminalCount", ",")

func externalProofsEnabled() bool { return *integrationFlag }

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
		t.Skip("neither z3 nor quint installed; skipping external proof mutation checks")
	}
	for _, m := range externalMutants() {
		if strings.HasPrefix(m.artifact, "lifecycle.qnt") && (quintErr != nil || javaErr != nil) {
			t.Logf("SKIP %s: quint or java unavailable", m.name)
			continue
		}
		if strings.HasPrefix(m.artifact, "lifecycle_") && z3Err != nil {
			t.Logf("SKIP %s: z3 unavailable", m.name)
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
				if !strings.Contains(combined, "violat") {
					t.Fatalf("mutant %s failed but not with a violation: %s", m.name, combined)
				}
				t.Logf("mutant %s caught by %s", m.name, m.detector)
				return
			}

			stdout, stderr, err := runExternalTool(t, dir, z3Path, "-smt2", m.artifact)
			if err != nil {
				t.Fatalf("z3 mutant failed to run: %v\n%s", err, stderr)
			}
			// Match the named query's labeled echo to its EXACT solver verdict.
			// substring matching on "sat" would also match "unsat" and be vacuous.
			lines := strings.Split(stdout, "\n")
			found := false
			for i, line := range lines {
				if strings.TrimSpace(line) != m.detector {
					continue
				}
				for _, following := range lines[i+1:] {
					verdict := strings.TrimSpace(following)
					if verdict == "sat" {
						found = true
					}
					break // the verdict immediately follows the echo line
				}
			}
			if !found {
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
			t.Skip("z3 not installed; skipping symbolic lifecycle proofs (see README, External proof tools)")
		}
		t.Logf("using z3 at %s", z3Path)
		dir := t.TempDir()
		copyExternalProofFiles(t, dir)

		for _, name := range []string{guardsSMTName, invariantsSMTName} {
			stdout, stderr, err := runExternalTool(t, dir, z3Path, "-smt2", filepath.Join(dir, name))
			if err != nil {
				t.Fatalf("z3 %s failed: %v\nstdout:\n%s\nstderr:\n%s", name, err, stdout, stderr)
			}
			var answers []string
			for _, line := range strings.Split(stdout, "\n") {
				line = strings.TrimSpace(line)
				if line == "sat" || line == "unsat" || line == "unknown" {
					answers = append(answers, line)
				}
			}
			if len(answers) == 0 {
				t.Fatalf("z3 %s produced no answers", name)
			}
			for _, answer := range answers {
				if answer != "unsat" {
					t.Fatalf("z3 %s produced %q, want unsat for every query; stdout:\n%s", name, answer, stdout)
				}
			}
			t.Logf("z3 %s: %d queries, all unsat", name, len(answers))
		}
	})

	t.Run("quint", func(t *testing.T) {
		quintPath, err := exec.LookPath("quint")
		if err != nil {
			t.Skip("quint not installed; skipping exhaustive TLC lifecycle proof (see README, External proof tools)")
		}
		if _, err := exec.LookPath("java"); err != nil {
			t.Skip("java not installed; Quint's TLC backend requires a JVM")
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
		itfArgs := []string{"run", "--mbt", "--n-traces", "5", "--max-steps", "12",
			"--step", "stepAction", "--out-itf", "trace.itf.json", quintSpecName}
		stdout, stderr, err = runExternalTool(t, dir, quintPath, itfArgs...)
		if err != nil {
			t.Fatalf("quint MBT trace generation failed: %v\nstdout:\n%s\nstderr:\n%s", err, stdout, stderr)
		}
		traceFiles, err := filepath.Glob(filepath.Join(dir, "trace*.itf.json"))
		if err != nil || len(traceFiles) == 0 {
			t.Fatalf("quint MBT produced no ITF traces: files=%v err=%v stdout=%s stderr=%s", traceFiles, err, stdout, stderr)
		}
		replayed := 0
		for _, traceFile := range traceFiles {
			replayed += replayITFTrace(t, traceFile)
		}
		if replayed == 0 {
			t.Fatal("no ITF transitions were replayed against the Go model")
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

func itfSet(value any) map[string]bool {
	out := map[string]bool{}
	obj, ok := value.(map[string]any)
	if !ok {
		return out
	}
	items, _ := obj["#set"].([]any)
	for _, item := range items {
		if str, ok := item.(string); ok {
			out[str] = true
		} else if n, ok := item.(map[string]any); ok {
			if v, ok := n["#bigint"].(string); ok {
				out[v] = true
			}
		}
	}
	return out
}

func itfMask(bits map[string]bool) uint16 {
	var out uint16
	for key := range bits {
		n, err := strconv.Atoi(key)
		if err != nil || n < 0 || n > 15 {
			continue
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
		OpenMask:        itfMask(itfSet(get("open"))),
		OpenedMask:      itfMask(itfSet(get("opened"))),
		ClosedMask:      itfMask(itfSet(get("closed"))),
		ToolMask:        itfMask(itfSet(get("toolblks"))),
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
	switch get("activeKind").(string) {
	case "text":
		s.ActiveKind = 1
	case "reasoning":
		s.ActiveKind = 2
	case "tool":
		s.ActiveKind = 3
	}
	switch get("terminal").(string) {
	case "success":
		s.Terminal = 1
	case "error":
		s.Terminal = 2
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

func replayITFTrace(t *testing.T, path string) int {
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
	replayed := 0
	for i, step := range trace.States {
		if step.ActionTaken != "stepAction" {
			continue
		}
		if i == 0 || i-1 >= len(trace.States) {
			continue
		}
		before := itfState(t, trace.States[i-1].State)
		want := itfState(t, step.State)
		pick, ok := step.NondetPicks["input"].(map[string]any)
		if !ok {
			t.Fatalf("ITF step %d has no nondeterministic input pick", i)
		}
		inputName, ok := pick["value"].(string)
		if !ok {
			continue // None means no input was picked for this step.
		}
		inputIndex, ok := verification.InputIndex(inputName)
		if !ok {
			t.Fatalf("ITF step %d unknown input %q", i, inputName)
		}
		got, outputs := verification.FireNamed(before, inputIndex)
		if len(outputs) == 0 {
			t.Fatalf("ITF step %d input %q produced no Go transition", i, inputName)
		}
		if got != want {
			t.Fatalf("ITF step %d input %q: Go successor differs from Quint spec state\ngot:  %+v\nwant: %+v", i, inputName, got, want)
		}
		replayed++
	}
	return replayed
}
