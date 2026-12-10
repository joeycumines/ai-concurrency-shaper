package integration

import (
	"encoding/json"
	"fmt"
	"sort"
	"strings"
)

// ---- Anthropic Messages ----

func consumeMessagesJSON(body []byte) (turnResult, error) {
	var resp struct {
		Content    []json.RawMessage `json:"content"`
		StopReason *string           `json:"stop_reason"`
	}
	if err := json.Unmarshal(body, &resp); err != nil {
		return turnResult{}, fmt.Errorf("decode Messages response: %w", err)
	}
	return messagesFromBlocks(resp.Content)
}

func messagesFromBlocks(blocks []json.RawMessage) (turnResult, error) {
	var out turnResult
	for _, raw := range blocks {
		var probe struct {
			Type  string          `json:"type"`
			Text  string          `json:"text"`
			ID    string          `json:"id"`
			Name  string          `json:"name"`
			Input json.RawMessage `json:"input"`
		}
		if err := json.Unmarshal(raw, &probe); err != nil {
			return turnResult{}, fmt.Errorf("decode Messages block: %w", err)
		}
		switch probe.Type {
		case "text":
			out.text += probe.Text
		case "thinking", "redacted_thinking":
			out.hasReasoning = true
		case "tool_use":
			out.toolCalls = append(out.toolCalls, toolCall{ID: probe.ID, Name: probe.Name, Args: string(probe.Input)})
		}
		out.rawAssistant = append(out.rawAssistant, raw)
	}
	return out, nil
}

type messagesStreamBlock struct {
	typ       string
	text      strings.Builder
	thinking  strings.Builder
	signature string
	data      string
	id        string
	name      string
	input     strings.Builder
}

func consumeMessagesStream(events []sseEvent) (turnResult, error) {
	blocks := make(map[int]*messagesStreamBlock)
	for _, ev := range events {
		switch ev.Event {
		case "content_block_start":
			var payload struct {
				Index        int `json:"index"`
				ContentBlock struct {
					Type  string          `json:"type"`
					Text  string          `json:"text"`
					ID    string          `json:"id"`
					Name  string          `json:"name"`
					Data  string          `json:"data"`
					Input json.RawMessage `json:"input"`
				} `json:"content_block"`
			}
			if err := decodeEventData(ev, &payload); err != nil {
				return turnResult{}, err
			}
			block := &messagesStreamBlock{typ: payload.ContentBlock.Type, id: payload.ContentBlock.ID, name: payload.ContentBlock.Name, data: payload.ContentBlock.Data}
			block.text.WriteString(payload.ContentBlock.Text)
			if len(payload.ContentBlock.Input) > 0 && string(payload.ContentBlock.Input) != "{}" {
				block.input.Write(payload.ContentBlock.Input)
			}
			blocks[payload.Index] = block
		case "content_block_delta":
			var payload struct {
				Index int `json:"index"`
				Delta struct {
					Type        string `json:"type"`
					Text        string `json:"text"`
					Thinking    string `json:"thinking"`
					Signature   string `json:"signature"`
					PartialJSON string `json:"partial_json"`
				} `json:"delta"`
			}
			if err := decodeEventData(ev, &payload); err != nil {
				return turnResult{}, err
			}
			block := blocks[payload.Index]
			if block == nil {
				continue
			}
			switch payload.Delta.Type {
			case "text_delta":
				block.text.WriteString(payload.Delta.Text)
			case "thinking_delta":
				block.thinking.WriteString(payload.Delta.Thinking)
			case "signature_delta":
				block.signature = payload.Delta.Signature
			case "input_json_delta":
				block.input.WriteString(payload.Delta.PartialJSON)
			}
		case "error":
			var payload struct {
				Error struct {
					Type    string `json:"type"`
					Message string `json:"message"`
				} `json:"error"`
			}
			_ = decodeEventData(ev, &payload)
			return turnResult{}, fmt.Errorf("Messages stream error: %s: %s", payload.Error.Type, payload.Error.Message)
		}
	}
	indices := make([]int, 0, len(blocks))
	for index := range blocks {
		indices = append(indices, index)
	}
	sort.Ints(indices)
	var raws []json.RawMessage
	for _, index := range indices {
		block := blocks[index]
		switch block.typ {
		case "thinking":
			raws = append(raws, mustRaw(map[string]any{"type": "thinking", "thinking": block.thinking.String(), "signature": block.signature}))
		case "text":
			raws = append(raws, mustRaw(map[string]any{"type": "text", "text": block.text.String()}))
		case "tool_use":
			input := block.input.String()
			if input == "" {
				input = "{}"
			}
			raws = append(raws, json.RawMessage(`{"type":"tool_use","id":`+strconvQuote(block.id)+`,"name":`+strconvQuote(block.name)+`,"input":`+input+`}`))
		case "redacted_thinking":
			raws = append(raws, mustRaw(map[string]any{"type": "redacted_thinking", "data": block.data}))
		}
	}
	return messagesFromBlocks(raws)
}

// ---- OpenAI Responses ----

func consumeResponsesJSON(body []byte) (turnResult, error) {
	var resp struct {
		Output []json.RawMessage `json:"output"`
		Error  *struct {
			Message string `json:"message"`
		} `json:"error"`
	}
	if err := json.Unmarshal(body, &resp); err != nil {
		return turnResult{}, fmt.Errorf("decode Responses response: %w", err)
	}
	if resp.Error != nil && resp.Error.Message != "" {
		return turnResult{}, fmt.Errorf("Responses error: %s", resp.Error.Message)
	}
	return responsesFromItems(resp.Output)
}

func responsesFromItems(items []json.RawMessage) (turnResult, error) {
	var out turnResult
	for _, raw := range items {
		var probe struct {
			Type    string `json:"type"`
			Content []struct {
				Type string `json:"type"`
				Text string `json:"text"`
			} `json:"content"`
			CallID    string `json:"call_id"`
			Name      string `json:"name"`
			Arguments string `json:"arguments"`
		}
		if err := json.Unmarshal(raw, &probe); err != nil {
			return turnResult{}, fmt.Errorf("decode Responses item: %w", err)
		}
		switch probe.Type {
		case "message":
			for _, part := range probe.Content {
				if part.Type == "output_text" {
					out.text += part.Text
				}
			}
		case "reasoning":
			out.hasReasoning = true
		case "function_call":
			out.toolCalls = append(out.toolCalls, toolCall{ID: probe.CallID, Name: probe.Name, Args: probe.Arguments})
		}
		out.rawAssistant = append(out.rawAssistant, raw)
	}
	return out, nil
}

func consumeResponsesStream(events []sseEvent) (turnResult, error) {
	var items []json.RawMessage
	var completed []json.RawMessage
	for _, ev := range events {
		switch ev.Event {
		case "response.output_item.done":
			var payload struct {
				Item json.RawMessage `json:"item"`
			}
			if err := decodeEventData(ev, &payload); err != nil {
				return turnResult{}, err
			}
			items = append(items, payload.Item)
		case "response.completed":
			var payload struct {
				Response struct {
					Output []json.RawMessage `json:"output"`
				} `json:"response"`
			}
			_ = decodeEventData(ev, &payload)
			completed = payload.Response.Output
		case "error", "response.failed":
			return turnResult{}, fmt.Errorf("Responses stream error: %s", ev.Data)
		}
	}
	if len(items) == 0 {
		items = completed
	}
	return responsesFromItems(items)
}

// ---- Gemini GenerateContent ----

func consumeGeminiJSON(body []byte) (turnResult, error) {
	var resp struct {
		Candidates []struct {
			Content struct {
				Parts []json.RawMessage `json:"parts"`
			} `json:"content"`
		} `json:"candidates"`
		Error *struct {
			Message string `json:"message"`
		} `json:"error"`
	}
	if err := json.Unmarshal(body, &resp); err != nil {
		return turnResult{}, fmt.Errorf("decode Gemini response: %w", err)
	}
	if resp.Error != nil && resp.Error.Message != "" {
		return turnResult{}, fmt.Errorf("Gemini error: %s", resp.Error.Message)
	}
	if len(resp.Candidates) == 0 {
		return turnResult{}, nil
	}
	return geminiFromParts(resp.Candidates[0].Content.Parts)
}

func geminiFromParts(parts []json.RawMessage) (turnResult, error) {
	var out turnResult
	for _, raw := range parts {
		var probe struct {
			Text             *string         `json:"text"`
			Thought          *bool           `json:"thought"`
			FunctionCall     json.RawMessage `json:"functionCall"`
			ThoughtSignature *string         `json:"thoughtSignature"`
		}
		if err := json.Unmarshal(raw, &probe); err != nil {
			return turnResult{}, fmt.Errorf("decode Gemini part: %w", err)
		}
		if probe.FunctionCall != nil {
			var call struct {
				Name string          `json:"name"`
				Args json.RawMessage `json:"args"`
			}
			_ = json.Unmarshal(probe.FunctionCall, &call)
			out.toolCalls = append(out.toolCalls, toolCall{Name: call.Name, Args: string(call.Args)})
		} else if probe.Text != nil {
			if probe.Thought != nil && *probe.Thought {
				out.hasReasoning = true
			} else {
				out.text += *probe.Text
			}
		}
		if probe.ThoughtSignature != nil && *probe.ThoughtSignature != "" {
			out.hasReasoning = true
		}
		out.rawAssistant = append(out.rawAssistant, raw)
	}
	return out, nil
}

func consumeGeminiStream(events []sseEvent) (turnResult, error) {
	var text strings.Builder
	var thought strings.Builder
	var signature string
	var calls []json.RawMessage
	for _, ev := range events {
		if ev.Data == "" || ev.Data == "[DONE]" {
			continue
		}
		var chunk struct {
			Candidates []struct {
				Content struct {
					Parts []json.RawMessage `json:"parts"`
				} `json:"content"`
			} `json:"candidates"`
			Error *struct {
				Message string `json:"message"`
			} `json:"error"`
		}
		if err := json.Unmarshal([]byte(ev.Data), &chunk); err != nil {
			return turnResult{}, fmt.Errorf("decode Gemini stream chunk: %w", err)
		}
		if chunk.Error != nil && chunk.Error.Message != "" {
			return turnResult{}, fmt.Errorf("Gemini stream error: %s", chunk.Error.Message)
		}
		for _, candidate := range chunk.Candidates {
			for _, raw := range candidate.Content.Parts {
				var probe struct {
					Text             *string         `json:"text"`
					Thought          *bool           `json:"thought"`
					FunctionCall     json.RawMessage `json:"functionCall"`
					ThoughtSignature *string         `json:"thoughtSignature"`
				}
				if err := json.Unmarshal(raw, &probe); err != nil {
					return turnResult{}, err
				}
				switch {
				case probe.FunctionCall != nil:
					calls = append(calls, raw)
				case probe.Text != nil && probe.Thought != nil && *probe.Thought:
					thought.WriteString(*probe.Text)
				case probe.Text != nil:
					text.WriteString(*probe.Text)
				}
				if probe.ThoughtSignature != nil && *probe.ThoughtSignature != "" {
					signature = *probe.ThoughtSignature
				}
			}
		}
	}
	var parts []json.RawMessage
	if thought.Len() > 0 {
		parts = append(parts, mustRaw(map[string]any{"text": thought.String(), "thought": true}))
	}
	parts = append(parts, calls...)
	if text.Len() > 0 || signature != "" {
		part := map[string]any{"text": text.String()}
		if signature != "" {
			part["thoughtSignature"] = signature
		}
		parts = append(parts, mustRaw(part))
	}
	return geminiFromParts(parts)
}

// ---- Gemini Interactions ----

func consumeInteractionsJSON(body []byte) (turnResult, error) {
	var resp struct {
		Steps  []json.RawMessage `json:"steps"`
		Status string            `json:"status"`
		Errors []struct {
			Message string `json:"message"`
		} `json:"errors"`
		Error *struct {
			Message string `json:"message"`
		} `json:"error"`
	}
	if err := json.Unmarshal(body, &resp); err != nil {
		return turnResult{}, fmt.Errorf("decode Interactions response: %w", err)
	}
	if resp.Error != nil && resp.Error.Message != "" {
		return turnResult{}, fmt.Errorf("Interactions error: %s", resp.Error.Message)
	}
	for _, stepErr := range resp.Errors {
		if stepErr.Message != "" {
			return turnResult{}, fmt.Errorf("Interactions error: %s", stepErr.Message)
		}
	}
	return interactionsFromSteps(resp.Steps)
}

func interactionsFromSteps(steps []json.RawMessage) (turnResult, error) {
	var out turnResult
	for _, raw := range steps {
		var probe struct {
			Type      string          `json:"type"`
			Signature string          `json:"signature"`
			ID        string          `json:"id"`
			Name      string          `json:"name"`
			Arguments json.RawMessage `json:"arguments"`
			Content   []struct {
				Type string  `json:"type"`
				Text *string `json:"text"`
			} `json:"content"`
		}
		if err := json.Unmarshal(raw, &probe); err != nil {
			return turnResult{}, fmt.Errorf("decode Interactions step: %w", err)
		}
		switch probe.Type {
		case "thought":
			out.hasReasoning = true
		case "model_output":
			for _, content := range probe.Content {
				if content.Text != nil {
					out.text += *content.Text
				}
			}
		case "function_call":
			out.toolCalls = append(out.toolCalls, toolCall{ID: probe.ID, Name: probe.Name, Args: string(probe.Arguments)})
		}
		if probe.Signature != "" {
			out.hasReasoning = true
		}
		out.rawAssistant = append(out.rawAssistant, raw)
	}
	return out, nil
}

func consumeInteractionsStream(events []sseEvent) (turnResult, error) {
	type streamStep struct {
		start     json.RawMessage
		typ       string
		text      strings.Builder
		signature string
	}
	steps := make(map[int]*streamStep)
	for _, ev := range events {
		if ev.Data == "" || ev.Data == "[DONE]" {
			continue
		}
		var payload struct {
			EventType string          `json:"event_type"`
			Index     *int            `json:"index"`
			Step      json.RawMessage `json:"step"`
			Delta     struct {
				Type      string  `json:"type"`
				Text      *string `json:"text"`
				Signature *string `json:"signature"`
			} `json:"delta"`
			Error *struct {
				Message string `json:"message"`
			} `json:"error"`
		}
		if err := json.Unmarshal([]byte(ev.Data), &payload); err != nil {
			return turnResult{}, fmt.Errorf("decode Interactions stream event: %w", err)
		}
		switch payload.EventType {
		case "step.start":
			if payload.Index == nil {
				continue
			}
			var probe struct {
				Type string `json:"type"`
			}
			_ = json.Unmarshal(payload.Step, &probe)
			steps[*payload.Index] = &streamStep{start: payload.Step, typ: probe.Type}
		case "step.delta":
			if payload.Index == nil {
				continue
			}
			step := steps[*payload.Index]
			if step == nil {
				continue
			}
			if payload.Delta.Text != nil {
				step.text.WriteString(*payload.Delta.Text)
			}
			if payload.Delta.Signature != nil {
				step.signature = *payload.Delta.Signature
			}
		case "error":
			message := ""
			if payload.Error != nil {
				message = payload.Error.Message
			}
			return turnResult{}, fmt.Errorf("Interactions stream error: %s", message)
		}
	}
	indices := make([]int, 0, len(steps))
	for index := range steps {
		indices = append(indices, index)
	}
	sort.Ints(indices)
	var raws []json.RawMessage
	for _, index := range indices {
		step := steps[index]
		switch step.typ {
		case "model_output":
			text, _ := json.Marshal(step.text.String())
			raws = append(raws, json.RawMessage(`{"type":"model_output","content":[{"type":"text","text":`+string(text)+`}]}`))
		case "thought":
			summary, _ := json.Marshal(step.text.String())
			raw := `{"type":"thought","summary":[{"type":"text","text":` + string(summary) + `}]`
			if step.signature != "" {
				raw += `,"signature":` + strconvQuote(step.signature)
			}
			raws = append(raws, json.RawMessage(raw+`}`))
		default:
			raws = append(raws, step.start)
		}
	}
	return interactionsFromSteps(raws)
}

func mustRaw(v any) json.RawMessage {
	raw, err := json.Marshal(v)
	if err != nil {
		panic(err)
	}
	return raw
}
