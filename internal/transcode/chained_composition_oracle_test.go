package transcode

import (
	"encoding/json"
	"slices"
	"strings"
	"testing"
)

// Chained composition oracle. It composes two REAL frameConverters in memory:
// hop 1's emitted client frames become hop 2's source wire. No chained JSON,
// no caller booleans deciding a preservation gate — facts come from the
// emitted bytes and the converters' real ConversionReports.
//
// isloss's two-hop-only findings and LLM-Rosetta's strip-mode non-identity mean
// a chain must be scored per hop AND end-to-end rather than assuming
// composition preserves what each hop preserved (see "Chained transcoding and
// official-client scope" in docs/transcoding-contract-matrix.md).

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

// chainFacts records the facts a stream carries, derived from wire bytes only.
type chainFacts struct {
	textTokens   []string
	toolIDs      []string
	usage        emittedUsage
	terminalHits []string
	violations   []string
}

// factsFromSource reads the facts the original upstream stream carried, which
// is what the far end of the chain must be compared with.
func factsFromSource(v oracleVector) chainFacts {
	facts := chainFacts{textTokens: sourceTextTokens(v), toolIDs: sourceToolIDs(v)}
	if v.feature == "finish_usage" {
		facts.usage = emittedUsage{input: "5", output: "2", total: "7"}
	}
	return facts
}

func factsFromTrace(trace emittedTrace, client ClientProtocol) chainFacts {
	return chainFacts{
		textTokens:   emittedTextTokens(trace, client),
		toolIDs:      emittedToolIDs(trace),
		usage:        finalEmittedUsage(trace),
		terminalHits: append([]string(nil), trace.TerminalHits...),
		violations:   checkEmittedBrackets(trace),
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

// classifyChainEffects compares the original source with the final hop's
// output and names each fact's effect class, following isloss Table 26: carry
// (preserved), inject (new), accumulate (grown) or cancel (dropped).
func classifyChainEffects(source, final chainFacts) []string {
	var effects []string
	srcText, gotText := strings.Join(source.textTokens, ""), strings.Join(final.textTokens, "")
	switch {
	case srcText == gotText && srcText != "":
		effects = append(effects, "carry:text")
	case srcText == "" && gotText != "":
		effects = append(effects, "inject:text")
	case len(gotText) > len(srcText):
		effects = append(effects, "accumulate:text")
	case srcText != gotText:
		effects = append(effects, "cancel:text")
	}

	for _, id := range final.toolIDs {
		if !slices.Contains(source.toolIDs, id) {
			effects = append(effects, "inject:tool_identity")
			break
		}
	}
	for _, id := range source.toolIDs {
		if !slices.Contains(final.toolIDs, id) {
			effects = append(effects, "cancel:tool_identity")
			break
		}
	}
	if len(source.toolIDs) != 0 && slices.Equal(source.toolIDs, final.toolIDs) {
		effects = append(effects, "carry:tool_identity")
	} else if len(source.toolIDs) == len(final.toolIDs) && len(source.toolIDs) != 0 {
		effects = append(effects, "reorder:tool_identity")
	}

	if source.usage != (emittedUsage{}) {
		want, got := source.usage, final.usage
		if got.total == "" {
			want.total = "" // the Messages dialect has no total member
		}
		if got == want {
			effects = append(effects, "carry:usage")
		} else {
			effects = append(effects, "cancel:usage")
		}
	}
	return effects
}

// unnamedChainEffects returns the effects that change a fact without any hop's
// ConversionReport naming the loss. When both hops passed their own checks,
// such an effect is visible only end-to-end and is a silent two-hop loss. Text
// and tool identity have no sanctioned loss on these feature families.
func unnamedChainEffects(effects []string, reports ...*ConversionReport) []string {
	var out []string
	for _, effect := range effects {
		if strings.HasPrefix(effect, "carry:") {
			continue
		}
		if effect == "cancel:usage" && slices.ContainsFunc(reports, func(r *ConversionReport) bool {
			return reportHasAny(r, FeatureUsageUnknown)
		}) {
			continue
		}
		out = append(out, "two_hop_only:"+effect)
	}
	return out
}

// chainCarry names the effect each feature family must exhibit end-to-end.
var chainCarry = map[string]string{
	"text": "carry:text", "zero_arg_tool": "carry:tool_identity",
	"parallel_tools": "carry:tool_identity", "finish_usage": "carry:usage",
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

				effects := classifyChainEffects(factsFromSource(v), secondFacts)
				if unnamed := unnamedChainEffects(effects, first.Report, second.Report); len(unnamed) != 0 {
					t.Fatalf("end-to-end (%s) changes no report names: %v", feature, unnamed)
				}
				// A Messages stream opens with the zero message_start usage that
				// hop 1 names as usage_unknown; hop 2 reads its input count from
				// there, so on those chains the named cancellation is expected.
				named := feature == "finish_usage" && pair.second.upstream == UpstreamMessages &&
					slices.Contains(effects, "cancel:usage")
				if !named && !slices.Contains(effects, chainCarry[feature]) {
					t.Fatalf("end-to-end (%s) effects %v, want %s", feature, effects, chainCarry[feature])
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
	// endToEnd marks a mutant scored against the original source rather than
	// against the second hop's own input.
	endToEnd bool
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
		{
			name: "chain_effect_cancel_text", feature: "text", detector: "two_hop_only:cancel:text", endToEnd: true,
			mutate: func(tr *emittedTrace) { tr.Frames = nil },
		},
		{
			name: "chain_effect_accumulate_text", feature: "text", detector: "two_hop_only:accumulate:text", endToEnd: true,
			mutate: func(tr *emittedTrace) {
				for i, f := range tr.Frames {
					if f.Type == "content_block_delta" {
						tr.Frames = slices.Insert(tr.Frames, i, f)
						return
					}
				}
			},
		},
		{
			name: "chain_effect_inject_text", feature: "zero_arg_tool", detector: "two_hop_only:inject:text", endToEnd: true,
			mutate: func(tr *emittedTrace) {
				tr.Frames = append(tr.Frames, emittedFrame{Type: "content_block_delta", Decoded: map[string]any{
					"delta": map[string]any{"type": "text_delta", "text": "injected"},
				}})
			},
		},
		{
			name: "chain_effect_inject_tool", feature: "zero_arg_tool", detector: "two_hop_only:inject:tool_identity", endToEnd: true,
			mutate: func(tr *emittedTrace) {
				tr.Frames = append(tr.Frames, emittedFrame{Type: "content_block_start", Decoded: map[string]any{
					"content_block": map[string]any{"type": "tool_use", "id": "call_injected"},
				}})
			},
		},
		{
			name: "chain_effect_cancel_tool", feature: "parallel_tools", detector: "two_hop_only:cancel:tool_identity", endToEnd: true,
			mutate: func(tr *emittedTrace) {
				tr.Frames = slices.DeleteFunc(tr.Frames, func(f emittedFrame) bool { return frameToolID(f) == "call_b" })
			},
		},
		{
			name: "chain_effect_reorder_tool", feature: "parallel_tools", detector: "two_hop_only:reorder:tool_identity", endToEnd: true,
			mutate: func(tr *emittedTrace) { slices.Reverse(tr.Frames) },
		},
		{
			name: "chain_effect_cancel_usage", feature: "finish_usage", detector: "two_hop_only:cancel:usage", endToEnd: true,
			mutate: func(tr *emittedTrace) {
				tr.Report = nil
				for i := range tr.Frames {
					deleteKeys(tr.Frames[i].Decoded, "usage")
				}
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
			if m.endToEnd {
				got = unnamedChainEffects(classifyChainEffects(factsFromSource(seedVector), mutatedFacts), first.Report, mutated.Report)
			}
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
