package transcode

import (
	"errors"
	"fmt"
	"net/http"

	"github.com/joeycumines/ai-concurrency-shaper/internal/transcode/wire/anthropicmessages"
)

func (s *anthropicUpstreamResponsesStreamState) messageDelta(
	event anthropicmessages.StreamEvent,
) ([]ResponsesSSEEvent, error) {
	if !s.started {
		return nil, upstreamWireError(UpstreamMessages, http.StatusOK, errors.New("anthropic message_delta before message_start"))
	}
	if !s.contentPhaseEnded {
		// The first message_delta ends the content phase whether or not it
		// carries a stop reason; the closure check runs once at that
		// transition, not per repeated delta.
		if err := s.requireClosedBlocks(event.Type); err != nil {
			return nil, err
		}
		s.contentPhaseEnded = true
	}
	if event.Delta != nil && event.Delta.StopReason != nil {
		if s.sawStopValue && s.stopReason != *event.Delta.StopReason {
			// A contradictory second stop reason is malformed wire: the
			// later value could overwrite a refusal into a success terminal.
			// A repeated identical reason is allowed (providers send a second
			// message_delta for cumulative usage), so only the conflicting
			// case fails the exchange.
			return nil, s.wireError(fmt.Errorf(
				"anthropic message_delta stop_reason %q contradicts earlier %q",
				*event.Delta.StopReason, s.stopReason,
			))
		}
		if s.sawStartStopValue && *s.startStopReason != *event.Delta.StopReason {
			// The message_start already declared this stop reason; a delta
			// claiming a different one contradicts the start metadata.
			return nil, s.wireError(fmt.Errorf(
				"anthropic message_delta stop_reason %q contradicts message_start %q",
				*event.Delta.StopReason, *s.startStopReason,
			))
		}
		s.stopReason = *event.Delta.StopReason
		s.sawStopValue = true
	}
	if event.Usage != nil {
		s.finalUsage = event.Usage
	}
	return nil, nil
}

// requireClosedBlocks checks visible and discarded blocks alike. The first
// message_delta follows every block's stop, independently of when a stop reason
// arrives. Once that phase starts, the closed block set cannot change.
func (s *anthropicUpstreamResponsesStreamState) requireClosedBlocks(event anthropicmessages.StreamEventType) error {
	// A map's iteration order is random; report the earliest unclosed block so
	// the diagnostic is stable across runs when several blocks are open.
	var first int64 = -1
	for index, block := range s.blocks {
		if !block.closed && (first < 0 || index < first) {
			first = index
		}
	}
	if first >= 0 {
		return s.wireError(fmt.Errorf("anthropic %s before content block %d stopped", event, first))
	}
	return nil
}

// messageStop ends the response. Every block must be closed and a stop reason
// must have arrived, because the terminal event reports the stop reason.
func (s *anthropicUpstreamResponsesStreamState) messageStop() ([]ResponsesSSEEvent, error) {
	if !s.started {
		return nil, upstreamWireError(UpstreamMessages, http.StatusOK, errors.New("anthropic message_stop before message_start"))
	}
	if err := s.requireClosedBlocks(anthropicmessages.StreamEventTypeMessageStop); err != nil {
		return nil, err
	}
	if !s.sawStopValue {
		return nil, upstreamWireError(UpstreamMessages, http.StatusOK, errors.New("anthropic message_stop without a stop_reason"))
	}
	if s.sawStartStopValue && *s.startStopReason != s.stopReason {
		// The start envelope declared a different stop reason; committing a
		// terminal under another reason would discard the start metadata.
		return nil, s.wireError(fmt.Errorf(
			"anthropic message_stop stop_reason %q contradicts message_start %q",
			s.stopReason, *s.startStopReason,
		))
	}

	// The stop reason decides first: a stop the terminal cannot carry refuses
	// the stream before any terminal state or note commits.
	var incompleteReason string
	switch s.stopReason {
	case anthropicmessages.StopReasonEndTurn,
		anthropicmessages.StopReasonStopSequence,
		anthropicmessages.StopReasonToolUse:
	case anthropicmessages.StopReasonMaxTokens:
		incompleteReason = "max_output_tokens"
	case anthropicmessages.StopReasonRefusal:
		incompleteReason = "content_filter"
	case anthropicmessages.StopReasonPauseTurn:
		return nil, &UnrepresentableError{
			Protocol: "messages",
			Path:     "stop_reason",
			Detail:   "pause_turn asks the client to resend the conversation and has no single-response form",
		}
	default:
		return nil, upstreamWireError(
			UpstreamMessages,
			http.StatusOK,
			fmt.Errorf("anthropic stop_reason %q is unknown", s.stopReason),
		)
	}

	s.stopped = true
	usage, err := s.terminalUsage()
	if err != nil {
		return nil, err
	}
	if usage != nil {
		// The note describes a terminal that committed, so it follows the
		// stop-reason decision.
		if err := s.report.Note(
			FeatureUsageTotalDerived,
			"usage.total_tokens",
			"the Anthropic stream reports no total; the total is the input plus the output",
		); err != nil {
			return nil, err
		}
	}
	if incompleteReason == "" {
		return []ResponsesSSEEvent{ResponseCompletedEvent{
			Type:           "response.completed",
			SequenceNumber: s.nextSequence(),
			Response:       s.envelope("completed", usage, nil),
		}}, nil
	}
	return []ResponsesSSEEvent{ResponseIncompleteEvent{
		Type:           "response.incomplete",
		SequenceNumber: s.nextSequence(),
		Response: s.envelope("incomplete", usage, &ResponsesIncompleteDetails{
			Reason: incompleteReason,
		}),
	}}, nil
}

// responsesUsage builds the terminal envelope usage. It is present only when
// both usage objects arrived, because a Responses usage object has no unknown
// count. The output count is the final cumulative value.
func (s *anthropicUpstreamResponsesStreamState) responsesUsage() *ResponsesUsage {
	if s.startUsage == nil || s.finalUsage == nil {
		return nil
	}
	// message_delta counts are cumulative and optional: an upstream that does
	// not know its input size at message_start reports it there.
	latest := func(start, final int) int64 { return int64(max(start, final)) }
	cacheRead := latest(s.startUsage.CacheReadInputTokens, s.finalUsage.CacheReadInputTokens)
	cacheWrite := latest(s.startUsage.CacheCreationInputTokens, s.finalUsage.CacheCreationInputTokens)
	input := latest(s.startUsage.InputTokens, s.finalUsage.InputTokens) + cacheRead + cacheWrite
	output := int64(s.finalUsage.OutputTokens)
	usage := &ResponsesUsage{
		InputTokens:        input,
		InputTokensDetails: &UsageInputTokensDetails{CachedTokens: cacheRead},
		OutputTokens:       output,
		TotalTokens:        input + output,
	}
	if s.finalUsage.OutputTokensDetails != nil {
		usage.OutputTokensDetails = &UsageOutputTokensDetails{
			ReasoningTokens: int64(s.finalUsage.OutputTokensDetails.ThinkingTokens),
		}
	}
	return usage
}

func (s *anthropicUpstreamResponsesStreamState) envelope(
	status string,
	usage *ResponsesUsage,
	incomplete *ResponsesIncompleteDetails,
) ResponseEnvelope {
	envelope := ResponseEnvelope{
		ID:                s.responseID,
		Object:            "response",
		CreatedAt:         s.createdAt,
		Status:            status,
		Model:             s.model,
		Output:            append([]ResponsesOutputItem{}, s.output...),
		Usage:             usage,
		IncompleteDetails: incomplete,
	}
	if status == "in_progress" {
		envelope.Output = []ResponsesOutputItem{}
	}
	echoRequest(&envelope, s.echo)
	return envelope
}

// terminalUsage is the usage of the terminal envelope. A Responses client is
// owed the breakdowns its contract requires, or a named loss for each.
func (s *anthropicUpstreamResponsesStreamState) terminalUsage() (*ResponsesUsage, error) {
	usage := s.responsesUsage()
	if s.echo == nil {
		return usage, nil
	}
	if usage == nil {
		return nil, s.report.Note(FeatureUsageUnknown, "usage", "the upstream reported no token usage, so none is returned")
	}
	if usage.OutputTokensDetails == nil {
		if err := s.report.Lose(s.policy, FeatureUsageReasoningUnknown, "usage",
			"the upstream response did not provide output_tokens_details.reasoning_tokens; the required Responses usage cannot be reproduced",
		); err != nil {
			return nil, err
		}
		usage.OutputTokensDetails = &UsageOutputTokensDetails{}
	}
	return usage, nil
}

// continuityTurns returns the conversation a completed stream continues.
func (s *anthropicUpstreamResponsesStreamState) continuityTurns(
	requestTurns []CanonicalTurn, depth int,
) (string, []CanonicalTurn, int, int, bool) {
	if s.streamError != nil || !s.stopped {
		return "", nil, 0, 0, false
	}
	turns, omitted := continueWithOutput(requestTurns, s.output)
	if len(turns) == 0 {
		return "", nil, 0, 0, false
	}
	return s.responseID, turns, depth, omitted, true
}

func (s *anthropicUpstreamResponsesStreamState) nextSequence() int64 {
	sequence := s.sequence
	s.sequence++
	return sequence
}
