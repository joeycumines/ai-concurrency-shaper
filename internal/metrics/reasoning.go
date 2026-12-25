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

// EnvelopeOpKey labels one envelope operation series.
type EnvelopeOpKey struct {
	Op      string
	Outcome string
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
// outcome (op put|get|commit|evict, outcome ok|hit|miss|ambiguous|oversized|evicted|rollback).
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
