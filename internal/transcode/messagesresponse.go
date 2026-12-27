package transcode

import (
	"encoding/json"
	"errors"
	"fmt"
	"net/http"

	"github.com/joeycumines/ai-concurrency-shaper/internal/transcode/wire"
	"github.com/joeycumines/ai-concurrency-shaper/internal/transcode/wire/anthropicmessages"
)

// decodeMessagesResponse decodes an Anthropic Messages response into the
// canonical response. The envelope decodes tolerantly, so provider extension
// fields are skipped, while each content block decodes strictly through its
// per-arm decoder. Thinking and server-side blocks are approved losses under
// policy or rejections. A usage object that is absent makes every count
// unknown; a present usage object must carry its required input and output
// totals before those counts can be known. Tool names return to the client's
// own, and thinking is carried as the exchange permits.
func decodeMessagesResponse(body []byte, context *ExchangeContext) (CanonicalResponse, ConversionReport, error) {
	var report ConversionReport
	var resp anthropicmessages.Response
	if err := wire.DecodeTolerant(body, &resp); err != nil {
		return CanonicalResponse{}, report, upstreamWireError(UpstreamMessages, http.StatusOK, err)
	}
	if resp.Usage != nil {
		if err := validateMessagesUsagePresence(body, "usage", true); err != nil {
			return CanonicalResponse{}, report, upstreamWireError(UpstreamMessages, http.StatusOK, err)
		}
	}
	if resp.Type != "message" {
		return CanonicalResponse{}, report, upstreamWireError(
			UpstreamMessages,
			http.StatusOK,
			fmt.Errorf("anthropic response type %q is not message", resp.Type),
		)
	}
	if resp.Role != string(anthropicmessages.RoleAssistant) {
		return CanonicalResponse{}, report, upstreamWireError(
			UpstreamMessages,
			http.StatusOK,
			fmt.Errorf("anthropic response role %q is not assistant", resp.Role),
		)
	}

	status, stop, incomplete, err := messagesStop(resp)
	if err != nil {
		return CanonicalResponse{}, report, err
	}
	if err := noteUpstreamTransformations(context, &report, TransformationDialectMessages, "input_transformations", resp.InputTransformations); err != nil {
		return CanonicalResponse{}, report, err
	}
	if resp.StopReason != nil && *resp.StopReason == anthropicmessages.StopReasonCompaction {
		// A compaction turn is a normal completed terminal for the client;
		// the Note is what says the upstream's turn ended in compaction.
		if err := report.Note(
			FeatureAuthenticatedThinking,
			"stop_reason",
			"anthropic_compaction_stop",
		); err != nil {
			return CanonicalResponse{}, report, err
		}
	}
	items, err := messagesItems(resp.Content, context, &report)
	if err != nil {
		return CanonicalResponse{}, report, err
	}

	usage, err := messagesUsage(resp.Usage, &report)
	if err != nil {
		return CanonicalResponse{}, report, err
	}

	out := CanonicalResponse{
		ID:               resp.ID,
		Model:            resp.Model,
		Status:           status,
		Stop:             stop,
		Items:            items,
		Usage:            usage,
		IncompleteReason: incomplete,
	}
	if err := ValidateCanonicalResponse(out); err != nil {
		return CanonicalResponse{}, report, upstreamWireError(UpstreamMessages, http.StatusOK, err)
	}
	return out, report, nil
}

// messagesStop maps the stop reason to the canonical status and stop. A
// max_tokens stop is an incomplete response. pause_turn asks the client to
// resend the conversation, which a single response cannot express.
func messagesStop(resp anthropicmessages.Response) (
	CanonicalResponseStatus,
	CanonicalStop,
	string,
	error,
) {
	if resp.StopReason == nil {
		return "", CanonicalStop{}, "", upstreamWireError(
			UpstreamMessages,
			http.StatusOK,
			errors.New("anthropic final response has no stop_reason"),
		)
	}
	switch *resp.StopReason {
	case anthropicmessages.StopReasonEndTurn:
		return CanonicalResponseCompleted, CanonicalStop{Reason: CanonicalStopEndTurn}, "", nil
	case anthropicmessages.StopReasonStopSequence:
		sequence := ""
		if resp.StopSequence != nil {
			sequence = *resp.StopSequence
		}
		return CanonicalResponseCompleted, CanonicalStop{
			Reason:   CanonicalStopStopSequence,
			Sequence: sequence,
		}, "", nil
	case anthropicmessages.StopReasonToolUse:
		return CanonicalResponseCompleted, CanonicalStop{Reason: CanonicalStopToolUse}, "", nil
	case anthropicmessages.StopReasonMaxTokens:
		return CanonicalResponseIncomplete, CanonicalStop{Reason: CanonicalStopMaxTokens}, "max_output_tokens", nil
	case anthropicmessages.StopReasonRefusal:
		// A filtered response is incomplete with reason content_filter, as
		// the streaming decode and the Gemini decode represent it.
		return CanonicalResponseIncomplete, CanonicalStop{Reason: CanonicalStopRefusal}, "content_filter", nil
	case anthropicmessages.StopReasonCompaction:
		return CanonicalResponseCompleted, CanonicalStop{Reason: CanonicalStopEndTurn}, "", nil
	case anthropicmessages.StopReasonPauseTurn:
		return "", CanonicalStop{}, "", &UnrepresentableError{
			Protocol: "messages",
			Path:     "stop_reason",
			Detail:   "pause_turn asks the client to resend the conversation and has no single-response form",
		}
	default:
		return "", CanonicalStop{}, "", upstreamWireError(
			UpstreamMessages,
			http.StatusOK,
			fmt.Errorf("anthropic stop_reason %q is unknown", *resp.StopReason),
		)
	}
}

// messagesItems converts the content blocks in order. Consecutive text blocks
// form one message item, and each tool call is its own item, so the order of
// text and calls is kept.
func messagesItems(
	blocks []anthropicmessages.ContentBlock,
	context *ExchangeContext,
	report *ConversionReport,
) ([]CanonicalResponseItem, error) {
	policy := context.lossPolicy()
	var items []CanonicalResponseItem
	var message *CanonicalMessageItem
	for i := range blocks {
		block := &blocks[i]
		path := fmt.Sprintf("content[%d]", i)
		switch block.Type {
		case anthropicmessages.ContentBlockTypeText:
			if len(block.Citations) > 0 {
				return nil, &UnrepresentableError{
					Protocol: "messages",
					Path:     path + ".citations",
					Detail:   "text citations have no form in the client dialect",
				}
			}
			if message == nil {
				message = &CanonicalMessageItem{Role: CanonicalAssistant}
				items = append(items, message)
			}
			message.Parts = append(message.Parts, CanonicalText{Text: derefString(block.Text)})

		case anthropicmessages.ContentBlockTypeToolUse,
			anthropicmessages.ContentBlockTypeMCPToolUse:
			// mcp_tool_use is the client-side tool call under a server
			// spelling: same fields as tool_use, mapped 1:1 (the
			// server_name is provider attribution with no client-dialect
			// form and is dropped without a loss decision).
			message = nil
			args := ParseToolArguments(string(block.Input))
			if !args.IsObject {
				return nil, upstreamWireError(
					UpstreamMessages,
					http.StatusOK,
					fmt.Errorf("%s tool_use input is not a JSON object", path),
				)
			}
			name, namespace := context.ToolNames.clientCallName(derefString(block.Name))
			items = append(items, &CanonicalFunctionCallItem{
				CallID:    derefString(block.ID),
				Name:      name,
				Namespace: namespace,
				Arguments: args,
			})

		case anthropicmessages.ContentBlockTypeThinking,
			anthropicmessages.ContentBlockTypeRedactedThinking:
			message = nil
			shown, sealed, err := thinkingItems(block, context, report, path)
			if err != nil {
				return nil, err
			}
			if shown != nil {
				items = append(items, shown)
			}
			if sealed != nil {
				items = append(items, sealed)
			}

		case anthropicmessages.ContentBlockTypeCompaction:
			message = nil
			raw, err := json.Marshal(block)
			if err != nil {
				return nil, err
			}
			token, ok := context.sealReasoning(reasoningAnthropicCompaction, raw)
			if !ok {
				if err := report.Lose(policy, FeatureAuthenticatedThinking, path,
					"the provider's compaction block cannot be reproduced for this client"); err != nil {
					return nil, err
				}
				continue
			}
			item, err := canonicalSealedReasoning(context.IDs, token)
			if err != nil {
				return nil, err
			}
			items = append(items, item)

		case anthropicmessages.ContentBlockTypeMCPToolResult:
			// A tool RESULT is request-surface content (the client sends
			// it back); one on the response surface is contradictory
			// upstream wire, never absorbable content.
			return nil, upstreamWireError(
				UpstreamMessages,
				http.StatusOK,
				fmt.Errorf("%s carries a request-only tool result block", path),
			)

		case anthropicmessages.ContentBlockTypeMCPToolListing:
			// The MCP connector's fetched tool list (mcp-client-2026-09-15): a
			// client pins a server's tools by sending this block back. It
			// carries no conversation content, and the CLIENT never requested
			// it — the proxy simply cannot carry provider tool-search state into
			// a client dialect. Recording it as a Note is the honest form: an
			// operator-refusable loss here would let a strict client policy
			// deny RESPONSES the client never asked about. The listing emits no
			// item, so keep the current message pointer: adjacent text blocks
			// stay in the SAME message item rather than becoming two turns.
			if err := report.Note(
				FeatureAnthropicToolChanges,
				path,
				"an MCP tool listing pins the provider's tool search state and cannot be reproduced in a client response",
			); err != nil {
				return nil, err
			}

		case anthropicmessages.ContentBlockTypeToolAddition,
			anthropicmessages.ContentBlockTypeToolRemoval:
			// A mid-conversation tool change is a REQUEST-side block. Finding
			// one on the response surface is contradictory wire, not a feature
			// to absorb.
			return nil, upstreamWireError(
				UpstreamMessages,
				http.StatusOK,
				fmt.Errorf("%s carries a request-only tool change block", path),
			)

		case anthropicmessages.ContentBlockTypeServerToolUse,
			anthropicmessages.ContentBlockTypeWebSearchToolResult,
			anthropicmessages.ContentBlockTypeCodeExecution,
			anthropicmessages.ContentBlockTypeCodeExecutionResult,
			anthropicmessages.ContentBlockTypeContainerUpload:
			message = nil
			if err := report.Lose(
				policy,
				FeatureAnthropicServerToolOutput,
				path,
				"server-side tool output cannot be reproduced in the client dialect",
			); err != nil {
				return nil, err
			}

		default:
			return nil, upstreamWireError(
				UpstreamMessages,
				http.StatusOK,
				fmt.Errorf("%s has unknown content block type %q", path, block.Type),
			)
		}
	}
	return items, nil
}

func derefString(value *string) string {
	if value == nil {
		return ""
	}
	return *value
}

// thinkingItems converts one thinking block: its text, where the operator shows
// provider reasoning, and the block itself, where envelopes carry it back.
func thinkingItems(
	block *anthropicmessages.ContentBlock,
	context *ExchangeContext,
	report *ConversionReport,
	path string,
) (shown, sealed CanonicalResponseItem, err error) {
	if text := derefString(block.Thinking); text != "" && context.Capabilities.ProviderReasoningThinking {
		shown = &CanonicalMessageItem{Role: CanonicalAssistant, Parts: []CanonicalPart{
			CanonicalThinkingPart{Text: text, Signature: SyntheticThinkingSignature},
		}}
		if err := report.Note(FeatureProviderReasoningText, path, providerThinkingShownDetail); err != nil {
			return nil, nil, err
		}
	}
	raw, err := json.Marshal(block)
	if err != nil {
		return nil, nil, err
	}
	if token, ok := context.sealReasoning(reasoningAnthropicBlock, raw); ok {
		sealed, err = canonicalSealedReasoning(context.IDs, token)
		return shown, sealed, err
	}
	return shown, nil, report.Lose(context.lossPolicy(), FeatureAuthenticatedThinking, path, authenticatedThinkingLostDetail)
}

const (
	providerThinkingShownDetail     = "the provider's thinking text is shown as the client's own reasoning form (provider_reasoning_thinking encoding)"
	authenticatedThinkingLostDetail = "the provider's authenticated thinking block cannot be reproduced for this client"
)
