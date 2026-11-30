package transcode

import (
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"regexp"
	"strings"
	"testing"
)

// safeguardsRefusal is claude-code's own test for "this server does not check
// tool use for me"; the session runs its local check only when it matches.
var safeguardsRefusal = regexp.MustCompile(`^(?:body\.)?safeguards(?:\.\w+)*:|^messages\.\d+\.content\.\d+(?:\.\w+)*\.safeguards\b`)

func TestMessagesUnknownFieldIsRefusedInTheClientsOwnWords(t *testing.T) {
	handler := newIsErrorTestHandler(t, StrictLossPolicy(), func(*http.Request) (*http.Response, error) {
		t.Error("a refused request reached the upstream")
		return nil, io.ErrUnexpectedEOF
	})
	for name, tc := range map[string]struct{ body, want string }{
		"request":      {`{"model":"m","max_tokens":9,"messages":[{"role":"user","content":"hi"}],"safeguards":{"tool_use":{}}}`, "safeguards"},
		"block":        {`{"model":"m","max_tokens":9,"messages":[{"role":"user","content":"hi"},{"role":"assistant","content":[{"type":"text","text":"a"},{"type":"tool_use","id":"t","name":"f","input":{"safeguards":1},"safeguards":{}}]}]}`, "messages.1.content.1.safeguards"},
		"tool":         {`{"model":"m","max_tokens":9,"messages":[{"role":"user","content":"hi"}],"tools":[{"name":"f","input_schema":{"type":"object","properties":{"surprise":{}}},"surprise":1}]}`, "tools.0.surprise"},
		"system block": {`{"model":"m","max_tokens":9,"system":[{"type":"text","text":"s","surprise":1}],"messages":[{"role":"user","content":"hi"}]}`, "system.0.surprise"},
	} {
		t.Run(name, func(t *testing.T) {
			rec := httptest.NewRecorder()
			handler.ServeHTTP(rec, httptest.NewRequest(http.MethodPost, "/v1/messages", strings.NewReader(tc.body)))
			raw, err := io.ReadAll(rec.Body)
			if err != nil {
				t.Fatal(err)
			}
			var body struct {
				Type  string
				Error struct{ Type, Message string }
			}
			if err := json.Unmarshal(raw, &body); err != nil {
				t.Fatal(err)
			}
			if rec.Code != http.StatusBadRequest || body.Type != "error" || body.Error.Type != "invalid_request_error" ||
				body.Error.Message != tc.want+": Extra inputs are not permitted" {
				t.Fatalf("status %d: %s", rec.Code, raw)
			}
			if strings.Contains(tc.want, "safeguards") && !safeguardsRefusal.MatchString(body.Error.Message) {
				t.Fatalf("claude-code would not recognise %q", body.Error.Message)
			}
		})
	}
}
