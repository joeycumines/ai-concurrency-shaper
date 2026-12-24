package proxy

import (
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/joeycumines/ai-concurrency-shaper/internal/auth"
	"github.com/joeycumines/ai-concurrency-shaper/internal/metrics"
	"github.com/joeycumines/ai-concurrency-shaper/internal/queue"
	"github.com/joeycumines/ai-concurrency-shaper/internal/route"
	"github.com/joeycumines/ai-concurrency-shaper/internal/transcode"
)

func nativeAuthTestProxy(t *testing.T, policy *auth.AuthPolicy, upstreamURL *url.URL) *Proxy {
	t.Helper()
	pat, err := route.Parse("POST /v1/responses")
	if err != nil {
		t.Fatal(err)
	}
	p, err := New(
		WithUpstream(upstreamURL),
		WithMatcher(route.NewMatcher([]route.Pattern{pat})),
		WithLimiter(queue.NewLimiterWithCooldown(1, 0)),
		WithMetrics(metrics.NewCollector()),
		WithAuthPolicy(policy),
		WithNativeRoutes(NativeRoute{
			RouteKey: transcode.RouteKey{Method: http.MethodPost, Path: "/v1/responses"},
			Protocol: transcode.NativeResponses,
			Provider: "native-auth-test",
			ModelMap: transcode.ModelMap{Exact: map[string]transcode.ModelMapping{
				"model-native": {
					ClientModel: "model-native", UpstreamModel: "wire-model",
					ClientResponseModel: "model-native", Via: transcode.NativeResponses,
				},
			}},
		}),
	)
	if err != nil {
		t.Fatal(err)
	}
	return p
}

// TestNativeGatewayAuthFailureFailsClosed proves a native request whose
// gateway inference credential is missing or invalid is refused locally with a
// sanitized 502 and never forwarded, so the raw gateway token and cookies
// cannot leak upstream.
func TestNativeGatewayAuthFailureFailsClosed(t *testing.T) {
	var requests atomic.Int32
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		requests.Add(1)
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"ok":true}`))
	}))
	defer upstream.Close()
	upstreamURL, err := url.Parse(upstream.URL)
	if err != nil {
		t.Fatal(err)
	}
	source, err := auth.NewChatGPTSource(auth.ChatGPTConfig{
		Profile:                auth.ChatGPTCodex,
		GatewayInferenceHeader: "X-Inference-Authorization",
	})
	if err != nil {
		t.Fatal(err)
	}
	p := nativeAuthTestProxy(t, &auth.AuthPolicy{Mode: auth.AuthBearer, Secret: source}, upstreamURL)
	rec := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodPost, "/v1/responses",
		strings.NewReader(`{"model":"model-native","input":"hi"}`))
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("X-Inference-Authorization", "Bearer not-a-jwt")
	req.Header.Set("Cookie", "session=secret")
	req.Header.Set("Authorization", "Bearer client-token")
	p.ServeHTTP(rec, req)
	if rec.Code != http.StatusBadGateway {
		t.Fatalf("status = %d, want 502; body = %s", rec.Code, rec.Body.String())
	}
	body := rec.Body.String()
	if !strings.Contains(body, "upstream authentication failed") || !strings.Contains(body, `"type":"api_error"`) {
		t.Fatalf("body = %s, want a sanitized api_error", body)
	}
	for _, secret := range []string{"not-a-jwt", "session=secret", "client-token"} {
		if strings.Contains(body, secret) {
			t.Fatalf("client error leaked %q: %s", secret, body)
		}
	}
	if requests.Load() != 0 {
		t.Fatalf("upstream received %d requests, want 0", requests.Load())
	}
}

// TestNativeStoredCredentialFailureFailsClosed proves a native request fails
// locally with the sanitized 502 when the stored subscription credential file
// disappears after construction, instead of forwarding unauthenticated.
func TestNativeStoredCredentialFailureFailsClosed(t *testing.T) {
	var requests atomic.Int32
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		requests.Add(1)
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"ok":true}`))
	}))
	defer upstream.Close()
	upstreamURL, err := url.Parse(upstream.URL)
	if err != nil {
		t.Fatal(err)
	}
	credentialPath := filepath.Join(t.TempDir(), "credential.json")
	document := []byte(`{"auth_mode":"chatgpt","tokens":{"access_token":"e30.eyJzdWIiOiJ1c2VyIiwiZXhwIjo0MTAyNDQ0ODAwLCJodHRwczovL2FwaS5vcGVuYWkuY29tL2F1dGgiOnsiY2hhdGdwdF9hY2NvdW50X2lkIjoiYWNjdCIsImNoYXRncHRfdXNlcl9pZCI6InVzZXIifX0.test","refresh_token":"rt"}}`)
	if err := os.WriteFile(credentialPath, document, 0o600); err != nil {
		t.Fatal(err)
	}
	source, err := auth.NewChatGPTSource(auth.ChatGPTConfig{Profile: auth.ChatGPTCodex, CredentialFile: credentialPath})
	if err != nil {
		t.Fatal(err)
	}
	p := nativeAuthTestProxy(t, &auth.AuthPolicy{Mode: auth.AuthBearer, Secret: source}, upstreamURL)
	if err := os.Remove(credentialPath); err != nil {
		t.Fatal(err)
	}
	rec := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodPost, "/v1/responses",
		strings.NewReader(`{"model":"model-native","input":"hi"}`))
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Cookie", "session=secret")
	p.ServeHTTP(rec, req)
	if rec.Code != http.StatusBadGateway {
		t.Fatalf("status = %d, want 502; body = %s", rec.Code, rec.Body.String())
	}
	if strings.Contains(rec.Body.String(), credentialPath) || strings.Contains(rec.Body.String(), "session=secret") {
		t.Fatalf("client error leaked local detail: %s", rec.Body.String())
	}
	if !strings.Contains(rec.Body.String(), "upstream authentication failed") {
		t.Fatalf("body = %s, want a sanitized authentication error", rec.Body.String())
	}
	if requests.Load() != 0 {
		t.Fatalf("upstream received %d requests, want 0", requests.Load())
	}
}
