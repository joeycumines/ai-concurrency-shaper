package proxy

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/coder/websocket"
	"github.com/joeycumines/ai-concurrency-shaper/internal/auth"
)

const socketLimit = 16 << 20

type subscriptionTransport struct {
	inner    http.RoundTripper
	quota    SubscriptionQuotaObserver
	mu       sync.Mutex
	idle     map[auth.SubscriptionRouting]*idleSocket
	turns    map[auth.SubscriptionRouting]turnAffinity
	latest   map[string]string
	cooldown time.Time
}

// observeQuota retains the vendor quota the response headers report.
func (t *subscriptionTransport) observeQuota(header http.Header) {
	if t.quota == nil {
		return
	}
	report := parseSubscriptionQuotaHeaders(header, time.Now())
	if quotaReported(report) {
		t.quota.ObserveSubscriptionQuota(report, "header")
	}
}

// observeRateLimits retains the vendor quota one in-band frame reports.
func (t *subscriptionTransport) observeRateLimits(raw []byte) {
	observeCodexRateLimits(t.quota, raw, time.Now())
}

type turnAffinity struct {
	state   string
	expires time.Time
}

func (t *subscriptionTransport) Unwrap() http.RoundTripper { return t.inner }

func (t *subscriptionTransport) affinity(key auth.SubscriptionRouting, value string) string {
	if key.Scope == "" || key.Session == "" || key.Turn == "" {
		return ""
	}
	t.mu.Lock()
	defer t.mu.Unlock()
	now := time.Now()
	if entry := t.turns[key]; entry.expires.After(now) {
		return entry.state
	}
	if value == "" || len(value) > 4096 || strings.ContainsAny(value, "\r\n") {
		return ""
	}
	if t.turns == nil {
		t.turns = make(map[auth.SubscriptionRouting]turnAffinity)
	}
	if len(t.turns) >= 1024 {
		for k, v := range t.turns {
			if !v.expires.After(now) {
				delete(t.turns, k)
			}
		}
		if len(t.turns) >= 1024 {
			return ""
		}
	}
	t.turns[key] = turnAffinity{value, now.Add(30 * time.Minute)}
	return value
}

func (t *subscriptionTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	key, ok := auth.SubscriptionRoutingFromContext(req.Context())
	if !ok {
		return t.inner.RoundTrip(req)
	}
	req = req.Clone(req.Context())
	req.Header.Del("X-Codex-Turn-State")
	applyState := func() {
		if state := t.affinity(key, ""); state != "" {
			req.Header.Set("X-Codex-Turn-State", state)
		}
	}
	applyState()
	t.evictRevision(key)
	t.mu.Lock()
	ready := !time.Now().Before(t.cooldown)
	t.mu.Unlock()
	if key.WebSocket && ready && req.GetBody != nil && req.ContentLength > 0 && req.ContentLength <= socketLimit {
		resp, err := t.socket(req, key)
		if resp != nil || err != nil {
			_ = req.Body.Close() // The socket used a replay copy.
			if resp != nil && resp.StatusCode >= http.StatusBadRequest {
				// A refused upgrade carries the same quota headers and the
				// same possibly unhealthy routing as a refused HTTP attempt.
				t.observeQuota(resp.Header)
				t.discardAffinity(key)
			}
			return resp, err
		}
		if req.Context().Err() != nil {
			_ = req.Body.Close() // No fallback on cancellation.
			return nil, req.Context().Err()
		}
		t.mu.Lock()
		t.cooldown = time.Now().Add(5 * time.Minute)
		t.mu.Unlock()
		applyState()
	}
	resp, err := t.inner.RoundTrip(req)
	if resp != nil {
		t.observeQuota(resp.Header)
	}
	if err != nil || resp.StatusCode >= http.StatusBadRequest {
		// A failed attempt may be pinned to an unhealthy or invalid worker:
		// the next attempt starts a fresh affinity.
		t.discardAffinity(key)
		return resp, err
	}
	t.affinity(key, resp.Header.Get("X-Codex-Turn-State"))
	return resp, err
}

// discardAffinity forgets one turn's sticky routing state.
func (t *subscriptionTransport) discardAffinity(key auth.SubscriptionRouting) {
	t.mu.Lock()
	defer t.mu.Unlock()
	delete(t.turns, key)
}

// A nil response and nil error allow fallback while generation is still impossible.
func (t *subscriptionTransport) socket(req *http.Request, key auth.SubscriptionRouting) (*http.Response, error) {
	body, err := req.GetBody()
	if err != nil {
		return nil, err
	}
	defer body.Close()
	data, err := io.ReadAll(io.LimitReader(body, socketLimit+1))
	if err != nil {
		return nil, err
	}
	var frame map[string]json.RawMessage
	if len(data) > socketLimit || json.Unmarshal(data, &frame) != nil || frame == nil {
		return nil, nil
	}
	frame["type"] = json.RawMessage(`"response.create"`)
	delete(frame, "stream")
	history, inputs := socketInputs(req.URL.String(), frame)
	if idle := t.takeSocket(key); idle != nil {
		count := len(idle.history.items)
		if len(inputs) > count && history.endpoint == idle.history.endpoint && history.settings == idle.history.settings && slices.Equal(history.items[:count], idle.history.items) {
			return t.generate(req, key, idle.conn, frame, history, idle.id, inputs[count:])
		}
		_ = idle.conn.CloseNow() // Request diverged from the acknowledged history.
	}
	frame["generate"] = json.RawMessage("false")
	warm, err := json.Marshal(frame)
	if err != nil || len(warm) > socketLimit {
		return nil, nil
	}
	headers := req.Header.Clone()
	headers.Set("OpenAI-Beta", "responses_websockets=2026-02-06")
	headers.Del("Content-Length")
	client := &http.Client{Transport: t.inner, CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
	ctx, cancel := context.WithTimeout(req.Context(), 15*time.Second)
	defer cancel()
	conn, upgrade, err := websocket.Dial(ctx, req.URL.String(), &websocket.DialOptions{HTTPClient: client, HTTPHeader: headers})
	if err != nil {
		if upgrade != nil {
			if upgrade.StatusCode == 401 || upgrade.StatusCode == 403 || upgrade.StatusCode == 429 {
				return upgrade, nil
			}
			if upgrade.Body != nil {
				_ = upgrade.Body.Close()
			} // Discard failed handshake.
		}
		return nil, nil
	}
	owned := true
	defer func() {
		if owned {
			_ = conn.CloseNow()
		}
	}()
	conn.SetReadLimit(socketLimit)
	t.affinity(key, upgrade.Header.Get("X-Codex-Turn-State"))
	t.observeQuota(upgrade.Header)
	if conn.Write(ctx, websocket.MessageText, warm) != nil {
		return nil, nil
	}
	for {
		event, raw, err := readSocketEvent(ctx, conn)
		if err != nil {
			return nil, nil
		}
		switch event.Type {
		case "codex.response.metadata":
			t.affinity(key, event.State)
		case "codex.rate_limits":
			t.observeRateLimits(raw)
		case "response.completed":
			if event.Response.ID == "" {
				return nil, nil
			}
			owned = false
			return t.generate(req, key, conn, frame, history, event.Response.ID, []json.RawMessage{})
		case "error", "response.failed", "response.incomplete":
			status := event.Status
			if status < 400 || status > 599 {
				status = 502
			}
			return &http.Response{Request: req, StatusCode: status, Header: http.Header{"Content-Type": {"application/json"}}, ContentLength: int64(len(raw)), Body: io.NopCloser(bytes.NewReader(raw))}, nil
		}
	}
}

type socketWriteError struct{ error }

func (e socketWriteError) Unwrap() error { return e.error }

func (socketWriteError) IsNonRetryable() bool { return true }

type socketEvent struct {
	Type     string          `json:"type"`
	State    string          `json:"x-codex-turn-state"`
	Status   int             `json:"status"`
	Index    *int            `json:"output_index"`
	Item     json.RawMessage `json:"item"`
	Response struct {
		ID     string            `json:"id"`
		Output []json.RawMessage `json:"output"`
	} `json:"response"`
}

func readSocketEvent(ctx context.Context, conn *websocket.Conn) (socketEvent, []byte, error) {
	var event socketEvent
	kind, raw, err := conn.Read(ctx)
	if err != nil {
		return event, nil, err
	}
	if kind != websocket.MessageText || json.Unmarshal(raw, &event) != nil || event.Type == "" || strings.ContainsAny(event.Type, "\r\n") {
		return event, nil, errors.New("invalid subscription WebSocket event")
	}
	return event, raw, nil
}

type socketStream struct {
	ctx       context.Context
	conn      *websocket.Conn
	metadata  func(string)
	quota     func([]byte)
	pending   bytes.Buffer
	terminal  bool
	reuse     func(string, []json.RawMessage) bool
	once      sync.Once
	items     map[int]json.RawMessage
	itemBytes int
	invalid   bool
}

// Record an authoritative output_item.done snapshot so a terminal response that
// omits its output can still be acknowledged, mirroring subscriptionFrameState.
func (s *socketStream) recordItem(event socketEvent) bool {
	if event.Index == nil || *event.Index < 0 || *event.Index >= 4096 || len(event.Item) == 0 {
		return false
	}
	if _, exists := s.items[*event.Index]; exists {
		return false
	}
	if s.itemBytes += len(event.Item); s.itemBytes > 32<<20 {
		return false
	}
	if s.items == nil {
		s.items = make(map[int]json.RawMessage)
	}
	s.items[*event.Index] = event.Item
	return true
}

// completedOutput resolves the output a client will acknowledge: the terminal's
// own list, else fully completed contiguous snapshots. Never a partial item.
func (s *socketStream) completedOutput(event socketEvent) ([]json.RawMessage, bool) {
	if len(event.Response.Output) != 0 {
		return event.Response.Output, true
	}
	if s.invalid || len(s.items) == 0 {
		return nil, false
	}
	output := make([]json.RawMessage, len(s.items))
	for index, item := range s.items {
		if index >= len(output) {
			return nil, false
		}
		output[index] = item
	}
	return output, true
}

func (s *socketStream) Read(p []byte) (int, error) {
	if s.pending.Len() != 0 {
		return s.pending.Read(p)
	}
	for {
		if s.terminal {
			return 0, io.EOF
		}
		event, raw, err := readSocketEvent(s.ctx, s.conn)
		if err != nil {
			return 0, err
		}
		switch event.Type {
		case "response.completed", "response.failed", "response.incomplete", "error":
			s.terminal = true
		case "codex.response.metadata":
			s.metadata(event.State)
		case "codex.rate_limits":
			// Transport telemetry, not a model event. The socket owns it: it
			// is the single WebSocket quota observation point (the prewarm
			// loop observes the same frames before any reader exists), and
			// consuming it here means no downstream consumer can ever see it.
			// The HTTP path has no socket layer and observes the same frame
			// in the subscription frame state instead.
			s.quota(raw)
			continue
		case "response.output_item.done":
			if !s.recordItem(event) {
				s.invalid = true // A duplicate, gap or over-bound snapshot cannot be trusted.
			}
		}
		s.pending.WriteString("event: " + event.Type + "\ndata: ")
		if err := json.Compact(&s.pending, raw); err != nil {
			return 0, err
		}
		s.pending.WriteString("\n\n")
		if event.Type == "response.completed" && s.reuse != nil && s.ctx.Err() == nil {
			output, ok := s.completedOutput(event)
			s.once.Do(func() {
				if !ok || !s.reuse(event.Response.ID, output) {
					_ = s.conn.CloseNow()
				}
			})
		}
		return s.pending.Read(p)
	}
}
func (s *socketStream) Close() error {
	var err error
	s.once.Do(func() { err = s.conn.CloseNow() })
	return err
}
