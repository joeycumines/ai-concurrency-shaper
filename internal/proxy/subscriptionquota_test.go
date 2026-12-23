package proxy

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"reflect"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/joeycumines/ai-concurrency-shaper/internal/auth"
	"github.com/joeycumines/ai-concurrency-shaper/internal/metrics"
)

type quotaRecorder struct {
	mu      sync.Mutex
	reports []metrics.SubscriptionQuota
	sources []string
}

func (q *quotaRecorder) ObserveSubscriptionQuota(report metrics.SubscriptionQuota, source string) {
	q.mu.Lock()
	defer q.mu.Unlock()
	q.reports = append(q.reports, report)
	q.sources = append(q.sources, source)
}

func (q *quotaRecorder) snapshot() ([]metrics.SubscriptionQuota, []string) {
	q.mu.Lock()
	defer q.mu.Unlock()
	return append([]metrics.SubscriptionQuota(nil), q.reports...), append([]string(nil), q.sources...)
}

func TestParseSubscriptionQuotaHeaders(t *testing.T) {
	now := time.Unix(1_700_000_000, 0)
	header := http.Header{}
	for name, value := range map[string]string{
		"x-codex-plan-type":                   "pro",
		"x-codex-active-limit":                "codex",
		"x-codex-primary-used-percent":        "14.5",
		"x-codex-primary-window-minutes":      "300",
		"x-codex-primary-reset-after-seconds": "120",
		"x-codex-secondary-used-percent":      "6",
		"x-codex-secondary-window-minutes":    "10080",
		"x-codex-secondary-reset-at":          "1700003600",
		"x-codex-credits-has-credits":         "True",
		"x-codex-credits-unlimited":           "false",
		"x-codex-credits-balance":             "42.50",
	} {
		header.Set(name, value)
	}
	want := metrics.SubscriptionQuota{
		Plan:       "pro",
		Active:     "codex",
		Primary:    metrics.SubscriptionWindow{Known: true, UsedPercent: 14.5, WindowMinutes: 300, ResetAt: now.Add(120 * time.Second)},
		Secondary:  metrics.SubscriptionWindow{Known: true, UsedPercent: 6, WindowMinutes: 10080, ResetAt: time.Unix(1_700_003_600, 0)},
		Credits:    metrics.SubscriptionCredits{Known: true, HasCredits: true, Balance: 42.5},
		ObservedAt: now,
	}
	if got := parseSubscriptionQuotaHeaders(header, now); !reflect.DeepEqual(got, want) {
		t.Fatalf("quota = %+v, want %+v", got, want)
	}
}

func TestParseSubscriptionQuotaHeadersIgnoresMalformedValues(t *testing.T) {
	now := time.Unix(1_700_000_000, 0)
	header := http.Header{}
	header.Set("x-codex-primary-used-percent", "not-a-number")
	header.Set("x-codex-primary-window-minutes", "-1")
	header.Set("x-codex-primary-reset-at", "0")
	header.Set("x-codex-secondary-used-percent", "101")
	header.Set("x-codex-secondary-reset-after-seconds", "-5")
	if got := parseSubscriptionQuotaHeaders(header, now); got.Primary.Known || got.Secondary.Known || got.Credits.Known {
		t.Fatalf("malformed headers produced %+v", got)
	}
}

func TestParseCodexRateLimits(t *testing.T) {
	now := time.Unix(1_700_000_000, 0)
	raw := []byte(`{"type":"codex.rate_limits","plan_type":"pro","rate_limits":{"limit_id":"codex",` +
		`"primary":{"used_percent":14.5,"window_minutes":300,"resets_at":1700003600},` +
		`"secondary":{"used_percent":6.2,"limit_window_seconds":604800}},` +
		`"credits":{"has_credits":false,"unlimited":true,"balance":"0"}}`)
	got, ok := parseCodexRateLimits(raw, now)
	if !ok {
		t.Fatal("rate-limit frame was not recognized")
	}
	want := metrics.SubscriptionQuota{
		Plan:       "pro",
		Active:     "codex",
		Primary:    metrics.SubscriptionWindow{Known: true, UsedPercent: 14.5, WindowMinutes: 300, ResetAt: time.Unix(1_700_003_600, 0)},
		Secondary:  metrics.SubscriptionWindow{Known: true, UsedPercent: 6.2, WindowMinutes: 10080},
		Credits:    metrics.SubscriptionCredits{Known: true, Unlimited: true},
		ObservedAt: now,
	}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("quota = %+v, want %+v", got, want)
	}
	if _, ok := parseCodexRateLimits([]byte(`{"type":"response.completed"}`), now); ok {
		t.Fatal("a non rate-limit frame was accepted")
	}
	// An explicit null (or empty object) window carries nothing: it must stay
	// unknown so it can never clobber retained state with fabricated zeros.
	if got := parseInBandWindow(json.RawMessage("null")); got.Known {
		t.Fatalf("null window = %+v, want unknown", got)
	}
	if got := parseInBandWindow(json.RawMessage("{}")); got.Known {
		t.Fatalf("empty window = %+v, want unknown", got)
	}
	if got := parseInBandCredits(json.RawMessage("null")); got.Known {
		t.Fatalf("null credits = %+v, want unknown", got)
	}
	if got := parseInBandCredits(json.RawMessage("{}")); got.Known {
		t.Fatalf("empty credits = %+v, want unknown", got)
	}
	if got := parseInBandCredits(json.RawMessage(`{"has_credits":false,"unlimited":false}`)); !got.Known {
		t.Fatalf("a real all-false credits report = %+v, want known", got)
	}
}

func TestSubscriptionTransportObservesHeaderQuota(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("x-codex-primary-used-percent", "80")
		w.Header().Set("x-codex-primary-window-minutes", "300")
		_, _ = w.Write([]byte(`{}`))
	}))
	defer server.Close()
	recorder := &quotaRecorder{}
	transport := &subscriptionTransport{inner: server.Client().Transport, quota: recorder}
	req, err := http.NewRequestWithContext(auth.WithSubscriptionRouting(t.Context(), auth.SubscriptionRouting{Scope: "owner"}), "POST", server.URL, strings.NewReader(`{}`))
	if err != nil {
		t.Fatal(err)
	}
	resp, err := transport.RoundTrip(req)
	if err != nil {
		t.Fatal(err)
	}
	_ = resp.Body.Close()
	reports, sources := recorder.snapshot()
	if len(reports) != 1 || sources[0] != "header" || !reports[0].Primary.Known || reports[0].Primary.UsedPercent != 80 {
		t.Fatalf("reports = %+v sources = %v", reports, sources)
	}
}

func TestSubscriptionSocketObservesStreamQuota(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		peer := acceptSocket(t, w, r)
		if peer == nil {
			return
		}
		defer peer.close()
		if peer.read() == nil {
			return
		}
		if !peer.write(`{"type":"response.completed","response":{"id":"warm"}}`) {
			return
		}
		if peer.read() == nil {
			return
		}
		if !peer.write(`{"type":"codex.rate_limits","plan_type":"plus","rate_limits":{"primary":{"used_percent":25,"window_minutes":300}}}`) ||
			!peer.write(`{"type":"response.completed","response":{"id":"r1","output":[]}}`) {
			return
		}
		peer.release()
	}))
	defer server.Close()
	recorder := &quotaRecorder{}
	key := auth.SubscriptionRouting{Scope: "owner", Session: "session", Turn: "turn", Revision: "revision", WebSocket: true}
	transport := &subscriptionTransport{inner: server.Client().Transport, quota: recorder}
	if _, err := sendSubscription(t, transport, server.URL, socketRequest, key); err != nil {
		t.Fatal(err)
	}
	reports, sources := recorder.snapshot()
	if len(reports) != 1 || sources[0] != "stream" || reports[0].Plan != "plus" || reports[0].Primary.UsedPercent != 25 {
		t.Fatalf("reports = %+v sources = %v", reports, sources)
	}
}
