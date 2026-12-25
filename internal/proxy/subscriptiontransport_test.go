package proxy

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/coder/websocket"
	"github.com/coder/websocket/wsjson"
	"github.com/joeycumines/ai-concurrency-shaper/internal/auth"
	"github.com/joeycumines/ai-concurrency-shaper/internal/retry"
)

const socketRequest = `{"model":"opaque","input":["hello"],"stream":true,"store":false}`

const (
	socketCall   = `{"type":"function_call","call_id":"call_1","name":"tool","arguments":"{}"}`
	socketResult = `{"type":"function_call_output","call_id":"call_1","output":"ok"}`
)

func socketBody(items ...string) string {
	return `{"model":"opaque","input":[` + strings.Join(items, ",") + `],"stream":true,"store":false}`
}

func sendSubscription(t *testing.T, transport http.RoundTripper, url, body string, key auth.SubscriptionRouting) (string, error) {
	t.Helper()
	req, err := http.NewRequestWithContext(auth.WithSubscriptionRouting(t.Context(), key), "POST", url, strings.NewReader(body))
	if err != nil {
		t.Fatal(err)
	}
	req.Header.Set("X-Codex-Turn-State", "spoof")
	resp, err := transport.RoundTrip(req)
	if err != nil {
		return "", err
	}
	defer resp.Body.Close()
	data, err := io.ReadAll(resp.Body)
	return string(data), err
}

type socketPeer struct {
	t    *testing.T
	ctx  context.Context
	conn *websocket.Conn
}

func acceptSocket(t *testing.T, w http.ResponseWriter, r *http.Request) *socketPeer {
	t.Helper()
	conn, err := websocket.Accept(w, r, nil)
	if err != nil {
		t.Error(err)
		return nil
	}
	return &socketPeer{t: t, ctx: r.Context(), conn: conn}
}

func (p *socketPeer) close() { _ = p.conn.CloseNow() }

func (p *socketPeer) read() map[string]json.RawMessage {
	p.t.Helper()
	var frame map[string]json.RawMessage
	if err := wsjson.Read(p.ctx, p.conn, &frame); err != nil {
		p.t.Error(err)
		return nil
	}
	return frame
}

func (p *socketPeer) write(data string) bool {
	p.t.Helper()
	if err := p.conn.Write(p.ctx, websocket.MessageText, []byte(data)); err != nil {
		p.t.Error(err)
		return false
	}
	return true
}

// release waits for the client to let go of the socket.
func (p *socketPeer) release() { _, _, _ = p.conn.Read(p.ctx) }

func TestSubscriptionSocketGeneration(t *testing.T) {
	for _, truncate := range []bool{false, true} {
		t.Run(map[bool]string{false: "complete", true: "truncated"}[truncate], func(t *testing.T) {
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.Header.Get("OpenAI-Beta") != "responses_websockets=2026-02-06" || r.Header.Get("X-Codex-Turn-State") != "" {
					t.Error("unexpected handshake or duplicate generation")
					w.WriteHeader(400)
					return
				}
				peer := acceptSocket(t, w, r)
				if peer == nil {
					return
				}
				defer peer.close()
				frame := peer.read()
				if frame == nil {
					return
				}
				if string(frame["generate"]) != "false" || string(frame["input"]) != `["hello"]` || string(frame["type"]) != `"response.create"` {
					t.Errorf("prewarm %s", frame)
				}
				if !peer.write(`{"type":"response.completed","response":{"id":"warm"}}`) {
					return
				}
				frame = peer.read()
				if frame == nil {
					return
				}
				if frame["generate"] != nil || string(frame["previous_response_id"]) != `"warm"` || string(frame["input"]) != "[]" {
					t.Errorf("generation %s", frame)
				}
				if truncate {
					return
				}
				peer.conn.CloseRead(peer.ctx)
				if err := peer.conn.Ping(peer.ctx); err != nil {
					t.Error(err)
					return
				}
				peer.write(`{"type":"response.completed","response":{"id":"real"}}`)
			}))
			defer server.Close()
			data, err := sendSubscription(t, &subscriptionTransport{inner: server.Client().Transport}, server.URL, socketRequest, auth.SubscriptionRouting{WebSocket: true})
			if truncate {
				if err == nil {
					t.Fatal("accepted premature EOF")
				}
				return
			}
			if err != nil || data != "event: response.completed\ndata: {\"type\":\"response.completed\",\"response\":{\"id\":\"real\"}}\n\n" {
				t.Fatalf("%q %v", data, err)
			}
		})
	}
}

func TestSubscriptionSocketFallbackAndTurnIsolation(t *testing.T) {
	var attempts atomic.Int32
	server := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == "GET" {
			attempts.Add(1)
			w.WriteHeader(426)
			return
		}
		data, err := io.ReadAll(r.Body)
		if err != nil || string(data) != socketRequest || r.ProtoMajor != 2 {
			t.Errorf("fallback %s %s %v", r.Proto, data, err)
		}
		value := r.Header.Get("X-Codex-Turn-State")
		if value == "" {
			w.Header().Set("X-Codex-Turn-State", "first")
		} else {
			w.Header().Set("X-Codex-Turn-State", "replacement")
		}
		if _, err := io.WriteString(w, value); err != nil {
			t.Error(err)
		}
	}))
	server.EnableHTTP2 = true
	server.StartTLS()
	defer server.Close()
	transport := &subscriptionTransport{inner: server.Client().Transport}
	key := auth.SubscriptionRouting{Scope: "owner", Session: "session", Turn: "turn", Revision: "a", WebSocket: true}
	for i, want := range []string{"", "first", "first", "", "", ""} {
		switch i {
		case 3:
			key.Revision = "b"
		case 4:
			key.Scope = "other"
		case 5:
			key.Turn = "next"
		}
		got, err := sendSubscription(t, transport, server.URL, socketRequest, key)
		if err != nil || got != want {
			t.Fatalf("request %d state %q, want %q, err %v", i, got, want, err)
		}
	}
	if attempts.Load() != 1 {
		t.Errorf("%d upgrades", attempts.Load())
	}
}

func TestSubscriptionGenerateWriteFailureIsNotRetryable(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		conn, err := websocket.Accept(w, r, nil)
		if err != nil {
			t.Error(err)
			return
		}
		defer conn.CloseNow()
		_, _, _ = conn.Read(r.Context())
	}))
	defer server.Close()
	conn, _, err := websocket.Dial(t.Context(), "ws"+strings.TrimPrefix(server.URL, "http"), nil)
	if err != nil {
		t.Fatal(err)
	}
	// A connection that is already gone makes the generation write fail
	// deterministically, the way an ambiguous upstream write does.
	conn.CloseNow()
	req, err := http.NewRequestWithContext(t.Context(), "POST", server.URL, nil)
	if err != nil {
		t.Fatal(err)
	}
	transport := &subscriptionTransport{inner: server.Client().Transport}
	if _, err := transport.generate(req, auth.SubscriptionRouting{}, conn, map[string]json.RawMessage{}, socketHistory{}, "id", nil); err == nil || !retry.IsNonRetryable(err) {
		t.Fatalf("write failure %v, want a non-retryable error", err)
	}
	pingCtx, pingCancel := context.WithTimeout(t.Context(), time.Second)
	defer pingCancel()
	if err := conn.Ping(pingCtx); err == nil {
		t.Error("failed generation left the connection owned and open")
	}
}

// TestSocketWriteErrorUnwrapsCancellation proves a WebSocket generation write
// failure keeps the cancellation cause visible, so a client abort during the
// write is classified as a client abort rather than an upstream failure.
func TestSocketWriteErrorUnwrapsCancellation(t *testing.T) {
	err := socketWriteError{fmt.Errorf("failed to write msg: %w", context.Canceled)}
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("errors.Is(%v, context.Canceled) = false, want true", err)
	}
	if !retry.IsNonRetryable(err) {
		t.Fatalf("socket write failure is retryable: %v", err)
	}
}

func TestSubscriptionTransportDiscardsTurnStateAfterFailure(t *testing.T) {
	var attempts atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch attempts.Add(1) {
		case 1:
			w.Header().Set("X-Codex-Turn-State", "stale")
			w.WriteHeader(http.StatusServiceUnavailable)
		case 2:
			if got := r.Header.Get("X-Codex-Turn-State"); got != "" {
				t.Errorf("a failed attempt's turn state was replayed: %q", got)
			}
			w.Header().Set("X-Codex-Turn-State", "fresh")
			w.WriteHeader(http.StatusOK)
		default:
			if got := r.Header.Get("X-Codex-Turn-State"); got != "fresh" {
				t.Errorf("turn state = %q, want fresh", got)
			}
			w.WriteHeader(http.StatusOK)
		}
	}))
	defer server.Close()
	transport := &subscriptionTransport{inner: server.Client().Transport}
	key := auth.SubscriptionRouting{Scope: "owner", Session: "session", Turn: "turn", Revision: "revision"}
	for range 3 {
		if _, err := sendSubscription(t, transport, server.URL, socketRequest, key); err != nil {
			t.Fatal(err)
		}
	}
	if got := attempts.Load(); got != 3 {
		t.Errorf("%d attempts", got)
	}
}

func TestSubscriptionSocketReusesAcknowledgedToolLoop(t *testing.T) {
	var upgrades, prewarms atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		upgrades.Add(1)
		peer := acceptSocket(t, w, r)
		if peer == nil {
			return
		}
		defer peer.close()
		frame := peer.read()
		if frame == nil {
			return
		}
		if string(frame["generate"]) != "false" || string(frame["input"]) != `["hello"]` {
			t.Errorf("prewarm %s", frame)
		}
		prewarms.Add(1)
		if !peer.write(`{"type":"response.completed","response":{"id":"warm"}}`) {
			return
		}
		frame = peer.read()
		if frame == nil {
			return
		}
		if frame["generate"] != nil || string(frame["previous_response_id"]) != `"warm"` || string(frame["input"]) != "[]" {
			t.Errorf("first generation %s", frame)
		}
		if !peer.write(`{"type":"response.output_item.done","output_index":0,"item":`+socketCall+`}`) ||
			!peer.write(`{"type":"response.completed","response":{"id":"r1","output":[]}}`) {
			return
		}
		frame = peer.read()
		if frame == nil {
			return
		}
		if frame["generate"] != nil || string(frame["previous_response_id"]) != `"r1"` || string(frame["input"]) != `[`+socketResult+`]` {
			t.Errorf("reused generation %s", frame)
		}
		if !peer.write(`{"type":"response.completed","response":{"id":"r2","output":[]}}`) {
			return
		}
		peer.release()
	}))
	defer server.Close()
	transport := &subscriptionTransport{inner: server.Client().Transport}
	key := auth.SubscriptionRouting{Scope: "owner", Session: "session", Turn: "turn", Revision: "revision", WebSocket: true}
	if _, err := sendSubscription(t, transport, server.URL, socketBody(`"hello"`), key); err != nil {
		t.Fatal(err)
	}
	if _, err := sendSubscription(t, transport, server.URL, socketBody(`"hello"`, socketCall, socketResult), key); err != nil {
		t.Fatal(err)
	}
	if got := upgrades.Load(); got != 1 {
		t.Errorf("%d upgrades, want 1", got)
	}
	if got := prewarms.Load(); got != 1 {
		t.Errorf("%d prewarms, want 1", got)
	}
}

func TestSubscriptionSocketDivergedTurnDoesNotReuse(t *testing.T) {
	var upgrades, prewarms atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		n := upgrades.Add(1)
		peer := acceptSocket(t, w, r)
		if peer == nil {
			return
		}
		defer peer.close()
		frame := peer.read()
		if frame == nil {
			return
		}
		if string(frame["generate"]) != "false" {
			t.Errorf("prewarm %s", frame)
		}
		prewarms.Add(1)
		if !peer.write(fmt.Sprintf(`{"type":"response.completed","response":{"id":"warm%d"}}`, n)) {
			return
		}
		frame = peer.read()
		if frame == nil {
			return
		}
		if frame["generate"] != nil || string(frame["input"]) != "[]" {
			t.Errorf("generation %s", frame)
		}
		if !peer.write(fmt.Sprintf(`{"type":"response.completed","response":{"id":"r%d","output":[]}}`, n)) {
			return
		}
		peer.release()
	}))
	defer server.Close()
	transport := &subscriptionTransport{inner: server.Client().Transport}
	key := auth.SubscriptionRouting{Scope: "owner", Session: "session", Turn: "turn", Revision: "revision", WebSocket: true}
	if _, err := sendSubscription(t, transport, server.URL, socketBody(`"hello"`), key); err != nil {
		t.Fatal(err)
	}
	if _, err := sendSubscription(t, transport, server.URL, socketBody(`"hello"`, `{"type":"function_call","call_id":"call_2"}`), key); err != nil {
		t.Fatal(err)
	}
	if got := upgrades.Load(); got != 2 {
		t.Errorf("%d upgrades, want 2", got)
	}
	if got := prewarms.Load(); got != 2 {
		t.Errorf("%d prewarms, want 2", got)
	}
}

func TestSubscriptionSocketCanceledTurnIsNotReused(t *testing.T) {
	started := make(chan struct{})
	var upgrades atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		n := upgrades.Add(1)
		peer := acceptSocket(t, w, r)
		if peer == nil {
			return
		}
		defer peer.close()
		frame := peer.read()
		if frame == nil {
			return
		}
		if !peer.write(fmt.Sprintf(`{"type":"response.completed","response":{"id":"warm%d"}}`, n)) {
			return
		}
		frame = peer.read()
		if frame == nil {
			return
		}
		if n == 1 {
			peer.write(`{"type":"response.completed","response":{"id":"r1","output":[` + socketCall + `]}}`)
			close(started)
		} else {
			peer.write(fmt.Sprintf(`{"type":"response.completed","response":{"id":"r%d","output":[]}}`, n))
		}
		peer.release()
	}))
	defer server.Close()
	transport := &subscriptionTransport{inner: server.Client().Transport}
	key := auth.SubscriptionRouting{Scope: "owner", Session: "session", Turn: "turn", Revision: "revision", WebSocket: true}
	ctx, cancel := context.WithCancel(t.Context())
	req, err := http.NewRequestWithContext(auth.WithSubscriptionRouting(ctx, key), "POST", server.URL, strings.NewReader(socketBody(`"hello"`)))
	if err != nil {
		t.Fatal(err)
	}
	resp, err := transport.RoundTrip(req)
	if err != nil {
		t.Fatal(err)
	}
	<-started
	cancel()
	// Buffered terminal bytes may still arrive; what matters is that a
	// canceled exchange never parks its socket.
	_, _ = io.ReadAll(resp.Body)
	_ = resp.Body.Close()
	if _, err := sendSubscription(t, transport, server.URL, socketBody(`"hello"`, socketCall, socketResult), key); err != nil {
		t.Fatal(err)
	}
	if got := upgrades.Load(); got != 2 {
		t.Errorf("%d upgrades, want 2", got)
	}
}

func TestSubscriptionSocketSupersededRevisionIsNotParked(t *testing.T) {
	started := make(chan struct{})
	release := make(chan struct{})
	var upgrades atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		n := upgrades.Add(1)
		peer := acceptSocket(t, w, r)
		if peer == nil {
			return
		}
		defer peer.close()
		frame := peer.read()
		if frame == nil {
			return
		}
		if string(frame["generate"]) != "false" {
			t.Errorf("prewarm %s", frame)
		}
		if !peer.write(fmt.Sprintf(`{"type":"response.completed","response":{"id":"warm%d"}}`, n)) {
			return
		}
		frame = peer.read()
		if frame == nil {
			return
		}
		if frame["generate"] != nil {
			t.Errorf("generation %s", frame)
		}
		if n != 1 {
			if !peer.write(fmt.Sprintf(`{"type":"response.completed","response":{"id":"r%d","output":[]}}`, n)) {
				return
			}
			peer.release()
			return
		}
		close(started)
		<-release
		if !peer.write(`{"type":"response.output_item.done","output_index":0,"item":`+socketCall+`}`) ||
			!peer.write(`{"type":"response.completed","response":{"id":"r1","output":[]}}`) {
			return
		}
		peer.release()
	}))
	defer server.Close()
	transport := &subscriptionTransport{inner: server.Client().Transport}
	old := auth.SubscriptionRouting{Scope: "owner", Session: "session", Turn: "turn", Revision: "old", WebSocket: true}
	done := make(chan error, 1)
	go func() {
		req, err := http.NewRequestWithContext(auth.WithSubscriptionRouting(context.Background(), old), "POST", server.URL, strings.NewReader(socketBody(`"hello"`)))
		if err != nil {
			done <- err
			return
		}
		resp, err := transport.RoundTrip(req)
		if err != nil {
			done <- err
			return
		}
		defer resp.Body.Close()
		_, err = io.ReadAll(resp.Body)
		done <- err
	}()
	<-started
	fresh := old
	fresh.Revision = "new"
	if _, err := sendSubscription(t, transport, server.URL, socketBody(`"hello"`), fresh); err != nil {
		t.Fatal(err)
	}
	close(release)
	if err := <-done; err != nil {
		t.Fatal(err)
	}
	if _, err := sendSubscription(t, transport, server.URL, socketBody(`"hello"`, socketCall, socketResult), old); err != nil {
		t.Fatal(err)
	}
	if got := upgrades.Load(); got != 3 {
		t.Errorf("%d upgrades, want 3", got)
	}
}

// TestSubscriptionSocketConsumesTelemetryFrames proves a codex.rate_limits
// frame is consumed at the socket layer - the single WebSocket observation
// point for the quota - and never forwarded downstream as a model event, so a
// frame can never be counted twice.
func TestSubscriptionSocketConsumesTelemetryFrames(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		peer := acceptSocket(t, w, r)
		if peer == nil {
			return
		}
		defer peer.close()
		if peer.read() == nil {
			return
		}
		if !peer.write(`{"type":"response.completed","response":{"id":"warm"}}`) {
			return
		}
		if peer.read() == nil {
			return
		}
		if !peer.write(`{"type":"codex.rate_limits","plan_type":"plus","rate_limits":{"primary":{"used_percent":25}}}`) {
			return
		}
		peer.write(`{"type":"response.completed","response":{"id":"real"}}`)
	}))
	defer server.Close()
	recorder := &quotaRecorder{}
	transport := &subscriptionTransport{inner: server.Client().Transport, quota: recorder}
	data, err := sendSubscription(t, transport, server.URL, socketRequest, auth.SubscriptionRouting{WebSocket: true})
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(data, "codex.rate_limits") {
		t.Fatalf("the telemetry frame reached the downstream stream: %q", data)
	}
	reports, sources := recorder.snapshot()
	if len(reports) != 1 || sources[0] != "stream" || reports[0].Primary.UsedPercent != 25 {
		t.Fatalf("reports = %+v sources = %v, want exactly one stream report of 25", reports, sources)
	}
}
