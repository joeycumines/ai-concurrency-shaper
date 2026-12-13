package transcode

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strings"

	"github.com/joeycumines/ai-concurrency-shaper/internal/transcode/wire"
)

// chatResponseShadow is the presence-aware decode shadow of ChatResponse:
// every presence-sensitive field is a pointer so absent-vs-zero is
// distinguishable, while the full surface is modeled (reusing the wire types
// for non-presence-sensitive payloads) so the tolerant decode's modeled
// surface covers the full pinned contract. The shadow enforces the pinned
// required fields of the Chat response contract and its
// usage presence is consumed by the usage Known-flag decode.
type chatResponseShadow struct {
	ID                string             `json:"id"`
	Object            *string            `json:"object"`
	Created           int64              `json:"created"`
	Model             *string            `json:"model"`
	ServiceTier       *string            `json:"service_tier,omitempty"`
	SystemFingerprint *string            `json:"system_fingerprint,omitempty"`
	Choices           []chatChoiceShadow `json:"choices"`
	Usage             *chatUsageShadow   `json:"usage,omitempty"`
	// InputTransformations is the upstream's envelope extension reporting
	// what it changed about replayed input; parsed tolerantly.
	InputTransformations json.RawMessage `json:"input_transformations,omitempty"`

	// Opaque provider-extension fields present on real chat responses
	// (e.g. the yolo gateway's prompt_token_ids/prompt_text): decoded so
	// strict wire decoding never fails on a current provider; never
	// forwarded.
	PromptTokenIDs any     `json:"prompt_token_ids,omitempty"`
	PromptText     *string `json:"prompt_text,omitempty"`

	// CacheCost is an opaque provider extension (the Verboo gateway's
	// billing field). Modeled as an opaque provider extension; captured as
	// raw JSON and never forwarded (the envelope decode is tolerant regardless).
	CacheCost json.RawMessage `json:"cache_cost,omitempty"`

	// CompletionCost is an opaque provider extension (the LiteLLM gateway's
	// cost-accounting field). Modeled as an opaque provider extension; captured
	// as raw JSON and never forwarded (the envelope decode is tolerant regardless).
	CompletionCost json.RawMessage `json:"completion_cost,omitempty"`
}

type chatChoiceShadow struct {
	Index        *int64              `json:"index"`
	FinishReason *string             `json:"finish_reason"`
	LogProbs     *ChatChoiceLogprobs `json:"logprobs"`
	Message      *chatMessageShadow  `json:"message"`
	Delta        *ChatStreamDelta    `json:"delta,omitempty"`

	TokenIDs      any     `json:"token_ids,omitempty"`
	RoutedExperts any     `json:"routed_experts,omitempty"`
	StopReason    *string `json:"stop_reason,omitempty"`
	MatchedStop   any     `json:"matched_stop,omitempty"`
}

// chatMessageShadow mirrors ChatMessage with a pointer role so an absent
// role is distinguishable from a present one.
type chatMessageShadow struct {
	Name    *string             `json:"name,omitempty"`
	Role    *ChatMessageRole    `json:"role,omitempty"`
	Content *ChatMessageContent `json:"content,omitempty"`

	ToolCallID *string              `json:"tool_call_id,omitempty"`
	Refusal    *string              `json:"refusal,omitempty"`
	ToolCalls  []chatToolCallShadow `json:"tool_calls,omitempty"`
	Reasoning  *string              `json:"reasoning,omitempty"`

	// FunctionCall is the legacy non-tool_calls tool-call spelling (a KNOWN
	// official field of the pinned revision). It is modeled so a message carrying
	// it is structurally REJECTED — never silently dropped (a silent drop
	// would leave the client with a tool_use stop reason and no tool call).
	FunctionCall json.RawMessage `json:"function_call,omitempty"`
	// ReasoningContent mirrors the wire ChatAssistantMessage extension (the
	// DeepSeek/Qwen spelling); shadow-mirrors-wire pattern.
	ReasoningContent *string `json:"reasoning_content,omitempty"`

	TokenIDs      any     `json:"token_ids,omitempty"`
	RoutedExperts any     `json:"routed_experts,omitempty"`
	StopReason    *string `json:"stop_reason,omitempty"`
	// MatchedStop mirrors the wire ChatAssistantMessage extension
	// (matched_stop is observed at choice level; the message-level mirror
	// is defensive — the captured error text is level-ambiguous);
	// shadow-mirrors-wire pattern.
	MatchedStop any `json:"matched_stop,omitempty"`
}

// chatToolCallShadow mirrors ChatMessageToolCall with a pointer arguments
// field so a missing arguments field is distinguishable from an empty one.
type chatToolCallShadow struct {
	Type     *string                    `json:"type,omitempty"`
	ID       *string                    `json:"id,omitempty"`
	Function chatToolCallFunctionShadow `json:"function"`
}

type chatToolCallFunctionShadow struct {
	Name      *string `json:"name"`
	Arguments *string `json:"arguments"`
}

// chatUsageShadow mirrors ChatLLMUsage with pointer totals so explicit
// presence is distinguishable from omitted (the wire fields are omitempty;
// the Known flags are decoded from this shadow). The four
// provider-extension pointers mirror the wire LLMUsage extensions exactly
// (shadow-mirrors-wire pattern): the shared struct covers both
// the non-streaming response and the streaming chunk shadows.
type chatUsageShadow struct {
	PromptTokens            *int                         `json:"prompt_tokens,omitempty"`
	CompletionTokens        *int                         `json:"completion_tokens,omitempty"`
	TotalTokens             *int                         `json:"total_tokens,omitempty"`
	ReasoningTokens         *int                         `json:"reasoning_tokens,omitempty"`
	CachedTokens            *int                         `json:"cached_tokens,omitempty"`
	PromptCacheHitTokens    *int                         `json:"prompt_cache_hit_tokens,omitempty"`
	PromptCacheMissTokens   *int                         `json:"prompt_cache_miss_tokens,omitempty"`
	PromptTokensDetails     *ChatPromptTokensDetails     `json:"prompt_tokens_details,omitempty"`
	CompletionTokensDetails *ChatCompletionTokensDetails `json:"completion_tokens_details,omitempty"`

	// CacheCost is an opaque provider extension (the Verboo gateway's
	// billing field). Modeled as an opaque provider extension; captured as
	// raw JSON and never forwarded (the envelope decode is tolerant regardless).
	CacheCost json.RawMessage `json:"cache_cost,omitempty"`

	// CompletionCost is an opaque provider extension (the LiteLLM gateway's
	// cost-accounting field). Modeled as an opaque provider extension; captured
	// as raw JSON and never forwarded (the envelope decode is tolerant regardless).
	CompletionCost json.RawMessage `json:"completion_cost,omitempty"`
}

// DecodeChatResponseWithPolicy decodes a non-streaming Chat Completions
// response into the canonical IR, applying the exchange loss policy to the
// provider plaintext reasoning decision. The decode enforces the pinned wire
// contract's semantic presence strictly (the upstream envelope is a
// subject-to-change contract, so unknown provider-extension fields are
// TOLERATED, but): the required fields (object, one choice, choice index 0,
// finish_reason, message with role assistant, and complete tool-call identity)
// must be explicitly present — absent or null is rejected, never defaulted;
// corrupt upstream wire is an upstream failure. Provider
// plaintext reasoning is the one field that instead follows the loss policy:
// mapped to ordinary text with the capability, an approved loss with the
// reasoning dropped when the policy allows losing provider_reasoning_text, or
// an UnsupportedFeatureError otherwise — never a silent drop (stream
// disposition parity).
// ChatReplayFacts is what a chat decode observed for the replay layer.
type ChatReplayFacts struct {
	ReasoningText string
	SourceField   string
	NextCallID    string
	// ReasoningDetails is the canonical structured reasoning array.
	ReasoningDetails []byte
	// ExtraContentMessage is the message-level Gemini-compat signature.
	ExtraContentMessage string
	// ExtraContentCalls maps a tool call id to its Gemini-compat signature.
	ExtraContentCalls map[string]string
	// InputTransformations is the upstream's raw transformation report.
	InputTransformations json.RawMessage
}

// DecodeChatResponseWithPolicy converts a chat reply without replay facts.
func DecodeChatResponseWithPolicy(
	body []byte,
	capabilities ChatCapabilities,
	policy LossPolicy,
	names *ToolNames,
) (CanonicalResponse, ConversionReport, error) {
	return decodeChatResponse(body, nil, capabilities, policy, names)
}

// decodeChatResponse converts a chat reply and fills the replay facts when
// the caller asks for them.
func decodeChatResponse(
	body []byte,
	facts *ChatReplayFacts,
	capabilities ChatCapabilities,
	policy LossPolicy,
	names *ToolNames,
) (CanonicalResponse, ConversionReport, error) {
	// Presence-aware shadow decode: absent-vs-zero is distinguishable.
	var shadow chatResponseShadow
	if err := wire.DecodeTolerant(body, &shadow); err != nil {
		// A decode failure — malformed JSON or a type-corrupt modeled value —
		// is corrupt upstream wire, an
		// upstream failure. Valid features the
		// transcoder knows but does not support are rejected as
		// UnsupportedFeatureError (local) instead.
		return CanonicalResponse{}, ConversionReport{}, upstreamWireError(
			UpstreamChatCompletions,
			0,
			fmt.Errorf("chat response: %w", err),
		)
	}

	// The pinned Chat response contract (openai-go v1.12.0 chatcompletion.go):
	// object, choices, created, model, finish_reason, index, message, and the
	// message role are required fields. Every violation is corrupt upstream
	// wire.
	if shadow.Object == nil || *shadow.Object != "chat.completion" {
		return CanonicalResponse{}, ConversionReport{}, upstreamWireError(
			UpstreamChatCompletions,
			0,
			fmt.Errorf("chat response object = %q, want \"chat.completion\"", derefStr(shadow.Object)),
		)
	}
	// model is a required field of the pinned Chat response contract: absent
	// or empty refuses the exchange as a LOCAL conversion error, never an
	// upstream failure. A provider that omits the field is sloppy, not
	// poisonous, and must not open the circuit breaker for every route.
	if shadow.Model == nil || *shadow.Model == "" {
		return CanonicalResponse{}, ConversionReport{}, errors.New("chat response has no model")
	}
	if len(shadow.Choices) == 0 {
		return CanonicalResponse{}, ConversionReport{}, upstreamWireError(
			UpstreamChatCompletions,
			0,
			errors.New("chat response has no choices"),
		)
	}
	if len(shadow.Choices) > 1 {
		return CanonicalResponse{}, ConversionReport{}, upstreamWireError(
			UpstreamChatCompletions,
			0,
			errors.New("chat response has more than one choice; the transcoder requires n=1"),
		)
	}
	shadowChoice := shadow.Choices[0]
	if shadowChoice.Index == nil || *shadowChoice.Index != 0 {
		return CanonicalResponse{}, ConversionReport{}, upstreamWireError(
			UpstreamChatCompletions,
			0,
			fmt.Errorf("chat response choice index = %v; n=1 requires index 0", indexOrZero(shadowChoice.Index)),
		)
	}
	// A non-streaming chat.completion choice carrying the streaming-only
	// delta arm is corrupt upstream wire: the non-streaming surface carries
	// only message, not delta. This is a KNOWN field, not a provider
	// extension, so rejecting it does not weaken the envelope's
	// unknown-field tolerance, and it prevents the delta content from being
	// silently dropped (structural-rejection parity).
	if shadowChoice.Delta != nil {
		return CanonicalResponse{}, ConversionReport{}, upstreamWireError(
			UpstreamChatCompletions,
			0,
			errors.New("chat response choice carries a streaming delta arm; the non-streaming surface carries only message"),
		)
	}
	if shadowChoice.FinishReason == nil {
		return CanonicalResponse{}, ConversionReport{}, upstreamWireError(
			UpstreamChatCompletions,
			0,
			errors.New("chat response choice has no finish_reason"),
		)
	}
	if shadowChoice.Message == nil {
		return CanonicalResponse{}, ConversionReport{}, upstreamWireError(
			UpstreamChatCompletions,
			0,
			errors.New("chat response choice has no message"),
		)
	}
	if shadowChoice.Message.Role == nil || *shadowChoice.Message.Role != ChatMessageRoleAssistant {
		return CanonicalResponse{}, ConversionReport{}, upstreamWireError(
			UpstreamChatCompletions,
			0,
			fmt.Errorf("chat response message role = %q, want assistant", derefRole(shadowChoice.Message.Role)),
		)
	}
	// The legacy non-tool_calls function_call spelling is a KNOWN official
	// field of the pinned revision: the single invocation maps to one
	// canonical tool call with a synthesized id, never a silent drop (which
	// would leave the client with a tool_use stop reason and no tool call).
	// A message carrying both spellings at once is a contradictory union.
	if len(shadowChoice.Message.FunctionCall) > 0 {
		trimmed := bytes.TrimSpace(shadowChoice.Message.FunctionCall)
		if !bytes.Equal(trimmed, []byte("null")) {
			if len(shadowChoice.Message.ToolCalls) > 0 {
				return CanonicalResponse{}, ConversionReport{}, upstreamWireError(
					UpstreamChatCompletions,
					0,
					errors.New("chat response message carries both tool_calls and the legacy function_call spelling"),
				)
			}
			var frag struct {
				Name      *string `json:"name"`
				Arguments *string `json:"arguments"`
			}
			if err := wire.DecodeTolerant(trimmed, &frag); err != nil {
				return CanonicalResponse{}, ConversionReport{}, upstreamWireError(
					UpstreamChatCompletions,
					0,
					fmt.Errorf("chat response legacy function_call: %w", err),
				)
			}
			if frag.Name == nil || *frag.Name == "" {
				return CanonicalResponse{}, ConversionReport{}, upstreamWireError(
					UpstreamChatCompletions,
					0,
					errors.New("chat response legacy function_call has no name"),
				)
			}
			if frag.Arguments == nil {
				return CanonicalResponse{}, ConversionReport{}, upstreamWireError(
					UpstreamChatCompletions,
					0,
					errors.New("chat response legacy function_call has no arguments"),
				)
			}
		}
	}
	// tool_call_id is a tool-only field: on an assistant response message it
	// would otherwise be silently dropped. A message
	// carrying another role's fields is a contradictory union — a typed
	// decode rejection.
	if shadowChoice.Message.ToolCallID != nil {
		return CanonicalResponse{}, ConversionReport{}, upstreamWireError(
			UpstreamChatCompletions,
			0,
			&wire.DecodeError{
				Kind:    wire.DecodeContradictoryUnion,
				Path:    "choices[].message.tool_call_id",
				Message: "chat response assistant message carries tool_call_id",
			},
		)
	}
	for i, call := range shadowChoice.Message.ToolCalls {
		if call.Type == nil || *call.Type != "function" {
			return CanonicalResponse{}, ConversionReport{}, upstreamWireError(
				UpstreamChatCompletions,
				0,
				fmt.Errorf("chat response tool call %d type = %q, want function", i, derefStr(call.Type)),
			)
		}
		if call.ID == nil || *call.ID == "" {
			return CanonicalResponse{}, ConversionReport{}, upstreamWireError(
				UpstreamChatCompletions,
				0,
				fmt.Errorf("chat response tool call %d has no id", i),
			)
		}
		if call.Function.Name == nil || *call.Function.Name == "" {
			return CanonicalResponse{}, ConversionReport{}, upstreamWireError(
				UpstreamChatCompletions,
				0,
				fmt.Errorf("chat response tool call %d has no function name", i),
			)
		}
		if call.Function.Arguments == nil {
			return CanonicalResponse{}, ConversionReport{}, upstreamWireError(
				UpstreamChatCompletions,
				0,
				fmt.Errorf("chat response tool call %d has no arguments", i),
			)
		}
	}

	// The wire decode may reject what the shadow accepted: the shadow's
	// pointer fields tolerate nulls that the wire decode rejects as illegal
	// (e.g. usage.total_tokens:null into a plain value field). Both decode
	// the same modeled surface otherwise; the shadow's presence checks above
	// reject every null that matters before the conversion path runs, and
	// any rejection here is corrupt upstream wire either way. Both passes
	// are tolerant to unknown provider-extension fields on the envelope.
	var chat ChatResponse
	if err := wire.DecodeTolerant(body, &chat); err != nil {
		return CanonicalResponse{}, ConversionReport{}, upstreamWireError(
			UpstreamChatCompletions,
			0,
			fmt.Errorf("chat response: %w", err),
		)
	}
	// The shadow enforced exactly one choice with an explicit message; the
	// wire decode sees the same bytes.
	choice := chat.Choices[0]
	message := choice.Message

	response := CanonicalResponse{
		ID:        chat.ID,
		Model:     chat.Model,
		CreatedAt: float64(chat.Created),
		Status:    CanonicalResponseCompleted,
	}
	if chat.ServiceTier != nil {
		response.Source.ChatServiceTier = *chat.ServiceTier
	}
	if choice.LogProbs != nil {
		response.Source.ChatLogProbs = true
	}
	// Usage. The Known flags reflect the shadow's explicit presence: the
	// Chat usage totals are modeled omitempty (defensively — the pinned
	// contract marks them required, so a conforming upstream always sends
	// them, but presence is distinguishable only through the probe).
	// Cache-write tokens come from the
	// created_cache_tokens provider extension: a provider that reports it
	// makes the Messages cache-creation component known; one that does not
	// leaves the loss-gated unknown decision.
	//
	// Top-level provider extensions: a reasoning signal from
	// EITHER the pinned detail object OR the top-level reasoning_tokens
	// makes the component known (details win); a cache-read signal comes
	// from prompt_tokens_details.cached_tokens, then cached_tokens, then
	// prompt_cache_hit_tokens (DeepSeek hit = cached-read semantics).
	// prompt_cache_miss_tokens has no canonical home — the miss is the
	// derivable uncached prompt.
	var report ConversionReport
	if shadow.Usage != nil {
		response.Usage = CanonicalUsage{
			CacheReadKnown: shadow.Usage.PromptTokensDetails != nil ||
				shadow.Usage.CachedTokens != nil ||
				shadow.Usage.PromptCacheHitTokens != nil,
			ReasoningKnown: shadow.Usage.CompletionTokensDetails != nil ||
				shadow.Usage.ReasoningTokens != nil,
			CacheWriteKnown: shadow.Usage.PromptTokensDetails != nil &&
				shadow.Usage.PromptTokensDetails.CreatedCacheTokens != nil,
		}
		if shadow.Usage.PromptTokens != nil {
			response.Usage.InputTokens = int64(*shadow.Usage.PromptTokens)
			response.Usage.InputKnown = true
		}
		if shadow.Usage.CompletionTokens != nil {
			response.Usage.OutputTokens = int64(*shadow.Usage.CompletionTokens)
			response.Usage.OutputKnown = true
		}
		if shadow.Usage.TotalTokens != nil {
			response.Usage.TotalTokens = int64(*shadow.Usage.TotalTokens)
			response.Usage.TotalKnown = true
		}
		// A total that is not the exact sum of prompt + completion is an
		// observability fact (real gateways emit it), never an exchange
		// failure. The mismatch is recorded by the renderer's usage clamp on
		// the EMITTED counts: recording it here, pre-clamp, would name source
		// numbers the clamp may then correct.
		switch {
		case shadow.Usage.PromptTokensDetails != nil:
			response.Usage.CacheReadTokens = int64(shadow.Usage.PromptTokensDetails.CachedTokens)
			if shadow.Usage.PromptTokensDetails.CreatedCacheTokens != nil {
				response.Usage.CacheWriteTokens = int64(*shadow.Usage.PromptTokensDetails.CreatedCacheTokens)
			}
		case shadow.Usage.CachedTokens != nil:
			response.Usage.CacheReadTokens = int64(*shadow.Usage.CachedTokens)
		case shadow.Usage.PromptCacheHitTokens != nil:
			response.Usage.CacheReadTokens = int64(*shadow.Usage.PromptCacheHitTokens)
		}
		switch {
		case shadow.Usage.CompletionTokensDetails != nil:
			response.Usage.ReasoningTokens = int64(shadow.Usage.CompletionTokensDetails.ReasoningTokens)
		case shadow.Usage.ReasoningTokens != nil:
			response.Usage.ReasoningTokens = int64(*shadow.Usage.ReasoningTokens)
		}
	}

	// The shadow enforced finish_reason presence; unknown values are a
	// known-but-unsupported feature (local), never a defaulted success.
	switch derefStr(choice.FinishReason) {
	case "stop":
		response.Stop.Reason = CanonicalStopEndTurn
	case "length":
		response.Stop.Reason = CanonicalStopMaxTokens
		response.Status = CanonicalResponseIncomplete
		response.IncompleteReason = "max_output_tokens"
	case "tool_calls", "function_call":
		response.Stop.Reason = CanonicalStopToolUse
	case "content_filter":
		// The official Responses contract represents a filtered response as
		// status incomplete with reason content_filter; the Anthropic
		// dialect renders the refusal stop reason.
		response.Stop.Reason = CanonicalStopRefusal
		response.Status = CanonicalResponseIncomplete
		response.IncompleteReason = "content_filter"
	default:
		return CanonicalResponse{}, ConversionReport{}, &UnsupportedFeatureError{
			Protocol: "chat",
			Path:     "choices[].finish_reason",
			Feature:  *choice.FinishReason,
		}
	}

	// Map the legacy function_call to one tool call with a synthesized id
	// derived from the response id. The shadow validation above guarantees
	// the fragment is well-formed and alone; the wire decode discards it
	// (the wire type models only tool_calls), so inject the synthesized
	// call here and record the synthesis as an ungated note.
	if len(shadowChoice.Message.FunctionCall) > 0 && !bytes.Equal(bytes.TrimSpace(shadowChoice.Message.FunctionCall), []byte("null")) {
		var frag struct {
			Name      *string `json:"name"`
			Arguments *string `json:"arguments"`
		}
		// Validated above; a failure here is corrupt wire all the same.
		if err := wire.DecodeTolerant(bytes.TrimSpace(shadowChoice.Message.FunctionCall), &frag); err != nil {
			return CanonicalResponse{}, ConversionReport{}, upstreamWireError(
				UpstreamChatCompletions,
				0,
				fmt.Errorf("chat response legacy function_call: %w", err),
			)
		}
		synthID := chat.ID + ":legacy-function-call-0"
		args := ""
		if frag.Arguments != nil {
			args = *frag.Arguments
		}
		legacyCall := ChatMessageToolCall{
			Type: "function",
			ID:   &synthID,
			Function: ChatToolCallFunction{
				Name:      frag.Name,
				Arguments: args,
			},
		}
		if message.ChatAssistantMessage == nil {
			message.ChatAssistantMessage = &ChatAssistantMessage{}
		}
		message.ToolCalls = append(message.ToolCalls, legacyCall)
		if err := report.Note(
			FeatureLegacyFunctionCall,
			"choices[].message.function_call",
			"legacy function_call mapped to one tool call with id synthesized from the response id ("+synthID+")",
		); err != nil {
			return CanonicalResponse{}, ConversionReport{}, err
		}
	}

	// The assistant message becomes one message item; tool calls become
	// their own function-call items, preserving function-call identity and
	// the model-generated arguments byte-exact. The
	// answer-content parts render even while provider reasoning is dropped
	// under an approved loss, so the client still receives a rendered response.
	parts, calls, err := chatMessageToCanonicalParts(message, capabilities, policy, &report, names)
	if err != nil {
		return CanonicalResponse{}, report, err
	}
	items := make([]CanonicalResponseItem, 0, 1+len(calls))
	if len(parts) > 0 {
		items = append(items, &CanonicalMessageItem{
			Role:  CanonicalAssistant,
			Parts: parts,
		})
	}
	for _, call := range calls {
		items = append(items, call)
	}
	response.Items = items
	if facts != nil {
		facts.InputTransformations = shadow.InputTransformations
	}
	if facts != nil && message != nil && message.ChatAssistantMessage != nil {
		reasoningText, reasoningPath, _ := resolveChatReasoningSpelling(
			message.ChatAssistantMessage.Reasoning, message.ChatAssistantMessage.ReasoningContent,
			"choices[].message.reasoning", "choices[].message.reasoning_content",
		)
		facts.ReasoningText = reasoningText
		facts.SourceField = strings.TrimPrefix(reasoningPath, "choices[].message.")
		for _, call := range calls {
			facts.NextCallID = call.CallID
			break
		}
		if extra := message.ChatAssistantMessage.ExtraContent; len(extra) > 0 {
			facts.ExtraContentMessage = googleThoughtSignature(extra)
		}
		for _, call := range message.ChatAssistantMessage.ToolCalls {
			if len(call.ExtraContent) == 0 || call.ID == nil {
				continue
			}
			if signature := googleThoughtSignature(call.ExtraContent); signature != "" {
				if facts.ExtraContentCalls == nil {
					facts.ExtraContentCalls = make(map[string]string)
				}
				facts.ExtraContentCalls[*call.ID] = signature
			}
		}
		if details := message.ChatAssistantMessage.ReasoningDetails; len(details) > 0 {
			canonical, err := CanonicalJSON(details)
			if err != nil {
				return CanonicalResponse{}, report, upstreamWireError(
					UpstreamChatCompletions, 0, fmt.Errorf("reasoning_details: %w", err))
			}
			facts.ReasoningDetails = canonical
		}
	}
	if err := ValidateCanonicalResponse(response); err != nil {
		return CanonicalResponse{}, ConversionReport{}, err
	}
	return response, report, nil
}

// indexOrZero dereferences a presence pointer, defaulting to zero.
func indexOrZero(index *int64) int64 {
	if index == nil {
		return 0
	}
	return *index
}

// derefRole dereferences a role presence pointer for error messages.
func derefRole(role *ChatMessageRole) string {
	if role == nil {
		return ""
	}
	return string(*role)
}

// chatMessageToCanonicalParts converts a Chat assistant message into
// canonical output: content parts (text, refusal, and — when the capability
// is enabled — provider plaintext reasoning mapped to ordinary text) and
// separate function-call items. Tool-call arguments are model-generated and
// preserved byte-exact in ToolArguments; invalid model output is never an
// upstream defect. Provider plaintext reasoning without
// the capability follows the loss policy: an approved
// provider_reasoning_text loss with the reasoning dropped when the policy
// allows it, an error otherwise (the stream disposition, sharing the same
// loss key and detail). The report is non-nil.
func chatMessageToCanonicalParts(
	message *ChatMessage,
	capabilities ChatCapabilities,
	policy LossPolicy,
	report *ConversionReport,
	names *ToolNames,
) ([]CanonicalPart, []*CanonicalFunctionCallItem, error) {
	var parts []CanonicalPart
	var calls []*CanonicalFunctionCallItem

	if message.Content != nil {
		switch {
		case message.Content.ContentStr != nil:
			parts = append(parts, CanonicalText{Text: *message.Content.ContentStr})
		case message.Content.ContentBlocks != nil:
			for i, block := range message.Content.ContentBlocks {
				switch block.Type {
				case ChatContentBlockTypeText:
					if block.Text != nil {
						parts = append(parts, CanonicalText{Text: *block.Text})
					}
				case ChatContentBlockTypeImage:
					return nil, nil, &UnsupportedFeatureError{
						Protocol: "chat",
						Path:     "choices[].message.content[].type",
						Feature:  "image_url",
					}
				case ChatContentBlockTypeAudio:
					// Upstream chat audio input follows the image_url
					// precedent in this direction: the canonical IR has no
					// audio part, so it is a typed unsupported feature
					// (local conversion result), never corrupt wire.
					return nil, nil, &UnsupportedFeatureError{
						Protocol: "chat",
						Path:     "choices[].message.content[].type",
						Feature:  "input_audio",
					}
				default:
					// An unknown content block type is outside the modeled
					// surface: corrupt wire (an upstream failure). Known
					// features the transcoder does not support — image_url
					// above, unknown finish_reason values in DecodeChatResponse
					// — are typed UnsupportedFeatureError and stay local.
					return nil, nil, upstreamWireError(
						UpstreamChatCompletions,
						0,
						fmt.Errorf(
							"chat message content block %d: unknown type %q",
							i,
							block.Type,
						),
					)
				}
			}
		}
	}

	if message.ChatAssistantMessage != nil {
		if message.Refusal != nil {
			parts = append(parts, CanonicalRefusal{Text: *message.Refusal})
		}

		// Provider plaintext reasoning arrives in two provider spellings:
		// `reasoning` (OpenRouter / newer vLLM style) and `reasoning_content`
		// (the DeepSeek/Qwen convention real open-weights gateways emit). They
		// are one logical field; identical mirrored values are deduplicated as
		// aliases, while a body carrying two conflicting non-empty spellings at
		// once is contradictory upstream wire, never an ordered merge. The
		// resolved text runs the capability ladder below, reported under the
		// resolved field path.
		reasoningText, reasoningPath, conflict := resolveChatReasoningSpelling(
			message.Reasoning,
			message.ReasoningContent,
			"choices[].message.reasoning",
			"choices[].message.reasoning_content",
		)
		if conflict {
			return nil, nil, upstreamWireError(
				UpstreamChatCompletions,
				0,
				errors.New(chatProviderReasoningBothDetail),
			)
		}
		if reasoningText != "" {
			if stripped, ok := stripDuplicatedThinkFromParts(parts, reasoningText); ok {
				parts = stripped
				if err := report.Note(
					FeatureProviderReasoningText,
					"choices[].message.content",
					"chat_think_tag_duplicate: a leading think span duplicated the reasoning field and was stripped",
				); err != nil {
					return nil, nil, err
				}
			}
		}
		if reasoningText != "" {
			if capabilities.ProviderReasoningThinking {
				// The provider_reasoning_thinking capability maps provider
				// plaintext reasoning to a NATIVE thinking part carrying the
				// proxy's marker signature (the request path scrubs
				// marker-signature blocks from replayed history, so the
				// synthetic signature never reaches an upstream). Thinking
				// takes precedence over the ordinary-text mapping when both
				// capabilities are enabled — it is the more faithful
				// rendering, and Claude Code displays it with the native
				// thinking UI.
				// The wire has no order between its fields; the reasoning
				// came first.
				parts = slices.Insert(parts, 0, CanonicalPart(CanonicalThinkingPart{
					Text:      reasoningText,
					Signature: SyntheticThinkingSignature,
				}))
				if err := report.Note(
					FeatureProviderReasoningText,
					reasoningPath,
					"provider reasoning mapped to a native thinking block (provider_reasoning_thinking encoding)",
				); err != nil {
					return nil, nil, err
				}
			} else if capabilities.ProviderReasoningText {
				// Provider plaintext reasoning is mapped to ordinary text only.
				// The mapping is the named provider_reasoning_text encoding and
				// is recorded exactly once, sharing the stream surface's note
				// detail so a capability-on exchange is observable through both
				// conversion paths.
				parts = append(parts, CanonicalText{Text: reasoningText})
				if err := report.Note(
					FeatureProviderReasoningText,
					reasoningPath,
					chatProviderReasoningMappedDetail,
				); err != nil {
					return nil, nil, err
				}
			} else {
				// Neither capability: an approved loss with the reasoning
				// dropped (the content parts still render) or an
				// UnsupportedFeatureError under the strict policy — never a
				// silent drop (stream disposition parity).
				if err := report.Lose(
					policy,
					FeatureProviderReasoningText,
					reasoningPath,
					chatProviderReasoningDroppedDetail,
				); err != nil {
					return nil, nil, err
				}
			}
		}

		for i, call := range message.ToolCalls {
			if call.ID == nil || *call.ID == "" {
				return nil, nil, upstreamWireError(
					UpstreamChatCompletions,
					0,
					fmt.Errorf("chat tool call %d has no id", i),
				)
			}
			name := ""
			if call.Function.Name != nil {
				name = *call.Function.Name
			}
			// The shadow enforced arguments presence; the raw string is
			// preserved byte-exact — invalid model output is preserved, not
			// rejected. The empty-string-to-"{}"
			// substitution exists only in the render direction.
			// The chat upstream saw only the FLAT name; map it back to the
			// client's bare name + namespace qualifier so the Responses
			// client sees the tool it declared.
			callName, callNamespace := names.clientCallName(name)
			calls = append(calls, &CanonicalFunctionCallItem{
				CallID:    *call.ID,
				Name:      callName,
				Namespace: callNamespace,
				Arguments: ParseToolArguments(call.Function.Arguments),
			})
		}

		if message.Audio != nil {
			// Upstream chat audio output: the transcript maps to ordinary
			// text (the provider_audio_transcript sanctioned encoding,
			// recorded as a Note — the client dialects have no audio output
			// field, so the transcript is the only honest text rendering).
			// The base64 audio data itself has no target field: it is an
			// approved loss or a rejection under the strict policy, never
			// silently dropped. Guarded by the enclosing
			// ChatAssistantMessage non-nil check: Audio is an
			// assistant-only field reached through the embedded struct.
			// A present-but-empty audio object is malformed model output
			// (the shadow Validate rejects it where Validate runs; the
			// response path defends inline like the tool-call-id check
			// above), never a silent no-op.
			if message.Audio.Data == "" && message.Audio.Transcript == "" {
				return nil, nil, upstreamWireError(
					UpstreamChatCompletions,
					0,
					errors.New("chat message audio has neither data nor transcript"),
				)
			}
			if message.Audio.Transcript != "" {
				parts = append(parts, CanonicalText{Text: message.Audio.Transcript})
				if err := report.Note(
					FeatureProviderAudioTranscript,
					"choices[].message.audio",
					"upstream chat audio output transcript mapped to ordinary text (provider_audio_transcript encoding)",
				); err != nil {
					return nil, nil, err
				}
			}
			if message.Audio.Data != "" {
				if err := report.Lose(
					policy,
					FeatureProviderAudioData,
					"choices[].message.audio",
					"upstream chat audio output data cannot be reproduced in the target",
				); err != nil {
					return nil, nil, err
				}
			}
		}
	}

	return parts, calls, nil
}
