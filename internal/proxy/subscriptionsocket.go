package proxy

import (
	"crypto/sha256"
	"encoding/json"
	"net/http"
	"time"

	"github.com/coder/websocket"
	"github.com/joeycumines/ai-concurrency-shaper/internal/auth"
)

// Keep only fingerprints of the acknowledged history. A changed prefix,
// instruction, tool schema or endpoint must start a fresh conversation.
type socketHistory struct {
	endpoint string
	settings [32]byte
	items    [][32]byte
}
type idleSocket struct {
	conn    *websocket.Conn
	history socketHistory
	id      string
	timer   *time.Timer
}

// socketFingerprint hashes one conversation item. Upstream bookkeeping the
// backend regenerates (item id and status) is removed first: a converted
// client cannot echo them, and they carry no model-visible content. An
// item_reference is the exception: its id is the whole content.
func socketFingerprint(raw []byte) ([32]byte, bool) {
	var members map[string]json.RawMessage
	if json.Unmarshal(raw, &members) == nil {
		var kind string
		if json.Unmarshal(members["type"], &kind) != nil || kind != "item_reference" {
			delete(members, "id")
		}
		delete(members, "status")
		if canonical, err := json.Marshal(members); err == nil {
			return sha256.Sum256(canonical), true
		}
		return [32]byte{}, false
	}
	var value any
	if json.Unmarshal(raw, &value) != nil {
		return [32]byte{}, false
	}
	canonical, err := json.Marshal(value)
	if err != nil {
		return [32]byte{}, false
	}
	return sha256.Sum256(canonical), true
}

func socketInputs(endpoint string, frame map[string]json.RawMessage) (socketHistory, []json.RawMessage) {
	var inputs []json.RawMessage
	if frame["previous_response_id"] != nil || json.Unmarshal(frame["input"], &inputs) != nil || len(inputs) == 0 || len(inputs) > 4096 {
		return socketHistory{}, nil
	}
	input := frame["input"]
	delete(frame, "input")
	settings, err := json.Marshal(frame)
	frame["input"] = input
	if err != nil {
		return socketHistory{}, nil
	}
	digest, ok := socketFingerprint(settings)
	if !ok {
		return socketHistory{}, nil
	}
	h := socketHistory{endpoint: endpoint, settings: digest}
	if !h.appendItems(inputs) {
		return socketHistory{}, nil
	}
	return h, inputs
}

func (h *socketHistory) appendItems(items []json.RawMessage) bool {
	if len(h.items)+len(items) > 4096 {
		return false
	}
	for _, item := range items {
		hash, ok := socketFingerprint(item)
		if !ok {
			return false
		}
		h.items = append(h.items, hash)
	}
	return true
}

func (t *subscriptionTransport) takeSocket(key auth.SubscriptionRouting) *idleSocket {
	t.mu.Lock()
	defer t.mu.Unlock()
	idle := t.idle[key]
	if idle != nil {
		delete(t.idle, key)
		idle.timer.Stop()
	}
	return idle
}

func (t *subscriptionTransport) parkSocket(key auth.SubscriptionRouting, idle *idleSocket) bool {
	t.mu.Lock()
	defer t.mu.Unlock()
	if current := t.latest[key.Scope]; current != "" && current != key.Revision {
		return false // A newer credential already superseded this conversation.
	}
	if t.idle == nil {
		t.idle = make(map[auth.SubscriptionRouting]*idleSocket)
	}
	if len(t.idle) >= 32 || t.idle[key] != nil {
		return false
	}
	t.idle[key] = idle
	idle.timer = time.AfterFunc(time.Minute, func() {
		t.mu.Lock()
		stillIdle := t.idle[key] == idle
		if stillIdle {
			delete(t.idle, key)
		}
		t.mu.Unlock()
		if stillIdle {
			_ = idle.conn.CloseNow()
		} // Idle expiry.
	})
	return true
}

func (t *subscriptionTransport) evictRevision(key auth.SubscriptionRouting) {
	var stale []*websocket.Conn
	t.mu.Lock()
	if key.Scope != "" && key.Revision != "" {
		if t.latest == nil {
			t.latest = make(map[string]string)
		}
		if _, exists := t.latest[key.Scope]; exists || len(t.latest) < 1024 {
			t.latest[key.Scope] = key.Revision
		}
	}
	for k, idle := range t.idle {
		if k.Scope == key.Scope && k.Revision != key.Revision {
			delete(t.idle, k)
			idle.timer.Stop()
			stale = append(stale, idle.conn)
		}
	}
	for k := range t.turns {
		// A rotated credential owns a fresh affinity cell.
		if k.Scope == key.Scope && key.Revision != "" && k.Revision != key.Revision {
			delete(t.turns, k)
		}
	}
	t.mu.Unlock()
	for _, conn := range stale {
		_ = conn.CloseNow()
	} // Superseded credential.
}

func (t *subscriptionTransport) generate(req *http.Request, key auth.SubscriptionRouting, conn *websocket.Conn, frame map[string]json.RawMessage, history socketHistory, id string, delta []json.RawMessage) (*http.Response, error) {
	owned := true
	defer func() {
		if owned {
			_ = conn.CloseNow()
		}
	}()
	previous, err := json.Marshal(id)
	if err != nil {
		return nil, err
	}
	input, err := json.Marshal(delta)
	if err != nil {
		return nil, err
	}
	frame["previous_response_id"] = previous
	frame["input"] = input
	delete(frame, "generate")
	payload, err := json.Marshal(frame)
	if err != nil || len(payload) > socketLimit {
		return nil, nil
	}
	// Even an unsuccessful write may have reached the generator.
	if err := conn.Write(req.Context(), websocket.MessageText, payload); err != nil {
		return nil, socketWriteError{err}
	}
	stream := &socketStream{ctx: req.Context(), conn: conn, metadata: func(state string) { t.affinity(key, state) }, quota: t.observeRateLimits}
	if key.Scope != "" && key.Session != "" && key.Turn != "" && key.Revision != "" && len(history.items) > 0 {
		stream.reuse = func(id string, output []json.RawMessage) bool {
			if id == "" || len(output) == 0 || !history.appendItems(output) {
				return false
			}
			return t.parkSocket(key, &idleSocket{conn: conn, id: id, history: history})
		}
	}
	owned = false
	return &http.Response{Request: req, StatusCode: 200, Status: "200 OK", Header: http.Header{"Content-Type": {"text/event-stream"}}, ContentLength: -1, Body: stream}, nil
}
