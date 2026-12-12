package transcode

import (
	"encoding/json"
	"errors"
	"fmt"
	"net/http"

	"github.com/joeycumines/ai-concurrency-shaper/internal/transcode/wire"
	"github.com/joeycumines/ai-concurrency-shaper/internal/transcode/wire/anthropicmessages"
)

// validateAnthropicBlockDelta keeps the delta union consistent with the block
// that receives it. Thinking and server-tool arguments may be discarded under
// an approved loss, but their deltas still need the correct kind and payload.
// Blocks whose complete payload arrives in content_block_start accept no delta.
func validateAnthropicBlockDelta(
	kind anthropicmessages.ContentBlockType,
	delta anthropicmessages.StreamDelta,
) error {
	remaining := delta
	remaining.Type = ""
	var field string
	var present bool
	switch delta.Type {
	case anthropicmessages.StreamDeltaTypeTextDelta:
		switch kind {
		case anthropicmessages.ContentBlockTypeText,
			// A compaction block streams its visible content as text deltas.
			anthropicmessages.ContentBlockTypeCompaction:
			field, present = "text", delta.Text != nil
			remaining.Text = nil
		}
	case anthropicmessages.StreamDeltaTypeInputJSONDelta:
		switch kind {
		case anthropicmessages.ContentBlockTypeToolUse,
			anthropicmessages.ContentBlockTypeServerToolUse,
			anthropicmessages.ContentBlockTypeMCPToolUse,
			anthropicmessages.ContentBlockTypeCodeExecution:
			// code_execution is an admitted compatibility spelling for an
			// invocation; the documented API uses server_tool_use with that
			// name. Keep its argument deltas while checking their shape.
			field, present = "partial_json", delta.PartialJSON != nil
			remaining.PartialJSON = nil
		}
	case anthropicmessages.StreamDeltaTypeThinkingDelta:
		if kind == anthropicmessages.ContentBlockTypeThinking {
			field, present = "thinking", delta.Thinking != nil
			remaining.Thinking = nil
		}
	case anthropicmessages.StreamDeltaTypeSignatureDelta:
		if kind == anthropicmessages.ContentBlockTypeThinking ||
			kind == anthropicmessages.ContentBlockTypeCompaction {
			field, present = "signature", delta.Signature != nil
			remaining.Signature = nil
		}
	case anthropicmessages.StreamDeltaTypeCitationsDelta:
		if kind == anthropicmessages.ContentBlockTypeText {
			field, present = "citation", delta.Citation != nil
			remaining.Citation = nil
		}
	}
	if field == "" {
		return fmt.Errorf("anthropic delta type %q is not valid on a %q block", delta.Type, kind)
	}
	if !present {
		return fmt.Errorf("anthropic %s has no %s", delta.Type, field)
	}
	if remaining != (anthropicmessages.StreamDelta{}) {
		return fmt.Errorf("anthropic %s carries fields from another delta arm", delta.Type)
	}
	return nil
}

// decodeAnthropicStreamFrame decodes one upstream frame. The event envelope
// (including the message and usage objects) is the provider's
// subject-to-change surface, so it is decoded tolerantly: an unknown field
// such as usage.service_tier is skipped. Content stays strict: content blocks
// decode through their per-arm union decoder, and a content_block_delta's
// delta is decoded again strictly so an unknown field on content is still
// rejected. The SSE event name must match the JSON type when the frame names
// one.
func decodeAnthropicStreamFrame(frame SSEEvent) (anthropicmessages.StreamEvent, error) {
	var event anthropicmessages.StreamEvent
	data := trimJSONSpace(frame.Data)
	if err := wire.DecodeTolerant(data, &event); err != nil {
		return event, upstreamWireError(UpstreamMessages, http.StatusOK, err)
	}
	// Envelope extensions remain tolerant. Known payload members, however,
	// belong to particular event arms; accepting them elsewhere would silently
	// discard content before the block lifecycle can see it. Check presence
	// here as well as decoded values below so explicit null cannot mask a
	// contradictory arm.
	var raw map[string]json.RawMessage
	if err := json.Unmarshal(data, &raw); err != nil {
		return event, upstreamWireError(UpstreamMessages, http.StatusOK, err)
	}
	switch event.Type {
	case anthropicmessages.StreamEventTypeMessageStart:
		if event.Message != nil && event.Message.Usage != nil {
			if err := validateMessagesUsagePresence(raw["message"], "message.usage", true); err != nil {
				return event, upstreamWireError(UpstreamMessages, http.StatusOK, err)
			}
		}
	case anthropicmessages.StreamEventTypeMessageDelta:
		if event.Usage != nil {
			if err := validateMessagesUsagePresence(data, "usage", false); err != nil {
				return event, upstreamWireError(UpstreamMessages, http.StatusOK, err)
			}
		}
	}
	for field := range raw {
		if !anthropicEventFieldAllowed(event.Type, field) {
			return event, upstreamWireError(UpstreamMessages, http.StatusOK,
				fmt.Errorf("anthropic %s carries %s from another event arm", event.Type, field))
		}
	}
	if event.Type == anthropicmessages.StreamEventTypeContentBlockDelta && event.Delta != nil {
		if err := validateAnthropicDeltaFields(raw["delta"], event.Delta.Type); err != nil {
			return event, upstreamWireError(UpstreamMessages, http.StatusOK, fmt.Errorf("content_block_delta delta: %w", err))
		}
	}
	if event.Type == anthropicmessages.StreamEventTypeMessageDelta && event.Delta != nil {
		var fields map[string]json.RawMessage
		if err := json.Unmarshal(raw["delta"], &fields); err != nil {
			return event, upstreamWireError(UpstreamMessages, http.StatusOK, err)
		}
		for field := range fields {
			switch field {
			case "type", "text", "partial_json", "thinking", "signature", "citation":
				return event, upstreamWireError(UpstreamMessages, http.StatusOK,
					fmt.Errorf("anthropic message_delta carries content delta field %q", field))
			}
		}
	}
	if frame.Event != "" && frame.Event != string(event.Type) {
		return event, upstreamWireError(
			UpstreamMessages,
			http.StatusOK,
			fmt.Errorf("anthropic event name %q does not match its type %q", frame.Event, event.Type),
		)
	}
	return event, nil
}

// anthropicEventFieldAllowed restricts known payload fields to their event arm
// without rejecting unrelated provider extensions on the event envelope.
func anthropicEventFieldAllowed(kind anthropicmessages.StreamEventType, field string) bool {
	switch field {
	case "message":
		return kind == anthropicmessages.StreamEventTypeMessageStart
	case "index":
		return kind == anthropicmessages.StreamEventTypeContentBlockStart ||
			kind == anthropicmessages.StreamEventTypeContentBlockDelta ||
			kind == anthropicmessages.StreamEventTypeContentBlockStop
	case "content_block":
		return kind == anthropicmessages.StreamEventTypeContentBlockStart
	case "delta":
		return kind == anthropicmessages.StreamEventTypeContentBlockDelta ||
			kind == anthropicmessages.StreamEventTypeMessageDelta
	case "usage":
		return kind == anthropicmessages.StreamEventTypeMessageDelta
	case "error":
		return kind == anthropicmessages.StreamEventTypeError
	default:
		return true
	}
}

// validateAnthropicEventPayload also protects callers supplying decoded
// events directly. A message delta carries stop/usage metadata, never content
// fragments; unknown metadata is handled tolerantly by the wire decoder.
func validateAnthropicEventPayload(event anthropicmessages.StreamEvent) error {
	for _, field := range []struct {
		name    string
		present bool
	}{
		{"message", event.Message != nil},
		{"index", event.Index != nil},
		{"content_block", event.ContentBlock != nil},
		{"delta", event.Delta != nil},
		{"usage", event.Usage != nil},
		{"error", event.Error != nil},
	} {
		if field.present && !anthropicEventFieldAllowed(event.Type, field.name) {
			return fmt.Errorf("anthropic %s carries %s from another event arm", event.Type, field.name)
		}
	}
	if event.Type == anthropicmessages.StreamEventTypeMessageDelta && event.Delta != nil {
		remaining := *event.Delta
		remaining.StopReason, remaining.StopSequence = nil, nil
		if remaining != (anthropicmessages.StreamDelta{}) {
			return errors.New("anthropic message_delta carries content delta fields")
		}
	}
	return nil
}

// validateAnthropicDeltaFields decodes a content delta against its own arm.
// The broad StreamDelta struct also carries message_delta fields, so decoding
// against it alone would admit another arm's keys, including explicit nulls
// that a pointer-based semantic check cannot distinguish from absence.
func validateAnthropicDeltaFields(raw json.RawMessage, kind anthropicmessages.StreamDeltaType) error {
	switch kind {
	case anthropicmessages.StreamDeltaTypeTextDelta:
		var delta struct {
			Type anthropicmessages.StreamDeltaType `json:"type"`
			Text *string                           `json:"text"`
		}
		return wire.Decode(raw, &delta)
	case anthropicmessages.StreamDeltaTypeInputJSONDelta:
		var delta struct {
			Type        anthropicmessages.StreamDeltaType `json:"type"`
			PartialJSON *string                           `json:"partial_json"`
		}
		return wire.Decode(raw, &delta)
	case anthropicmessages.StreamDeltaTypeThinkingDelta:
		var delta struct {
			Type     anthropicmessages.StreamDeltaType `json:"type"`
			Thinking *string                           `json:"thinking"`
		}
		return wire.Decode(raw, &delta)
	case anthropicmessages.StreamDeltaTypeSignatureDelta:
		var delta struct {
			Type      anthropicmessages.StreamDeltaType `json:"type"`
			Signature *string                           `json:"signature"`
		}
		return wire.Decode(raw, &delta)
	case anthropicmessages.StreamDeltaTypeCitationsDelta:
		var delta struct {
			Type     anthropicmessages.StreamDeltaType `json:"type"`
			Citation *anthropicmessages.TextCitation   `json:"citation"`
		}
		return wire.Decode(raw, &delta)
	default:
		return fmt.Errorf("unknown anthropic content delta type %q", kind)
	}
}
