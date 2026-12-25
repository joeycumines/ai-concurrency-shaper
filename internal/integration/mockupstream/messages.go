package main

import (
	"crypto/sha256"
	"encoding/binary"
	"encoding/json"
	"fmt"
	"hash"
	"net/http"
	"slices"
	"strconv"
	"strings"
)

// Anthropic Messages upstream: independent request validation against the
// published contract, and vendor-shaped JSON/SSE responses.

type anthropicUsage struct {
	InputTokens              int               `json:"input_tokens"`
	CacheCreationInputTokens int               `json:"cache_creation_input_tokens"`
	CacheReadInputTokens     int               `json:"cache_read_input_tokens"`
	OutputTokens             int               `json:"output_tokens"`
	XEngine                  map[string]string `json:"x_engine,omitempty"`
}

type anthropicResponseMessage struct {
	ID                   string                    `json:"id"`
	Type                 string                    `json:"type"`
	Role                 string                    `json:"role"`
	Model                string                    `json:"model"`
	Content              []any                     `json:"content"`
	StopReason           *string                   `json:"stop_reason"`
	StopSequence         *string                   `json:"stop_sequence"`
	Usage                anthropicUsage            `json:"usage"`
	InputTransformations []anthropicTransformation `json:"input_transformations,omitempty"`
	XEngine              map[string]string         `json:"x_engine,omitempty"`
}

type anthropicTransformation struct {
	Type   string `json:"type"`
	Path   string `json:"path"`
	Reason string `json:"reason"`
}

type anthropicErrorEnvelope struct {
	Type  string             `json:"type"`
	Error anthropicErrorBody `json:"error"`
}

type anthropicErrorBody struct {
	Type    string `json:"type"`
	Message string `json:"message"`
}

func anthropicError(message string) anthropicErrorEnvelope {
	return anthropicErrorEnvelope{Type: "error", Error: anthropicErrorBody{Type: "invalid_request_error", Message: message}}
}

type anthropicTextBlock struct {
	Type string `json:"type"`
	Text string `json:"text"`
}

type anthropicThinkingBlock struct {
	Type      string `json:"type"`
	Thinking  string `json:"thinking"`
	Signature string `json:"signature,omitempty"`
}

type anthropicRedactedThinkingBlock struct {
	Type string `json:"type"`
	Data string `json:"data"`
}

type anthropicToolUseBlock struct {
	Type  string          `json:"type"`
	ID    string          `json:"id"`
	Name  string          `json:"name"`
	Input json.RawMessage `json:"input"`
}

type anthropicCompactionBlock struct {
	Type             string `json:"type"`
	Content          any    `json:"content"`
	EncryptedContent string `json:"encrypted_content,omitempty"`
	Signature        string `json:"signature,omitempty"`
}

type anthropicMessageStartEvent struct {
	Type    string                   `json:"type"`
	Message anthropicResponseMessage `json:"message"`
}

type anthropicContentBlockStartEvent struct {
	Type         string `json:"type"`
	Index        int    `json:"index"`
	ContentBlock any    `json:"content_block"`
}

type anthropicContentBlockDeltaEvent struct {
	Type  string `json:"type"`
	Index int    `json:"index"`
	Delta any    `json:"delta"`
}

type anthropicContentBlockStopEvent struct {
	Type  string `json:"type"`
	Index int    `json:"index"`
}

type anthropicMessageDeltaEvent struct {
	Type  string         `json:"type"`
	Delta anthropicDelta `json:"delta"`
	Usage anthropicUsage `json:"usage"`
}

type anthropicDelta struct {
	StopReason   *string `json:"stop_reason"`
	StopSequence *string `json:"stop_sequence"`
}

type anthropicMessageStopEvent struct {
	Type string `json:"type"`
}

type anthropicPingEvent struct {
	Type string `json:"type"`
}

type anthropicThinkingDelta struct {
	Type     string `json:"type"`
	Thinking string `json:"thinking"`
}

type anthropicSignatureDelta struct {
	Type      string `json:"type"`
	Signature string `json:"signature"`
}

type anthropicTextDelta struct {
	Type string `json:"type"`
	Text string `json:"text"`
}

type anthropicInputJSONDelta struct {
	Type        string `json:"type"`
	PartialJSON string `json:"partial_json"`
}

// ---- request side ----

type anthropicRequest struct {
	Model     string            `json:"model"`
	System    json.RawMessage   `json:"system"`
	Messages  []json.RawMessage `json:"messages"`
	Tools     []anthropicTool   `json:"tools"`
	Thinking  json.RawMessage   `json:"thinking"`
	Stream    *bool             `json:"stream"`
	MaxTokens *int              `json:"max_tokens"`
}

type anthropicTool struct {
	Name        string          `json:"name"`
	Description string          `json:"description"`
	InputSchema json.RawMessage `json:"input_schema"`
}

type anthropicInboundMessage struct {
	Role    string          `json:"role"`
	Content json.RawMessage `json:"content"`
}

type anthropicInboundBlock struct {
	Type      string          `json:"type"`
	Text      string          `json:"text"`
	Thinking  string          `json:"thinking"`
	Signature string          `json:"signature"`
	Data      string          `json:"data"`
	ID        string          `json:"id"`
	Name      string          `json:"name"`
	Input     json.RawMessage `json:"input"`
	ToolUseID string          `json:"tool_use_id"`
	Encrypted string          `json:"encrypted_content"`
	Content   json.RawMessage `json:"content"`
}

type anthropicBlockBinding struct {
	PrefixMismatchBehavior string `json:"prefix_mismatch_behavior"`
}

type anthropicThinkingConfig struct {
	Type         string
	Display      string
	BlockBinding *anthropicBlockBinding
	Members      map[string]json.RawMessage
}

func parseAnthropicThinking(raw json.RawMessage) (*anthropicThinkingConfig, error) {
	trimmed := trimJSONSpace(raw)
	if len(trimmed) == 0 || string(trimmed) == "null" {
		return nil, nil
	}
	var members map[string]json.RawMessage
	if err := json.Unmarshal(trimmed, &members); err != nil {
		return nil, fmt.Errorf("thinking: %v", err)
	}
	cfg := &anthropicThinkingConfig{Members: members}
	if v, ok := members["type"]; ok {
		_ = json.Unmarshal(v, &cfg.Type)
	}
	if v, ok := members["display"]; ok {
		_ = json.Unmarshal(v, &cfg.Display)
	}
	if v, ok := members["block_binding"]; ok {
		var bb anthropicBlockBinding
		if err := json.Unmarshal(v, &bb); err != nil {
			return nil, fmt.Errorf("thinking.block_binding: %v", err)
		}
		cfg.BlockBinding = &bb
	}
	return cfg, nil
}

// thinkingEnabled reports whether the request asks for reasoning.
func (c *anthropicThinkingConfig) enabled() bool {
	if c == nil {
		return false
	}
	switch c.Type {
	case "enabled", "adaptive", "between_tools":
		return true
	}
	return false
}

func messageBlocks(raw json.RawMessage) ([]anthropicInboundBlock, bool, error) {
	trimmed := trimJSONSpace(raw)
	if len(trimmed) == 0 {
		return nil, false, nil
	}
	if trimmed[0] == '"' {
		var text string
		if err := json.Unmarshal(trimmed, &text); err != nil {
			return nil, false, err
		}
		return []anthropicInboundBlock{{Type: "text", Text: text}}, true, nil
	}
	var blocks []anthropicInboundBlock
	if err := json.Unmarshal(trimmed, &blocks); err != nil {
		return nil, true, err
	}
	return blocks, true, nil
}

func parseAnthropicMessage(raw json.RawMessage) (anthropicInboundMessage, []anthropicInboundBlock, error) {
	var msg anthropicInboundMessage
	if err := json.Unmarshal(raw, &msg); err != nil {
		return msg, nil, err
	}
	blocks, _, err := messageBlocks(msg.Content)
	return msg, blocks, err
}

// anthropicBetaValues returns every Anthropic-Beta token across all header
// lines, split on commas and trimmed.
func anthropicBetaValues(h http.Header) []string {
	var out []string
	for _, line := range h.Values("Anthropic-Beta") {
		for token := range strings.SplitSeq(line, ",") {
			if token = strings.TrimSpace(token); token != "" {
				out = append(out, token)
			}
		}
	}
	return out
}

func anthropicHasBeta(h http.Header, name string) bool {
	return slices.Contains(anthropicBetaValues(h), name)
}

// anthropicPrefixDigest hashes the canonical system, tools, and the first
// upTo messages. Cache-control markers and key order are ignored, and a
// text-only content or system value hashes the same whether it is spelled as a
// string or as a single text block: Claude Code switches between the two as
// cache breakpoints move, and both spell the same conversation prefix.
func anthropicPrefixDigest(system json.RawMessage, tools []anthropicTool, messages []json.RawMessage, upTo int) [32]byte {
	h := sha256.New()
	h.Write([]byte("mockupstream-anthropic-prefix\x00"))
	writeDigestPart(h, canonicalAnthropicText(system))
	toolsRaw, _ := json.Marshal(tools)
	writeDigestPart(h, toolsRaw)
	for _, msg := range messages[:upTo] {
		writeDigestPart(h, canonicalAnthropicMessageContent(msg))
	}
	var out [32]byte
	copy(out[:], h.Sum(nil))
	return out
}

// canonicalAnthropicText folds a string-valued system prompt into the
// equivalent single text block array.
func canonicalAnthropicText(raw json.RawMessage) json.RawMessage {
	var value any
	dec := json.NewDecoder(bytesReader(raw))
	dec.UseNumber()
	if err := dec.Decode(&value); err != nil {
		return raw
	}
	text, ok := value.(string)
	if !ok {
		return raw
	}
	out, err := json.Marshal([]any{map[string]any{"type": "text", "text": text}})
	if err != nil {
		return raw
	}
	return out
}

// canonicalAnthropicMessageContent folds a string-valued content member of a
// message into the equivalent single text block array.
func canonicalAnthropicMessageContent(raw json.RawMessage) json.RawMessage {
	var value any
	dec := json.NewDecoder(bytesReader(raw))
	dec.UseNumber()
	if err := dec.Decode(&value); err != nil {
		return raw
	}
	message, ok := value.(map[string]any)
	if !ok {
		return raw
	}
	text, ok := message["content"].(string)
	if !ok {
		return raw
	}
	message["content"] = []any{map[string]any{"type": "text", "text": text}}
	out, err := json.Marshal(message)
	if err != nil {
		return raw
	}
	return out
}

func writeDigestPart(h hash.Hash, raw []byte) {
	part := digestOf(raw)
	h.Write(part[:])
}

// anthropicBehavior is one profile's strictness/emission configuration.
type anthropicBehavior struct {
	requireVersion          bool
	verifySignatures        bool
	rejectThinkingDisabled  bool
	rejectBetweenToolsExtra bool
	rejectBlockBindingUse   bool
	requireBlockBindingBeta bool
	prefixMode              string // error | warn | silent
	unbrokenRun             bool
	finalToolLoopThinking   bool
	rejectEmptyContent      bool
	emitUnsignedThinking    bool
	emitExtensions          bool
	emitPing                bool
}

const anthropicThinkingBeta = "thinking-binding-controls-2026-08-01"

func handleAnthropicFableStrict(ex *exchange) {
	handleAnthropic(ex, anthropicBehavior{
		requireVersion:          true,
		verifySignatures:        true,
		rejectThinkingDisabled:  true,
		rejectBetweenToolsExtra: true,
		rejectBlockBindingUse:   true,
		requireBlockBindingBeta: true,
		prefixMode:              "error",
		unbrokenRun:             true,
		finalToolLoopThinking:   true,
		rejectEmptyContent:      true,
		emitPing:                true,
	})
}

func handleAnthropicCohortWarn(ex *exchange) {
	handleAnthropic(ex, anthropicBehavior{
		requireVersion:          true,
		verifySignatures:        true,
		rejectThinkingDisabled:  true,
		rejectBetweenToolsExtra: true,
		rejectBlockBindingUse:   true,
		requireBlockBindingBeta: true,
		prefixMode:              "warn",
		unbrokenRun:             true,
		finalToolLoopThinking:   true,
		rejectEmptyContent:      true,
		emitPing:                true,
	})
}

func handleAnthropicOSSUnsigned(ex *exchange) {
	handleAnthropic(ex, anthropicBehavior{
		prefixMode:           "silent",
		emitUnsignedThinking: true,
		emitExtensions:       true,
	})
}

func handleAnthropic(ex *exchange, b anthropicBehavior) {
	if ex.turn.isError() {
		status := ex.turn.statusOr(http.StatusTooManyRequests)
		body := ex.turn.ErrorBody
		if body == "" {
			kind := "rate_limit_error"
			if status >= 500 {
				kind = "api_error"
			}
			body = fmt.Sprintf(`{"type":"error","error":{"type":"%s","message":"scripted upstream error %d"}}`, kind, status)
		}
		ex.profile.finishRequest(ex.index, "scripted upstream error")
		ex.w.Header().Set("Content-Type", "application/json")
		ex.w.WriteHeader(status)
		_, _ = ex.w.Write([]byte(body))
		ex.profile.markCompleted(ex.index)
		return
	}
	var req anthropicRequest
	if err := json.Unmarshal(ex.body, &req); err != nil {
		ex.reject(http.StatusBadRequest, "malformed request JSON", anthropicError("malformed request JSON: "+err.Error()))
		return
	}
	if req.Model == "" || req.Messages == nil || req.MaxTokens == nil {
		missing := "model"
		switch {
		case req.Messages == nil:
			missing = "messages"
		case req.MaxTokens == nil:
			missing = "max_tokens"
		}
		ex.reject(http.StatusBadRequest, "missing required field "+missing, anthropicError(missing+": Field required"))
		return
	}
	if b.requireVersion && ex.header("anthropic-version") == "" {
		ex.reject(http.StatusBadRequest, "missing anthropic-version header", anthropicError("anthropic-version: header is required"))
		return
	}
	thinking, err := parseAnthropicThinking(req.Thinking)
	if err != nil {
		ex.reject(http.StatusBadRequest, "invalid thinking", anthropicError(err.Error()))
		return
	}
	if b.rejectThinkingDisabled && thinking != nil && thinking.Type == "disabled" {
		ex.reject(http.StatusBadRequest, "thinking disabled", anthropicError("thinking.type 'disabled' is not supported for this model; use 'between_tools'"))
		return
	}
	if b.rejectBetweenToolsExtra && thinking != nil && thinking.Type == "between_tools" {
		for name := range thinking.Members {
			if name != "type" {
				ex.reject(http.StatusBadRequest, "between_tools extra member", anthropicError("thinking: Extra inputs are not permitted"))
				return
			}
		}
	}
	if b.rejectBlockBindingUse && thinking != nil && thinking.BlockBinding != nil {
		if thinking.Type == "disabled" || thinking.Type == "between_tools" {
			ex.reject(http.StatusBadRequest, "block_binding on unsupported arm", anthropicError("thinking.block_binding: Extra inputs are not permitted"))
			return
		}
		if b.requireBlockBindingBeta && !anthropicHasBeta(ex.r.Header, anthropicThinkingBeta) {
			ex.reject(http.StatusBadRequest, "block_binding without beta", anthropicError("thinking.block_binding: Extra inputs are not permitted"))
			return
		}
		if thinking.BlockBinding.PrefixMismatchBehavior != "" &&
			thinking.BlockBinding.PrefixMismatchBehavior != "error" &&
			thinking.BlockBinding.PrefixMismatchBehavior != "drop_block" {
			ex.reject(http.StatusBadRequest, "invalid prefix_mismatch_behavior", anthropicError("thinking.block_binding.prefix_mismatch_behavior: must be 'error' or 'drop_block'"))
			return
		}
	}
	if b.rejectEmptyContent {
		for i, raw := range req.Messages {
			_, blocks, err := parseAnthropicMessage(raw)
			if err != nil {
				ex.reject(http.StatusBadRequest, "malformed message", anthropicError(fmt.Sprintf("messages.%d: malformed content", i+1)))
				return
			}
			if blocks != nil && len(blocks) == 0 {
				ex.reject(http.StatusBadRequest, "empty message content", anthropicError(fmt.Sprintf("messages.%d: content must not be empty", i+1)))
				return
			}
		}
	}

	// Signature and prefix verification.
	var transformations []anthropicTransformation
	dropBlock := thinking != nil && thinking.BlockBinding != nil &&
		thinking.BlockBinding.PrefixMismatchBehavior == "drop_block" &&
		anthropicHasBeta(ex.r.Header, anthropicThinkingBeta)
	seenAssistantWithoutThinking := false
	for i, raw := range req.Messages {
		msg, blocks, err := parseAnthropicMessage(raw)
		if err != nil {
			ex.reject(http.StatusBadRequest, "malformed message", anthropicError(fmt.Sprintf("messages.%d: malformed content", i+1)))
			return
		}
		prefix := anthropicPrefixDigest(req.System, req.Tools, req.Messages, i)
		hasThinking := false
		for j, block := range blocks {
			switch block.Type {
			case "compaction":
				if !b.verifySignatures {
					continue
				}
				for _, artifact := range []struct{ kind, value string }{
					{"compaction", block.Encrypted},
					{"compaction-signed", block.Signature},
				} {
					if artifact.value == "" {
						continue
					}
					// The content authenticates with the signature; an absent or
					// null member is the canonical JSON null (the threshold
					// compaction shape), while on-demand compaction binds its
					// summary string.
					var content any
					if len(block.Content) > 0 {
						if err := json.Unmarshal(block.Content, &content); err != nil {
							ex.reject(http.StatusBadRequest, "malformed compaction content",
								anthropicError(fmt.Sprintf("messages.%d.content.%d: malformed compaction content", i+1, j+1)))
							return
						}
					}
					bind := binding(prefix[:], []byte(artifact.kind), canonicalJSON(content))
					if artifact.value == ex.sim.issueSignature(ex.profile, bind) {
						continue
					}
					if b.prefixMode == "silent" {
						continue
					}
					if b.prefixMode == "warn" {
						transformations = append(transformations, anthropicTransformation{
							Type:   "thinking_mismatch_allowed",
							Path:   fmt.Sprintf("messages.%d.content.%d", i+1, j+1),
							Reason: "prefix_binding_mismatch",
						})
						continue
					}
					if dropBlock {
						continue
					}
					ex.reject(http.StatusBadRequest, "compaction block bound to a different conversation",
						anthropicError(fmt.Sprintf("messages.%d.content.%d: The block is bound to a different conversation", i+1, j+1)))
					return
				}
			case "thinking", "redacted_thinking":
				hasThinking = true
				if !b.verifySignatures {
					continue
				}
				artifact := block.Signature
				kind := "thinking"
				if block.Type == "redacted_thinking" {
					artifact = block.Data
					kind = "redacted"
				}
				bindArgs := [][]byte{prefix[:], []byte(kind), []byte(strconv.Itoa(j))}
				if kind == "thinking" {
					// The signature authenticates the thinking text it accompanies.
					bindArgs = append(bindArgs, []byte(block.Thinking))
				}
				expected := ex.sim.issueSignature(ex.profile, binding(bindArgs...))
				if artifact == expected {
					continue
				}
				if b.prefixMode == "silent" {
					continue
				}
				if b.prefixMode == "warn" {
					transformations = append(transformations, anthropicTransformation{
						Type:   "thinking_mismatch_allowed",
						Path:   fmt.Sprintf("messages.%d.content.%d", i+1, j+1),
						Reason: "prefix_binding_mismatch",
					})
					continue
				}
				if dropBlock {
					continue
				}
				ex.reject(http.StatusBadRequest, "thinking block bound to a different conversation",
					anthropicError(fmt.Sprintf("messages.%d.content.%d: The block is bound to a different conversation", i+1, j+1)))
				return
			}
		}
		if msg.Role != "assistant" {
			continue
		}
		if hasThinking && seenAssistantWithoutThinking && b.unbrokenRun {
			if dropBlock {
				continue
			}
			ex.reject(http.StatusBadRequest, "thinking run gap",
				anthropicError(fmt.Sprintf("messages.%d: thinking blocks must form one unbroken run", i+1)))
			return
		}
		if !hasThinking {
			seenAssistantWithoutThinking = true
		}
	}

	// Only extended thinking requires the turn in progress to open with its
	// thinking; an adaptive turn may legitimately have none.
	if b.finalToolLoopThinking && thinking != nil && thinking.Type == "enabled" {
		blocks := pendingToolTurn(req.Messages)
		if hasToolUse(blocks) && !startsWithThinking(blocks) {
			ex.reject(http.StatusBadRequest, "tool-loop thinking missing",
				anthropicError("a final assistant message must start with a thinking block"))
			return
		}
	}

	ex.accept()
	ex.anthropicRespond(&req, b, thinking, transformations)
}

// pendingToolTurn returns the blocks of the assistant message whose tool
// results end the conversation, or nil when no tool loop is in progress.
// Consecutive user messages read as one, so a prompt sent after the results
// still belongs to the loop.
func pendingToolTurn(messages []json.RawMessage) []anthropicInboundBlock {
	hasResult := false
	for _, raw := range slices.Backward(messages) {
		msg, blocks, err := parseAnthropicMessage(raw)
		if err != nil {
			return nil
		}
		if msg.Role == "assistant" {
			if !hasResult {
				return nil
			}
			return blocks
		}
		for _, block := range blocks {
			hasResult = hasResult || block.Type == "tool_result"
		}
	}
	return nil
}

func hasToolUse(blocks []anthropicInboundBlock) bool {
	for _, block := range blocks {
		if block.Type == "tool_use" {
			return true
		}
	}
	return false
}

func startsWithThinking(blocks []anthropicInboundBlock) bool {
	if len(blocks) == 0 {
		return false
	}
	return blocks[0].Type == "thinking" || blocks[0].Type == "redacted_thinking"
}

// anthropicContent builds the scripted assistant content blocks.
func (ex *exchange) anthropicContent(req *anthropicRequest, b anthropicBehavior, thinking *anthropicThinkingConfig, prefix [32]byte) ([]any, string, bool) {
	var content []any
	ordinal := 0

	if ex.turn.Redacted {
		bind := binding(prefix[:], []byte("redacted"), []byte(strconv.Itoa(ordinal)))
		data := ex.sim.issueSignature(ex.profile, bind)
		content = append(content, anthropicRedactedThinkingBlock{Type: "redacted_thinking", Data: data})
		ordinal++
	}

	scripted := ex.turn.Thinking
	if scripted != nil || thinking.enabled() {
		text := ""
		if scripted != nil {
			text = scripted.Text
			if scripted.Display == "omitted" {
				text = ""
			}
		} else if thinking.Display == "summarized" || (thinking.Type == "enabled" && thinking.Display != "omitted") {
			text = "The simulator considered the request before answering."
		}
		bind := binding(prefix[:], []byte("thinking"), []byte(strconv.Itoa(ordinal)), []byte(text))
		sig := ""
		if !b.emitUnsignedThinking {
			sig = ex.sim.issueSignature(ex.profile, bind)
		}
		content = append(content, anthropicThinkingBlock{Type: "thinking", Thinking: text, Signature: sig})
	}

	stop := "end_turn"
	text := ex.turn.Text
	if text == "" && ex.turn.Respond != "tool_call" {
		text = "The simulator answered the request."
	}
	if ex.turn.Respond == "tool_call" && ex.turn.ToolSelect != nil {
		offered := make([]toolSpec, 0, len(req.Tools))
		for _, tool := range req.Tools {
			offered = append(offered, toolSpec{Name: tool.Name, Parameters: tool.InputSchema})
		}
		name, args, err := selectTool(ex.turn.ToolSelect, offered)
		if err != nil {
			ex.reject(http.StatusInternalServerError, "scripted tool call failed", map[string]any{
				"error":   "scripted tool call failed: " + err.Error(),
				"offered": toolNames(offered),
			})
			return content, stop, false
		}
		argsJSON, _ := json.Marshal(args)
		callID := ex.callID("toolu", name)
		content = append(content, anthropicToolUseBlock{Type: "tool_use", ID: callID, Name: name, Input: argsJSON})
		stop = "tool_use"
	} else if text != "" {
		content = append(content, anthropicTextBlock{Type: "text", Text: text})
	}

	switch ex.turn.Compaction {
	case "threshold":
		bind := binding(prefix[:], []byte("compaction"), canonicalJSON(nil))
		sig := ex.sim.issueSignature(ex.profile, bind)
		content = append(content, anthropicCompactionBlock{Type: "compaction", Content: nil, EncryptedContent: sig})
	case "on_demand":
		bind := binding(prefix[:], []byte("compaction-signed"), canonicalJSON("Summary of the conversation so far."))
		sig := ex.sim.issueSignature(ex.profile, bind)
		content = append(content, anthropicCompactionBlock{Type: "compaction", Content: "Summary of the conversation so far.", Signature: sig})
		stop = "compaction"
	}
	return content, stop, true
}

// anthropicRespond renders either the JSON message or the SSE stream.
func (ex *exchange) anthropicRespond(req *anthropicRequest, b anthropicBehavior, thinking *anthropicThinkingConfig, transformations []anthropicTransformation) {
	stream := req.Stream != nil && *req.Stream
	switch ex.turn.Stream {
	case "force":
		stream = true
	case "forbid":
		stream = false
	}
	prefix := anthropicPrefixDigest(req.System, req.Tools, req.Messages, len(req.Messages))
	content, stop, ok := ex.anthropicContent(req, b, thinking, prefix)
	if !ok {
		return
	}

	usage := anthropicUsage{
		InputTokens:              10 + len(ex.body)/64,
		CacheCreationInputTokens: 0,
		CacheReadInputTokens:     0,
		OutputTokens:             anthropicOutputTokens(content),
	}
	if b.emitExtensions {
		usage.XEngine = map[string]string{"name": "oss"}
	}
	message := anthropicResponseMessage{
		ID:           ex.simID("msg"),
		Type:         "message",
		Role:         "assistant",
		Model:        req.Model,
		Content:      content,
		StopSequence: nil,
		Usage:        usage,
	}
	stopReason := stop
	message.StopReason = &stopReason
	if b.emitExtensions {
		message.XEngine = map[string]string{"name": "oss"}
	}
	if b.prefixMode == "warn" && len(transformations) > 0 && !stream && anthropicHasBeta(ex.r.Header, anthropicThinkingBeta) {
		message.InputTransformations = transformations
	}

	if !stream {
		if len(content) == 1 && len(transformations) == 0 {
			if block, ok := content[0].(anthropicTextBlock); ok {
				if raw, ok := renderFixture(ex.profile.name, "text.json", map[string]string{
					"MODEL":         fixtureString(req.Model),
					"TEXT":          fixtureString(block.Text),
					"ID":            fixtureString(message.ID),
					"INPUT_TOKENS":  itoa(int64(usage.InputTokens)),
					"OUTPUT_TOKENS": itoa(int64(usage.OutputTokens)),
				}); ok {
					ex.writeJSONRaw(http.StatusOK, raw)
					return
				}
			}
		}
		ex.writeJSON(http.StatusOK, message)
		return
	}

	ex.startSSE()
	startMessage := message
	startMessage.Content = []any{}
	startMessage.StopReason = nil
	startMessage.Usage.OutputTokens = 1
	if b.prefixMode == "warn" && len(transformations) > 0 && anthropicHasBeta(ex.r.Header, anthropicThinkingBeta) {
		startMessage.InputTransformations = transformations
	}
	ex.anthropicEvent("message_start", anthropicMessageStartEvent{Type: "message_start", Message: startMessage})

	for index, block := range content {
		switch value := block.(type) {
		case anthropicThinkingBlock:
			ex.anthropicEvent("content_block_start", anthropicContentBlockStartEvent{Type: "content_block_start", Index: index, ContentBlock: anthropicThinkingBlock{Type: "thinking", Thinking: ""}})
			if value.Thinking != "" {
				ex.anthropicEvent("content_block_delta", anthropicContentBlockDeltaEvent{Type: "content_block_delta", Index: index, Delta: anthropicThinkingDelta{Type: "thinking_delta", Thinking: value.Thinking}})
			}
			if value.Signature != "" {
				ex.anthropicEvent("content_block_delta", anthropicContentBlockDeltaEvent{Type: "content_block_delta", Index: index, Delta: anthropicSignatureDelta{Type: "signature_delta", Signature: value.Signature}})
			}
			ex.anthropicEvent("content_block_stop", anthropicContentBlockStopEvent{Type: "content_block_stop", Index: index})
		case anthropicRedactedThinkingBlock:
			ex.anthropicEvent("content_block_start", anthropicContentBlockStartEvent{Type: "content_block_start", Index: index, ContentBlock: value})
			ex.anthropicEvent("content_block_stop", anthropicContentBlockStopEvent{Type: "content_block_stop", Index: index})
		case anthropicTextBlock:
			ex.anthropicEvent("content_block_start", anthropicContentBlockStartEvent{Type: "content_block_start", Index: index, ContentBlock: anthropicTextBlock{Type: "text", Text: ""}})
			for _, chunk := range splitText(value.Text, 2) {
				ex.anthropicEvent("content_block_delta", anthropicContentBlockDeltaEvent{Type: "content_block_delta", Index: index, Delta: anthropicTextDelta{Type: "text_delta", Text: chunk}})
			}
			ex.anthropicEvent("content_block_stop", anthropicContentBlockStopEvent{Type: "content_block_stop", Index: index})
		case anthropicToolUseBlock:
			ex.anthropicEvent("content_block_start", anthropicContentBlockStartEvent{Type: "content_block_start", Index: index, ContentBlock: anthropicToolUseBlock{Type: "tool_use", ID: value.ID, Name: value.Name, Input: json.RawMessage(`{}`)}})
			ex.anthropicEvent("content_block_delta", anthropicContentBlockDeltaEvent{Type: "content_block_delta", Index: index, Delta: anthropicInputJSONDelta{Type: "input_json_delta", PartialJSON: string(value.Input)}})
			ex.anthropicEvent("content_block_stop", anthropicContentBlockStopEvent{Type: "content_block_stop", Index: index})
		case anthropicCompactionBlock:
			ex.anthropicEvent("content_block_start", anthropicContentBlockStartEvent{Type: "content_block_start", Index: index, ContentBlock: value})
			ex.anthropicEvent("content_block_stop", anthropicContentBlockStopEvent{Type: "content_block_stop", Index: index})
		}
		if ex.stopped {
			return
		}
	}

	if b.emitPing {
		ex.anthropicEvent("ping", anthropicPingEvent{Type: "ping"})
	}
	ex.anthropicEvent("message_delta", anthropicMessageDeltaEvent{
		Type:  "message_delta",
		Delta: anthropicDelta{StopReason: &stopReason},
		Usage: anthropicUsage{OutputTokens: usage.OutputTokens},
	})
	ex.anthropicEvent("message_stop", anthropicMessageStopEvent{Type: "message_stop"})
	ex.finishStream()
}

func (ex *exchange) anthropicEvent(event string, v any) {
	data, err := json.Marshal(v)
	if err != nil {
		return
	}
	ex.sse(event, string(data))
}

func anthropicOutputTokens(content []any) int {
	n := 3
	for _, block := range content {
		switch value := block.(type) {
		case anthropicTextBlock:
			n += len(value.Text) / 4
		case anthropicThinkingBlock:
			n += len(value.Thinking)/4 + 1
		default:
			n++
		}
	}
	return n
}

// splitText splits s into at most n non-empty chunks on rune boundaries, so a
// multi-byte character is never cut in half.
func splitText(s string, n int) []string {
	if s == "" {
		return nil
	}
	if n < 1 {
		n = 1
	}
	runes := []rune(s)
	size := (len(runes) + n - 1) / n
	var out []string
	for len(runes) > 0 {
		take := min(size, len(runes))
		out = append(out, string(runes[:take]))
		runes = runes[take:]
	}
	return out
}

// callID derives a deterministic tool call id from the profile, request
// index, and tool name.
func (ex *exchange) callID(prefix, name string) string {
	return ex.simID(prefix, name)
}

// simID derives a deterministic identifier for this exchange.
func (ex *exchange) simID(prefix string, extra ...string) string {
	h := sha256.New()
	h.Write([]byte(ex.profile.name))
	var idx [8]byte
	binary.BigEndian.PutUint64(idx[:], uint64(ex.index))
	h.Write(idx[:])
	for _, part := range extra {
		h.Write([]byte{0})
		h.Write([]byte(part))
	}
	sum := h.Sum(nil)
	return prefix + "_" + fmt.Sprintf("%x", sum[:6])
}
