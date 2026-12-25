package transcode

import (
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"strings"
	"time"

	"github.com/joeycumines/ai-concurrency-shaper/internal/transcode/wire/anthropicmessages"
	"github.com/joeycumines/ai-concurrency-shaper/internal/transcode/wire/openairesponses"
)

// anthropicUpstreamResponsesStreamState converts Anthropic Messages stream
// events into typed Responses events, for a Responses client or for the Gemini
// client state to consume.
// Visible content is announced as output items. Closed items retain their
// announcement indices even when content blocks overlap.
// Discarded blocks retain their kind and lifecycle state: omitting their
// payload does not permit an invalid delta or an unclosed block. The Gemini
// state also validates the emitted sequence with the Responses lifecycle
// machine, so an ordering defect fails the stream instead of reaching the client.
//
// Usage is reported only after message_start and a message_delta carried
// accounting. Optional cumulative fields retain their latest reported values;
// without either object, the final renderer receives unknown usage.
type anthropicUpstreamResponsesStreamState struct {
	responseID string
	model      string
	createdAt  float64
	policy     LossPolicy
	report     ConversionReport
	budget     streamBudget

	// ctx names the client's tools and carries opaque reasoning; echo is the
	// request of a Responses client, whose envelopes return it.
	ctx  *ExchangeContext
	echo *ResponsesRequestEcho

	started       bool
	stopped       bool
	sequence      int64
	output        []ResponsesOutputItem // slots reserved at announcement, filled on closure
	blocks        map[int64]*anthropicStreamBlock
	usage         *anthropicmessages.Usage
	sawUsageDelta bool
	stopReason    anthropicmessages.StopReason
	sawStopValue  bool
	// The content phase ends at the first message_delta, including one that
	// carries only usage metadata. Later metadata cannot reopen content.
	contentPhaseEnded bool
	// startStopReason records a stop reason already present on the
	// message_start envelope. Start metadata is authoritative: a later
	// terminal under a different reason contradicts it and is malformed
	// wire, so the refusal cannot be silently discarded by a success.
	startStopReason   *anthropicmessages.StopReason
	sawStartStopValue bool
	// streamError latches the first failure of any kind: an upstream error
	// event, a refused conversion, any error the conversion returns. Every
	// later call and FinalizeEOF propagate it, so a failed stream can never
	// report a clean terminal.
	streamError error
	// authenticatedThinkingLossRecorded, serverToolsLossRecorded and
	// toolChangesLossRecorded gate the losses for content blocks a Gemini
	// stream cannot carry to once per stream: a provider may repeat the same
	// kind of block many times.
	authenticatedThinkingLossRecorded bool
	serverToolsLossRecorded           bool
	toolChangesLossRecorded           bool
}

// anthropicStreamBlock tracks every content block until the stream ends. A
// visible block retains its output identity and accumulated text or arguments.
// An ignored block retains only its kind and closure; the same lifecycle checks
// apply even though it contributes no client-visible output.
type anthropicStreamBlock struct {
	kind        anthropicmessages.ContentBlockType
	ignored     bool
	outputIndex int64
	itemID      string
	callID      string
	name        string
	namespace   string
	text        strings.Builder
	args        strings.Builder
	signature   strings.Builder
	// signed records that a signature member was received, even an empty
	// one, so an unsigned block replays with the member absent.
	signed   bool
	redacted string
	// encrypted is the compaction payload; compactionContent retains the raw
	// content member so null and absent stay distinct, and contentStreamed
	// marks text deltas that supersede it.
	encrypted         string
	compactionContent json.RawMessage
	contentStreamed   bool
	shown             bool // thinking text is streamed as a reasoning summary
	summarized        bool // its summary part was announced
	closed            bool
}

// wireError types a stream failure as an upstream wire error, so a budget
// violation caused by the upstream's stream is classified as an upstream
// fault rather than a local conversion failure.
func (s *anthropicUpstreamResponsesStreamState) wireError(err error) error {
	return upstreamWireError(UpstreamMessages, http.StatusOK, err)
}

func newAnthropicUpstreamResponsesStreamState(
	responseID string,
	model string,
	policy LossPolicy,
) *anthropicUpstreamResponsesStreamState {
	return &anthropicUpstreamResponsesStreamState{
		responseID: responseID,
		model:      model,
		createdAt:  float64(time.Now().Unix()),
		policy:     policy,
		budget:     newStreamBudget(),
		blocks:     make(map[int64]*anthropicStreamBlock),
	}
}

// Convert processes one decoded Anthropic event into zero or more typed
// Responses events. The first failure of any kind latches: every later call
// propagates it, so a stream that failed can never report a clean terminal.
func (s *anthropicUpstreamResponsesStreamState) Convert(
	event anthropicmessages.StreamEvent,
) ([]ResponsesSSEEvent, error) {
	if s.streamError != nil {
		return nil, s.streamError
	}
	events, err := s.convertEvent(event)
	if err != nil {
		s.streamError = err
		return nil, err
	}
	return events, nil
}

// convertEvent converts one event, leaving failure latching to Convert.
func (s *anthropicUpstreamResponsesStreamState) convertEvent(
	event anthropicmessages.StreamEvent,
) ([]ResponsesSSEEvent, error) {
	if s.stopped {
		return nil, upstreamWireError(
			UpstreamMessages,
			http.StatusOK,
			fmt.Errorf("anthropic stream event %q after the stream ended", event.Type),
		)
	}
	if err := s.budget.addEvent(); err != nil {
		return nil, s.wireError(err)
	}
	if err := validateAnthropicEventPayload(event); err != nil {
		return nil, s.wireError(err)
	}
	switch event.Type {
	case anthropicmessages.StreamEventTypeMessageStart:
		return s.messageStart(event)
	case anthropicmessages.StreamEventTypeContentBlockStart:
		return s.blockStart(event)
	case anthropicmessages.StreamEventTypeContentBlockDelta:
		return s.blockDelta(event)
	case anthropicmessages.StreamEventTypeContentBlockStop:
		return s.blockStop(event)
	case anthropicmessages.StreamEventTypeMessageDelta:
		return s.messageDelta(event)
	case anthropicmessages.StreamEventTypeMessageStop:
		return s.messageStop()
	case anthropicmessages.StreamEventTypePing:
		return nil, nil
	case anthropicmessages.StreamEventTypeError:
		if event.Error == nil {
			return nil, upstreamWireError(
				UpstreamMessages,
				http.StatusOK,
				errors.New("anthropic error event has no error object"),
			)
		}
		message := event.Error.Message
		if message == "" {
			message = fmt.Sprintf(
				"the upstream sent an error event (type %s)", event.Error.Type,
			)
		}
		s.stopped = true
		// The error event returns the client-visible error event with a nil
		// error, so it latches itself; the wrapper never sees it.
		s.streamError = upstreamStreamFailure(message)
		return []ResponsesSSEEvent{ResponseErrorEvent{
			Type:           "error",
			SequenceNumber: s.nextSequence(),
			Code:           event.Error.Type,
			Message:        message,
		}}, nil
	default:
		return nil, upstreamWireError(
			UpstreamMessages,
			http.StatusOK,
			fmt.Errorf("anthropic stream event type %q is unknown", event.Type),
		)
	}
}

func (s *anthropicUpstreamResponsesStreamState) messageStart(
	event anthropicmessages.StreamEvent,
) ([]ResponsesSSEEvent, error) {
	if s.started {
		return nil, upstreamWireError(
			UpstreamMessages,
			http.StatusOK,
			errors.New("anthropic message_start repeated"),
		)
	}
	if event.Message == nil {
		return nil, upstreamWireError(
			UpstreamMessages,
			http.StatusOK,
			errors.New("anthropic message_start has no message"),
		)
	}
	if err := noteUpstreamTransformations(s.ctx, &s.report, TransformationDialectMessages, "message_start.input_transformations", event.Message.InputTransformations); err != nil {
		return nil, err
	}
	if len(event.Message.Content) > 0 {
		return nil, s.wireError(errors.New("anthropic message_start carries content; content must arrive through content_block events"))
	}
	s.started = true
	if event.Message.Usage != nil {
		usage := *event.Message.Usage
		s.usage = &usage
	}
	if event.Message.StopReason != nil {
		reason := *event.Message.StopReason
		s.startStopReason = &reason
		s.sawStartStopValue = true
	}
	events := []ResponsesSSEEvent{ResponseCreatedEvent{
		Type:           "response.created",
		SequenceNumber: s.nextSequence(),
		Response:       s.envelope("in_progress", nil, nil),
	}}
	if s.echo != nil {
		events = append(events, openairesponses.InProgressEvent{
			Type: "response.in_progress", SequenceNumber: s.nextSequence(),
			Response: s.envelope("in_progress", nil, nil),
		})
	}
	return events, nil
}

func (s *anthropicUpstreamResponsesStreamState) blockStart(
	event anthropicmessages.StreamEvent,
) ([]ResponsesSSEEvent, error) {
	if err := s.requireOpenable(event); err != nil {
		return nil, err
	}
	index := int64(*event.Index)
	block := event.ContentBlock
	switch block.Type {
	case anthropicmessages.ContentBlockTypeText:
		if len(block.Citations) > 0 {
			return nil, &UnrepresentableError{
				Protocol: "messages",
				Path:     "content_block.citations",
				Detail:   "text citations have no form in the client dialect",
			}
		}
		if err := s.budget.addItem(); err != nil {
			return nil, s.wireError(err)
		}
		if err := s.budget.addPart(); err != nil {
			return nil, s.wireError(err)
		}
		tracked := &anthropicStreamBlock{kind: block.Type}
		tracked.itemID, tracked.outputIndex = s.allocateOutput("msg_")
		s.blocks[index] = tracked
		events := []ResponsesSSEEvent{
			ResponseOutputItemAddedEvent{
				Type:           "response.output_item.added",
				SequenceNumber: s.nextSequence(),
				OutputIndex:    tracked.outputIndex,
				Item: &ResponsesOutputMessage{
					ID: tracked.itemID, Type: "message", Role: "assistant",
					Status: ResponsesItemInProgress, Content: ResponsesOutputContentParts{},
				},
			},
			ResponseContentPartAddedEvent{
				Type:           "response.content_part.added",
				SequenceNumber: s.nextSequence(),
				ItemID:         tracked.itemID,
				OutputIndex:    tracked.outputIndex,
				ContentIndex:   0,
				Part: &ResponsesStreamOutputTextPart{
					Type: "output_text", Text: "", Annotations: []ResponsesAnnotation{},
				},
			},
		}
		if text := derefString(block.Text); text != "" {
			delta, err := s.textDelta(tracked, text)
			if err != nil {
				return nil, err
			}
			events = append(events, delta)
		}
		return events, nil

	case anthropicmessages.ContentBlockTypeCompaction:
		if err := s.budget.addStateEntries(1); err != nil {
			return nil, s.wireError(err)
		}
		tracked := &anthropicStreamBlock{kind: block.Type}
		if block.EncryptedContent != nil {
			tracked.encrypted = *block.EncryptedContent
			if err := s.budget.addSemanticBytes(int64(len(tracked.encrypted))); err != nil {
				return nil, s.wireError(err)
			}
		}
		if len(block.CompactionContent) > 0 {
			tracked.compactionContent = append(json.RawMessage(nil), block.CompactionContent...)
			var content string
			if err := json.Unmarshal(block.CompactionContent, &content); err == nil {
				if err := s.budget.addSemanticBytes(int64(len(content))); err != nil {
					return nil, s.wireError(err)
				}
				tracked.text.WriteString(content)
			}
		}
		if block.Signature != nil {
			if err := s.signatureDelta(tracked, *block.Signature); err != nil {
				return nil, err
			}
		}
		s.blocks[index] = tracked
		return nil, nil

	case anthropicmessages.ContentBlockTypeToolUse,
		anthropicmessages.ContentBlockTypeMCPToolUse:
		// mcp_tool_use starts exactly like tool_use (client-side call
		// under a server spelling); server_name has no client-dialect
		// form and is dropped without a loss decision.
		if input := strings.TrimSpace(string(block.Input)); input != "" && input != "{}" {
			return nil, upstreamWireError(
				UpstreamMessages,
				http.StatusOK,
				errors.New("anthropic tool_use start carries input; arguments must arrive as input_json_delta"),
			)
		}
		if err := s.budget.addItem(); err != nil {
			return nil, s.wireError(err)
		}
		if err := s.budget.addToolCall(); err != nil {
			return nil, s.wireError(err)
		}
		callID := derefString(block.ID)
		name, namespace := s.ctx.toolNames().clientCallName(derefString(block.Name))
		// The call identity is repeated in the done events and the terminal
		// envelope, so it is retained semantic state like the arguments.
		if err := s.budget.addSemanticBytes(int64(len(callID) + len(name) + len(namespace))); err != nil {
			return nil, s.wireError(err)
		}
		tracked := &anthropicStreamBlock{
			kind:      block.Type,
			callID:    callID,
			name:      name,
			namespace: namespace,
		}
		tracked.itemID, tracked.outputIndex = s.allocateOutput("fc_")
		s.blocks[index] = tracked
		return []ResponsesSSEEvent{ResponseOutputItemAddedEvent{
			Type:           "response.output_item.added",
			SequenceNumber: s.nextSequence(),
			OutputIndex:    tracked.outputIndex,
			Item: &ResponsesFunctionCallOutputItem{
				ID: tracked.itemID, Type: "function_call", Status: ResponsesItemInProgress,
				CallID: tracked.callID, Name: tracked.name, Namespace: tracked.namespace, Arguments: "",
			},
		}}, nil

	case anthropicmessages.ContentBlockTypeThinking,
		anthropicmessages.ContentBlockTypeRedactedThinking:
		if err := s.budget.addStateEntries(1); err != nil {
			return nil, s.wireError(err)
		}
		tracked := &anthropicStreamBlock{
			kind:     block.Type,
			redacted: derefString(block.Data),
			shown:    s.ctx != nil && s.ctx.Capabilities.ProviderReasoningThinking,
		}
		s.blocks[index] = tracked
		if !s.ctx.sealsReasoning() {
			if err := s.loseAuthenticatedThinking(); err != nil {
				return nil, err
			}
		}
		if !tracked.shown && !s.ctx.sealsReasoning() {
			// Discarded: nothing of it is retained, so nothing is charged.
			tracked.ignored, tracked.redacted = true, ""
			return nil, nil
		}
		if err := s.budget.addSemanticBytes(int64(len(tracked.redacted))); err != nil {
			return nil, s.wireError(err)
		}
		if block.Signature != nil {
			if err := s.signatureDelta(tracked, *block.Signature); err != nil {
				return nil, err
			}
		}
		return s.thinkingDelta(tracked, derefString(block.Thinking))

	case anthropicmessages.ContentBlockTypeMCPToolListing:
		// The MCP connector's fetched tool list (mcp-client-2026-09-15). It
		// pins provider-side tool-search state, carries no conversation
		// content, and was never requested by the client, so the omission is a
		// Note rather than an operator-refusable loss.
		if err := s.budget.addStateEntries(1); err != nil {
			return nil, s.wireError(err)
		}
		if !s.toolChangesLossRecorded {
			s.toolChangesLossRecorded = true
			if err := s.report.Note(
				FeatureAnthropicToolChanges,
				"content_block",
				"an MCP tool listing pins the provider's tool search state and cannot be reproduced in a client stream",
			); err != nil {
				return nil, err
			}
		}
		s.blocks[index] = &anthropicStreamBlock{kind: block.Type, ignored: true}
		return nil, nil

	case anthropicmessages.ContentBlockTypeToolAddition,
		anthropicmessages.ContentBlockTypeToolRemoval:
		// Request-only blocks: their presence on the response surface is
		// contradictory upstream wire, never a feature to absorb.
		return nil, s.wireError(fmt.Errorf(
			"content block %d is a request-only tool change block", index,
		))

	case anthropicmessages.ContentBlockTypeMCPToolResult:
		// A tool result is request-surface content; on the response
		// surface it is contradictory upstream wire.
		return nil, s.wireError(fmt.Errorf(
			"content block %d is a request-only tool result block", index,
		))

	case anthropicmessages.ContentBlockTypeServerToolUse,
		anthropicmessages.ContentBlockTypeWebSearchToolResult,
		anthropicmessages.ContentBlockTypeCodeExecution,
		anthropicmessages.ContentBlockTypeCodeExecutionResult,
		anthropicmessages.ContentBlockTypeContainerUpload:
		if err := s.budget.addStateEntries(1); err != nil {
			return nil, s.wireError(err)
		}
		if !s.serverToolsLossRecorded {
			s.serverToolsLossRecorded = true
			if err := s.report.Lose(
				s.policy,
				FeatureAnthropicServerToolOutput,
				"content_block",
				"server-side tool output cannot be reproduced in the client dialect",
			); err != nil {
				return nil, err
			}
		}
		s.blocks[index] = &anthropicStreamBlock{kind: block.Type, ignored: true}
		return nil, nil

	default:
		return nil, upstreamWireError(
			UpstreamMessages,
			http.StatusOK,
			fmt.Errorf("anthropic content block type %q is unknown", block.Type),
		)
	}
}

// requireOpenable checks the preconditions shared by block starts: the stream
// has begun, the event names a block index, the block is present, and the
// index is not reused.
func (s *anthropicUpstreamResponsesStreamState) requireOpenable(event anthropicmessages.StreamEvent) error {
	if !s.started {
		return upstreamWireError(UpstreamMessages, http.StatusOK, errors.New("anthropic content block before message_start"))
	}
	if s.contentPhaseEnded {
		return s.wireError(errors.New("anthropic content block after message_delta"))
	}
	if event.Index == nil || event.ContentBlock == nil {
		return upstreamWireError(UpstreamMessages, http.StatusOK, errors.New("anthropic content_block_start has no index or block"))
	}
	index := int64(*event.Index)
	if index < 0 {
		return s.wireError(fmt.Errorf("anthropic content block index %d is negative", index))
	}
	if _, reused := s.blocks[index]; reused {
		return upstreamWireError(UpstreamMessages, http.StatusOK, fmt.Errorf("anthropic content block index %d reused", index))
	}
	return nil
}

func (s *anthropicUpstreamResponsesStreamState) blockDelta(
	event anthropicmessages.StreamEvent,
) ([]ResponsesSSEEvent, error) {
	if !s.started {
		return nil, upstreamWireError(UpstreamMessages, http.StatusOK, errors.New("anthropic content delta before message_start"))
	}
	if s.contentPhaseEnded {
		return nil, s.wireError(errors.New("anthropic content delta after message_delta"))
	}
	if event.Index == nil || event.Delta == nil {
		return nil, upstreamWireError(UpstreamMessages, http.StatusOK, errors.New("anthropic content_block_delta has no index or delta"))
	}
	index := int64(*event.Index)
	tracked, ok := s.blocks[index]
	if !ok || tracked.closed {
		return nil, upstreamWireError(UpstreamMessages, http.StatusOK, fmt.Errorf("anthropic delta for unopened block %d", index))
	}
	delta := event.Delta
	if err := validateAnthropicBlockDelta(tracked.kind, *delta); err != nil {
		return nil, s.wireError(fmt.Errorf("content block %d: %w", index, err))
	}
	if tracked.ignored {
		// The frame/event bounds apply to discarded deltas. Their payloads
		// are not retained, so they consume no accumulated semantic bytes.
		return nil, nil
	}
	switch delta.Type {
	case anthropicmessages.StreamDeltaTypeTextDelta:
		if tracked.kind == anthropicmessages.ContentBlockTypeCompaction {
			text := derefString(delta.Text)
			if err := s.budget.addSemanticBytes(int64(len(text))); err != nil {
				return nil, s.wireError(err)
			}
			tracked.text.WriteString(text)
			tracked.contentStreamed = true
			return nil, nil
		}
		out, err := s.textDelta(tracked, derefString(delta.Text))
		if err != nil {
			return nil, err
		}
		return []ResponsesSSEEvent{out}, nil

	case anthropicmessages.StreamDeltaTypeInputJSONDelta:
		partial := derefString(delta.PartialJSON)
		if err := s.budget.addSemanticBytes(int64(len(partial))); err != nil {
			return nil, s.wireError(err)
		}
		tracked.args.WriteString(partial)
		return []ResponsesSSEEvent{ResponseFunctionCallArgumentsDeltaEvent{
			Type:           "response.function_call_arguments.delta",
			SequenceNumber: s.nextSequence(),
			ItemID:         tracked.itemID,
			OutputIndex:    tracked.outputIndex,
			Delta:          partial,
		}}, nil

	case anthropicmessages.StreamDeltaTypeThinkingDelta:
		return s.thinkingDelta(tracked, derefString(delta.Thinking))

	case anthropicmessages.StreamDeltaTypeSignatureDelta:
		return nil, s.signatureDelta(tracked, derefString(delta.Signature))

	case anthropicmessages.StreamDeltaTypeCitationsDelta:
		return nil, &UnrepresentableError{
			Protocol: "messages",
			Path:     "content_block_delta.citation",
			Detail:   "text citations have no form in the client dialect",
		}

	default:
		return nil, upstreamWireError(
			UpstreamMessages,
			http.StatusOK,
			fmt.Errorf("anthropic delta type %q is not valid on a visible block", delta.Type),
		)
	}
}

// textDelta records one text fragment and returns its delta event.
func (s *anthropicUpstreamResponsesStreamState) textDelta(
	tracked *anthropicStreamBlock,
	text string,
) (ResponsesSSEEvent, error) {
	if err := s.budget.addSemanticBytes(int64(len(text))); err != nil {
		return nil, s.wireError(err)
	}
	tracked.text.WriteString(text)
	return ResponseTextDeltaEvent{
		Type:           "response.output_text.delta",
		SequenceNumber: s.nextSequence(),
		ItemID:         tracked.itemID,
		OutputIndex:    tracked.outputIndex,
		ContentIndex:   0,
		Delta:          text,
		Logprobs:       []ResponsesTextLogprob{},
	}, nil
}

func (s *anthropicUpstreamResponsesStreamState) blockStop(
	event anthropicmessages.StreamEvent,
) ([]ResponsesSSEEvent, error) {
	if !s.started {
		return nil, upstreamWireError(UpstreamMessages, http.StatusOK, errors.New("anthropic content_block_stop before message_start"))
	}
	if s.contentPhaseEnded {
		return nil, s.wireError(errors.New("anthropic content_block_stop after message_delta"))
	}
	if event.Index == nil {
		return nil, upstreamWireError(UpstreamMessages, http.StatusOK, errors.New("anthropic content_block_stop has no index"))
	}
	index := int64(*event.Index)
	tracked, ok := s.blocks[index]
	if !ok || tracked.closed {
		return nil, upstreamWireError(UpstreamMessages, http.StatusOK, fmt.Errorf("anthropic stop for unopened block %d", index))
	}
	tracked.closed = true
	if tracked.ignored {
		return nil, nil
	}
	switch tracked.kind {
	case anthropicmessages.ContentBlockTypeThinking, anthropicmessages.ContentBlockTypeRedactedThinking:
		return s.thinkingStop(tracked)
	case anthropicmessages.ContentBlockTypeCompaction:
		return s.compactionStop(tracked)

	case anthropicmessages.ContentBlockTypeText:
		text := tracked.text.String()
		message := &ResponsesOutputMessage{
			ID: tracked.itemID, Type: "message", Role: "assistant", Status: ResponsesItemCompleted,
			Content: ResponsesOutputContentParts{&ResponsesOutputText{
				Type: "output_text", Text: text, Annotations: []ResponsesAnnotation{},
			}},
		}
		s.output[tracked.outputIndex] = message
		return []ResponsesSSEEvent{
			ResponseTextDoneEvent{
				Type:           "response.output_text.done",
				SequenceNumber: s.nextSequence(),
				ItemID:         tracked.itemID,
				OutputIndex:    tracked.outputIndex,
				ContentIndex:   0,
				Text:           text,
				Logprobs:       []ResponsesTextLogprob{},
			},
			ResponseContentPartDoneEvent{
				Type:           "response.content_part.done",
				SequenceNumber: s.nextSequence(),
				ItemID:         tracked.itemID,
				OutputIndex:    tracked.outputIndex,
				ContentIndex:   0,
				Part: &ResponsesStreamOutputTextPart{
					Type: "output_text", Text: text, Annotations: []ResponsesAnnotation{},
				},
			},
			ResponseOutputItemDoneEvent{
				Type:           "response.output_item.done",
				SequenceNumber: s.nextSequence(),
				OutputIndex:    tracked.outputIndex,
				Item:           message,
			},
		}, nil

	case anthropicmessages.ContentBlockTypeToolUse,
		anthropicmessages.ContentBlockTypeMCPToolUse:
		arguments := tracked.args.String()
		if arguments == "" {
			// A tool call without argument deltas has an empty object as its input.
			arguments = "{}"
		}
		call := &ResponsesFunctionCallOutputItem{
			ID: tracked.itemID, Type: "function_call", Status: ResponsesItemCompleted,
			CallID: tracked.callID, Name: tracked.name, Namespace: tracked.namespace, Arguments: arguments,
		}
		s.output[tracked.outputIndex] = call
		return []ResponsesSSEEvent{
			ResponseFunctionCallArgumentsDoneEvent{
				Type:           "response.function_call_arguments.done",
				SequenceNumber: s.nextSequence(),
				ItemID:         tracked.itemID,
				OutputIndex:    tracked.outputIndex,
				Arguments:      arguments,
			},
			ResponseOutputItemDoneEvent{
				Type:           "response.output_item.done",
				SequenceNumber: s.nextSequence(),
				OutputIndex:    tracked.outputIndex,
				Item:           call,
			},
		}, nil
	}
	return nil, nil
}

// signatureDelta retains signature bytes from either a block start or a
// signature delta under the same aggregate stream budget.
func (s *anthropicUpstreamResponsesStreamState) signatureDelta(tracked *anthropicStreamBlock, signature string) error {
	if err := s.budget.addSemanticBytes(int64(len(signature))); err != nil {
		return s.wireError(err)
	}
	tracked.signed = true
	tracked.signature.WriteString(signature)
	return nil
}

// thinkingDelta keeps a thinking fragment for the envelope and streams it as a
// reasoning summary where the operator shows provider reasoning.
func (s *anthropicUpstreamResponsesStreamState) thinkingDelta(tracked *anthropicStreamBlock, text string) ([]ResponsesSSEEvent, error) {
	if text == "" {
		return nil, nil
	}
	if err := s.budget.addSemanticBytes(int64(len(text))); err != nil {
		return nil, s.wireError(err)
	}
	tracked.text.WriteString(text)
	if !tracked.shown {
		return nil, nil
	}
	var events []ResponsesSSEEvent
	if !tracked.summarized {
		if err := s.budget.addItem(); err != nil {
			return nil, s.wireError(err)
		}
		if err := s.budget.addPart(); err != nil {
			return nil, s.wireError(err)
		}
		tracked.summarized = true
		tracked.itemID, tracked.outputIndex = s.allocateOutput("rs_")
		if err := s.report.Note(FeatureProviderReasoningText, "content_block", providerThinkingShownDetail); err != nil {
			return nil, err
		}
		events = append(events,
			ResponseOutputItemAddedEvent{
				Type: "response.output_item.added", SequenceNumber: s.nextSequence(), OutputIndex: tracked.outputIndex,
				Item: &ResponsesReasoningOutputItem{
					ID: tracked.itemID, Type: "reasoning", Status: ResponsesItemInProgress, Summary: []ResponsesReasoningSummary{},
				},
			},
			ResponseReasoningSummaryPartAddedEvent{
				Type: "response.reasoning_summary_part.added", SequenceNumber: s.nextSequence(),
				ItemID: tracked.itemID, OutputIndex: tracked.outputIndex,
				Part: openairesponses.SummaryTextPart{Type: "summary_text"},
			},
		)
	}
	return append(events, ResponseReasoningSummaryTextDeltaEvent{
		Type: "response.reasoning_summary_text.delta", SequenceNumber: s.nextSequence(),
		ItemID: tracked.itemID, OutputIndex: tracked.outputIndex, Delta: text,
	}), nil
}

// thinkingStop closes the shown summary and carries the block itself in an
// item of its own.
func (s *anthropicUpstreamResponsesStreamState) loseAuthenticatedThinking() error {
	if s.authenticatedThinkingLossRecorded {
		return nil
	}
	s.authenticatedThinkingLossRecorded = true
	return s.report.Lose(s.policy, FeatureAuthenticatedThinking, "content_block", authenticatedThinkingLostDetail)
}

func (s *anthropicUpstreamResponsesStreamState) thinkingStop(tracked *anthropicStreamBlock) ([]ResponsesSSEEvent, error) {
	var events []ResponsesSSEEvent
	text := tracked.text.String()
	if tracked.summarized {
		item := &ResponsesReasoningOutputItem{
			ID: tracked.itemID, Type: "reasoning", Status: ResponsesItemCompleted,
			Summary: []ResponsesReasoningSummary{{Type: "summary_text", Text: text}},
		}
		s.output[tracked.outputIndex] = item
		events = append(events,
			ResponseReasoningSummaryTextDoneEvent{
				Type: "response.reasoning_summary_text.done", SequenceNumber: s.nextSequence(),
				ItemID: item.ID, OutputIndex: tracked.outputIndex, Text: text,
			},
			ResponseReasoningSummaryPartDoneEvent{
				Type: "response.reasoning_summary_part.done", SequenceNumber: s.nextSequence(),
				ItemID: item.ID, OutputIndex: tracked.outputIndex,
				Part: openairesponses.SummaryTextPart{Type: "summary_text", Text: text},
			},
			ResponseOutputItemDoneEvent{
				Type: "response.output_item.done", SequenceNumber: s.nextSequence(), OutputIndex: tracked.outputIndex, Item: item,
			},
		)
	}
	block := anthropicmessages.ContentBlock{Type: tracked.kind}
	if tracked.kind == anthropicmessages.ContentBlockTypeRedactedThinking {
		block.Data = &tracked.redacted
	} else {
		block.Thinking = &text
		if tracked.signed {
			block.Signature = new(tracked.signature.String())
		}
	}
	raw, err := json.Marshal(block)
	if err != nil {
		return nil, err
	}
	token, ok := s.ctx.sealReasoning(reasoningAnthropicBlock, raw)
	if !ok {
		return events, s.loseAuthenticatedThinking()
	}
	if err := s.budget.addItem(); err != nil {
		return nil, s.wireError(err)
	}
	if err := s.budget.addSemanticBytes(int64(len(token))); err != nil {
		return nil, s.wireError(err)
	}
	itemID, outputIndex := s.allocateOutput("rs_")
	item := sealedReasoningItem(itemID, token)
	s.output[outputIndex] = item
	return append(events,
		ResponseOutputItemAddedEvent{
			Type: "response.output_item.added", SequenceNumber: s.nextSequence(), OutputIndex: outputIndex, Item: item,
		},
		ResponseOutputItemDoneEvent{
			Type: "response.output_item.done", SequenceNumber: s.nextSequence(), OutputIndex: outputIndex, Item: item,
		},
	), nil
}

// compactionStop seals a completed server-side compaction block.
func (s *anthropicUpstreamResponsesStreamState) compactionStop(tracked *anthropicStreamBlock) ([]ResponsesSSEEvent, error) {
	block := anthropicmessages.ContentBlock{Type: anthropicmessages.ContentBlockTypeCompaction}
	switch {
	case tracked.contentStreamed:
		content, err := json.Marshal(tracked.text.String())
		if err != nil {
			return nil, err
		}
		block.CompactionContent = content
	case len(tracked.compactionContent) > 0:
		block.CompactionContent = tracked.compactionContent
	default:
		// An absent content member encodes JSON null.
		block.CompactionContent = json.RawMessage("null")
	}
	if tracked.encrypted != "" {
		block.EncryptedContent = new(tracked.encrypted)
	}
	if signature := tracked.signature.String(); signature != "" {
		block.Signature = &signature
	}
	raw, err := json.Marshal(block)
	if err != nil {
		return nil, err
	}
	token, ok := s.ctx.sealReasoning(reasoningAnthropicCompaction, raw)
	if !ok {
		return nil, s.loseAuthenticatedThinking()
	}
	if err := s.budget.addItem(); err != nil {
		return nil, s.wireError(err)
	}
	if err := s.budget.addSemanticBytes(int64(len(token))); err != nil {
		return nil, s.wireError(err)
	}
	itemID, outputIndex := s.allocateOutput("rs_")
	item := sealedReasoningItem(itemID, token)
	s.output[outputIndex] = item
	return []ResponsesSSEEvent{
		ResponseOutputItemAddedEvent{
			Type: "response.output_item.added", SequenceNumber: s.nextSequence(), OutputIndex: outputIndex, Item: item,
		},
		ResponseOutputItemDoneEvent{
			Type: "response.output_item.done", SequenceNumber: s.nextSequence(), OutputIndex: outputIndex, Item: item,
		},
	}, nil
}

// allocateOutput reserves an item's final position when it is announced,
// independently of when it closes. Every reserved slot is filled before the
// terminal: messageStop requires every content block to have stopped. The id
// is unique across exchanges for a client that keeps it, positional inside a
// composition.
func (s *anthropicUpstreamResponsesStreamState) allocateOutput(prefix string) (id string, index int64) {
	index = int64(len(s.output))
	if s.echo != nil {
		id = s.ctx.IDs.New(prefix)
	} else {
		id = fmt.Sprintf("%s%d", prefix, index)
	}
	s.output = append(s.output, nil)
	return id, index
}
