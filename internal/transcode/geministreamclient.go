package transcode

import (
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"strings"
)

// geminiStreamClientState converts typed Responses events into Gemini
// GenerateContent stream chunks. Every event passes the Responses lifecycle
// validator and the stream budget before it converts, and no chunk is emitted
// after the terminal chunk. The chunks carry no event name and no comment:
// the Gemini SDK reads data-only frames.
type geminiStreamClientState struct {
	ctx *ExchangeContext
	// upstream is the protocol whose stream produced the events. Every
	// event derives from upstream bytes, so a bound violation here is an
	// upstream fault and is typed as that upstream's wire error.
	upstream UpstreamProtocol
	policy   LossPolicy
	report   ConversionReport
	// continuationToken is the upstream continuation handle, emitted on the
	// terminal chunk (or the Interactions terminal).
	continuationToken string
	continuation      *continuationHandle
	carriers          geminiCarrierBatch
	responseID        string
	model             string

	fsm          *responsesStreamFSM
	budget       streamBudget
	lastSequence int64

	// sentPart records that at least one content part was emitted, so the
	// terminal chunk can supply the empty text part a Gemini stream needs when
	// the upstream produced no content at all.
	sentPart bool
	// thoughtLossNoted and refusalNoted keep the once-per-stream records.
	thoughtLossNoted bool
	refusalNoted     bool
	// phaseLossNoted and reasoningLossNoted keep the once-per-stream records
	// of the output metadata a Gemini stream cannot carry, matching the
	// non-streaming render.
	phaseLossNoted     bool
	messageOrdinal     int
	pairedItemIDs      []pairedItemID
	reasoningLossNoted bool
	// outputItemBoundariesLossNoted and logprobsLossNoted keep the
	// once-per-stream records of conversation-state output items and text
	// logprobs, neither of which a Gemini stream carries.
	outputItemBoundariesLossNoted bool
	logprobsLossNoted             bool
	// streamedSummary accumulates, per reasoning item id, the summary text
	// that arrived as summary deltas: only that text was rendered as thoughts
	// or recorded as provider reasoning loss, so only an exact content match
	// proves the item's final summary covered. The retained copy is charged
	// against the semantic-bytes budget like any other retained text.
	streamedSummary map[string]*strings.Builder

	sawTerminal bool
	// output is the reply of a finished stream, for continuity.
	output []ResponsesOutputItem
	// interactions, when set, spells the chunks for an Interactions client.
	interactions *interactionsEncoder
	// streamError latches the first failure, including a failure terminal
	// (response.failed, response.error): every later call and FinalizeEOF
	// propagate it, so a failed stream can never report a clean terminal.
	streamError error
}

// encodeChunks renders chunks in the client's own dialect.
func (s *geminiStreamClientState) encodeChunks(chunks []geminiResponse) (convertedBatch, error) {
	if s.interactions != nil {
		return s.interactions.encode(chunks)
	}
	return marshalGeminiChunks(chunks)
}

// streamErrorFrame renders a stream failure in the client's own dialect.
func (s *geminiStreamClientState) streamErrorFrame(err error) (frameEvent, bool) {
	if s.interactions != nil {
		return interactionsStreamErrorFrame(err)
	}
	return geminiStreamErrorFrame(err)
}

// continuityTurns returns the conversation a completed stream continues.
func (s *geminiStreamClientState) continuityTurns(
	requestTurns []CanonicalTurn, depth int,
) (string, []CanonicalTurn, int, int, bool) {
	if s.streamError != nil || !s.sawTerminal {
		return "", nil, 0, 0, false
	}
	turns, omitted := continueWithOutput(s.ctx, requestTurns, s.output)
	return s.responseID, turns, depth, omitted, len(turns) > 0
}

func newGeminiStreamClientState(
	ctx *ExchangeContext,
	upstream UpstreamProtocol,
	policy LossPolicy,
	responseID string,
	model string,
) *geminiStreamClientState {
	return &geminiStreamClientState{
		ctx:          ctx,
		upstream:     upstream,
		policy:       policy,
		responseID:   responseID,
		model:        model,
		fsm:          newResponsesStreamFSM(),
		budget:       newStreamBudget(),
		lastSequence: -1,
	}
}

// upstreamStreamFailure reports a failure the upstream sent inside a
// successful stream body. The HTTP status was 200, so the failure is an upstream
// body failure: the stream reader must classify the exchange as an upstream
// failure, which it does only for upstream provenance.
func upstreamStreamFailure(message string) error {
	return &StreamConversionError{
		Cause:      &UpstreamSemanticFailureError{Message: message},
		Provenance: ProvenanceUpstreamBodyError,
	}
}

// wireError types a stream failure as a wire error of the upstream whose
// stream produced the events.
func (s *geminiStreamClientState) wireError(err error) error {
	return upstreamWireError(s.upstream, http.StatusOK, err)
}

// Convert processes one typed Responses event into zero or more chunks. The
// first failure of any kind latches: every later call, and FinalizeEOF,
// propagates it, so a stream that failed can never report a clean terminal.
func (s *geminiStreamClientState) Convert(event ResponsesSSEEvent) ([]geminiResponse, error) {
	if s.streamError != nil {
		return nil, s.streamError
	}
	chunks, err := s.convertEvent(event)
	if err != nil {
		s.streamError = err
		return nil, err
	}
	delivered := chunks[:0]
	for _, chunk := range chunks {
		candidate := &chunk.Candidates[0]
		if s.ctx.deferGeminiCarriers {
			if err := s.deferCarriers(candidate); err != nil {
				s.streamError = err
				return nil, err
			}
		}
		// Google's SDKs drop a whole turn from their chat history when one of
		// its chunks has no parts. A chunk whose carriers all wait for the final
		// one is not sent, and a final chunk without a part gets an empty text.
		if len(candidate.Content.Parts) == 0 && s.interactions == nil {
			if candidate.FinishReason == "" {
				continue
			}
			candidate.Content.Parts = []geminiPart{{Text: new(string)}}
		}
		delivered = append(delivered, chunk)
	}
	return delivered, nil
}

// deferCarriers takes the carriers out of a chunk and puts all of them, sealed,
// in the final one.
func (s *geminiStreamClientState) deferCarriers(candidate *geminiCandidate) error {
	candidate.Content.Parts = s.carriers.collect(candidate.Content.Parts, s.ctx)
	if candidate.FinishReason == "" {
		return nil
	}
	s.carriers.pairResponsesReasoning(s.output)
	bundle, err := s.carriers.finish(s.ctx, &s.report)
	if err != nil {
		return err
	}
	for _, part := range bundle {
		if err := s.budget.addSemanticBytes(int64(len(*part.ThoughtSignature))); err != nil {
			return s.wireError(err)
		}
	}
	candidate.Content.Parts = append(candidate.Content.Parts, bundle...)
	return nil
}

// convertEvent converts one event, leaving failure latching to Convert.
func (s *geminiStreamClientState) convertEvent(event ResponsesSSEEvent) ([]geminiResponse, error) {
	if s.sawTerminal {
		return nil, s.wireError(errors.New("responses stream event after terminal"))
	}
	if err := s.fsm.Validate(event); err != nil {
		return nil, err
	}
	if err := s.budget.addEvent(); err != nil {
		return nil, s.wireError(err)
	}
	if sequence := event.Sequence(); sequence <= s.lastSequence {
		return nil, s.wireError(fmt.Errorf(
			"responses stream sequence number %d is not strictly increasing (last %d)",
			sequence, s.lastSequence,
		))
	} else {
		s.lastSequence = sequence
	}

	switch value := event.(type) {
	case ResponseTextDeltaEvent:
		chunks, err := s.textChunk(value.Delta, false)
		if err != nil {
			return nil, err
		}
		// The loss is recorded only after the chunk committed, so a delta the
		// budget rejects leaves no loss behind; a refused loss discards the
		// chunk with the rest of the failed stream.
		if len(value.Logprobs) > 0 {
			if err := s.loseLogprobs("output_text.delta.logprobs"); err != nil {
				return nil, err
			}
		}
		return chunks, nil
	case ResponseRefusalDeltaEvent:
		if value.Delta == "" {
			// An empty delta encodes nothing: no note, no chunk.
			return nil, nil
		}
		chunks, err := s.textChunk(value.Delta, false)
		if err != nil {
			return nil, err
		}
		// The note describes rendered text, so it follows the successful
		// encoding.
		if !s.refusalNoted {
			if err := s.report.Note(
				FeatureGeminiRefusalText, "candidates[0].content.parts[].text",
				"the refusal is rendered as ordinary text",
			); err != nil {
				return nil, err
			}
			s.refusalNoted = true
		}
		return chunks, nil
	case ResponseReasoningSummaryTextDeltaEvent:
		if value.Delta == "" {
			// An empty delta encodes nothing, so it records neither a loss
			// nor retained summary state.
			return nil, nil
		}
		if !s.ctx.GeminiIncludeThoughts {
			// The policy gate is peeked BEFORE any state changes: a refused
			// loss must leave no retained summary or budget charge behind.
			if err := s.policy.refusal(FeatureProviderReasoningText, "candidates[0].content.parts[].thought"); err != nil {
				return nil, err
			}
		}
		// Retain the streamed text for the coverage proof in loseReasoning,
		// in both render modes: the retained copy is semantic state, so it is
		// charged like rendered text (textChunk charges its own copy when
		// thoughts are included — retention and emission are separate).
		if err := s.budget.addSemanticBytes(int64(len(value.Delta))); err != nil {
			return nil, s.wireError(err)
		}
		if s.streamedSummary == nil {
			s.streamedSummary = make(map[string]*strings.Builder)
		}
		buf := s.streamedSummary[value.ItemID]
		if buf == nil {
			if err := s.budget.addStateEntries(1); err != nil {
				return nil, s.wireError(err)
			}
			buf = &strings.Builder{}
			s.streamedSummary[value.ItemID] = buf
		}
		// The per-buffer bound is checked BEFORE the write: a rejected
		// delta must not mutate the retained summary.
		if buf.Len()+len(value.Delta) > maxStreamAccumulatedBytes {
			return nil, s.wireError(fmt.Errorf(
				"gemini stream accumulated reasoning summary text exceeds %d bytes",
				maxStreamAccumulatedBytes,
			))
		}
		buf.WriteString(value.Delta)
		if !s.ctx.GeminiIncludeThoughts {
			// The loss follows the committed retention: it describes
			// reasoning text the client did not receive.
			if !s.thoughtLossNoted {
				if err := s.report.Lose(
					s.policy, FeatureProviderReasoningText, "candidates[0].content.parts[].thought",
					"provider reasoning text is not returned unless the client requests thoughts",
				); err != nil {
					return nil, err
				}
				s.thoughtLossNoted = true
			}
			return nil, nil
		}
		return s.textChunk(value.Delta, true)
	case ResponseTextDoneEvent:
		if len(value.Logprobs) > 0 {
			return nil, s.loseLogprobs("output_text.done.logprobs")
		}
		return nil, nil
	case ResponseContentPartDoneEvent:
		// The adjacent done event repeats the part, and a part may carry
		// logprobs by itself.
		if part, ok := value.Part.(*ResponsesStreamOutputTextPart); ok && len(part.Logprobs) > 0 {
			return nil, s.loseLogprobs("content_part.done.logprobs")
		}
		return nil, nil
	case ResponseContentPartAddedEvent:
		// The announced part may carry logprobs by itself, before any delta
		// repeats them; the same loss gate decides them here.
		if part, ok := value.Part.(*ResponsesStreamOutputTextPart); ok && len(part.Logprobs) > 0 {
			return nil, s.loseLogprobs("content_part.added.logprobs")
		}
		return nil, nil
	case ResponseOutputItemAddedEvent:
		// Metadata the Gemini dialect cannot carry is decided when the item
		// is announced, before any of its content reaches the client.
		switch item := value.Item.(type) {
		case *ResponsesOutputMessage:
			if s.ctx.sealsReasoning() {
				return nil, nil
			}
			return nil, s.losePhase(item)
		case *ResponsesFunctionCallOutputResultItem:
			return nil, s.loseFunctionCallOutput()
		case *ResponsesReasoningOutputItem:
			// A bare reasoning item may still stream its full summary, which
			// the done check proves covered; only content the stream cannot
			// render is a loss at announcement.
			if (item.EncryptedContent != "" || len(item.Content) > 0) && !s.ctx.sealsReasoning() {
				return nil, s.loseReasoning(item)
			}
		case *ResponsesCompactionOutputItem:
			// The compaction artifact is opaque: it is sealed at done, or
			// recorded as a named loss.
		}
		return nil, nil
	case ResponseOutputItemDoneEvent:
		switch item := value.Item.(type) {
		case *ResponsesFunctionCallOutputItem:
			return s.functionCallChunk(item)
		case *ResponsesOutputMessage:
			ordinal := s.messageOrdinal
			s.messageOrdinal++
			if item.Phase != "" && s.ctx.sealsReasoning() {
				artifact, err := json.Marshal(map[string]any{"ordinal": ordinal, "phase": item.Phase})
				if err != nil {
					return nil, err
				}
				if token, ok := s.ctx.sealReasoning(reasoningResponsesMessagePhase, artifact); ok {
					if err := s.budget.addSemanticBytes(int64(len(token))); err != nil {
						return nil, s.wireError(err)
					}
					s.sentPart = true
					return []geminiResponse{s.chunk([]geminiPart{geminiEnvelopePart(token)}, "", nil)}, nil
				}
			}
			return nil, s.losePhase(item)
		case *ResponsesReasoningOutputItem:
			if token, ok := s.ctx.reasoningItemToken(item, s.pairedItemIDs); ok {
				if err := s.budget.addSemanticBytes(int64(len(token))); err != nil {
					return nil, s.wireError(err)
				}
				s.sentPart = true
				return []geminiResponse{s.chunk([]geminiPart{geminiEnvelopePart(token)}, "", nil)}, nil
			}
			return nil, s.loseReasoning(item)
		case *ResponsesFunctionCallOutputResultItem:
			// A tool result echoed in the upstream output is conversation
			// state, not model output; the non-streaming render records it
			// under the same policy-gated loss rather than dropping it.
			return nil, s.loseFunctionCallOutput()
		case *ResponsesCompactionOutputItem:
			raw, err := json.Marshal(item)
			if err != nil {
				return nil, err
			}
			token, ok := s.ctx.sealReasoning(reasoningResponsesCompaction, raw)
			if !ok {
				return nil, s.report.Lose(s.policy, FeatureAuthenticatedThinking, "output[].compaction",
					"the provider's compaction item cannot be reproduced for this client")
			}
			if err := s.budget.addSemanticBytes(int64(len(token))); err != nil {
				return nil, s.wireError(err)
			}
			s.sentPart = true
			return []geminiResponse{s.chunk([]geminiPart{geminiEnvelopePart(token)}, "", nil)}, nil
		}
		return nil, nil
	case ResponseCompletedEvent:
		if err := noteUpstreamTransformations(s.ctx, &s.report, TransformationDialectResponses, "response.completed.input_transformations", value.Response.InputTransformations); err != nil {
			return nil, err
		}
		return s.terminalChunk(value.Response, "completed")
	case ResponseIncompleteEvent:
		return s.terminalChunk(value.Response, "incomplete")
	case ResponseFailedEvent:
		s.sawTerminal = true
		return nil, upstreamStreamFailure("the upstream response failed")
	case ResponseErrorEvent:
		s.sawTerminal = true
		return nil, upstreamStreamFailure(value.Message)
	default:
		// Lifecycle events with no client-visible content (created, in
		// progress, part and item boundaries) produce no chunk.
		return nil, nil
	}
}

// losePhase records the approved loss of an output message phase, once per
// stream: a Gemini response has no phase.
func (s *geminiStreamClientState) losePhase(message *ResponsesOutputMessage) error {
	if message.Phase == "" || s.phaseLossNoted {
		return nil
	}
	s.phaseLossNoted = true
	return s.report.Lose(
		s.policy, FeatureOutputPhase, "output[].phase",
		"the output message phase cannot be reproduced in a Gemini stream",
	)
}

// loseReasoning records the approved loss of reasoning output the stream did
// not render, once per stream. Summary text that arrived as summary deltas
// was rendered as thoughts or recorded as provider reasoning loss on its own;
// only a final summary whose text exactly matches the accumulated streamed
// text is proven covered — a byte-count match is not a content match.
// Whatever the item carries beyond that (summary text that never streamed,
// encrypted content, reasoning text content, or an item with no summary text
// at all, as the non-streaming render treats it) is lost here.
func (s *geminiStreamClientState) loseReasoning(item *ResponsesReasoningOutputItem) error {
	if s.reasoningLossNoted {
		return nil
	}
	var summaryText strings.Builder
	for _, summary := range item.Summary {
		summaryText.WriteString(summary.Text)
	}
	summarized := summaryText.Len() > 0 && s.streamedSummary[item.ID] != nil &&
		s.streamedSummary[item.ID].String() == summaryText.String()
	if summarized && item.EncryptedContent == "" && len(item.Content) == 0 {
		return nil
	}
	s.reasoningLossNoted = true
	return s.report.Lose(
		s.policy, FeatureReasoningSummary, "output[].reasoning",
		"Responses reasoning output cannot be reproduced in a Gemini stream",
	)
}

// loseFunctionCallOutput records the approved loss of a conversation-state
// tool-result output item once per stream: it is not model output.
func (s *geminiStreamClientState) loseFunctionCallOutput() error {
	if s.outputItemBoundariesLossNoted {
		return nil
	}
	s.outputItemBoundariesLossNoted = true
	return s.report.Lose(
		s.policy, FeatureOutputItemBoundaries, "output[].function_call_output",
		"tool results are conversation-state output items, not part of the model response",
	)
}

// loseLogprobs records the approved loss of text logprobs once per stream: a
// Gemini part carries no logprobs, whichever event carried them.
func (s *geminiStreamClientState) loseLogprobs(path string) error {
	if s.logprobsLossNoted {
		return nil
	}
	s.logprobsLossNoted = true
	return s.report.Lose(
		s.policy, FeatureLogprobs, path,
		"text logprobs cannot be reproduced in a Gemini stream",
	)
}

// textChunk renders one text delta. An empty delta carries nothing and is
// dropped rather than sent as an empty part.
func (s *geminiStreamClientState) textChunk(delta string, thought bool) ([]geminiResponse, error) {
	if delta == "" {
		return nil, nil
	}
	if err := s.budget.addSemanticBytes(int64(len(delta))); err != nil {
		return nil, s.wireError(err)
	}
	text := delta
	part := geminiPart{Text: &text}
	if thought {
		flag := true
		part.Thought = &flag
	}
	s.sentPart = true
	return []geminiResponse{s.chunk([]geminiPart{part}, "", nil)}, nil
}

// functionCallChunk renders one completed function call. Its arguments must
// be a JSON object, because Gemini functionCall.args is an object.
func (s *geminiStreamClientState) functionCallChunk(item *ResponsesFunctionCallOutputItem) ([]geminiResponse, error) {
	if err := s.budget.addToolCall(); err != nil {
		return nil, s.wireError(err)
	}
	part, err := geminiOutputCall(&CanonicalFunctionCallItem{
		CallID: item.CallID, Name: item.Name, Namespace: item.Namespace, Arguments: ParseToolArguments(item.Arguments),
	}, s.ctx)
	if err != nil {
		return nil, err
	}
	s.sentPart = true
	return []geminiResponse{s.chunk([]geminiPart{part}, "", nil)}, nil
}

// terminalChunk renders the final chunk: the finish reason and usage, plus the
// empty text part when no content was ever sent. The stream is finished after
// it.
func (s *geminiStreamClientState) terminalChunk(response ResponseEnvelope, status string) ([]geminiResponse, error) {
	// Validation class 14 applies to the render side at both completed and
	// incomplete terminals: the FSM deliberately accepts open items at an
	// incomplete envelope (an upstream abort may cut the stream at any point)
	// and relies on the render machine to reject them. The check must precede
	// any loss/note decision so a refused terminal leaves nothing behind.
	if itemID := s.fsm.firstOpenItem(); itemID != "" {
		return nil, s.wireError(fmt.Errorf(
			"responses stream terminal while item %q is still open (missing output_item.done)",
			itemID,
		))
	}
	stop := CanonicalStopEndTurn
	if status == "incomplete" {
		// An incomplete response must map to a truthful finish reason: a
		// missing or unrecognized incomplete_details.reason must never fall
		// through to STOP, which would report the incomplete response as a
		// normal completion.
		if response.IncompleteDetails == nil || response.IncompleteDetails.Reason == "" {
			return nil, s.wireError(errors.New(
				"responses incomplete event carries no incomplete_details.reason",
			))
		}
		switch response.IncompleteDetails.Reason {
		case "max_output_tokens":
			stop = CanonicalStopMaxTokens
		case "content_filter":
			stop = CanonicalStopRefusal
		default:
			return nil, &UnrepresentableError{
				Protocol: string(s.upstream),
				Path:     "incomplete_details.reason",
				Detail: fmt.Sprintf(
					"the upstream ended the response incomplete with reason %q, which has no Gemini finishReason mapping",
					response.IncompleteDetails.Reason,
				),
			}
		}
	}
	canonical := CanonicalResponse{
		Stop:  CanonicalStop{Reason: stop},
		Usage: responsesEnvelopeUsage(response.Usage),
	}
	// Usage is decided first: its losses can reject the terminal, and the
	// finish-refusal note below describes a terminal that committed.
	usage, err := geminiResponseUsage(canonical, s.ctx, &s.report)
	if err != nil {
		return nil, err
	}
	finish, err := geminiFinishReason(canonical, &s.report)
	if err != nil {
		return nil, err
	}
	var parts []geminiPart
	if !s.sentPart {
		empty := ""
		parts = []geminiPart{{Text: &empty}}
		if err := s.report.Note(
			FeatureGeminiEmptyContent, "candidates[0].content.parts",
			"the response had no content; one empty text part keeps SDK text accessors working",
		); err != nil {
			return nil, err
		}
	}
	s.sawTerminal = true
	s.output = response.Output
	if s.continuationToken != "" && s.continuation != nil && geminiContinuationReason(s.continuation.reason) {
		finish = s.continuation.reason
	}
	chunk := s.chunk(parts, finish, usage)
	if s.continuationToken != "" && len(chunk.Candidates) > 0 {
		token := s.continuationToken
		chunk.Candidates[0].ContinuationToken = &token
	}
	if s.interactions != nil {
		s.interactions.setContinuation(s.continuationToken)
	}
	return []geminiResponse{chunk}, nil
}

// chunk assembles one stream chunk around the response identity.
func (s *geminiStreamClientState) chunk(parts []geminiPart, finish string, usage *geminiUsage) geminiResponse {
	if parts == nil {
		// The SDK contract requires an array: the real Gemini CLI crashes on
		// both a null parts member and an absent content object (TypeError on
		// content.parts.length).
		parts = []geminiPart{}
	}
	candidate := geminiCandidate{Content: geminiContent{Role: "model", Parts: parts}, FinishReason: finish, Index: 0}
	return geminiResponse{
		Candidates:    []geminiCandidate{candidate},
		UsageMetadata: usage,
		ModelVersion:  s.model,
		ResponseID:    s.responseID,
	}
}

// responsesEnvelopeUsage reads the Responses terminal envelope usage into the
// canonical form. An absent usage object is entirely unknown.
func responsesEnvelopeUsage(usage *ResponsesUsage) CanonicalUsage {
	if usage == nil {
		return CanonicalUsage{}
	}
	out := CanonicalUsage{
		InputTokens:    usage.InputTokens,
		OutputTokens:   usage.OutputTokens,
		TotalTokens:    usage.TotalTokens,
		InputKnown:     true,
		OutputKnown:    true,
		TotalKnown:     true,
		CacheReadKnown: usage.InputTokensDetails != nil,
		ReasoningKnown: usage.OutputTokensDetails != nil,
	}
	if usage.InputTokensDetails != nil {
		out.CacheReadTokens = usage.InputTokensDetails.CachedTokens
	}
	if usage.OutputTokensDetails != nil {
		out.ReasoningTokens = usage.OutputTokensDetails.ReasoningTokens
	}
	return out
}

// marshalGeminiChunks marshals chunks into data-only frames under the same
// frame bound the other dialects apply.
func marshalGeminiChunks(chunks []geminiResponse) (convertedBatch, error) {
	batch := convertedBatch{}
	for _, chunk := range chunks {
		data, err := json.Marshal(chunk)
		if err != nil {
			return convertedBatch{}, err
		}
		if len(data) > maxGeneratedSSEFrameBytes {
			return convertedBatch{}, &SSEBoundError{Bound: maxGeneratedSSEFrameBytes}
		}
		batch.Events = append(batch.Events, frameEvent{Data: data})
	}
	return batch, nil
}

// geminiStreamErrorFrame renders a stream failure as the Gemini error frame.
// The failure is always reported as an upstream failure of the stream.
func geminiStreamErrorFrame(err error) (frameEvent, bool) {
	apiErr := normalizeCanonicalError(CanonicalAPIError{
		Status:  http.StatusBadGateway,
		Message: boundedErrorMessage(err),
	})
	payload, marshalErr := json.Marshal(geminiClientError(apiErr))
	if marshalErr != nil {
		return frameEvent{}, false
	}
	return frameEvent{Data: payload}, true
}
