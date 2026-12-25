package proxy

import (
	"encoding/base64"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/joeycumines/ai-concurrency-shaper/internal/auth"
	"github.com/joeycumines/ai-concurrency-shaper/internal/metrics"
	"github.com/joeycumines/ai-concurrency-shaper/internal/queue"
	"github.com/joeycumines/ai-concurrency-shaper/internal/route"
	"github.com/joeycumines/ai-concurrency-shaper/internal/transcode"
)

// subscriptionAuthPolicy returns a provider auth policy backed by a stored
// ChatGPT subscription credential.
func subscriptionAuthPolicy(t *testing.T) *auth.AuthPolicy {
	t.Helper()
	claims := base64.RawURLEncoding.EncodeToString([]byte(
		`{"sub":"user-1","https://api.openai.com/auth":{"chatgpt_account_id":"acct","chatgpt_user_id":"user-1"}}`))
	path := filepath.Join(t.TempDir(), "auth.json")
	document := `{"auth_mode":"chatgpt","tokens":{"access_token":"e30.` + claims + `.test"}}`
	if err := os.WriteFile(path, []byte(document), 0o600); err != nil {
		t.Fatal(err)
	}
	source, err := auth.NewChatGPTSource(auth.ChatGPTConfig{Profile: auth.ChatGPTCodex, CredentialFile: path})
	if err != nil {
		t.Fatal(err)
	}
	return &auth.AuthPolicy{Mode: auth.AuthBearer, Secret: source}
}

// TestNativeSubscriptionSearchScrubsCacheControls proves the search endpoint
// on a subscription mount never receives the Responses-only cache controls,
// while every other member and the model rewrite are preserved.
func TestNativeSubscriptionSearchScrubsCacheControls(t *testing.T) {
	var received string
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		received = string(body)
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"output":"ok"}`))
	}))
	defer upstream.Close()
	target, err := url.Parse(upstream.URL)
	if err != nil {
		t.Fatal(err)
	}
	routeKey, err := transcode.NewRouteKey(http.MethodPost, "/alpha/search")
	if err != nil {
		t.Fatal(err)
	}
	p, err := New(
		WithUpstream(target),
		WithMatcher(route.NewMatcher(nil)),
		WithLimiter(queue.NewLimiterWithCooldown(1, 0)),
		WithMetrics(metrics.NewCollector()),
		WithAuthPolicy(subscriptionAuthPolicy(t)),
		WithNativeRoutes(NativeRoute{
			RouteKey: routeKey,
			Protocol: transcode.NativeResponses,
			ModelMap: transcode.ModelMap{AllowIdentity: true, Exact: map[string]transcode.ModelMapping{
				"model-search": {UpstreamModel: "wire-search", Via: transcode.NativeResponses},
			}},
			LossPolicy: transcode.LossPolicy{Allowed: map[transcode.Feature]struct{}{
				transcode.FeatureResponsesControls: {},
			}},
		}),
	)
	if err != nil {
		t.Fatal(err)
	}
	rec := httptest.NewRecorder()
	request := httptest.NewRequest(http.MethodPost, "/alpha/search",
		strings.NewReader(`{"model":"model-search","input":"query","prompt_cache_key":"cache","prompt_cache_retention":"24h"}`))
	p.ServeHTTP(rec, request)
	if rec.Code != http.StatusOK {
		t.Fatalf("status %d body %s", rec.Code, rec.Body.String())
	}
	for _, forbidden := range []string{"prompt_cache_key", "prompt_cache_retention"} {
		if strings.Contains(received, forbidden) {
			t.Errorf("%s reached the upstream: %s", forbidden, received)
		}
	}
	if !strings.Contains(received, `"model":"wire-search"`) || !strings.Contains(received, `"input":"query"`) {
		t.Errorf("unrelated members were not preserved: %s", received)
	}

	// Without a subscription credential the body is forwarded verbatim.
	upstreamPlain := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		received = string(body)
		_, _ = w.Write([]byte(`{"output":"ok"}`))
	}))
	defer upstreamPlain.Close()
	plain, err := url.Parse(upstreamPlain.URL)
	if err != nil {
		t.Fatal(err)
	}
	p, err = New(
		WithUpstream(plain),
		WithMatcher(route.NewMatcher(nil)),
		WithLimiter(queue.NewLimiterWithCooldown(1, 0)),
		WithMetrics(metrics.NewCollector()),
		WithNativeRoutes(NativeRoute{
			RouteKey: routeKey,
			Protocol: transcode.NativeResponses,
			ModelMap: transcode.ModelMap{AllowIdentity: true, Exact: map[string]transcode.ModelMapping{
				"model-search": {UpstreamModel: "wire-search", Via: transcode.NativeResponses},
			}},
		}),
	)
	if err != nil {
		t.Fatal(err)
	}
	rec = httptest.NewRecorder()
	request = httptest.NewRequest(http.MethodPost, "/alpha/search",
		strings.NewReader(`{"model":"model-search","prompt_cache_key":"cache"}`))
	p.ServeHTTP(rec, request)
	if rec.Code != http.StatusOK {
		t.Fatalf("plain status %d body %s", rec.Code, rec.Body.String())
	}
	if !strings.Contains(received, `"prompt_cache_key":"cache"`) {
		t.Errorf("a non-subscription mount lost the cache control: %s", received)
	}
}

// TestNativeSubscriptionSearchCacheControlLossIsPolicyGated proves the
// subscription-search cache-control rewrite is a default-approved loss that a
// denied policy refuses locally with a dialect error, never reaching upstream.
func TestNativeSubscriptionSearchCacheControlLossIsPolicyGated(t *testing.T) {
	var requests int
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		requests++
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"output":"ok"}`))
	}))
	defer upstream.Close()
	target, err := url.Parse(upstream.URL)
	if err != nil {
		t.Fatal(err)
	}
	routeKey, err := transcode.NewRouteKey(http.MethodPost, "/alpha/search")
	if err != nil {
		t.Fatal(err)
	}
	p, err := New(
		WithUpstream(target),
		WithMatcher(route.NewMatcher(nil)),
		WithLimiter(queue.NewLimiterWithCooldown(1, 0)),
		WithMetrics(metrics.NewCollector()),
		WithAuthPolicy(subscriptionAuthPolicy(t)),
		WithNativeRoutes(NativeRoute{
			RouteKey: routeKey,
			Protocol: transcode.NativeResponses,
			ModelMap: transcode.ModelMap{AllowIdentity: true, Exact: map[string]transcode.ModelMapping{
				"model-search": {UpstreamModel: "wire-search", Via: transcode.NativeResponses},
			}},
			LossPolicy: transcode.LossPolicy{Allowed: map[transcode.Feature]struct{}{}},
		}),
	)
	if err != nil {
		t.Fatal(err)
	}
	rec := httptest.NewRecorder()
	request := httptest.NewRequest(http.MethodPost, "/alpha/search",
		strings.NewReader(`{"model":"model-search","input":"query","prompt_cache_key":"cache"}`))
	p.ServeHTTP(rec, request)
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("status = %d, want 400 (denied responses_controls); body %s", rec.Code, rec.Body.String())
	}
	if !strings.Contains(rec.Body.String(), "responses_controls") {
		t.Fatalf("refusal body does not name the loss key: %s", rec.Body.String())
	}
	if requests != 0 {
		t.Fatalf("upstream received %d requests, want 0", requests)
	}
}
