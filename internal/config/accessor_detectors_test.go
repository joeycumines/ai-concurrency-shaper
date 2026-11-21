package config

import (
	"testing"

	"github.com/joeycumines/ai-concurrency-shaper/internal/transcode"
)

func TestConfigAccessorDetectors(t *testing.T) {
	p := &Provider{opencodePreset: transcode.OpencodePreset{Provider: "test"}}
	if got := p.OpencodePreset(); got.Provider != "test" {
		t.Fatalf("OpencodePreset = %+v", got)
	}
	pos, neg, err := parseClientQuery([]string{"beta", "!experimental"})
	if err != nil {
		t.Fatal(err)
	}
	if _, ok := pos["beta"]; !ok {
		t.Fatalf("parseClientQuery positives = %v", pos)
	}
	if _, ok := neg["experimental"]; !ok {
		t.Fatalf("parseClientQuery negated = %v", neg)
	}
}
