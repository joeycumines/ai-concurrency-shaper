package integration

import (
	"encoding/json"
	"fmt"
	"strings"
)

// clientDialect is one of the four client-facing wire dialects.
type clientDialect string

const (
	dialectMessages     clientDialect = "messages"
	dialectResponses    clientDialect = "responses"
	dialectGemini       clientDialect = "gemini"
	dialectInteractions clientDialect = "interactions"
)

// upstreamProtocol is one of the five upstream wire dialects.
type upstreamProtocol string

const (
	upstreamMessages     upstreamProtocol = "messages"
	upstreamResponses    upstreamProtocol = "responses"
	upstreamGemini       upstreamProtocol = "gemini"
	upstreamInteractions upstreamProtocol = "interactions"
	upstreamChat         upstreamProtocol = "chat"
)

// toolCall is one tool invocation extracted from a client response.
type toolCall struct {
	ID   string
	Name string
	Args string
}

// turnResult is one assistant answer as the client dialect carried it.
type turnResult struct {
	text         string
	toolCalls    []toolCall
	rawAssistant []json.RawMessage // dialect pieces re-embedded on the next turn
	hasReasoning bool
}

// conversation is the client-side history of one exchange sequence.
type conversation struct {
	dialect clientDialect
	model   string
	history []json.RawMessage
}

func newConversation(dialect clientDialect, model string) *conversation {
	return &conversation{dialect: dialect, model: model}
}

// clone deep-copies the conversation so a request can be rendered without
// mutating the recorded history.
func (c *conversation) clone() *conversation {
	out := &conversation{dialect: c.dialect, model: c.model, history: make([]json.RawMessage, len(c.history))}
	copy(out.history, c.history)
	return out
}

// clientPath is the request path relative to the provider prefix.
func clientPath(dialect clientDialect, model string, stream bool) string {
	switch dialect {
	case dialectMessages:
		return "/v1/messages"
	case dialectResponses:
		return "/v1/responses"
	case dialectGemini:
		if stream {
			return "/v1beta/models/" + model + ":streamGenerateContent?alt=sse"
		}
		return "/v1beta/models/" + model + ":generateContent"
	case dialectInteractions:
		return "/v1beta/interactions"
	}
	return "/"
}

// requestOptions selects the optional parts of a client request.
type requestOptions struct {
	tools    bool
	stream   bool
	thinking bool
}

const weatherToolName = "get_weather"

func weatherToolSchema() json.RawMessage {
	return json.RawMessage(`{"type":"object","properties":{"location":{"type":"string","description":"City name"}},"required":["location"],"additionalProperties":false}`)
}

// renderRequest renders the current history plus the next user prompt into a
// client-dialect request body.
func (c *conversation) renderRequest(prompt string, opts requestOptions) []byte {
	full := c.clone()
	full.appendUser(prompt)

	var body map[string]any
	switch c.dialect {
	case dialectMessages:
		body = map[string]any{
			"model":      c.model,
			"max_tokens": 256,
			"messages":   rawSlice(full.history),
		}
		if opts.tools {
			body["tools"] = []any{map[string]any{
				"name":         weatherToolName,
				"description":  "Get the current weather for a location",
				"input_schema": weatherToolSchema(),
			}}
		}
		if opts.thinking {
			body["thinking"] = map[string]any{"type": "enabled", "budget_tokens": 1024}
		}
	case dialectResponses:
		body = map[string]any{
			"model":             c.model,
			"input":             rawSlice(full.history),
			"max_output_tokens": 256,
		}
		if opts.tools {
			body["tools"] = []any{map[string]any{
				"type":        "function",
				"name":        weatherToolName,
				"description": "Get the current weather for a location",
				"strict":      false,
				"parameters":  weatherToolSchema(),
			}}
		}
		if opts.thinking {
			body["reasoning"] = map[string]any{"effort": "medium"}
		}
	case dialectGemini:
		body = map[string]any{
			"contents":         rawSlice(full.history),
			"generationConfig": map[string]any{"maxOutputTokens": 256},
		}
		if opts.tools {
			schema := weatherToolSchema()
			if c.dialect == dialectGemini {
				// GenerateContent rejects additionalProperties.
				schema = json.RawMessage(`{"type":"object","properties":{"location":{"type":"string","description":"City name"}},"required":["location"]}`)
			}
			body["tools"] = []any{map[string]any{
				"functionDeclarations": []any{map[string]any{
					"name":        weatherToolName,
					"description": "Get the current weather for a location",
					"parameters":  schema,
				}},
			}}
		}
		if opts.thinking {
			body["generationConfig"] = map[string]any{"maxOutputTokens": 256, "thinkingConfig": map[string]any{"includeThoughts": true}}
		}
	case dialectInteractions:
		body = map[string]any{
			"model": c.model,
			"input": rawSlice(full.history),
			"generation_config": map[string]any{
				"max_output_tokens": 256,
			},
		}
		if opts.tools {
			body["tools"] = []any{map[string]any{
				"type":        "function",
				"name":        weatherToolName,
				"description": "Get the current weather for a location",
				"parameters":  weatherToolSchema(),
			}}
		}
	}
	if opts.stream {
		// Gemini signals streaming through the path operation, not a body field.
		if c.dialect != dialectGemini {
			body["stream"] = true
		}
	}
	out, err := json.Marshal(body)
	if err != nil {
		panic(err)
	}
	return out
}

func rawSlice(items []json.RawMessage) []any {
	out := make([]any, len(items))
	for i, item := range items {
		out[i] = item
	}
	return out
}

// appendUser records a plain user message.
func (c *conversation) appendUser(text string) {
	quoted, _ := json.Marshal(text)
	switch c.dialect {
	case dialectMessages:
		c.history = append(c.history, json.RawMessage(`{"role":"user","content":`+string(quoted)+`}`))
	case dialectResponses:
		c.history = append(c.history, json.RawMessage(`{"role":"user","content":[{"type":"input_text","text":`+string(quoted)+`}]}`))
	case dialectGemini:
		c.history = append(c.history, json.RawMessage(`{"role":"user","parts":[{"text":`+string(quoted)+`}]}`))
	case dialectInteractions:
		c.history = append(c.history, json.RawMessage(`{"type":"user_input","content":[{"type":"text","text":`+string(quoted)+`}]}`))
	}
}

// appendAssistant records the assistant answer.
func (c *conversation) appendAssistant(turn turnResult) {
	switch c.dialect {
	case dialectMessages:
		content, _ := json.Marshal(rawSlice(turn.rawAssistant))
		c.history = append(c.history, json.RawMessage(`{"role":"assistant","content":`+string(content)+`}`))
	case dialectResponses:
		c.history = append(c.history, turn.rawAssistant...)
	case dialectGemini:
		parts, _ := json.Marshal(rawSlice(turn.rawAssistant))
		c.history = append(c.history, json.RawMessage(`{"role":"model","parts":`+string(parts)+`}`))
	case dialectInteractions:
		c.history = append(c.history, turn.rawAssistant...)
	}
}

// appendToolResults records the tool results for the calls of the last turn.
func (c *conversation) appendToolResults(calls []toolCall, results []string) {
	switch c.dialect {
	case dialectMessages:
		blocks := make([]any, 0, len(calls))
		for i, call := range calls {
			blocks = append(blocks, map[string]any{"type": "tool_result", "tool_use_id": call.ID, "content": results[i]})
		}
		content, _ := json.Marshal(blocks)
		c.history = append(c.history, json.RawMessage(`{"role":"user","content":`+string(content)+`}`))
	case dialectResponses:
		for i, call := range calls {
			quoted, _ := json.Marshal(results[i])
			c.history = append(c.history, json.RawMessage(`{"type":"function_call_output","call_id":`+strconvQuote(call.ID)+`,"output":`+string(quoted)+`}`))
		}
	case dialectGemini:
		parts := make([]any, 0, len(calls))
		for i, call := range calls {
			parts = append(parts, map[string]any{"functionResponse": map[string]any{
				"name":     call.Name,
				"response": map[string]any{"result": results[i]},
			}})
		}
		encoded, _ := json.Marshal(parts)
		c.history = append(c.history, json.RawMessage(`{"role":"user","parts":`+string(encoded)+`}`))
	case dialectInteractions:
		for i, call := range calls {
			encoded, _ := json.Marshal(map[string]any{"result": results[i]})
			c.history = append(c.history, json.RawMessage(`{"type":"function_result","call_id":`+strconvQuote(call.ID)+`,"name":`+strconvQuote(call.Name)+`,"result":`+string(encoded)+`}`))
		}
	}
}

func strconvQuote(s string) string {
	quoted, _ := json.Marshal(s)
	return string(quoted)
}

// consume parses a client response (JSON body or SSE stream) into a turn.
func (c *conversation) consume(body []byte, contentType string, stream bool) (turnResult, error) {
	if stream || strings.Contains(contentType, "text/event-stream") {
		return c.consumeStream(body)
	}
	return c.consumeJSON(body)
}

func (c *conversation) consumeJSON(body []byte) (turnResult, error) {
	switch c.dialect {
	case dialectMessages:
		return consumeMessagesJSON(body)
	case dialectResponses:
		return consumeResponsesJSON(body)
	case dialectGemini:
		return consumeGeminiJSON(body)
	case dialectInteractions:
		return consumeInteractionsJSON(body)
	}
	return turnResult{}, fmt.Errorf("unknown dialect %q", c.dialect)
}

func (c *conversation) consumeStream(body []byte) (turnResult, error) {
	events := parseSSE(body)
	switch c.dialect {
	case dialectMessages:
		return consumeMessagesStream(events)
	case dialectResponses:
		return consumeResponsesStream(events)
	case dialectGemini:
		return consumeGeminiStream(events)
	case dialectInteractions:
		return consumeInteractionsStream(events)
	}
	return turnResult{}, fmt.Errorf("unknown dialect %q", c.dialect)
}

// sseEvent is one parsed server-sent event.
type sseEvent struct {
	Event string
	Data  string
}

// parseSSE splits an SSE body into events (multi-line data joined with \n).
func parseSSE(body []byte) []sseEvent {
	var events []sseEvent
	for _, block := range strings.Split(strings.ReplaceAll(string(body), "\r\n", "\n"), "\n\n") {
		block = strings.TrimSpace(block)
		if block == "" {
			continue
		}
		var event sseEvent
		var data []string
		for _, line := range strings.Split(block, "\n") {
			switch {
			case strings.HasPrefix(line, "event:"):
				event.Event = strings.TrimSpace(strings.TrimPrefix(line, "event:"))
			case strings.HasPrefix(line, "data:"):
				data = append(data, strings.TrimPrefix(strings.TrimPrefix(line, "data:"), " "))
			}
		}
		if len(data) == 0 && event.Event == "" {
			continue
		}
		event.Data = strings.Join(data, "\n")
		events = append(events, event)
	}
	return events
}

// decodeEventData unmarshals an event's data into v.
func decodeEventData(ev sseEvent, v any) error {
	if ev.Data == "" {
		return fmt.Errorf("event %q carries no data", ev.Event)
	}
	return json.Unmarshal([]byte(ev.Data), v)
}
