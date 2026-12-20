package transcode

import (
	"bytes"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"fmt"

	"github.com/joeycumines/ai-concurrency-shaper/internal/transcode/wire"
	"github.com/joeycumines/ai-concurrency-shaper/internal/transcode/wire/anthropicmessages"
	"github.com/joeycumines/ai-concurrency-shaper/internal/transcode/wire/geminiinteractions"
)

// reasoningFamily names what a sealed artifact is, and so which dialect can
// replay it. It is the renderer-level family, not a wire kind: the v2 records
// carry the structured ReplayRecordKind instead.
type reasoningFamily string

const (
	reasoningAnthropicBlock  reasoningFamily = "anthropic_block"  // a thinking or redacted_thinking block
	reasoningResponsesItem   reasoningFamily = "responses_item"   // a reasoning item with encrypted_content
	reasoningGeminiPart      reasoningFamily = "gemini_part"      // a signed content part
	reasoningGeminiCall      reasoningFamily = "gemini_call"      // the signature of one function call
	reasoningInteractionStep reasoningFamily = "interaction_step" // a signed thought step
	// reasoningAnthropicCompaction is a server-side compaction block: an
	// Anthropic artifact a later turn replays.
	reasoningAnthropicCompaction reasoningFamily = "anthropic_compaction"
	// reasoningResponsesCompaction is a server-side compaction item of a
	// Responses upstream.
	reasoningResponsesCompaction reasoningFamily = "responses_compaction"
	// reasoningResponsesMessagePhase is the per-message Responses output phase.
	reasoningResponsesMessagePhase reasoningFamily = "responses_message_phase"
	// reasoningInteractionsStepSignature is a Cloud step signature on a call or
	// result step, anchored by step type and id.
	reasoningInteractionsStepSignature reasoningFamily = "interaction_step_signature"
	// reasoningChatReasoningText is a chat upstream's assistant reasoning text.
	reasoningChatReasoningText reasoningFamily = "chat_reasoning_text"
	// reasoningChatReasoningDetails is a chat upstream's structured reasoning
	// array, sealed as one canonical document.
	reasoningChatReasoningDetails reasoningFamily = "chat_reasoning_details"
	// reasoningChatExtraContentSignature is a Gemini-compat thought signature.
	reasoningChatExtraContentSignature reasoningFamily = "chat_extra_content_signature"
	// reasoningInteractionProviderStep is a built-in provider step sealed whole,
	// anchored by step type and id.
	reasoningInteractionProviderStep reasoningFamily = "interaction_provider_step"
)

// geminiSignature is the artifact of a signed Gemini part or call.
type geminiSignature struct {
	Signature  string  `json:"sig"`
	Text       *string `json:"text,omitempty"`
	Thought    bool    `json:"thought,omitempty"`
	CallID     string  `json:"call,omitempty"`
	Namespace  string  `json:"namespace,omitempty"`
	Function   string  `json:"function,omitempty"`
	ArgsSHA256 string  `json:"args_sha256,omitempty"`

	// TextInContent marks text already emitted as ordinary client content.
	// Replay consumes that copy before restoring this signed part, so its
	// signature stays on the original text without duplicating the answer.
	TextInContent bool `json:"visible,omitempty"`

	// InlineData is the base64 payload of a signed inline part and
	// InlineMimeType its media type, carried so the part restores exactly.
	InlineData     string `json:"inline,omitempty"`
	InlineMimeType string `json:"inline_mime,omitempty"`
}

// CanonicalReasoning is opaque reasoning at its place in an assistant turn. A
// decoder sets Token; resolveReasoning replaces it with the artifact, for the
// renderer of the dialect that issued it.
type CanonicalReasoning struct {
	Token          string
	Kind           reasoningFamily
	Data           []byte
	GeminiPosition *geminiCarrierPosition
}

func (CanonicalReasoning) isCanonicalPart() {}

// geminiCallSignature is a restored function-call signature, applied to the
// call with the matching id.
type geminiCallSignature struct {
	Key       GeminiSignatureKey
	Signature string
}

// inlineDataSHA256 hashes an inline payload, decoding base64 when valid so a
// re-spelled encoding of the same bytes hashes the same.
func inlineDataSHA256(data string) string {
	// Every RFC 4648 spelling of the same bytes hashes the same.
	raw := []byte(nil)
	for _, encoding := range []*base64.Encoding{
		base64.StdEncoding, base64.RawStdEncoding, base64.URLEncoding, base64.RawURLEncoding,
	} {
		if decoded, err := encoding.DecodeString(data); err == nil {
			raw = decoded
			break
		}
	}
	if raw == nil {
		raw = []byte(data)
	}
	sum := sha256.Sum256(raw)
	return hex.EncodeToString(sum[:])
}

// sealReasoning packs one artifact into a v2 replay unit and seals it.
func (c *ExchangeContext) sealReasoning(family reasoningFamily, data []byte) (token string, ok bool) {
	return c.sealReasoningPaired(family, data, nil)
}

// sealReasoningPaired seals one artifact with explicit anchor metadata.
func (c *ExchangeContext) sealReasoningPaired(family reasoningFamily, data []byte, pairedItemIDs []string) (token string, ok bool) {
	unit, err := replayUnitFromArtifact(family, data)
	if err != nil {
		return "", false
	}
	unit.Anchor.PairedItemIDs = pairedItemIDs
	return c.sealReasoningUnits(nil, unit)
}

// replayUnitFromArtifact converts one vendor artifact into its structured
// replay record. Opaque base64 strings are unpacked with their exact encoding
// tag so restoration is bit-exact.
func replayUnitFromArtifact(family reasoningFamily, data []byte) (ReplayUnit, error) {
	unit := ReplayUnit{Provenance: ProvenanceUpstreamIssued}
	switch family {
	case reasoningAnthropicBlock:
		var block struct {
			Type      string `json:"type"`
			Thinking  string `json:"thinking"`
			Signature string `json:"signature"`
			Data      string `json:"data"`
		}
		if err := json.Unmarshal(data, &block); err != nil {
			return unit, fmt.Errorf("anthropic reasoning block: %w", err)
		}
		switch block.Type {
		case "thinking":
			unit.Kind = ReplayAnthropicThinking
			unit.setField(1, EnvelopeEncodingUTF8, []byte(block.Thinking))
			if block.Signature != "" {
				tag, raw := UnpackOpaqueString(block.Signature)
				unit.setField(2, tag, raw)
			}
		case "redacted_thinking":
			unit.Kind = ReplayAnthropicRedactedThinking
			tag, raw := UnpackOpaqueString(block.Data)
			unit.setField(1, tag, raw)
		default:
			return unit, fmt.Errorf("anthropic reasoning block of type %q", block.Type)
		}

	case reasoningResponsesItem:
		meta, encrypted, err := splitResponsesReasoningItem(data)
		if err != nil {
			return unit, err
		}
		unit.Kind = ReplayResponsesReasoning
		var identity struct {
			ID string `json:"id"`
		}
		if err := json.Unmarshal(meta, &identity); err != nil {
			return unit, err
		}
		unit.Anchor.ItemID = identity.ID
		unit.setField(1, EnvelopeEncodingUTF8, meta)
		tag, raw := UnpackOpaqueString(encrypted)
		unit.setField(2, tag, raw)

	case reasoningGeminiPart, reasoningGeminiCall:
		var signed geminiSignature
		if err := json.Unmarshal(data, &signed); err != nil {
			return unit, fmt.Errorf("gemini signature: %w", err)
		}
		tag, raw := UnpackOpaqueString(signed.Signature)
		if family == reasoningGeminiCall {
			unit.Kind = ReplayGeminiCallSignature
			unit.Anchor.CallID = signed.CallID
			unit.Anchor.Namespace = signed.Namespace
			unit.Anchor.FnName = signed.Function
			unit.Anchor.ArgsSHA256 = signed.ArgsSHA256
		} else {
			unit.Kind = ReplayGeminiSignedPart
			unit.Anchor.Thought = signed.Thought
			unit.Anchor.TextInContent = signed.TextInContent
			if signed.Text != nil {
				unit.Anchor.HasText = true
				unit.setField(2, EnvelopeEncodingUTF8, []byte(*signed.Text))
			}
			if signed.InlineData != "" {
				unit.Anchor.InlineSHA256 = inlineDataSHA256(signed.InlineData)
				inline, err := json.Marshal(map[string]string{"mime": signed.InlineMimeType, "data": signed.InlineData})
				if err != nil {
					return unit, err
				}
				unit.setField(3, EnvelopeEncodingUTF8, inline)
			}
		}
		unit.setField(1, tag, raw)

	case reasoningChatExtraContentSignature:
		var record struct {
			Signature string `json:"signature"`
			Level     string `json:"level"`
		}
		if err := json.Unmarshal(data, &record); err != nil {
			return unit, fmt.Errorf("chat extra content signature: %w", err)
		}
		unit.Kind = ReplayChatExtraContentSignature
		tag, raw := UnpackOpaqueString(record.Signature)
		unit.setField(1, tag, raw)
		unit.setField(2, EnvelopeEncodingUTF8, []byte(record.Level))

	case reasoningChatReasoningDetails:
		unit.Kind = ReplayChatReasoningDetails
		unit.setField(1, EnvelopeEncodingUTF8, data)

	case reasoningChatReasoningText:
		var record struct {
			Text        string `json:"text"`
			SourceField string `json:"source_field"`
		}
		if err := json.Unmarshal(data, &record); err != nil {
			return unit, fmt.Errorf("chat reasoning text: %w", err)
		}
		unit.Kind = ReplayChatReasoningText
		unit.setField(1, EnvelopeEncodingUTF8, []byte(record.Text))
		unit.setField(2, EnvelopeEncodingUTF8, []byte(record.SourceField))

	case reasoningInteractionProviderStep:
		var probe struct {
			Type   string `json:"type"`
			ID     string `json:"id"`
			CallID string `json:"call_id"`
		}
		if err := json.Unmarshal(data, &probe); err != nil {
			return unit, fmt.Errorf("interactions provider step: %w", err)
		}
		unit.Kind = ReplayInteractionsProviderStep
		unit.Anchor.StepType = probe.Type
		unit.Anchor.StepID = probe.ID
		if unit.Anchor.StepID == "" {
			unit.Anchor.StepID = probe.CallID
		}
		unit.setField(1, EnvelopeEncodingUTF8, data)

	case reasoningInteractionsStepSignature:
		var record struct {
			StepType  string `json:"step_type"`
			StepID    string `json:"step_id"`
			Signature string `json:"signature"`
		}
		if err := json.Unmarshal(data, &record); err != nil {
			return unit, fmt.Errorf("interactions step signature: %w", err)
		}
		unit.Kind = ReplayInteractionsStepSignature
		unit.Anchor.StepType = record.StepType
		unit.Anchor.StepID = record.StepID
		tag, raw := UnpackOpaqueString(record.Signature)
		unit.setField(1, tag, raw)

	case reasoningResponsesMessagePhase:
		var record struct {
			Ordinal int    `json:"ordinal"`
			Phase   string `json:"phase"`
		}
		if err := json.Unmarshal(data, &record); err != nil {
			return unit, fmt.Errorf("responses message phase: %w", err)
		}
		unit.Kind = ReplayResponsesMessagePhase
		ordinal := record.Ordinal
		unit.Anchor.MsgOrdinal = &ordinal
		unit.setField(1, EnvelopeEncodingUTF8, []byte(record.Phase))

	case reasoningResponsesCompaction:
		var item struct {
			ID               string `json:"id"`
			EncryptedContent string `json:"encrypted_content"`
		}
		if err := json.Unmarshal(data, &item); err != nil {
			return unit, fmt.Errorf("responses compaction item: %w", err)
		}
		unit.Kind = ReplayResponsesCompaction
		unit.Anchor.CompactionMode = "server"
		if item.ID != "" {
			unit.setField(1, EnvelopeEncodingUTF8, []byte(item.ID))
		}
		tag, raw := UnpackOpaqueString(item.EncryptedContent)
		unit.setField(2, tag, raw)

	case reasoningAnthropicCompaction:
		var block anthropicmessages.ContentBlock
		if err := json.Unmarshal(data, &block); err != nil {
			return unit, fmt.Errorf("anthropic compaction block: %w", err)
		}
		unit.Kind = ReplayAnthropicCompaction
		unit.Anchor.CompactionMode = "server"
		// An absent content member encodes JSON null; it is never coerced to
		// the empty string.
		if trimmed := bytes.TrimSpace(block.CompactionContent); len(trimmed) > 0 && !bytes.Equal(trimmed, []byte("null")) {
			var content string
			if err := json.Unmarshal(trimmed, &content); err != nil {
				return unit, fmt.Errorf("anthropic compaction content: %w", err)
			}
			unit.setField(1, EnvelopeEncodingUTF8, []byte(content))
		}
		if block.EncryptedContent != nil {
			tag, raw := UnpackOpaqueString(*block.EncryptedContent)
			unit.setField(2, tag, raw)
		}
		if block.Signature != nil {
			tag, raw := UnpackOpaqueString(*block.Signature)
			unit.setField(3, tag, raw)
		}

	case reasoningInteractionStep:
		var step struct {
			Signature string                       `json:"signature"`
			Summary   []geminiinteractions.Content `json:"summary"`
		}
		if err := json.Unmarshal(data, &step); err != nil {
			return unit, fmt.Errorf("interaction thought step: %w", err)
		}
		unit.Kind = ReplayInteractionsThoughtStep
		tag, raw := UnpackOpaqueString(step.Signature)
		unit.setField(1, tag, raw)
		if len(step.Summary) > 0 {
			summary, err := json.Marshal(step.Summary)
			if err != nil {
				return unit, err
			}
			unit.setField(2, EnvelopeEncodingUTF8, summary)
		}

	default:
		return unit, fmt.Errorf("unknown reasoning family %q", family)
	}
	return unit, nil
}

// splitResponsesReasoningItem separates one reasoning item into its metadata
// (everything except encrypted_content, canonically encoded) and its encrypted
// content string.
func splitResponsesReasoningItem(data []byte) (meta []byte, encrypted string, err error) {
	var item map[string]json.RawMessage
	if err := json.Unmarshal(data, &item); err != nil {
		return nil, "", fmt.Errorf("responses reasoning item: %w", err)
	}
	raw, ok := item["encrypted_content"]
	if !ok {
		return nil, "", fmt.Errorf("responses reasoning item has no encrypted_content")
	}
	if err := json.Unmarshal(raw, &encrypted); err != nil {
		return nil, "", fmt.Errorf("responses reasoning item encrypted_content: %w", err)
	}
	delete(item, "encrypted_content")
	encoded, err := json.Marshal(item)
	if err != nil {
		return nil, "", err
	}
	canonical, err := CanonicalJSON(encoded)
	if err != nil {
		return nil, "", err
	}
	return canonical, encrypted, nil
}

// restoreReasoningUnits expands one opened bundle into canonical parts.
// Function-call signatures are returned separately, keyed by call identity, so the
// caller can attach each to its call; no unit is ever discarded.
func restoreReasoningUnits(units []ReplayUnit) ([]CanonicalPart, map[GeminiSignatureKey]string, error) {
	parts := make([]CanonicalPart, 0, len(units))
	var signatures map[GeminiSignatureKey]string
	for _, unit := range units {
		artifact, family, call, err := artifactFromReplayUnit(unit)
		if err != nil {
			return nil, nil, err
		}
		if call != nil {
			if signatures == nil {
				signatures = make(map[GeminiSignatureKey]string)
			}
			mergeGeminiSignature(signatures, call.Key, call.Signature)
			continue
		}
		restored := CanonicalReasoning{Kind: family, Data: artifact}
		if unit.Anchor.GeminiTextBytes != nil {
			restored.GeminiPosition = &geminiCarrierPosition{TextBytes: *unit.Anchor.GeminiTextBytes, Calls: *unit.Anchor.GeminiCalls}
		}
		parts = append(parts, restored)
	}
	return parts, signatures, nil
}

// artifactFromReplayUnit rebuilds the vendor artifact a renderer consumes.
func artifactFromReplayUnit(unit ReplayUnit) (data []byte, family reasoningFamily, call *geminiCallSignature, err error) {
	switch unit.Kind {
	case ReplayAnthropicThinking:
		thinking, _ := unit.field(1)
		block := map[string]any{"type": "thinking", "thinking": string(thinking)}
		if signature, tag := unit.field(2); len(signature) > 0 {
			packed, packErr := PackOpaqueString(tag, signature)
			if packErr != nil {
				return nil, "", nil, packErr
			}
			block["signature"] = packed
		}
		encoded, err := json.Marshal(block)
		return encoded, reasoningAnthropicBlock, nil, err

	case ReplayAnthropicRedactedThinking:
		redacted, tag := unit.field(1)
		packed, packErr := PackOpaqueString(tag, redacted)
		if packErr != nil {
			return nil, "", nil, packErr
		}
		encoded, err := json.Marshal(map[string]any{"type": "redacted_thinking", "data": packed})
		return encoded, reasoningAnthropicBlock, nil, err

	case ReplayResponsesReasoning:
		meta, _ := unit.field(1)
		encrypted, tag := unit.field(2)
		var item map[string]json.RawMessage
		if err := json.Unmarshal(meta, &item); err != nil {
			return nil, "", nil, fmt.Errorf("responses reasoning item meta: %w", err)
		}
		packed, packErr := PackOpaqueString(tag, encrypted)
		if packErr != nil {
			return nil, "", nil, packErr
		}
		encoded, err := json.Marshal(packed)
		if err != nil {
			return nil, "", nil, err
		}
		item["encrypted_content"] = encoded
		if len(unit.Anchor.PairedItemIDs) > 0 {
			// The renderer applies these to the following replayed items and
			// strips the member before emitting the reasoning input.
			paired, pairedErr := json.Marshal(unit.Anchor.PairedItemIDs)
			if pairedErr != nil {
				return nil, "", nil, pairedErr
			}
			item["paired_item_ids"] = paired
		}
		full, err := json.Marshal(item)
		return full, reasoningResponsesItem, nil, err

	case ReplayGeminiSignedPart:
		signature, tag := unit.field(1)
		packed, packErr := PackOpaqueString(tag, signature)
		if packErr != nil {
			return nil, "", nil, packErr
		}
		signed := geminiSignature{Signature: packed, Thought: unit.Anchor.Thought, TextInContent: unit.Anchor.TextInContent}
		if inline, _ := unit.field(3); inline != nil {
			var carried struct {
				Mime string `json:"mime"`
				Data string `json:"data"`
			}
			if err := json.Unmarshal(inline, &carried); err != nil {
				return nil, "", nil, err
			}
			signed.InlineData, signed.InlineMimeType = carried.Data, carried.Mime
		}
		if text, _ := unit.field(2); unit.Anchor.HasText {
			value := string(text)
			signed.Text = &value
		}
		encoded, err := json.Marshal(signed)
		return encoded, reasoningGeminiPart, nil, err

	case ReplayGeminiCallSignature:
		signature, tag := unit.field(1)
		packed, packErr := PackOpaqueString(tag, signature)
		if packErr != nil {
			return nil, "", nil, packErr
		}
		return nil, "", &geminiCallSignature{Key: GeminiSignatureKey{CallID: unit.Anchor.CallID, Namespace: unit.Anchor.Namespace, Function: unit.Anchor.FnName, ArgsSHA256: unit.Anchor.ArgsSHA256}, Signature: packed}, nil

	case ReplayChatExtraContentSignature:
		signature, tag := unit.field(1)
		level, _ := unit.field(2)
		packed, packErr := PackOpaqueString(tag, signature)
		if packErr != nil {
			return nil, "", nil, packErr
		}
		encoded, err := json.Marshal(map[string]string{
			"level": string(level), "call_id": unit.Anchor.CallID, "signature": packed,
			"namespace": unit.Anchor.Namespace, "fn_name": unit.Anchor.FnName, "args_sha256": unit.Anchor.ArgsSHA256,
		})
		return encoded, reasoningChatExtraContentSignature, nil, err

	case ReplayChatReasoningDetails:
		details, _ := unit.field(1)
		if details == nil {
			return nil, "", nil, errEnvelopeMalformed
		}
		return append([]byte(nil), details...), reasoningChatReasoningDetails, nil, nil

	case ReplayChatReasoningText:
		text, _ := unit.field(1)
		sourceField, _ := unit.field(2)
		encoded, err := json.Marshal(map[string]string{"text": string(text), "source_field": string(sourceField)})
		return encoded, reasoningChatReasoningText, nil, err

	case ReplayInteractionsProviderStep:
		raw, _ := unit.field(1)
		if raw == nil {
			return nil, "", nil, errEnvelopeMalformed
		}
		return append([]byte(nil), raw...), reasoningInteractionProviderStep, nil, nil

	case ReplayInteractionsStepSignature:
		signature, tag := unit.field(1)
		packed, packErr := PackOpaqueString(tag, signature)
		if packErr != nil {
			return nil, "", nil, packErr
		}
		encoded, err := json.Marshal(map[string]any{
			"step_type": unit.Anchor.StepType,
			"step_id":   unit.Anchor.StepID,
			"signature": packed,
		})
		return encoded, reasoningInteractionsStepSignature, nil, err

	case ReplayResponsesMessagePhase:
		phase, _ := unit.field(1)
		ordinal := 0
		if unit.Anchor.MsgOrdinal != nil {
			ordinal = *unit.Anchor.MsgOrdinal
		}
		encoded, err := json.Marshal(map[string]any{"ordinal": ordinal, "phase": string(phase)})
		return encoded, reasoningResponsesMessagePhase, nil, err

	case ReplayResponsesCompaction:
		item := map[string]any{"type": "compaction"}
		if id, _ := unit.field(1); id != nil {
			item["id"] = string(id)
		}
		encrypted, tag := unit.field(2)
		if encrypted == nil {
			return nil, "", nil, errEnvelopeMalformed
		}
		packed, packErr := PackOpaqueString(tag, encrypted)
		if packErr != nil {
			return nil, "", nil, packErr
		}
		item["encrypted_content"] = packed
		encoded, err := json.Marshal(item)
		return encoded, reasoningResponsesCompaction, nil, err

	case ReplayAnthropicCompaction:
		block := map[string]any{"type": "compaction"}
		if content, _ := unit.field(1); content != nil {
			block["content"] = string(content)
		} else {
			block["content"] = nil
		}
		if encrypted, tag := unit.field(2); encrypted != nil {
			packed, packErr := PackOpaqueString(tag, encrypted)
			if packErr != nil {
				return nil, "", nil, packErr
			}
			block["encrypted_content"] = packed
		}
		if signature, tag := unit.field(3); signature != nil {
			packed, packErr := PackOpaqueString(tag, signature)
			if packErr != nil {
				return nil, "", nil, packErr
			}
			block["signature"] = packed
		}
		encoded, err := json.Marshal(block)
		return encoded, reasoningAnthropicCompaction, nil, err

	case ReplayInteractionsThoughtStep:
		signature, tag := unit.field(1)
		packed, packErr := PackOpaqueString(tag, signature)
		if packErr != nil {
			return nil, "", nil, packErr
		}
		step := map[string]any{"type": "thought", "signature": packed}
		if summary, _ := unit.field(2); len(summary) > 0 {
			var content []geminiinteractions.Content
			if err := json.Unmarshal(summary, &content); err != nil {
				return nil, "", nil, fmt.Errorf("interaction thought summary: %w", err)
			}
			step["summary"] = content
		}
		encoded, err := json.Marshal(step)
		return encoded, reasoningInteractionStep, nil, err

	default:
		return nil, "", nil, fmt.Errorf("unregistered reasoning record kind %d", unit.Kind)
	}
}

// sealMessagePhases gives every assistant message phase its own sealed
// carrier right after the message, so a non-Responses client can replay it and
// a Responses target can put the phase back on the matching message.
func sealMessagePhases(items []CanonicalResponseItem, context *ExchangeContext, report *ConversionReport) ([]CanonicalResponseItem, error) {
	out := make([]CanonicalResponseItem, 0, len(items))
	ordinal := 0
	for _, item := range items {
		message, ok := item.(*CanonicalMessageItem)
		if !ok || message.Role != CanonicalAssistant {
			out = append(out, item)
			continue
		}
		current := ordinal
		ordinal++
		out = append(out, item)
		if !message.Phase.Set {
			continue
		}
		artifact, err := json.Marshal(map[string]any{"ordinal": current, "phase": message.Phase.Value})
		if err != nil {
			return nil, err
		}
		token, sealed := context.sealReasoning(reasoningResponsesMessagePhase, artifact)
		if !sealed {
			if err := report.Lose(context.lossPolicy(), FeatureOutputPhase, fmt.Sprintf("output[].phase[%d]", current),
				"the message phase cannot be reproduced for this client"); err != nil {
				return nil, err
			}
			continue
		}
		// Observability Note, not a policy-gated loss: the phase crossed.
		if err := report.Note(FeatureOutputPhase, fmt.Sprintf("output[].phase[%d]", current),
			"the message phase was sealed into a replay carrier"); err != nil {
			return nil, err
		}
		carrier := sealedReasoningItem(context.IDs.New("rs_"), token)
		raw, err := json.Marshal(carrier)
		if err != nil {
			return nil, err
		}
		out = append(out, &CanonicalReasoningItem{Raw: raw})
	}
	return out, nil
}

// sealCompactionItems replaces every server-side compaction item with this
// exchange's sealed reasoning carrier, so the client only ever holds the
// envelope. A seal failure is the authenticated_thinking loss.
func sealCompactionItems(items []CanonicalResponseItem, context *ExchangeContext, report *ConversionReport) ([]CanonicalResponseItem, error) {
	out := make([]CanonicalResponseItem, 0, len(items))
	for _, item := range items {
		compaction, ok := item.(*CanonicalCompactionItem)
		if !ok {
			out = append(out, item)
			continue
		}
		raw, err := json.Marshal(map[string]any{
			"id":                compaction.ID,
			"type":              "compaction",
			"encrypted_content": compaction.EncryptedContent,
		})
		if err != nil {
			return nil, err
		}
		token, sealed := context.sealReasoning(reasoningResponsesCompaction, raw)
		if !sealed {
			if err := report.Lose(context.lossPolicy(), FeatureAuthenticatedThinking, "output[].compaction",
				"the provider's compaction item cannot be reproduced for this client"); err != nil {
				return nil, err
			}
			continue
		}
		item := sealedReasoningItem(context.IDs.New("rs_"), token)
		encoded, err := json.Marshal(item)
		if err != nil {
			return nil, err
		}
		out = append(out, &CanonicalReasoningItem{Raw: encoded})
	}
	return out, nil
}

// reasoningItemToken returns the envelope for a Responses reasoning item. An
// item built from another dialect already holds it; an item from a Responses
// upstream is sealed whole, because the upstream takes back the item it sent.
func (c *ExchangeContext) reasoningItemToken(item *ResponsesReasoningOutputItem, pairedItemIDs []string) (string, bool) {
	if encrypted := string(item.EncryptedContent); isReasoningEnvelope(encrypted) || c.hasDeferredGeminiCarrier(encrypted) {
		return encrypted, true
	} else if encrypted == "" {
		return "", false
	}
	raw, err := json.Marshal(item)
	if err != nil {
		return "", false
	}
	return c.sealReasoningPaired(reasoningResponsesItem, raw, pairedItemIDs)
}

// sealedReasoningItem is a reasoning item that holds only an envelope.
func sealedReasoningItem(id, token string) *ResponsesReasoningOutputItem {
	item := &ResponsesReasoningOutputItem{
		ID: id, Type: "reasoning", Status: ResponsesItemCompleted, Summary: []ResponsesReasoningSummary{},
	}
	item.EncryptedContent = wire.NullOmitString(token)
	return item
}

// isReasoningEnvelope reports whether a value is one this proxy sealed, or
// claims to be.
func isReasoningEnvelope(s string) bool {
	return ClassifyEnvelope(s, 0) != EnvelopeOutside
}

// mergeGeminiSignature marks conflicting authenticated signatures ambiguous.
// An empty value is a permanent miss for that identity within this turn.
func mergeGeminiSignature(signatures map[GeminiSignatureKey]string, key GeminiSignatureKey, sig string) {
	if existing, ok := signatures[key]; ok && existing != sig {
		signatures[key] = ""
		return
	}
	signatures[key] = sig
}
