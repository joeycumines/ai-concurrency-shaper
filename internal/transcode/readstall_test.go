package transcode

import (
	"io"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"
)

// TestTranscodedStalledUploadBoundedByAdmissionDeadline pins the
// interruptible transcoded body read against regression to Close-only:
// a client that sends a partial body and then stalls must be cut off
// at the stamped admission deadline with the queue-timeout outcome
// (504), promptly — a Close-only interrupt would block forever on the
// body mutex the stalled Read holds. Real server: only a real socket
// exercises SetReadDeadline; recorders report ErrNotSupported and
// cannot prove this.
func TestTranscodedStalledUploadBoundedByAdmissionDeadline(t *testing.T) {
	mapping := responsesMapping(t)
	handler := testHandler(t, mapping, func(req *http.Request) (*http.Response, error) {
		t.Error("upstream must not be contacted for a stalled upload")
		return nil, io.ErrUnexpectedEOF
	})

	pipeReader, pipeWriter := io.Pipe()
	defer pipeReader.Close()

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		deadline := time.Now().Add(300 * time.Millisecond)
		r = r.WithContext(WithAdmissionDeadline(r.Context(), deadline))
		handler.ServeHTTP(w, r)
	}))
	defer srv.Close()
	// Registered after the server close so it runs first: on failure the
	// handler is blocked reading the pipe, and closing the server first
	// would wait for it forever.
	defer pipeWriter.Close()

	type result struct {
		status int
		body   string
	}
	done := make(chan result, 1)
	go func() {
		req, err := http.NewRequest(http.MethodPost, srv.URL+"/v1/responses", pipeReader)
		if err != nil {
			done <- result{status: -1, body: err.Error()}
			return
		}
		req.Header.Set("Content-Type", "application/json")
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			done <- result{status: -2, body: err.Error()}
			return
		}
		defer resp.Body.Close()
		data, _ := io.ReadAll(resp.Body)
		done <- result{status: resp.StatusCode, body: string(data)}
	}()

	// Partial body, then silence: the handler is blocked in ReadAll.
	if _, err := pipeWriter.Write([]byte(`{"model":"m","input":"x"`)); err != nil {
		t.Fatal(err)
	}
	select {
	case got := <-done:
		if got.status != http.StatusGatewayTimeout {
			t.Fatalf("stalled upload outcome = %d (%s), want 504 queue timeout", got.status, got.body)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("stalled upload was not interrupted at the admission deadline")
	}
}
