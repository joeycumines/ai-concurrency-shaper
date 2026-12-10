package integration

import (
	"strings"
	"testing"
)

// runTurnVia sends one turn of an existing client conversation to a specific
// provider with that provider's model name.
func runTurnVia(t *testing.T, dialect clientDialect, provider, model string, conv *conversation, prompt string, opts requestOptions) (httpResult, turnResult, error) {
	t.Helper()
	conv.model = model
	body := conv.renderRequest(prompt, opts)
	res := postJSON(t, shaperURL+"/"+provider+clientPath(dialect, model, opts.stream), body)
	if res.Status != 200 {
		return res, turnResult{}, nil
	}
	turn, err := conv.consume(res.Body, res.ContentType, opts.stream)
	return res, turn, err
}

// TestMultiHopSwitching proves that a conversation crossing upstream backends
// keeps foreign replay state out of the middle hop and restores it on return.
func TestMultiHopSwitching(t *testing.T) {
	t.Run("messages_client_messages_chat_messages", func(t *testing.T) {
		simReset(t)
		const origin = "anthropic-fable-strict"
		const middle = "chat-deepseek-kimi-strict"
		simScript(t, origin, []map[string]any{
			{"thinking": map[string]any{"text": "origin thought"}, "text": "origin answer"},
			{"text": "origin restored answer"},
		})
		simScript(t, middle, []map[string]any{{"text": "middle answer"}})

		conv := newConversation(dialectMessages, modelFor(origin))
		res, turn, err := runTurnVia(t, dialectMessages, origin, modelFor(origin), conv, "Start at the origin.", requestOptions{thinking: true})
		if res.Status != 200 || err != nil {
			t.Fatalf("origin turn: status %d err %v body %s", res.Status, err, truncate(res.Body, 1024))
		}
		carriers := carrierValues(t, turn)
		if len(carriers) == 0 {
			t.Fatalf("origin turn carried no reasoning carrier")
		}
		conv.appendAssistant(turn)

		res, turn, err = runTurnVia(t, dialectMessages, middle, modelFor(middle), conv, "Switch to the middle.", requestOptions{thinking: true})
		if res.Status != 200 || err != nil {
			t.Fatalf("middle turn: status %d err %v body %s", res.Status, err, truncate(res.Body, 1024))
		}
		conv.appendAssistant(turn)
		for _, request := range simRequests(t, middle) {
			for _, carrier := range carriers {
				if strings.Contains(string(request.body(t)), carrier) {
					t.Errorf("middle upstream received the origin carrier %q", carrier)
				}
			}
		}

		res, turn, err = runTurnVia(t, dialectMessages, origin, modelFor(origin), conv, "Return to the origin.", requestOptions{thinking: true})
		if res.Status != 200 || err != nil {
			t.Fatalf("return turn: status %d err %v body %s", res.Status, err, truncate(res.Body, 1024))
		}
		requests := simRequests(t, origin)
		if len(requests) < 2 {
			t.Fatalf("origin recorded %d requests", len(requests))
		}
		second := string(requests[1].body(t))
		if !strings.Contains(second, `"type":"thinking"`) {
			t.Errorf("return turn lost the restored thinking block: %s", truncate([]byte(second), 2048))
		}
	})

	t.Run("messages_client_responses_gemini_responses", func(t *testing.T) {
		simReset(t)
		const origin = "responses-openai-gpt62-strict"
		const middle = "gemini-gc-strict-v4"
		simScript(t, origin, []map[string]any{
			{"thinking": map[string]any{"text": "origin thought"}, "text": "origin answer"},
			{"text": "origin restored answer"},
		})
		simScript(t, middle, []map[string]any{{"text": "middle answer"}})

		conv := newConversation(dialectMessages, modelFor(origin))
		res, turn, err := runTurnVia(t, dialectMessages, origin, modelFor(origin), conv, "Start at the origin.", requestOptions{thinking: true})
		if res.Status != 200 || err != nil {
			t.Fatalf("origin turn: status %d err %v body %s", res.Status, err, truncate(res.Body, 1024))
		}
		carriers := carrierValues(t, turn)
		conv.appendAssistant(turn)
		res, turn, err = runTurnVia(t, dialectMessages, middle, modelFor(middle), conv, "Switch to the middle.", requestOptions{thinking: true})
		if res.Status != 200 || err != nil {
			t.Fatalf("middle turn: status %d err %v body %s", res.Status, err, truncate(res.Body, 1024))
		}
		conv.appendAssistant(turn)
		for _, request := range simRequests(t, middle) {
			for _, carrier := range carriers {
				if strings.Contains(string(request.body(t)), carrier) {
					t.Errorf("middle upstream received the origin carrier %q", carrier)
				}
			}
		}
		res, _, err = runTurnVia(t, dialectMessages, origin, modelFor(origin), conv, "Return to the origin.", requestOptions{thinking: true})
		if res.Status != 200 || err != nil {
			t.Fatalf("return turn: status %d err %v body %s", res.Status, err, truncate(res.Body, 1024))
		}
	})

	t.Run("responses_client_responses_chat_responses", func(t *testing.T) {
		simReset(t)
		const origin = "responses-openai-gpt62-strict"
		const middle = "chat-vllm-modern"
		simScript(t, origin, []map[string]any{
			{"thinking": map[string]any{"text": "origin thought"}, "text": "origin answer"},
			{"text": "origin restored answer"},
		})
		simScript(t, middle, []map[string]any{{"text": "middle answer"}})

		conv := newConversation(dialectResponses, modelFor(origin))
		res, turn, err := runTurnVia(t, dialectResponses, origin, modelFor(origin), conv, "Start at the origin.", requestOptions{thinking: true})
		if res.Status != 200 || err != nil {
			t.Fatalf("origin turn: status %d err %v body %s", res.Status, err, truncate(res.Body, 1024))
		}
		carriers := carrierValues(t, turn)
		conv.appendAssistant(turn)
		res, turn, err = runTurnVia(t, dialectResponses, middle, modelFor(middle), conv, "Switch to the middle.", requestOptions{thinking: true})
		if res.Status != 200 || err != nil {
			t.Fatalf("middle turn: status %d err %v body %s", res.Status, err, truncate(res.Body, 1024))
		}
		conv.appendAssistant(turn)
		for _, request := range simRequests(t, middle) {
			for _, carrier := range carriers {
				if strings.Contains(string(request.body(t)), carrier) {
					t.Errorf("middle upstream received the origin carrier %q", carrier)
				}
			}
		}
		res, _, err = runTurnVia(t, dialectResponses, origin, modelFor(origin), conv, "Return to the origin.", requestOptions{thinking: true})
		if res.Status != 200 || err != nil {
			t.Fatalf("return turn: status %d err %v body %s", res.Status, err, truncate(res.Body, 1024))
		}
	})

	t.Run("chat_backend_a_to_b", func(t *testing.T) {
		simReset(t)
		const backendA = "chat-deepseek-kimi-strict"
		const backendB = "chat-openrouter-details"
		simScript(t, backendA, []map[string]any{{"thinking": map[string]any{"text": "backend a reasoning"}, "text": "backend a answer"}})
		simScript(t, backendB, []map[string]any{{"text": "backend b answer"}})

		conv := newConversation(dialectMessages, modelFor(backendA))
		res, turn, err := runTurnVia(t, dialectMessages, backendA, modelFor(backendA), conv, "Ask backend A.", requestOptions{thinking: true})
		if res.Status != 200 || err != nil {
			t.Fatalf("backend A turn: status %d err %v body %s", res.Status, err, truncate(res.Body, 1024))
		}
		conv.appendAssistant(turn)
		res, _, err = runTurnVia(t, dialectMessages, backendB, modelFor(backendB), conv, "Ask backend B.", requestOptions{thinking: true})
		if res.Status != 200 || err != nil {
			t.Fatalf("backend B turn: status %d err %v body %s", res.Status, err, truncate(res.Body, 1024))
		}
		for _, request := range simRequests(t, backendB) {
			body := string(request.body(t))
			if strings.Contains(body, "backend a reasoning") {
				t.Errorf("backend B received backend A's reasoning text: %s", truncate([]byte(body), 2048))
			}
		}
		for _, request := range simRequests(t, backendA) {
			if strings.Contains(string(request.body(t)), "YWNzLWVudmVsb3Bl") {
				t.Errorf("backend A received an envelope prefix in its own request")
			}
		}
	})
}
