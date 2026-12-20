package transcode

import (
	"errors"
	"io"
)

// continuationReader reads one upstream body, then the next hop's body when the
// exchange queued one, so the converter sees one continuous stream with its own
// monotonic indices.
type continuationReader struct {
	current io.ReadCloser
	next    func() (io.ReadCloser, error)
}

// Read switches to the next hop on EOF.
func (r *continuationReader) Read(p []byte) (int, error) {
	for {
		n, err := r.current.Read(p)
		if n > 0 {
			// Data wins over a simultaneous EOF: the hop switch happens on the
			// next read, after the caller consumed this data.
			return n, nil
		}
		if !errors.Is(err, io.EOF) {
			return n, err
		}
		nextBody, nextErr := r.next()
		if nextErr != nil {
			return 0, nextErr
		}
		if nextBody == nil {
			return 0, io.EOF
		}
		// The consumed hop's close error cannot affect the next hop.
		_ = r.current.Close()
		r.current = nextBody
	}
}

// Close closes the active hop's body.
func (r *continuationReader) Close() error { return r.current.Close() }

// takePending returns and clears the queued hop token.
func (h *continuationHandle) takePending() string {
	if h == nil {
		return ""
	}
	token := h.pending
	h.pending = ""
	h.offered = ""
	h.ready = false
	h.advanced = true
	h.reason = ""
	return token
}
