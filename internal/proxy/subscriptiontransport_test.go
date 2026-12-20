package proxy

import (
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/coder/websocket"
	"github.com/coder/websocket/wsjson"
	"github.com/joeycumines/ai-concurrency-shaper/internal/auth"
)

const socketRequest = `{"model":"opaque","input":["hello"],"stream":true,"store":false}`

func sendSubscription(t *testing.T, transport http.RoundTripper, url string, key auth.SubscriptionRouting) (string, error) {
	t.Helper()
	req, err := http.NewRequestWithContext(auth.WithSubscriptionRouting(t.Context(), key), "POST", url, strings.NewReader(socketRequest))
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

func TestSubscriptionSocketGeneration(t *testing.T) {
	for _, truncate := range []bool{false, true} {
		t.Run(map[bool]string{false: "complete", true: "truncated"}[truncate], func(t *testing.T) {
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.Header.Get("OpenAI-Beta") != "responses_websockets=2026-02-06" || r.Header.Get("X-Codex-Turn-State") != "" {
					t.Error("unexpected handshake or duplicate generation")
					w.WriteHeader(400)
					return
				}
				conn, err := websocket.Accept(w, r, nil)
				if err != nil {
					t.Error(err)
					return
				}
				defer conn.CloseNow()
				ctx := r.Context()
				var frame map[string]json.RawMessage
				if err := wsjson.Read(ctx, conn, &frame); err != nil {
					t.Error(err)
					return
				}
				if string(frame["generate"]) != "false" || string(frame["input"]) != `["hello"]` || string(frame["type"]) != `"response.create"` {
					t.Errorf("prewarm %s", frame)
				}
				if err := conn.Write(ctx, websocket.MessageText, []byte(`{"type":"response.completed","response":{"id":"warm"}}`)); err != nil {
					t.Error(err)
					return
				}
				frame = nil
				if err := wsjson.Read(ctx, conn, &frame); err != nil {
					t.Error(err)
					return
				}
				if frame["generate"] != nil || string(frame["previous_response_id"]) != `"warm"` || string(frame["input"]) != "[]" {
					t.Errorf("generation %s", frame)
				}
				if truncate {
					return
				}
				conn.CloseRead(ctx)
				if err := conn.Ping(ctx); err != nil {
					t.Error(err)
					return
				}
				if err := conn.Write(ctx, websocket.MessageText, []byte(`{"type":"response.completed","response":{"id":"real"}}`)); err != nil {
					t.Error(err)
				}
			}))
			defer server.Close()
			data, err := sendSubscription(t, &subscriptionTransport{inner: server.Client().Transport}, server.URL, auth.SubscriptionRouting{WebSocket: true})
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
		got, err := sendSubscription(t, transport, server.URL, key)
		if err != nil || got != want {
			t.Fatalf("request %d state %q, want %q, err %v", i, got, want, err)
		}
	}
	if attempts.Load() != 1 {
		t.Errorf("%d upgrades", attempts.Load())
	}
}
