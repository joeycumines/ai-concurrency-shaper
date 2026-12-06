package proxy

import (
	"errors"
	"io"
	"strings"
	"testing"
)

type recordingCloser struct {
	io.Reader
	closed error
	calls  int
}

func (c *recordingCloser) Close() error {
	c.calls++
	return c.closed
}

// The native probing body must propagate its close to the original upstream
// body. Swallowing an upstream close error would hide a failed connection
// from the exchange classification.
func TestNativePrefixBodyClose(t *testing.T) {
	want := errors.New("upstream close failed")
	orig := &recordingCloser{Reader: strings.NewReader("rest"), closed: want}
	body := &nativePrefixBody{Reader: strings.NewReader("prefix"), closer: orig}
	if got := body.Close(); !errors.Is(got, want) {
		t.Fatalf("nativePrefixBody.Close = %v, want %v", got, want)
	}
	if orig.calls != 1 {
		t.Fatalf("original body close calls = %d, want 1", orig.calls)
	}
}
