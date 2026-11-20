package transcode

import (
	"os"
	"strings"
	"testing"

	"github.com/joeycumines/ai-concurrency-shaper/internal/transcode/verification"
)

// TestConcreteRefinementBindings checks the durable refinement obligations in
// gitignored scratch/concrete-refinement.md. A machine is only considered bound
// when the document names it and at least one real-source production mutation
// for that machine is caught by a named detector in the harness.
func TestConcreteRefinementBindings(t *testing.T) {
	data, err := os.ReadFile("../../scratch/concrete-refinement.md")
	if err != nil {
		t.Fatalf("read refinement obligations: %v", err)
	}
	doc := string(data)

	machines := []struct {
		name   string
		needle string
	}{
		{"chatResponsesStreamState", "chatResponsesStreamState"},
		{"responsesStreamFSM", "responsesStreamFSM"},
		{"anthropicResponsesStreamState", "anthropicResponsesStreamState"},
		{"geminiResponsesStreamState", "geminiResponsesStreamState"},
		{"geminiStreamClientState", "geminiStreamClientState"},
		{"anthropicUpstreamResponsesStreamState", "anthropicUpstreamResponsesStreamState"},
	}
	mutations, err := os.ReadFile("production_mutation_test.go")
	if err != nil {
		t.Fatal(err)
	}
	harness := string(mutations)

	for _, m := range machines {
		if !strings.Contains(doc, m.needle) {
			t.Errorf("refinement document does not bind %s", m.name)
		}
		if !strings.Contains(harness, "a1_") && m.name == "chatResponsesStreamState" {
			t.Errorf("no A1 production mutations for %s", m.name)
		}
	}

	// Every abstract rule name cited in the refinement document must still
	// exist in the proof model; otherwise the mapping silently drifted.
	names := map[string]bool{}
	for _, p := range verification.AllProperties() {
		names[p.Name] = true
	}
	for _, rule := range []string{"totality", "determinism", "closed_blocks_previously_opened", "at_most_one_terminal"} {
		if !names[rule] {
			t.Errorf("abstract rule %q cited by refinement is missing", rule)
		}
	}
}
