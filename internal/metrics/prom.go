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

package metrics

import (
	"fmt"
	"io"
	"sort"
	"strconv"
	"strings"
	"unicode/utf8"
)

// statusBucketNames names the six StatusCounts buckets. Index 0 has no HTTP
// meaning: RecordStatus ignores code 0, and out-of-range codes (<100 or >=600)
// are clamped into bucket 0 by the collector. Bucket 0 is therefore skipped on
// export rather than exported under a made-up name.
var statusBucketNames = [statusBuckets]string{
	"0xx",
	"1xx",
	"2xx",
	"3xx",
	"4xx",
	"5xx",
}

// escapeLabelValue escapes a string for use inside a Prometheus text-format
// label value: backslashes first, then quotes, then newlines.
func escapeLabelValue(v string) string {
	r := strings.NewReplacer(`\`, `\\`, `"`, `\"`, "\n", `\n`)
	return r.Replace(v)
}

// validLabelValues reports whether every label value is valid UTF-8. The
// Prometheus text parser rejects the ENTIRE document on any label value that
// is not valid UTF-8, and a client-supplied request path is arbitrary bytes,
// so a per-route series carrying one is skipped entirely (fail-closed) rather
// than sanitized: strings.ToValidUTF8 is not injective and can collide two
// distinct routes into duplicate series.
func validLabelValues(values ...string) bool {
	for _, v := range values {
		if !utf8.ValidString(v) {
			return false
		}
	}
	return true
}

// ProviderSnapshot pairs one provider's display name with its collected
// snapshot for fleet-wide exposition. An empty Name exports under the
// provider label "default".
type ProviderSnapshot struct {
	Name     string
	Snapshot Snapshot
}

// breakerSeriesValue maps a circuit-breaker state name onto its numeric gauge
// value: closed=0, half_open=1, open=2 (anything else is closed).
func breakerSeriesValue(state string) int64 {
	switch state {
	case "HALF_OPEN":
		return 1
	case "OPEN":
		return 2
	default:
		return 0
	}
}

// WritePrometheusFleetWithServer writes the server-scope families first, then
// every provider's snapshot, each family as one contiguous block.
func WritePrometheusFleetWithServer(w io.Writer, server *ServerCollector, providers []ProviderSnapshot) error {
	if server != nil {
		snap := server.Snapshot()
		if len(snap.JWKSRefresh) > 0 {
			keys := make([]string, 0, len(snap.JWKSRefresh))
			for key := range snap.JWKSRefresh {
				keys = append(keys, key)
			}
			sort.Strings(keys)
			for _, key := range keys {
				scope, result, ok := strings.Cut(key, "\x00")
				if !ok || !validLabelValues(scope, result) {
					continue
				}
				if _, err := fmt.Fprintf(w,
					"shaper_principal_jwks_refresh_total{scope=\"%s\",result=\"%s\"} %d\n",
					escapeLabelValue(scope), escapeLabelValue(result), snap.JWKSRefresh[key],
				); err != nil {
					return err
				}
			}
		}
		if len(snap.KeyringReload) > 0 {
			results := make([]string, 0, len(snap.KeyringReload))
			for result := range snap.KeyringReload {
				results = append(results, result)
			}
			sort.Strings(results)
			for _, result := range results {
				if !validLabelValues(result) {
					continue
				}
				if _, err := fmt.Fprintf(w,
					"shaper_envelope_keyring_reload_total{result=\"%s\"} %d\n",
					escapeLabelValue(result), snap.KeyringReload[result],
				); err != nil {
					return err
				}
			}
		}
		if len(snap.StoreOps) > 0 {
			keys := make([]string, 0, len(snap.StoreOps))
			for key := range snap.StoreOps {
				keys = append(keys, key)
			}
			sort.Strings(keys)
			for _, key := range keys {
				fields := strings.Split(key, "\x00")
				if len(fields) != 4 || !validLabelValues(fields...) {
					continue
				}
				if _, err := fmt.Fprintf(w,
					"shaper_reasoning_reference_store_operations_total{scope=\"%s\",backend=\"%s\",op=\"%s\",outcome=\"%s\"} %d\n",
					escapeLabelValue(fields[0]), escapeLabelValue(fields[1]),
					escapeLabelValue(fields[2]), escapeLabelValue(fields[3]), snap.StoreOps[key],
				); err != nil {
					return err
				}
			}
		}
		// One contiguous run per metric family: every store's series for a
		// family are written together, never interleaved with another family.
		families := []struct {
			name        string
			extraLabels string
			value       func(reading ReferenceStoreSnapshot) (int64, bool)
		}{
			{"shaper_reasoning_reference_store_entries", "", func(reading ReferenceStoreSnapshot) (int64, bool) {
				return int64(reading.Entries), reading.Backend == "memory"
			}},
			{"shaper_reasoning_reference_store_bytes", "", func(reading ReferenceStoreSnapshot) (int64, bool) {
				return reading.Bytes, reading.Backend == "memory"
			}},
			{"shaper_reasoning_reference_store_evictions_total", "", func(reading ReferenceStoreSnapshot) (int64, bool) {
				return reading.Evictions, reading.Backend == "memory"
			}},
			{"shaper_reasoning_reference_store_connections", ",state=\"idle\"", func(reading ReferenceStoreSnapshot) (int64, bool) {
				return int64(reading.IdleConns), reading.Backend != "memory"
			}},
			{"shaper_reasoning_reference_store_connections", ",state=\"open\"", func(reading ReferenceStoreSnapshot) (int64, bool) {
				return int64(reading.OpenConns), reading.Backend != "memory"
			}},
		}
		for _, family := range families {
			for _, reading := range snap.ReferenceStores {
				value, ok := family.value(reading)
				if !ok || !validLabelValues(reading.Scope, reading.Backend) {
					continue
				}
				scope := "scope=\"" + escapeLabelValue(reading.Scope) + "\",backend=\"" + escapeLabelValue(reading.Backend) + "\""
				if _, err := fmt.Fprintf(w, "%s{%s%s} %d\n", family.name, scope, family.extraLabels, value); err != nil {
					return err
				}
			}
		}
	}
	return WritePrometheusFleet(w, providers)
}

// WritePrometheusFleet writes every provider's snapshot as Prometheus
// text-format exposition lines, every series carrying a provider label so one
// /metrics endpoint can fan out over the whole fleet.
//
// Series are GROUPED BY METRIC NAME: each family forms exactly one contiguous
// block across all providers that carry it. The text format requires all
// lines for a metric to be provided as a single group, so interleaving
// families per provider would violate the contract as soon as any HELP/TYPE
// metadata line is added - even though samples-only output happens to parse
// on tolerant implementations today. When snap.CircuitBreaker is nil (breaker
// disabled or not merged) the breaker series is omitted for that provider
// rather than guessed. Lines are stable and sorted by construction; no
// timestamps are emitted (scrape time is scrape time).
func WritePrometheusFleet(w io.Writer, providers []ProviderSnapshot) error {
	labels := make([]string, len(providers))
	for i, p := range providers {
		name := p.Name
		if name == "" {
			name = "default"
		}
		labels[i] = `provider="` + escapeLabelValue(name) + `"`
	}

	// group renders one series body per provider that carries it, in input
	// order, producing a contiguous block for its family.
	group := func(render func(i int) (body string, ok bool)) []string {
		var out []string
		for i := range providers {
			if body, ok := render(i); ok {
				out = append(out, body)
			}
		}
		return out
	}
	writeGroup := func(lines []string) error {
		for _, line := range lines {
			if _, err := io.WriteString(w, line); err != nil {
				return err
			}
		}
		return nil
	}
	gauge := func(name string, pick func(*Snapshot) int64) []string {
		return group(func(i int) (string, bool) {
			return fmt.Sprintf("%s{%s} %d\n", name, labels[i], pick(&providers[i].Snapshot)), true
		})
	}
	gaugeFloat := func(name string, pick func(*Snapshot) float64) []string {
		return group(func(i int) (string, bool) {
			return fmt.Sprintf("%s{%s} %.3f\n", name, labels[i], pick(&providers[i].Snapshot)), true
		})
	}

	families := [][]string{
		gauge("shaper_active", func(s *Snapshot) int64 { return s.Active }),
		gauge("shaper_queued", func(s *Snapshot) int64 { return s.Queued }),
		gaugeFloat("shaper_oldest_queued_seconds", func(s *Snapshot) float64 { return s.OldestQueuedAge.Seconds() }),
		gauge("shaper_retries_in_flight", func(s *Snapshot) int64 { return s.RetriesInFlight }),
		gauge("shaper_clean_proxied_total", func(s *Snapshot) int64 { return s.TotalProxied }),
		gauge("shaper_clean_passthrough_total", func(s *Snapshot) int64 { return s.TotalPassThrough }),
		gauge("shaper_aborted_total", func(s *Snapshot) int64 { return s.TotalAborted }),
		gauge("shaper_circuit_rejected_total", func(s *Snapshot) int64 { return s.TotalCircuitRejected }),
		gauge("shaper_queue_rejected_total", func(s *Snapshot) int64 { return s.TotalQueueRejected }),
	}
	for bucket := 1; bucket < int(statusBuckets); bucket++ {
		b := bucket
		families = append(families, group(func(i int) (string, bool) {
			return fmt.Sprintf("shaper_requests_total{%s,status=%q} %d\n",
				labels[i], statusBucketNames[b], providers[i].Snapshot.StatusCounts[b]), true
		}))
	}

	// Subscription upstream quota, one family per signal: the latest report
	// per mount. Unknown windows, credits and balances are omitted rather than
	// published as zeroes. Every label value is from a closed set.
	var usedLines, resetLines, windowLines, balanceLines, creditLines, updateLines []string
	for i, p := range providers {
		quota := p.Snapshot.SubscriptionQuota
		for _, window := range []struct {
			name  string
			value SubscriptionWindow
		}{{name: "primary", value: quota.Primary}, {name: "secondary", value: quota.Secondary}} {
			if !window.value.Known {
				continue
			}
			usedLines = append(usedLines, fmt.Sprintf(
				"shaper_subscription_rate_limit_used_percent{%s,window=%q} %g\n",
				labels[i], window.name, window.value.UsedPercent))
			if !window.value.ResetAt.IsZero() {
				resetLines = append(resetLines, fmt.Sprintf(
					"shaper_subscription_rate_limit_reset_timestamp_seconds{%s,window=%q} %d\n",
					labels[i], window.name, window.value.ResetAt.Unix()))
			}
			if window.value.WindowMinutes > 0 {
				windowLines = append(windowLines, fmt.Sprintf(
					"shaper_subscription_rate_limit_window_seconds{%s,window=%q} %d\n",
					labels[i], window.name, window.value.WindowMinutes*60))
			}
		}
		if credits := quota.Credits; credits.Known {
			if credits.BalanceKnown {
				balanceLines = append(balanceLines, fmt.Sprintf(
					"shaper_subscription_credits_balance{%s} %g\n", labels[i], credits.Balance))
			}
			for _, flag := range []struct {
				kind  string
				value bool
			}{{kind: "has_credits", value: credits.HasCredits}, {kind: "unlimited", value: credits.Unlimited}} {
				value := 0
				if flag.value {
					value = 1
				}
				creditLines = append(creditLines, fmt.Sprintf(
					"shaper_subscription_credits{%s,kind=%q} %d\n", labels[i], flag.kind, value))
			}
		}
		for _, source := range []struct {
			name  string
			count int64
		}{{name: "header", count: quota.HeaderUpdates}, {name: "stream", count: quota.StreamUpdates}} {
			if source.count == 0 {
				continue
			}
			updateLines = append(updateLines, fmt.Sprintf(
				"shaper_subscription_quota_updates_total{%s,source=%q} %d\n", labels[i], source.name, source.count))
		}
	}
	for _, family := range [][]string{usedLines, resetLines, windowLines, balanceLines, creditLines, updateLines} {
		if len(family) > 0 {
			families = append(families, family)
		}
	}

	// Reasoning-envelope misses, one series per cause. Only non-zero causes
	// are exported: a provider that has never missed reasoning should not
	// publish a row of zeroes pretending to be a diagnosis.
	var envelopeMissLines []string
	for i, p := range providers {
		snap := &p.Snapshot
		if len(snap.EnvelopeMisses) == 0 {
			continue
		}
		reasons := make([]string, 0, len(snap.EnvelopeMisses))
		for reason := range snap.EnvelopeMisses {
			reasons = append(reasons, reason)
		}
		sort.Strings(reasons)
		for _, reason := range reasons {
			count := snap.EnvelopeMisses[reason]
			if count == 0 || !validLabelValues(labels[i], reason) {
				continue
			}
			envelopeMissLines = append(envelopeMissLines, fmt.Sprintf(
				"shaper_reasoning_envelope_misses_total{%s,reason=\"%s\"} %d\n",
				labels[i], escapeLabelValue(reason), count,
			))
		}
	}
	if len(envelopeMissLines) > 0 {
		families = append(families, envelopeMissLines)
	}
	// Envelope operations: one series per {op,outcome}, both the numerator
	// and the denominator of every success rate.
	var envelopeOpLines []string
	for i, p := range providers {
		snap := &p.Snapshot
		keys := make([]EnvelopeOpKey, 0, len(snap.EnvelopeOperations))
		for key := range snap.EnvelopeOperations {
			keys = append(keys, key)
		}
		sort.Slice(keys, func(a, b int) bool {
			if keys[a].Op != keys[b].Op {
				return keys[a].Op < keys[b].Op
			}
			return keys[a].Outcome < keys[b].Outcome
		})
		for _, key := range keys {
			count := snap.EnvelopeOperations[key]
			if count == 0 || !validLabelValues(labels[i], key.Op, key.Outcome) {
				continue
			}
			envelopeOpLines = append(envelopeOpLines, fmt.Sprintf(
				"shaper_reasoning_envelope_operations_total{%s,op=\"%s\",outcome=\"%s\"} %d\n",
				labels[i], escapeLabelValue(key.Op), escapeLabelValue(key.Outcome), count,
			))
		}
	}
	if len(envelopeOpLines) > 0 {
		families = append(families, envelopeOpLines)
	}
	// Envelope rejections by reason.
	var envelopeRejectLines []string
	for i, p := range providers {
		snap := &p.Snapshot
		reasons := make([]string, 0, len(snap.EnvelopeRejections))
		for reason := range snap.EnvelopeRejections {
			reasons = append(reasons, reason)
		}
		sort.Strings(reasons)
		for _, reason := range reasons {
			count := snap.EnvelopeRejections[reason]
			if count == 0 || !validLabelValues(labels[i], reason) {
				continue
			}
			envelopeRejectLines = append(envelopeRejectLines, fmt.Sprintf(
				"shaper_reasoning_envelope_rejections_total{%s,reason=\"%s\"} %d\n",
				labels[i], escapeLabelValue(reason), count,
			))
		}
	}
	if len(envelopeRejectLines) > 0 {
		families = append(families, envelopeRejectLines)
	}
	// Native scrubs by kind.
	var nativeScrubLines []string
	for i, p := range providers {
		snap := &p.Snapshot
		kinds := make([]string, 0, len(snap.NativeScrubbed))
		for kind := range snap.NativeScrubbed {
			kinds = append(kinds, kind)
		}
		sort.Strings(kinds)
		for _, kind := range kinds {
			count := snap.NativeScrubbed[kind]
			if count == 0 || !validLabelValues(labels[i], kind) {
				continue
			}
			nativeScrubLines = append(nativeScrubLines, fmt.Sprintf(
				"shaper_reasoning_native_scrubbed_total{%s,kind=\"%s\"} %d\n",
				labels[i], escapeLabelValue(kind), count,
			))
		}
	}
	if len(nativeScrubLines) > 0 {
		families = append(families, nativeScrubLines)
	}
	// Envelope bytes histograms: every provider/op bucket series forms one
	// contiguous family block, followed by all sum lines and all count lines.
	var envelopeBytesBucketLines, envelopeBytesSumLines, envelopeBytesCountLines []string
	for i, p := range providers {
		snap := &p.Snapshot
		ops := make([]string, 0, len(snap.EnvelopeBytes))
		for op := range snap.EnvelopeBytes {
			ops = append(ops, op)
		}
		sort.Strings(ops)
		for _, op := range ops {
			histogram := snap.EnvelopeBytes[op]
			if histogram == nil || histogram.Count == 0 || !validLabelValues(labels[i], op) {
				continue
			}
			// Prometheus buckets are cumulative: each le line counts every
			// observation at or below its bound.
			var cumulative int64
			for bucket, bound := range EnvelopeBytesBuckets {
				cumulative += histogram.Counts[bucket]
				envelopeBytesBucketLines = append(envelopeBytesBucketLines, fmt.Sprintf(
					"shaper_reasoning_envelope_bytes_bucket{%s,op=\"%s\",le=\"%s\"} %d\n",
					labels[i], escapeLabelValue(op), strconv.FormatFloat(bound, 'f', -1, 64), cumulative,
				))
			}
			cumulative += histogram.Counts[len(EnvelopeBytesBuckets)]
			envelopeBytesBucketLines = append(envelopeBytesBucketLines, fmt.Sprintf(
				"shaper_reasoning_envelope_bytes_bucket{%s,op=\"%s\",le=\"+Inf\"} %d\n",
				labels[i], escapeLabelValue(op), cumulative,
			))
			envelopeBytesSumLines = append(envelopeBytesSumLines, fmt.Sprintf(
				"shaper_reasoning_envelope_bytes_sum{%s,op=\"%s\"} %g\n",
				labels[i], escapeLabelValue(op), histogram.Sum,
			))
			envelopeBytesCountLines = append(envelopeBytesCountLines, fmt.Sprintf(
				"shaper_reasoning_envelope_bytes_count{%s,op=\"%s\"} %d\n",
				labels[i], escapeLabelValue(op), histogram.Count,
			))
		}
	}
	for _, lines := range [][]string{envelopeBytesBucketLines, envelopeBytesSumLines, envelopeBytesCountLines} {
		if len(lines) > 0 {
			families = append(families, lines)
		}
	}
	// Upstream reasoning transformations by dialect and reason.
	var transformationLines []string
	for i, p := range providers {
		snap := &p.Snapshot
		keys := make([]string, 0, len(snap.ReasoningTransformations))
		for key := range snap.ReasoningTransformations {
			keys = append(keys, key)
		}
		sort.Strings(keys)
		for _, key := range keys {
			dialect, reason, ok := strings.Cut(key, "\x00")
			if !ok || !validLabelValues(labels[i], dialect, reason) {
				continue
			}
			transformationLines = append(transformationLines, fmt.Sprintf(
				"shaper_upstream_reasoning_transformations_total{%s,dialect=\"%s\",reason=\"%s\"} %d\n",
				labels[i], escapeLabelValue(dialect), escapeLabelValue(reason), snap.ReasoningTransformations[key],
			))
		}
	}
	if len(transformationLines) > 0 {
		families = append(families, transformationLines)
	}
	// Continuation hops by upstream dialect and outcome.
	var continuationLines []string
	for i, p := range providers {
		snap := &p.Snapshot
		keys := make([]string, 0, len(snap.ContinuationHops))
		for key := range snap.ContinuationHops {
			keys = append(keys, key)
		}
		sort.Strings(keys)
		for _, key := range keys {
			dialect, outcome, ok := strings.Cut(key, "\x00")
			if !ok || !validLabelValues(labels[i], dialect, outcome) {
				continue
			}
			continuationLines = append(continuationLines, fmt.Sprintf(
				"shaper_continuation_hops_total{%s,dialect=\"%s\",outcome=\"%s\"} %d\n",
				labels[i], escapeLabelValue(dialect), escapeLabelValue(outcome), snap.ContinuationHops[key],
			))
		}
	}
	if len(continuationLines) > 0 {
		families = append(families, continuationLines)
	}
	// Gemini signature-store operations by op and outcome.
	var signatureLines []string
	for i, p := range providers {
		snap := &p.Snapshot
		keys := make([]string, 0, len(snap.GeminiSignatureOperations))
		for key := range snap.GeminiSignatureOperations {
			keys = append(keys, key)
		}
		sort.Strings(keys)
		for _, key := range keys {
			op, outcome, ok := strings.Cut(key, "\x00")
			if !ok || !validLabelValues(labels[i], op, outcome) {
				continue
			}
			signatureLines = append(signatureLines, fmt.Sprintf(
				"shaper_gemini_signature_store_operations_total{%s,op=\"%s\",outcome=\"%s\"} %d\n",
				labels[i], escapeLabelValue(op), escapeLabelValue(outcome), snap.GeminiSignatureOperations[key],
			))
		}
	}
	if len(signatureLines) > 0 {
		families = append(families, signatureLines)
	}
	// Principal-gate refusals by mode and reason.
	var principalLines []string
	for i, p := range providers {
		snap := &p.Snapshot
		keys := make([]PrincipalRejectionKey, 0, len(snap.PrincipalAuthRejections))
		for key := range snap.PrincipalAuthRejections {
			keys = append(keys, key)
		}
		sort.Slice(keys, func(a, b int) bool {
			if keys[a].Mode != keys[b].Mode {
				return keys[a].Mode < keys[b].Mode
			}
			return keys[a].Reason < keys[b].Reason
		})
		for _, key := range keys {
			count := snap.PrincipalAuthRejections[key]
			if count == 0 || !validLabelValues(labels[i], key.Mode, key.Reason) {
				continue
			}
			principalLines = append(principalLines, fmt.Sprintf(
				"shaper_principal_auth_rejections_total{%s,mode=\"%s\",reason=\"%s\"} %d\n",
				labels[i], escapeLabelValue(key.Mode), escapeLabelValue(key.Reason), count,
			))
		}
	}
	if len(principalLines) > 0 {
		families = append(families, principalLines)
	}
	// Breaker state exports as ONE stable series per provider with the state
	// encoded in the value alone (closed=0, half_open=1, open=2): a mutating
	// state label would churn time series on every transition while
	// redundantly re-encoding what the value already says.
	families = append(families, group(func(i int) (string, bool) {
		cb := providers[i].Snapshot.CircuitBreaker
		if cb == nil {
			return "", false
		}
		return fmt.Sprintf("shaper_breaker_state{%s} %d\n", labels[i], breakerSeriesValue(cb.State)), true
	}))

	// Per-route queue observability: when providers have requests
	// waiting in their per-route queues, export the per-route queued counts
	// and oldest queued age with method and path labels.
	// Grouped by metric name across all providers.
	var routeQueuedLines []string
	for i, p := range providers {
		snap := &p.Snapshot
		if len(snap.QueuedByRoute) == 0 {
			continue
		}
		routes := make([]string, 0, len(snap.QueuedByRoute))
		for r := range snap.QueuedByRoute {
			routes = append(routes, r)
		}
		sort.Strings(routes)
		for _, r := range routes {
			count := snap.QueuedByRoute[r]
			if count <= 0 {
				continue
			}
			method, path, ok := strings.Cut(r, " ")
			if !ok {
				method = ""
				path = r
			}
			if !validLabelValues(labels[i], method, path) {
				continue
			}
			routeQueuedLines = append(routeQueuedLines, fmt.Sprintf(
				"shaper_route_queued{%s,method=\"%s\",path=\"%s\"} %d\n",
				labels[i], escapeLabelValue(method), escapeLabelValue(path), count,
			))
		}
	}
	if len(routeQueuedLines) > 0 {
		families = append(families, routeQueuedLines)
	}

	var routeAgeLines []string
	for i, p := range providers {
		snap := &p.Snapshot
		if len(snap.OldestQueuedAgeByRoute) == 0 {
			continue
		}
		routes := make([]string, 0, len(snap.OldestQueuedAgeByRoute))
		for r := range snap.OldestQueuedAgeByRoute {
			routes = append(routes, r)
		}
		sort.Strings(routes)
		for _, r := range routes {
			age := snap.OldestQueuedAgeByRoute[r]
			method, path, ok := strings.Cut(r, " ")
			if !ok {
				method = ""
				path = r
			}
			if !validLabelValues(labels[i], method, path) {
				continue
			}
			routeAgeLines = append(routeAgeLines, fmt.Sprintf(
				"shaper_route_oldest_queued_seconds{%s,method=\"%s\",path=\"%s\"} %.3f\n",
				labels[i], escapeLabelValue(method), escapeLabelValue(path), age.Seconds(),
			))
		}
	}
	if len(routeAgeLines) > 0 {
		families = append(families, routeAgeLines)
	}

	for _, lines := range families {
		if err := writeGroup(lines); err != nil {
			return err
		}
	}
	return nil
}
