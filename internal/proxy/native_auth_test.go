package proxy

import (
	"context"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/joeycumines/ai-concurrency-shaper/internal/auth"
	"github.com/joeycumines/ai-concurrency-shaper/internal/journal"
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

// cancelOnRequestSecretSource succeeds during construction (the freeze
// probe) and cancels the caller's request context on the request lookup.
type cancelOnRequestSecretSource struct {
	calls  atomic.Int32
	cancel context.CancelFunc
}

func (s *cancelOnRequestSecretSource) Secret(ctx context.Context) (string, error) {
	if s.calls.Add(1) == 1 {
		return "token", nil
	}
	if s.cancel != nil {
		s.cancel()
	}
	return "", ctx.Err()
}

func (*cancelOnRequestSecretSource) Invalidate(string) {}

func (s *cancelOnRequestSecretSource) Reacquire(ctx context.Context, _ string) (string, error) {
	return s.Secret(ctx)
}

// fullDuplexRecorder lets the queue-comment commit write before the native
// request body is consumed.
type fullDuplexRecorder struct{ *httptest.ResponseRecorder }

func (*fullDuplexRecorder) EnableFullDuplex() error { return nil }

// TestNativeCancelledAuthFailureIsAborted proves a credential lookup cancelled
// before any upstream attempt marks the exchange aborted (journal Aborted,
// ResponseComplete unset, aborted metric), on both the plain and committed
// queue-comment paths.
func TestNativeCancelledAuthFailureIsAborted(t *testing.T) {
	var upstreamRequests atomic.Int32
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		upstreamRequests.Add(1)
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"ok":true}`))
	}))
	defer upstream.Close()
	upstreamURL, err := url.Parse(upstream.URL)
	if err != nil {
		t.Fatal(err)
	}
	for _, committed := range []bool{false, true} {
		name := "plain"
		if committed {
			name = "queue-comments"
		}
		t.Run(name, func(t *testing.T) {
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			source := &cancelOnRequestSecretSource{cancel: cancel}
			pat, err := route.Parse("POST /v1/responses")
			if err != nil {
				t.Fatal(err)
			}
			j := journal.New(16, 1<<16)
			met := metrics.NewCollector()
			opts := []Option{
				WithUpstream(upstreamURL),
				WithMatcher(route.NewMatcher([]route.Pattern{pat})),
				WithLimiter(queue.NewLimiterWithCooldown(1, 0)),
				WithMetrics(met),
				WithJournal(j),
				WithAuthPolicy(&auth.AuthPolicy{Mode: auth.AuthBearer, Secret: source}),
				WithNativeRoutes(NativeRoute{
					RouteKey: transcode.RouteKey{Method: http.MethodPost, Path: "/v1/responses"},
					Protocol: transcode.NativeResponses,
					Provider: "native-cancel-auth",
					ModelMap: transcode.ModelMap{Exact: map[string]transcode.ModelMapping{
						"model-native": {
							ClientModel: "model-native", UpstreamModel: "wire-model",
							ClientResponseModel: "model-native", Via: transcode.NativeResponses,
						},
					}},
				}),
			}
			if committed {
				opts = append(opts, WithQueueComments(10*time.Millisecond), WithQueueTimeout(10*time.Second))
			}
			p, err := New(opts...)
			if err != nil {
				t.Fatal(err)
			}
			var rec *httptest.ResponseRecorder
			var writer http.ResponseWriter
			if committed {
				fd := &fullDuplexRecorder{ResponseRecorder: httptest.NewRecorder()}
				rec = fd.ResponseRecorder
				writer = fd
			} else {
				rec = httptest.NewRecorder()
				writer = rec
			}
			req := httptest.NewRequest(http.MethodPost, "/v1/responses",
				strings.NewReader(`{"model":"model-native","input":"hi"}`)).WithContext(ctx)
			req.Header.Set("Content-Type", "application/json")
			if committed {
				req.Header.Set("Accept", "text/event-stream")
			}
			p.ServeHTTP(writer, req)
			if upstreamRequests.Load() != 0 {
				t.Fatalf("upstream received %d requests, want 0", upstreamRequests.Load())
			}
			entries := j.Entries()
			if len(entries) != 1 {
				t.Fatalf("journal entries = %d, want 1", len(entries))
			}
			if !entries[0].Aborted {
				t.Fatalf("cancelled auth exchange journal Aborted = false (status %d, response complete %v)",
					entries[0].StatusCode, !entries[0].Timing.ResponseComplete.IsZero())
			}
			if !entries[0].Timing.ResponseComplete.IsZero() {
				t.Fatalf("cancelled auth exchange set ResponseComplete: %v", entries[0].Timing.ResponseComplete)
			}
			if snap := met.Snapshot(); snap.TotalAborted != 1 || snap.TotalProxied != 0 {
				t.Fatalf("metrics TotalAborted=%d TotalProxied=%d, want 1/0", snap.TotalAborted, snap.TotalProxied)
			}
		})
	}
}
