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
	if r.Method != http.MethodPost {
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
		turn:    profile.nextTurn(),
		w:       w,
		r:       r,
		path:    rest,
		query:   r.URL.Query(),
		body:    body,
	}
	profile.handle(ex)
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
		log.Printf("mockupstream: unknown control path %s", r.URL.Path)
		writePlainJSON(w, http.StatusNotFound, map[string]string{"error": "unknown control endpoint"})
	}
}
