package transcode

import (
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"slices"

	"github.com/joeycumines/ai-concurrency-shaper/internal/transcode/wire"
	"github.com/joeycumines/ai-concurrency-shaper/internal/transcode/wire/anthropicmessages"
)

// DecodeMessagesRequest decodes an Anthropic Messages request body into the
// canonical IR.
func DecodeMessagesRequest(
	body []byte,
	policy LossPolicy,
) (DecodeResult, error) {
	var envelope anthropicmessages.Request
	if err := wire.Decode(body, &envelope); err != nil {
		return DecodeResult{}, fmt.Errorf("messages request: %w", messagesDecodeError(body, err))
	}
	if envelope.Model == "" {
		return DecodeResult{}, errors.New("messages request model is empty")
	}
	if envelope.MaxTokens <= 0 {
		return DecodeResult{}, errors.New("messages request max_tokens must be positive")
	}
	// Validate source relationships before any loss can discard the evidence:
	// tool kind conflicts, role/placement, and inline cache controls belong to
	// the client contract. The source slices remain intact, so every later
	// decision retains its original message and block coordinates.
	inlineTools, err := validateMessagesToolChanges(&envelope)
	if err != nil {
		return DecodeResult{}, err
	}

	var result DecodeResult
	result.Request.ClientModel = envelope.Model
	result.Request.MaxOutputTokens = &envelope.MaxTokens
	result.Request.Temperature = envelope.Temperature
	result.Request.TopP = envelope.TopP
	result.Request.StopSequences = envelope.StopSequences
	metadata, err := strMap(envelope.Metadata)
	if err != nil {
		return DecodeResult{}, err
	}
	result.Request.Metadata = metadata
	if envelope.Stream != nil {
		result.StreamSet = true
		result.Request.Stream = *envelope.Stream
	}

	// top_k is a sampling cutoff the Messages target carries natively, so the
	// decoder (which has no target) stores it: deciding the loss here would
	// destroy a value another target can reproduce, and top_k is not a default
	// loss, so a default deployment would refuse the request outright. The
	// Chat and Responses renderers record the loss because THEIR wire has no
	// such field. A NEGATIVE cutoff is malformed by the API's own contract, so
	// it is rejected at this boundary rather than forwarded (zero is the
	// documented "no cutoff" value and is carried).
	if envelope.TopK != nil && *envelope.TopK < 0 {
		return DecodeResult{}, fmt.Errorf("messages top_k must not be negative, got %d", *envelope.TopK)
	}
	result.Request.TopK = envelope.TopK

	// Neither context management nor an output control (effort, task_budget)
	// has a target representation, so each present one is an explicit
	// loss/reject decision. The output format does, and is carried.
	if envelope.ContextManagement != nil {
		if err := result.Report.Lose(
			policy,
			FeatureAnthropicControls,
			"context_management",
			"context_management is a server-side conversation control the target cannot reproduce",
		); err != nil {
			return DecodeResult{}, err
		}
	}
	// The safeguard classifiers run on the Anthropic server. A transcoded
	// target cannot run them, and the client context is vendor-owned opaque
	// data the proxy never interprets, so the field is modelled as a
	// loss-gated feature rather than an unmodeled unknown field. It is
	// refused by default (in the client's field-path wording so Claude Code
	// falls back to its local classifier); operators who accept dropping it
	// approve anthropic_safeguards explicitly.
	if len(envelope.Safeguards) > 0 {
		if err := result.Report.Lose(
			policy,
			FeatureAnthropicSafeguards,
			"safeguards",
			"the server-side safeguard classifiers cannot run on the target and are dropped",
		); err != nil {
			// The field is understood; only the loss is unapproved. Keep the
			// client's recovery contract by wording the refusal from the
			// field path, and keep the real reason plus the remedy.
			return DecodeResult{}, &messagesFieldRefusal{
				path: "safeguards",
				message: fmt.Sprintf(
					"the server-side safeguard classifiers cannot run on the target and the %s loss is not approved (approve with -transcode-allow-loss %s)",
					FeatureAnthropicSafeguards,
					FeatureAnthropicSafeguards,
				),
				cause: err,
			}
		}
	}
	for _, name := range slices.Sorted(maps.Keys(envelope.OutputConfig)) {
		raw := envelope.OutputConfig[name]
		if string(raw) == "null" {
			continue
		}
		if name == "format" {
			var format anthropicmessages.OutputFormat
			if err := wire.Decode(raw, &format); err != nil {
				return DecodeResult{}, fmt.Errorf("output_config.format: %w", err)
			}
			if format.Type != "json_schema" {
				return DecodeResult{}, fmt.Errorf("output_config.format type %q is not supported", format.Type)
			}
			if _, err := wire.JSONObject(string(format.Schema)); err != nil {
				return DecodeResult{}, errors.New("output_config.format.schema must be a JSON object")
			}
			result.Request.StructuredOutput = &CanonicalStructuredOutput{Name: "response", Schema: format.Schema, Strict: true}
			continue
		}
		if err := result.Report.Lose(
			policy,
			FeatureAnthropicControls,
			"output_config."+name,
			"this output control has no representation in the target request",
		); err != nil {
			return DecodeResult{}, err
		}
	}

	// cache_control is the Anthropic prompt-cache marker real clients attach
	// to text blocks, tools, and the system prompt. It is a pure performance
	// hint with no semantic content and no portable equivalent, so it is a
	// sanctioned observable elision — one deduped note per exchange, never a
	// policy gate and never a silent drop.
	cacheControlNoted := false
	noteCacheControl := func() error {
		if cacheControlNoted {
			return nil
		}
		if err := result.Report.Note(
			FeatureAnthropicControls,
			"cache_control",
			"cache_control performance hints are not forwarded (chat upstreams cache automatically)",
		); err != nil {
			return err
		}
		cacheControlNoted = true
		return nil
	}
	if envelope.System != nil {
		for _, block := range envelope.System.ContentBlocks {
			if block.CacheControl != nil {
				if err := noteCacheControl(); err != nil {
					return DecodeResult{}, err
				}
			}
		}
	}
	deferNoted := false
	eagerNoted := false
	noteToolHints := func(tool anthropicmessages.Tool) error {
		if tool.CacheControl != nil {
			if err := noteCacheControl(); err != nil {
				return err
			}
		}
		if tool.DeferLoading != nil && *tool.DeferLoading && !deferNoted {
			deferNoted = true
			if err := result.Report.Note(
				FeatureAnthropicControls,
				"tools[].defer_loading",
				"deferred tool loading needs Anthropic server-side tool search; deferred tools are sent eagerly",
			); err != nil {
				return err
			}
		}
		if tool.EagerInputStreaming != nil && *tool.EagerInputStreaming && !eagerNoted {
			eagerNoted = true
			if err := result.Report.Note(
				FeatureAnthropicControls,
				"tools[].eager_input_streaming",
				"fine-grained tool input streaming has no representation in the target; the tool is sent without it",
			); err != nil {
				return err
			}
		}
		return nil
	}
	for _, tool := range envelope.Tools {
		if err := noteToolHints(tool); err != nil {
			return DecodeResult{}, err
		}
	}
	for _, inline := range inlineTools {
		if err := noteToolHints(inline.tool); err != nil {
			return DecodeResult{}, err
		}
	}
	// Blocks nest one level: tool_result content carries its own block
	// array, and the marker is legal on those nested blocks too, so the
	// scan walks the nested content of every top-level block.
	var contentBlocksCarryCacheControl func(blocks []anthropicmessages.ContentBlock) error
	contentBlocksCarryCacheControl = func(blocks []anthropicmessages.ContentBlock) error {
		for _, block := range blocks {
			if block.CacheControl != nil {
				if err := noteCacheControl(); err != nil {
					return err
				}
			}
			if block.Content != nil {
				if err := contentBlocksCarryCacheControl(block.Content.ContentBlocks); err != nil {
					return err
				}
			}
		}
		return nil
	}
	for _, message := range envelope.Messages {
		if err := contentBlocksCarryCacheControl(message.Content.ContentBlocks); err != nil {
			return DecodeResult{}, err
		}
	}

	// Citations on text blocks are an Anthropic feature (replayed conversation
	// history, document context, or web search citations) that the target
	// request cannot reproduce natively: an approved loss drops the citations
	// structure observably while preserving the text content losslessly.
	var scanCitations func(blocks []anthropicmessages.ContentBlock, pathPrefix string) error
	scanCitations = func(blocks []anthropicmessages.ContentBlock, pathPrefix string) error {
		for i, block := range blocks {
			blockPath := fmt.Sprintf("%s[%d]", pathPrefix, i)
			if len(block.Citations) > 0 {
				if err := result.Report.Lose(
					policy,
					FeatureRequestCitations,
					blockPath+".citations",
					"request citations on text blocks cannot be reproduced in the target request",
				); err != nil {
					return err
				}
			}
			if block.Content != nil {
				if err := scanCitations(block.Content.ContentBlocks, blockPath+".content"); err != nil {
					return err
				}
			}
		}
		return nil
	}
	if envelope.System != nil {
		if err := scanCitations(envelope.System.ContentBlocks, "system"); err != nil {
			return DecodeResult{}, err
		}
	}
	for i, message := range envelope.Messages {
		if err := scanCitations(message.Content.ContentBlocks, fmt.Sprintf("messages[%d].content", i)); err != nil {
			return DecodeResult{}, err
		}
	}

	// Thinking configuration. The contract has four arms —
	// enabled={type,budget_tokens,display?}, disabled={type},
	// between_tools={type}, adaptive={type,display?} — and display's enum is
	// summarized|omitted|updates, the last gated upstream by the
	// Anthropic-Beta member thinking-display-updates-2026-08-18 that
	// claude-cli 2.x sends. Every member is validated per arm, so a
	// cross-type member is a malformed request rather than silently ignored,
	// and no spelling outside the enum is treated as a legal "absent"
	// (absence is the field being omitted). The strict wire decode already
	// rejected unknown fields inside the object.
	if envelope.Thinking != nil {
		thinking := &CanonicalThinking{Type: envelope.Thinking.Type}
		switch envelope.Thinking.Type {
		case "enabled", "disabled", "between_tools", "adaptive":
		default:
			return DecodeResult{}, fmt.Errorf(
				"messages thinking type %q is invalid (want enabled, disabled, between_tools, or adaptive)",
				envelope.Thinking.Type,
			)
		}
		if envelope.Thinking.Display != nil {
			switch display := *envelope.Thinking.Display; display {
			case "summarized", "omitted", "updates":
				thinking.Display = display
			default:
				return DecodeResult{}, fmt.Errorf(
					"messages thinking display %q is invalid (want summarized, omitted, or updates)",
					display,
				)
			}
		}
		switch envelope.Thinking.Type {
		case "enabled":
			if envelope.Thinking.BudgetTokens == nil {
				return DecodeResult{}, errors.New(
					"messages thinking type enabled requires budget_tokens",
				)
			}
			if *envelope.Thinking.BudgetTokens <= 0 {
				return DecodeResult{}, errors.New(
					"messages thinking budget_tokens must be positive",
				)
			}
			thinking.BudgetTokens = envelope.Thinking.BudgetTokens
		case "disabled":
			// disabled turns thinking off outright, so there is nothing to
			// display.
			if thinking.Display != "" {
				return DecodeResult{}, errors.New(
					"messages thinking type disabled cannot carry display (there is nothing to display)",
				)
			}
		case "between_tools":
			// The lowest setting on Claude Sonnet 5.5: it turns off up-front
			// thinking and accepts no other field at all.
			if thinking.Display != "" {
				return DecodeResult{}, errors.New(
					"messages thinking type between_tools cannot carry display (it accepts no other field)",
				)
			}
		}
		if envelope.Thinking.BlockBinding != nil {
			// The wire union already restricts block_binding to the enabled and
			// adaptive arms.
			thinking.BlockBinding = envelope.Thinking.BlockBinding.PrefixMismatchBehavior
		}
		// budget_tokens belongs to the enabled arm alone; accepting it on
		// another arm would silently tolerate a contradictory union member.
		if envelope.Thinking.Type != "enabled" && envelope.Thinking.BudgetTokens != nil {
			return DecodeResult{}, fmt.Errorf(
				"messages thinking type %s cannot carry budget_tokens (it belongs to enabled)",
				envelope.Thinking.Type,
			)
		}
		// The Messages target carries display natively, so the decoder (which
		// has no target) stores it; each other target records the
		// request_reasoning loss for the preference it cannot reproduce.
		result.Request.Thinking = thinking
	}

	// A target has one global tool list. Resolve every definition against the
	// original source registry before rendering conversation content, retaining
	// one report decision per inline definition and its actual source path.
	if err := normalizeMessagesTools(envelope.Tools, inlineTools, policy, &result); err != nil {
		return DecodeResult{}, err
	}

	// System prompt becomes a system turn. The empty-part synthesis below is
	// shared with the messages[] loop: a system prompt whose blocks were all
	// scrubbed (marker-signature thinking), moved to artifacts (authenticated
	// thinking), or dropped under an approved server-tool loss leaves zero
	// parts, and canonical validation refuses a turn with no content. Keeping
	// the turn with an empty text part preserves the boundary while leaving the
	// artifact and loss decisions to the gates that own them.
	if envelope.System != nil {
		if err := envelope.System.Validate(); err != nil {
			return DecodeResult{}, fmt.Errorf("messages system: %w", err)
		}
		parts, err := anthropicContentToCanonical(*envelope.System, "system", policy, &result.Report, &result.Request.Artifacts)
		if err != nil {
			return DecodeResult{}, fmt.Errorf("messages system: %w", err)
		}
		if len(parts) == 0 && len(envelope.System.ContentBlocks) > 0 {
			parts = []CanonicalPart{CanonicalText{Text: ""}}
		}
		result.Request.Turns = append(result.Request.Turns, CanonicalTurn{
			Role:  CanonicalSystem,
			Parts: parts,
		})
	}

	// Conversation messages. The modern Anthropic wire admits inline
	// system-role messages alongside user/assistant turns; they map to the
	// canonical system role like the top-level system field.
	for i, message := range envelope.Messages {
		if err := message.Validate(); err != nil {
			return DecodeResult{}, fmt.Errorf("messages[%d]: %w", i, err)
		}
		var role CanonicalRole
		switch message.Role {
		case AnthropicMessageRoleUser:
			role = CanonicalUser
		case AnthropicMessageRoleAssistant:
			role = CanonicalAssistant
		case AnthropicMessageRoleSystem:
			role = CanonicalSystem
		default:
			return DecodeResult{}, fmt.Errorf(
				"messages[%d]: unknown anthropic message role %q",
				i,
				message.Role,
			)
		}
		parts, err := anthropicContentToCanonical(message.Content, fmt.Sprintf("messages[%d].content", i), policy, &result.Report, &result.Request.Artifacts)
		if err != nil {
			return DecodeResult{}, fmt.Errorf("messages[%d]: %w", i, err)
		}
		if len(parts) == 0 && len(message.Content.ContentBlocks) > 0 {
			// Availability controls and replayed MCP listings carry only provider
			// state. Their explicit decisions account for the omission; inventing
			// an empty text part would create conversation content. Other scrubbed
			// messages retain the established empty-part boundary encoding.
			if !carriesOnlyToolState(message.Content.ContentBlocks) {
				parts = []CanonicalPart{CanonicalText{Text: ""}}
			}
		} else if len(parts) == 0 && len(message.Content.ContentBlocks) == 0 &&
			message.Content.ContentStr == nil {
			return DecodeResult{}, fmt.Errorf("messages[%d]: content array is empty", i)
		}

		if len(parts) > 0 {
			result.Request.Turns = append(result.Request.Turns, CanonicalTurn{
				Role:  role,
				Parts: parts,
			})
		}
	}

	// Tool choice: Anthropic "auto"/"none"/"any"/named tool, reconciled
	// against the surviving tools so a dangling reference never reaches a
	// renderer.
	if envelope.ToolChoice != nil {
		choice, err := canonicalizeAnthropicToolChoice(
			*envelope.ToolChoice,
			&result.Request,
		)
		if err != nil {
			return DecodeResult{}, err
		}
		choice, err = reconcileToolChoice(
			choice,
			len(envelope.Tools),
			&result.Request,
			&result.Report,
			FeatureAnthropicServerTools,
		)
		if err != nil {
			return DecodeResult{}, err
		}
		result.Request.ToolChoice = choice
	}

	return result, nil
}

type canonicalJSONNumber struct {
	sign     string
	digits   string
	exponent string
}

// anthropicContentToCanonical maps Anthropic message content (string or
// blocks) to canonical parts.
func anthropicContentToCanonical(
	content AnthropicContent,
	path string,
	policy LossPolicy,
	report *ConversionReport,
	artifacts *SourceArtifacts,
) ([]CanonicalPart, error) {
	if content.ContentStr != nil {
		return []CanonicalPart{CanonicalText{Text: *content.ContentStr}}, nil
	}
	var parts []CanonicalPart
	for i, block := range content.ContentBlocks {
		blockPath := fmt.Sprintf("%s[%d]", path, i)
		if err := block.Validate(); err != nil {
			return nil, fmt.Errorf("content block %d: %w", i, err)
		}
		switch block.Type {
		case AnthropicContentBlockTypeText:
			parts = append(parts, CanonicalText{Text: *block.Text})

		case AnthropicContentBlockTypeImage:
			if block.Source == nil {
				return nil, fmt.Errorf("content block %d: image has no source", i)
			}
			parts = append(parts, CanonicalImage{
				MediaType: block.Source.MediaType,
				URL:       block.Source.URL,
				Base64:    block.Source.Data,
			})

		case AnthropicContentBlockTypeDocument:
			if block.Source == nil {
				return nil, fmt.Errorf("content block %d: document has no source", i)
			}
			parts = append(parts, CanonicalDocument{
				MediaType: block.Source.MediaType,
				URL:       block.Source.URL,
				Base64:    block.Source.Data,
			})

		case AnthropicContentBlockTypeToolUse:
			if _, err := decodeJSONObject(string(block.Input)); err != nil {
				return nil, fmt.Errorf("content block %d: tool_use input: %w", i, err)
			}
			if block.Caller != nil && block.Caller.Type != anthropicmessages.ToolCallerDirect {
				if err := report.Lose(
					policy,
					FeatureAnthropicServerTools,
					blockPath+".caller",
					"the server-side code that issued the call cannot be reproduced",
				); err != nil {
					return nil, err
				}
			}
			parts = append(parts, CanonicalFunctionCall{
				CallID:    *block.ID,
				Name:      *block.Name,
				Arguments: block.Input,
			})

		case AnthropicContentBlockTypeToolResult:
			resultParts, err := anthropicContentToCanonical(
				*block.Content,
				blockPath+".content",
				policy,
				report,
				artifacts,
			)
			if err != nil {
				return nil, fmt.Errorf("content block %d: tool_result: %w", i, err)
			}
			isError := block.IsError != nil && *block.IsError
			parts = append(parts, CanonicalFunctionResult{
				CallID:  *block.ToolUseID,
				IsError: isError,
				Parts:   resultParts,
			})

		case AnthropicContentBlockTypeThinking,
			AnthropicContentBlockTypeRedactedThinking:
			// REQUEST SCRUBBING (operator-adjudicated design, 2026-09-07):
			// a thinking block whose signature is the proxy's own marker
			// (SyntheticThinkingSignature) is a block this proxy synthesized
			// on a previous response. It is scrubbed here — dropped before
			// artifact capture, never counted under authenticated_thinking,
			// and never forwarded to any upstream — so the synthetic
			// signature can never reach a provider that validates
			// signatures. Non-marker thinking blocks are source-authenticated
			// artifacts and keep the existing behavior below.
			if block.Type == AnthropicContentBlockTypeThinking &&
				block.Signature != nil &&
				*block.Signature == SyntheticThinkingSignature {
				continue
			}
			if block.Type == AnthropicContentBlockTypeThinking && block.Signature != nil && isReasoningEnvelope(*block.Signature) {
				parts = append(parts, CanonicalReasoning{Token: *block.Signature})
				continue
			}
			// Thinking blocks are source-authenticated artifacts. They may
			// pass through unchanged only to a Messages target; crossing
			// protocols is decided by RequirePortableArtifacts.
			raw, err := json.Marshal(block)
			if err != nil {
				return nil, fmt.Errorf("content block %d: %w", i, err)
			}
			artifacts.AnthropicThinkingBlocks = append(
				artifacts.AnthropicThinkingBlocks,
				raw,
			)

		case AnthropicContentBlockTypeCompaction:
			// A compaction block the proxy sealed carries its envelope in the
			// signature; a native (non-proxy) one is a vendor artifact that
			// only a Messages target could carry.
			if block.Signature != nil && isReasoningEnvelope(*block.Signature) {
				parts = append(parts, CanonicalReasoning{Token: *block.Signature})
				continue
			}
			raw, err := json.Marshal(block)
			if err != nil {
				return nil, fmt.Errorf("content block %d: %w", i, err)
			}
			artifacts.AnthropicThinkingBlocks = append(artifacts.AnthropicThinkingBlocks, raw)

		case AnthropicContentBlockTypeMCPToolUse:
			// MCP tools are client-side tools under a server spelling:
			// the fields are identical to tool_use, so the mapping is 1:1
			// with no loss key.
			if _, err := decodeJSONObject(string(block.Input)); err != nil {
				return nil, fmt.Errorf("content block %d: mcp_tool_use input: %w", i, err)
			}
			parts = append(parts, CanonicalFunctionCall{
				CallID:    *block.ID,
				Name:      *block.Name,
				Arguments: block.Input,
			})

		case AnthropicContentBlockTypeMCPToolResult:
			resultParts, err := anthropicContentToCanonical(
				*block.Content,
				blockPath+".content",
				policy,
				report,
				artifacts,
			)
			if err != nil {
				return nil, fmt.Errorf("content block %d: mcp_tool_result: %w", i, err)
			}
			isError := block.IsError != nil && *block.IsError
			parts = append(parts, CanonicalFunctionResult{
				CallID:  *block.ToolUseID,
				IsError: isError,
				Parts:   resultParts,
			})

		case AnthropicContentBlockTypeToolAddition,
			AnthropicContentBlockTypeToolRemoval:
			// A mid-conversation tool change: the block alters which tools the
			// model is offered from this point onward. It contributes no
			// conversation content, so it produces no canonical part; its only
			// honest fate on a target with one global tool list is the
			// anthropic_tool_changes decision. Definitions have already been
			// normalized without filtering this source slice; skip only their
			// content contribution so subsequent block paths stay unchanged.
			if block.Tool.Type == anthropicmessages.ToolChangeTypeDefinition {
				continue
			}
			if err := report.Lose(
				policy,
				FeatureAnthropicToolChanges,
				blockPath,
				fmt.Sprintf(
					"the %q mid-conversation tool change cannot keep its availability timing in a chat request",
					string(block.Type),
				),
			); err != nil {
				return nil, err
			}

		case AnthropicContentBlockTypeMCPToolListing:
			// Replayed listings are client-supplied provider state. Unlike an
			// unsolicited response listing, losing this request state is a
			// policy decision. A listing contributes no conversation text; a
			// listing-only assistant message is omitted with the state.
			if err := report.Lose(policy, FeatureAnthropicToolChanges, blockPath,
				"the replayed MCP tool listing pins provider tools; its provider-only state is dropped, and no conversation turn is invented when the message contains only listings"); err != nil {
				return nil, err
			}

		case AnthropicContentBlockTypeToolReference:
			// Deferred tools are sent eagerly (noted on the tools), so the
			// definition the reference loads is already there. Which tool it
			// was is the tool's answer to the model and is kept as text.
			if err := report.Note(
				FeatureAnthropicControls,
				blockPath,
				"the tool reference is carried as text; its definition is sent with the request's tools",
			); err != nil {
				return nil, err
			}
			parts = append(parts, CanonicalText{Text: "Tool loaded: " + *block.ToolName})

		case AnthropicContentBlockTypeServerToolUse,
			AnthropicContentBlockTypeWebSearchToolResult,
			AnthropicContentBlockTypeCodeExecution,
			AnthropicContentBlockTypeCodeExecutionResult,
			AnthropicContentBlockTypeContainerUpload:
			// Server-executed content a chat upstream cannot express: a
			// fabricated CanonicalFunctionCall would dangle with no
			// upstream executor and corrupt tool pairing, so the only
			// honest outcomes are a keyed drop or a keyed rejection.
			if err := report.Lose(
				policy,
				FeatureAnthropicServerTools,
				blockPath,
				fmt.Sprintf(
					"the %q server-side block cannot be reproduced in a chat request",
					string(block.Type),
				),
			); err != nil {
				return nil, err
			}

		default:
			return nil, fmt.Errorf("content block %d: unknown type %q", i, block.Type)
		}
	}
	return parts, nil
}

// strMap converts a map with any value type to a string map. Messages
// metadata values are strings on the wire; any other value is an error
// (never silently dropped).
func strMap(m map[string]any) (map[string]string, error) {
	if m == nil {
		return nil, nil
	}
	out := make(map[string]string, len(m))
	for key, value := range m {
		s, ok := value.(string)
		if !ok {
			return nil, fmt.Errorf("metadata field %q must be a string", key)
		}
		out[key] = s
	}
	return out, nil
}
