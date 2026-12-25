package config

import (
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"

	"github.com/joeycumines/ai-concurrency-shaper/internal/transcode"
)

func TestResolveAndValidateRejectsHostlessUpstream(t *testing.T) {
	for _, upstream := range []string{"http://:8080", "https://"} {
		t.Run(upstream, func(t *testing.T) {
			cfg, err := Parse([]string{"-upstream=" + upstream})
			if err != nil {
				t.Fatalf("Parse: %v", err)
			}
			err = cfg.ResolveAndValidate()
			if err == nil || !strings.Contains(err.Error(), "hostname") {
				t.Fatalf("ResolveAndValidate error = %v, want missing hostname validation", err)
			}
		})
	}
}

func TestConfigCloseClearsResolvedServerConfigAndDerivedProviderNames(t *testing.T) {
	cfg, err := Parse([]string{
		"-rc-server-bind=127.0.0.1:0",
		"--provider=acme",
		"-upstream=https://acme.example.com",
		"-prefix=/acme",
		"--provider",
		"-upstream=https://api.anthropic.com",
		"-prefix=/claude",
		"--provider",
		"-upstream=https://api.openai.com",
		"-prefix=/openai",
	})
	if err != nil {
		t.Fatalf("Parse: %v", err)
	}
	if err := cfg.ResolveAndValidate(); err != nil {
		t.Fatalf("ResolveAndValidate: %v", err)
	}
	if cfg.Server.rcServerConfig == nil {
		t.Fatal("precondition: resolved server RC configuration is nil")
	}
	if got := cfg.Providers[1].Name; got != "anthropic" {
		t.Fatalf("precondition: derived provider name = %q, want anthropic", got)
	}
	if got := cfg.Providers[2].Name; got != "openai" {
		t.Fatalf("precondition: derived provider name = %q, want openai", got)
	}
	cfg.Providers[2].Name = "operator-chosen"

	cfg.Close()

	if cfg.Server.rcServerConfig != nil {
		t.Fatal("Close left resolved server RC configuration attached")
	}
	if got := cfg.Providers[1].Name; got != "" {
		t.Fatalf("Close left derived provider name %q attached", got)
	}
	if got := cfg.Providers[1].derivedName; got != "" {
		t.Fatalf("Close left derivedName %q attached", got)
	}
	if got := cfg.Providers[2].Name; got != "operator-chosen" {
		t.Fatalf("Close erased caller-assigned provider name %q", got)
	}
	if got := cfg.Providers[2].derivedName; got != "" {
		t.Fatalf("Close left stale derivedName %q attached", got)
	}
}

// TestRepeatedResolveKeepsReferenceStoreMetrics proves a store reused by a
// second resolve reports its gauges and operations through that resolve's
// server collector, exactly once.
func TestRepeatedResolveKeepsReferenceStoreMetrics(t *testing.T) {
	cfg, err := Parse([]string{
		"-upstream", "https://api.example.com",
		"-transcode-responses-messages",
		"-transcode-envelope-mode", "reference",
		"-transcode-envelope-store", "memory",
	})
	if err != nil {
		t.Fatal(err)
	}
	defer cfg.Close()
	for range 2 {
		if err := cfg.ResolveAndValidate(); err != nil {
			t.Fatal(err)
		}
	}
	const reply = `{"id":"msg_1","type":"message","role":"assistant","model":"m","content":[{"type":"thinking","thinking":"kept","signature":"opaque"},{"type":"text","text":"answer"}],"stop_reason":"end_turn","stop_sequence":null,"usage":{"input_tokens":1,"output_tokens":2}}`
	handler := transcode.NewTranscodeHandler(transcode.HandlerConfig{
		Mapping:  cfg.Providers[0].TranscodeMappings()[0].Mapping,
		Upstream: &url.URL{Scheme: "https", Host: "upstream.example"},
	}, func(*http.Request) (*http.Response, error) {
		return &http.Response{
			StatusCode: http.StatusOK,
			Header:     http.Header{"Content-Type": {"application/json"}},
			Body:       io.NopCloser(strings.NewReader(reply)),
		}, nil
	}, nil)
	rec := httptest.NewRecorder()
	handler.ServeHTTP(rec, httptest.NewRequest(http.MethodPost, "/v1/responses",
		strings.NewReader(`{"model":"m","input":"hi","max_output_tokens":64}`)))
	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d: %s", rec.Code, rec.Body)
	}
	snap := cfg.ServerCollector().Snapshot()
	if len(snap.ReferenceStores) != 1 || snap.ReferenceStores[0].Entries == 0 {
		t.Errorf("reference-store readings = %+v, want one store holding the sealed record", snap.ReferenceStores)
	}
	if len(snap.StoreOps) == 0 {
		t.Error("the reused store's operations reached no collector")
	}
}
