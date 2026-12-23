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

// Package metrics collects and exposes live proxy metrics via atomics.
//
// A Collector is safe for concurrent use from many goroutines. It tracks
// active requests, queued/waiting requests, total acquisitions, releases,
// timeouts, pass-through counts, and HTTP status code distributions.
//
// It also maintains:
//   - A ring buffer of completed requests for the TUI access log panel.
//   - A live registry of in-flight requests for the TUI in-flight panel.
//   - Per-route aggregate stats and a short-term throughput window.
package metrics

import (
	"cmp"
	"maps"
	"net/http"
	"slices"
	"sync"
	"sync/atomic"
	"time"
)

const (
	statusBuckets    = 6
	maxLogEntries    = 512
	throughputWindow = 10 * time.Second
	throughputSlots  = 100
)

// InFlightEntry tracks a single request that is currently being processed.
type InFlightEntry struct {
	ID        uint64
	Method    string
	Path      string
	Limited   bool
	QueueTime time.Time // when the request was registered, before admission
	StartTime time.Time // when the request started being proxied (zero until then)
}

// Age returns how long this request has been in-flight (being proxied).
func (e InFlightEntry) Age() time.Duration {
	if e.StartTime.IsZero() {
		return 0
	}
	return time.Since(e.StartTime)
}

// TotalAge returns how long since the request was first received (including queue).
func (e InFlightEntry) TotalAge() time.Duration {
	t := e.QueueTime
	if t.IsZero() {
		t = e.StartTime
	}
	if t.IsZero() {
		return 0
	}
	return time.Since(t)
}

// RequestLogEntry is a single completed request record for the TUI log.
type RequestLogEntry struct {
	Time     time.Time
	Method   string
	Path     string
	Status   int
	Duration time.Duration
	Limited  bool
	Aborted  bool
}

// routeStats tracks per-route aggregate counters.
type routeStats struct {
	total    atomic.Int64
	timeouts atomic.Int64
	statuses [statusBuckets]atomic.Int64
}

// Collector holds atomic counters for proxy metrics.
type Collector struct {
	active             atomic.Int64
	queued             atomic.Int64
	totalProxied       atomic.Int64
	totalPass          atomic.Int64
	totalTimeout       atomic.Int64
	totalCancelled     atomic.Int64
	totalCircuitReject atomic.Int64
	totalQueueReject   atomic.Int64
	totalAborted       atomic.Int64

	retriesInFlight atomic.Int64

	statusCounts [statusBuckets]atomic.Int64

	// Per-route stats.
	mu     sync.RWMutex
	routes map[string]*routeStats

	// Reasoning-envelope drops by cause. Bounded by the small closed reason
	// set the transcoder reports.
	envelopeMu     sync.Mutex
	envelopeMisses map[string]int64
	// transformations counts upstream reasoning transformations by
	// dialect and reason.
	transformations map[string]int64
	// signatureOps counts Gemini signature-store operations.
	signatureOps map[string]int64
	// continuationHops counts auto-continuation hops.
	continuationHops map[string]int64

	// Envelope operations by {op,outcome}, rejections by reason, native
	// scrubs by kind, and one bytes histogram per op. envelopeMu guards all
	// four.
	envelopeOps        map[EnvelopeOpKey]int64
	envelopeRejections map[string]int64
	nativeScrubbed     map[string]int64
	envelopeBytes      map[string]*EnvelopeByteHistogram

	// Principal-gate refusals by mode and reason.
	principalMu             sync.Mutex
	principalAuthRejections map[PrincipalRejectionKey]int64

	// Subscription upstream quota, the latest accepted report per mount.
	quotaMu sync.Mutex
	quota   SubscriptionQuota

	// Ring buffer of completed requests.
	logMu    sync.Mutex
	logBuf   [maxLogEntries]RequestLogEntry
	logHead  int
	logCount int

	// Live in-flight registry.
	flightMu   sync.Mutex
	flightSeq  uint64
	flightByID map[uint64]*InFlightEntry

	// Throughput window.
	tpMu       sync.Mutex
	tpGran     time.Duration
	tpSlots    int
	tpCounts   []int
	tpHead     int
	tpLastTick time.Time
	tpStart    time.Time // when the throughput window began (set in NewCollector and Reset)
}

// NewCollector creates a ready-to-use Collector.
func NewCollector() *Collector {
	now := time.Now()
	return &Collector{
		routes:     make(map[string]*routeStats),
		flightByID: make(map[uint64]*InFlightEntry),
		tpGran:     throughputWindow / throughputSlots,
		tpSlots:    throughputSlots,
		tpCounts:   make([]int, throughputSlots),
		tpLastTick: now,
		tpStart:    now,
	}
}

// IncActive increments the active-request counter.
func (c *Collector) IncActive() { c.active.Add(1) }

// DecActive decrements the active-request counter.
func (c *Collector) DecActive() { c.active.Add(-1) }

// IncQueued increments the queued/waiters counter.
func (c *Collector) IncQueued() { c.queued.Add(1) }

// DecQueued decrements the queued/waiters counter.
func (c *Collector) DecQueued() { c.queued.Add(-1) }

// IncProxied increments the clean-completed proxied-through-limiter counter.
// Aborted or otherwise incomplete exchanges are reported through TotalAborted
// and the request log instead of this counter so operators can distinguish
// completed responses from incomplete streams.
func (c *Collector) IncProxied() { c.totalProxied.Add(1) }

// IncPassThrough increments the clean-completed pass-through counter. Aborted
// or otherwise incomplete pass-through exchanges are reported through
// TotalAborted and the request log instead of this counter.
func (c *Collector) IncPassThrough() { c.totalPass.Add(1) }

// IncTimeout increments the total-timeout counter (queue deadline exceeded).
func (c *Collector) IncTimeout() { c.totalTimeout.Add(1) }

// IncCancelled increments the total-cancelled counter (client disconnected while queued).
func (c *Collector) IncCancelled() { c.totalCancelled.Add(1) }

// IncRetryInFlight increments the active retry counter.
func (c *Collector) IncRetryInFlight() { c.retriesInFlight.Add(1) }

// DecRetryInFlight decrements the active retry counter.
func (c *Collector) DecRetryInFlight() { c.retriesInFlight.Add(-1) }

// RetriesInFlightCounter returns a pointer to the atomic counter tracking
// in-flight retries. This enables the retry transport to increment/decrement
// the counter directly without going through the Inc/Dec methods.
func (c *Collector) RetriesInFlightCounter() *atomic.Int64 { return &c.retriesInFlight }

// IncCircuitRejected increments the counter for requests rejected because
// the circuit breaker was OPEN. These are immediate pre-queue rejections,
// distinct from queue timeouts.
func (c *Collector) IncCircuitRejected() { c.totalCircuitReject.Add(1) }

// IncQueueRejected increments the counter for requests rejected because the
// bounded-queue depth limit was reached (the 429 fail-fast admission class).
// Like circuit rejections, these are immediate pre-queue rejections: the
// request never waited for a slot.
func (c *Collector) IncQueueRejected() { c.totalQueueReject.Add(1) }

// EnvelopeOpKey labels one envelope operation series.
type EnvelopeOpKey struct {
	Op      string
	Outcome string
}

// PrincipalRejectionKey labels one principal refusal series.
type PrincipalRejectionKey struct {
	Mode   string
	Reason string
}

// EnvelopeBytesBuckets are the exported upper bounds of the envelope-size
// histogram; the implicit final bucket is +Inf.
var EnvelopeBytesBuckets = []float64{256, 1024, 4096, 16384, 65536, 262144, 1048576}

// EnvelopeByteHistogram is one envelope-size histogram. Counts holds one
// count per EnvelopeBytesBuckets entry (the implicit +Inf bucket is derived);
// the export accumulates them into the cumulative form.
type EnvelopeByteHistogram struct {
	Counts []int64
	Sum    float64
	Count  int64
}

// ObserveEnvelope records one envelope operation: its {op,outcome} series,
// the rejection reason, and the encoded size in the per-op histogram.
func (c *Collector) ObserveEnvelope(op, outcome, reason string, size int) {
	if op == "" || outcome == "" {
		return
	}
	c.envelopeMu.Lock()
	defer c.envelopeMu.Unlock()
	if c.envelopeOps == nil {
		c.envelopeOps = make(map[EnvelopeOpKey]int64)
	}
	c.envelopeOps[EnvelopeOpKey{Op: op, Outcome: outcome}]++
	if outcome == "miss" && reason != "" {
		if c.envelopeMisses == nil {
			c.envelopeMisses = make(map[string]int64)
		}
		c.envelopeMisses[reason]++
	}
	if outcome == "reject" && reason != "" {
		if c.envelopeRejections == nil {
			c.envelopeRejections = make(map[string]int64)
		}
		c.envelopeRejections[reason]++
	}
	if size <= 0 {
		return
	}
	if c.envelopeBytes == nil {
		c.envelopeBytes = make(map[string]*EnvelopeByteHistogram)
	}
	histogram := c.envelopeBytes[op]
	if histogram == nil {
		histogram = &EnvelopeByteHistogram{Counts: make([]int64, len(EnvelopeBytesBuckets)+1)}
		c.envelopeBytes[op] = histogram
	}
	histogram.Sum += float64(size)
	histogram.Count++
	for i, bound := range EnvelopeBytesBuckets {
		if float64(size) <= bound {
			histogram.Counts[i]++
			return
		}
	}
	histogram.Counts[len(EnvelopeBytesBuckets)]++
}

// IncReasoningTransformation records one reasoning transformation an upstream
// applied to a replayed input, by dialect and closed reason.
func (c *Collector) IncReasoningTransformation(dialect, reason string) {
	if dialect == "" || reason == "" {
		return
	}
	c.envelopeMu.Lock()
	if c.transformations == nil {
		c.transformations = make(map[string]int64)
	}
	c.transformations[dialect+"\x00"+reason]++
	c.envelopeMu.Unlock()
}

// IncGeminiSignatureStoreOperation records one signature-store operation
// outcome (op put|get|commit, outcome ok|hit|miss|ambiguous|oversized|evicted|rollback).
func (c *Collector) IncGeminiSignatureStoreOperation(op, outcome string) {
	if op == "" || outcome == "" {
		return
	}
	c.envelopeMu.Lock()
	if c.signatureOps == nil {
		c.signatureOps = make(map[string]int64)
	}
	c.signatureOps[op+"\x00"+outcome]++
	c.envelopeMu.Unlock()
}

// IncContinuationHop records one continuation hop outcome (completed,
// hop_limit, upstream_error, local_error, client_canceled) by upstream dialect.
func (c *Collector) IncContinuationHop(dialect, outcome string) {
	if dialect == "" || outcome == "" {
		return
	}
	c.envelopeMu.Lock()
	if c.continuationHops == nil {
		c.continuationHops = make(map[string]int64)
	}
	c.continuationHops[dialect+"\x00"+outcome]++
	c.envelopeMu.Unlock()
}

// IncNativeScrubbed records one proxy-owned reasoning value scrubbed from a
// native request, by kind.
func (c *Collector) IncNativeScrubbed(kind string) {
	if kind == "" {
		return
	}
	c.envelopeMu.Lock()
	if c.nativeScrubbed == nil {
		c.nativeScrubbed = make(map[string]int64)
	}
	c.nativeScrubbed[kind]++
	c.envelopeMu.Unlock()
}

// IncPrincipalAuthRejection increments the pre-admission principal refusal
// counter for the resolver mode and the closed refusal reason.
func (c *Collector) IncPrincipalAuthRejection(mode, reason string) {
	if mode == "" || reason == "" {
		return
	}
	c.principalMu.Lock()
	if c.principalAuthRejections == nil {
		c.principalAuthRejections = make(map[PrincipalRejectionKey]int64)
	}
	c.principalAuthRejections[PrincipalRejectionKey{Mode: mode, Reason: reason}]++
	c.principalMu.Unlock()
}

// ObserveSubscriptionQuota merges one subscription upstream quota report.
// Only fields the report actually carried overwrite the retained state, so an
// in-band event with just the primary window keeps a known secondary window.
// source is "header" or "stream".
func (c *Collector) ObserveSubscriptionQuota(report SubscriptionQuota, source string) {
	c.quotaMu.Lock()
	defer c.quotaMu.Unlock()
	if report.Plan != "" {
		c.quota.Plan = report.Plan
	}
	if report.Active != "" {
		c.quota.Active = report.Active
	}
	if report.Primary.Known {
		c.quota.Primary = report.Primary
	}
	if report.Secondary.Known {
		c.quota.Secondary = report.Secondary
	}
	if report.Credits.Known {
		c.quota.Credits = report.Credits
	}
	if !report.ObservedAt.IsZero() {
		c.quota.ObservedAt = report.ObservedAt
	}
	switch source {
	case "header":
		c.quota.HeaderUpdates++
	case "stream":
		c.quota.StreamUpdates++
	}
}

// RecordStatus records an HTTP status code.
// A code of 0 is ignored (it indicates the response was never written to).
func (c *Collector) RecordStatus(code int) {
	if code == 0 {
		return
	}
	bucket := code / 100
	if bucket < 0 || bucket >= statusBuckets {
		bucket = 0
	}
	c.statusCounts[bucket].Add(1)
}

// RegisterInFlight registers a new in-flight request and returns an ID
// that must be passed to DeregisterInFlight when the request completes.
func (c *Collector) RegisterInFlight(method, path string, limited bool) uint64 {
	c.flightMu.Lock()
	defer c.flightMu.Unlock()
	c.flightSeq++
	id := c.flightSeq
	now := time.Now()
	// StartTime stays ZERO until admission: the queued state is
	// `StartTime.IsZero()` (the convention InFlightSnapshot's sort and
	// OldestQueuedAge both use), and MarkInFlightStarted sets it when the
	// request starts being proxied. Registration time is carried by QueueTime.
	c.flightByID[id] = &InFlightEntry{
		ID:        id,
		Method:    method,
		Path:      path,
		Limited:   limited,
		QueueTime: now,
	}
	return id
}

// MarkInFlightStarted updates the start time for a request that has been
// queued and is now being proxied. This separates queue time from proxy time.
func (c *Collector) MarkInFlightStarted(id uint64) {
	c.flightMu.Lock()
	defer c.flightMu.Unlock()
	if e, ok := c.flightByID[id]; ok {
		e.StartTime = time.Now()
	}
}

// DeregisterInFlight removes an in-flight request from the live registry.
func (c *Collector) DeregisterInFlight(id uint64) {
	c.flightMu.Lock()
	defer c.flightMu.Unlock()
	delete(c.flightByID, id)
}

// InFlightSnapshot returns a snapshot of all currently in-flight requests.
//
// Requests being proxied come first, oldest StartTime first; requests still
// queued (zero StartTime) follow, oldest QueueTime first. The registration ID
// — unique and never reused, see Reset — breaks any remaining tie, so entries
// with distinct IDs have a fixed relative order independent of the order the
// registry map yields them.
func (c *Collector) InFlightSnapshot() []InFlightEntry {
	out := c.copyInFlight()
	slices.SortFunc(out, func(a, b InFlightEntry) int {
		aQueued, bQueued := a.StartTime.IsZero(), b.StartTime.IsZero()
		if aQueued != bQueued {
			if aQueued {
				return 1 // a request being proxied sorts before a queued one
			}
			return -1
		}
		// Same admission state, so compare the time that state is measured
		// from: the sort key is (queued last, that time oldest first, ID).
		at, bt := a.StartTime, b.StartTime
		if aQueued {
			at, bt = a.QueueTime, b.QueueTime
		}
		if diff := at.Compare(bt); diff != 0 {
			return diff
		}
		return cmp.Compare(a.ID, b.ID)
	})
	return out
}

// copyInFlight copies the in-flight registry under flightMu.
func (c *Collector) copyInFlight() []InFlightEntry {
	c.flightMu.Lock()
	defer c.flightMu.Unlock()
	out := make([]InFlightEntry, 0, len(c.flightByID))
	for _, e := range c.flightByID {
		out = append(out, *e)
	}
	return out
}

// InFlightCount returns the number of currently in-flight requests.
func (c *Collector) InFlightCount() int {
	c.flightMu.Lock()
	defer c.flightMu.Unlock()
	return len(c.flightByID)
}

// RecordRequest records a completed request in the ring buffer and updates
// per-route stats and the throughput window.
func (c *Collector) RecordRequest(method, path, routeKey string, status int, duration time.Duration, limited bool) {
	c.recordRequest(method, path, routeKey, status, duration, limited, false)
}

// RecordAbortedRequest records a request whose handler aborted after reaching
// the response path (for example httputil.ReverseProxy panicking
// http.ErrAbortHandler after a streaming copy error). It is intentionally kept
// separate from RecordRequest so the TUI/log consumers can distinguish a
// committed status from a cleanly completed exchange.
func (c *Collector) RecordAbortedRequest(method, path, routeKey string, status int, duration time.Duration, limited bool) {
	// Publish the request log entry before the aborted counter: a consumer
	// that observes TotalAborted==1 must be able to read the matching log
	// entry without a window where the two views disagree.
	c.recordRequest(method, path, routeKey, status, duration, limited, true)
	c.totalAborted.Add(1)
}

func (c *Collector) recordRequest(method, path, routeKey string, status int, duration time.Duration, limited bool, aborted bool) {
	// Per-route stats are keyed by the route template when the request matched
	// one, so concrete path parameters never create new stat rows.
	key := method + " " + path
	if routeKey != "" {
		key = method + " " + routeKey
	}

	// Update per-route stats.
	c.mu.RLock()
	rs, ok := c.routes[key]
	c.mu.RUnlock()
	if !ok {
		c.mu.Lock()
		rs, ok = c.routes[key]
		if !ok {
			rs = &routeStats{}
			c.routes[key] = rs
		}
		c.mu.Unlock()
	}
	rs.total.Add(1)
	if status == http.StatusGatewayTimeout || status == http.StatusServiceUnavailable {
		rs.timeouts.Add(1)
	}
	if status >= 0 && status/100 < statusBuckets {
		rs.statuses[status/100].Add(1)
	}

	// Record in ring buffer.
	entry := RequestLogEntry{
		Time:     time.Now(),
		Method:   method,
		Path:     path,
		Status:   status,
		Duration: duration,
		Limited:  limited,
		Aborted:  aborted,
	}
	c.logMu.Lock()
	c.logBuf[c.logHead] = entry
	c.logHead = (c.logHead + 1) % maxLogEntries
	if c.logCount < maxLogEntries {
		c.logCount++
	}
	c.logMu.Unlock()

	// Record in throughput window.
	c.tpMu.Lock()
	c.advanceThroughputWindow()
	c.tpCounts[c.tpHead]++
	c.tpMu.Unlock()
}

// advanceThroughputWindow advances the throughput ring buffer to the current
// time, zeroing expired slots. Must be called with c.tpMu held. This is
// called from RecordRequest (to position the write head), and from
// Throughput/ThroughputSparkline (to ensure the window is current at read
// time even when no traffic is arriving — preventing frozen non-zero RPS
// after traffic stops).
func (c *Collector) advanceThroughputWindow() {
	now := time.Now()
	elapsed := now.Sub(c.tpLastTick)
	if elapsed < 0 {
		return
	}
	adv := int(elapsed / c.tpGran)
	if adv <= 0 {
		return
	}
	actualAdv := adv
	if adv > c.tpSlots {
		adv = c.tpSlots
	}
	for i := 0; i < adv; i++ {
		c.tpHead = (c.tpHead + 1) % c.tpSlots
		c.tpCounts[c.tpHead] = 0
	}
	// Use additive advancement instead of assigning now directly.
	// When elapsed is not a perfect multiple of tpGran, the remainder
	// would be discarded by tpLastTick = now, causing the ring buffer's
	// internal clock to drift slower than real time and inflating RPS.
	// By advancing by the exact discrete multiple, the remainder carries
	// forward to the next call.
	c.tpLastTick = c.tpLastTick.Add(time.Duration(actualAdv) * c.tpGran)
}

// LogEntries returns recent log entries in chronological order (oldest first).
func (c *Collector) LogEntries() []RequestLogEntry {
	c.logMu.Lock()
	defer c.logMu.Unlock()
	n := c.logCount
	if n == 0 {
		return nil
	}
	out := make([]RequestLogEntry, n)
	start := (c.logHead - n + maxLogEntries) % maxLogEntries
	for i := range n {
		out[i] = c.logBuf[(start+i)%maxLogEntries]
	}
	return out
}

// Throughput returns requests per second over the sliding window.
// The ring buffer is advanced to the current time before reading, so
// stale non-zero RPS is never reported after traffic stops.
// During the first window-duration of the collector's life (or after a
// Reset), throughput is computed over the actual elapsed time since the
// window started, so it is not under-reported during ramp-up. Once the
// window is fully filled, the denominator is the full window duration,
// producing accurate steady-state RPS.
func (c *Collector) Throughput() float64 {
	c.tpMu.Lock()
	defer c.tpMu.Unlock()
	c.advanceThroughputWindow()
	var total int
	for _, v := range c.tpCounts {
		total += v
	}
	window := float64(c.tpSlots) * c.tpGran.Seconds()
	if window <= 0 {
		return 0
	}
	// Use the actual elapsed time since the window started (tpStart),
	// capped at the full window size. Before the fix, this used
	// time.Since(c.tpLastTick) which measures only the time since the
	// last ring-buffer slot advancement (~100ms), dividing the total
	// count across all 100 slots by a fraction of a second and
	// producing ~100-200x inflated RPS.
	elapsed := time.Since(c.tpStart)
	if elapsed <= 0 {
		if total > 0 {
			// Edge case: clock hasn't advanced — attribute all counts
			// to the minimum granule to avoid returning infinity.
			return float64(total) / c.tpGran.Seconds()
		}
		return 0
	}
	effectiveWindow := elapsed.Seconds()
	if effectiveWindow > window {
		effectiveWindow = window
	}
	if effectiveWindow <= 0 {
		return 0
	}
	return float64(total) / effectiveWindow
}

// ThroughputSparkline returns per-slot counts for a sparkline visualization.
// The ring buffer is advanced to the current time before reading, so
// stale counts are never reported after traffic stops.
func (c *Collector) ThroughputSparkline(width int) []int {
	c.tpMu.Lock()
	defer c.tpMu.Unlock()
	c.advanceThroughputWindow()
	if width <= 0 || width > c.tpSlots {
		width = c.tpSlots
	}
	out := make([]int, width)
	step := float64(c.tpSlots) / float64(width)
	for i := 0; i < width; i++ {
		var sum int
		start := int(float64(i) * step)
		end := min(int(float64(i+1)*step), c.tpSlots)
		for j := start; j < end; j++ {
			idx := (c.tpHead + 1 + j) % c.tpSlots
			sum += c.tpCounts[idx]
		}
		out[i] = sum
	}
	return out
}

// RouteStats returns a copy of per-route stats.
func (c *Collector) RouteStats() map[string]RouteStat {
	c.mu.RLock()
	defer c.mu.RUnlock()
	out := make(map[string]RouteStat, len(c.routes))
	for k, v := range c.routes {
		var s RouteStat
		s.Total = v.total.Load()
		s.Timeouts = v.timeouts.Load()
		for i := range v.statuses {
			s.Statuses[i] = v.statuses[i].Load()
		}
		out[k] = s
	}
	return out
}

// RouteStat is a point-in-time copy of per-route counters.
type RouteStat struct {
	Total    int64
	Timeouts int64
	Statuses [6]int64
}

// Reset zeroes cumulative counters and derived state.
// Note: active, queued, and retriesInFlight are runtime-derived values (they
// reflect actual in-flight operations) and are NOT reset — resetting them
// while goroutines are mid-request would cause atomic underflow when
// DecActive/DecQueued/DecRetryInFlight fire.
func (c *Collector) Reset() {
	c.totalProxied.Store(0)
	c.totalPass.Store(0)
	c.totalTimeout.Store(0)
	c.totalCancelled.Store(0)
	c.totalCircuitReject.Store(0)
	c.totalQueueReject.Store(0)
	c.totalAborted.Store(0)
	for i := range c.statusCounts {
		c.statusCounts[i].Store(0)
	}
	c.mu.Lock()
	c.routes = make(map[string]*routeStats)
	c.mu.Unlock()
	c.envelopeMu.Lock()
	c.envelopeMisses = nil
	c.envelopeOps = nil
	c.envelopeRejections = nil
	c.nativeScrubbed = nil
	c.envelopeBytes = nil
	c.transformations = nil
	c.signatureOps = nil
	c.continuationHops = nil
	c.envelopeMu.Unlock()
	c.principalMu.Lock()
	c.principalAuthRejections = nil
	c.principalMu.Unlock()
	c.quotaMu.Lock()
	c.quota = SubscriptionQuota{}
	c.quotaMu.Unlock()
	c.logMu.Lock()
	c.logHead = 0
	c.logCount = 0
	c.logMu.Unlock()
	c.flightMu.Lock()
	c.flightByID = make(map[uint64]*InFlightEntry)
	// flightSeq deliberately keeps its value: IDs stay unique and monotonic
	// across a Reset, so an ID can never name two different requests.
	c.flightMu.Unlock()
	c.tpMu.Lock()
	for i := range c.tpCounts {
		c.tpCounts[i] = 0
	}
	c.tpHead = 0
	now := time.Now()
	c.tpLastTick = now
	c.tpStart = now
	c.tpMu.Unlock()
}

// Snapshot returns a copy of all metrics. Each view is read under its own lock,
// one after another, so a view is internally consistent but the views are not
// one atomic instant: a request may complete while the snapshot is being
// assembled and so be missing from one view while present in another.
func (c *Collector) Snapshot() Snapshot {
	var s Snapshot
	s.Active = c.active.Load()
	s.Queued = c.queued.Load()
	s.TotalProxied = c.totalProxied.Load()
	s.TotalPassThrough = c.totalPass.Load()
	s.TotalTimeout = c.totalTimeout.Load()
	s.TotalCancelled = c.totalCancelled.Load()
	s.TotalCircuitRejected = c.totalCircuitReject.Load()
	s.TotalQueueRejected = c.totalQueueReject.Load()
	s.TotalAborted = c.totalAborted.Load()
	for i := range c.statusCounts {
		s.StatusCounts[i] = c.statusCounts[i].Load()
	}
	s.LogEntries = c.LogEntries()
	s.Throughput = c.Throughput()
	s.Sparkline = c.ThroughputSparkline(60)
	s.RouteStats = c.RouteStats()
	s.InFlight = c.InFlightSnapshot()
	var limited, passthrough int64
	for _, e := range s.InFlight {
		if e.Limited {
			limited++
		} else {
			passthrough++
		}
	}
	s.InFlightLimited = limited
	s.InFlightPassthrough = passthrough
	s.RetriesInFlight = c.retriesInFlight.Load()

	c.envelopeMu.Lock()
	if len(c.envelopeMisses) > 0 {
		s.EnvelopeMisses = make(map[string]int64, len(c.envelopeMisses))
		maps.Copy(s.EnvelopeMisses, c.envelopeMisses)
	}
	if len(c.envelopeOps) > 0 {
		s.EnvelopeOperations = make(map[EnvelopeOpKey]int64, len(c.envelopeOps))
		maps.Copy(s.EnvelopeOperations, c.envelopeOps)
	}
	if len(c.envelopeRejections) > 0 {
		s.EnvelopeRejections = make(map[string]int64, len(c.envelopeRejections))
		maps.Copy(s.EnvelopeRejections, c.envelopeRejections)
	}
	if len(c.nativeScrubbed) > 0 {
		s.NativeScrubbed = make(map[string]int64, len(c.nativeScrubbed))
		maps.Copy(s.NativeScrubbed, c.nativeScrubbed)
	}
	if len(c.transformations) > 0 {
		s.ReasoningTransformations = make(map[string]int64, len(c.transformations))
		maps.Copy(s.ReasoningTransformations, c.transformations)
	}
	if len(c.signatureOps) > 0 {
		s.GeminiSignatureOperations = make(map[string]int64, len(c.signatureOps))
		maps.Copy(s.GeminiSignatureOperations, c.signatureOps)
	}
	if len(c.continuationHops) > 0 {
		s.ContinuationHops = make(map[string]int64, len(c.continuationHops))
		maps.Copy(s.ContinuationHops, c.continuationHops)
	}
	if len(c.envelopeBytes) > 0 {
		s.EnvelopeBytes = make(map[string]*EnvelopeByteHistogram, len(c.envelopeBytes))
		for op, histogram := range c.envelopeBytes {
			copied := *histogram
			copied.Counts = append([]int64(nil), histogram.Counts...)
			s.EnvelopeBytes[op] = &copied
		}
	}
	c.envelopeMu.Unlock()
	c.principalMu.Lock()
	if len(c.principalAuthRejections) > 0 {
		s.PrincipalAuthRejections = make(map[PrincipalRejectionKey]int64, len(c.principalAuthRejections))
		maps.Copy(s.PrincipalAuthRejections, c.principalAuthRejections)
	}
	c.principalMu.Unlock()

	c.quotaMu.Lock()
	s.SubscriptionQuota = c.quota
	c.quotaMu.Unlock()

	// Calculate oldest queued age from in-flight snapshot.
	var oldestQueue time.Duration
	for _, e := range s.InFlight {
		if e.Limited && e.StartTime.IsZero() && !e.QueueTime.IsZero() {
			if age := time.Since(e.QueueTime); age > oldestQueue {
				oldestQueue = age
			}
		}
	}
	s.OldestQueuedAge = oldestQueue

	// Per-route queue view: queued counts and oldest queued age
	// keyed by the same "METHOD /path" key RouteStats uses, derived from the
	// in-flight registry (Limited + not yet started = waiting for a slot).
	queuedByRoute := make(map[string]int64)
	oldestByRoute := make(map[string]time.Duration)
	for _, e := range s.InFlight {
		if !e.Limited || !e.StartTime.IsZero() || e.QueueTime.IsZero() {
			continue
		}
		key := e.Method + " " + e.Path
		queuedByRoute[key]++
		age := time.Since(e.QueueTime)
		if age > oldestByRoute[key] {
			oldestByRoute[key] = age
		}
	}
	s.QueuedByRoute = queuedByRoute
	s.OldestQueuedAgeByRoute = oldestByRoute

	return s
}

// Snapshot is a serialised view of Collector. Its views are assembled one
// after another rather than atomically, so a request that completes mid-read
// can be missing from one view while present in another.
type Snapshot struct {
	Active int64
	Queued int64
	// TotalProxied and TotalPassThrough are clean completion counters. Incomplete
	// exchanges increment TotalAborted and carry Aborted=true in LogEntries so the
	// dashboard can show them separately. Status buckets may still include the
	// committed status of an aborted exchange.
	TotalProxied         int64
	TotalPassThrough     int64
	TotalTimeout         int64
	TotalCancelled       int64
	TotalCircuitRejected int64
	TotalQueueRejected   int64
	TotalAborted         int64
	StatusCounts         [6]int64
	LogEntries           []RequestLogEntry
	Throughput           float64
	Sparkline            []int
	RouteStats           map[string]RouteStat
	InFlight             []InFlightEntry
	InFlightLimited      int64
	InFlightPassthrough  int64
	RetriesInFlight      int64
	OldestQueuedAge      time.Duration
	// QueuedByRoute / OldestQueuedAgeByRoute break the aggregate queue view
	// down per route (key "METHOD /path", matching RouteStats): which routes
	// are waiting for admission and how long the oldest waiter has waited.
	QueuedByRoute          map[string]int64
	OldestQueuedAgeByRoute map[string]time.Duration
	CircuitBreaker         *CBStats
	// EnvelopeMisses counts dropped reasoning-envelope parts by cause, e.g.
	// ephemeral_key_mismatch or foreign_scope.
	EnvelopeMisses map[string]int64
	// PrincipalAuthRejections counts pre-admission principal refusals by
	// mode and reason.
	PrincipalAuthRejections map[PrincipalRejectionKey]int64
	// EnvelopeOperations counts seal/open outcomes.
	EnvelopeOperations map[EnvelopeOpKey]int64
	// EnvelopeRejections counts refused envelopes by reason.
	EnvelopeRejections map[string]int64
	// NativeScrubbed counts proxy-owned reasoning values scrubbed from
	// native requests by kind.
	NativeScrubbed map[string]int64
	// EnvelopeBytes holds one envelope-size histogram per operation.
	EnvelopeBytes map[string]*EnvelopeByteHistogram
	// ReasoningTransformations counts upstream reasoning transformations,
	// keyed as "dialect\x00reason".
	ReasoningTransformations map[string]int64
	// GeminiSignatureOperations counts signature-store operations, keyed as
	// "op\x00outcome".
	GeminiSignatureOperations map[string]int64
	// ContinuationHops counts continuation hops, keyed as "dialect\x00outcome".
	ContinuationHops map[string]int64
	// SubscriptionQuota is the latest quota telemetry a subscription
	// upstream reported through HTTP headers or in-band stream frames.
	SubscriptionQuota SubscriptionQuota
}

// SubscriptionQuota is the most recent vendor-reported quota state for one
// subscription mount. A zero window or credits value means "not reported";
// ObservedAt marks the last accepted report.
type SubscriptionQuota struct {
	Plan       string
	Active     string
	Primary    SubscriptionWindow
	Secondary  SubscriptionWindow
	Credits    SubscriptionCredits
	ObservedAt time.Time
	// HeaderUpdates and StreamUpdates count accepted reports by source.
	HeaderUpdates int64
	StreamUpdates int64
}

// SubscriptionWindow is one rolling quota window. ResetAt is absolute.
type SubscriptionWindow struct {
	Known         bool
	UsedPercent   float64
	WindowMinutes int64
	ResetAt       time.Time
}

// SubscriptionCredits is the credit balance a plan may spill into.
type SubscriptionCredits struct {
	Known      bool
	HasCredits bool
	Unlimited  bool
	Balance    float64
}

// CBStats is a snapshot of circuit breaker state for the TUI.
type CBStats struct {
	State               string
	Failures            int64
	ConsecutiveFailures int64
	TotalFailures       int64
	TotalSuccesses      int64
	CurrentPenalty      time.Duration
	NextRetry           time.Time
}
