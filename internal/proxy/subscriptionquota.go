package proxy

import (
	"encoding/json"
	"math"
	"net/http"
	"strconv"
	"strings"
	"time"
	"unicode"

	"github.com/joeycumines/ai-concurrency-shaper/internal/metrics"
)

// SubscriptionQuotaObserver receives every vendor quota report a subscription
// mount observes. *metrics.Collector implements it.
type SubscriptionQuotaObserver interface {
	ObserveSubscriptionQuota(report metrics.SubscriptionQuota, source string)
}

const (
	// maxQuotaPlanRunes bounds the upstream-supplied plan name.
	maxQuotaPlanRunes = 32
	// maxQuotaSeconds bounds a window length or reset countdown to ten years:
	// a larger value is not a quota period, and converting it to a duration or
	// back to seconds could overflow.
	maxQuotaSeconds = 10 * 365 * 24 * 60 * 60
)

// quotaPlan sanitizes the upstream-supplied plan name for display: only
// printable characters survive, up to maxQuotaPlanRunes.
func quotaPlan(raw string) string {
	plan := strings.TrimSpace(strings.Map(func(r rune) rune {
		if !unicode.IsPrint(r) {
			return -1
		}
		return r
	}, raw))
	if runes := []rune(plan); len(runes) > maxQuotaPlanRunes {
		plan = strings.TrimSpace(string(runes[:maxQuotaPlanRunes]))
	}
	return plan
}

// quotaPercent validates one used percentage. A finite value above 100 is an
// exhausted window and reads as 100, so the retained state never stays at an
// older, lower value; a negative or non-finite value is unusable.
func quotaPercent(value float64) (float64, bool) {
	if math.IsNaN(value) || math.IsInf(value, 0) || value < 0 {
		return 0, false
	}
	return min(value, 100), true
}

// quotaBalance validates one decimal credit balance. A negative, non-finite or
// malformed balance is unusable.
func quotaBalance(raw string) (float64, bool) {
	value, err := strconv.ParseFloat(strings.TrimSpace(raw), 64)
	if err != nil || math.IsNaN(value) || math.IsInf(value, 0) || value < 0 {
		return 0, false
	}
	return value, true
}

// quotaReported reports whether a report carries anything to retain.
func quotaReported(report metrics.SubscriptionQuota) bool {
	return report.Plan != "" || report.Primary.Known || report.Secondary.Known || report.Credits.Known
}

// parseSubscriptionQuotaHeaders reads the vendor's x-codex-* quota headers.
// now anchors the relative reset-after countdown; an absolute reset-at wins
// when both are present.
func parseSubscriptionQuotaHeaders(header http.Header, now time.Time) metrics.SubscriptionQuota {
	report := metrics.SubscriptionQuota{
		Plan:       quotaPlan(header.Get("X-Codex-Plan-Type")),
		Primary:    parseQuotaWindow(header, "X-Codex-Primary-", now),
		Secondary:  parseQuotaWindow(header, "X-Codex-Secondary-", now),
		Credits:    parseQuotaCredits(header),
		ObservedAt: now,
	}
	return report
}

// parseQuotaWindow reads one window's headers. The window is known only when it
// carries a usable percentage: a missing or malformed one is not reported,
// never published as zero percent used.
func parseQuotaWindow(header http.Header, prefix string, now time.Time) metrics.SubscriptionWindow {
	var window metrics.SubscriptionWindow
	if raw := strings.TrimSpace(header.Get(prefix + "Used-Percent")); raw != "" {
		if value, err := strconv.ParseFloat(raw, 64); err == nil {
			window.UsedPercent, window.Known = quotaPercent(value)
		}
	}
	if raw := strings.TrimSpace(header.Get(prefix + "Window-Minutes")); raw != "" {
		if value, err := strconv.ParseInt(raw, 10, 64); err == nil && value >= 0 && value <= maxQuotaSeconds/60 {
			window.WindowMinutes = value
		}
	}
	if raw := strings.TrimSpace(header.Get(prefix + "Reset-At")); raw != "" {
		if value, err := strconv.ParseInt(raw, 10, 64); err == nil && value > 0 {
			window.ResetAt = time.Unix(value, 0)
		}
	} else if raw := strings.TrimSpace(header.Get(prefix + "Reset-After-Seconds")); raw != "" {
		if value, err := strconv.ParseInt(raw, 10, 64); err == nil && value >= 0 && value <= maxQuotaSeconds {
			window.ResetAt = now.Add(time.Duration(value) * time.Second)
		}
	}
	if !window.Known {
		return metrics.SubscriptionWindow{}
	}
	return window
}

// parseQuotaCredits reads the credit headers. The backend spells booleans with
// Python capitalization, so every comparison is case-insensitive.
func parseQuotaCredits(header http.Header) metrics.SubscriptionCredits {
	hasCredits := strings.TrimSpace(header.Get("X-Codex-Credits-Has-Credits"))
	unlimited := strings.TrimSpace(header.Get("X-Codex-Credits-Unlimited"))
	balance, balanceKnown := quotaBalance(header.Get("X-Codex-Credits-Balance"))
	if hasCredits == "" && unlimited == "" && !balanceKnown {
		return metrics.SubscriptionCredits{}
	}
	return metrics.SubscriptionCredits{
		Known:        true,
		HasCredits:   strings.EqualFold(hasCredits, "true"),
		Unlimited:    strings.EqualFold(unlimited, "true"),
		BalanceKnown: balanceKnown,
		Balance:      balance,
	}
}

// parseCodexRateLimits reads one in-band codex.rate_limits frame. It reports
// false for any other frame or one that carries no usable quota.
func parseCodexRateLimits(raw []byte, now time.Time) (metrics.SubscriptionQuota, bool) {
	var event struct {
		Type       string `json:"type"`
		PlanType   string `json:"plan_type"`
		RateLimits struct {
			Primary   json.RawMessage `json:"primary"`
			Secondary json.RawMessage `json:"secondary"`
		} `json:"rate_limits"`
		Credits json.RawMessage `json:"credits"`
	}
	if json.Unmarshal(raw, &event) != nil || event.Type != "codex.rate_limits" {
		return metrics.SubscriptionQuota{}, false
	}
	report := metrics.SubscriptionQuota{
		Plan:       quotaPlan(event.PlanType),
		Primary:    parseInBandWindow(event.RateLimits.Primary),
		Secondary:  parseInBandWindow(event.RateLimits.Secondary),
		Credits:    parseInBandCredits(event.Credits),
		ObservedAt: now,
	}
	return report, quotaReported(report)
}

// observeCodexRateLimits feeds one in-band codex.rate_limits frame to the
// quota observer. It is the single observation path for both the WebSocket
// generation stream and the HTTP SSE/JSON stream, so the two transports can
// never disagree about what a frame means.
func observeCodexRateLimits(observer SubscriptionQuotaObserver, raw []byte, now time.Time) {
	if observer == nil {
		return
	}
	if report, ok := parseCodexRateLimits(raw, now); ok {
		observer.ObserveSubscriptionQuota(report, "stream")
	}
}

// parseInBandWindow reads one window object. Both spellings of the window
// length are accepted; resets_at is absolute Unix seconds here.
func parseInBandWindow(raw json.RawMessage) metrics.SubscriptionWindow {
	var members map[string]json.RawMessage
	if len(raw) == 0 || json.Unmarshal(raw, &members) != nil || len(members) == 0 {
		// An explicit null or an empty object carries nothing: it must not
		// clobber the retained window as a known all-zero report.
		return metrics.SubscriptionWindow{}
	}
	var wire struct {
		UsedPercent        *float64 `json:"used_percent"`
		WindowMinutes      *int64   `json:"window_minutes"`
		LimitWindowSeconds *int64   `json:"limit_window_seconds"`
		ResetsAt           *int64   `json:"resets_at"`
	}
	if json.Unmarshal(raw, &wire) != nil || wire.UsedPercent == nil {
		// Without a usable percentage the window would read as zero percent
		// used, so it stays unreported.
		return metrics.SubscriptionWindow{}
	}
	percent, known := quotaPercent(*wire.UsedPercent)
	if !known {
		return metrics.SubscriptionWindow{}
	}
	window := metrics.SubscriptionWindow{Known: true, UsedPercent: percent}
	switch {
	case wire.WindowMinutes != nil && *wire.WindowMinutes > 0 && *wire.WindowMinutes <= maxQuotaSeconds/60:
		window.WindowMinutes = *wire.WindowMinutes
	case wire.LimitWindowSeconds != nil && *wire.LimitWindowSeconds > 0 && *wire.LimitWindowSeconds <= maxQuotaSeconds:
		window.WindowMinutes = *wire.LimitWindowSeconds / 60
	}
	if wire.ResetsAt != nil && *wire.ResetsAt > 0 {
		window.ResetAt = time.Unix(*wire.ResetsAt, 0)
	}
	return window
}

// parseInBandCredits reads the credits object; its balance may be a JSON
// number or a decimal string.
func parseInBandCredits(raw json.RawMessage) metrics.SubscriptionCredits {
	var wire struct {
		HasCredits bool            `json:"has_credits"`
		Unlimited  bool            `json:"unlimited"`
		Balance    json.RawMessage `json:"balance"`
	}
	var members map[string]json.RawMessage
	if len(raw) == 0 || json.Unmarshal(raw, &members) != nil || len(members) == 0 {
		// An explicit null or an empty object carries nothing: it must not
		// clobber the retained credits as a known all-zero report.
		return metrics.SubscriptionCredits{}
	}
	if json.Unmarshal(raw, &wire) != nil {
		return metrics.SubscriptionCredits{}
	}
	credits := metrics.SubscriptionCredits{Known: true, HasCredits: wire.HasCredits, Unlimited: wire.Unlimited}
	text := string(wire.Balance)
	if strings.HasPrefix(text, `"`) && json.Unmarshal(wire.Balance, &text) != nil {
		return credits
	}
	// A missing or null balance fails the numeric parse and stays unknown.
	credits.Balance, credits.BalanceKnown = quotaBalance(text)
	return credits
}
