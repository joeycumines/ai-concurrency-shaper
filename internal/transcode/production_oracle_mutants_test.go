package transcode

import (
	"encoding/json"
	"errors"
	"slices"
	"strings"
	"testing"
)

type oracleMutant struct {
	name         string
	detector     string
	direction    string
	feature      string
	capabilities ChatCapabilities
	mutate       func(*emittedTrace)
	check        func(testing.TB, emittedTrace) []string
}

// replaceOracleString rewrites every string equal to from, including nested
// identity fields, so a tool-id mutant stays internally consistent and can
// only be caught by the source-to-emitted identity projection.
func replaceOracleString(value any, from, to string) {
	switch v := value.(type) {
	case map[string]any:
		for key, child := range v {
			if s, ok := child.(string); ok && s == from {
				v[key] = to
			} else {
				replaceOracleString(child, from, to)
			}
		}
	case []any:
		for _, child := range v {
			replaceOracleString(child, from, to)
		}
	}
}

// moveTerminalBefore moves the trace's terminal frame in front of the last
// frame of the given type.
func moveTerminalBefore(tr *emittedTrace, typ string) {
	at := -1
	for i, f := range tr.Frames {
		if f.Type == typ {
			at = i
		}
	}
	last := len(tr.Frames) - 1
	if at < 0 || emittedTerminalLabel(tr.Frames[last]) == "" {
		panic("seed has no " + typ + " frame before its terminal")
	}
	terminal := tr.Frames[last]
	tr.Frames = slices.Insert(tr.Frames[:last:last], at, terminal)
}

func oracleMutants() []oracleMutant {
	return []oracleMutant{
		{name: "drop_close_block", detector: "missing_terminal", mutate: func(tr *emittedTrace) { tr.Terminals = 0 }, check: func(_ testing.TB, tr emittedTrace) []string { return checkEmittedTerminals(tr) }},
		{
			// The success terminal overtakes the last close.
			name: "emit_success_before_close", detector: "bracket_open_at_terminal",
			direction: "responses_chat", feature: "text",
			mutate: func(tr *emittedTrace) { moveTerminalBefore(tr, "response.output_item.done") },
			check:  func(_ testing.TB, tr emittedTrace) []string { return checkEmittedBrackets(tr) },
		},
		{name: "shift_tool_ordinal", detector: "sparse_tool_ordinal", direction: "responses_chat", feature: "parallel_tools", mutate: func(tr *emittedTrace) {
			for i := range tr.Frames {
				if _, ok := tr.Frames[i].Decoded["output_index"].(json.Number); ok {
					tr.Frames[i].Decoded["output_index"] = json.Number("99")
				}
			}
		}, check: func(_ testing.TB, tr emittedTrace) []string { return checkTraceInvariantsForTesting(tr) }},
		{name: "strip_is_error", detector: "policy_refusal", direction: "messages_chat", feature: "text", mutate: func(tr *emittedTrace) {
			if n := stripIsErrorFromReport(tr.Report); n == 0 {
				panic("strip_is_error seed has no real is_error report entry to mutate")
			}
		}, check: func(t testing.TB, tr emittedTrace) []string {
			rule := assertIsErrorGate(t, StrictLossPolicy())
			if !strings.HasPrefix(rule, "policy_refusal:") {
				return []string{"policy_refusal"}
			}
			if !hasIsErrorReportEntry(tr.Report) {
				return []string{"policy_refusal"}
			}
			return nil
		}},
		{
			// The usage-bearing terminal overtakes the last content delta.
			name: "reorder_usage_before_final_delta", detector: "usage_order",
			direction: "responses_chat", feature: "finish_usage",
			mutate: func(tr *emittedTrace) { moveTerminalBefore(tr, "response.output_text.delta") },
			check:  func(_ testing.TB, tr emittedTrace) []string { return checkUsageOrder(tr) },
		},
		{
			name: "corrupt_output_usage", detector: "usage_arithmetic",
			direction: "responses_chat", feature: "finish_usage",
			mutate: func(tr *emittedTrace) {
				for _, f := range tr.Frames {
					if usage := frameUsage(f); usage != nil {
						usage["output_tokens"] = json.Number("3")
					}
				}
			},
			check: func(_ testing.TB, tr emittedTrace) []string {
				v := oracleVector{direction: "responses_chat", feature: "finish_usage"}
				return checkProtectedFeatures(v, tr)
			},
		},
		{name: "lose_signature", detector: "signature_lost", direction: "gemini_messages", feature: "signature_reasoning", mutate: func(tr *emittedTrace) {
			for i := range tr.Frames {
				deleteKeys(tr.Frames[i].Decoded, "signature", "thoughtSignature", "thought")
			}
			if tr.Report != nil {
				kept := tr.Report.Losses[:0]
				for _, loss := range tr.Report.Losses {
					if loss.Feature != FeatureAuthenticatedThinking && loss.Feature != FeatureGeminiThoughtSignature {
						kept = append(kept, loss)
					}
				}
				tr.Report.Losses = kept
			}
		}, check: func(_ testing.TB, tr emittedTrace) []string {
			var out []string
			for _, f := range tr.Frames {
				if emittedHasValue(f.Decoded, "sig-real") {
					out = append(out, "signature_lost")
				}
			}
			if !reportHasAny(tr.Report, FeatureAuthenticatedThinking, FeatureGeminiThoughtSignature) &&
				!emittedContainsKey(tr.Frames, "signature", "thoughtSignature", "thought") {
				out = append(out, "signature_lost")
			}
			return out
		}},
		{name: "duplicate_terminal", detector: "duplicate_terminal", mutate: func(tr *emittedTrace) {
			tr.TerminalHits = append(tr.TerminalHits, "response.completed")
		}, check: func(_ testing.TB, tr emittedTrace) []string { return checkEmittedTerminals(tr) }},
		{name: "bypass_budget", detector: "eof_truncation", mutate: func(tr *emittedTrace) { tr.EOFError = errors.New("budget") }, check: func(_ testing.TB, tr emittedTrace) []string { return checkEmittedTerminals(tr) }},
		{
			// Drop a content_block_stop from an emitted Anthropic trace. Every
			// remaining frame is individually valid and a terminal is present,
			// so only the emitted bracket-balance invariant detects the open
			// block at the terminal — the property both real defects violated.
			name: "drop_content_block_stop", detector: "bracket_open_at_terminal",
			direction: "messages_responses", feature: "text",
			mutate: func(tr *emittedTrace) {
				kept := tr.Frames[:0]
				for _, f := range tr.Frames {
					if f.Type == "content_block_stop" {
						continue
					}
					kept = append(kept, f)
				}
				tr.Frames = kept
			},
			check: func(_ testing.TB, tr emittedTrace) []string { return checkEmittedBrackets(tr) },
		},
		{
			// Gemini chunks are data-only: before dialect-aware terminal
			// detection, a second finishReason chunk was invisible to the
			// single-terminal invariant. Duplicate the emitted terminal frame.
			name: "gemini_duplicate_terminal", detector: "duplicate_terminal",
			direction: "gemini_chat", feature: "text",
			mutate: func(tr *emittedTrace) {
				var terminal emittedFrame
				for _, f := range tr.Frames {
					if emittedTerminalLabel(f) != "" {
						terminal = f
					}
				}
				if terminal.Type == "" && len(terminal.Decoded) == 0 {
					panic("gemini_duplicate_terminal seed has no emitted terminal")
				}
				tr.Frames = append(tr.Frames, terminal)
				tr.TerminalHits = append(tr.TerminalHits, emittedTerminalLabel(terminal))
			},
			check: func(_ testing.TB, tr emittedTrace) []string { return checkEmittedTerminals(tr) },
		},
		{
			// Remove the finishReason from the emitted Gemini terminal. The
			// terminal batch still exists, so only the dialect-aware label
			// reveals that no client-visible terminal was observed.
			name: "gemini_terminal_unobserved", detector: "terminal_unobserved",
			direction: "gemini_responses", feature: "text",
			mutate: func(tr *emittedTrace) {
				found := false
				for i := range tr.Frames {
					if emittedTerminalLabel(tr.Frames[i]) == "" {
						continue
					}
					candidates, _ := tr.Frames[i].Decoded["candidates"].([]any)
					for _, c := range candidates {
						if cm, ok := c.(map[string]any); ok {
							delete(cm, "finishReason")
							found = true
						}
					}
				}
				if !found {
					panic("gemini_terminal_unobserved seed has no finishReason to mutate")
				}
				// The recorded hit described the now-removed marker.
				tr.TerminalHits = nil
			},
			check: func(_ testing.TB, tr emittedTrace) []string { return checkEmittedTerminals(tr) },
		},
		{
			// Same class-14 corruption on the Responses client dialect: drop
			// output_item.done so the item is still open at response.completed.
			// This proves the bracket check covers emitted Responses frames,
			// not just Anthropic content blocks.
			name: "drop_output_item_done", detector: "bracket_open_at_terminal",
			direction: "responses_chat", feature: "text",
			mutate: func(tr *emittedTrace) {
				kept := tr.Frames[:0]
				for _, f := range tr.Frames {
					if f.Type == "response.output_item.done" {
						continue
					}
					kept = append(kept, f)
				}
				tr.Frames = kept
			},
			check: func(_ testing.TB, tr emittedTrace) []string { return checkEmittedBrackets(tr) },
		},
		{
			// Strip the identity from an emitted content_block_start. The frame
			// is otherwise valid and all brackets still balance, so only the
			// no-silent-skip rule catches it: a converter that omitted `index`
			// used to evade bracket accounting entirely.
			name: "drop_block_identity", detector: "bracket_frame_without_identity",
			direction: "messages_responses", feature: "text",
			mutate: func(tr *emittedTrace) {
				for i := range tr.Frames {
					if tr.Frames[i].Type == "content_block_start" {
						delete(tr.Frames[i].Decoded, "index")
						return
					}
				}
			},
			check: func(_ testing.TB, tr emittedTrace) []string { return checkEmittedBrackets(tr) },
		},
		{
			// Reverse the emitted reasoning fragments so their concatenation
			// no longer matches the source. The seed is driven with the
			// sanctioned ProviderReasoningThinking capability, so emitted
			// reasoning tokens actually exist; the detector is the exact
			// source-to-emitted reasoning projection.
			name: "reorder_thinking_delta", detector: "content_order",
			direction: "responses_chat", feature: "reasoning",
			capabilities: ChatCapabilities{ProviderReasoningThinking: true},
			mutate: func(tr *emittedTrace) {
				idx := -1
				for i := range tr.Frames {
					if tr.Frames[i].Type == "response.reasoning_summary_text.delta" {
						if idx >= 0 {
							tr.Frames[idx].Decoded["delta"], tr.Frames[i].Decoded["delta"] =
								tr.Frames[i].Decoded["delta"], tr.Frames[idx].Decoded["delta"]
							return
						}
						idx = i
					}
				}
			},
			check: func(_ testing.TB, tr emittedTrace) []string {
				seed := oracleVector{direction: "responses_chat", feature: "reasoning"}
				seed.frames, seed.sentinel = oracleFrames(seed.direction, seed.feature)
				return checkReasoningOrder(seed, tr)
			},
		},
		{
			// Swap two emitted text deltas. Every frame is still individually
			// valid and a terminal is still present, so only the ordered
			// source-to-emitted projection catches this.
			name: "reorder_text_delta", detector: "content_order", direction: "responses_chat", feature: "text",
			mutate: func(tr *emittedTrace) {
				idx := make([]int, 0, 2)
				for i := range tr.Frames {
					if tr.Frames[i].Type == "response.output_text.delta" {
						idx = append(idx, i)
					}
				}
				if len(idx) < 2 {
					return
				}
				a, b := idx[0], idx[len(idx)-1]
				av, aok := tr.Frames[a].Decoded["delta"].(string)
				bv, bok := tr.Frames[b].Decoded["delta"].(string)
				if aok && bok {
					tr.Frames[a].Decoded["delta"] = bv
					tr.Frames[b].Decoded["delta"] = av
				}
			},
			check: func(_ testing.TB, tr emittedTrace) []string {
				v := oracleVector{direction: "responses_chat", feature: "text", frames: oracleChatFrames("text"), sentinel: "[DONE]"}
				return checkContentOrder(v, tr)
			},
		},
		{
			// Consistently rewrite one emitted call id. Uniqueness and count
			// checks still pass; only comparing against the source id catches
			// the identity rewrite.
			name: "swap_tool_identity", detector: "tool_identity", direction: "responses_chat", feature: "parallel_tools",
			mutate: func(tr *emittedTrace) {
				for i := range tr.Frames {
					replaceOracleString(tr.Frames[i].Decoded, "call_a", "call_zzz")
				}
			},
			check: func(_ testing.TB, tr emittedTrace) []string {
				v := oracleVector{direction: "responses_chat", feature: "parallel_tools", frames: oracleChatFrames("parallel_tools"), sentinel: "[DONE]"}
				return checkToolIdentity(v, tr)
			},
		},
	}
}

// oracleTestVector carries real source frames so source-to-emitted checks in
// the mutation gate compare against a genuine fixture, not an empty source.
var oracleTestVector = func() oracleVector {
	v := oracleVector{direction: "responses_chat", feature: "parallel_tools"}
	v.frames, v.sentinel = oracleChatFrames("parallel_tools"), "[DONE]"
	return v
}()

func checkTraceInvariantsForTesting(tr emittedTrace) []string {
	return checkTraceInvariants(oracleTestVector, tr)
}

func emittedHasValue(value any, want string) bool {
	switch v := value.(type) {
	case string:
		return strings.Contains(v, want)
	case map[string]any:
		for _, nested := range v {
			if emittedHasValue(nested, want) {
				return true
			}
		}
	case []any:
		for _, nested := range v {
			if emittedHasValue(nested, want) {
				return true
			}
		}
	}
	return false
}

func cloneEmittedTrace(in emittedTrace) emittedTrace {
	out := in
	out.Frames = make([]emittedFrame, len(in.Frames))
	copy(out.Frames, in.Frames)
	for i := range out.Frames {
		out.Frames[i].Decoded = cloneValue(in.Frames[i].Decoded).(map[string]any)
		out.Frames[i].Raw = make(map[string]json.RawMessage, len(in.Frames[i].Raw))
		for k, v := range in.Frames[i].Raw {
			out.Frames[i].Raw[k] = append(json.RawMessage(nil), v...)
		}
	}
	out.TerminalHits = append([]string(nil), in.TerminalHits...)
	out.Report = cloneConversionReport(in.Report)
	return out
}

func cloneValue(value any) any {
	switch v := value.(type) {
	case map[string]any:
		out := make(map[string]any, len(v))
		for k, nested := range v {
			out[k] = cloneValue(nested)
		}
		return out
	case []any:
		out := make([]any, len(v))
		for i, nested := range v {
			out[i] = cloneValue(nested)
		}
		return out
	case json.Number:
		return json.Number(string(v))
	default:
		return v
	}
}
