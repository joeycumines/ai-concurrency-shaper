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
	"bytes"
	"strings"
	"testing"
	"time"
	"unicode/utf8"
)

func TestWritePrometheusFleetGoldenLines(t *testing.T) {
	c := NewCollector()
	// Status buckets are fed by RecordStatus (the proxy calls it once per
	// committed response); RecordRequest feeds routes/throughput/log ring.
	c.RecordStatus(200)
	c.RecordStatus(200)
	c.RecordStatus(404)
	c.RecordRequest("POST", "/v1/messages", "", 200, 0, true)
	c.RecordRequest("POST", "/v1/messages", "", 200, 0, true)
	c.RecordRequest("GET", "/health", "", 404, 0, false)
	c.RecordAbortedRequest("POST", "/v1/messages", "", 0, 0, true)
	// Clean-completion counters are driven by the proxy after the exchange
	// finishes; RecordRequest only feeds routes/throughput/log ring.
	c.IncProxied()
	c.IncProxied()
	c.IncPassThrough()

	snap := c.Snapshot()
	snap.CircuitBreaker = &CBStats{State: "OPEN"}

	var buf bytes.Buffer
	if err := WritePrometheusFleet(&buf, []ProviderSnapshot{{Name: "anthropic", Snapshot: snap}}); err != nil {
		t.Fatalf("WritePrometheusFleet: %v", err)
	}
	got := buf.String()

	wantLines := []string{
		`shaper_active{provider="anthropic"} 0`,
		`shaper_queued{provider="anthropic"} 0`,
		`shaper_oldest_queued_seconds{provider="anthropic"} 0.000`,
		`shaper_retries_in_flight{provider="anthropic"} 0`,
		`shaper_clean_proxied_total{provider="anthropic"} 2`,
		`shaper_clean_passthrough_total{provider="anthropic"} 1`,
		`shaper_aborted_total{provider="anthropic"} 1`,
		`shaper_circuit_rejected_total{provider="anthropic"} 0`,
		`shaper_queue_rejected_total{provider="anthropic"} 0`,
		`shaper_requests_total{provider="anthropic",status="1xx"} 0`,
		`shaper_requests_total{provider="anthropic",status="2xx"} 2`,
		`shaper_requests_total{provider="anthropic",status="3xx"} 0`,
		`shaper_requests_total{provider="anthropic",status="4xx"} 1`,
		`shaper_requests_total{provider="anthropic",status="5xx"} 0`,
		`shaper_breaker_state{provider="anthropic"} 2`,
	}
	for i, want := range wantLines {
		if !strings.Contains(got, want+"\n") {
			t.Errorf("missing line %q in output:\n%s", want, got)
			continue
		}
		if i > 0 && strings.Index(got, wantLines[i-1]+"\n") > strings.Index(got, want+"\n") {
			t.Errorf("line %q appears before %q; stable ordering broken:\n%s", want, wantLines[i-1], got)
		}
	}
	if strings.Contains(got, "0xx") {
		t.Errorf("synthetic 0xx bucket must not be exported:\n%s", got)
	}
	if strings.Contains(got, "state=") {
		t.Errorf("breaker series must carry no state label (value encodes it):\n%s", got)
	}
}

func TestWritePrometheusBreakerStates(t *testing.T) {
	tests := []struct {
		cbState string
		want    string
	}{
		{"CLOSED", `shaper_breaker_state{provider="p"} 0`},
		{"OPEN", `shaper_breaker_state{provider="p"} 2`},
		{"HALF_OPEN", `shaper_breaker_state{provider="p"} 1`},
		{"UNEXPECTED", `shaper_breaker_state{provider="p"} 0`},
	}
	for _, tt := range tests {
		t.Run(tt.cbState, func(t *testing.T) {
			var buf bytes.Buffer
			snap := Snapshot{CircuitBreaker: &CBStats{State: tt.cbState}}
			if err := WritePrometheusFleet(&buf, []ProviderSnapshot{{Name: "p", Snapshot: snap}}); err != nil {
				t.Fatalf("WritePrometheusFleet: %v", err)
			}
			if !strings.Contains(buf.String(), tt.want+"\n") {
				t.Errorf("output missing %q:\n%s", tt.want, buf.String())
			}
		})
	}
}

func TestWritePrometheusOmitsBreakerWithoutStats(t *testing.T) {
	var buf bytes.Buffer
	if err := WritePrometheusFleet(&buf, []ProviderSnapshot{{Name: "p", Snapshot: Snapshot{}}}); err != nil {
		t.Fatalf("WritePrometheusFleet: %v", err)
	}
	if strings.Contains(buf.String(), "breaker") {
		t.Errorf("breaker series emitted without CircuitBreaker stats:\n%s", buf.String())
	}
}

func TestWritePrometheusEscapesLabelValues(t *testing.T) {
	var buf bytes.Buffer
	if err := WritePrometheusFleet(&buf, []ProviderSnapshot{{Name: "we\"ird\\name\nx"}}); err != nil {
		t.Fatalf("WritePrometheusFleet: %v", err)
	}
	got := buf.String()
	if !strings.Contains(got, `provider="we\"ird\\name\nx"`) {
		t.Errorf("label value not escaped per Prometheus text format:\n%s", got)
	}
}

func TestWritePrometheusUnnamedProviderLabel(t *testing.T) {
	// Each case runs as its own one-provider fleet: production cannot
	// combine them because validateMulti enforces unique provider names and
	// an empty name only exists in single-provider legacy mode - two
	// "default"-labeled providers would emit duplicate identical series,
	// which the text format forbids.
	t.Run("explicit default", func(t *testing.T) {
		var buf bytes.Buffer
		if err := WritePrometheusFleet(&buf, []ProviderSnapshot{{Name: "default"}}); err != nil {
			t.Fatalf("WritePrometheusFleet: %v", err)
		}
		if !strings.Contains(buf.String(), `shaper_active{provider="default"} 0`) {
			t.Errorf("explicit default label missing:\n%s", buf.String())
		}
	})
	t.Run("empty name defaults to default", func(t *testing.T) {
		var buf bytes.Buffer
		if err := WritePrometheusFleet(&buf, []ProviderSnapshot{{Name: ""}}); err != nil {
			t.Fatalf("WritePrometheusFleet: %v", err)
		}
		if !strings.Contains(buf.String(), `shaper_active{provider="default"} 0`) {
			t.Errorf("empty name must export as provider=\"default\":\n%s", buf.String())
		}
	})
}

func TestWritePrometheusFleetEmpty(t *testing.T) {
	var buf bytes.Buffer
	if err := WritePrometheusFleet(&buf, nil); err != nil {
		t.Fatalf("WritePrometheusFleet: %v", err)
	}
	if buf.Len() != 0 {
		t.Errorf("empty fleet emitted output:\n%s", buf.String())
	}
}

// familyRunCounts maps each metric name to the number of CONTIGUOUS blocks it
// forms in the exposition. A spec-compliant writer produces exactly one run
// per name; any value above one means two providers' series for the same
// family were interleaved with another family between them.
func familyRunCounts(t *testing.T, output string) map[string]int {
	t.Helper()
	runs := map[string]int{}
	prev := ""
	for line := range strings.SplitSeq(output, "\n") {
		if line == "" {
			continue
		}
		idx := strings.IndexByte(line, '{')
		if idx <= 0 {
			t.Fatalf("unparseable exposition line: %q", line)
		}
		if name := line[:idx]; name != prev {
			runs[name]++
			prev = name
		}
	}
	return runs
}

func TestWritePrometheusFleetGroupsByMetricName(t *testing.T) {
	// Provider b lacks a breaker on purpose: the breaker family must stay
	// contiguous across only the providers carrying it (ragged membership).
	a := Snapshot{Active: 1, Queued: 2, TotalProxied: 5, StatusCounts: [6]int64{0, 1, 2, 0, 1, 0}, CircuitBreaker: &CBStats{State: "CLOSED"}}
	b := Snapshot{Active: 3, Queued: 0, TotalProxied: 9, StatusCounts: [6]int64{0, 0, 7, 0, 0, 2}}

	var buf bytes.Buffer
	if err := WritePrometheusFleet(&buf, []ProviderSnapshot{
		{Name: "a", Snapshot: a},
		{Name: "b", Snapshot: b},
	}); err != nil {
		t.Fatalf("WritePrometheusFleet: %v", err)
	}

	runs := familyRunCounts(t, buf.String())
	// 9 gauges + shaper_requests_total (one family, five labeled series)
	// + breaker = 11 distinct metric names.
	wantFamilies := 11
	if len(runs) != wantFamilies {
		t.Errorf("exported %d distinct metric names, want %d:\n%s", len(runs), wantFamilies, buf.String())
	}
	for name, n := range runs {
		if n != 1 {
			t.Errorf("metric %s forms %d contiguous blocks, want exactly 1:\n%s", name, n, buf.String())
		}
	}

	// Non-vacuity control: the SAME series interleaved per provider must be
	// rejected by the identical check, proving the grouping assertion can
	// fail (this is the shape the old per-provider writer produced).
	interleaved := `shaper_active{provider="a"} 1
shaper_queued{provider="a"} 2
shaper_active{provider="b"} 3
shaper_queued{provider="b"} 0
`
	if runs := familyRunCounts(t, interleaved); runs["shaper_active"] == 1 && runs["shaper_queued"] == 1 {
		t.Fatalf("grouping checker accepted interleaved output - assertion is vacuous")
	}

	// The two-provider block must also contain every expected series.
	for _, want := range []string{
		`shaper_active{provider="a"} 1`,
		`shaper_active{provider="b"} 3`,
		`shaper_requests_total{provider="a",status="2xx"} 2`,
		`shaper_requests_total{provider="b",status="5xx"} 2`,
		`shaper_breaker_state{provider="a"} 0`,
	} {
		if !strings.Contains(buf.String(), want+"\n") {
			t.Errorf("fleet output missing %q:\n%s", want, buf.String())
		}
	}
	if strings.Count(buf.String(), "shaper_breaker_state") != 1 {
		t.Errorf("breaker series must appear once (provider b has none):\n%s", buf.String())
	}
}

func TestWritePrometheusRouteQueueMetrics(t *testing.T) {
	// Per-route queue observability. QueuedByRoute and
	// OldestQueuedAgeByRoute export as method+path-labeled series, one
	// contiguous family per metric name across all providers. Ragged
	// membership on purpose: provider b has no queued routes, so both route
	// families must be omitted for it entirely (no zero-valued filler).
	a := Snapshot{
		Queued: 2,
		QueuedByRoute: map[string]int64{
			"POST /v1/messages":         2,
			"POST /v1/chat/completions": 0, // zero waiters: the series must be dropped
		},
		OldestQueuedAgeByRoute: map[string]time.Duration{
			"POST /v1/messages": 1500 * time.Millisecond,
		},
	}

	var buf bytes.Buffer
	if err := WritePrometheusFleet(&buf, []ProviderSnapshot{
		{Name: "a", Snapshot: a},
		{Name: "b", Snapshot: Snapshot{}},
	}); err != nil {
		t.Fatalf("WritePrometheusFleet: %v", err)
	}
	got := buf.String()

	for _, want := range []string{
		`shaper_route_queued{provider="a",method="POST",path="/v1/messages"} 2`,
		`shaper_route_oldest_queued_seconds{provider="a",method="POST",path="/v1/messages"} 1.500`,
	} {
		if !strings.Contains(got, want+"\n") {
			t.Errorf("route queue output missing %q:\n%s", want, got)
		}
	}
	// Zero-waiter routes are absent (the collector never stores them, but a
	// hand-built snapshot proves the export does not fabricate series).
	if strings.Contains(got, "chat/completions") {
		t.Errorf("zero-waiter route must not be exported:\n%s", got)
	}
	if strings.Contains(got, `provider="b",method=`) {
		t.Errorf("provider b has no queued routes and must not appear in route families:\n%s", got)
	}

	// Both route families stay contiguous (one run each), and the route key
	// without the "METHOD " prefix still exports with an empty method label.
	b := Snapshot{
		QueuedByRoute:          map[string]int64{"GETONLY": 1},
		OldestQueuedAgeByRoute: map[string]time.Duration{"GETONLY": 2 * time.Second},
	}
	buf.Reset()
	if err := WritePrometheusFleet(&buf, []ProviderSnapshot{{Name: "p", Snapshot: b}}); err != nil {
		t.Fatalf("WritePrometheusFleet: %v", err)
	}
	got = buf.String()
	if !strings.Contains(got, `shaper_route_queued{provider="p",method="",path="GETONLY"} 1`+"\n") {
		t.Errorf("malformed route key must degrade to an empty method label:\n%s", got)
	}
	if !strings.Contains(got, `shaper_route_oldest_queued_seconds{provider="p",method="",path="GETONLY"} 2.000`+"\n") {
		t.Errorf("malformed route key age missing:\n%s", got)
	}
	for name, n := range familyRunCounts(t, got) {
		if n != 1 {
			t.Errorf("metric %s forms %d contiguous blocks, want exactly 1:\n%s", name, n, got)
		}
	}

	// Label values are escaped exactly once: escapeLabelValue pre-escapes
	// the value and the label is quoted manually. Formatting the escaped
	// value with %q would re-escape it (path a"b exported as a\"b, parsed
	// back as a\"b instead of a"b) — corrupting the label Prometheus sees.
	esc := Snapshot{
		QueuedByRoute:          map[string]int64{`POST /v1/a"b\c`: 1},
		OldestQueuedAgeByRoute: map[string]time.Duration{`POST /v1/a"b\c`: 3 * time.Second},
	}
	buf.Reset()
	if err := WritePrometheusFleet(&buf, []ProviderSnapshot{{Name: "esc", Snapshot: esc}}); err != nil {
		t.Fatalf("WritePrometheusFleet: %v", err)
	}
	got = buf.String()
	for _, want := range []string{
		`shaper_route_queued{provider="esc",method="POST",path="/v1/a\"b\\c"} 1`,
		`shaper_route_oldest_queued_seconds{provider="esc",method="POST",path="/v1/a\"b\\c"} 3.000`,
	} {
		if !strings.Contains(got, want+"\n") {
			t.Errorf("escaped label output missing %q:\n%s", want, got)
		}
	}

	// Cross-provider contiguity: with TWO providers that both carry queued
	// routes, each route family must still form exactly one contiguous block
	// spanning both providers. A writer that emitted the route lines inside
	// the per-provider grouping (queued_a, age_a, queued_b, age_b) would
	// split both families into two runs — the exposition grouping rule
	// violation this asserts against, and the only shape the single-provider
	// cases above cannot detect.
	both := []ProviderSnapshot{
		{Name: "a", Snapshot: Snapshot{
			QueuedByRoute:          map[string]int64{"POST /v1/messages": 1},
			OldestQueuedAgeByRoute: map[string]time.Duration{"POST /v1/messages": 1500 * time.Millisecond},
		}},
		{Name: "b", Snapshot: Snapshot{
			QueuedByRoute:          map[string]int64{"POST /v1/responses": 2},
			OldestQueuedAgeByRoute: map[string]time.Duration{"POST /v1/responses": 250 * time.Millisecond},
		}},
	}
	buf.Reset()
	if err := WritePrometheusFleet(&buf, both); err != nil {
		t.Fatalf("WritePrometheusFleet: %v", err)
	}
	got = buf.String()
	for _, want := range []string{
		`shaper_route_queued{provider="a",method="POST",path="/v1/messages"} 1`,
		`shaper_route_queued{provider="b",method="POST",path="/v1/responses"} 2`,
		`shaper_route_oldest_queued_seconds{provider="a",method="POST",path="/v1/messages"} 1.500`,
		`shaper_route_oldest_queued_seconds{provider="b",method="POST",path="/v1/responses"} 0.250`,
	} {
		if !strings.Contains(got, want+"\n") {
			t.Errorf("cross-provider route output missing %q:\n%s", want, got)
		}
	}
	for name, n := range familyRunCounts(t, got) {
		if n != 1 {
			t.Errorf("metric %s forms %d contiguous blocks across two contributing providers, want exactly 1:\n%s", name, n, got)
		}
	}
}

// TestWritePrometheusSkipsInvalidUTF8RouteLabels proves the fail-closed label
// rule: a client-supplied request path that is not valid UTF-8 makes the
// reference Prometheus parser reject the ENTIRE document, so the affected
// per-route series is skipped while every other series (both route families,
// other routes, other providers, and the aggregate families) is unaffected.
// Sanitizing is never an option: strings.ToValidUTF8 is not injective and can
// collide two distinct routes into duplicate series.
func TestWritePrometheusSkipsInvalidUTF8RouteLabels(t *testing.T) {
	bad := "POST /v1/\xff\xfe"
	var buf bytes.Buffer
	if err := WritePrometheusFleet(&buf, []ProviderSnapshot{
		{Name: "a", Snapshot: Snapshot{
			Queued: 1,
			QueuedByRoute: map[string]int64{
				bad:                 1,
				"POST /v1/messages": 2,
			},
			OldestQueuedAgeByRoute: map[string]time.Duration{
				bad:                 3 * time.Second,
				"POST /v1/messages": 1500 * time.Millisecond,
			},
		}},
		{Name: "b", Snapshot: Snapshot{
			Queued:                 4,
			QueuedByRoute:          map[string]int64{"POST /v1/responses": 4},
			OldestQueuedAgeByRoute: map[string]time.Duration{"POST /v1/responses": time.Second},
		}},
	}); err != nil {
		t.Fatalf("WritePrometheusFleet: %v", err)
	}
	got := buf.String()
	for _, want := range []string{
		`shaper_route_queued{provider="a",method="POST",path="/v1/messages"} 2`,
		`shaper_route_oldest_queued_seconds{provider="a",method="POST",path="/v1/messages"} 1.500`,
		`shaper_route_queued{provider="b",method="POST",path="/v1/responses"} 4`,
		`shaper_route_oldest_queued_seconds{provider="b",method="POST",path="/v1/responses"} 1.000`,
		`shaper_queued{provider="a"} 1`,
	} {
		if !strings.Contains(got, want+"\n") {
			t.Errorf("missing %q:\n%s", want, got)
		}
	}
	// Every emitted label value is valid UTF-8 — the reference parser's
	// precondition, and the reason the series is skipped rather than sanitized.
	for line := range strings.SplitSeq(got, "\n") {
		open := strings.IndexByte(line, '{')
		closeIdx := strings.IndexByte(line, '}')
		if open < 0 || closeIdx < open {
			continue
		}
		for label := range strings.SplitSeq(line[open+1:closeIdx], ",") {
			if !utf8.ValidString(label) {
				t.Fatalf("label %q in line %q is not valid UTF-8", label, line)
			}
		}
	}
}

// TestWritePrometheusRouteQueueCardinality pins the series-count invariant:
// N waiting routes export exactly N series per route family, idle providers
// export none, and each family stays contiguous.
func TestWritePrometheusRouteQueueCardinality(t *testing.T) {
	routes := map[string]int64{
		"POST /v1/messages":         2,
		"POST /v1/responses":        1,
		"POST /v1/chat/completions": 3,
	}
	ages := map[string]time.Duration{
		"POST /v1/messages":         1500 * time.Millisecond,
		"POST /v1/responses":        500 * time.Millisecond,
		"POST /v1/chat/completions": 2 * time.Second,
	}
	var buf bytes.Buffer
	if err := WritePrometheusFleet(&buf, []ProviderSnapshot{
		{Name: "a", Snapshot: Snapshot{Queued: 6, QueuedByRoute: routes, OldestQueuedAgeByRoute: ages}},
		{Name: "idle", Snapshot: Snapshot{}},
	}); err != nil {
		t.Fatalf("WritePrometheusFleet: %v", err)
	}
	got := buf.String()
	for _, family := range []string{"shaper_route_queued{", "shaper_route_oldest_queued_seconds{"} {
		var n int
		for line := range strings.SplitSeq(got, "\n") {
			if strings.HasPrefix(line, family) {
				n++
			}
		}
		if n != len(routes) {
			t.Errorf("family %s exports %d series, want %d (one per waiting route):\n%s",
				strings.TrimSuffix(family, "{"), n, len(routes), got)
		}
	}
	if strings.Contains(got, `provider="idle",method=`) {
		t.Errorf("idle provider must not appear in route families:\n%s", got)
	}
	for name, n := range familyRunCounts(t, got) {
		if strings.HasPrefix(name, "shaper_route_") && n != 1 {
			t.Errorf("metric %s forms %d contiguous blocks, want exactly 1:\n%s", name, n, got)
		}
	}
}

func TestWritePrometheusReasoningEnvelopeMisses(t *testing.T) {
	a := Snapshot{EnvelopeMisses: map[string]int64{
		"foreign_scope":          1,
		"ephemeral_key_mismatch": 3,
		"keyless":                0, // zero causes are not diagnosis
	}}
	b := Snapshot{}

	var buf bytes.Buffer
	if err := WritePrometheusFleet(&buf, []ProviderSnapshot{
		{Name: "a", Snapshot: a},
		{Name: "b", Snapshot: b},
	}); err != nil {
		t.Fatalf("WritePrometheusFleet: %v", err)
	}
	out := buf.String()
	for _, want := range []string{
		`shaper_reasoning_envelope_misses_total{provider="a",reason="ephemeral_key_mismatch"} 3`,
		`shaper_reasoning_envelope_misses_total{provider="a",reason="foreign_scope"} 1`,
	} {
		if !strings.Contains(out, want+"\n") {
			t.Errorf("missing %q:\n%s", want, out)
		}
	}
	if strings.Contains(out, `reason="keyless"`) {
		t.Errorf("zero-valued reason exported:\n%s", out)
	}
	if strings.Contains(out, `provider="b",reason=`) {
		t.Errorf("provider without misses exported a reason series:\n%s", out)
	}
	if runs := familyRunCounts(t, out); runs["shaper_reasoning_envelope_misses_total"] != 1 {
		t.Errorf("miss family forms %d blocks, want 1:\n%s", runs["shaper_reasoning_envelope_misses_total"], out)
	}
}

// TestWritePrometheusEnvelopeFamilies proves the envelope operation,
// rejection, native-scrub, bytes histogram, and principal families export
// their closed labels, and that the server collector exports JWKS refreshes.
func TestWritePrometheusEnvelopeFamilies(t *testing.T) {
	c := NewCollector()
	c.ObserveEnvelope("seal", "ok", "", 300)
	c.ObserveEnvelope("open", "ok", "", 200)
	c.ObserveEnvelope("open", "miss", "account_mismatch", 200)
	c.ObserveEnvelope("open", "reject", "mac_mismatch", 200)
	c.IncNativeScrubbed("v2")
	c.IncPrincipalAuthRejection("jwt", "missing")

	server := NewServerCollector()
	server.IncJWKSRefresh("jwt", "success")

	var buf bytes.Buffer
	if err := WritePrometheusFleetWithServer(&buf,
		server,
		[]ProviderSnapshot{{Name: "p", Snapshot: c.Snapshot()}},
	); err != nil {
		t.Fatal(err)
	}
	got := buf.String()
	for _, want := range []string{
		`shaper_reasoning_envelope_operations_total{provider="p",op="seal",outcome="ok"} 1`,
		`shaper_reasoning_envelope_operations_total{provider="p",op="open",outcome="ok"} 1`,
		`shaper_reasoning_envelope_operations_total{provider="p",op="open",outcome="miss"} 1`,
		`shaper_reasoning_envelope_operations_total{provider="p",op="open",outcome="reject"} 1`,
		`shaper_reasoning_envelope_misses_total{provider="p",reason="account_mismatch"} 1`,
		`shaper_reasoning_envelope_rejections_total{provider="p",reason="mac_mismatch"} 1`,
		`shaper_reasoning_native_scrubbed_total{provider="p",kind="v2"} 1`,
		`shaper_reasoning_envelope_bytes_bucket{provider="p",op="open",le="256"} 3`,
		`shaper_reasoning_envelope_bytes_bucket{provider="p",op="open",le="+Inf"} 3`,
		`shaper_reasoning_envelope_bytes_sum{provider="p",op="open"} 600`,
		`shaper_reasoning_envelope_bytes_count{provider="p",op="open"} 3`,
		`shaper_principal_auth_rejections_total{provider="p",mode="jwt",reason="missing"} 1`,
		`shaper_principal_jwks_refresh_total{scope="jwt",result="success"} 1`,
	} {
		if !strings.Contains(got, want+"\n") {
			t.Errorf("missing line %q in output:\n%s", want, got)
		}
	}
	// Each metric family must form one contiguous block across every provider
	// and op (the envelope histogram has open and seal series in this output).
	for name, runs := range familyRunCounts(t, got) {
		if runs != 1 {
			t.Errorf("metric %s forms %d contiguous blocks, want 1:\n%s", name, runs, got)
		}
	}
}

// TestWritePrometheusReferenceStoreFamilies proves the reference-store
// operation counters and Stats-backed gauges are exported.
func TestWritePrometheusReferenceStoreFamilies(t *testing.T) {
	server := NewServerCollector()
	server.IncReferenceStoreOperation("p", "memory", "get", "ok")
	server.IncReferenceStoreOperation("p", "memory", "put", "error")
	server.RegisterReferenceStore("p", "memory", func() (int, int64, int64, int, int) {
		return 3, 120, 1, 0, 0
	})
	server.RegisterReferenceStore("q", "memory", func() (int, int64, int64, int, int) {
		return 4, 240, 2, 0, 0
	})
	server.RegisterReferenceStore("p", "redis", func() (int, int64, int64, int, int) {
		return 0, 0, 0, 2, 5
	})

	var buf bytes.Buffer
	if err := WritePrometheusFleetWithServer(&buf, server, nil); err != nil {
		t.Fatal(err)
	}
	got := buf.String()
	for _, want := range []string{
		`shaper_reasoning_reference_store_operations_total{scope="p",backend="memory",op="get",outcome="ok"} 1`,
		`shaper_reasoning_reference_store_operations_total{scope="p",backend="memory",op="put",outcome="error"} 1`,
		`shaper_reasoning_reference_store_entries{scope="p",backend="memory"} 3`,
		`shaper_reasoning_reference_store_bytes{scope="p",backend="memory"} 120`,
		`shaper_reasoning_reference_store_evictions_total{scope="p",backend="memory"} 1`,
		`shaper_reasoning_reference_store_entries{scope="q",backend="memory"} 4`,
		`shaper_reasoning_reference_store_connections{scope="p",backend="redis",state="idle"} 2`,
		`shaper_reasoning_reference_store_connections{scope="p",backend="redis",state="open"} 5`,
	} {
		if !strings.Contains(got, want+"\n") {
			t.Errorf("missing line %q in output:\n%s", want, got)
		}
	}
	// Two stores of one backend must not split a family into interleaved runs.
	for name, runs := range familyRunCounts(t, got) {
		if runs != 1 {
			t.Errorf("family %s forms %d runs, want 1:\n%s", name, runs, got)
		}
	}
}

// TestWritePrometheusSignatureStoreFamily proves the Gemini signature-store
// operation family is exported with its closed labels.
func TestWritePrometheusSignatureStoreFamily(t *testing.T) {
	c := NewCollector()
	c.IncGeminiSignatureStoreOperation("put", "ok")
	c.IncGeminiSignatureStoreOperation("get", "ambiguous")
	var buf bytes.Buffer
	if err := WritePrometheusFleet(&buf, []ProviderSnapshot{{Name: "p", Snapshot: c.Snapshot()}}); err != nil {
		t.Fatal(err)
	}
	got := buf.String()
	for _, want := range []string{
		`shaper_gemini_signature_store_operations_total{provider="p",op="put",outcome="ok"} 1`,
		`shaper_gemini_signature_store_operations_total{provider="p",op="get",outcome="ambiguous"} 1`,
	} {
		if !strings.Contains(got, want+"\n") {
			t.Errorf("missing %q in %s", want, got)
		}
	}
}

func TestWritePrometheusSubscriptionQuotaFamilies(t *testing.T) {
	c := NewCollector()
	reset := time.Unix(1_700_003_600, 0)
	c.ObserveSubscriptionQuota(SubscriptionQuota{
		Primary: SubscriptionWindow{Known: true, UsedPercent: 14.5, WindowMinutes: 300, ResetAt: reset},
		Credits: SubscriptionCredits{Known: true, HasCredits: true},
	}, "header")
	c.ObserveSubscriptionQuota(SubscriptionQuota{
		Secondary: SubscriptionWindow{Known: true, UsedPercent: 6},
	}, "stream")
	var buf bytes.Buffer
	if err := WritePrometheusFleet(&buf, []ProviderSnapshot{{Name: "p", Snapshot: c.Snapshot()}}); err != nil {
		t.Fatal(err)
	}
	got := buf.String()
	for _, want := range []string{
		`shaper_subscription_rate_limit_used_percent{provider="p",window="primary"} 14.5`,
		`shaper_subscription_rate_limit_used_percent{provider="p",window="secondary"} 6`,
		`shaper_subscription_rate_limit_reset_timestamp_seconds{provider="p",window="primary"} 1700003600`,
		`shaper_subscription_rate_limit_window_seconds{provider="p",window="primary"} 18000`,
		`shaper_subscription_credits{provider="p",kind="has_credits"} 1`,
		`shaper_subscription_credits{provider="p",kind="unlimited"} 0`,
		`shaper_subscription_quota_updates_total{provider="p",source="header"} 1`,
		`shaper_subscription_quota_updates_total{provider="p",source="stream"} 1`,
	} {
		if !strings.Contains(got, want+"\n") {
			t.Errorf("missing %q in %s", want, got)
		}
	}
	if strings.Contains(got, "shaper_subscription_credits_balance") {
		t.Errorf("a balance no report carried was exported: %s", got)
	}

	c.ObserveSubscriptionQuota(SubscriptionQuota{
		Credits: SubscriptionCredits{Known: true, HasCredits: true, BalanceKnown: true, Balance: 12.5},
	}, "stream")
	buf.Reset()
	if err := WritePrometheusFleet(&buf, []ProviderSnapshot{{Name: "p", Snapshot: c.Snapshot()}}); err != nil {
		t.Fatal(err)
	}
	if want := `shaper_subscription_credits_balance{provider="p"} 12.5`; !strings.Contains(buf.String(), want+"\n") {
		t.Errorf("missing %q in %s", want, buf.String())
	}
}
