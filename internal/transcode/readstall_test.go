package transcode

import (
	"bytes"
	"errors"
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

// TestReadBoundedRequestBodyContentLengthLimitPlusOneDoesNotCancelContext pins
// the HTTP/1.1 backgroundRead interaction: when Content-Length == limit+1,
// io.ReadAll consumes the final byte and net/http starts backgroundRead().
// Calling SetReadDeadline(time.Now()) afterward would wake backgroundRead with
// os.ErrDeadlineExceeded and cancel r.Context() on a healthy client.
func TestReadBoundedRequestBodyContentLengthLimitPlusOneDoesNotCancelContext(t *testing.T) {
	const limit = int64(64)
	ctxErrCh := make(chan error, 1)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		r = r.WithContext(WithAdmissionDeadline(r.Context(), time.Now().Add(5*time.Second)))
		body, err := ReadBoundedRequestBody(w, r, limit)
		if err != nil {
			t.Errorf("ReadBoundedRequestBody err = %v, want nil", err)
		}
		if int64(len(body)) != limit+1 {
			t.Errorf("len(body) = %d, want %d", len(body), limit+1)
		}
		// Give net/http's backgroundRead goroutine a moment to settle if
		// SetReadDeadline(time.Now()) had been called spuriously.
		time.Sleep(30 * time.Millisecond)
		ctxErrCh <- r.Context().Err()
		w.WriteHeader(http.StatusRequestEntityTooLarge)
	}))
	defer srv.Close()

	client := srv.Client()
	payload := bytes.Repeat([]byte("a"), int(limit+1))
	resp, err := client.Post(srv.URL, "application/json", bytes.NewReader(payload))
	if err != nil {
		t.Fatalf("Post: %v", err)
	}
	_, _ = io.Copy(io.Discard, resp.Body)
	resp.Body.Close()
	if resp.StatusCode != http.StatusRequestEntityTooLarge {
		t.Fatalf("status = %d, want 413", resp.StatusCode)
	}
	if ctxErr := <-ctxErrCh; ctxErr != nil {
		t.Fatalf("r.Context().Err() = %v, want nil (ContentLength == limit+1 must not poison backgroundRead)", ctxErr)
	}
}

// TestReadBoundedRequestBodyZeroLengthDoesNotPoisonBackgroundRead verifies that
// a Content-Length == 0 request with an expired admission deadline does not arm
// SetReadDeadline against HTTP/1.1's already-running backgroundRead().
func TestReadBoundedRequestBodyZeroLengthDoesNotPoisonBackgroundRead(t *testing.T) {
	ctxErrCh := make(chan error, 1)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		r = r.WithContext(WithAdmissionDeadline(r.Context(), time.Now().Add(-time.Second)))
		body, err := ReadBoundedRequestBody(w, r, 1024)
		if err != nil {
			t.Errorf("ReadBoundedRequestBody err = %v, want nil", err)
		}
		if len(body) != 0 {
			t.Errorf("len(body) = %d, want 0", len(body))
		}
		time.Sleep(30 * time.Millisecond)
		ctxErrCh <- r.Context().Err()
		w.WriteHeader(http.StatusOK)
	}))
	defer srv.Close()

	resp, err := srv.Client().Post(srv.URL, "application/json", http.NoBody)
	if err != nil {
		t.Fatalf("Post: %v", err)
	}
	_, _ = io.Copy(io.Discard, resp.Body)
	resp.Body.Close()
	if ctxErr := <-ctxErrCh; ctxErr != nil {
		t.Fatalf("r.Context().Err() = %v, want nil", ctxErr)
	}
}

// TestReadBoundedRequestBodyExpiredStampOnLiveSocketReturnsDeadline verifies
// that an already-expired controlling admission deadline on a non-empty live
// socket fails immediately with ErrReadDeadlineExceeded rather than racing
// SetReadDeadline against onHitEOF.
func TestReadBoundedRequestBodyExpiredStampOnLiveSocketReturnsDeadline(t *testing.T) {
	errCh := make(chan error, 1)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		r = r.WithContext(WithAdmissionDeadline(r.Context(), time.Now().Add(-time.Second)))
		_, err := ReadBoundedRequestBody(w, r, 1024)
		errCh <- err
		w.WriteHeader(http.StatusGatewayTimeout)
	}))
	defer srv.Close()

	resp, err := srv.Client().Post(srv.URL, "application/json", bytes.NewReader([]byte(`{"hello":"world"}`)))
	if err != nil {
		t.Fatalf("Post: %v", err)
	}
	_, _ = io.Copy(io.Discard, resp.Body)
	resp.Body.Close()
	if got := <-errCh; !errors.Is(got, ErrReadDeadlineExceeded) {
		t.Fatalf("err = %v, want ErrReadDeadlineExceeded", got)
	}
}

// TestReadBoundedRequestBodyBufferedOversizeDoesNotPoisonBackgroundRead
// verifies that once an upstream stage has buffered the socket body to EOF and
// marked the request with WithBufferedBody, a downstream ReadBoundedRequestBody
// with a smaller limit (where ContentLength > limit+1) skips both deadline
// arming and the oversize close-drain SetReadDeadline so HTTP/1.1
// backgroundRead() never cancels r.Context().
func TestReadBoundedRequestBodyBufferedOversizeDoesNotPoisonBackgroundRead(t *testing.T) {
	const limit = int64(64)
	ctxErrCh := make(chan error, 1)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		// First stage consumes the HTTP/1.1 socket to EOF (starting
		// backgroundRead) and hands off a buffered body with WithBufferedBody.
		full, err := io.ReadAll(r.Body)
		if err != nil {
			t.Errorf("initial read: %v", err)
		}
		_ = r.Body.Close()
		out := r.WithContext(WithBufferedBody(r.Context()))
		out.Body = io.NopCloser(bytes.NewReader(full))
		// Even if an intermediate layer re-stamps an expired admission
		// deadline (e.g. CatalogSuiteHandler -> serveLimited), HasBufferedBody
		// still prevents touching the already-EOF socket.
		out = out.WithContext(WithAdmissionDeadline(out.Context(), time.Now().Add(-time.Second)))

		body, err := ReadBoundedRequestBody(w, out, limit)
		if err != nil {
			t.Errorf("ReadBoundedRequestBody err = %v, want nil", err)
		}
		if int64(len(body)) != limit+1 {
			t.Errorf("len(body) = %d, want %d", len(body), limit+1)
		}
		time.Sleep(30 * time.Millisecond)
		ctxErrCh <- out.Context().Err()
		w.WriteHeader(http.StatusRequestEntityTooLarge)
	}))
	defer srv.Close()

	payload := bytes.Repeat([]byte("z"), int(limit+256))
	resp, err := srv.Client().Post(srv.URL, "application/json", bytes.NewReader(payload))
	if err != nil {
		t.Fatalf("Post: %v", err)
	}
	_, _ = io.Copy(io.Discard, resp.Body)
	resp.Body.Close()
	if resp.StatusCode != http.StatusRequestEntityTooLarge {
		t.Fatalf("status = %d, want 413", resp.StatusCode)
	}
	if ctxErr := <-ctxErrCh; ctxErr != nil {
		t.Fatalf("r.Context().Err() = %v, want nil (buffered oversize read must not poison backgroundRead)", ctxErr)
	}
}
