package proxy

import (
	"encoding/json"
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/joeycumines/ai-concurrency-shaper/internal/metrics"
)

// SubscriptionQuotaObserver receives every vendor quota report a subscription
// mount observes. *metrics.Collector implements it.
type SubscriptionQuotaObserver interface {
	ObserveSubscriptionQuota(report metrics.SubscriptionQuota, source string)
}

// parseSubscriptionQuotaHeaders reads the vendor's x-codex-* quota headers.
// now anchors the relative reset-after countdown; an absolute reset-at wins
// when both are present.
func parseSubscriptionQuotaHeaders(header http.Header, now time.Time) metrics.SubscriptionQuota {
	report := metrics.SubscriptionQuota{
		Plan:       strings.TrimSpace(header.Get("X-Codex-Plan-Type")),
		Active:     strings.TrimSpace(header.Get("X-Codex-Active-Limit")),
		Primary:    parseQuotaWindow(header, "X-Codex-Primary-", now),
		Secondary:  parseQuotaWindow(header, "X-Codex-Secondary-", now),
		Credits:    parseQuotaCredits(header),
		ObservedAt: now,
	}
	return report
}

// parseQuotaWindow reads one window's headers. Anything unparseable is treated
// as not reported rather than as zero.
func parseQuotaWindow(header http.Header, prefix string, now time.Time) metrics.SubscriptionWindow {
	var window metrics.SubscriptionWindow
	if raw := strings.TrimSpace(header.Get(prefix + "Used-Percent")); raw != "" {
		if value, err := strconv.ParseFloat(raw, 64); err == nil && value >= 0 && value <= 100 {
			window.UsedPercent, window.Known = value, true
		}
	}
	if raw := strings.TrimSpace(header.Get(prefix + "Window-Minutes")); raw != "" {
		if value, err := strconv.ParseInt(raw, 10, 64); err == nil && value >= 0 {
			window.WindowMinutes, window.Known = value, true
		}
	}
	if raw := strings.TrimSpace(header.Get(prefix + "Reset-At")); raw != "" {
		if value, err := strconv.ParseInt(raw, 10, 64); err == nil && value > 0 {
			window.ResetAt, window.Known = time.Unix(value, 0), true
		}
	} else if raw := strings.TrimSpace(header.Get(prefix + "Reset-After-Seconds")); raw != "" {
		if value, err := strconv.ParseInt(raw, 10, 64); err == nil && value >= 0 {
			window.ResetAt, window.Known = now.Add(time.Duration(value)*time.Second), true
		}
	}
	return window
}

// parseQuotaCredits reads the credit headers. The backend spells booleans with
// Python capitalization, so every comparison is case-insensitive.
func parseQuotaCredits(header http.Header) metrics.SubscriptionCredits {
	hasCredits := strings.TrimSpace(header.Get("X-Codex-Credits-Has-Credits"))
	unlimited := strings.TrimSpace(header.Get("X-Codex-Credits-Unlimited"))
	balance := strings.TrimSpace(header.Get("X-Codex-Credits-Balance"))
	if hasCredits == "" && unlimited == "" && balance == "" {
		return metrics.SubscriptionCredits{}
	}
	credits := metrics.SubscriptionCredits{
		Known:      true,
		HasCredits: strings.EqualFold(hasCredits, "true"),
		Unlimited:  strings.EqualFold(unlimited, "true"),
	}
	if value, err := strconv.ParseFloat(balance, 64); err == nil && value >= 0 {
		credits.Balance = value
	}
	return credits
}

// parseCodexRateLimits reads one in-band codex.rate_limits frame. It reports
// false for any other frame or one that carries no usable quota.
func parseCodexRateLimits(raw []byte, now time.Time) (metrics.SubscriptionQuota, bool) {
	var event struct {
		Type       string `json:"type"`
		PlanType   string `json:"plan_type"`
		RateLimits struct {
			LimitID   string          `json:"limit_id"`
			Primary   json.RawMessage `json:"primary"`
			Secondary json.RawMessage `json:"secondary"`
		} `json:"rate_limits"`
		Credits json.RawMessage `json:"credits"`
	}
	if json.Unmarshal(raw, &event) != nil || event.Type != "codex.rate_limits" {
		return metrics.SubscriptionQuota{}, false
	}
	report := metrics.SubscriptionQuota{
		Plan:       event.PlanType,
		Active:     event.RateLimits.LimitID,
		Primary:    parseInBandWindow(event.RateLimits.Primary),
		Secondary:  parseInBandWindow(event.RateLimits.Secondary),
		Credits:    parseInBandCredits(event.Credits),
		ObservedAt: now,
	}
	usable := report.Primary.Known || report.Secondary.Known || report.Credits.Known || report.Plan != "" || report.Active != ""
	return report, usable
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
	if json.Unmarshal(raw, &wire) != nil {
		return metrics.SubscriptionWindow{}
	}
	window := metrics.SubscriptionWindow{Known: true}
	if wire.UsedPercent != nil && *wire.UsedPercent >= 0 && *wire.UsedPercent <= 100 {
		window.UsedPercent = *wire.UsedPercent
	}
	switch {
	case wire.WindowMinutes != nil && *wire.WindowMinutes > 0:
		window.WindowMinutes = *wire.WindowMinutes
	case wire.LimitWindowSeconds != nil && *wire.LimitWindowSeconds > 0:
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
	var number float64
	if json.Unmarshal(wire.Balance, &number) == nil {
		credits.Balance = number
	} else {
		var text string
		if json.Unmarshal(wire.Balance, &text) == nil {
			if parsed, err := strconv.ParseFloat(text, 64); err == nil {
				credits.Balance = parsed
			}
		}
	}
	return credits
}
