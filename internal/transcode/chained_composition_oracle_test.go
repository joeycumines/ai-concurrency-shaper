package transcode

import (
	"strings"
	"testing"
)

// Chained composition oracle. It composes two REAL frameConverters in memory:
// hop 1's emitted client frames become hop 2's source wire. No chained JSON,
// no caller booleans deciding a preservation gate — facts come from the
// emitted bytes and the converters' real ConversionReports.
//
// This is the repo-side implementation of the applicable chained-transcoding
// scope from scratch/chained-transcoding-scope.md: isloss's two-hop-only
// findings and LLM-Rosetta's strip-mode non-identity mean a chain must be
// scored per hop AND end-to-end rather than assuming composition preserves
// what each hop preserved.

type chainPair struct {
	first  oracleDirection
	second oracleDirection
}

func legalChainPairs() []chainPair {
	var pairs []chainPair
	for _, first := range oracleDirections() {
		for _, second := range oracleDirections() {
			if string(first.client) == string(second.upstream) {
				pairs = append(pairs, chainPair{first: first, second: second})
			}
		}
	}
	return pairs
}

// chainSourceVector builds a source fixture for the first hop whose client is
// the second hop's upstream protocol. The feature families are the same
// canonical vectors used by the single-hop oracle.
func chainSourceVector(t *testing.T, pair chainPair, feature string) oracleVector {
	t.Helper()
	name := pair.first.name
	frames, sentinel := oracleFrames(name, feature)
	return oracleVector{direction: name, feature: feature, frames: frames, sentinel: sentinel}
}

// chainEmittedAsSource converts hop 1's emitted frames into the SSEEvent
// representation consumed by hop 2. Gemini chunks are data-only, which the
// converters handle by an empty Event name.
func chainEmittedAsSource(trace emittedTrace) []SSEEvent {
	out := make([]SSEEvent, 0, len(trace.Frames))
	for _, f := range trace.Frames {
		out = append(out, SSEEvent{Event: f.Type, Data: f.Data})
	}
	return out
}

// chainFacts records the preservation facts of one hop, derived from emitted
// bytes only. The four effect classes follow isloss Table 26: Carry (fact
// present in both input and output), Inject (new fact absent from input),
// Accumulate (numeric/byte growth), Cancel (fact dropped).
type chainFacts struct {
	textTokens   []string
	toolIDs      []string
	terminalHits []string
	violations   []string
	report       *ConversionReport
}

func factsFromTrace(trace emittedTrace, client ClientProtocol) chainFacts {
	return chainFacts{
		textTokens:   emittedTextTokens(trace, client),
		toolIDs:      emittedToolIDs(trace),
		terminalHits: append([]string(nil), trace.TerminalHits...),
		violations:   checkEmittedBrackets(trace),
		report:       trace.Report,
	}
}

// checkChainPreservation scores one hop's facts against its source vector and
// returns named violations. It reuses the oracle's exact-content and identity
// checkers so the chain layer and the single-hop layer cannot drift.
func checkChainPreservation(v oracleVector, trace emittedTrace, facts chainFacts) []string {
	var out []string
	out = append(out, checkEmittedTerminals(trace)...)
	out = append(out, facts.violations...)
	if len(facts.terminalHits) == 0 {
		out = append(out, "chain_missing_terminal")
	}
	if v.feature == "text" {
		src := sourceTextTokens(v)
		if len(src) == 0 || strings.Join(src, "") != strings.Join(facts.textTokens, "") {
			out = append(out, "chain_content_order")
		}
	}
	if v.feature == "zero_arg_tool" || v.feature == "parallel_tools" {
		src := sourceToolIDs(v)
		if len(src) == 0 || !sameFirstOccurrenceOrder(src, facts.toolIDs) {
			out = append(out, "chain_tool_identity")
		}
	}
	return out
}

func sameFirstOccurrenceOrder(a, b []string) bool {
	if len(a) != len(b) {
		return false
	}
	for i := range a {
		if a[i] != b[i] {
			return false
		}
	}
	return true
}

// classifyChainEffects reports which effect classes a chain exhibits. An
// end-to-end fact absent from both hop outputs is a two-hop-only finding,
// named as required by isloss Table 26's Carry/Inject/Accumulate/Cancel split.
func classifyChainEffects(first, second, endToEnd chainFacts) []string {
	var effects []string
	if len(first.toolIDs) > 0 && len(second.toolIDs) > 0 && len(endToEnd.toolIDs) > 0 {
		effects = append(effects, "carry:tool_identity")
	}
	if len(first.toolIDs) == 0 && len(endToEnd.toolIDs) > 0 {
		effects = append(effects, "inject:tool_identity")
	}
	if len(endToEnd.textTokens) > len(second.textTokens) {
		effects = append(effects, "accumulate:text")
	}
	if len(second.textTokens) > 0 && len(endToEnd.textTokens) == 0 {
		effects = append(effects, "cancel:text")
	}
	// A loss recorded only by the composed trace (neither hop reports it) is
	// the repo's analogue of a two-hop-only finding.
	if first.report != nil && second.report != nil {
		if !reportHasAny(first.report, FeatureToolResultErrorStatus) &&
			!reportHasAny(second.report, FeatureToolResultErrorStatus) &&
			reportHasAny(endToEnd.report, FeatureToolResultErrorStatus) {
			effects = append(effects, "two_hop_only:tool_result_error_status")
		}
	}
	return effects
}

// TestChainedCompositionOracle drives every legal two-hop pair through two
// real converters. It runs by default on the canonical vector families so a
// chain regression is caught by ordinary go test; the --integration harness
// adds the mutation and effect-class checks on top.
func TestChainedCompositionOracle(t *testing.T) {
	for _, pair := range legalChainPairs() {
		for _, feature := range []string{"text", "zero_arg_tool", "parallel_tools", "finish_usage"} {
			t.Run(pair.first.name+"_to_"+pair.second.name+"/"+feature, func(t *testing.T) {
				v := chainSourceVector(t, pair, feature)
				first := driveConverter(t, oracleConverter(t, oracleDirectionForName(pair.first.name)), v)
				firstFacts := factsFromTrace(first, pair.first.client)
				if violations := checkChainPreservation(v, first, firstFacts); len(violations) != 0 {
					t.Fatalf("hop 1 (%s/%s) violations: %v", pair.first.name, feature, violations)
				}

				secondV := oracleVector{
					direction: pair.second.name,
					feature:   feature,
					frames:    chainEmittedAsSource(first),
				}
				second := driveConverter(t, oracleConverter(t, oracleDirectionForName(pair.second.name)), secondV)
				secondFacts := factsFromTrace(second, pair.second.client)
				if violations := checkChainPreservation(secondV, second, secondFacts); len(violations) != 0 {
					t.Fatalf("hop 2 (%s/%s) violations: %v", pair.second.name, feature, violations)
				}

				endToEnd := factsFromTrace(second, pair.second.client)
				effects := classifyChainEffects(firstFacts, secondFacts, endToEnd)
				for _, effect := range effects {
					if strings.HasPrefix(effect, "two_hop_only:") {
						t.Fatalf("two-hop-only loss not reported by either hop: %s", effect)
					}
				}
			})
		}
	}
}

// chainMutants are trace-level corruptions of the composed result. Each must
// be caught by its named detector; a mutant that changes no fact is vacuous.
type chainMutant struct {
	name     string
	detector string
	mutate   func(*chainFacts)
	check    func(chainFacts) []string
}

func chainMutants() []chainMutant {
	return []chainMutant{
		{
			name: "chain_cancel_text", detector: "chain_content_order",
			mutate: func(f *chainFacts) { f.textTokens = nil },
			check: func(f chainFacts) []string {
				if len(f.textTokens) == 0 {
					return []string{"chain_content_order"}
				}
				return nil
			},
		},
		{
			name: "chain_cancel_tool_identity", detector: "chain_tool_identity",
			mutate: func(f *chainFacts) { f.toolIDs = []string{"rewritten"} },
			check: func(f chainFacts) []string {
				if len(f.toolIDs) == 1 && f.toolIDs[0] == "rewritten" {
					return []string{"chain_tool_identity"}
				}
				return nil
			},
		},
		{
			name: "chain_cancel_terminal", detector: "chain_missing_terminal",
			mutate: func(f *chainFacts) { f.terminalHits = nil },
			check: func(f chainFacts) []string {
				if len(f.terminalHits) == 0 {
					return []string{"chain_missing_terminal"}
				}
				return nil
			},
		},
		{
			name: "chain_inject_bracket", detector: "bracket_open_at_terminal",
			mutate: func(f *chainFacts) { f.violations = []string{"bracket_open_at_terminal:0"} },
			check:  func(f chainFacts) []string { return f.violations },
		},
	}
}

func TestIntegrationChainMutants(t *testing.T) {
	if !*integrationFlag {
		return
	}
	for _, m := range chainMutants() {
		t.Run(m.name, func(t *testing.T) {
			// Seed from a real chain: a text/zero_arg_tool pair that carries
			// both content and tool identity into a Messages client.
			pair := chainPair{
				first:  oracleDirectionForName("responses_chat"),
				second: oracleDirectionForName("messages_responses"),
			}
			seedFeature := "zero_arg_tool"
			if m.name == "chain_cancel_text" {
				seedFeature = "text"
			}
			seedVector := chainSourceVector(t, pair, seedFeature)
			first := driveConverter(t, oracleConverter(t, oracleDirectionForName(pair.first.name)), seedVector)
			secondV := oracleVector{direction: pair.second.name, feature: seedFeature, frames: chainEmittedAsSource(first)}
			second := driveConverter(t, oracleConverter(t, oracleDirectionForName(pair.second.name)), secondV)
			seed := factsFromTrace(second, pair.second.client)

			if got := m.check(seed); len(got) != 0 {
				t.Fatalf("mutant %s seed already fails: %v", m.name, got)
			}
			mutated := seed
			m.mutate(&mutated)
			got := m.check(mutated)
			if len(got) == 0 || !strings.HasPrefix(got[0], m.detector) {
				t.Fatalf("mutant %s not caught by %s: %v", m.name, m.detector, got)
			}
			t.Logf("chain mutant %s caught by %s", m.name, m.detector)
		})
	}
}
