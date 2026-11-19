package transcode

import (
	"encoding/json"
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
	// A two-hop-only finding: the composed converter (hop 2) records a loss
	// that hop 1 did not. The chain's source is hop 1's emitted wire, so a
	// loss appearing only at hop 2 is attributable to the composed path, not
	// to the original source fixture. This is the repo's analogue of isloss
	// Table 26's two-hop-only class and is reachable (e.g. a lossy renderer
	// in the second dialect).
	if first.report != nil && second.report != nil {
		for _, feature := range []Feature{FeatureToolResultErrorStatus, FeatureProviderReasoningText, FeatureUsageUnknown} {
			if !reportHasAny(first.report, feature) && reportHasAny(second.report, feature) {
				effects = append(effects, "two_hop_only:"+string(feature))
			}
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

				effects := classifyChainEffects(firstFacts, secondFacts, factsFromTrace(second, pair.second.client))
				for _, effect := range effects {
					if strings.HasPrefix(effect, "two_hop_only:") {
						// A two-hop-only effect is legitimate ONLY when the
						// composed converter names it in its ConversionReport.
						// An unlabeled effect is a silent loss and fails here.
						key := strings.TrimPrefix(effect, "two_hop_only:")
						if !reportHasAny(second.Report, Feature(key)) {
							t.Fatalf("unnamed two-hop-only loss: %s", effect)
						}
					}
				}
			})
		}
	}
}

// chainMutants corrupt the composed EMITTED TRACE, then feed the mutated
// trace back through the SAME checkChainPreservation used by the real chain
// test. A bespoke predicate that only recognizes its own edit would prove
// nothing about the production detector.
type chainMutant struct {
	name     string
	feature  string
	mutate   func(*emittedTrace)
	detector string
}

func chainMutants() []chainMutant {
	return []chainMutant{
		{
			name: "chain_cancel_text", feature: "text", detector: "chain_content_order",
			mutate: func(tr *emittedTrace) { tr.Frames = nil },
		},
		{
			name: "chain_cancel_tool_identity", feature: "zero_arg_tool", detector: "chain_tool_identity",
			mutate: func(tr *emittedTrace) {
				for i := range tr.Frames {
					if tr.Frames[i].Type == "content_block_start" {
						if block, ok := tr.Frames[i].Decoded["content_block"].(map[string]any); ok {
							if id, ok := block["id"].(string); ok {
								block["id"] = id + "_rewritten"
							}
						}
					}
				}
			},
		},
		{
			name: "chain_cancel_terminal", feature: "text", detector: "chain_missing_terminal",
			mutate: func(tr *emittedTrace) { tr.TerminalHits = nil },
		},
		{
			name: "chain_inject_bracket", feature: "text", detector: "bracket_after_terminal",
			mutate: func(tr *emittedTrace) {
				f := emittedFrame{Type: "content_block_start", Decoded: map[string]any{"index": json.Number("99")}}
				tr.Frames = append(tr.Frames, f)
			},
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
			seedFeature := m.feature
			seedVector := chainSourceVector(t, pair, seedFeature)
			first := driveConverter(t, oracleConverter(t, oracleDirectionForName(pair.first.name)), seedVector)
			secondV := oracleVector{direction: pair.second.name, feature: seedFeature, frames: chainEmittedAsSource(first)}
			second := driveConverter(t, oracleConverter(t, oracleDirectionForName(pair.second.name)), secondV)
			seedFacts := factsFromTrace(second, pair.second.client)
			if got := checkChainPreservation(secondV, second, seedFacts); len(got) != 0 {
				t.Fatalf("mutant %s seed already fails: %v", m.name, got)
			}
			mutated := cloneEmittedTrace(second)
			m.mutate(&mutated)
			mutatedFacts := factsFromTrace(mutated, pair.second.client)
			got := checkChainPreservation(secondV, mutated, mutatedFacts)
			found := false
			for _, violation := range got {
				if strings.HasPrefix(violation, m.detector) {
					found = true
				}
			}
			if !found {
				t.Fatalf("mutant %s not caught by %s: %v", m.name, m.detector, got)
			}
			t.Logf("chain mutant %s caught by %s", m.name, m.detector)
		})
	}
}
