package transcode

import (
	"testing"
)

// TestFieldClientReplayCorpus verifies redacted request shapes captured from
// real clients (Codex CLI, Claude Code, and google-genai / Antigravity) decode
// cleanly and render across every supported target dialect.
func TestFieldClientReplayCorpus(t *testing.T) {
	allAllowed := LossPolicy{Allowed: map[Feature]struct{}{}}
	for _, e := range lossRegistry {
		allAllowed.Allowed[e.Key] = struct{}{}
	}
	caps := ChatCapabilities{
		ImageInput:        true,
		ParallelToolCalls: true,
		StructuredOutputs: true,
		ToolResultImages:  true,
	}

	t.Run("codex_responses_session_with_agent_context_and_namespace_replay", func(t *testing.T) {
		body := []byte(`{
			"model": "gpt-5",
			"max_output_tokens": 1024,
			"stream": true,
			"input": [
				{"type": "message", "role": "developer", "content": [{"type": "input_text", "text": "Be concise."}]},
				{"type": "function_call_output", "id": "fco_1", "name": "goal_objective", "namespace": "agent", "output": "finish task"},
				{"type": "message", "role": "user", "content": [{"type": "input_text", "text": "check file"}]},
				{"type": "reasoning", "summary": [{"type": "summary_text", "text": "thinking"}]},
				{"type": "function_call", "call_id": "call_1", "name": "read", "namespace": "fs", "arguments": "{\"path\":\"a.go\"}"},
				{"type": "function_call_output", "call_id": "call_1", "output": "package main"}
			],
			"tools": [
				{"type": "function", "name": "write", "strict": false, "parameters": {"type": "object"}}
			]
		}`)
		dec, _, err := DecodeResponsesRequest(body, allAllowed)
		if err != nil {
			t.Fatalf("DecodeResponsesRequest: %v", err)
		}
		ctx := &ExchangeContext{UpstreamModel: "m", LossPolicy: allAllowed}
		if _, _, err := RenderChatRequest(dec.Request, ctx, caps); err != nil {
			t.Errorf("RenderChatRequest: %v", err)
		}
		if _, _, err := RenderGeminiRequest(dec.Request, ctx); err != nil {
			t.Errorf("RenderGeminiRequest: %v", err)
		}
		if _, _, err := RenderMessagesRequest(dec.Request, ctx); err != nil {
			t.Errorf("RenderMessagesRequest: %v", err)
		}
	})

	t.Run("claude_code_messages_session_with_tool_caller_and_tool_reference", func(t *testing.T) {
		body := []byte(`{
			"model": "claude-sonnet-4-5",
			"max_tokens": 1024,
			"stream": true,
			"system": [{"type": "text", "text": "You are Claude Code.", "cache_control": {"type": "ephemeral"}}],
			"messages": [
				{"role": "user", "content": [{"type": "text", "text": "search tools"}]},
				{"role": "assistant", "content": [
					{"type": "thinking", "thinking": "checking", "signature": "sig_live_1"},
					{"type": "tool_use", "id": "toolu_1", "name": "tool_search", "input": {"q": "read"}, "caller": {"type": "direct"}}
				]},
				{"role": "user", "content": [
					{"type": "tool_result", "tool_use_id": "toolu_1", "content": [
						{"type": "text", "text": "found"},
						{"type": "tool_reference", "tool_name": "read_file"}
					]}
				]}
			],
			"tools": [
				{"name": "tool_search", "input_schema": {"type": "object", "properties": {"q": {"type": "string"}}}}
			]
		}`)
		dec, err := DecodeMessagesRequest(body, allAllowed)
		if err != nil {
			t.Fatalf("DecodeMessagesRequest: %v", err)
		}
		ctx := &ExchangeContext{UpstreamModel: "m", LossPolicy: allAllowed}
		if _, _, err := RenderChatRequest(dec.Request, ctx, caps); err != nil {
			t.Errorf("RenderChatRequest: %v", err)
		}
		if _, _, err := RenderResponsesRequest(dec.Request, ctx); err != nil {
			t.Errorf("RenderResponsesRequest: %v", err)
		}
		if _, _, err := RenderGeminiRequest(dec.Request, ctx); err != nil {
			t.Errorf("RenderGeminiRequest: %v", err)
		}
	})

	t.Run("antigravity_gemini_session_with_function_response_image_and_text", func(t *testing.T) {
		body := []byte(`{
			"contents": [
				{"role": "user", "parts": [{"text": "open screenshot"}]},
				{"role": "model", "parts": [{"functionCall": {"id": "fc_1", "name": "view_file", "args": {"path": "screen.png"}}}]},
				{"role": "user", "parts": [{"functionResponse": {
					"id": "fc_1",
					"name": "view_file",
					"scheduling": "WHEN_IDLE",
					"response": {"output": "loaded"},
					"parts": [
						{"inlineData": {"mimeType": "image/png", "data": "iVBORw0KGgo="}},
						{"inlineData": {"mimeType": "text/plain", "data": "aGVsbG8="}}
					]
				}}]}
			],
			"generationConfig": {"maxOutputTokens": 1024},
			"tools": [{"functionDeclarations": [{"name": "view_file", "parameters": {"type": "OBJECT"}}]}]
		}`)
		dec, _, err := DecodeGeminiRequest(body, allAllowed, UpstreamChatCompletions)
		if err != nil {
			t.Fatalf("DecodeGeminiRequest: %v", err)
		}
		ctx := &ExchangeContext{UpstreamModel: "m", LossPolicy: allAllowed}
		if _, _, err := RenderChatRequest(dec.Request, ctx, caps); err != nil {
			t.Errorf("RenderChatRequest: %v", err)
		}
		if _, _, err := RenderResponsesRequest(dec.Request, ctx); err != nil {
			t.Errorf("RenderResponsesRequest: %v", err)
		}
		if _, _, err := RenderMessagesRequest(dec.Request, ctx); err != nil {
			t.Errorf("RenderMessagesRequest: %v", err)
		}
	})
}
