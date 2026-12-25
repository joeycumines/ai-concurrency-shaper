package transcode

import (
	"fmt"
	"slices"
)

// thinkingRun is one input turn's Anthropic thinking bookkeeping.
type thinkingRun struct {
	// inputTurn is the turn's index in the decoded request.
	inputTurn int
	// outputIndex is the turn's index in the resolved turns, or -1 when
	// nothing of the turn is left.
	outputIndex int
	// carrier marks a turn that carried an envelope.
	carrier bool
	// dropped marks a turn that lost an envelope.
	dropped bool
	// retained marks a turn that still holds a thinking block.
	retained bool
}

// applyThinkingCascade makes the resolved turns acceptable to a Messages
// upstream, which requires the replayed thinking to be one unbroken run. The
// policy decides what happens to a gap; every policy sends one reply as one
// assistant message, because the run is judged message by message.
func applyThinkingCascade(
	context *ExchangeContext,
	request *CanonicalRequest,
	turns []CanonicalTurn,
	runs []thinkingRun,
	report *ConversionReport,
	retained int,
) ([]CanonicalTurn, error) {
	drop := func(first, last int) error {
		for i := first; i <= last; i++ {
			if err := dropThinking(context, turns, &runs[i], report); err != nil {
				return err
			}
		}
		return nil
	}
	switch context.AnthropicThinkingCascade {
	case "none":
	case "drop-all":
		if err := drop(0, len(runs)-1); err != nil {
			return nil, err
		}
	case "prune-prefix":
		// A lost envelope between retained runs is a gap. Leaving out the
		// oldest blocks is allowed, so everything up to the last such loss goes
		// and the newest run stays.
		cut, lastRetained := -1, -1
		for i, run := range runs {
			if run.retained {
				lastRetained = i
			}
		}
		for i := range max(lastRetained, 0) {
			if runs[i].dropped {
				cut = i
			}
		}
		if err := drop(0, cut); err != nil {
			return nil, err
		}
	}

	runs, err := foldAssistantReplies(context, request, turns, runs, report, retained)
	if err != nil {
		return nil, err
	}

	if context.AnthropicThinkingCascade == "prune-prefix" {
		// An assistant message that never carried an envelope may have lost its
		// thinking in the client. Nothing here can tell, so after a retained run
		// it counts as a gap: the later blocks go and the earlier run keeps its
		// prefix. Before the first retained run there is nothing to break.
		started := false
		for i, run := range runs {
			if run.retained {
				started = true
				continue
			}
			if started && !run.carrier && run.outputIndex >= 0 && turns[run.outputIndex].Role == CanonicalAssistant {
				if err := drop(i, len(runs)-1); err != nil {
					return nil, err
				}
				break
			}
		}
	}

	out := make([]CanonicalTurn, 0, len(runs))
	request.RetainedTurns = 0
	for _, run := range runs {
		if run.outputIndex < 0 {
			continue
		}
		if run.inputTurn < retained {
			request.RetainedTurns++
		}
		out = append(out, turns[run.outputIndex])
	}
	return out, nil
}

// dropThinking removes the thinking blocks of one turn and records each loss.
// A turn left empty is omitted.
func dropThinking(context *ExchangeContext, turns []CanonicalTurn, run *thinkingRun, report *ConversionReport) error {
	if !run.retained {
		return nil
	}
	turn := &turns[run.outputIndex]
	kept := make([]CanonicalPart, 0, len(turn.Parts))
	for _, part := range turn.Parts {
		// Only Anthropic thinking blocks belong to the run: a restored
		// compaction carrier or message-phase record is not thinking.
		if reasoning, ok := part.(CanonicalReasoning); !ok || reasoning.Kind != reasoningAnthropicBlock {
			kept = append(kept, part)
			continue
		}
		if err := report.loseWithCause(
			context.lossPolicy(),
			FeatureAuthenticatedThinking,
			fmt.Sprintf("turns[%d]", run.inputTurn),
			"the cascade policy pruned a thinking block so the upstream sees no gap in the thinking run",
			ReasoningEnvelopeMissThinkingRunGapPruned,
		); err != nil {
			return err
		}
		context.observeEnvelope(EnvelopeEvent{Op: EnvelopeOpOpen, Outcome: EnvelopeOutcomeMiss, Reason: ReasoningEnvelopeMissThinkingRunGapPruned})
	}
	turn.Parts = kept
	run.dropped, run.retained = true, false
	if len(kept) == 0 {
		run.outputIndex = -1
	}
	return nil
}

// foldAssistantReplies joins consecutive assistant turns into one when any of
// them holds thinking. A source dialect that lists output items decodes one
// reply into several turns, while the upstream issued its thinking, text and
// calls as one message; sent apart, the turns after the thinking read as
// messages that lost theirs. Turns on either side of the retained boundary are
// never joined, so RetainedTurns keeps its meaning.
func foldAssistantReplies(
	context *ExchangeContext,
	request *CanonicalRequest,
	turns []CanonicalTurn,
	runs []thinkingRun,
	report *ConversionReport,
	retained int,
) ([]thinkingRun, error) {
	assistant := func(i int) bool { return request.Turns[runs[i].inputTurn].Role == CanonicalAssistant }
	out := make([]thinkingRun, 0, len(runs))
	for start := 0; start < len(runs); {
		end := start + 1
		for assistant(start) && end < len(runs) && end != retained && assistant(end) {
			end++
		}
		reply := runs[start:end]
		start = end
		if !slices.ContainsFunc(reply, func(run thinkingRun) bool { return run.retained }) {
			out = append(out, reply...)
			continue
		}
		joined := reply[0]
		for _, run := range reply[1:] {
			joined.carrier = joined.carrier || run.carrier
			joined.dropped = joined.dropped || run.dropped
			joined.retained = joined.retained || run.retained
			if run.outputIndex < 0 {
				continue
			}
			if joined.outputIndex < 0 {
				joined.outputIndex = run.outputIndex
				continue
			}
			into, turn := &turns[joined.outputIndex], turns[run.outputIndex]
			if !into.Phase.Set {
				into.Phase = turn.Phase
			} else if err := loseTurnPhase(context.lossPolicy(), report, turn, fmt.Sprintf("turns[%d]", run.inputTurn)); err != nil {
				return nil, err
			}
			into.Parts = slices.Concat(into.Parts, turn.Parts)
		}
		out = append(out, joined)
	}
	return out, nil
}
