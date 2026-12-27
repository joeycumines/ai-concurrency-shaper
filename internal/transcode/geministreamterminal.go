package transcode

import (
	"errors"
	"net/http"
)

// baseEnvelope builds the Responses envelope for lifecycle/terminal events.
func (s *geminiResponsesStreamState) baseEnvelope(status string) ResponseEnvelope {
	envelope := ResponseEnvelope{
		ID:        s.responseID,
		Object:    "response",
		CreatedAt: s.createdAt,
		Status:    status,
		Model:     s.model,
		Output:    []ResponsesOutputItem{},
	}
	echoRequest(&envelope, s.echo)
	return envelope
}

// finalOutputItems returns the completed output items in output order.
func (s *geminiResponsesStreamState) finalOutputItems() []ResponsesOutputItem {
	out := make([]ResponsesOutputItem, 0, len(s.items))
	for i := range s.items {
		out = append(out, s.items[i].item)
	}
	return out
}

// foldHopUsage merges one finished hop into the running usage: the prompt
// stays from the first hop, generated tokens sum, and the total is that
// prompt plus everything generated so far.
func foldHopUsage(running, hop *ResponsesUsage) *ResponsesUsage {
	if hop == nil {
		if running == nil {
			return nil
		}
		copied := *running
		return &copied
	}
	hopCopy := *hop
	if running == nil {
		return &hopCopy
	}
	merged := *running
	merged.OutputTokens += hop.OutputTokens
	reasoning := int64(0)
	if merged.OutputTokensDetails != nil {
		reasoning += merged.OutputTokensDetails.ReasoningTokens
	}
	if hop.OutputTokensDetails != nil {
		reasoning += hop.OutputTokensDetails.ReasoningTokens
	}
	if merged.OutputTokensDetails != nil || hop.OutputTokensDetails != nil {
		merged.OutputTokensDetails = &UsageOutputTokensDetails{ReasoningTokens: reasoning}
	}
	merged.TotalTokens = merged.InputTokens + merged.OutputTokens
	return &merged
}

// mergedUsage folds the running hop usage with the current hop's.
func (s *geminiResponsesStreamState) mergedUsage() *ResponsesUsage {
	return foldHopUsage(s.hopUsage, s.usage)
}

// terminalEnvelope builds the terminal envelope with the final usage.
func (s *geminiResponsesStreamState) terminalEnvelope() ResponsesSSEEvent {
	// A refusal (blocked prompt or refusal finishReason) is incomplete with
	// reason content_filter, the Responses contract's filtered-response
	// representation, which the Anthropic composition renders as the refusal
	// stop reason. MAX_TOKENS is incomplete with max_output_tokens.
	incompleteReason := ""
	switch {
	case s.refused:
		incompleteReason = "content_filter"
	case s.finishReason == "MAX_TOKENS" || geminiContinuationReason(s.finishReason):
		incompleteReason = "max_output_tokens"
	}
	if incompleteReason != "" {
		envelope := s.baseEnvelope("incomplete")
		envelope.Output = s.finalOutputItems()
		envelope.Usage = s.mergedUsage()
		envelope.IncompleteDetails = &ResponsesIncompleteDetails{Reason: incompleteReason}
		return s.builder.Incomplete(envelope)
	}
	envelope := s.baseEnvelope("completed")
	envelope.Output = s.finalOutputItems()
	envelope.Usage = s.mergedUsage()
	return s.builder.Completed(envelope)
}

// releaseTerminal returns the held item-closing events plus the terminal
// envelope, once.
func (s *geminiResponsesStreamState) releaseTerminal() ([]ResponsesSSEEvent, bool) {
	if s.terminalDone {
		return nil, false
	}
	s.terminalDone = true
	held := s.heldTerminal
	s.heldTerminal = nil
	return append(held, s.terminalEnvelope()), true
}

// FinalizeEOF releases the held terminal when the stream ended after a finish
// chunk (Gemini has no [DONE] sentinel, so EOF is the release). A stream that
// ends before any finish reason, or that failed at any point, is never a
// success.
func (s *geminiResponsesStreamState) FinalizeEOF() ([]ResponsesSSEEvent, error) {
	if s.streamError != nil {
		// The stream failed earlier: propagate the failure; a failed exchange
		// is never a successful completion.
		return nil, s.streamError
	}
	events, err := s.finalizeEOF()
	if err != nil {
		s.streamError = err
		return nil, err
	}
	return events, nil
}

// finalizeEOF releases the held terminal at EOF, leaving failure latching to
// FinalizeEOF.
func (s *geminiResponsesStreamState) finalizeEOF() ([]ResponsesSSEEvent, error) {
	if s.sawTerm && !s.continuation.hopUnanswered() {
		if s.terminalDone {
			return nil, nil
		}
		if s.continuation.hopPending() {
			// A token absorbed after the finish chunk opens another hop whose
			// chunks continue this response: release only the item closes and
			// fold this hop's usage before waiting for the next finish.
			return s.advanceContinuation(), nil
		}
		if geminiContinuationReason(s.finishReason) && (s.continuation == nil || s.continuation.offered == "") {
			return nil, s.wireError(errors.New("gemini continuation finish reason without a continuationToken"))
		}
		held, _ := s.releaseTerminal()
		return held, nil
	}
	return nil, upstreamWireError(UpstreamGemini, http.StatusOK, errStreamTruncated)
}

// continuityTurns implements continuityTurnSource with the same semantics as
// (*chatResponsesStreamState).continuityTurns: the request turns followed by
// the terminal assistant turns.
func (s *geminiResponsesStreamState) continuityTurns(
	requestTurns []CanonicalTurn, depth int,
) (string, []CanonicalTurn, int, int, bool) {
	if s.streamError != nil || !s.terminalDone {
		return "", nil, 0, 0, false
	}
	turns, omitted := continueWithOutput(s.ctx, requestTurns, s.finalOutputItems())
	if len(turns) == 0 {
		return "", nil, 0, 0, false
	}
	return s.responseID, turns, depth, omitted, true
}

// advanceContinuation releases the previous segment's completed items and folds
// its final (including trailing) accounting before the next segment begins.
func (s *geminiResponsesStreamState) advanceContinuation() []ResponsesSSEEvent {
	if !s.sawTerm {
		return nil
	}
	held := s.heldTerminal
	s.heldTerminal = nil
	s.sawTerm = false
	s.sawCandidate = false
	s.refused = false
	s.finishReason = ""
	s.hopUsage = foldHopUsage(s.hopUsage, s.usage)
	s.usage = nil
	return held
}
