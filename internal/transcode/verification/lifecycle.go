// Package verification contains executable proof models for the transcoding
// stream lifecycle. It is a test-only package: nothing in the request path
// imports it. The package boundary exists so proof state and its mutants can
// never be wired into production behavior.
//
// The model is a finite abstraction of the production stream machines. It
// keeps the same budget dimensions as internal/transcode/stream_budget.go
// (events, parts/items, tool calls, state entries, semantic bytes) but uses
// small abstract caps so the whole state space can be enumerated. The
// structural facts proved here — guarded transitions, charge-before-mutation,
// bracket discipline, deferred terminal metadata, single terminal — are the
// invariants the production constants bound, not the constants themselves.
package verification

import "math/bits"

// Abstract budget caps. These stand in for maxStreamTotalEvents,
// maxStreamTotalParts, maxStreamToolCalls, maxStreamStateEntries and
// maxStreamTotalAccumulatedBytes respectively. Keeping them small is what
// makes exhaustive reachability finite.
const (
	maxAbstractEvents       int8 = 12
	maxAbstractBlocks       int8 = 3
	maxAbstractToolCalls    int8 = 2
	maxAbstractStateEntries int8 = 8
	maxAbstractSemantic     int8 = 8
)

// inputKind is the finite abstract alphabet. Each member names the production
// boundary it abstracts in the transition rules below.
type inputKind uint8

const (
	inStart         inputKind = iota // stream_start / response.created / message_start
	inText                           // text delta
	inReasoning                      // reasoning or thinking delta
	inToolStart                      // tool_call header / content_block_start(tool)
	inToolDelta                      // tool argument fragment
	inBlockEnd                       // content_block_stop / output_item.done
	inFinish                         // finish_reason / finishReason / message_delta
	inUsage                          // usage / usageMetadata
	inSuccess                        // explicit success terminal
	inError                          // explicit error terminal
	inEOF                            // upstream EOF after a finish condition
	inAfterTerminal                  // any frame delivered after a terminal
	inputCount
)

var inputNames = [...]string{
	"start", "text", "reasoning", "tool_start", "tool_delta", "block_end",
	"finish", "usage", "success", "error", "eof", "after_terminal",
}

// AllInputs returns the complete abstract alphabet in a fixed order.
func AllInputs() []inputKind {
	out := make([]inputKind, 0, inputCount)
	for i := inputKind(0); i < inputCount; i++ {
		out = append(out, i)
	}
	return out
}

// terminalKind records whether a terminal was latched.
type terminalKind uint8

const (
	terminalNone terminalKind = iota
	terminalSuccess
	terminalError
)

// blockKind is the kind of the currently open content block.
type blockKind uint8

const (
	blockNone blockKind = iota
	blockText
	blockReasoning
	blockTool
)

// outputKind labels what a transition emits. Terminal outputs are the only
// ones counted by the single-terminal invariant.
type outputKind uint8

const (
	outStart outputKind = iota
	outBlockStart
	outToolStart
	outDelta
	outToolDeltaEmpty // synthesized "{}" for a zero-argument tool call
	outBlockEnd
	outDeferred // finish/usage parked in the deferred register
	outSuccess
	outError
	outReject
	outputCount
)

// IsTerminalOutput reports whether an emitted label ends the stream.
func IsTerminalOutput(o outputKind) bool {
	return o == outSuccess || o == outError
}

// ModelState is the finite register vector of the abstract transducer. Every
// field has a comparable type so states can be used as map keys during BFS.
type ModelState struct {
	Started bool

	OpenMask   uint16 // bit i: block i is open
	Active     int8   // active block index, -1 when none
	ActiveKind blockKind

	OpenedMask uint16 // bit i: block i was opened
	ClosedMask uint16 // bit i: block i was closed
	ToolMask   uint16 // bit i: block i is a tool-call block (identity-bearing)

	NextBlock int8

	Terminal         terminalKind
	TerminalsEmitted uint8

	DeferredFinish bool
	DeferredUsage  bool

	ToolOrdinals    [maxAbstractBlocks]int8 // block index -> dense target ordinal
	NextToolOrdinal int8
	ArgBytes        [maxAbstractBlocks]int8

	Events       int8
	Parts        int8
	ToolCalls    int8
	StateEntries int8
	Semantic     int8
}

// NewInitialState returns the state before any frame is processed. The -1
// active index mirrors the -1 block index used by the production stream
// contexts before the first content block opens.
func NewInitialState() ModelState {
	return ModelState{Active: -1}
}

// Transition is one abstract step: the successor state and the labels emitted
// while taking it.
type Transition struct {
	Next    ModelState
	Outputs []outputKind
}

// rule is a guarded transition. Guards must be pairwise disjoint for the
// relation to be deterministic; the fallback rule's guard is the negation of
// their union, which makes the relation total.
type rule struct {
	name  string
	guard func(ModelState, inputKind) bool
	apply func(ModelState, inputKind) Transition
}

func bit(index int8) uint16 { return uint16(1) << uint(index) }

func canCharge(s ModelState, events, parts, tools, entries, semantic int8) bool {
	return s.Events+events <= maxAbstractEvents &&
		s.Parts+parts <= maxAbstractBlocks &&
		s.ToolCalls+tools <= maxAbstractToolCalls &&
		s.StateEntries+entries <= maxAbstractStateEntries &&
		s.Semantic+semantic <= maxAbstractSemantic
}

func isContentStart(in inputKind) bool {
	return in == inText || in == inReasoning || in == inToolStart
}

func isDelta(in inputKind) bool {
	return in == inText || in == inReasoning || in == inToolDelta
}

func kindOf(in inputKind) blockKind {
	switch in {
	case inText:
		return blockText
	case inReasoning:
		return blockReasoning
	case inToolStart:
		return blockTool
	default:
		return blockNone
	}
}

func deltaCompatible(in inputKind, open blockKind) bool {
	switch in {
	case inText:
		return open == blockText
	case inReasoning:
		return open == blockReasoning
	case inToolDelta:
		return open == blockTool
	default:
		return false
	}
}

func primaryRules() []rule {
	return []rule{
		{
			// Abstracts stream_start, response.created and message_start: the
			// first frame pins exchange identity and opens the stream.
			name: "start",
			guard: func(s ModelState, in inputKind) bool {
				return in == inStart && !s.Started && s.Terminal == terminalNone &&
					canCharge(s, 1, 0, 0, 1, 0)
			},
			apply: func(s ModelState, _ inputKind) Transition {
				s.Started = true
				s.Events++
				s.StateEntries++
				return Transition{Next: s, Outputs: []outputKind{outStart}}
			},
		},
		{
			// Abstracts the first content_block_start in chatResponsesStreamState
			// and geminiResponsesStreamState, and output_item.added followed by
			// content_part.added in anthropicResponsesStreamState.
			name: "open_block",
			guard: func(s ModelState, in inputKind) bool {
				tool := in == inToolStart
				extra := int8(0)
				if tool {
					extra = 1
				}
				return isContentStart(in) && s.Started && s.Terminal == terminalNone &&
					s.Active < 0 && s.NextBlock < maxAbstractBlocks &&
					canCharge(s, 1, 1, extra, 2+extra, 0)
			},
			apply: func(s ModelState, in inputKind) Transition {
				index := s.NextBlock
				s.NextBlock++
				s.OpenedMask |= bit(index)
				s.OpenMask |= bit(index)
				s.Active = index
				s.ActiveKind = kindOf(in)
				s.Parts++
				s.StateEntries += 2
				s.Events++
				out := outBlockStart
				if in == inToolStart {
					ordinal := s.NextToolOrdinal
					s.NextToolOrdinal++
					s.ToolOrdinals[index] = ordinal
					s.ToolMask |= bit(index)
					s.ArgBytes[index] = 0
					s.ToolCalls++
					s.StateEntries++
					out = outToolStart
				}
				return Transition{Next: s, Outputs: []outputKind{out}}
			},
		},
		{
			// Abstracts a phase switch: chatResponsesStreamState closes the
			// pending tool/text item before opening the next one, and the
			// Anthropic state emits content_block_stop before the next start.
			name: "switch_block",
			guard: func(s ModelState, in inputKind) bool {
				if !isContentStart(in) || !s.Started || s.Terminal != terminalNone ||
					s.Active < 0 || kindOf(in) == s.ActiveKind ||
					s.NextBlock >= maxAbstractBlocks {
					return false
				}
				extra := int8(0)
				if in == inToolStart {
					extra = 1
				}
				return canCharge(s, 1, 1, extra, 2+extra, 0)
			},
			apply: func(s ModelState, in inputKind) Transition {
				old := s.Active
				oldKind := s.ActiveKind
				s.OpenMask &^= bit(old)
				s.ClosedMask |= bit(old)
				// A tool block that received no argument bytes synthesizes the
				// empty object before its close, exactly as block_end does.
				// This mirrors chatResponsesStreamState.closePendingToolCalls
				// -> toolCallClosure, which is invoked at a content phase
				// transition as well as at finish. The read of ArgBytes[old]
				// precedes any write: the newly opened block has a different
				// index (index = NextBlock > old).
				outputs := []outputKind{outBlockEnd}
				if oldKind == blockTool && s.ArgBytes[old] == 0 {
					outputs = []outputKind{outToolDeltaEmpty, outBlockEnd}
				}
				index := s.NextBlock
				s.NextBlock++
				s.OpenedMask |= bit(index)
				s.OpenMask |= bit(index)
				s.Active = index
				s.ActiveKind = kindOf(in)
				s.Parts++
				s.StateEntries += 2
				s.Events++
				if in == inToolStart {
					ordinal := s.NextToolOrdinal
					s.NextToolOrdinal++
					s.ToolOrdinals[index] = ordinal
					s.ToolMask |= bit(index)
					s.ArgBytes[index] = 0
					s.ToolCalls++
					s.StateEntries++
					outputs = append(outputs, outToolStart)
				} else {
					outputs = append(outputs, outBlockStart)
				}
				return Transition{Next: s, Outputs: outputs}
			},
		},
		{
			// Abstracts text_delta, reasoning_delta and function_call_arguments
			// delta accumulation in chatstreamdelta.go, geministreamparts.go and
			// anthropicresponsesparts.go. The charge happens before the mutation.
			name: "delta_same_block",
			guard: func(s ModelState, in inputKind) bool {
				return isDelta(in) && s.Started && s.Terminal == terminalNone &&
					s.Active >= 0 && deltaCompatible(in, s.ActiveKind) &&
					canCharge(s, 1, 0, 0, 0, 1)
			},
			apply: func(s ModelState, in inputKind) Transition {
				s.Events++
				s.Semantic++
				if in == inToolDelta {
					s.ArgBytes[s.Active]++
				}
				return Transition{Next: s, Outputs: []outputKind{outDelta}}
			},
		},
		{
			// Abstracts content_block_stop / output_item.done. A tool block that
			// emitted no argument bytes synthesizes "{}" before closing, matching
			// chatResponsesStreamState.toolCallClosure. The event charge precedes
			// the mutation, as in streamBudget.addEvent.
			name: "block_end",
			guard: func(s ModelState, in inputKind) bool {
				return in == inBlockEnd && s.Started && s.Terminal == terminalNone &&
					s.Active >= 0 && canCharge(s, 1, 0, 0, 0, 0)
			},
			apply: func(s ModelState, _ inputKind) Transition {
				s.OpenMask &^= bit(s.Active)
				s.ClosedMask |= bit(s.Active)
				outputs := []outputKind{outBlockEnd}
				if s.ActiveKind == blockTool && s.ArgBytes[s.Active] == 0 {
					outputs = []outputKind{outToolDeltaEmpty, outBlockEnd}
				}
				s.Active = -1
				s.ActiveKind = blockNone
				s.Events++
				return Transition{Next: s, Outputs: outputs}
			},
		},
		{
			// Abstracts a premature finish_reason / finishReason / message_delta:
			// the fact is parked in the deferred register, never emitted as a
			// terminal while a block remains open.
			name: "defer_finish",
			guard: func(s ModelState, in inputKind) bool {
				return in == inFinish && s.Started && s.Terminal == terminalNone &&
					canCharge(s, 1, 0, 0, 0, 0)
			},
			apply: func(s ModelState, _ inputKind) Transition {
				s.DeferredFinish = true
				s.Events++
				return Transition{Next: s, Outputs: []outputKind{outDeferred}}
			},
		},
		{
			// Abstracts usage / usageMetadata arriving before or with a final
			// content chunk. It is absorbed, never emitted before block close.
			name: "defer_usage",
			guard: func(s ModelState, in inputKind) bool {
				return in == inUsage && s.Started && s.Terminal == terminalNone &&
					canCharge(s, 1, 0, 0, 0, 0)
			},
			apply: func(s ModelState, _ inputKind) Transition {
				s.DeferredUsage = true
				s.Events++
				return Transition{Next: s, Outputs: []outputKind{outDeferred}}
			},
		},
		{
			// Abstracts EOF release after a finish condition in
			// chatstreamterminal.go releaseTerminal and
			// geministreamterminal.go FinalizeEOF.
			name: "eof_release",
			guard: func(s ModelState, in inputKind) bool {
				return in == inEOF && s.Started && s.Terminal == terminalNone &&
					s.Active < 0 && s.DeferredFinish && canCharge(s, 1, 0, 0, 0, 0)
			},
			apply: func(s ModelState, _ inputKind) Transition {
				s.Terminal = terminalSuccess
				s.TerminalsEmitted++
				s.Events++
				return Transition{Next: s, Outputs: []outputKind{outSuccess}}
			},
		},
		{
			// Abstracts an explicit success terminal (response.completed,
			// message_stop, or a Gemini terminal chunk).
			name: "explicit_success",
			guard: func(s ModelState, in inputKind) bool {
				return in == inSuccess && s.Started && s.Terminal == terminalNone &&
					s.Active < 0 && canCharge(s, 1, 0, 0, 0, 0)
			},
			apply: func(s ModelState, _ inputKind) Transition {
				s.Terminal = terminalSuccess
				s.TerminalsEmitted++
				s.Events++
				return Transition{Next: s, Outputs: []outputKind{outSuccess}}
			},
		},
		{
			// Abstracts an error terminal from a converted upstream error frame
			// or a local truncation. An error may cut an open block; no success
			// terminal may follow it. Production charges addEvent before every
			// event, including error terminals (responses_stream_fsm.Validate),
			// so the abstract rule charges too. The guard stays unconditional:
			// when the budget is exhausted production still latches an error
			// terminal (as a budget error), so the abstract machine must not
			// model that path as a fallback reject.
			name: "error_terminal",
			guard: func(s ModelState, in inputKind) bool {
				return in == inError && s.Terminal == terminalNone
			},
			apply: func(s ModelState, _ inputKind) Transition {
				if canCharge(s, 1, 0, 0, 0, 0) {
					s.Events++
				}
				s.Terminal = terminalError
				s.TerminalsEmitted++
				return Transition{Next: s, Outputs: []outputKind{outError}}
			},
		},
		{
			// Abstracts the converter latches and the reader's terminal stop: a
			// frame after the terminal is rejected, never converted.
			name: "after_terminal_reject",
			guard: func(s ModelState, _ inputKind) bool {
				return s.Terminal != terminalNone
			},
			apply: func(s ModelState, _ inputKind) Transition {
				return Transition{Next: s, Outputs: []outputKind{outReject}}
			},
		},
		{
			// Abstracts the FSM's "event before stream start" rejection.
			name: "before_start_reject",
			guard: func(s ModelState, in inputKind) bool {
				return !s.Started && in != inStart && in != inError && s.Terminal == terminalNone
			},
			apply: func(s ModelState, _ inputKind) Transition {
				return Transition{Next: s, Outputs: []outputKind{outReject}}
			},
		},
	}
}

// fallbackGuard is the negation of the union of all primary guards. Adding it
// as the last rule is what makes the disjunction of guards a tautology without
// introducing an overlap.
func fallbackGuard(rules []rule) func(ModelState, inputKind) bool {
	return func(s ModelState, in inputKind) bool {
		for _, r := range rules {
			if r.guard(s, in) {
				return false
			}
		}
		return true
	}
}

func rejectTransition(s ModelState, _ inputKind) Transition {
	return Transition{Next: s, Outputs: []outputKind{outReject}}
}

// Relation maps a state and input to every enabled transition. A well-formed
// relation has exactly one entry for each pair.
type Relation func(ModelState, inputKind) []Transition

// CorrectRelation is the guarded transition relation of the abstract model.
func CorrectRelation(s ModelState, in inputKind) []Transition {
	return Fire(primaryRules(), s, in)
}

// Fire applies a rule set to a state and input, returning every matching
// transition. No randomness and no ordering-dependent choice: enumeration is
// deterministic and complete.
func Fire(rules []rule, s ModelState, in inputKind) []Transition {
	all := append([]rule(nil), rules...)
	all = append(all, rule{name: "fallback", guard: fallbackGuard(rules), apply: rejectTransition})
	var results []Transition
	for _, r := range all {
		if r.guard(s, in) {
			results = append(results, r.apply(s, in))
		}
	}
	return results
}

// Reachable performs a breadth-first traversal of a relation from the initial
// state. All enabled transitions are followed, so a non-deterministic mutant
// cannot hide a bad successor by ordering its rules differently.
func Reachable(rel Relation) []ModelState {
	start := NewInitialState()
	seen := map[ModelState]struct{}{start: {}}
	queue := []ModelState{start}
	for len(queue) > 0 {
		s := queue[0]
		queue = queue[1:]
		for _, in := range AllInputs() {
			for _, tr := range rel(s, in) {
				if _, ok := seen[tr.Next]; ok {
					continue
				}
				seen[tr.Next] = struct{}{}
				queue = append(queue, tr.Next)
			}
		}
	}
	out := make([]ModelState, 0, len(seen))
	for s := range seen {
		out = append(out, s)
	}
	return out
}

// relationStates carries one relation and its reachable-state set. The
// property functions accept it so the property test and the mutant test share
// the same check implementations, while the mutant test computes reachability
// once per relation instead of once per property.
type relationStates struct {
	relation Relation
	states   []ModelState
}

func newRelationStates(rel Relation) relationStates {
	return relationStates{relation: rel, states: Reachable(rel)}
}

// Property is an invariant over the labeled transition system.
type Property struct {
	Name  string
	Check func(relationStates) bool
}

// AllProperties returns the invariants the model must satisfy. Each one is a
// mechanical check over reachable states and inputs.
func AllProperties() []Property {
	return []Property{
		{Name: "totality", Check: checkTotality},
		{Name: "determinism", Check: checkDeterminism},
		{Name: "closed_blocks_previously_opened", Check: func(rs relationStates) bool {
			return closedPreviouslyOpened(rs.states)
		}},
		{Name: "at_most_one_open_block", Check: func(rs relationStates) bool {
			return atMostOneOpen(rs.states)
		}},
		{Name: "no_success_while_block_open", Check: func(rs relationStates) bool {
			return noSuccessWhileOpen(rs.relation, rs.states)
		}},
		{Name: "at_most_one_terminal", Check: func(rs relationStates) bool {
			return atMostOneTerminal(rs.states)
		}},
		{Name: "tool_ordinals_dense", Check: func(rs relationStates) bool {
			return toolOrdinalsDense(rs.states)
		}},
		{Name: "tool_ordinals_stable", Check: func(rs relationStates) bool {
			return toolOrdinalsStable(rs.relation, rs.states)
		}},
		{Name: "zero_arg_tool_synthesis", Check: func(rs relationStates) bool {
			return zeroArgToolSynthesis(rs.relation, rs.states)
		}},
		{Name: "within_budget", Check: func(rs relationStates) bool {
			return withinBudget(rs.states)
		}},
	}
}

func checkTotality(rs relationStates) bool {
	for _, s := range rs.states {
		for _, in := range AllInputs() {
			if len(rs.relation(s, in)) == 0 {
				return false
			}
		}
	}
	return true
}

func checkDeterminism(rs relationStates) bool {
	for _, s := range rs.states {
		for _, in := range AllInputs() {
			if len(rs.relation(s, in)) != 1 {
				return false
			}
		}
	}
	return true
}

func closedPreviouslyOpened(states []ModelState) bool {
	for _, s := range states {
		if s.ClosedMask&^s.OpenedMask != 0 {
			return false
		}
	}
	return true
}

func atMostOneOpen(states []ModelState) bool {
	for _, s := range states {
		if bits.OnesCount16(s.OpenMask) > 1 {
			return false
		}
	}
	return true
}

func noSuccessWhileOpen(rel Relation, states []ModelState) bool {
	for _, s := range states {
		if s.Terminal == terminalSuccess && s.OpenMask != 0 {
			return false
		}
		for _, in := range AllInputs() {
			for _, tr := range rel(s, in) {
				for _, out := range tr.Outputs {
					if out == outSuccess && s.OpenMask != 0 {
						return false
					}
				}
			}
		}
	}
	return true
}

func atMostOneTerminal(states []ModelState) bool {
	for _, s := range states {
		if s.TerminalsEmitted > 1 {
			return false
		}
	}
	return true
}

// toolOrdinalsDense proves the target tool ordinals form the contiguous run
// 0..n-1 with no gaps and no duplicates, where n is the number of tool blocks
// opened so far. This is the abstract counterpart of the production rule that
// tool-call indices are re-based to a dense sequence rather than forwarding a
// sparse upstream index (see stream_converters_test.go and the GEMINI.md
// "tool-call identity" invariant). The check is a state invariant, so a gap or
// a collision introduced by any transition is caught on the reachable state.
func toolOrdinalsDense(states []ModelState) bool {
	for _, s := range states {
		tools := s.OpenedMask & s.ToolMask
		count := bits.OnesCount16(tools)
		if int8(count) != s.NextToolOrdinal {
			return false
		}
		var assigned uint16
		for i := int8(0); i < maxAbstractBlocks; i++ {
			if tools&bit(i) == 0 {
				continue
			}
			ord := s.ToolOrdinals[i]
			if ord < 0 || ord >= int8(count) || assigned&bit(ord) != 0 {
				return false
			}
			assigned |= bit(ord)
		}
	}
	return true
}

// toolOrdinalsStable proves no transition rewrites the ordinal of a block that
// was already opened as a tool. Identity pins must survive every later delta,
// switch, deferral, and terminal transition; an ordinal is assigned exactly
// once, when its block opens.
func toolOrdinalsStable(rel Relation, states []ModelState) bool {
	for _, s := range states {
		assigned := s.OpenedMask & s.ToolMask
		if assigned == 0 {
			continue
		}
		for _, in := range AllInputs() {
			for _, tr := range rel(s, in) {
				for i := int8(0); i < maxAbstractBlocks; i++ {
					if assigned&bit(i) != 0 && tr.Next.ToolOrdinals[i] != s.ToolOrdinals[i] {
						return false
					}
				}
			}
		}
	}
	return true
}

// zeroArgToolSynthesis proves that every transition closing a tool block that
// received no argument bytes emits the synthesized empty object before the
// close. Production does this in chatResponsesStreamState.toolCallClosure
// (chatstreamtools.go): an empty argument accumulation becomes "{}". That
// closure is invoked both at finish and at a content phase transition via
// closePendingToolCalls (chatstreamdelta.go), so the client must never see a
// tool block close without its arguments event. The check is over transitions
// rather than states, so a close path that forgot the synthesis — as the
// switch_block rule originally did — is caught as a counterexample.
func zeroArgToolSynthesis(rel Relation, states []ModelState) bool {
	for _, s := range states {
		for _, in := range AllInputs() {
			for _, tr := range rel(s, in) {
				for i := int8(0); i < maxAbstractBlocks; i++ {
					mask := bit(i)
					if s.OpenMask&mask == 0 || s.ToolMask&mask == 0 || s.ArgBytes[i] != 0 {
						continue
					}
					// This tool block was open with no argument bytes. If the
					// transition closes it, the empty object must be emitted.
					if tr.Next.OpenMask&mask != 0 {
						continue
					}
					if !containsOutput(tr.Outputs, outToolDeltaEmpty) {
						return false
					}
				}
			}
		}
	}
	return true
}

func containsOutput(outputs []outputKind, want outputKind) bool {
	for _, o := range outputs {
		if o == want {
			return true
		}
	}
	return false
}

func withinBudget(states []ModelState) bool {
	for _, s := range states {
		if s.Events > maxAbstractEvents || s.Parts > maxAbstractBlocks ||
			s.ToolCalls > maxAbstractToolCalls || s.StateEntries > maxAbstractStateEntries ||
			s.Semantic > maxAbstractSemantic {
			return false
		}
	}
	return true
}

// InputIndex maps a Quint/ITF input name to the abstract alphabet index used
// by the Go model. It exists solely so the integration harness can replay
// model-checker traces against CorrectRelation without duplicating the
// alphabet encoding in a second package.
func InputIndex(name string) (int, bool) {
	for i, candidate := range inputNames {
		if candidate == name {
			return i, true
		}
	}
	return 0, false
}

// FireNamed applies the correct relation by alphabet index and returns the
// successor state plus the emitted output labels by name. A nil result means
// the input name was outside the finite alphabet.
func FireNamed(s ModelState, inputIndex int) (ModelState, []string) {
	if inputIndex < 0 || inputIndex >= int(inputCount) {
		return s, nil
	}
	transitions := CorrectRelation(s, inputKind(inputIndex))
	if len(transitions) != 1 {
		return s, nil
	}
	tr := transitions[0]
	names := make([]string, 0, len(tr.Outputs))
	for _, o := range tr.Outputs {
		names = append(names, outputName(o))
	}
	return tr.Next, names
}

func outputName(o outputKind) string {
	switch o {
	case outStart:
		return "start"
	case outBlockStart:
		return "block_start"
	case outToolStart:
		return "tool_start"
	case outDelta:
		return "delta"
	case outToolDeltaEmpty:
		return "tool_delta_empty"
	case outBlockEnd:
		return "block_end"
	case outDeferred:
		return "deferred"
	case outSuccess:
		return "success"
	case outError:
		return "error"
	case outReject:
		return "reject"
	default:
		return "unknown"
	}
}
