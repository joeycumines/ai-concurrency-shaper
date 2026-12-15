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
// On HTTP/1.1, net/http starts connReader.backgroundRead() as soon as the body
// hits EOF (or before ServeHTTP when Content-Length == 0). Calling
// SetReadDeadline(time.Now()) after EOF wakes backgroundRead with
// os.ErrDeadlineExceeded and cancels r.Context() on a healthy client. To avoid
// poisoning r.Context():
//   - Zero-length, http.NoBody, and already-buffered handoff requests
//     (HasBufferedBody) skip deadline arming and oversize drain aborts entirely.
//   - If the stamped admission deadline has already expired before reading a
//     live body begins, fail immediately with ErrReadDeadlineExceeded instead
//     of racing SetReadDeadline against EOF.
//   - If the interrupt callback actually armed SetReadDeadline(time.Now())
//     while the read completed at the deadline boundary, never return
//     (body, nil) into downstream handling with a potentially poisoned context;
//     return ErrReadDeadlineExceeded (or readCtx.Err() for a parent expiry).
//   - Oversize close-drain abort runs only when unread bytes may still exist
//     on the wire (ContentLength < 0 or ContentLength > limit+1), never when
//     ContentLength == limit+1 already reached EOF.
func ReadBoundedRequestBody(w http.ResponseWriter, r *http.Request, limit int64) ([]byte, error) {
	origBody := r.Body
	if origBody == http.NoBody || r.ContentLength == 0 || HasBufferedBody(r.Context()) {
		body, err := io.ReadAll(io.LimitReader(origBody, limit+1))
		_ = origBody.Close()
		return body, err
	}

	parentCtx := r.Context()
	// Capture parent state BEFORE arming any interrupt: SetReadDeadline
	// poisoning can cancel the server request context after it fires, so only
	// a parent already done before arming proves a prior disconnect.
	parentDoneBeforeArm := parentCtx.Err() != nil
	parentDeadline, parentHasDeadline := parentCtx.Deadline()
	stamped := AdmissionDeadlineFromContext(parentCtx)
	stampedIsControlling := !stamped.IsZero() && !parentDoneBeforeArm &&
		(!parentHasDeadline || stamped.Before(parentDeadline))

	// If the controlling admission deadline has already expired before reading
	// a live body starts, fail immediately with ErrReadDeadlineExceeded rather
	// than spawning an AfterFunc that races SetReadDeadline against onHitEOF.
	if stampedIsControlling && !time.Now().Before(stamped) {
		if w != nil && http.NewResponseController(w).SetReadDeadline(time.Now()) == nil {
			_ = origBody.Close()
			_ = http.NewResponseController(w).SetReadDeadline(time.Time{})
		} else {
			_ = origBody.Close()
		}
		return nil, ErrReadDeadlineExceeded
	}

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
	// tests, -queue-timeout 0, :unlimited, non-queued passthrough, and
	// buffered handoffs whose stamp was cleared) run the plain read; skipping
	// pre-cancelled contexts avoids racing origBody.Close() on non-deadline
	// writers.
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
	readCtxErr := readCtx.Err()
	deadlineHit := stampedIsControlling && errors.Is(readCtxErr, context.DeadlineExceeded)

	var interruptCtxErr error
	if stopInterrupt != nil {
		// stopInterrupt reports false once the callback goroutine has been
		// SCHEDULED, not when it has finished: wait on interruptDone so its
		// SetReadDeadline/Close cannot land after the reset below.
		if !stopInterrupt() {
			<-interruptDone
			// Sample readCtx.Err() BEFORE cancel(): AfterFunc only runs when
			// readCtx is done, so interruptCtxErr is guaranteed non-nil and
			// captures an expiry that landed between the readCtxErr sample
			// above and stopInterrupt().
			interruptCtxErr = readCtx.Err()
		}
	}
	if cancel != nil {
		cancel()
	}

	// Snapshot whether the AfterFunc callback itself moved the read deadline
	// (distinct from the oversize drain abort below). If it did, SetReadDeadline
	// may have woken HTTP/1.1 backgroundRead() and cancelled r.Context().
	callbackArmedDeadline := interruptArmed.Load()

	// A read that stopped at the size limit left unread bytes only when more
	// than limit+1 bytes exist or the length is unknown (chunked/HTTP2). When
	// ContentLength == limit+1, io.ReadAll already consumed the final byte and
	// started backgroundRead(), so origBody.Close() is a no-op and setting
	// SetReadDeadline(time.Now()) would spuriously cancel r.Context().
	hasUnreadRemainder := err == nil && int64(len(body)) > limit && (r.ContentLength < 0 || r.ContentLength > limit+1)
	if hasUnreadRemainder && !interruptArmed.Load() {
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
	if err == nil && callbackArmedDeadline {
		// The interrupt fired SetReadDeadline(time.Now()) concurrently with
		// EOF; r.Context() may now be poisoned by HTTP/1.1 backgroundRead().
		// Report the expiry honestly using interruptCtxErr rather than
		// returning (body, nil) into a cancelled context.
		if stampedIsControlling && errors.Is(interruptCtxErr, context.DeadlineExceeded) {
			return body, ErrReadDeadlineExceeded
		}
		if interruptCtxErr != nil {
			return body, interruptCtxErr
		}
	}
	return body, err
}
