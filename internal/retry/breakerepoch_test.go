package retry

import (
	"context"
	"net/http/httptest"
	"testing"
	"time"
)

// TestAdmittedBreakerEpochPrefersRecordedAttempt proves a continuation hop's
// RoundTrip inherits the epoch of the last recorded attempt (an earlier hop's
// retry may have opened a new HALF_OPEN probe) instead of the epoch the proxy
// stamped on the request before the exchange.
func TestAdmittedBreakerEpochPrefersRecordedAttempt(t *testing.T) {
	req := httptest.NewRequest("GET", "http://example.test/", nil)
	if got := admittedBreakerEpoch(req); got != 0 {
		t.Fatalf("epoch without any value = %d, want 0", got)
	}
	req = req.WithContext(context.WithValue(req.Context(), BreakerEpochKey, uint64(3)))
	if got := admittedBreakerEpoch(req); got != 3 {
		t.Fatalf("epoch from the admission context = %d, want 3", got)
	}
	attempt := &BreakerAttempt{StartedAt: time.Now(), Epoch: 7}
	req = req.WithContext(WithBreakerAttempt(req.Context(), attempt))
	if got := admittedBreakerEpoch(req); got != 7 {
		t.Fatalf("epoch from the recorded attempt = %d, want 7", got)
	}
	attempt.StartedAt = time.Time{}
	if got := admittedBreakerEpoch(req); got != 3 {
		t.Fatalf("unstarted attempt fell back to %d, want 3", got)
	}
}
