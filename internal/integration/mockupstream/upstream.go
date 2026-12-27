package main

import (
	"encoding/base64"
	"encoding/json"
	"io"
	"log"
	"net/http"
	"strings"
)

// serveUpstream routes /p/<profile>/<vendor path> to the profile's protocol
// handler, recording the request first.
func (s *simulator) serveUpstream(w http.ResponseWriter, r *http.Request) {
	name, rest, ok := splitProfilePath(r.URL.Path)
	if !ok {
		writePlainJSON(w, http.StatusNotFound, map[string]string{"error": "unknown profile"})
		return
	}
	profile := s.profile(name)
	if profile == nil {
		writePlainJSON(w, http.StatusNotFound, map[string]string{"error": "unknown profile"})
		return
	}
	if !validVendorPath(profile.name, profile.protocol, rest) {
		writeVendorNotFound(w, profile.protocol, rest)
		return
	}
	if r.Method != http.MethodPost && profile.protocol != protoCodex {
		writePlainJSON(w, http.StatusMethodNotAllowed, map[string]string{"error": "method not allowed"})
		return
	}

	body, err := drainBody(r)
	if err != nil {
		writePlainJSON(w, http.StatusBadRequest, map[string]string{"error": "cannot read request body"})
		return
	}
	if len(body) > maxRequestBody {
		writePlainJSON(w, http.StatusRequestEntityTooLarge, map[string]string{"error": "request body too large"})
		return
	}

	headers := make(map[string]string, len(r.Header))
	for key, values := range r.Header {
		headers[key] = strings.Join(values, ", ")
	}
	index := profile.recordRequest(requestRecord{
		Method:     r.Method,
		Path:       rest,
		Query:      r.URL.RawQuery,
		Headers:    headers,
		BodyBase64: base64.StdEncoding.EncodeToString(body),
	})

	ex := &exchange{
		sim:     s,
		profile: profile,
		index:   index,
		turn: func() turn {
			// A WebSocket upgrade consumes no scripted turn: each generation
			// frame inside the socket consumes one.
			if profile.protocol == protoCodex && r.Method == http.MethodGet {
				return turn{}
			}
			return profile.nextTurn()
		}(),
		w:     w,
		r:     r,
		path:  rest,
		query: r.URL.Query(),
		body:  body,
	}
	profile.handle(ex)
}

// validVendorPath reports whether the path is one the protocol actually
// serves; the simulator must never answer an arbitrary path.
func validVendorPath(profile string, protocol protoKind, path string) bool {
	switch protocol {
	case protoMessages:
		return path == "/v1/messages"
	case protoResponses:
		if profile == "responses-azure-stateless" {
			return path == "/openai/v1/responses"
		}
		return path == "/v1/responses"
	case protoInteractions:
		return path == "/v1beta/interactions"
	case protoChat:
		switch profile {
		case "chat-gemini-openai-compat":
			return path == "/v1beta/openai/chat/completions"
		case "chat-openrouter-details":
			return path == "/api/v1/chat/completions"
		default:
			return path == "/v1/chat/completions"
		}
	case protoGemini:
		const prefix = "/v1beta/models/"
		if !strings.HasPrefix(path, prefix) {
			return false
		}
		segment := path[len(prefix):]
		if strings.Contains(segment, "/") {
			return false
		}
		_, action, ok := splitModelAction(segment)
		return ok && (action == "generateContent" || action == "streamGenerateContent")
	case protoOAuth:
		return path == "/oauth/token" || path == "/api/accounts/oauth/token"
	case protoCodex:
		return path == "/responses" || path == "/responses/compact" || path == "/models" || path == "/alpha/search"
	}
	return false
}

// writeVendorNotFound renders the protocol's own 404 shape.
func writeVendorNotFound(w http.ResponseWriter, protocol protoKind, path string) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(http.StatusNotFound)
	switch protocol {
	case protoMessages:
		_, _ = w.Write([]byte(`{"type":"error","error":{"type":"not_found_error","message":"Not found"}}`))
	case protoResponses, protoChat:
		_, _ = w.Write([]byte(`{"error":{"message":"Invalid URL (POST ` + path + `)","type":"invalid_request_error","param":null,"code":null}}`))
	case protoOAuth, protoCodex:
		_, _ = w.Write([]byte(`{"detail":"Not Found"}`))
	default:
		_, _ = w.Write([]byte(`{"error":{"code":404,"message":"The requested operation is not supported.","status":"NOT_FOUND"}}`))
	}
}

// splitProfilePath splits "/p/<profile>/<rest>" into the profile name and the
// remaining vendor path (which always starts with "/").
func splitProfilePath(path string) (name, rest string, ok bool) {
	const mount = "/p/"
	if !strings.HasPrefix(path, mount) {
		return "", "", false
	}
	tail := path[len(mount):]
	if i := strings.IndexByte(tail, '/'); i >= 0 {
		return tail[:i], tail[i:], true
	}
	return tail, "/", true
}

func writePlainJSON(w http.ResponseWriter, status int, v any) {
	data, err := json.Marshal(v)
	if err != nil {
		data = []byte(`{"error":"mockupstream: response marshal failure"}`)
	}
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_, _ = w.Write(data)
}

// serveControl implements the control API on the control listener.
func (s *simulator) serveControl(w http.ResponseWriter, r *http.Request) {
	switch {
	case r.URL.Path == "/control/healthz":
		if r.Method != http.MethodGet {
			writePlainJSON(w, http.StatusMethodNotAllowed, map[string]string{"error": "method not allowed"})
			return
		}
		w.WriteHeader(http.StatusOK)
		_, _ = io.WriteString(w, "ok")
	case r.URL.Path == "/control/reset":
		if r.Method != http.MethodPost {
			writePlainJSON(w, http.StatusMethodNotAllowed, map[string]string{"error": "method not allowed"})
			return
		}
		s.reset()
		writePlainJSON(w, http.StatusOK, map[string]bool{"ok": true})
	default:
		s.serveProfileControl(w, r)
	}
}

func (s *simulator) serveProfileControl(w http.ResponseWriter, r *http.Request) {
	name := r.URL.Query().Get("profile")
	profile := s.profile(name)
	if profile == nil {
		writePlainJSON(w, http.StatusNotFound, map[string]string{"error": "unknown profile"})
		return
	}
	switch r.URL.Path {
	case "/control/script":
		if r.Method != http.MethodPost {
			writePlainJSON(w, http.StatusMethodNotAllowed, map[string]string{"error": "method not allowed"})
			return
		}
		var payload struct {
			Turns []turn `json:"turns"`
		}
		if err := json.NewDecoder(io.LimitReader(r.Body, 4<<20)).Decode(&payload); err != nil {
			writePlainJSON(w, http.StatusBadRequest, map[string]string{"error": "invalid script: " + err.Error()})
			return
		}
		profile.scriptTurns(payload.Turns)
		writePlainJSON(w, http.StatusOK, map[string]any{"ok": true, "turns": len(payload.Turns)})
	case "/control/requests":
		if r.Method != http.MethodGet {
			writePlainJSON(w, http.StatusMethodNotAllowed, map[string]string{"error": "method not allowed"})
			return
		}
		writePlainJSON(w, http.StatusOK, profile.snapshotRequests())
	case "/control/events":
		if r.Method != http.MethodGet {
			writePlainJSON(w, http.StatusMethodNotAllowed, map[string]string{"error": "method not allowed"})
			return
		}
		writePlainJSON(w, http.StatusOK, profile.snapshotEvents())
	case "/control/release":
		if r.Method != http.MethodPost {
			writePlainJSON(w, http.StatusMethodNotAllowed, map[string]string{"error": "method not allowed"})
			return
		}
		profile.releaseHeld()
		writePlainJSON(w, http.StatusOK, map[string]bool{"ok": true})
	case "/control/held":
		if r.Method != http.MethodGet {
			writePlainJSON(w, http.StatusMethodNotAllowed, map[string]string{"error": "method not allowed"})
			return
		}
		if profile.isHeld() {
			w.WriteHeader(http.StatusOK)
			_, _ = io.WriteString(w, "held")
			return
		}
		writePlainJSON(w, http.StatusNotFound, map[string]string{"error": "no held stream"})
	default:
		if profile.control != nil && profile.control(profile, w, r) {
			return
		}
		log.Printf("mockupstream: unknown control path %s", r.URL.Path)
		writePlainJSON(w, http.StatusNotFound, map[string]string{"error": "unknown control endpoint"})
	}
}
