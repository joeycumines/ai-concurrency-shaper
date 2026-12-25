// Copyright (C) 2026 Joseph Cumines
//
// This program is free software: you can redistribute it and/or modify
// it under the terms of the GNU General Public License as published by
// the Free Software Foundation, either version 3 of the License, or
// (at your option) any later version.
//
// This program is distributed in the hope that it will be useful,
// but WITHOUT ANY WARRANTY; without even the implied warranty of
// MERCHANTABILITY or FITNESS FOR A PARTICULAR PURPOSE.  See the
// GNU General Public License for more details.
//
// You should have received a copy of the GNU General Public License
// along with this program.  If not, see <https://www.gnu.org/licenses/>.

package tui

import (
	"strings"
	"testing"

	"github.com/joeycumines/ai-concurrency-shaper/internal/metrics"
	"github.com/rivo/uniseg"
)

// TestDashboardSummaryShowsEnvelopeActivity proves the Summary view surfaces
// envelope operations and refusals from the provider snapshot.
func TestDashboardSummaryShowsEnvelopeActivity(t *testing.T) {
	m := NewModelForProviders([]ProviderMeta{{Concurrency: 4}})
	m.width = 100
	m.height = 40
	m.tab = tabDashboard
	m.snap.EnvelopeOperations = map[metrics.EnvelopeOpKey]int64{
		{Op: "seal", Outcome: "ok"}: 3,
		{Op: "open", Outcome: "ok"}: 5,
	}
	m.snap.EnvelopeRejections = map[string]int64{"mac_mismatch": 2}

	v := m.View()
	if !strings.Contains(v.Content, "Envelope ops: 8") {
		t.Errorf("Summary should total envelope operations, got:\n%s", v.Content)
	}
	if !strings.Contains(v.Content, "Envelope rejects: 2") {
		t.Errorf("Summary should total envelope rejections, got:\n%s", v.Content)
	}
	if !strings.Contains(v.Content, "Envelopes: open ok: 5, seal ok: 3") {
		t.Errorf("Summary should break envelope operations down by op and outcome, got:\n%s", v.Content)
	}
	if !strings.Contains(v.Content, "Rejections: mac_mismatch: 2") {
		t.Errorf("Summary should name rejection reasons, got:\n%s", v.Content)
	}
}

// TestDashboardSummaryShowsReasoningTelemetry proves every reasoning,
// signature, continuation and principal counter family reaches the Summary,
// not just the envelope totals.
func TestDashboardSummaryShowsReasoningTelemetry(t *testing.T) {
	m := NewModelForProviders([]ProviderMeta{{Concurrency: 4}})
	m.width = 120
	m.height = 40
	m.tab = tabDashboard
	m.snap.EnvelopeMisses = map[string]int64{"keyless": 2, "foreign_scope": 1}
	m.snap.EnvelopeBytes = map[string]*metrics.EnvelopeByteHistogram{"seal": {Sum: 1536, Count: 2}}
	m.snap.ReasoningTransformations = map[string]int64{"responses\x00prefix_mismatch": 3}
	m.snap.GeminiSignatureOperations = map[string]int64{"get\x00hit": 4}
	m.snap.ContinuationHops = map[string]int64{"gemini\x00completed": 2}
	m.snap.PrincipalAuthRejections = map[metrics.PrincipalRejectionKey]int64{{Mode: "jwt", Reason: "expired"}: 1}
	m.snap.NativeScrubbed = map[string]int64{"reasoning": 5}

	v := m.View()
	for _, want := range []string{
		"Envelope misses: 3",
		"Envelope bytes: 1.5KiB",
		"Transformations: 3",
		"Gemini signatures: 4",
		"Continuation hops: 2",
		"Principal rejects: 1",
		"Native scrubbed: 5",
	} {
		if !strings.Contains(v.Content, want) {
			t.Errorf("Summary should show %q, got:\n%s", want, v.Content)
		}
	}
}

// TestFormatBytes pins the Summary's byte units.
func TestFormatBytes(t *testing.T) {
	for value, want := range map[float64]string{
		0: "0B", 512: "512B", 1536: "1.5KiB", 2 << 20: "2.0MiB", 3 << 30: "3.0GiB",
		// A value that would round to 1024.0 in its unit is promoted.
		1024*1024 - 1: "1.0MiB",
	} {
		if got := formatBytes(value); got != want {
			t.Errorf("formatBytes(%v) = %q, want %q", value, got, want)
		}
	}
}

// TestDashboardSummaryShowsSubscriptionQuota proves the Summary view surfaces
// the quota a subscription mount reported.
func TestDashboardSummaryShowsSubscriptionQuota(t *testing.T) {
	m := NewModelForProviders([]ProviderMeta{{Concurrency: 4}})
	m.width = 100
	m.height = 40
	m.tab = tabDashboard
	m.snap.SubscriptionQuota = metrics.SubscriptionQuota{
		Plan:    "plus",
		Primary: metrics.SubscriptionWindow{Known: true, UsedPercent: 42.5},
		Credits: metrics.SubscriptionCredits{Known: true, BalanceKnown: true, Balance: 12.5},
	}
	v := m.View()
	for _, want := range []string{"Subscription:", "plan plus", "primary 42.5%", "credits 12.50"} {
		if !strings.Contains(v.Content, want) {
			t.Errorf("Summary should show %q, got:\n%s", want, v.Content)
		}
	}
}

// TestDashboardSummaryCreditsLabel proves the Subscription row never presents a
// balance the upstream did not report, and disappears with nothing to show.
func TestDashboardSummaryCreditsLabel(t *testing.T) {
	for _, tc := range []struct {
		name    string
		credits metrics.SubscriptionCredits
		want    string
	}{
		{"no balance", metrics.SubscriptionCredits{Known: true, HasCredits: true}, ""},
		{"zero balance", metrics.SubscriptionCredits{Known: true, BalanceKnown: true}, "Subscription: credits 0.00"},
		{"unlimited", metrics.SubscriptionCredits{Known: true, Unlimited: true, BalanceKnown: true}, "Subscription: credits unlimited"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			m := NewModelForProviders([]ProviderMeta{{Concurrency: 4}})
			m.width, m.height, m.tab = 100, 40, tabDashboard
			m.snap.SubscriptionQuota = metrics.SubscriptionQuota{Credits: tc.credits}
			got := ""
			for _, line := range m.dashboardLines() {
				if line = stripANSI(line); strings.Contains(line, "Subscription:") {
					got = strings.TrimSpace(line)
				}
			}
			if got != tc.want {
				t.Fatalf("subscription row = %q, want %q", got, tc.want)
			}
		})
	}
}

// TestDashboardTelemetryRowsWrap proves the envelope, rejection and
// subscription rows wrap between entries at normal widths instead of being cut
// off.
func TestDashboardTelemetryRowsWrap(t *testing.T) {
	m := NewModelForProviders([]ProviderMeta{{Concurrency: 4}})
	m.width, m.height, m.tab = 80, 60, tabDashboard
	m.snap.EnvelopeOperations = map[metrics.EnvelopeOpKey]int64{
		{Op: "open", Outcome: "miss"}: 1234, {Op: "open", Outcome: "ok"}: 1234, {Op: "open", Outcome: "reject"}: 1234,
		{Op: "scrub", Outcome: "ok"}: 1234, {Op: "seal", Outcome: "ok"}: 1234, {Op: "seal", Outcome: "reject"}: 1234,
	}
	m.snap.EnvelopeRejections = map[string]int64{
		"mac_mismatch": 12, "malformed": 12, "limit_exceeded": 12, "unknown_explicit_key": 12, "unsupported_version": 12,
	}
	m.snap.SubscriptionQuota = metrics.SubscriptionQuota{
		Plan:      strings.Repeat("p", 32),
		Primary:   metrics.SubscriptionWindow{Known: true, UsedPercent: 42.5},
		Secondary: metrics.SubscriptionWindow{Known: true, UsedPercent: 97.5},
		Credits:   metrics.SubscriptionCredits{Known: true, BalanceKnown: true, Balance: 12.5},
	}
	lines := m.dashboardLines()
	for _, line := range lines {
		if width := uniseg.StringWidth(stripANSI(line)); width > m.viewportWidth() {
			t.Errorf("row is %d cells wide, viewport is %d: %q", width, m.viewportWidth(), stripANSI(line))
		}
	}
	content := stripANSI(strings.Join(lines, "\n"))
	for _, want := range []string{"Envelopes: open miss: ", "seal reject: ", "Rejections: ", "unsupported_version: 12", "secondary 97.5%", "credits 12.50"} {
		if !strings.Contains(content, want) {
			t.Errorf("missing %q in:\n%s", want, content)
		}
	}
}
