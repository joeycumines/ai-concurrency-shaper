package transcode

import (
	"encoding/json"
	"errors"
	"fmt"
	"strings"
)

// RenderMessagesResponse renders the canonical response into an Anthropic
// Messages response. Refusal becomes ordinary text content with a refusal
// stop reason; function calls become tool_use blocks. Responses reasoning
// items cannot cross into Messages and are an approved loss or a rejection
// per the exchange loss policy.
// refuseContinuation refuses a carried continuation handle for a client that
// cannot represent it.
func refuseContinuation(protocol, token string) error {
	if token == "" {
		return nil
	}
	return &UnrepresentableError{
		Protocol: protocol,
		Path:     "continuation_token",
		Detail:   "a continuation token cannot be represented in the target dialect",
	}
}

func RenderMessagesResponse(
	response CanonicalResponse,
	context *ExchangeContext,
) ([]byte, ConversionReport, error) {
	var report ConversionReport
	if err := refuseContinuation("messages", response.ContinuationToken); err != nil {
		return nil, report, err
	}
	if err := ValidateCanonicalResponse(response); err != nil {
		return nil, report, err
	}
	// A failed exchange must never be reported as a successful Messages
	// completion. The upstream failure surfaces as a
	// client-dialect error, never as a message with a success stop reason.
	if response.Status == CanonicalResponseFailed {
		// A 2xx envelope reporting status "failed" is an upstream semantic
		// failure: the typed error classifies the exchange as an upstream
		// failure with the upstream HTTP status, matching the streamed
		// response.failed classification.
		return nil, report, &UpstreamSemanticFailureError{
			Message: response.ErrorMessage,
		}
	}
	if context == nil || context.IDs == nil {
		return nil, report, errors.New("render messages response requires an exchange context")
	}
	// Chat response attributes the Messages response cannot reproduce
	// (token log-probabilities and the tier actually served) are a loss or a
	// rejection per the exchange policy — never a silent drop.
	if response.Source.ChatLogProbs {
		if err := report.Lose(
			context.lossPolicy(),
			FeatureLogprobs,
			"choices[].logprobs",
			"chat response logprobs cannot be reproduced in a Messages response",
		); err != nil {
			return nil, report, err
		}
	}
	if response.Source.ChatServiceTier != "" {
		if err := report.Lose(
			context.lossPolicy(),
			FeatureResponseServiceTier,
			"service_tier",
			"the upstream chat service tier actually served cannot be reproduced in a Messages response",
		); err != nil {
			return nil, report, err
		}
	}
	// The pinned Responses envelope controls cannot be reproduced in a
	// Messages response.
	if len(response.Source.ResponsesControls) > 0 {
		if err := report.Lose(
			context.lossPolicy(),
			FeatureResponsesControls,
			"output",
			"the Responses envelope controls "+strings.Join(response.Source.ResponsesControls, ", ")+
				" cannot be reproduced in a Messages response",
		); err != nil {
			return nil, report, err
		}
	}
	// The Responses source's service tier enters the same loss/reject
	// decision as the chat source's tier (the
	// Responses→Messages drop was silent).
	if response.Source.ResponsesServiceTier != "" {
		if err := report.Lose(
			context.lossPolicy(),
			FeatureResponseServiceTier,
			"service_tier",
			"the upstream service tier actually served cannot be reproduced in a Messages response",
		); err != nil {
			return nil, report, err
		}
	}

	out := AnthropicMessageResponse{
		ID:      context.IDs.New("msg_"),
		Type:    "message",
		Role:    "assistant",
		Model:   requestedClientModelAlias(response, context),
		Content: []AnthropicContentBlock{},
	}

	// Phase and reasoning losses are recorded once per response, before the
	// items render.
	phaseLossRecorded := false
	reasoningLossRecorded := false
	for _, item := range response.Items {
		switch value := item.(type) {
		case *CanonicalMessageItem:
			// An exchange that seals reasoning decided each phase in
			// sealMessagePhases: carried, or already recorded as lost.
			if value.Phase.Set && !phaseLossRecorded && !context.sealsReasoning() {
				phaseLossRecorded = true
				if err := report.Lose(
					context.lossPolicy(),
					FeatureOutputPhase,
					"output[].phase",
					"the output message phase cannot be reproduced in a Messages response",
				); err != nil {
					return nil, report, err
				}
			}
			for _, part := range value.Parts {
				switch partValue := part.(type) {
				case CanonicalText:
					text := partValue.Text
					out.Content = append(out.Content, AnthropicContentBlock{
						Type: AnthropicContentBlockTypeText,
						Text: &text,
					})
				case CanonicalRefusal:
					text := partValue.Text
					out.Content = append(out.Content, AnthropicContentBlock{
						Type: AnthropicContentBlockTypeText,
						Text: &text,
					})
				case CanonicalThinkingPart:
					out.Content = append(out.Content, AnthropicContentBlock{
						Type:      AnthropicContentBlockTypeThinking,
						Thinking:  &partValue.Text,
						Signature: &partValue.Signature,
					})
				default:
					return nil, report, fmt.Errorf(
						"response message item: unknown canonical part %T",
						part,
					)
				}
			}

		case *CanonicalFunctionCallItem:
			// Anthropic tool_use.input requires an object. Model-generated
			// arguments that are not an object are a LOCAL unrepresentable
			// output — never corrupt upstream wire.
			if !value.Arguments.IsObject {
				return nil, report, &UnrepresentableError{
					Protocol: "messages",
					Path:     "content[].tool_use.input",
					Detail:   "the model-generated tool arguments are not a JSON object and cannot be represented as tool_use.input",
				}
			}
			callID := value.CallID
			// The canonical item carries the BARE name + namespace; the
			// Messages wire carries only the flat name, re-derived from both.
			name := value.Name
			if value.Namespace != "" {
				flat, ok := context.ToolNames.flatName(ToolNameRef{Namespace: value.Namespace, Name: value.Name})
				if !ok {
					return nil, report, fmt.Errorf(
						"output[].tool_use: call %q references namespace %q, which this request does not declare",
						value.Name, value.Namespace,
					)
				}
				name = flat
			}
			out.Content = append(out.Content, AnthropicContentBlock{
				Type:  AnthropicContentBlockTypeToolUse,
				ID:    &callID,
				Name:  &name,
				Input: value.Arguments.Object,
			})

		case *CanonicalFunctionResultItem:
			// Conversation-state echoes (tool results in the upstream output)
			// belong to the next request, not the current Messages response.
			// They are an approved loss or a rejection per the exchange policy.
			if err := report.Lose(
				context.lossPolicy(),
				FeatureOutputItemBoundaries,
				"output[].function_call_output",
				"tool results are conversation-state output items, not part of the model response",
			); err != nil {
				return nil, report, err
			}

		case *CanonicalReasoningItem:
			reasoning, err := decodeReasoningItem(value)
			if err != nil {
				return nil, report, fmt.Errorf("response reasoning item: %w", err)
			}
			if context.Capabilities.ProviderReasoningThinking {
				for _, text := range reasoningSummaryTexts(reasoning) {
					signature := SyntheticThinkingSignature
					out.Content = append(out.Content, AnthropicContentBlock{
						Type: AnthropicContentBlockTypeThinking, Thinking: &text, Signature: &signature,
					})
				}
			}
			if token, ok := context.reasoningItemToken(reasoning, value.PairedItemIDs); ok {
				empty := ""
				out.Content = append(out.Content, AnthropicContentBlock{
					Type: AnthropicContentBlockTypeThinking, Thinking: &empty, Signature: &token,
				})
				continue
			}
			if shown := context.Capabilities.ProviderReasoningThinking && len(reasoningSummaryTexts(reasoning)) > 0; shown &&
				reasoning.EncryptedContent == "" && len(reasoning.Content) == 0 {
				continue
			}
			if !reasoningLossRecorded {
				reasoningLossRecorded = true
				if err := report.Lose(
					context.lossPolicy(),
					FeatureReasoningSummary,
					"output[].reasoning",
					"Responses reasoning output cannot be reproduced in a Messages response",
				); err != nil {
					return nil, report, err
				}
			}

		default:
			return nil, report, fmt.Errorf(
				"response item: unknown canonical item type %T",
				item,
			)
		}
	}

	// Sealed carriers keep the position they arrived at. A carrier's envelope
	// is authenticated against the visible history that precedes it
	// (prefix binding), so hoisting it ahead of earlier text would invalidate
	// its own binding on replay - the Gemini signed-part replay is exactly
	// that case. Anthropic's preference for thinking first is satisfied by
	// the upstream's own ordering, never by rewriting the authenticated
	// position here.

	// stop_reason and stop_sequence are always present on the wire: the
	// completed response carries the real values (stop_sequence is null
	// unless a custom sequence was used).
	switch response.Stop.Reason {
	case CanonicalStopEndTurn:
		out.StopReason = new(AnthropicStopReasonEndTurn)
	case CanonicalStopMaxTokens:
		out.StopReason = new(AnthropicStopReasonMaxTokens)
	case CanonicalStopStopSequence:
		out.StopReason = new(AnthropicStopReasonStopSequence)
		out.StopSequence = &response.Stop.Sequence
	case CanonicalStopToolUse:
		out.StopReason = new(AnthropicStopReasonToolUse)
	case CanonicalStopRefusal:
		out.StopReason = new(AnthropicStopReasonRefusal)
		out.StopDetails = &AnthropicStopDetails{Type: "refusal"}
	default:
		out.StopReason = new(AnthropicStopReasonEndTurn)
	}

	// Anthropic usage semantics: input_tokens + cache_creation_input_tokens
	// + cache_read_input_tokens = total. The uncached input is the total
	// minus the cached breakdown, with checked nonnegative arithmetic.
	// Unknown usage is never fabricated as zero facts:
	// it is an explicit loss/reject decision.
	if response.Usage.Unknown() {
		if err := report.Lose(
			context.lossPolicy(),
			FeatureUsageUnknown,
			"usage",
			"the upstream response did not provide token usage; the required Messages usage cannot be reproduced",
		); err != nil {
			return nil, report, err
		}
		// The Messages wire contract requires the usage object AND its
		// output_tokens_details; under an approved loss the zeros are a
		// documented approximation, never a silent fabrication.
		out.Usage = &AnthropicUsage{
			OutputTokensDetails: &AnthropicOutputTokensDetails{},
		}
	} else {
		// The Messages wire requires cache_creation_input_tokens,
		// cache_read_input_tokens, and output_tokens_details.thinking_tokens
		// on the usage object: every component the source did not provide is
		// a usage-timing loss (approved or rejected per the exchange policy),
		// never a silent zero. Cache-write tokens are
		// not part of the pinned Chat/Responses contract; the chat source
		// knows them only through the created_cache_tokens provider
		// extension, and the Responses source never does.
		// Each wire-required component the source did not provide is its own
		// granular loss decision.
		components := []struct {
			feature Feature
			name    string
			known   bool
		}{
			{FeatureUsageUnknown, "input_tokens", response.Usage.InputKnown},
			{FeatureUsageCacheReadUnknown, "cache_read_input_tokens", response.Usage.CacheReadKnown},
			{FeatureUsageCacheWriteUnknown, "cache_creation_input_tokens", response.Usage.CacheWriteKnown},
			{FeatureUsageUnknown, "output_tokens", response.Usage.OutputKnown},
			{FeatureUsageReasoningUnknown, "output_tokens_details.thinking_tokens", response.Usage.ReasoningKnown},
		}
		for _, component := range components {
			if component.known {
				continue
			}
			if err := report.Lose(
				context.lossPolicy(),
				component.feature,
				"usage",
				"the upstream response did not provide "+component.name+"; the required Messages usage cannot be reproduced",
			); err != nil {
				return nil, report, err
			}
		}
		// The upstream usage is a subject-to-change provider value: an
		// arithmetically inconsistent source (a cached breakdown exceeding
		// the input total, negative counts) is CLAMPED into the Messages
		// invariants and recorded as an ungated note naming the source
		// numbers, instead of failing the exchange (the pre-fix failure was a
		// 502 reading "source usage is arithmetically inconsistent").
		usage := response.Usage
		if clamp := clampCanonicalUsage(&usage); !clamp.empty() {
			if err := clamp.record(&report, "usage"); err != nil {
				return nil, report, err
			}
		}
		inputTokens := usage.InputTokens
		cached := usage.CacheReadTokens + usage.CacheWriteTokens
		// Checked, architecture-independent int64-to-int conversion before
		// rendering Messages usage: a count that cannot be represented on
		// this platform (32-bit builds) is a typed error, never a silent
		// overflow.
		uncached, err := checkedInt64ToInt(inputTokens - cached)
		if err != nil {
			return nil, report, &UsageArithmeticError{Detail: "input tokens: " + err.Error()}
		}
		cacheWrite, err := checkedInt64ToInt(usage.CacheWriteTokens)
		if err != nil {
			return nil, report, &UsageArithmeticError{Detail: "cache-creation tokens: " + err.Error()}
		}
		cacheRead, err := checkedInt64ToInt(usage.CacheReadTokens)
		if err != nil {
			return nil, report, &UsageArithmeticError{Detail: "cache-read tokens: " + err.Error()}
		}
		output, err := checkedInt64ToInt(usage.OutputTokens)
		if err != nil {
			return nil, report, &UsageArithmeticError{Detail: "output tokens: " + err.Error()}
		}
		thinking, err := checkedInt64ToInt(usage.ReasoningTokens)
		if err != nil {
			return nil, report, &UsageArithmeticError{Detail: "reasoning tokens: " + err.Error()}
		}
		// output_tokens_details is required on the wire for known usage; the
		// thinking breakdown is zero only after the loss decision above,
		// matching the stream path.
		out.Usage = &AnthropicUsage{
			InputTokens:              uncached,
			CacheCreationInputTokens: cacheWrite,
			CacheReadInputTokens:     cacheRead,
			OutputTokens:             output,
			OutputTokensDetails: &AnthropicOutputTokensDetails{
				ThinkingTokens: thinking,
			},
		}
	}

	body, err := json.Marshal(out)
	if err != nil {
		return nil, report, err
	}
	return body, report, nil
}
