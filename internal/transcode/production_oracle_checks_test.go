package transcode

import (
	"bytes"
	"encoding/json"
	"fmt"
	"slices"
	"strconv"
	"strings"

	"github.com/joeycumines/ai-concurrency-shaper/internal/transcode/wire"
)

var terminalEventTypes = map[string]bool{
	"response.completed": true, "response.incomplete": true,
	"response.failed": true, "error": true, "message_stop": true,
}

// isErrorTerminal reports whether a terminal label ends the stream with an
// error. An error may cut an open block; a success terminal may not.
func isErrorTerminal(label string) bool {
	return label == "error" || label == "response.failed" || label == "gemini.error"
}

// emittedTerminalLabel names a terminal frame in every emitted dialect. SSE
// dialects carry an event name; Gemini chunks are data-only, so their terminal
// is the candidate that carries a non-empty finishReason, or an error frame.
// Without these branches
// the single-terminal invariant is vacuous on all 21 Gemini-client vectors.
func emittedTerminalLabel(f emittedFrame) string {
	if terminalEventTypes[f.Type] {
		return f.Type
	}
	if _, ok := f.Decoded["error"].(map[string]any); ok && f.Type == "" {
		return "gemini.error"
	}
	candidates, ok := f.Decoded["candidates"].([]any)
	if !ok {
		return ""
	}
	for _, candidate := range candidates {
		cm, ok := candidate.(map[string]any)
		if !ok {
			continue
		}
		if reason, ok := cm["finishReason"].(string); ok && reason != "" {
			return "gemini.finishReason:" + reason
		}
	}
	return ""
}

// checkEmittedTerminals is shared by the clean-vector check and the terminal
// mutants so a detector cannot be asserted without being exercised.
func checkEmittedTerminals(trace emittedTrace) []string {
	var out []string
	if trace.EOFError != nil {
		out = append(out, "eof_truncation")
	}
	if trace.Terminals == 0 {
		out = append(out, "missing_terminal")
	}
	if len(trace.TerminalHits) > 1 {
		out = append(out, "duplicate_terminal")
	}
	if trace.Terminals > 0 && len(trace.TerminalHits) == 0 {
		out = append(out, "terminal_unobserved")
	}
	return out
}

// checkTraceInvariants returns the names of violated rules. No caller
// booleans decide a gate: every rule reads emitted facts or the real report.
// oracleBracketKey canonicalizes the representations an emitted index can take
// so a numeric index and its string or float rendering cannot silently evade
// the bracket check. An empty key means no usable index was present.
func oracleBracketKey(value any) string {
	switch v := value.(type) {
	case json.Number:
		return v.String()
	case string:
		return v
	case float64:
		return strconv.FormatFloat(v, 'f', -1, 64)
	case int64:
		return strconv.FormatInt(v, 10)
	case int:
		return strconv.Itoa(v)
	default:
		return ""
	}
}

// oracleItemKey identifies an emitted Responses output item. A done event's
// identity lives in its nested item, a part event carries item_id directly;
// output_index is the fallback for a frame that omits the id.
func oracleItemKey(f emittedFrame) string {
	if id, ok := f.Decoded["item_id"].(string); ok && id != "" {
		return id
	}
	if item, ok := f.Decoded["item"].(map[string]any); ok {
		if id, ok := item["id"].(string); ok && id != "" {
			return id
		}
	}
	if key := oracleBracketKey(f.Decoded["output_index"]); key != "" {
		return "idx:" + key
	}
	return ""
}

// checkEmittedBrackets binds the abstract no_success_while_block_open and
// bracket-discipline properties to EMITTED client frames. The two dialects
// with explicit brackets are covered: Anthropic content_block_start/stop
// (indexed) and Responses output_item.added/done plus content_part.added/done
// (keyed by item id and content index). A non-error terminal may not be emitted
// with an open bracket, a close may not target an unopened bracket, no bracket may
// open after a terminal, and a bracket frame with no usable identity is a
// violation rather than a silent skip. Gemini client chunks carry no bracket
// lifecycle — the FSM terminal gate guards that direction upstream; the
// adversarial corpus covers it on the emitted side. The Responses
// reasoning_summary_part bracket exists only on the UPSTREAM surface: a
// survey of all 56 vectors found zero emitted instances, so binding it here
// would be vacuous; the terminal gates and the source-side adversarial cases
// enforce it. Both real production defects were success terminals over an
// open bracket, so every bracket-bearing vector (33 of the 56; the rest carry
// no emitted bracket lifecycle) is checked mechanically rather than only by
// the cases that first exposed them.
func checkEmittedBrackets(trace emittedTrace) []string {
	var out []string
	blocks := map[string]bool{}
	items := map[string]bool{}
	parts := map[string]bool{}
	terminal := false
	for _, f := range trace.Frames {
		isBracket := f.Type == "content_block_start" || f.Type == "content_block_stop" ||
			f.Type == "response.output_item.added" || f.Type == "response.output_item.done" ||
			f.Type == "response.content_part.added" || f.Type == "response.content_part.done"
		if terminal && isBracket {
			out = append(out, "bracket_after_terminal")
			continue
		}
		switch f.Type {
		case "content_block_start", "content_block_stop":
			key := oracleBracketKey(f.Decoded["index"])
			if key == "" {
				out = append(out, "bracket_frame_without_identity:"+f.Type)
				continue
			}
			if f.Type == "content_block_start" {
				if blocks[key] {
					out = append(out, "bracket_reopen:"+key)
				}
				blocks[key] = true
			} else {
				if !blocks[key] {
					out = append(out, "bracket_close_unopened:"+key)
				}
				delete(blocks, key)
			}
		case "response.output_item.added", "response.output_item.done":
			key := oracleItemKey(f)
			if key == "" {
				out = append(out, "bracket_frame_without_identity:"+f.Type)
				continue
			}
			if f.Type == "response.output_item.added" {
				if items[key] {
					out = append(out, "bracket_reopen:"+key)
				}
				items[key] = true
			} else {
				if !items[key] {
					out = append(out, "bracket_close_unopened:"+key)
				}
				delete(items, key)
			}
		case "response.content_part.added", "response.content_part.done":
			itemKey := oracleItemKey(f)
			if itemKey == "" || oracleBracketKey(f.Decoded["content_index"]) == "" {
				out = append(out, "bracket_frame_without_identity:"+f.Type)
				continue
			}
			key := itemKey + ":" + oracleBracketKey(f.Decoded["content_index"])
			if f.Type == "response.content_part.added" {
				if parts[key] {
					out = append(out, "bracket_reopen:"+key)
				}
				parts[key] = true
			} else {
				if !parts[key] {
					out = append(out, "bracket_close_unopened:"+key)
				}
				delete(parts, key)
			}
		}
		if label := emittedTerminalLabel(f); label != "" {
			terminal = true
			if isErrorTerminal(label) {
				continue
			}
			for key := range blocks {
				out = append(out, "bracket_open_at_terminal:"+key)
			}
			for key := range items {
				out = append(out, "bracket_open_at_terminal:"+key)
			}
			for key := range parts {
				out = append(out, "bracket_open_at_terminal:"+key)
			}
		}
	}
	return out
}

func checkTraceInvariants(v oracleVector, trace emittedTrace) []string {
	var out []string
	out = append(out, checkEmittedBrackets(trace)...)
	out = append(out, checkEmittedTerminals(trace)...)
	out = append(out, checkUsageOrder(trace)...)
	var exact struct {
		Value int64 `json:"value"`
	}
	if err := wire.Decode([]byte(`{"value":9007199254740993}`), &exact); err != nil || exact.Value != 9007199254740993 {
		out = append(out, "float64_collapse")
	}
	if err := wire.Decode([]byte(`{"value":1,"value":2}`), &exact); err == nil {
		out = append(out, "duplicate_json_key_accepted")
	}
	out = append(out, checkProtectedFeatures(v, trace)...)
	out = append(out, checkContentOrder(v, trace)...)
	out = append(out, checkReasoningOrder(v, trace)...)
	out = append(out, checkToolIdentity(v, trace)...)
	if v.feature == "zero_arg_tool" || v.feature == "parallel_tools" {
		wantCalls := 1
		if v.feature == "parallel_tools" {
			wantCalls = 2
		}
		seen := map[string]bool{}
		ordinals := map[string]bool{}
		for _, f := range trace.Frames {
			id := frameToolID(f)
			if n, ok := f.Decoded["output_index"].(json.Number); ok {
				ordinals[n.String()] = true
			}
			if n, ok := f.Decoded["index"].(json.Number); ok {
				ordinals[n.String()] = true
			}
			if id == "" {
				continue
			}
			if seen[id] {
				out = append(out, "duplicate_call_id")
			}
			seen[id] = true
		}
		if len(seen) != wantCalls {
			out = append(out, fmt.Sprintf("tool_count:%d", len(seen)))
		}
		// Chat-framed Gemini chunks carry the ordinal inside the tool call
		// rather than at the frame top level; only enforce the dense-index
		// rule when the emitted dialect actually exposes numbered frames.
		if len(ordinals) != 0 {
			for i := 0; i < wantCalls; i++ {
				if !ordinals[strconv.Itoa(i)] {
					out = append(out, "sparse_tool_ordinal")
					break
				}
			}
		}
	}
	return out
}

func decodeOracleJSON(data []byte) map[string]any {
	dec := json.NewDecoder(bytes.NewReader(data))
	dec.UseNumber()
	var out map[string]any
	if dec.Decode(&out) != nil {
		return nil
	}
	return out
}

func geminiTextTokens(dec map[string]any) []string {
	var out []string
	cands, _ := dec["candidates"].([]any)
	for _, c := range cands {
		cm, ok := c.(map[string]any)
		if !ok {
			continue
		}
		content, ok := cm["content"].(map[string]any)
		if !ok {
			continue
		}
		parts, _ := content["parts"].([]any)
		for _, p := range parts {
			pm, ok := p.(map[string]any)
			if !ok {
				continue
			}
			if s, ok := pm["text"].(string); ok && s != "" {
				out = append(out, s)
			}
		}
	}
	return out
}

// sourceReasoningTokens extracts incremental provider reasoning from the
// source fixture in wire order. Only delta-bearing fields are read; snapshot
// fields are ignored so they cannot mask a reordered delta.
func sourceReasoningTokens(v oracleVector) []string {
	var out []string
	if v.direction == "" {
		return out
	}
	d := oracleDirectionForName(v.direction)
	for _, f := range v.frames {
		dec := decodeOracleJSON(f.Data)
		if dec == nil {
			continue
		}
		switch d.upstream {
		case UpstreamChatCompletions:
			choices, _ := dec["choices"].([]any)
			for _, ch := range choices {
				c, _ := ch.(map[string]any)
				delta, _ := c["delta"].(map[string]any)
				if s, ok := delta["reasoning_content"].(string); ok && s != "" {
					out = append(out, s)
				}
				if s, ok := delta["reasoning"].(string); ok && s != "" {
					out = append(out, s)
				}
			}
		case UpstreamResponses:
			if f.Event == "response.reasoning_summary_text.delta" {
				if s, ok := dec["delta"].(string); ok && s != "" {
					out = append(out, s)
				}
			}
		case UpstreamGemini:
			candidates, _ := dec["candidates"].([]any)
			for _, ch := range candidates {
				c, _ := ch.(map[string]any)
				content, _ := c["content"].(map[string]any)
				parts, _ := content["parts"].([]any)
				for _, p := range parts {
					part, _ := p.(map[string]any)
					if thought, _ := part["thought"].(bool); !thought {
						continue
					}
					if s, ok := part["text"].(string); ok && s != "" {
						out = append(out, s)
					}
				}
			}
		case UpstreamMessages:
			if f.Event == "content_block_delta" {
				if delta, ok := dec["delta"].(map[string]any); ok {
					if typ, _ := delta["type"].(string); typ == "thinking_delta" {
						if s, ok := delta["thinking"].(string); ok && s != "" {
							out = append(out, s)
						}
					}
				}
			}
		}
	}
	return out
}

// emittedReasoningTokens extracts reasoning tokens from the emitted client
// dialect in delivery order. A renderer that downgrades reasoning to ordinary
// text intentionally emits no reasoning token here; that degradation is
// covered by the named-loss gate in checkProtectedFeatures.
func emittedReasoningTokens(trace emittedTrace, client ClientProtocol) []string {
	var out []string
	for _, f := range trace.Frames {
		switch client {
		case ClientResponses:
			if f.Type == "response.reasoning_summary_text.delta" {
				if s, ok := f.Decoded["delta"].(string); ok && s != "" {
					out = append(out, s)
				}
			}
		case ClientMessages:
			if f.Type == "content_block_delta" {
				if delta, ok := f.Decoded["delta"].(map[string]any); ok {
					if typ, _ := delta["type"].(string); typ == "thinking_delta" {
						if s, ok := delta["thinking"].(string); ok && s != "" {
							out = append(out, s)
						}
					}
				}
			}
		case ClientGemini:
			candidates, _ := f.Decoded["candidates"].([]any)
			for _, ch := range candidates {
				c, _ := ch.(map[string]any)
				content, _ := c["content"].(map[string]any)
				parts, _ := content["parts"].([]any)
				for _, p := range parts {
					part, _ := p.(map[string]any)
					if thought, _ := part["thought"].(bool); !thought {
						continue
					}
					if s, ok := part["text"].(string); ok && s != "" {
						out = append(out, s)
					}
				}
			}
		}
	}
	return out
}

// checkReasoningOrder proves exact source-to-emitted reasoning order wherever
// the renderer preserved reasoning as reasoning. Where a renderer legitimately
// drops or downgrades reasoning, no reasoning token is emitted and the named
// loss/note gate in checkProtectedFeatures carries the obligation instead;
// this check deliberately does not fire there, because asserting order on an
// absent projection would be vacuous.
func checkReasoningOrder(v oracleVector, trace emittedTrace) []string {
	if v.direction == "" || (v.feature != "reasoning" && v.feature != "signature_reasoning") {
		return nil
	}
	d := oracleDirectionForName(v.direction)
	src := sourceReasoningTokens(v)
	got := emittedReasoningTokens(trace, d.client)
	if len(got) == 0 {
		return nil
	}
	if len(src) == 0 || strings.Join(src, "") != strings.Join(got, "") {
		return []string{"content_order"}
	}
	return nil
}

// sourceTextTokens extracts incremental text from the source fixture in wire
// order. Only delta-bearing events are read; "done"/snapshot fields are
// ignored so they cannot mask a reordered delta.
func sourceTextTokens(v oracleVector) []string {
	var out []string
	if v.direction == "" {
		return out
	}
	d := oracleDirectionForName(v.direction)
	for _, f := range v.frames {
		dec := decodeOracleJSON(f.Data)
		if dec == nil {
			continue
		}
		switch d.upstream {
		case UpstreamChatCompletions:
			choices, _ := dec["choices"].([]any)
			for _, ch := range choices {
				c, _ := ch.(map[string]any)
				delta, _ := c["delta"].(map[string]any)
				if s, ok := delta["content"].(string); ok && s != "" {
					out = append(out, s)
				}
			}
		case UpstreamResponses:
			if f.Event == "response.output_text.delta" {
				if s, ok := dec["delta"].(string); ok && s != "" {
					out = append(out, s)
				}
			}
		case UpstreamGemini:
			out = append(out, geminiTextTokens(dec)...)
		case UpstreamMessages:
			if f.Event == "content_block_delta" {
				if delta, ok := dec["delta"].(map[string]any); ok {
					if typ, _ := delta["type"].(string); typ == "text_delta" {
						if s, ok := delta["text"].(string); ok && s != "" {
							out = append(out, s)
						}
					}
				}
			}
		}
	}
	return out
}

// emittedTextTokens extracts incremental text from the emitted client dialect
// in delivery order.
func emittedTextTokens(trace emittedTrace, client ClientProtocol) []string {
	var out []string
	for _, f := range trace.Frames {
		switch client {
		case ClientResponses:
			if f.Type == "response.output_text.delta" {
				if s, ok := f.Decoded["delta"].(string); ok && s != "" {
					out = append(out, s)
				}
			}
		case ClientMessages:
			if f.Type == "content_block_delta" {
				if delta, ok := f.Decoded["delta"].(map[string]any); ok {
					if typ, _ := delta["type"].(string); typ == "text_delta" {
						if s, ok := delta["text"].(string); ok && s != "" {
							out = append(out, s)
						}
					}
				}
			}
		case ClientGemini:
			out = append(out, geminiTextTokens(f.Decoded)...)
		}
	}
	return out
}

// checkContentOrder proves the text feature's incremental content reaches the
// client with the same concatenated bytes. Reordering deltas changes that
// concatenation, so any observable order defect is caught, while benign delta
// splitting or merging by a renderer is not misflagged. It is exact for the
// text fixture family: there is no sanctioned loss on that path, so a mismatch
// is a real preservation defect. Reasoning/refusal are intentionally excluded
// here because those families have policy-gated, sanctioned re-encodings.
func checkContentOrder(v oracleVector, trace emittedTrace) []string {
	if v.direction == "" || v.feature != "text" {
		return nil
	}
	d := oracleDirectionForName(v.direction)
	src := sourceTextTokens(v)
	got := emittedTextTokens(trace, d.client)
	if len(src) == 0 || len(got) == 0 || strings.Join(src, "") != strings.Join(got, "") {
		return []string{"content_order"}
	}
	return nil
}

// frameToolID extracts the identity token a frame carries, using the same
// field priorities for both the emitted-trace checks and the tool-identity
// projection below. Keeping one extractor prevents the two from drifting.
func frameToolID(f emittedFrame) string {
	id, _ := f.Decoded["call_id"].(string)
	if id == "" {
		if item, ok := f.Decoded["item"].(map[string]any); ok && f.Type == "response.output_item.added" {
			id, _ = item["call_id"].(string)
		}
	}
	if id == "" {
		if block, ok := f.Decoded["content_block"].(map[string]any); ok && f.Type == "content_block_start" {
			id, _ = block["id"].(string)
		}
	}
	if id == "" {
		if fc, ok := f.Decoded["functionCall"].(map[string]any); ok {
			id, _ = fc["id"].(string)
		}
	}
	if id == "" && len(f.Raw["candidates"]) != 0 {
		var candidates []map[string]any
		dec := json.NewDecoder(bytes.NewReader(f.Raw["candidates"]))
		dec.UseNumber()
		if dec.Decode(&candidates) == nil {
			for _, cand := range candidates {
				content, ok := cand["content"].(map[string]any)
				if !ok {
					continue
				}
				parts, ok := content["parts"].([]any)
				if !ok {
					continue
				}
				for _, part := range parts {
					p, ok := part.(map[string]any)
					if !ok {
						continue
					}
					if call, ok := p["functionCall"].(map[string]any); ok {
						id, _ = call["id"].(string)
					}
				}
			}
		}
	}
	return id
}

func emittedToolIDs(trace emittedTrace) []string {
	var out []string
	seen := map[string]bool{}
	for _, f := range trace.Frames {
		id := frameToolID(f)
		if id == "" || seen[id] {
			continue
		}
		seen[id] = true
		out = append(out, id)
	}
	return out
}

// sourceToolIDs extracts source call identities in first-occurrence wire order
// across each upstream dialect's tool-start event.
func sourceToolIDs(v oracleVector) []string {
	var out []string
	if v.direction == "" {
		return out
	}
	d := oracleDirectionForName(v.direction)
	seen := map[string]bool{}
	add := func(id string) {
		if id != "" && !seen[id] {
			seen[id] = true
			out = append(out, id)
		}
	}
	for _, f := range v.frames {
		dec := decodeOracleJSON(f.Data)
		if dec == nil {
			continue
		}
		switch d.upstream {
		case UpstreamChatCompletions:
			choices, _ := dec["choices"].([]any)
			for _, ch := range choices {
				c, _ := ch.(map[string]any)
				delta, _ := c["delta"].(map[string]any)
				calls, _ := delta["tool_calls"].([]any)
				for _, tc := range calls {
					m, _ := tc.(map[string]any)
					id, _ := m["id"].(string)
					add(id)
				}
			}
		case UpstreamResponses:
			if f.Event == "response.output_item.added" {
				item, _ := dec["item"].(map[string]any)
				if typ, _ := item["type"].(string); typ == "function_call" {
					id, _ := item["call_id"].(string)
					add(id)
				}
			}
		case UpstreamGemini:
			cands, _ := dec["candidates"].([]any)
			for _, c := range cands {
				cm, _ := c.(map[string]any)
				content, _ := cm["content"].(map[string]any)
				parts, _ := content["parts"].([]any)
				for _, p := range parts {
					pm, _ := p.(map[string]any)
					if fc, ok := pm["functionCall"].(map[string]any); ok {
						id, _ := fc["id"].(string)
						add(id)
					}
				}
			}
		case UpstreamMessages:
			if f.Event == "content_block_start" {
				cb, _ := dec["content_block"].(map[string]any)
				if typ, _ := cb["type"].(string); typ == "tool_use" {
					id, _ := cb["id"].(string)
					add(id)
				}
			}
		}
	}
	return out
}

// checkToolIdentity proves each source call identity survives to the emitted
// client dialect in the same order. The existing uniqueness/count checks alone
// would pass a converter that consistently rewrote every call id.
func checkToolIdentity(v oracleVector, trace emittedTrace) []string {
	if v.direction == "" || (v.feature != "zero_arg_tool" && v.feature != "parallel_tools") {
		return nil
	}
	src := sourceToolIDs(v)
	got := emittedToolIDs(trace)
	if len(src) == 0 || len(got) == 0 || len(src) != len(got) {
		return []string{"tool_identity"}
	}
	for i := range src {
		if src[i] != got[i] {
			return []string{"tool_identity"}
		}
	}
	return nil
}

// checkProtectedFeatures asserts semantic facts from emitted bytes and from
// the converter's actual ConversionReport. Each rule name identifies the
// protected feature it checks.
func checkProtectedFeatures(v oracleVector, trace emittedTrace) []string {
	var out []string
	var emitted strings.Builder
	var emittedTypes []string
	for _, f := range trace.Frames {
		emittedTypes = append(emittedTypes, f.Type)
		for _, key := range []string{"delta", "text", "refusal", "thinking"} {
			if s, ok := f.Decoded[key].(string); ok {
				emitted.WriteString(s)
			}
		}
		if d, ok := f.Decoded["delta"].(map[string]any); ok {
			for _, key := range []string{"text", "thinking", "refusal", "partial_json"} {
				if s, ok := d[key].(string); ok {
					emitted.WriteString(s)
				}
			}
		}
		collectNestedStrings(f.Decoded, &emitted)
	}
	joined := emitted.String()
	if v.feature == "text" || v.feature == "reasoning" || v.feature == "refusal" {
		// Presence check only: reasoning can be an approved loss, and refusal
		// may be degraded to ordinary text, so the exact source token is not
		// portable for these families. The invariant here is that content-
		// bearing frames exist and never arrive as an empty success. Exact
		// source-to-emitted ordering for the portable text family is asserted
		// separately by checkContentOrder.
		if len(trace.Frames) == 0 || len(emittedTypes) == 0 || joined == "" {
			out = append(out, "content_order")
		}
		if v.feature == "reasoning" && joined == "" && !reportHasAny(trace.Report, FeatureProviderReasoningText, FeatureReasoningSummary) {
			out = append(out, "reasoning_gate")
		}
	}
	if v.feature == "finish_usage" {
		// Every fixture reports 5 input and 2 output tokens. The Messages
		// dialect has no total member.
		want := emittedUsage{input: "5", output: "2", total: "7"}
		if v.direction != "" && oracleDirectionForName(v.direction).client == ClientMessages {
			want.total = ""
		}
		if got := finalEmittedUsage(trace); got != want {
			out = append(out, fmt.Sprintf("usage_arithmetic:%+v", got))
		}
	}
	if v.feature == "signature_reasoning" {
		// Signature-bearing reasoning is protected when the source signature
		// is represented in emitted bytes, or when its loss is recorded. A
		// non-signature reasoning vector only needs a reasoning decision.
		if !reportHasAny(trace.Report, FeatureGeminiThoughtSignature, FeatureGeminiResponseThoughtSignature, FeatureAuthenticatedThinking, FeatureProviderReasoningText, FeatureReasoningSummary, FeatureGeminiEmptyContent) &&
			!trace.RetainedSignature && !emittedContainsKey(trace.Frames, "thoughtSignature", "signature") {
			out = append(out, "signature_gate")
		}
	}
	return out
}

func collectNestedStrings(value any, out *strings.Builder) {
	switch v := value.(type) {
	case string:
		out.WriteString(v)
	case map[string]any:
		for _, nested := range v {
			collectNestedStrings(nested, out)
		}
	case []any:
		for _, nested := range v {
			collectNestedStrings(nested, out)
		}
	}
}

func reportHasAny(report *ConversionReport, features ...Feature) bool {
	if report == nil {
		return false
	}
	for _, l := range report.Losses {
		for _, f := range features {
			if l.Feature == f {
				return true
			}
		}
	}
	return false
}

// emittedContainsKey reports whether any frame carries one of the keys, at any
// depth, with a value other than null, false or the empty string.
func emittedContainsKey(frames []emittedFrame, keys ...string) bool {
	for _, f := range frames {
		if containsKey(f.Decoded, keys) {
			return true
		}
	}
	return false
}

func containsKey(value any, keys []string) bool {
	switch v := value.(type) {
	case map[string]any:
		for k, nested := range v {
			if slices.Contains(keys, k) && nested != nil && nested != false && nested != "" {
				return true
			}
			if containsKey(nested, keys) {
				return true
			}
		}
	case []any:
		for _, nested := range v {
			if containsKey(nested, keys) {
				return true
			}
		}
	}
	return false
}

func deleteKeys(value any, keys ...string) {
	switch v := value.(type) {
	case map[string]any:
		for _, k := range keys {
			delete(v, k)
		}
		for _, nested := range v {
			deleteKeys(nested, keys...)
		}
	case []any:
		for _, nested := range v {
			deleteKeys(nested, keys...)
		}
	}
}

// frameUsage returns the usage object a frame carries, in any client dialect.
func frameUsage(f emittedFrame) map[string]any {
	for _, path := range [][]string{{"usage"}, {"response", "usage"}, {"message", "usage"}, {"usageMetadata"}} {
		value := any(f.Decoded)
		for _, key := range path {
			m, _ := value.(map[string]any)
			value = m[key]
		}
		if usage, ok := value.(map[string]any); ok {
			return usage
		}
	}
	return nil
}

type emittedUsage struct{ input, output, total string }

// finalEmittedUsage returns the usage a client holds once the stream ends:
// later members replace earlier ones.
func finalEmittedUsage(trace emittedTrace) emittedUsage {
	var out emittedUsage
	for _, f := range trace.Frames {
		usage := frameUsage(f)
		for _, m := range []struct {
			dst  *string
			keys []string
		}{
			{&out.input, []string{"input_tokens", "prompt_tokens", "promptTokenCount"}},
			{&out.output, []string{"output_tokens", "completion_tokens", "candidatesTokenCount"}},
			{&out.total, []string{"total_tokens", "totalTokenCount"}},
		} {
			for _, key := range m.keys {
				if n, ok := usage[key].(json.Number); ok {
					*m.dst = n.String()
				}
			}
		}
	}
	return out
}

// checkUsageOrder proves no content reaches the client after its final usage.
func checkUsageOrder(trace emittedTrace) []string {
	lastUsage, lastContent := -1, -1
	for i, f := range trace.Frames {
		if frameUsage(f) != nil {
			lastUsage = i
		}
		if f.Type == "response.output_text.delta" || f.Type == "content_block_delta" || len(geminiTextTokens(f.Decoded)) != 0 {
			lastContent = i
		}
	}
	if lastUsage >= 0 && lastUsage < lastContent {
		return []string{"usage_order"}
	}
	return nil
}
