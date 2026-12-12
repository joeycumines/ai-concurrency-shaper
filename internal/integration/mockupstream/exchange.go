package main

import (
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/url"
)

// exchange is one upstream request under handling.
type exchange struct {
	sim     *simulator
	profile *profileState
	index   int
	turn    turn
	w       http.ResponseWriter
	r       *http.Request
	path    string // path after the /p/<profile> mount, starting with "/"
	query   url.Values
	body    []byte
	chunks  int
	stopped bool
}

// header returns one request header value.
func (ex *exchange) header(name string) string { return ex.r.Header.Get(name) }

// reject records a vendor-faithful refusal and writes its body.
func (ex *exchange) reject(status int, reason string, body any) {
	ex.profile.finishRequest(ex.index, reason)
	ex.writeJSON(status, body)
}

// accept records that the request was valid.
func (ex *exchange) accept() { ex.profile.finishRequest(ex.index, "") }

// writeJSON writes one JSON document with the given status.
func (ex *exchange) writeJSON(status int, v any) {
	data, err := json.Marshal(v)
	if err != nil {
		data = []byte(`{"error":"mockupstream: response marshal failure"}`)
	}
	ex.w.Header().Set("Content-Type", "application/json")
	ex.w.WriteHeader(status)
	_, _ = ex.w.Write(data)
	ex.profile.markCompleted(ex.index)
}

// writeJSONRaw writes pre-rendered JSON bytes with the given status.
func (ex *exchange) writeJSONRaw(status int, data []byte) {
	ex.w.Header().Set("Content-Type", "application/json")
	ex.w.WriteHeader(status)
	_, _ = ex.w.Write(data)
	ex.profile.markCompleted(ex.index)
}

// startSSE commits a text/event-stream response.
func (ex *exchange) startSSE() {
	h := ex.w.Header()
	h.Set("Content-Type", "text/event-stream")
	h.Set("Cache-Control", "no-cache")
	h.Set("Connection", "keep-alive")
	ex.w.WriteHeader(http.StatusOK)
	ex.flush()
}

func (ex *exchange) flush() {
	if f, ok := ex.w.(http.Flusher); ok {
		f.Flush()
	}
}

// sse writes one event (event name optional) and honors a scripted hold.
func (ex *exchange) sse(event, data string) {
	if ex.stopped {
		return
	}
	if event != "" {
		fmt.Fprintf(ex.w, "event: %s\n", event)
	}
	fmt.Fprintf(ex.w, "data: %s\n\n", data)
	ex.flush()
	ex.chunks++
	ex.maybeHold()
}

// maybeHold parks the stream after the scripted chunk count.
func (ex *exchange) maybeHold() {
	if ex.turn.HoldAfterChunk <= 0 || ex.chunks != ex.turn.HoldAfterChunk {
		return
	}
	h := ex.profile.markHeld(ex.index, ex.chunks)
	if h.wait(ex.r.Context().Done()) {
		ex.profile.markCanceled(ex.index)
		ex.stopped = true
	}
	ex.profile.finishHeld(h)
}

// finishStream records normal stream completion.
func (ex *exchange) finishStream() {
	if !ex.stopped {
		ex.profile.markCompleted(ex.index)
	}
}

// drainBody consumes and closes a request body.
func drainBody(r *http.Request) ([]byte, error) {
	if r.Body == nil {
		return nil, nil
	}
	defer r.Body.Close()
	return io.ReadAll(io.LimitReader(r.Body, maxRequestBody+1))
}
