package transcode

import (
	"strings"
	"testing"
)

// Narrow behavioral detector for loss registry, policy and report behavior.
func TestLossRegistryPolicyReportBehavior(t *testing.T) {
	keys := RegisteredLossKeys()
	if len(keys) == 0 {
		t.Fatal("no registered loss keys")
	}
	seen := map[Feature]bool{}
	for _, key := range keys {
		if seen[key] {
			t.Fatalf("key %s is registered twice", key)
		}
		seen[key] = true
		if LossKeyDescription(key) == "" {
			t.Fatalf("key %s has no description", key)
		}
		if parsed, err := ParseLossFeatures(string(key)); err != nil || len(parsed) != 1 {
			t.Fatalf("ParseLossFeatures(%s): %v %v", key, parsed, err)
		}
	}
	if _, err := ParseLossFeatures("not_a_real_key"); err == nil {
		t.Fatal("unknown loss key accepted")
	}
	strict := StrictLossPolicy()
	if strict.Allows(keys[0]) {
		t.Fatal("strict policy allows a loss")
	}
	if err := strict.refusal(keys[0], "path"); err == nil {
		t.Fatal("strict policy did not refuse")
	}
	permissive := LossPolicy{Allowed: map[Feature]struct{}{keys[0]: {}}}
	if !permissive.Allows(keys[0]) {
		t.Fatal("permissive policy refused an allowed loss")
	}
	var report ConversionReport
	if err := report.Lose(permissive, keys[0], "path", "detail"); err != nil {
		t.Fatalf("Lose: %v", err)
	}
	if !reportHasAny(&report, keys[0]) {
		t.Fatal("Lose did not record the entry")
	}
	mark := report.mark()
	if err := report.Note(keys[0], "path", "note detail"); err != nil {
		t.Fatalf("Note: %v", err)
	}
	report.restore(mark)
	if len(report.Losses) != 1 {
		t.Fatalf("restore did not roll back the note: %d entries", len(report.Losses))
	}
	var other ConversionReport
	if err := other.Note(keys[1], "p", "d"); err != nil {
		t.Fatal(err)
	}
	report.absorb(other)
	if !reportHasAny(&report, keys[1]) {
		t.Fatal("absorb did not merge entries")
	}
	if !strings.Contains(overflowDetail(3), "3") {
		t.Fatal("overflowDetail lost the count")
	}
}
