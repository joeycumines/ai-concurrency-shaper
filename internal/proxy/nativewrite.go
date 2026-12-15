// Copyright (C) 2026 Joseph Cumines
//
// This program is free software: you can redistribute it and/or modify
// it under the terms of the GNU General Public License as published by
// the Free Software Foundation, either expressed or implied.  See the
// GNU General Public License for more details.

// You should have received a copy of the GNU General Public License
// along with this program.  If not, see <https://www.gnu.org/licenses/>.

package proxy

import (
	"net/http"

	"github.com/joeycumines/ai-concurrency-shaper/internal/transcode"
)

// writeNativeDialectError renders a local error in the route's client
// dialect. Chat has no client error shape of its own, so it uses the
// OpenAI (responses) envelope like every other non-messages path.
//
// Every refusal from this path is a proxy-local fact: the upstream was never
// contacted, so the recorder's proxyGeneratedError is set for the rendered
// status at any code (4xx and 5xx alike) — the exchange classification must
// count it as a local failure, never an upstream one, and a HALF_OPEN probe
// must never close on it. A purely local bug must not open the circuit breaker
// against a healthy upstream.
//
// When the streaming representation was already committed before admission
// (SSE queue comments), the status is fixed and the request is locked to the
// stream, so the refusal is delivered as the dialect's SSE error terminal —
// never as a JSON body spliced into a committed stream, and never as the
// upstream-blame ": queue-wait failed: upstream" close comment, which would
// misattribute a purely local refusal.
func writeNativeDialectError(w http.ResponseWriter, r *http.Request, protocol transcode.NativeProtocol, status int, message string) {
	target := transcode.ClientResponses
	switch protocol {
	case transcode.NativeMessages:
		target = transcode.ClientMessages
	case transcode.NativeGemini:
		target = transcode.ClientGemini
	case transcode.NativeInteractions:
		target = transcode.ClientInteractions
	}
	{
		// Set regardless of an earlier write: under the SSE queue comments the
		// 200 commit already marked the exchange terminal, and the fact is a
		// classification input, not a WriteHeader guard. Without it a local
		// refusal would be classified from the status (or its override) as an
		// upstream outcome and could open the breaker or close a probe against
		// a healthy upstream.
		if rec := recorderFrom(w); rec != nil {
			rec.proxyGeneratedError = true
		}
	}
	apiErr := transcode.CanonicalAPIError{
		Status:  status,
		Message: message,
	}
	if r != nil && transcode.CommittedStreamFromContext(r.Context()) {
		_ = transcode.WriteCommittedStreamError(w, target, apiErr)
		return
	}
	_ = transcode.WriteDialectHTTPError(w, target, apiErr)
}
