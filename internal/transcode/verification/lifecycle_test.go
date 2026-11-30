package verification

import "testing"

func TestLifecycleProperties(t *testing.T) {
	for _, property := range AllProperties() {
		property := property
		t.Run(property.Name, func(t *testing.T) {
			if !property.Check(newRelationStates(CorrectRelation)) {
				t.Fatalf("property %q does not hold for the correct relation", property.Name)
			}
		})
	}
}

func TestLifecycleEveryStateInputPairIsDeterministic(t *testing.T) {
	states := Reachable(CorrectRelation)
	if len(states) < 20 {
		t.Fatalf("state space too small to be meaningful: %d states", len(states))
	}
	for _, s := range states {
		for _, in := range AllInputs() {
			transitions := CorrectRelation(s, in)
			if len(transitions) != 1 {
				t.Fatalf("state %+v input %s: got %d transitions, want 1", s, inputNames[in], len(transitions))
			}
		}
	}
	t.Logf("checked %d reachable states x %d inputs", len(states), inputCount)
}

// mutant is a deliberately wrong relation. Each one must be rejected by at
// least one property; a proof tool that cannot fail on corruption is useless.
type mutant struct {
	name     string
	relation Relation
	detector string
}

func mutants() []mutant {
	return []mutant{
		{
			name: "no_rules",
			relation: func(ModelState, inputKind) []Transition {
				return nil
			},
			detector: "totality",
		},
		{
			name: "ambiguous_rules",
			relation: func(s ModelState, in inputKind) []Transition {
				base := CorrectRelation(s, in)
				good := NewInitialState()
				if s == good && in == inStart {
					mutated := s
					mutated.Started = true
					return []Transition{
						{Next: mutated, Outputs: []outputKind{outStart}},
						{Next: s, Outputs: []outputKind{outReject}},
					}
				}
				return base
			},
			detector: "determinism",
		},
		{
			name: "close_unopened_block",
			relation: func(s ModelState, in inputKind) []Transition {
				tr := CorrectRelation(s, in)[0]
				if in == inBlockEnd && s.Active >= 0 {
					tr.Next.ClosedMask |= bit(15)
				}
				return []Transition{tr}
			},
			detector: "closed_blocks_previously_opened",
		},
		{
			name: "two_open_blocks",
			relation: func(s ModelState, in inputKind) []Transition {
				tr := CorrectRelation(s, in)[0]
				if in == inText && s.Started && s.Active < 0 && s.NextBlock == 1 {
					tr.Next.OpenMask |= bit(0)
				}
				return []Transition{tr}
			},
			detector: "at_most_one_open_block",
		},
		{
			name: "success_while_open",
			relation: func(s ModelState, in inputKind) []Transition {
				tr := CorrectRelation(s, in)[0]
				if in == inSuccess && s.Active >= 0 {
					tr.Outputs = []outputKind{outSuccess}
					tr.Next.Terminal = terminalSuccess
				}
				return []Transition{tr}
			},
			detector: "no_success_while_block_open",
		},
		{
			name: "reemit_terminal",
			relation: func(s ModelState, in inputKind) []Transition {
				tr := CorrectRelation(s, in)[0]
				if s.Terminal != terminalNone && in == inAfterTerminal && s.TerminalsEmitted <= 1 {
					tr.Next.TerminalsEmitted++
				}
				return []Transition{tr}
			},
			detector: "at_most_one_terminal",
		},
		{
			// A tool block opens with a gapped ordinal instead of the next
			// dense value. The correct apply assigns NextToolOrdinal and then
			// increments it; assigning the post-increment value leaves a gap.
			name: "sparse_tool_ordinal",
			relation: func(s ModelState, in inputKind) []Transition {
				tr := CorrectRelation(s, in)[0]
				if len(tr.Outputs) > 0 && tr.Outputs[len(tr.Outputs)-1] == outToolStart && tr.Next.Active >= 0 {
					idx := tr.Next.Active
					tr.Next.ToolOrdinals[idx] = tr.Next.NextToolOrdinal
				}
				return []Transition{tr}
			},
			detector: "tool_ordinals_dense",
		},
		{
			// A later delta corrupts the identity of an already-open tool
			// block. The assignment happens only at block open; every other
			// transition must leave it untouched.
			name: "shift_tool_ordinal",
			relation: func(s ModelState, in inputKind) []Transition {
				tr := CorrectRelation(s, in)[0]
				if in == inToolDelta && s.Active >= 0 && s.OpenedMask&bit(s.Active)&s.ToolMask != 0 {
					tr.Next.ToolOrdinals[s.Active]++
				}
				return []Transition{tr}
			},
			detector: "tool_ordinals_stable",
		},
		{
			// A zero-argument tool block closed at finish (the block_end path)
			// loses the synthesized "{}" arguments event.
			name: "drop_braces_block_end",
			relation: func(s ModelState, in inputKind) []Transition {
				tr := CorrectRelation(s, in)[0]
				if in == inBlockEnd && s.Active >= 0 && s.ActiveKind == blockTool && s.ArgBytes[s.Active] == 0 {
					if len(tr.Outputs) > 0 && tr.Outputs[0] == outToolDeltaEmpty {
						tr.Outputs = tr.Outputs[1:]
					}
				}
				return []Transition{tr}
			},
			detector: "zero_arg_tool_synthesis",
		},
		{
			// A zero-argument tool block closed at a content phase switch (the
			// switch_block path, production's closePendingToolCalls) loses the
			// synthesized "{}". This is the path the original model missed.
			name: "drop_braces_switch_block",
			relation: func(s ModelState, in inputKind) []Transition {
				tr := CorrectRelation(s, in)[0]
				if s.Active >= 0 && s.Started && s.Terminal == terminalNone &&
					isContentStart(in) && kindOf(in) != s.ActiveKind &&
					s.ActiveKind == blockTool && s.ArgBytes[s.Active] == 0 {
					if len(tr.Outputs) > 0 && tr.Outputs[0] == outToolDeltaEmpty {
						tr.Outputs = tr.Outputs[1:]
					}
				}
				return []Transition{tr}
			},
			detector: "zero_arg_tool_synthesis",
		},
		{
			// The synthesized "{}" arrives after the block it belongs to has
			// already closed.
			name: "braces_after_block_end",
			relation: func(s ModelState, in inputKind) []Transition {
				tr := CorrectRelation(s, in)[0]
				if len(tr.Outputs) > 1 && tr.Outputs[0] == outToolDeltaEmpty {
					tr.Outputs[0], tr.Outputs[1] = tr.Outputs[1], tr.Outputs[0]
				}
				return []Transition{tr}
			},
			detector: "zero_arg_tool_synthesis",
		},
		{
			name: "exceed_budget",
			relation: func(s ModelState, in inputKind) []Transition {
				tr := CorrectRelation(s, in)[0]
				if in == inText && s.Started && s.Active >= 0 && s.Events > 0 {
					tr.Next.Events++
				}
				return []Transition{tr}
			},
			detector: "within_budget",
		},
	}
}

func TestMutantsAreDetected(t *testing.T) {
	for _, m := range mutants() {
		m := m
		t.Run(m.name, func(t *testing.T) {
			rs := newRelationStates(m.relation)
			caughtBy := map[string]bool{}
			for _, property := range AllProperties() {
				if !property.Check(rs) {
					caughtBy[property.Name] = true
				}
			}
			if !caughtBy[m.detector] {
				t.Fatalf("mutant %q evaded detector %q; caught by %v", m.name, m.detector, keys(caughtBy))
			}
		})
	}
}

func TestZeroArgToolClosePathsAreReachable(t *testing.T) {
	// Both close paths must actually occur on reachable states; otherwise a
	// mutant dropping the synthesis on one path could evade the detector
	// vacuously because that path is never taken.
	var sawBlockEnd, sawSwitch bool
	for _, s := range Reachable(CorrectRelation) {
		for _, in := range AllInputs() {
			for _, tr := range CorrectRelation(s, in) {
				for i := int8(0); i < maxAbstractBlocks; i++ {
					mask := bit(i)
					if s.OpenMask&mask == 0 || s.ToolMask&mask == 0 || s.ArgBytes[i] != 0 {
						continue
					}
					if tr.Next.OpenMask&mask != 0 {
						continue
					}
					if in == inBlockEnd {
						sawBlockEnd = true
					} else {
						sawSwitch = true
					}
				}
			}
		}
	}
	if !sawBlockEnd || !sawSwitch {
		t.Fatalf("zero-arg tool close paths not both reachable: block_end=%v switch=%v", sawBlockEnd, sawSwitch)
	}
}

func keys(m map[string]bool) []string {
	var out []string
	for name := range m {
		out = append(out, name)
	}
	return out
}

func TestMutantReportCoversProperties(t *testing.T) {
	properties := map[string]bool{}
	for _, property := range AllProperties() {
		properties[property.Name] = false
	}
	for _, m := range mutants() {
		if _, ok := properties[m.detector]; !ok {
			t.Fatalf("mutant %q names unknown detector %q", m.name, m.detector)
		}
		properties[m.detector] = true
	}
	for name, covered := range properties {
		if !covered {
			t.Fatalf("property %q has no mutant", name)
		}
	}
}
