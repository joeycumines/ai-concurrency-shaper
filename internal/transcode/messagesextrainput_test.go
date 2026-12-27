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
		"request":      {`{"model":"m","max_tokens":9,"messages":[{"role":"user","content":"hi"}],"surprise":{"tool_use":{}}}`, "surprise"},
		"block":        {`{"model":"m","max_tokens":9,"messages":[{"role":"user","content":"hi"},{"role":"assistant","content":[{"type":"text","text":"a"},{"type":"tool_use","id":"t","name":"f","input":{"safeguards":1},"safeguards":{}}]}]}`, "messages.1.content.1.safeguards"},
		"tool":         {`{"model":"m","max_tokens":9,"messages":[{"role":"user","content":"hi"}],"tools":[{"name":"f","input_schema":{"type":"object","properties":{"surprise":{}}},"surprise":1}]}`, "tools.0.surprise"},
		"system block": {`{"model":"m","max_tokens":9,"system":[{"type":"text","text":"s","surprise":1}],"messages":[{"role":"user","content":"hi"}]}`, "system.0.surprise"},
		"colliding cache_control on thinking": {
			`{"model":"m","max_tokens":9,"system":[{"type":"text","text":"sys","cache_control":{"type":"ephemeral"}}],"messages":[{"role":"user","content":"hi"},{"role":"assistant","content":[{"type":"thinking","thinking":"t","signature":"s","cache_control":{"type":"ephemeral"}}]}]}`,
			"messages.1.content.0.cache_control",
		},
		"colliding text on tool_reference": {
			`{"model":"m","max_tokens":9,"messages":[{"role":"user","content":[{"type":"text","text":"go"}]},{"role":"assistant","content":[{"type":"tool_use","id":"c1","name":"f","input":{}}]},{"role":"user","content":[{"type":"tool_result","tool_use_id":"c1","content":[{"type":"tool_reference","tool_name":"f","text":"x"}]}]}]}`,
			"messages.2.content.0.content.0.text",
		},
		"colliding name on text block": {
			`{"model":"m","max_tokens":9,"tools":[{"name":"f","input_schema":{"type":"object"}}],"messages":[{"role":"user","content":[{"type":"text","text":"hi","name":"bad"}]}]}`,
			"messages.0.content.0.name",
		},
		"repeated on every tool": {
			`{"model":"m","max_tokens":9,"messages":[{"role":"user","content":"hi"}],"tools":[` +
				strings.TrimSuffix(strings.Repeat(`{"name":"f","input_schema":{"type":"object"},"surprise":1},`, 200), ",") + `]}`,
			"tools.0.surprise",
		},
		"repeated among valid uses": {
			`{"model":"m","max_tokens":9,"system":[{"type":"text","text":"s","cache_control":{"type":"ephemeral"}}],"messages":[{"role":"user","content":"hi"},{"role":"assistant","content":[` +
				strings.TrimSuffix(strings.Repeat(`{"type":"thinking","thinking":"t","signature":"s","cache_control":{"type":"ephemeral"}},`, 100), ",") + `]}]}`,
			"messages.1.content.0.cache_control",
		},
		"multiple colliding cache_control on thinking": {
			`{"model":"m","max_tokens":9,"system":[{"type":"text","text":"sys","cache_control":{"type":"ephemeral"}}],"messages":[{"role":"user","content":"hi"},{"role":"assistant","content":[{"type":"thinking","thinking":"t1","signature":"s1","cache_control":{"type":"ephemeral"}},{"type":"thinking","thinking":"t2","signature":"s2","cache_control":{"type":"ephemeral"}}]}]}`,
			"messages.1.content.0.cache_control",
		},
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

// TestSafeguardsDeniedLossKeepsTheClientsRecoveryWording proves that denying
// the anthropic_safeguards loss still refuses in the field-path wording the
// Claude Code matcher accepts (a generic unsupported-feature message strands
// the session), and that the message names the loss and its remedy.
func TestSafeguardsDeniedLossKeepsTheClientsRecoveryWording(t *testing.T) {
	handler := newIsErrorTestHandler(t, StrictLossPolicy(), func(*http.Request) (*http.Response, error) {
		t.Error("a refused request reached the upstream")
		return nil, io.ErrUnexpectedEOF
	})
	rec := httptest.NewRecorder()
	handler.ServeHTTP(rec, httptest.NewRequest(http.MethodPost, "/v1/messages", strings.NewReader(
		`{"model":"m","max_tokens":9,"messages":[{"role":"user","content":"hi"}],"safeguards":[{"type":"dangerous_tool_use","classifier_context":{"v":1}}]}`)))
	var body struct {
		Type  string
		Error struct{ Type, Message string }
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &body); err != nil {
		t.Fatal(err)
	}
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("status %d: %s", rec.Code, rec.Body)
	}
	if !safeguardsRefusal.MatchString(body.Error.Message) {
		t.Fatalf("claude-code would not recognise %q", body.Error.Message)
	}
	for _, want := range []string{"anthropic_safeguards", "-transcode-allow-loss"} {
		if !strings.Contains(body.Error.Message, want) {
			t.Fatalf("message %q lacks %q", body.Error.Message, want)
		}
	}
}
