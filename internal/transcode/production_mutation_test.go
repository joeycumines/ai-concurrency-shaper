package transcode

import (
	"context"
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// Production-code mutation harness (D2/A1). Unlike trace-level or spec-level
// mutants, these mutate REAL production source through `go build -overlay`,
// then run a named behavioral detector in a fresh `go test` subprocess. A
// mutant is only "caught" when that detector fails.
//
// Integration-gated: ordinary go test never recompiles the package.

type productionMutation struct {
	name       string
	file       string
	from       string
	to         string
	detector   string // exact -run regex for the test that must fail
	detectorID string // named rule recorded in the ledger
}

func a1ProductionMutations() []productionMutation {
	return []productionMutation{
		{
			name: "a1_zero_arg_braces_dropped", file: "chatstreamtools.go",
			from:     "\tif arguments == \"\" {\n\t\targuments = \"{}\"\n\t}",
			to:       "\t// MUTANT: zero-argument synthesis removed",
			detector: "TestChatToResponsesEmptyToolArguments", detectorID: "zero_arg_tool_synthesis",
		},
		{
			name: "a1_service_tier_loss_dropped", file: "chatstreamstate.go",
			from:     "\tif s.serviceTierLossRecorded {\n\t\treturn nil\n\t}",
			to:       "\tif true { return nil }",
			detector: "TestChatStreamCurrentShape", detectorID: "response_service_tier_loss",
		},
		{
			name: "a1_unknown_finish_accepted", file: "chatstreamterminal.go",
			from:     "\tdefault:\n\t\treturn nil, &UnsupportedFeatureError{",
			to:       "\tdefault:\n\t\treturn events, nil // MUTANT: unknown finish accepted\n\t\t_ = &UnsupportedFeatureError{",
			detector: "TestChatStreamUnknownFinishReasonRejected", detectorID: "unknown_finish_reason_rejection",
		},
		{
			name: "a1_wire_error_classification_changed", file: "chatstreamstate.go",
			from:     "return upstreamWireError(UpstreamChatCompletions, http.StatusOK, err)",
			to:       "return upstreamWireError(UpstreamResponses, http.StatusBadGateway, err)",
			detector: "TestChatStreamWireErrorProtocolClass", detectorID: "wire_error_upstream_classification",
		},
	}
}

// runProductionMutation compiles the package with a one-file overlay and runs
// the named detector. It returns the detector output and whether it FAILED as
// required. An overlay that fails to apply is a harness error, not a catch.
func runProductionMutation(t *testing.T, m productionMutation) (string, bool) {
	t.Helper()
	root, err := filepath.Abs("../..")
	if err != nil {
		t.Fatal(err)
	}
	src := filepath.Join(root, "internal/transcode", m.file)
	original, err := os.ReadFile(src)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(original), m.from) {
		t.Fatalf("mutation %s target not found in %s", m.name, m.file)
	}
	dir := t.TempDir()
	mutated := filepath.Join(dir, m.file)
	if err := os.WriteFile(mutated, []byte(strings.Replace(string(original), m.from, m.to, 1)), 0o600); err != nil {
		t.Fatal(err)
	}
	overlay := struct {
		Replace map[string]string `json:"Replace"`
	}{Replace: map[string]string{src: mutated}}
	overlayPath := filepath.Join(dir, "overlay.json")
	data, _ := json.Marshal(overlay)
	if err := os.WriteFile(overlayPath, data, 0o600); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 120*time.Second)
	defer cancel()
	cmd := exec.CommandContext(ctx, "go", "test", "-overlay", overlayPath, "./internal/transcode", "-run", "^"+m.detector+"$", "-count=1")
	cmd.Dir = root
	out, err := cmd.CombinedOutput()
	if err != nil && (strings.Contains(string(out), "build failed") || strings.Contains(string(out), "overlay")) {
		t.Fatalf("mutation %s did not compile: %v\n%s", m.name, err, out)
	}
	return string(out), err != nil
}

func TestIntegrationProductionMutationHarness(t *testing.T) {
	if !*integrationFlag {
		return
	}
	for _, m := range a1ProductionMutations() {
		t.Run(m.name, func(t *testing.T) {
			out, caught := runProductionMutation(t, m)
			if !caught {
				t.Fatalf("production mutation %s not caught by %s (%s):\n%s", m.name, m.detector, m.detectorID, out)
			}
			t.Logf("production mutation %s caught by %s (%s)", m.name, m.detector, m.detectorID)
		})
	}
}
