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
		Primary:    metrics.SubscriptionWindow{Known: true, UsedPercent: 14.5, WindowMinutes: 300, ResetAt: now.Add(120 * time.Second)},
		Secondary:  metrics.SubscriptionWindow{Known: true, UsedPercent: 6, WindowMinutes: 10080, ResetAt: time.Unix(1_700_003_600, 0)},
		Credits:    metrics.SubscriptionCredits{Known: true, HasCredits: true, BalanceKnown: true, Balance: 42.5},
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
	header.Set("x-codex-secondary-used-percent", "-1")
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
		Primary:    metrics.SubscriptionWindow{Known: true, UsedPercent: 14.5, WindowMinutes: 300, ResetAt: time.Unix(1_700_003_600, 0)},
		Secondary:  metrics.SubscriptionWindow{Known: true, UsedPercent: 6.2, WindowMinutes: 10080},
		Credits:    metrics.SubscriptionCredits{Known: true, Unlimited: true, BalanceKnown: true},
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

// TestSubscriptionQuotaPercentage proves a finite percentage above 100 reads as
// exhausted, while a window whose percentage is absent, negative or not finite
// is never published as unused, even when its other members are valid.
func TestSubscriptionQuotaPercentage(t *testing.T) {
	now := time.Unix(1_700_000_000, 0)
	for _, tc := range []struct {
		percent string
		want    float64
		known   bool
	}{
		{percent: "100", want: 100, known: true},
		{percent: "104.5", want: 100, known: true},
		{percent: "-0.5"},
		{percent: "NaN"},
		{percent: "Inf"},
		{percent: ""},
	} {
		header := http.Header{}
		header.Set("x-codex-primary-used-percent", tc.percent)
		header.Set("x-codex-primary-window-minutes", "300")
		header.Set("x-codex-primary-reset-after-seconds", "60")
		if got := parseSubscriptionQuotaHeaders(header, now).Primary; got.Known != tc.known || got.UsedPercent != tc.want {
			t.Errorf("header percentage %q = %+v, want %v (known %v)", tc.percent, got, tc.want, tc.known)
		}
	}
	for _, tc := range []struct {
		raw   string
		want  float64
		known bool
	}{
		{raw: `{"used_percent":104.5,"window_minutes":300}`, want: 100, known: true},
		{raw: `{"used_percent":-0.5,"window_minutes":300}`},
		{raw: `{"window_minutes":300,"resets_at":1700003600}`},
	} {
		if got := parseInBandWindow(json.RawMessage(tc.raw)); got.Known != tc.known || got.UsedPercent != tc.want {
			t.Errorf("in-band window %s = %+v, want %v (known %v)", tc.raw, got, tc.want, tc.known)
		}
	}
}

// TestSubscriptionCreditBalance proves only a finite non-negative balance is
// known, and that a report without one keeps its flags.
func TestSubscriptionCreditBalance(t *testing.T) {
	for _, tc := range []struct {
		balance string
		want    float64
		known   bool
	}{
		{balance: "0", known: true},
		{balance: "12.5", want: 12.5, known: true},
		{balance: "Inf"},
		{balance: "NaN"},
		{balance: "-5"},
		{balance: "many"},
		{balance: ""},
	} {
		want := metrics.SubscriptionCredits{Known: true, HasCredits: true, BalanceKnown: tc.known, Balance: tc.want}
		header := http.Header{}
		header.Set("x-codex-credits-has-credits", "True")
		header.Set("x-codex-credits-balance", tc.balance)
		if got := parseQuotaCredits(header); got != want {
			t.Errorf("header balance %q = %+v, want %+v", tc.balance, got, want)
		}
		if got := parseInBandCredits(json.RawMessage(`{"has_credits":true,"balance":"` + tc.balance + `"}`)); got != want {
			t.Errorf("in-band balance %q = %+v, want %+v", tc.balance, got, want)
		}
	}
	for raw, want := range map[string]metrics.SubscriptionCredits{
		`{"has_credits":true}`:                {Known: true, HasCredits: true},
		`{"has_credits":true,"balance":null}`: {Known: true, HasCredits: true},
		`{"has_credits":true,"balance":-5}`:   {Known: true, HasCredits: true},
		`{"has_credits":true,"balance":7.25}`: {Known: true, HasCredits: true, BalanceKnown: true, Balance: 7.25},
	} {
		if got := parseInBandCredits(json.RawMessage(raw)); got != want {
			t.Errorf("in-band credits %s = %+v, want %+v", raw, got, want)
		}
	}
	header := http.Header{}
	header.Set("x-codex-credits-balance", "many")
	if got := parseQuotaCredits(header); got.Known {
		t.Errorf("an unusable balance alone = %+v, want unknown credits", got)
	}
}

// TestSubscriptionQuotaPlanIsDisplaySafe proves the upstream-supplied plan name
// cannot carry terminal control characters or grow without bound.
func TestSubscriptionQuotaPlanIsDisplaySafe(t *testing.T) {
	now := time.Unix(1_700_000_000, 0)
	for raw, want := range map[string]string{
		"plus":                       "plus",
		"plus\x1b[31m\nX\u202eY\x7f": "plus[31mXY",
		strings.Repeat("é", 100):     strings.Repeat("é", 32),
		"\x1b\r\n":                   "",
	} {
		// Set in place: a real client would refuse to send such a header, but
		// the parser must not depend on that.
		header := http.Header{"X-Codex-Plan-Type": {raw}}
		if got := parseSubscriptionQuotaHeaders(header, now).Plan; got != want {
			t.Errorf("header plan %q = %q, want %q", raw, got, want)
		}
		frame, err := json.Marshal(map[string]any{"type": "codex.rate_limits", "plan_type": raw})
		if err != nil {
			t.Fatal(err)
		}
		report, usable := parseCodexRateLimits(frame, now)
		if report.Plan != want || usable != (want != "") {
			t.Errorf("in-band plan %q = %q (usable %v), want %q", raw, report.Plan, usable, want)
		}
	}
}

// TestSubscriptionQuotaRejectsAbsurdPeriods proves a window length or countdown
// too large to be a quota period is dropped instead of overflowing.
func TestSubscriptionQuotaRejectsAbsurdPeriods(t *testing.T) {
	now := time.Unix(1_700_000_000, 0)
	const huge = "9223372036854775807"
	header := http.Header{}
	header.Set("x-codex-primary-used-percent", "50")
	header.Set("x-codex-primary-window-minutes", huge)
	header.Set("x-codex-primary-reset-after-seconds", huge)
	want := metrics.SubscriptionWindow{Known: true, UsedPercent: 50}
	if got := parseSubscriptionQuotaHeaders(header, now).Primary; got != want {
		t.Errorf("header window = %+v, want %+v", got, want)
	}
	for _, raw := range []string{
		`{"used_percent":50,"window_minutes":` + huge + `}`,
		`{"used_percent":50,"limit_window_seconds":` + huge + `}`,
	} {
		if got := parseInBandWindow(json.RawMessage(raw)); got != want {
			t.Errorf("in-band window %s = %+v, want %+v", raw, got, want)
		}
	}
}

// TestSubscriptionRefusedUpgradeReportsQuotaAndDropsAffinity proves a refused
// WebSocket upgrade is observed like a refused HTTP attempt: its quota headers
// reach the metrics and its sticky routing state is not replayed.
func TestSubscriptionRefusedUpgradeReportsQuotaAndDropsAffinity(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("X-Codex-Primary-Used-Percent", "100")
		w.WriteHeader(http.StatusTooManyRequests)
	}))
	defer server.Close()
	collector := metrics.NewCollector()
	transport := &subscriptionTransport{inner: server.Client().Transport, quota: collector}
	key := auth.SubscriptionRouting{Scope: "owner", Session: "session", Turn: "turn", Revision: "revision", WebSocket: true}
	transport.affinity(key, "stale")
	if _, err := sendSubscription(t, transport, server.URL, socketRequest, key); err != nil {
		t.Fatal(err)
	}
	if primary := collector.Snapshot().SubscriptionQuota.Primary; !primary.Known || primary.UsedPercent != 100 {
		t.Errorf("primary quota = %+v, want 100 percent used", primary)
	}
	if state := transport.affinity(key, ""); state != "" {
		t.Errorf("a refused upgrade's turn state was retained: %q", state)
	}
}

// TestSocketFingerprintKeepsReferenceIdentity proves two references to
// different stored items never read as the same acknowledged history.
func TestSocketFingerprintKeepsReferenceIdentity(t *testing.T) {
	first, ok := socketFingerprint([]byte(`{"type":"item_reference","id":"msg_1"}`))
	second, ok2 := socketFingerprint([]byte(`{"type":"item_reference","id":"msg_2"}`))
	if !ok || !ok2 || first == second {
		t.Fatalf("fingerprints %x and %x (ok %v, %v), want distinct", first, second, ok, ok2)
	}
}
