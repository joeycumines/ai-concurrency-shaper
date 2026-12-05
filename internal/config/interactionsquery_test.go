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

func TestDefaultInteractionsQueryLossDoesNotForwardClientParameter(t *testing.T) {
	cfg, err := Parse([]string{
		"-upstream", "https://upstream.example?beta=operator&api-version=pinned",
		"-transcode-route", "responses@/v1/responses=interactions@/v1beta/interactions",
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := cfg.ResolveAndValidate(); err != nil {
		t.Fatal(err)
	}
	mapping := cfg.Providers[0].TranscodeMappings()[0].Mapping
	base, err := url.Parse("https://upstream.example?beta=operator&api-version=pinned")
	if err != nil {
		t.Fatal(err)
	}
	var received *url.URL
	h := transcode.NewTranscodeHandler(transcode.HandlerConfig{Mapping: mapping, Upstream: base}, func(r *http.Request) (*http.Response, error) {
		received = r.URL
		return &http.Response{
			StatusCode: http.StatusBadRequest, Header: http.Header{"Content-Type": {"application/json"}},
			Body: io.NopCloser(strings.NewReader(`{"error":{"code":"invalid_argument","message":"fixture"}}`)),
		}, nil
	}, nil)
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest(http.MethodPost, "/v1/responses?beta=client", strings.NewReader(`{"model":"m","input":"hi"}`)))
	if received == nil {
		t.Fatalf("upstream not reached: %d %s", rec.Code, rec.Body)
	}
	if got := received.Query()["beta"]; len(got) != 1 || got[0] != "operator" || received.Query().Get("api-version") != "pinned" {
		t.Fatalf("reported query loss must preserve only configured parameters: %s", received)
	}
}
