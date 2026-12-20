package transcode

import (
	"encoding/json"
	"fmt"

	"github.com/joeycumines/ai-concurrency-shaper/internal/transcode/wire/geminiinteractions"
)

func (s *interactionsUpstreamState) checkIdentity(id string) error {
	if id != s.id {
		return interactionsWireError(fmt.Errorf("interaction id changed from %q to %q", s.id, id))
	}
	return nil
}

// checkpoint retains final accounting only after an explicit terminal status.
// An in-progress checkpoint cannot establish the completed interaction's usage.
// Later step content invalidates this snapshot; an explicit terminal usage
// object supersedes it, including explicit zero counts.
func (s *interactionsUpstreamState) checkpoint(e geminiinteractions.Event) error {
	if err := s.checkIdentity(e.InteractionID); err != nil {
		return err
	}
	if e.Status != s.checkpointStatus {
		s.checkpointUsage = nil
	}
	s.checkpointStatus = e.Status
	if _, err := interactionsTerminal(geminiinteractions.Interaction{Status: e.Status}); err != nil {
		s.checkpointUsage = nil
	} else if e.Usage != nil {
		s.checkpointUsage = e.Usage
	}
	return nil
}

func (s *interactionsUpstreamState) complete(v geminiinteractions.Interaction) ([]ResponsesSSEEvent, error) {
	if err := s.checkIdentity(v.ID); err != nil {
		return nil, err
	}
	if s.open != nil {
		return nil, interactionsWireError(fmt.Errorf("the interaction ended with step %d open", s.next))
	}
	status, err := interactionsTerminal(v)
	if err != nil {
		return nil, err
	}
	s.ended = true
	if status == CanonicalResponseFailed {
		return nil, upstreamStreamFailure(interactionsFailure(v))
	}
	events, err := s.reconcile(v.Steps)
	if err != nil {
		return nil, err
	}
	if v.Usage == nil && v.Status == s.checkpointStatus {
		v.Usage = s.checkpointUsage
	}
	if err := interactionsMetadata(v, s.items.ctx, &s.items.report); err != nil {
		return nil, err
	}
	usage, err := interactionsUsage(v.Usage, &s.items.report)
	if err != nil {
		return nil, err
	}
	if s.items.usage, err = renderResponsesUsage(usage, s.items.policy, &s.items.report, true); err != nil {
		return nil, err
	}
	s.items.sawTerm, s.items.finishReason = true, "STOP"
	if status == CanonicalResponseIncomplete {
		s.items.finishReason = "MAX_TOKENS"
	}
	if v.Status == "requires_continuation" || len(v.ContinuationToken) > 0 {
		var token string
		if err := json.Unmarshal(v.ContinuationToken, &token); err != nil || token == "" {
			return nil, interactionsWireError(fmt.Errorf("continuation status %q lacks a continuation token", v.Status))
		}
		if err := s.items.continuation.offer(token); err != nil {
			return nil, err
		}
		s.items.continuation.reason = "CONTINUATION"
		s.items.finishReason = "CONTINUATION"
	}
	if s.items.continuation != nil {
		s.items.continuation.ready = true
	}
	s.items.heldTerminal = s.items.closeAllAndHold()
	if s.items.continuation.hopPending() {
		return events, nil
	}
	terminal, _ := s.items.releaseTerminal()
	return append(events, terminal...), nil
}

// reconcile verifies a provided terminal snapshot against the output already
// delivered. Input echoes and provider tools have their ordinary dispositions;
// they do not shift the output prefix. Complete new tail steps can still be
// delivered in order, but earlier content cannot be changed or removed.
func (s *interactionsUpstreamState) reconcile(steps []geminiinteractions.Step) ([]ResponsesSSEEvent, error) {
	if steps == nil {
		return nil, nil // lifecycle resources may omit the steps entirely
	}
	observed, matched := len(s.steps), 0
	var events []ResponsesSSEEvent
	for i, step := range steps {
		switch step.Type {
		case "user_input":
			continue
		case "model_output", "thought", "function_call":
		default:
			if err := s.loseProviderStep(i); err != nil {
				return nil, err
			}
			continue
		}
		if matched < observed {
			if err := s.matchStep(s.steps[matched], step, i); err != nil {
				return nil, err
			}
			matched++
			continue
		}
		s.next, s.open = i, &interactionsOpenStep{step: step}
		start, err := s.start()
		if err != nil {
			return nil, err
		}
		stop, err := s.stop()
		if err != nil {
			return nil, err
		}
		s.open = nil
		s.next++
		events = append(events, start...)
		events = append(events, stop...)
	}
	if matched < observed {
		return nil, interactionsWireError(fmt.Errorf("terminal steps omit %d streamed output step(s)", observed-matched))
	}
	if added := len(s.steps) - observed; added > 0 {
		if err := s.items.report.Note(FeatureInteractionsTerminalSteps, "steps",
			fmt.Sprintf("%d complete output step(s) first supplied in the terminal resource were emitted after the matching streamed prefix", added)); err != nil {
			return nil, err
		}
	}
	return events, nil
}

func (s *interactionsUpstreamState) matchStep(observed, terminal geminiinteractions.Step, index int) error {
	path := fmt.Sprintf("steps[%d]", index)
	if terminal.Type == "model_output" {
		if message, failed := terminal.Failure(); failed {
			return upstreamStreamFailure(message)
		}
		text, all := geminiinteractions.Text(terminal.Content)
		if !all {
			return &UnrepresentableError{Protocol: string(UpstreamInteractions), Path: path,
				Detail: "only text output can be represented for this client"}
		}
		if err := interactionsAnnotations(terminal.Content, path, s.items.ctx, &s.items.report); err != nil {
			return err
		}
		terminal.Content = []geminiinteractions.Content{{Type: "text", Text: &text}}
	}
	if terminal.Type == "function_call" && len(terminal.Arguments) == 0 {
		terminal.Arguments = json.RawMessage("{}")
	}
	a, err := json.Marshal(observed)
	if err != nil {
		return err
	}
	b, err := json.Marshal(terminal)
	if err != nil {
		return err
	}
	equal, err := equalJSONDocuments(a, b)
	if err != nil {
		return interactionsWireError(err)
	}
	if !equal {
		// Both documents are bounded so the diagnostic stays client-safe.
		return interactionsWireError(fmt.Errorf("terminal %s does not match the streamed %s step: streamed %s terminal %s",
			path, observed.Type, boundDocument(a, 400), boundDocument(b, 400)))
	}
	return nil
}

// boundDocument shortens a JSON document for a bounded diagnostic.
func boundDocument(raw []byte, limit int) string {
	if len(raw) <= limit {
		return string(raw)
	}
	return string(raw[:limit]) + "..."
}
