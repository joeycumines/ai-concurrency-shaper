package transcode

import (
	"context"
	"errors"
	"io"
	"net/http"
	"sync/atomic"
	"time"
)

// ErrReadDeadlineExceeded marks a handler-phase request body read cut short
// by the stamped admission deadline (queue timeout). Callers render 504
// "queue timeout" and count the timeout metric; a client disconnect or a
// shorter parent-context deadline keeps its transport error instead.
var ErrReadDeadlineExceeded = errors.New("read request body: admission deadline exceeded")

// ReadBoundedRequestBody reads up to limit+1 bytes from r.Body, closes the
// original body, and interrupts a stalled upload when the stamped admission
// deadline (or an active parent deadline) expires.
//
// (*http.body).Read holds the body mutex across the socket read, so Close
// alone blocks until the read returns; moving the connection read deadline to
// now breaks the read, with origBody.Close as the fallback for ResponseWriters
// without deadline support.
//
// A body that arrived whole is returned with err == nil even if the deadline
// fired in the gap after the final byte arrived, so a compliant client at the
// bound is not spuriously failed. When a failed read was cut by the stamped
// admission deadline (strictly earlier than any parent deadline), the error is
// ErrReadDeadlineExceeded; partial bytes are still returned for callers that
// replay read errors.
func ReadBoundedRequestBody(w http.ResponseWriter, r *http.Request, limit int64) ([]byte, error) {
	origBody := r.Body
	parentCtx := r.Context()
	// Capture parent state BEFORE arming any interrupt: SetReadDeadline
	// poisoning can cancel the server request context after it fires, so only
	// a parent already done before arming proves a prior disconnect.
	parentDoneBeforeArm := parentCtx.Err() != nil
	parentDeadline, parentHasDeadline := parentCtx.Deadline()
	stamped := AdmissionDeadlineFromContext(parentCtx)

	readCtx := parentCtx
	var cancel context.CancelFunc
	var stopInterrupt func() bool
	// interruptArmed records that the callback (or oversize drain abort)
	// actually moved the connection read deadline, so only then is the
	// post-close reset owed.
	var interruptArmed atomic.Bool
	interruptDone := make(chan struct{})

	// Arm the interrupt only when a deadline bounds this read (a stamped
	// admission deadline or an active parent deadline) and the parent is not
	// already done. Unstamped reads without a parent deadline (direct handler
	// tests, -queue-timeout 0, :unlimited, non-queued passthrough) run the
	// plain read; skipping pre-cancelled contexts avoids racing
	// origBody.Close() on non-deadline writers.
	if (!stamped.IsZero() || parentHasDeadline) && !parentDoneBeforeArm {
		if !stamped.IsZero() {
			readCtx, cancel = context.WithDeadline(parentCtx, stamped)
		}
		stopInterrupt = context.AfterFunc(readCtx, func() {
			defer close(interruptDone)
			if w != nil && http.NewResponseController(w).SetReadDeadline(time.Now()) == nil {
				interruptArmed.Store(true)
				return
			}
			_ = origBody.Close()
		})
	}

	body, err := io.ReadAll(io.LimitReader(origBody, limit+1))

	// Capture attribution BEFORE disarming, closing, or canceling: the
	// interrupt's own socket poison can cancel parentCtx a moment later. Only
	// an expiry of the stamped admission deadline (strictly earlier than any
	// parent deadline) attributes to ErrReadDeadlineExceeded.
	deadlineHit := !stamped.IsZero() && !parentDoneBeforeArm &&
		(!parentHasDeadline || stamped.Before(parentDeadline)) &&
		errors.Is(readCtx.Err(), context.DeadlineExceeded)

	if stopInterrupt != nil {
		// stopInterrupt reports false once the callback goroutine has been
		// SCHEDULED, not when it has finished: wait on interruptDone so its
		// SetReadDeadline/Close cannot land after the reset below.
		if !stopInterrupt() {
			<-interruptDone
		}
	}
	if cancel != nil {
		cancel()
	}

	// A read that stopped at the size limit left unread bytes: without an
	// expired deadline the HTTP/1.1 close would drain up to 256 KiB from a
	// possibly-stalled client while holding the slot. Abort that drain.
	if err == nil && int64(len(body)) > limit && !interruptArmed.Load() {
		if w != nil && http.NewResponseController(w).SetReadDeadline(time.Now()) == nil {
			interruptArmed.Store(true)
		}
	}
	_ = origBody.Close()

	// Lift the read deadline this read armed before dispatch (HTTP/2 stream
	// deadlines outlive the handler otherwise; HTTP/1.1 keep-alive reuse must
	// not inherit an expired deadline).
	if interruptArmed.Load() && w != nil {
		_ = http.NewResponseController(w).SetReadDeadline(time.Time{})
	}

	if err != nil && deadlineHit {
		return body, ErrReadDeadlineExceeded
	}
	return body, err
}
