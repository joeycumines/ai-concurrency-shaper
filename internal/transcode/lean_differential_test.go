package transcode

import (
	"bytes"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

func TestIntegrationLeanReferenceModel(t *testing.T) {
	if !*integrationFlag {
		t.Skip("integration-only: pass --integration to run Lean reference model proofs and differential checks")
	}
	lakePath, err := exec.LookPath("lake")
	if err != nil {
		if *requireExternalTools {
			t.Fatalf("lake not on PATH (-require-external-tools): %v", err)
		}
		t.Skipf("skipping Lean reference model: lake not on PATH (%v)", err)
	}

	leanDir := filepath.Join("verification", "lean")

	// 1. Build the Lean model and executable (verifies all theorems with zero errors).
	buildCmd := exec.Command(lakePath, "build")
	buildCmd.Dir = leanDir
	if out, err := buildCmd.CombinedOutput(); err != nil {
		t.Fatalf("lake build failed: %v\n%s", err, out)
	}

	// 2. Audit axioms: no sorryAx, no Lean.ofReduceBool (native_decide).
	axiomCmd := exec.Command(lakePath, "env", "lean", filepath.Join("TranscodeModel", "Axioms.lean"))
	axiomCmd.Dir = leanDir
	axiomOut, err := axiomCmd.CombinedOutput()
	if err != nil {
		t.Fatalf("axiom check failed: %v\n%s", err, axiomOut)
	}
	for _, forbidden := range []string{"sorryAx", "Lean.ofReduceBool", "Lean.trustCompiler"} {
		if strings.Contains(string(axiomOut), forbidden) {
			t.Fatalf("Lean proof uses forbidden axiom %q:\n%s", forbidden, axiomOut)
		}
	}

	// 3. Differential check: run trace suite through compiled Lean executable
	// and verify agreement with expected terminal classification.
	type traceCase struct {
		inputs   string
		wantTerm string
	}
	traces := []traceCase{
		{"start text block_end finish success", "terminal=success"},
		{"start text success", "terminal=error"},
		{"start tool_start tool_delta block_end finish eof", "terminal=success"},
		{"start tool_start finish", "terminal=error"},
		{"start error success", "terminal=error"},
		{"start text block_end finish success after_terminal", "terminal=success"},
		{"text", "terminal=error"},
		{"start tool_delta", "terminal=error"},
	}
	var stdin bytes.Buffer
	for _, tc := range traces {
		stdin.WriteString(tc.inputs + "\n")
	}
	bin := filepath.Join(leanDir, ".lake", "build", "bin", "transcode_model")
	runCmd := exec.Command(bin)
	runCmd.Stdin = &stdin
	runOut, err := runCmd.CombinedOutput()
	if err != nil {
		t.Fatalf("transcode_model failed: %v\n%s", err, runOut)
	}
	lines := strings.Split(strings.TrimSpace(string(runOut)), "\n")
	if len(lines) != len(traces) {
		t.Fatalf("expected %d lines from Lean model, got %d:\n%s", len(traces), len(lines), runOut)
	}
	for i, tc := range traces {
		if !strings.HasPrefix(lines[i], tc.wantTerm) {
			t.Errorf("trace %q: Lean returned %q, want prefix %q", tc.inputs, lines[i], tc.wantTerm)
		}
	}
}
