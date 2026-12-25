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

package retry

import "net/http"

// BreakerEpochKey is the context key for the circuit breaker epoch obtained
// by the proxy's pre-check Allow() call. When retries are enabled, the proxy
// calls Breaker.Allow() before dispatching the request to the retry transport.
// The retry transport does NOT call Allow() on the first attempt (attempt 0) —
// it relies on the proxy's pre-check. Without this context handoff, the retry
// transport's breakerEpoch would be 0 for the first attempt, causing
// RecordFailure(..., epoch=0) to bypass the stale-probe guard in
// circuitbreaker.RecordFailure (which skips epoch checks when epoch == 0).
// The proxy injects the epoch via r.WithContext(context.WithValue(..., BreakerEpochKey, epoch)),
// and the retry transport extracts it before the retry loop.
//
// breakerEpochKeyType is an unexported distinct type to prevent context key
// collisions with struct{}{} or any other package's keys, satisfying go vet.
type breakerEpochKeyType struct{}

var BreakerEpochKey = breakerEpochKeyType{}

// admittedBreakerEpoch returns the epoch the first attempt of a RoundTrip runs
// under. That is the proxy's own admission, unless an earlier RoundTrip of the
// same exchange (a continuation hop follows one) was retried: each retry is
// admitted under a new epoch, so the last recorded attempt then names the probe
// that is still unresolved.
func admittedBreakerEpoch(req *http.Request) uint64 {
	ctx := req.Context()
	if attempt, _ := ctx.Value(breakerAttemptKey).(*BreakerAttempt); attempt != nil && !attempt.StartedAt.IsZero() {
		return attempt.Epoch
	}
	epoch, _ := ctx.Value(BreakerEpochKey).(uint64)
	return epoch
}
