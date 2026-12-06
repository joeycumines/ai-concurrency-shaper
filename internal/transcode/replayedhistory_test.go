package transcode

import (
	"encoding/json"
	"strings"
	"testing"
)

// History is the client's record of what already happened. These shapes come
// from real Codex and Claude Code transcripts; refusing one ends the
// conversation, because the client sends it again on every turn.

func TestReplayedInvalidArgumentsKeepEveryByte(t *testing.T) {
	for _, arguments := range []string{`{"cmd":"python3 - <<'PY`, `[1,2]`, `"text"`, `{"a":1}{"b":2}`} {
		quoted, err := json.Marshal(arguments)
		if err != nil {
			t.Fatal(err)
		}
		body := []byte(`{"model":"m","input":[` +
			`{"type":"message","role":"user","content":"go"},` +
			`{"type":"function_call","call_id":"c1","name":"exec","arguments":` + string(quoted) + `},` +
			`{"type":"function_call_output","call_id":"c1","output":"failed to parse arguments"}]}`)
		decoded, _, err := DecodeResponsesRequest(body, StrictLossPolicy())
		if err != nil {
			t.Fatalf("%s: %v", arguments, err)
		}
		if !reportHasFeature(decoded.Report, FeatureInvalidToolArguments) {
			t.Fatalf("%s: no note in %v", arguments, decoded.Report.Losses)
		}
		raw, _, err := RenderChatRequest(decoded.Request, testStreamContext(), ChatCapabilities{})
		if err != nil {
			t.Fatal(err)
		}
		var request struct {
			Messages []struct {
				ToolCalls []struct{ Function struct{ Arguments string } } `json:"tool_calls"`
			}
		}
		if err := json.Unmarshal(raw, &request); err != nil {
			t.Fatal(err)
		}
		var kept struct{ Arguments string }
		if err := json.Unmarshal([]byte(request.Messages[1].ToolCalls[0].Function.Arguments), &kept); err != nil || kept.Arguments != arguments {
			t.Fatalf("%s became %s (%v)", arguments, raw, err)
		}
	}
}

func TestReplayedValidArgumentsAreUntouched(t *testing.T) {
	body := []byte(`{"model":"m","input":[{"type":"message","role":"user","content":"go"},` +
		`{"type":"function_call","call_id":"c1","name":"exec","arguments":" {\"b\":1,\"a\":{\"z\":1,\"y\":2}} "},` +
		`{"type":"function_call_output","call_id":"c1","output":"ok"}]}`)
	decoded, _, err := DecodeResponsesRequest(body, StrictLossPolicy())
	if err != nil || reportHasFeature(decoded.Report, FeatureInvalidToolArguments) {
		t.Fatalf("%v %v", err, decoded.Report.Losses)
	}
	call := decoded.Request.Turns[1].Parts[0].(CanonicalFunctionCall)
	if string(call.Arguments) != `{"b":1,"a":{"z":1,"y":2}}` {
		t.Fatalf("arguments = %s", call.Arguments)
	}
}

func TestReplayedReasoningWithoutAnID(t *testing.T) {
	body := []byte(`{"model":"m","input":[{"type":"message","role":"user","content":"go"},` +
		`{"type":"reasoning","summary":[],"encrypted_content":"opaque"},` +
		`{"type":"message","role":"assistant","content":[{"type":"output_text","text":"ok"}]}]}`)
	if _, _, err := DecodeResponsesRequest(body, StrictLossPolicy()); err != nil {
		t.Fatal(err)
	}
}

func messagesHistory(block, result string) []byte {
	return []byte(`{"model":"m","max_tokens":9,"messages":[{"role":"user","content":"go"},` +
		`{"role":"assistant","content":[{"type":"tool_use","id":"t1","name":"f","input":{}` + block + `}]},` +
		`{"role":"user","content":[{"type":"tool_result","tool_use_id":"t1","content":` + result + `}]}]}`)
}

func TestReplayedToolCaller(t *testing.T) {
	for _, tc := range []struct{ caller, strict, err string }{
		{caller: `{"type":"direct"}`},
		{caller: `{"type":"code_execution_20260120","tool_id":"srvtoolu_1"}`, strict: "anthropic_server_tools"},
		{caller: `{"type":"direct","tool_id":"x"}`, err: "no tool_id"},
		{caller: `{"type":"code_execution_20260120"}`, err: "no tool_id"},
		{caller: `{"type":"surprise"}`, err: "unknown tool_use caller"},
		{caller: `{"type":"direct","surprise":1}`, err: "surprise"},
	} {
		body := messagesHistory(`,"caller":`+tc.caller, `"ok"`)
		policy := LossPolicy{Allowed: map[Feature]struct{}{FeatureAnthropicServerTools: {}}}
		decoded, err := DecodeMessagesRequest(body, policy)
		if tc.err != "" {
			if err == nil || !strings.Contains(err.Error(), tc.err) {
				t.Errorf("%s: err = %v, want %q", tc.caller, err, tc.err)
			}
			continue
		}
		if err != nil {
			t.Errorf("%s: %v", tc.caller, err)
			continue
		}
		if lost := reportHasFeature(decoded.Report, FeatureAnthropicServerTools); lost != (tc.strict != "") {
			t.Errorf("%s: losses %v", tc.caller, decoded.Report.Losses)
		}
		if _, err := DecodeMessagesRequest(body, StrictLossPolicy()); (err != nil) != (tc.strict != "") {
			t.Errorf("%s: strict err = %v", tc.caller, err)
		}
	}
}

func TestReplayedToolReference(t *testing.T) {
	decoded, err := DecodeMessagesRequest(messagesHistory("", `[{"type":"tool_reference","tool_name":"Monitor"},{"type":"text","text":"done"}]`), StrictLossPolicy())
	if err != nil {
		t.Fatal(err)
	}
	if !reportHasFeature(decoded.Report, FeatureAnthropicControls) {
		t.Fatalf("no note in %v", decoded.Report.Losses)
	}
	raw, _, err := RenderChatRequest(decoded.Request, testStreamContext(), ChatCapabilities{})
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(raw), "Monitor") || !strings.Contains(string(raw), "done") {
		t.Fatalf("the reference was lost: %s", raw)
	}
	for name, body := range map[string][]byte{
		"no name":               messagesHistory("", `[{"type":"tool_reference"}]`),
		"unknown member":        messagesHistory("", `[{"type":"tool_reference","tool_name":"f","text":"x"}]`),
		"outside a tool result": []byte(`{"model":"m","max_tokens":9,"messages":[{"role":"user","content":[{"type":"tool_reference","tool_name":"f"}]}]}`),
	} {
		if _, err := DecodeMessagesRequest(body, LossPolicy{}); err == nil {
			t.Errorf("%s: accepted", name)
		}
	}
}
