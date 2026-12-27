package transcode

import (
	"context"
	"errors"
	"io"
	"net/http"
	"sync"
)

// continuationReader reads one upstream body, then the next hop's body when the
// exchange queued one, so the converter sees one continuous stream with its own
// monotonic indices.
type continuationReader struct {
	handle *continuationHandle
	// next opens the queued hop, or returns a nil body when there is none. The
	// request it gets is the client's, with a context that ends at Close, so a
	// hop still being dialed cannot outlast the stream it belongs to.
	next    func(*http.Request) (io.ReadCloser, error)
	request *http.Request
	cancel  context.CancelFunc

	// finished means current has ended, and separator holds what is left of the
	// blank line that follows it. Only Read uses them.
	finished  bool
	separator string

	// mu guards current and closed: Close runs while a read, or the switch to
	// the next hop, may still be in progress.
	mu      sync.Mutex
	current io.ReadCloser
	closed  bool
}

// newContinuationReader reads first, then every hop that handle queues for the
// client request r.
func newContinuationReader(
	r *http.Request,
	handle *continuationHandle,
	first io.ReadCloser,
	next func(*http.Request) (io.ReadCloser, error),
) *continuationReader {
	ctx, cancel := context.WithCancel(r.Context())
	return &continuationReader{handle: handle, next: next, request: r.WithContext(ctx), cancel: cancel, current: first}
}

// Read switches to the next hop on EOF, or on the hop's own sentinel.
func (r *continuationReader) Read(p []byte) (int, error) {
	for {
		if r.separator != "" {
			n := copy(p, r.separator)
			r.separator = r.separator[n:]
			return n, nil
		}
		if !r.finished {
			if !r.handle.ended {
				r.mu.Lock()
				current := r.current
				r.mu.Unlock()
				n, err := current.Read(p)
				if n > 0 {
					// Data wins over a simultaneous EOF: the hop switch happens
					// on the next read, after the caller consumed this data.
					return n, nil
				}
				if !errors.Is(err, io.EOF) {
					return n, err
				}
			}
			// A hop may end without the blank line that dispatches its last
			// frame. That frame decides whether another hop is queued, so it
			// must be dispatched before the switch, and must not run into the
			// next hop's first frame. An extra blank line dispatches nothing.
			r.finished = true
			r.separator = "\n\n"
			continue
		}
		next, err := r.next(r.request)
		if err != nil {
			return 0, err
		}
		if next == nil {
			return 0, io.EOF
		}
		if err := r.advance(next); err != nil {
			return 0, err
		}
	}
}

// advance replaces the consumed hop's body with the next one, which it closes
// instead when the reader was closed in the meantime.
func (r *continuationReader) advance(next io.ReadCloser) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.closed {
		// Nothing reads this hop, so its close error has no consumer.
		_ = next.Close()
		return io.ErrClosedPipe
	}
	// The consumed hop's close error cannot affect the next hop.
	_ = r.current.Close()
	r.current = next
	r.finished = false
	return nil
}

// Close closes the active hop's body and abandons a hop still being opened.
func (r *continuationReader) Close() error {
	r.cancel()
	r.mu.Lock()
	defer r.mu.Unlock()
	r.closed = true
	return r.current.Close()
}

// takePending returns and clears the queued hop token.
func (h *continuationHandle) takePending() string {
	if h == nil {
		return ""
	}
	token := h.pending
	h.pending = ""
	h.offered = ""
	h.ready = false
	h.ended = false
	h.advanced = true
	h.reason = ""
	return token
}
