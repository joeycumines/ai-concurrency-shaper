package main

import (
	"encoding/json"
	"fmt"
	"net/http"
	"strings"
)

// OpenAI Chat Completions upstream, covering every reasoning dialect a
// serving engine or gateway exposes: DeepSeek/Kimi reasoning_content, vLLM
// reasoning, llama-server think-tag quirks, Gemini's OpenAI compatibility
// layer, OpenRouter reasoning_details, and strict OpenAI/Groq.

type chatFunction struct {
	Name      string `json:"name"`
	Arguments string `json:"arguments"`
}

type chatGoogle struct {
	ThoughtSignature string `json:"thought_signature,omitempty"`
}

type chatExtraContent struct {
	Google *chatGoogle `json:"google,omitempty"`
}

type chatToolCall struct {
	Index        *int              `json:"index,omitempty"`
	ID           string            `json:"id,omitempty"`
	Type         string            `json:"type,omitempty"`
	Function     chatFunction      `json:"function"`
	ExtraContent *chatExtraContent `json:"extra_content,omitempty"`
}

type chatMessage struct {
	Role             string            `json:"role"`
	Content          *string           `json:"content"`
	ReasoningContent *string           `json:"reasoning_content,omitempty"`
	Reasoning        *string           `json:"reasoning,omitempty"`
	ReasoningDetails json.RawMessage   `json:"reasoning_details,omitempty"`
	ToolCalls        *[]chatToolCall   `json:"tool_calls,omitempty"`
	ExtraContent     *chatExtraContent `json:"extra_content,omitempty"`
}

type chatChoice struct {
	Index        int          `json:"index"`
	Message      *chatMessage `json:"message,omitempty"`
	Delta        *chatMessage `json:"delta,omitempty"`
	FinishReason *string      `json:"finish_reason"`
}

type chatCompletionDetails struct {
	ReasoningTokens int64 `json:"reasoning_tokens"`
}

type chatUsage struct {
	PromptTokens            int64                  `json:"prompt_tokens"`
	CompletionTokens        int64                  `json:"completion_tokens"`
	TotalTokens             int64                  `json:"total_tokens"`
	CompletionTokensDetails *chatCompletionDetails `json:"completion_tokens_details,omitempty"`
}

type chatTimings struct {
	PromptN         int64   `json:"prompt_n"`
	PromptMS        float64 `json:"prompt_ms"`
	PredictedN      int64   `json:"predicted_n"`
	PredictedMS     float64 `json:"predicted_ms"`
	PredictedPerSec float64 `json:"predicted_per_second"`
}

type chatCompletion struct {
	ID      string       `json:"id"`
	Object  string       `json:"object"`
	Created int64        `json:"created"`
	Model   string       `json:"model"`
	Choices []chatChoice `json:"choices"`
	Usage   *chatUsage   `json:"usage,omitempty"`
	Timings *chatTimings `json:"timings,omitempty"`
}

type chatChunk struct {
	ID      string       `json:"id"`
	Object  string       `json:"object"`
	Created int64        `json:"created"`
	Model   string       `json:"model"`
	Choices []chatChoice `json:"choices"`
	Usage   *chatUsage   `json:"usage,omitempty"`
	Timings *chatTimings `json:"timings,omitempty"`
}

type chatErrorEnvelope struct {
	Error chatErrorBody `json:"error"`
}

type chatErrorBody struct {
	Message string  `json:"message"`
	Type    string  `json:"type"`
	Param   *string `json:"param"`
	Code    *string `json:"code"`
}

func chatError(message, typ string, param *string, code *string) chatErrorEnvelope {
	return chatErrorEnvelope{Error: chatErrorBody{Message: message, Type: typ, Param: param, Code: code}}
}

// ---- request side ----

type chatRequest struct {
	Model         string            `json:"model"`
	Messages      []json.RawMessage `json:"messages"`
	Tools         []chatRequestTool `json:"tools"`
	Stream        *bool             `json:"stream"`
	StreamOptions *struct {
		IncludeUsage bool `json:"include_usage"`
	} `json:"stream_options"`
}

type chatRequestTool struct {
	Type     string `json:"type"`
	Function struct {
		Name       string          `json:"name"`
		Parameters json.RawMessage `json:"parameters"`
	} `json:"function"`
}

type chatInboundMessage struct {
	Role             string            `json:"role"`
	Content          json.RawMessage   `json:"content"`
	ReasoningContent *string           `json:"reasoning_content"`
	Reasoning        *string           `json:"reasoning"`
	ReasoningDetails json.RawMessage   `json:"reasoning_details"`
	ToolCalls        []chatToolCall    `json:"tool_calls"`
	ExtraContent     *chatExtraContent `json:"extra_content"`
}

type chatReasoningDetail struct {
	Type      string  `json:"type"`
	Index     *int    `json:"index"`
	ID        *string `json:"id"`
	Format    *string `json:"format"`
	Text      *string `json:"text"`
	Summary   *string `json:"summary"`
	Data      *string `json:"data"`
	Signature *string `json:"signature"`
}

// chatBehavior is one profile's strictness/emission configuration.
type chatBehavior struct {
	kind string // deepseek | vllm | llamacpp | geminiCompat | openrouter | strict
}

func handleChatDeepseekKimiStrict(ex *exchange) { handleChat(ex, chatBehavior{kind: "deepseek"}) }
func handleChatVLLMModern(ex *exchange)         { handleChat(ex, chatBehavior{kind: "vllm"}) }
func handleChatLlamaCPPQuirks(ex *exchange)     { handleChat(ex, chatBehavior{kind: "llamacpp"}) }
func handleChatGeminiOpenAICompat(ex *exchange) { handleChat(ex, chatBehavior{kind: "geminiCompat"}) }
func handleChatOpenRouterDetails(ex *exchange)  { handleChat(ex, chatBehavior{kind: "openrouter"}) }
func handleChatStrictOpenAIGroq(ex *exchange)   { handleChat(ex, chatBehavior{kind: "strict"}) }

func handleChat(ex *exchange, b chatBehavior) {
	var req chatRequest
	if err := json.Unmarshal(ex.body, &req); err != nil {
		ex.reject(http.StatusBadRequest, "malformed request JSON", chatError("malformed request JSON: "+err.Error(), "invalid_request_error", nil, nil))
		return
	}

	if req.Model == "" || req.Messages == nil {
		missing := "model"
		if req.Messages == nil {
			missing = "messages"
		}
		ex.reject(http.StatusBadRequest, "missing required field "+missing, chatError(missing+": field required", "invalid_request_error", new(missing), nil))
		return
	}

	// Decode every inbound message independently.
	messages := make([]chatInboundMessage, len(req.Messages))
	for i, raw := range req.Messages {
		if err := json.Unmarshal(raw, &messages[i]); err != nil {
			ex.reject(http.StatusBadRequest, "malformed message", chatError("malformed message", "invalid_request_error", nil, nil))
			return
		}
	}

	for i, message := range messages {
		switch b.kind {
		case "strict":
			for _, field := range []struct {
				name    string
				present bool
			}{
				{"reasoning_content", message.ReasoningContent != nil},
				{"reasoning", message.Reasoning != nil},
				{"reasoning_details", len(trimJSONSpace(message.ReasoningDetails)) > 0},
				{"extra_content", message.ExtraContent != nil},
			} {
				if field.present {
					param := fmt.Sprintf("messages.%d.%s", i, field.name)
					ex.reject(http.StatusBadRequest, "unrecognized reasoning field", chatError(
						"Unrecognized request argument supplied: "+field.name,
						"invalid_request_error", &param, new("unrecognized_field")))
					return
				}
			}
			for _, call := range message.ToolCalls {
				if call.ExtraContent != nil {
					param := fmt.Sprintf("messages.%d.tool_calls", i)
					ex.reject(http.StatusBadRequest, "unrecognized tool call extension", chatError(
						"Unrecognized request argument supplied: extra_content",
						"invalid_request_error", &param, new("unrecognized_field")))
					return
				}
			}
		case "deepseek":
			// A thinking-mode upstream requires the reasoning it issued back on
			// the next turn; a scripted turn that issued none has nothing to
			// return, so the requirement applies only once reasoning existed.
			if message.Role == "assistant" && len(message.ToolCalls) > 0 && ex.profile.hasIssuedReasoning() {
				if message.ReasoningContent == nil || *message.ReasoningContent == "" {
					ex.reject(http.StatusBadRequest, "missing reasoning_content on a tool-call turn", chatError(
						"The reasoning_content in the thinking mode must be passed back to the API.",
						"invalid_request_error", nil, new("invalid_request_error")))
					return
				}
				if !ex.profile.reasoningIssued(*message.ReasoningContent) {
					ex.reject(http.StatusBadRequest, "reasoning_content was not issued for this turn", chatError(
						"The reasoning_content in the thinking mode must be passed back to the API.",
						"invalid_request_error", nil, new("invalid_request_error")))
					return
				}
			}
		case "geminiCompat":
			if len(trimJSONSpace(message.ReasoningDetails)) > 0 {
				ex.reject(http.StatusBadRequest, "reasoning_details not supported", map[string]any{
					"error": map[string]any{
						"code":    400,
						"message": "Invalid JSON payload received. Unknown name \"reasoning_details\"",
						"status":  "INVALID_ARGUMENT",
					},
				})
				return
			}
			signed := false
			for i, call := range message.ToolCalls {
				if call.ExtraContent != nil && call.ExtraContent.Google != nil && call.ExtraContent.Google.ThoughtSignature != "" {
					if i == 0 {
						signed = true
					}
				}
			}
			if message.ExtraContent != nil && message.ExtraContent.Google != nil && message.ExtraContent.Google.ThoughtSignature != "" {
				contentText := messageContentText(message.Content)
				if !ex.sim.verifySignature(ex.profile, message.ExtraContent.Google.ThoughtSignature, binding([]byte("message"), []byte(contentText))) {
					ex.reject(http.StatusBadRequest, "invalid message thought_signature", map[string]any{
						"error": map[string]any{"code": 400, "message": "Corrupted thought signature.", "status": "INVALID_ARGUMENT"},
					})
					return
				}
			}
			if message.Role == "assistant" && len(message.ToolCalls) > 0 && !signed {
				ex.reject(http.StatusBadRequest, "tool call missing thought_signature", map[string]any{
					"error": map[string]any{
						"code":    400,
						"message": "Function call is missing a thought_signature in functionCall parts. This is required for tools to work correctly.",
						"status":  "INVALID_ARGUMENT",
					},
				})
				return
			}
			for _, call := range message.ToolCalls {
				if call.ExtraContent == nil || call.ExtraContent.Google == nil || call.ExtraContent.Google.ThoughtSignature == "" {
					continue
				}
				args := mustDecodeAny([]byte(call.Function.Arguments))
				bind := binding([]byte(call.Function.Name), canonicalJSON(args))
				if !ex.sim.verifySignature(ex.profile, call.ExtraContent.Google.ThoughtSignature, bind) {
					ex.reject(http.StatusBadRequest, "invalid thought_signature", map[string]any{
						"error": map[string]any{"code": 400, "message": "Corrupted thought signature.", "status": "INVALID_ARGUMENT"},
					})
					return
				}
			}
		case "openrouter":
			for _, message := range messages {
				if len(trimJSONSpace(message.ReasoningDetails)) == 0 {
					continue
				}
				var details []chatReasoningDetail
				if err := json.Unmarshal(message.ReasoningDetails, &details); err != nil {
					ex.reject(http.StatusBadRequest, "malformed reasoning_details", chatError("reasoning_details must be an array", "invalid_request_error", nil, nil))
					return
				}
				seen := make(map[string]bool)
				for _, detail := range details {
					index := 0
					if detail.Index != nil {
						index = *detail.Index
					}
					id := ""
					if detail.ID != nil {
						id = *detail.ID
					}
					key := fmt.Sprintf("%d|%s|%s", index, detail.Type, id)
					if seen[key] {
						ex.reject(http.StatusBadRequest, "unmerged reasoning_details", chatError("reasoning_details must not contain duplicate index", "invalid_request_error", nil, nil))
						return
					}
					seen[key] = true
					if detail.Type == "reasoning.text" && detail.Signature != nil && detail.Text != nil {
						if !ex.sim.verifySignature(ex.profile, *detail.Signature, binding([]byte("reasoning-text"), []byte(*detail.Text))) {
							ex.reject(http.StatusBadRequest, "invalid reasoning text signature", chatError("Invalid reasoning details: signature mismatch", "invalid_request_error", nil, nil))
							return
						}
					}
					if detail.Type == "reasoning.encrypted" && detail.Data != nil {
						if !ex.sim.verifySignature(ex.profile, *detail.Data, binding([]byte("openrouter-encrypted"), []byte(id))) {
							ex.reject(http.StatusBadRequest, "foreign encrypted reasoning", chatError("Invalid encrypted reasoning: content was produced by a different provider", "invalid_request_error", nil, nil))
							return
						}
					}
				}
			}
		}
	}

	// llama-server refuses a request with no user message.
	if b.kind == "llamacpp" {
		hasUser := false
		for _, message := range messages {
			if message.Role == "user" {
				hasUser = true
				break
			}
		}
		if !hasUser {
			ex.reject(http.StatusInternalServerError, "no user message", map[string]any{
				"error": map[string]any{"code": 500, "message": "Jinja Exception: No user query found in messages.", "type": "server_error"},
			})
			return
		}
	}

	ex.accept()
	ex.chatRespond(&req, b)
}

// chatReasoningText is the reasoning the profile emits for this turn.
func (ex *exchange) chatReasoningText() string {
	if ex.turn.Thinking != nil {
		return ex.turn.Thinking.Text
	}
	return ""
}

func (ex *exchange) chatRespond(req *chatRequest, b chatBehavior) {
	stream := req.Stream != nil && *req.Stream
	switch ex.turn.Stream {
	case "force":
		stream = true
	case "forbid":
		stream = false
	}
	if ex.turn.isError() {
		status := ex.turn.statusOr(http.StatusTooManyRequests)
		body := ex.turn.ErrorBody
		if body == "" {
			body = `{"error":{"message":"Rate limit reached","type":"rate_limit_error","param":null,"code":"rate_limit_exceeded"}}`
		}
		ex.profile.finishRequest(ex.index, "scripted upstream error")
		ex.w.Header().Set("Content-Type", "application/json")
		ex.w.WriteHeader(status)
		_, _ = ex.w.Write([]byte(body))
		ex.profile.markCompleted(ex.index)
		return
	}

	reasoning := ex.chatReasoningText()
	text := ex.turn.Text
	if text == "" && ex.turn.Respond != "tool_call" {
		text = "The simulator answered the request."
	}

	var toolCalls []chatToolCall
	if ex.turn.Respond == "tool_call" && ex.turn.ToolSelect != nil {
		offered := make([]toolSpec, 0, len(req.Tools))
		for _, tool := range req.Tools {
			if tool.Type == "function" {
				offered = append(offered, toolSpec{Name: tool.Function.Name, Parameters: tool.Function.Parameters})
			}
		}
		name, args, err := selectTool(ex.turn.ToolSelect, offered)
		if err != nil {
			ex.reject(http.StatusInternalServerError, "scripted tool call failed", map[string]any{
				"error":   "scripted tool call failed: " + err.Error(),
				"offered": toolNames(offered),
			})
			return
		}
		argsJSON, _ := json.Marshal(args)
		call := chatToolCall{
			ID:       ex.callID("call", name),
			Type:     "function",
			Function: chatFunction{Name: name, Arguments: string(argsJSON)},
		}
		if b.kind == "geminiCompat" {
			sig := ex.sim.issueSignature(ex.profile, binding([]byte(name), canonicalJSON(args)))
			call.ExtraContent = &chatExtraContent{Google: &chatGoogle{ThoughtSignature: sig}}
		}
		toolCalls = append(toolCalls, call)
	}

	usage := &chatUsage{
		PromptTokens:     int64(10 + len(ex.body)/64),
		CompletionTokens: int64(5 + len(text)/4),
	}
	usage.TotalTokens = usage.PromptTokens + usage.CompletionTokens
	if b.kind != "strict" {
		usage.CompletionTokensDetails = &chatCompletionDetails{ReasoningTokens: int64(len(reasoning) / 4)}
	} else {
		usage.CompletionTokensDetails = &chatCompletionDetails{ReasoningTokens: 7}
	}

	finish := "stop"
	if len(toolCalls) > 0 {
		finish = "tool_calls"
	}
	if ex.turn.FinishReason != "" {
		finish = ex.turn.FinishReason
	}

	reasoningFieldContent := func() *string { return stringOrNil(reasoning) }

	message := chatMessage{Role: "assistant", Content: &text}
	switch b.kind {
	case "deepseek":
		message.ReasoningContent = reasoningFieldContent()
	case "vllm":
		message.Reasoning = reasoningFieldContent()
	case "llamacpp":
		switch ex.turn.LlamaReasoningFormat {
		case "deepseek-legacy":
			message.ReasoningContent = reasoningFieldContent()
			if reasoning != "" {
				message.Content = new(" thinking" + reasoning + "</think>" + text)
			}
		case "none":
			if reasoning != "" {
				message.Content = new(" thinking" + reasoning + "</think>" + text)
			}
		default: // deepseek
			message.ReasoningContent = reasoningFieldContent()
		}
	case "openrouter":
		message.Reasoning = reasoningFieldContent()
		message.ReasoningDetails = ex.openRouterDetails(reasoning)
	case "geminiCompat":
		if reasoning != "" {
			message.ExtraContent = &chatExtraContent{Google: &chatGoogle{ThoughtSignature: ex.sim.issueSignature(ex.profile, binding([]byte("message"), []byte(text)))}}
		}
	}
	message.ToolCalls = &toolCalls
	if ex.turn.EmptyToolCalls {
		empty := []chatToolCall{}
		message.ToolCalls = &empty
		message.Content = new("")
	}
	if reasoning != "" && (b.kind == "deepseek" || b.kind == "vllm" || b.kind == "llamacpp") {
		ex.profile.recordReasoningIssued(reasoning)
	}

	var timings *chatTimings
	if b.kind == "llamacpp" {
		timings = &chatTimings{PromptN: usage.PromptTokens, PromptMS: 12.5, PredictedN: usage.CompletionTokens, PredictedMS: 8.25, PredictedPerSec: 42}
	}

	if !stream {
		resp := chatCompletion{
			ID:      ex.simID("chatcmpl"),
			Object:  "chat.completion",
			Created: 1710000000,
			Model:   req.Model,
			Choices: []chatChoice{{Index: 0, Message: &message, FinishReason: &finish}},
			Usage:   usage,
			Timings: timings,
		}
		if len(toolCalls) == 0 && reasoning == "" && ex.turn.FinishReason == "" {
			if raw, ok := renderFixture(ex.profile.name, "text.json", map[string]string{
				"ID":                fixtureString(resp.ID),
				"MODEL":             fixtureString(req.Model),
				"TEXT":              fixtureString(text),
				"PROMPT_TOKENS":     itoa(usage.PromptTokens),
				"COMPLETION_TOKENS": itoa(usage.CompletionTokens),
				"TOTAL_TOKENS":      itoa(usage.TotalTokens),
				"REASONING_TOKENS":  itoa(usage.CompletionTokensDetails.ReasoningTokens),
			}); ok {
				ex.writeJSONRaw(http.StatusOK, raw)
				return
			}
		}
		ex.writeJSON(http.StatusOK, resp)
		return
	}

	ex.startSSE()
	emit := func(chunk chatChunk) {
		data, err := json.Marshal(chunk)
		if err != nil {
			return
		}
		ex.sse("", string(data))
	}
	base := chatChunk{ID: ex.simID("chatcmpl"), Object: "chat.completion.chunk", Created: 1710000000, Model: req.Model}

	// Reasoning delta first.
	switch b.kind {
	case "deepseek":
		if reasoning != "" {
			chunk := base
			chunk.Choices = []chatChoice{{Index: 0, Delta: &chatMessage{Role: "assistant", ReasoningContent: &reasoning}}}
			emit(chunk)
		}
	case "vllm", "llamacpp":
		if reasoning != "" {
			field := &reasoning
			delta := chatMessage{Role: "assistant"}
			if b.kind == "vllm" {
				delta.Reasoning = field
			} else {
				delta.ReasoningContent = field
			}
			chunk := base
			chunk.Choices = []chatChoice{{Index: 0, Delta: &delta}}
			emit(chunk)
		}
	case "openrouter":
		for _, fragment := range ex.openRouterFragments(reasoning) {
			chunk := base
			chunk.Choices = []chatChoice{{Index: 0, Delta: &chatMessage{Role: "assistant", Reasoning: &reasoning, ReasoningDetails: fragment}}}
			emit(chunk)
			if ex.stopped {
				return
			}
		}
	case "geminiCompat":
		if reasoning != "" {
			chunk := base
			chunk.Choices = []chatChoice{{Index: 0, Delta: &chatMessage{Role: "assistant", ExtraContent: &chatExtraContent{Google: &chatGoogle{ThoughtSignature: ex.sim.issueSignature(ex.profile, binding([]byte("message"), []byte(text)))}}}}}
			emit(chunk)
		}
	}

	// Tool calls or text.
	if len(toolCalls) > 0 {
		for i, call := range toolCalls {
			streamed := call
			if b.kind != "geminiCompat" {
				streamed.Index = &i
			}
			chunk := base
			chunk.Choices = []chatChoice{{Index: 0, Delta: &chatMessage{Role: "assistant", ToolCalls: &[]chatToolCall{streamed}}}}
			emit(chunk)
		}
	} else {
		for _, part := range splitText(text, 2) {
			chunk := base
			chunk.Choices = []chatChoice{{Index: 0, Delta: &chatMessage{Role: "assistant", Content: &part}}}
			emit(chunk)
			if ex.stopped {
				return
			}
		}
	}

	// Final content delta carries finish_reason in the same chunk.
	final := base
	final.Choices = []chatChoice{{Index: 0, Delta: &chatMessage{Role: "assistant", Content: new("")}, FinishReason: &finish}}
	if b.kind == "llamacpp" {
		final.Timings = timings
	}
	emit(final)

	// Trailing usage chunk only when the request asked for it.
	if req.StreamOptions != nil && req.StreamOptions.IncludeUsage {
		usageChunk := base
		usageChunk.Choices = []chatChoice{}
		usageChunk.Usage = usage
		if b.kind == "llamacpp" {
			usageChunk.Timings = timings
		}
		emit(usageChunk)
	}
	ex.w.Write([]byte("data: [DONE]\n\n"))
	ex.flush()
	ex.finishStream()
}

// openRouterDetails renders the fully merged reasoning_details array.
func (ex *exchange) openRouterDetails(reasoning string) json.RawMessage {
	details := []chatReasoningDetail{}
	if reasoning != "" {
		details = append(details,
			chatReasoningDetail{Type: "reasoning.text", Index: new(0), Text: &reasoning, Signature: new(ex.sim.issueSignature(ex.profile, binding([]byte("reasoning-text"), []byte(reasoning))))},
			chatReasoningDetail{Type: "reasoning.summary", Index: new(1), Summary: &reasoning},
		)
	}
	data := ex.sim.issueSignature(ex.profile, binding([]byte("openrouter-encrypted"), []byte("enc_0")))
	details = append(details,
		chatReasoningDetail{Type: "reasoning.encrypted", Index: new(2), ID: new("enc_0"), Format: new("openai-responses-v1"), Data: &data},
		chatReasoningDetail{Type: "reasoning.server_tool_call", Index: new(3), ID: new("stc_0")},
	)
	raw, _ := json.Marshal(details)
	return raw
}

// openRouterFragments splits the merged array into streaming fragments that
// must be merged by (index,type,id).
func (ex *exchange) openRouterFragments(reasoning string) []json.RawMessage {
	type fragment struct {
		Type      string  `json:"type"`
		Index     int     `json:"index"`
		ID        *string `json:"id,omitempty"`
		Format    *string `json:"format,omitempty"`
		Text      *string `json:"text,omitempty"`
		Summary   *string `json:"summary,omitempty"`
		Data      *string `json:"data,omitempty"`
		Signature *string `json:"signature,omitempty"`
	}
	var out []json.RawMessage
	add := func(v fragment) {
		raw, _ := json.Marshal(v)
		out = append(out, raw)
	}
	if reasoning != "" {
		halves := splitText(reasoning, 2)
		for i, half := range halves {
			fragment := fragment{Type: "reasoning.text", Index: 0, Text: new(half)}
			if i == len(halves)-1 {
				fragment.Signature = new(ex.sim.issueSignature(ex.profile, binding([]byte("reasoning-text"), []byte(reasoning))))
			}
			add(fragment)
		}
		add(fragment{Type: "reasoning.summary", Index: 1, Summary: new(reasoning)})
	}
	data := ex.sim.issueSignature(ex.profile, binding([]byte("openrouter-encrypted"), []byte("enc_0")))
	add(fragment{Type: "reasoning.encrypted", Index: 2, ID: new("enc_0"), Format: new("openai-responses-v1"), Data: &data})
	add(fragment{Type: "reasoning.server_tool_call", Index: 3, ID: new("stc_0")})
	return out
}

func stringOrNil(s string) *string {
	if s == "" {
		return nil
	}
	return &s
}

// messageContentText extracts the text of a chat message content, which is
// either a string or an array of typed parts.
func messageContentText(raw json.RawMessage) string {
	var text string
	if err := json.Unmarshal(raw, &text); err == nil {
		return text
	}
	var parts []struct {
		Type string `json:"type"`
		Text string `json:"text"`
	}
	if err := json.Unmarshal(raw, &parts); err == nil {
		var out strings.Builder
		for _, part := range parts {
			out.WriteString(part.Text)
		}
		return out.String()
	}
	return ""
}
