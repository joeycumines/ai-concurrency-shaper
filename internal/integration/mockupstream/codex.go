package main

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"net/http"
	"strings"

	"github.com/coder/websocket"
)

// ChatGPT Codex subscription backend: the vendor's stateless streaming
// Responses surface (HTTP SSE and WebSocket v2) under a mount that also serves
// its auxiliary endpoints. Inference validation and emission reuse the
// Responses profile machinery; the header, body and path contract is enforced
// here.

// codexClaims decodes the account identity the proxy was given. The signature
// is not checked: this simulator never holds the issuer's private key, and its
// job is to verify what the proxy sends, not to re-authenticate it.
func codexClaims(token string) (account, user string, ok bool) {
	parts := strings.Split(token, ".")
	if len(parts) != 3 {
		return "", "", false
	}
	payload, err := base64.RawURLEncoding.DecodeString(parts[1])
	if err != nil {
		return "", "", false
	}
	var claims struct {
		Subject string `json:"sub"`
		Auth    struct {
			Account string `json:"chatgpt_account_id"`
			User    string `json:"chatgpt_user_id"`
		} `json:"https://api.openai.com/auth"`
	}
	if json.Unmarshal(payload, &claims) != nil {
		return "", "", false
	}
	return claims.Auth.Account, firstNonEmpty(claims.Auth.User, claims.Subject), true
}

func firstNonEmpty(values ...string) string {
	for _, value := range values {
		if value != "" {
			return value
		}
	}
	return ""
}

// requireCodexHeaders enforces the documented request identity and cache
// affinity contract. It returns a rejection reason and detail when violated.
func (ex *exchange) requireCodexHeaders() (reason, detail string) {
	authorization := ex.header("Authorization")
	bearer, ok := strings.CutPrefix(authorization, "Bearer ")
	if !ok || strings.TrimSpace(bearer) == "" {
		return "missing bearer credential", "missing or malformed Authorization bearer"
	}
	if _, issued := ex.sim.subscriptionGrant(bearer); !issued {
		return "unknown inference credential", "the bearer was not issued by the token endpoint"
	}
	if ex.header("OpenAI-Organization") != "" || ex.header("OpenAI-Project") != "" {
		return "platform identity on a subscription request", "OpenAI-Organization and OpenAI-Project are reserved for API-key actors"
	}
	account := ex.header("ChatGPT-Account-ID")
	if claimed, _, ok := codexClaims(bearer); ok && claimed != "" && account != claimed {
		return "account header mismatch", fmt.Sprintf("ChatGPT-Account-ID %q does not match the credential account", account)
	}
	session, thread, client := ex.header("Session-Id"), ex.header("Thread-Id"), ex.header("X-Client-Request-Id")
	if session == "" {
		return "missing session affinity", "session-id is required for prompt-cache affinity"
	}
	if thread != session || client != session {
		return "inconsistent session affinity", "thread-id and x-client-request-id must equal session-id"
	}
	var body struct {
		Store          *bool  `json:"store"`
		Stream         *bool  `json:"stream"`
		PromptCacheKey string `json:"prompt_cache_key"`
	}
	if err := json.Unmarshal(ex.body, &body); err != nil {
		return "malformed request JSON", err.Error()
	}
	if body.Store == nil || *body.Store {
		return "store must be false", "Store must be set to false"
	}
	if body.Stream == nil || !*body.Stream {
		return "stream must be true", "Stream must be set to true"
	}
	if body.PromptCacheKey != session {
		return "prompt cache key mismatch", fmt.Sprintf("prompt_cache_key %q must equal session-id %q", body.PromptCacheKey, session)
	}
	return "", ""
}

// handleCodexSubscriptionNoWebSocket refuses the WebSocket upgrade while
// serving the HTTP SSE surface, so a suite can prove the fallback and its
// cooldown.
func handleCodexSubscriptionNoWebSocket(ex *exchange) {
	if ex.path == "/responses" && ex.r.Method == http.MethodGet {
		ex.reject(http.StatusServiceUnavailable, "websocket refused", map[string]string{"detail": "WebSocket temporarily unavailable"})
		return
	}
	handleCodexSubscription(ex)
}

// handleCodexSubscription serves the Codex backend mount.
func handleCodexSubscription(ex *exchange) {
	switch {
	case ex.path == "/responses" && ex.r.Method == http.MethodGet:
		ex.codexWebSocket()
	case ex.path == "/responses" && ex.r.Method == http.MethodPost:
		if reason, detail := ex.requireCodexHeaders(); reason != "" {
			ex.reject(http.StatusBadRequest, reason, map[string]string{"detail": detail})
			return
		}
		// The vendor attaches quota telemetry to every inference response.
		ex.w.Header().Set("x-codex-plan-type", "plus")
		ex.w.Header().Set("x-codex-primary-used-percent", "14.5")
		ex.w.Header().Set("x-codex-primary-window-minutes", "300")
		ex.w.Header().Set("x-codex-secondary-used-percent", "6.2")
		ex.w.Header().Set("x-codex-secondary-window-minutes", "10080")
		handleResponses(ex, responsesBehavior{statelessStore: true, strictPairs: true})
	case ex.path == "/responses/compact" && ex.r.Method == http.MethodPost:
		// Retired on ChatGPT OAuth accounts: the vendor answers 404 here.
		ex.reject(http.StatusNotFound, "retired compaction endpoint", map[string]string{"detail": "Not Found"})
	case ex.path == "/models" && ex.r.Method == http.MethodGet:
		if ex.header("Authorization") == "" {
			ex.reject(http.StatusUnauthorized, "missing bearer credential", map[string]string{"detail": "Unauthorized"})
			return
		}
		ex.accept()
		ex.w.Header().Set("x-models-etag", `W/"codex-mock"`)
		ex.writeJSON(http.StatusOK, map[string]any{"models": []map[string]any{
			{"slug": "opaque-codex", "display_name": "Opaque Codex", "visibility": "list", "supported_in_api": true, "use_responses_lite": false},
			{"slug": "opaque-lite", "display_name": "Opaque Lite", "visibility": "list", "supported_in_api": true, "use_responses_lite": true},
		}})
	case ex.path == "/alpha/search" && ex.r.Method == http.MethodPost:
		var body map[string]json.RawMessage
		if err := json.Unmarshal(ex.body, &body); err != nil {
			ex.reject(http.StatusBadRequest, "malformed search request", map[string]string{"error": "malformed search request"})
			return
		}
		for _, forbidden := range []string{"prompt_cache_key", "prompt_cache_retention"} {
			if _, present := body[forbidden]; present {
				ex.reject(http.StatusBadRequest, forbidden+" on the search endpoint", map[string]string{"error": "unknown_parameter: '" + forbidden + "'"})
				return
			}
		}
		ex.accept()
		ex.writeJSON(http.StatusOK, map[string]any{"output": "search complete", "results": []any{}})
	default:
		ex.reject(http.StatusNotFound, "unknown codex path", map[string]string{"detail": "Not Found"})
	}
}

// wsStreamWriter turns the SSE writes of the Responses emitter into WebSocket
// text frames, so the WebSocket surface emits exactly the HTTP event payloads.
type wsStreamWriter struct {
	ctx            context.Context
	conn           *websocket.Conn
	header         http.Header
	pending        bytes.Buffer
	lastResponseID string
}

func (w *wsStreamWriter) Header() http.Header { return w.header }

func (w *wsStreamWriter) WriteHeader(int) {}

func (w *wsStreamWriter) Write(p []byte) (int, error) {
	w.pending.Write(p)
	for {
		raw := w.pending.Bytes()
		end := bytes.Index(raw, []byte("\n\n"))
		if end < 0 {
			return len(p), nil
		}
		block := string(raw[:end])
		w.pending.Next(end + 2)
		var data []string
		for line := range strings.SplitSeq(block, "\n") {
			if payload, ok := strings.CutPrefix(line, "data: "); ok {
				data = append(data, payload)
			}
		}
		if len(data) == 0 {
			continue
		}
		frame := strings.Join(data, "\n")
		var probe struct {
			Type     string `json:"type"`
			Response struct {
				ID string `json:"id"`
			} `json:"response"`
		}
		if json.Unmarshal([]byte(frame), &probe) == nil && probe.Type == "response.completed" && probe.Response.ID != "" {
			w.lastResponseID = probe.Response.ID
		}
		if err := w.conn.Write(w.ctx, websocket.MessageText, []byte(frame)); err != nil {
			return 0, err
		}
	}
}

// codexWebSocket serves the WebSocket v2 transport: one prewarm frame mints the
// response id and conversation affinity, then every generation frame carries
// only new input under previous_response_id.
func (ex *exchange) codexWebSocket() {
	if ex.header("OpenAI-Beta") != "responses_websockets=2026-02-06" {
		ex.reject(http.StatusBadRequest, "missing websocket beta", map[string]string{"detail": "OpenAI-Beta responses_websockets is required"})
		return
	}
	if ex.header("Authorization") == "" {
		ex.reject(http.StatusUnauthorized, "missing bearer credential", map[string]string{"detail": "Unauthorized"})
		return
	}
	conn, err := websocket.Accept(ex.w, ex.r, nil)
	if err != nil {
		ex.reject(http.StatusBadRequest, "websocket upgrade failed", map[string]string{"detail": err.Error()})
		return
	}
	defer conn.CloseNow()
	conn.SetReadLimit(16 << 20)
	ex.accept()
	ctx := ex.r.Context()
	var lastID, conversation string
	generations := 0
	send := func(frame string) bool {
		return conn.Write(ctx, websocket.MessageText, []byte(frame)) == nil
	}
	for {
		kind, raw, err := conn.Read(ctx)
		if err != nil {
			return
		}
		if kind != websocket.MessageText {
			continue
		}
		// Every frame is its own request record: verdicts, completion and the
		// derived ids must be attributed to the frame that produced them, not to
		// the HTTP upgrade that opened the socket.
		ex.index = ex.profile.recordRequest(requestRecord{
			Method: "WS", Path: "/responses",
			BodyBase64: base64.StdEncoding.EncodeToString(raw),
		})
		var frame struct {
			Type      string          `json:"type"`
			Generate  *bool           `json:"generate"`
			Previous  string          `json:"previous_response_id"`
			Input     json.RawMessage `json:"input"`
			Model     string          `json:"model"`
			Tools     []responsesTool `json:"tools"`
			Reasoning json.RawMessage `json:"reasoning"`
			Include   []string        `json:"include"`
		}
		if json.Unmarshal(raw, &frame) != nil || frame.Type != "response.create" {
			ex.profile.finishRequest(ex.index, "invalid websocket frame")
			send(`{"type":"error","status":400,"error":{"message":"invalid websocket frame"}}`)
			return
		}
		items, err := parseResponsesInput(frame.Input)
		if err != nil {
			ex.profile.finishRequest(ex.index, "invalid input")
			send(`{"type":"error","status":400,"error":{"message":"invalid input"}}`)
			return
		}
		if frame.Generate != nil && !*frame.Generate {
			// Prewarm: mint the socket's response id and conversation affinity.
			if conversation == "" && len(items) > 0 {
				conversation = fmt.Sprintf("%x", digestOf(items[0]))
			}
			lastID = ex.simID("resp_warm")
			if !send(`{"type":"response.completed","response":{"id":"` + lastID + `","status":"completed","output":[],"usage":{"input_tokens":12,"output_tokens":1,"total_tokens":13}}}`) {
				return
			}
			send(`{"type":"codex.rate_limits","plan_type":"plus","rate_limits":{"limit_id":"codex",` +
				`"primary":{"used_percent":14.5,"window_minutes":300},"secondary":{"used_percent":6.2,"window_minutes":10080}},` +
				`"credits":{"has_credits":false,"unlimited":false,"balance":"0"}}`)
			ex.profile.markCompleted(ex.index)
			continue
		}
		// A generation consumes the next scripted turn.
		ex.turn = ex.profile.nextTurn()
		generations++
		if ex.turn.MalformedFrame {
			_ = conn.Write(ctx, websocket.MessageText, []byte("this is not a json event"))
			return
		}
		if generations == 1 {
			send(`{"type":"codex.response.metadata","x-codex-turn-state":"` + ex.profile.name + `-turn-state"}`)
		}
		writer := &wsStreamWriter{ctx: ctx, conn: conn, header: http.Header{}}
		original := ex.w
		ex.w = writer
		ex.turn.Stream = "force"
		switch {
		case frame.Previous == "":
			// New turn: full-context validation and the stable conversation key.
			if conversation == "" && len(items) > 0 {
				conversation = fmt.Sprintf("%x", digestOf(items[0]))
			}
			ex.body = raw
			handleResponses(ex, responsesBehavior{})
		case frame.Previous != lastID:
			ex.w = original
			ex.profile.finishRequest(ex.index, "unknown previous_response_id")
			send(`{"type":"error","status":400,"error":{"message":"unknown previous_response_id"}}`)
			return
		default:
			// Tool-loop continuation: only new input under the socket's state,
			// held to the same item contract as a full request.
			if _, _, ok := validateResponsesItems(ex, items); !ok {
				ex.w = original
				send(`{"type":"error","status":400,"error":{"message":"invalid input"}}`)
				return
			}
			t := &responsesTurnRequest{
				req:             &responsesRequest{Model: frame.Model, Input: frame.Input, Tools: frame.Tools, Reasoning: frame.Reasoning, Include: frame.Include},
				items:           items,
				behavior:        responsesBehavior{},
				conversationKey: conversation,
			}
			ex.responsesRespond(t)
		}
		ex.w = original
		if ex.profile.requestRejected(ex.index) {
			send(`{"type":"error","status":400,"error":{"message":"request rejected; see the control request log"}}`)
			return
		}
		if writer.lastResponseID == "" {
			return
		}
		lastID = writer.lastResponseID
	}
}
