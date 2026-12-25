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

package proxy

import (
	"github.com/joeycumines/ai-concurrency-shaper/internal/metrics"
	"github.com/joeycumines/ai-concurrency-shaper/internal/transcode"
)

// envelopeMetrics adapts the provider metrics collector to the transcode
// envelope observer, so the metrics package stays independent of the
// transcode types.
type envelopeMetrics struct {
	collector *metrics.Collector
}

// ObserveEnvelope implements transcode.EnvelopeObserver.
func (m envelopeMetrics) ObserveEnvelope(event transcode.EnvelopeEvent) {
	if m.collector == nil {
		return
	}
	m.collector.ObserveEnvelope(event.Op, event.Outcome, event.Reason, event.Bytes)
}
