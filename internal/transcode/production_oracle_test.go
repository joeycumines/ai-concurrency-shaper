package transcode

// Production-converter preservation oracle and --integration simulator.
//
// Every vector in the matrix is driven through the frameConverter that
// handlerstream.go's newFrameConverter selects for a real Mapping. Semantic
// facts come only from emitted frame bytes and the converter's own
// ConversionReport. Loss/note gates come from real decoder/renderer reports
// or real policy refusals, never from caller booleans.

import (
	"bytes"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"os"
	"strconv"
	"strings"
	"testing"

	"github.com/joeycumines/ai-concurrency-shaper/internal/transcode/wire"
)

var integrationFlag = flag.Bool("integration", false, "run the full transcode stream simulator and preservation oracle")

func TestMain(m *testing.M) {
	flag.Parse()
	os.Exit(m.Run())
}

// ---------------------------------------------------------------------------
// Production converter construction: mirrors handlerstream.go
// ---------------------------------------------------------------------------

// ---------------------------------------------------------------------------
// Generated vector matrix: 8 directions x 7 feature families
// ---------------------------------------------------------------------------

// ---------------------------------------------------------------------------
// Strict projection of emitted bytes
// ---------------------------------------------------------------------------

type emittedFrame struct {
	Type    string
	Data    []byte // exact emitted wire bytes, retained for chained composition
	Raw     map[string]json.RawMessage
	Decoded map[string]any
}

type emittedTrace struct {
	Frames       []emittedFrame
	TerminalHits []string
	Report       *ConversionReport
	Terminals    int
	EOFError     error

	// RetainedSignature reports that the source's call signature is in the
	// exchange's signature store, from which a replay restores it.
	RetainedSignature bool
}

func decodeEmittedFrame(t testing.TB, v oracleVector, f frameEvent) emittedFrame {
	t.Helper()
	if f.Type == "" && v.direction != "gemini_chat" && v.direction != "gemini_responses" && v.direction != "gemini_messages" {
		t.Fatalf("emitted frame has no event name: %s", f.Data)
	}
	var raw map[string]json.RawMessage
	if err := wire.Decode(f.Data, &raw); err != nil {
		t.Fatalf("wire.Decode(%s): %v", f.Data, err)
	}
	var typ string
	if len(raw["type"]) == 0 {
		typ = "" // data-only Gemini chunks carry no type field
	} else if err := wire.Decode(raw["type"], &typ); err != nil {
		t.Fatalf("decode type: %v", err)
	}
	if typ != f.Type {
		t.Fatalf("event %q does not match JSON type %q", f.Type, typ)
	}
	var decoded map[string]any
	if err := wire.Decode(f.Data, &decoded); err != nil {
		t.Fatalf("wire.Decode into facts: %v", err)
	}
	// wire.Decode uses encoding/json number semantics; re-decode the exact
	// already-validated bytes with UseNumber so integer facts never collapse.
	dec := json.NewDecoder(bytes.NewReader(f.Data))
	dec.UseNumber()
	var numbered map[string]any
	if err := dec.Decode(&numbered); err != nil {
		t.Fatalf("UseNumber re-decode: %v", err)
	}
	return emittedFrame{Type: f.Type, Data: append([]byte(nil), f.Data...), Raw: raw, Decoded: numbered}
}

func driveConverter(t testing.TB, converter frameConverter, v oracleVector) emittedTrace {
	t.Helper()
	trace := emittedTrace{}
	for i, f := range v.frames {
		batch, err := converter.Convert(f)
		if err != nil {
			t.Fatalf("%s/%s frame %d: %v", v.direction, v.feature, i, err)
		}
		appendBatch(t, v, &trace, batch)
	}
	if v.sentinel == "[DONE]" {
		batch, err := converter.Convert(SSEEvent{Data: []byte("[DONE]")})
		if err != nil {
			t.Fatalf("%s/%s [DONE]: %v", v.direction, v.feature, err)
		}
		appendBatch(t, v, &trace, batch)
		// The reader stops draining at the first terminal batch: it never
		// calls FinalizeEOF on that path, even if the upstream body stays
		// open after the sentinel.
		trace.Report = converter.ConversionReport()
		trace.RetainedSignature = retainedSignature(converter)
		return trace
	}
	batch, err := converter.FinalizeEOF()
	if err != nil {
		trace.EOFError = err
	}
	appendBatch(t, v, &trace, batch)
	trace.Report = converter.ConversionReport()
	trace.RetainedSignature = retainedSignature(converter)
	return trace
}

// retainedSignature looks up the signature the Gemini vector attaches to its
// function call.
func retainedSignature(converter frameConverter) bool {
	var ctx *ExchangeContext
	switch c := converter.(type) {
	case *geminiToResponsesConverter:
		ctx = c.state.ctx
	case *geminiToAnthropicConverter:
		ctx = c.gemini.ctx
	default:
		return false
	}
	signature, ok := ctx.GeminiSignatures.Get(ctx.GeminiSignatureScope, oracleSignedCall)
	return ok && signature == oracleSignature
}

const (
	oracleSignedCall = "call_sig"
	oracleSignature  = "sig-abc"
)

func appendBatch(t testing.TB, v oracleVector, trace *emittedTrace, batch convertedBatch) {
	t.Helper()
	if batch.Terminal {
		trace.Terminals++
	}
	if trace.Terminals > 1 {
		return // the reader stops reading after the first terminal batch
	}
	for _, e := range batch.Events {
		f := decodeEmittedFrame(t, v, e)
		trace.Frames = append(trace.Frames, f)
		if label := emittedTerminalLabel(f); label != "" {
			trace.TerminalHits = append(trace.TerminalHits, label)
		}
	}
}

// --- Source-to-emitted preservation checks ---------------------------------
//
// The checks above prove that emitted frames are individually well formed and
// that a terminal is delivered once. They do not, on their own, prove that the
// content and tool identity the SOURCE carried survived the conversion: a
// converter that reordered text deltas or rewrote a call id would still pass.
// The helpers below derive the expected ordered facts from the fixture frames
// themselves and compare them with the ordered facts in the emitted trace.
// Both sides are decoded with UseNumber so no identity token is collapsed.

// ---------------------------------------------------------------------------
// Real report and policy gates for request-side protected features
// ---------------------------------------------------------------------------

const isErrorRequest = `{"model":"m","max_tokens":64,"messages":[{"role":"user","content":[{"type":"tool_result","tool_use_id":"t1","is_error":true,"content":"boom"}]}]}`

func assertIsErrorGate(t testing.TB, policy LossPolicy) string {
	t.Helper()
	_, rule := convertIsErrorRequest(t, policy)
	switch {
	case strings.HasPrefix(rule, "conversion_report:"):
		if !policy.Allows(FeatureToolResultErrorStatus) {
			t.Fatalf("strict policy recorded an unapproved loss: %s", rule)
		}
	case strings.HasPrefix(rule, "policy_refusal:"):
		if policy.Allows(FeatureToolResultErrorStatus) {
			t.Fatalf("permissive policy refused an approved loss: %s", rule)
		}
	default:
		t.Fatalf("is_error gate missing from real ConversionReport: %s", rule)
	}
	return rule
}

func convertIsErrorRequest(t testing.TB, policy LossPolicy) (*ConversionReport, string) {
	t.Helper()
	result, err := DecodeMessagesRequest([]byte(isErrorRequest), policy)
	if err != nil {
		t.Fatalf("decode messages request: %v", err)
	}
	ctx := &ExchangeContext{IDs: NewExchangeIDs(), LossPolicy: policy, RequestedClientModel: "m", UpstreamModel: "m"}
	_, report, err := RenderChatRequest(result.Request, ctx, ChatCapabilities{})
	var unsupported *UnsupportedFeatureError
	if errors.As(err, &unsupported) && unsupported.Feature == string(FeatureToolResultErrorStatus) {
		if policy.Allows(FeatureToolResultErrorStatus) {
			t.Fatalf("permissive policy refused an approved loss: %v", err)
		}
		return &result.Report, "policy_refusal:tool_result_error_status"
	}
	if err != nil {
		t.Fatalf("unexpected is_error conversion error: %v", err)
	}
	for _, loss := range report.Losses {
		if loss.Feature == FeatureToolResultErrorStatus && loss.Kind == LossRecord {
			if !policy.Allows(FeatureToolResultErrorStatus) {
				t.Fatalf("strict policy recorded an unapproved loss: %+v", report.Losses)
			}
			return &report, "conversion_report:tool_result_error_status at " + loss.Path
		}
	}
	t.Fatalf("is_error gate missing from real ConversionReport: %+v", report.Losses)
	return nil, ""
}

func hasIsErrorReportEntry(report *ConversionReport) bool {
	if report == nil {
		return false
	}
	for _, loss := range report.Losses {
		if loss.Feature == FeatureToolResultErrorStatus && loss.Kind == LossRecord {
			return true
		}
	}
	return false
}

func cloneConversionReport(in *ConversionReport) *ConversionReport {
	if in == nil {
		return nil
	}
	out := *in
	out.Losses = append([]ConversionLoss(nil), in.Losses...)
	return &out
}

func stripIsErrorFromReport(report *ConversionReport) int {
	if report == nil {
		return 0
	}
	kept := report.Losses[:0]
	removed := 0
	for _, loss := range report.Losses {
		if loss.Feature == FeatureToolResultErrorStatus && loss.Kind == LossRecord {
			removed++
			continue
		}
		kept = append(kept, loss)
	}
	report.Losses = kept
	return removed
}

// ---------------------------------------------------------------------------
// Ordinary tests: fast, real converters
// ---------------------------------------------------------------------------

func TestProductionConverterVectorMatrix(t *testing.T) {
	vectors := oracleVectors()
	if got, want := len(vectors), len(oracleDirections())*len(oracleFeatures); got != want {
		t.Fatalf("vector count = %d, want %d", got, want)
	}
	for _, v := range vectors {
		v := v
		t.Run(v.direction+"/"+v.feature, func(t *testing.T) {
			trace := driveConverter(t, oracleConverter(t, oracleDirectionForName(v.direction)), v)
			if violations := checkTraceInvariants(v, trace); len(violations) != 0 {
				t.Fatalf("invariant violations: %v", violations)
			}
			if (v.feature == "text" || v.feature == "reasoning" || v.feature == "refusal") && len(trace.Frames) == 0 {
				t.Fatal("content feature produced no emitted frames")
			}
		})
	}
}

func TestStrictProjectionRejectsCorruptJSON(t *testing.T) {
	if err := wire.Decode([]byte(`{"a":1,"a":2}`), &map[string]any{}); err == nil {
		t.Fatal("duplicate key accepted")
	}
	var large struct {
		Value int64 `json:"value"`
	}
	if err := wire.Decode([]byte(`{"value":9007199254740993}`), &large); err != nil || large.Value != 9007199254740993 {
		t.Fatalf("large integer not preserved: %d, %v", large.Value, err)
	}
}

func TestLossAndNoteGateComesFromRealReport(t *testing.T) {
	for _, policy := range []LossPolicy{
		StrictLossPolicy(),
		{Allowed: map[Feature]struct{}{FeatureToolResultErrorStatus: {}}},
	} {
		rule := assertIsErrorGate(t, policy)
		if !strings.HasPrefix(rule, "conversion_report:") && !strings.HasPrefix(rule, "policy_refusal:") {
			t.Fatalf("non-report gate: %s", rule)
		}
	}
}

// ---------------------------------------------------------------------------
// Adversarial corpus and mutation checks (integration only)
// ---------------------------------------------------------------------------

type adversarialCase struct {
	name      string
	feature   string
	direction string
	mutate    func([]SSEEvent) []SSEEvent
	wantRule  string
	// normalizes marks a legal but hostile source that production must repair
	// rather than reject: the emitted trace must satisfy every invariant.
	normalizes bool
	// capabilities is the capability profile for the converter driving this
	// case. The zero value models the strict default; a capability-gated
	// render path must be enabled explicitly to be exercised.
	capabilities ChatCapabilities
}

func adversarialCases() []adversarialCase {
	return []adversarialCase{
		{
			name: "duplicate_terminal", feature: "text", direction: "responses_chat",
			mutate: func(frames []SSEEvent) []SSEEvent {
				return append(frames, frames[len(frames)-1], SSEEvent{Data: []byte("[DONE]")})
			},
			wantRule: "converter_rejection",
		},
		{
			name: "post_terminal_delta", feature: "text", direction: "responses_chat",
			mutate: func(frames []SSEEvent) []SSEEvent {
				return append(frames, SSEEvent{Data: chatChunkJSON(`{"content":"late"}`, "", "")})
			},
			wantRule: "converter_rejection",
		},
		{
			name: "unclosed_block_at_success", feature: "text", direction: "messages_responses",
			mutate:   func(frames []SSEEvent) []SSEEvent { return frames[:len(frames)-2] },
			wantRule: "eof_error",
		},
		{
			name: "sparse_tool_ordinal", feature: "parallel_tools", direction: "responses_chat",
			mutate: func(frames []SSEEvent) []SSEEvent {
				out := append([]SSEEvent(nil), frames...)
				out[1] = SSEEvent{Data: chatChunkJSON(`{"tool_calls":[{"index":3,"id":"call_b","type":"function","function":{"name":"g","arguments":"{}"}}]}`, "", "")}
				return out
			},
			normalizes: true,
			wantRule:   "normalized",
		},
		{
			// A source that loses the closing brace leaves arguments no
			// Gemini functionCall.args object can represent.
			name: "missing_zero_arg_braces", feature: "zero_arg_tool", direction: "gemini_chat",
			mutate: func(frames []SSEEvent) []SSEEvent {
				out := append([]SSEEvent(nil), frames...)
				out[0] = SSEEvent{Data: chatChunkJSON(`{"role":"assistant","tool_calls":[{"index":0,"id":"call_zero","type":"function","function":{"name":"f","arguments":"{"}}]}`, "", "")}
				return out
			},
			wantRule: "converter_rejection",
		},
		{
			name: "finish_before_block_close", feature: "text", direction: "messages_responses",
			mutate: func(frames []SSEEvent) []SSEEvent {
				out := append([]SSEEvent(nil), frames...)
				out[len(out)-2], out[len(out)-1] = out[len(out)-1], out[len(out)-2]
				return out
			},
			wantRule: "converter_rejection",
		},
		{
			// An incomplete envelope with an output item that was never closed
			// must not emit a Gemini finishReason chunk: the FSM deliberately
			// tolerates open items at an incomplete envelope and relies on the
			// render machine to enforce validation class 14.
			name: "incomplete_with_open_item", feature: "text", direction: "gemini_responses",
			mutate: func(_ []SSEEvent) []SSEEvent {
				ev := func(name, data string) SSEEvent { return SSEEvent{Event: name, Data: []byte(data)} }
				return []SSEEvent{
					oracleResponsesEvent("response.created", 0, "in_progress", "null"),
					ev("response.output_item.added", `{"type":"response.output_item.added","sequence_number":1,"output_index":0,"item":{"id":"msg_o","type":"message","status":"in_progress","role":"assistant","content":[]}}`),
					ev("response.incomplete", `{"type":"response.incomplete","sequence_number":2,"response":{"id":"resp_o","object":"response","created_at":1710000000,"status":"incomplete","incomplete_details":{"reason":"max_output_tokens"},"error":null,"model":"m","output":[],"usage":null}}`),
				}
			},
			wantRule: "converter_rejection",
		},
		{
			// A reasoning item whose reasoning_summary_part.done was cut off
			// must not reach a success terminal while its thinking block is
			// open. This is the production bracket-balance regression for the
			// Responses-to-Messages terminal gate.
			name: "unclosed_thinking_block_at_success", feature: "reasoning", direction: "messages_responses",
			mutate: func(frames []SSEEvent) []SSEEvent {
				out := make([]SSEEvent, 0, len(frames))
				for _, f := range frames {
					if bytes.Contains(f.Data, []byte(`"type":"response.reasoning_summary_part.done"`)) {
						continue
					}
					out = append(out, f)
				}
				return out
			},
			wantRule:     "converter_rejection",
			capabilities: ChatCapabilities{ProviderReasoningThinking: true},
		},
	}
}

func checkSparseSourceOrdinals(frames []SSEEvent) string {
	ordinals := map[string]bool{}
	for _, frame := range frames {
		var chunk struct {
			Choices []struct {
				Delta struct {
					ToolCalls []struct {
						Index int64 `json:"index"`
					} `json:"tool_calls"`
				} `json:"delta"`
			} `json:"choices"`
		}
		if err := wire.Decode(frame.Data, &chunk); err != nil {
			continue
		}
		for _, choice := range chunk.Choices {
			for _, call := range choice.Delta.ToolCalls {
				ordinals[strconv.FormatInt(call.Index, 10)] = true
			}
		}
	}
	for i := 0; i < 2; i++ {
		if !ordinals[strconv.Itoa(i)] {
			return "sparse_tool_ordinal:" + strconv.Itoa(i)
		}
	}
	return "accepted"
}

func runAdversarialCase(t testing.TB, ac adversarialCase) string {
	t.Helper()
	frames, sentinel := oracleFrames(ac.direction, ac.feature)
	v := oracleVector{ac.direction, ac.feature, ac.mutate(frames), sentinel}
	if ac.name == "sparse_tool_ordinal" && checkSparseSourceOrdinals(v.frames) == "accepted" {
		t.Fatalf("adversarial %s source is not sparse", ac.name)
	}
	converter := oracleConverterWithCapabilities(t, oracleDirectionForName(ac.direction), ac.capabilities)
	trace := emittedTrace{}
	for i, f := range v.frames {
		batch, err := converter.Convert(f)
		if err != nil {
			return "converter_rejection:frame_" + fmt.Sprint(i) + ":" + err.Error()
		}
		appendBatch(t, v, &trace, batch)
	}
	if v.sentinel == "[DONE]" {
		batch, err := converter.Convert(SSEEvent{Data: []byte("[DONE]")})
		if err != nil {
			return "converter_rejection:sentinel:" + err.Error()
		}
		appendBatch(t, v, &trace, batch)
		// The reader stops at the first terminal batch; do not finalize.
		return finishAdversarial(ac, v, trace)
	}
	batch, err := converter.FinalizeEOF()
	if err != nil {
		return "eof_error:" + err.Error()
	}
	appendBatch(t, v, &trace, batch)
	return finishAdversarial(ac, v, trace)
}

// finishAdversarial receives the exact (possibly mutated) source vector that
// was fed to the converter. Source-derived checks such as tool-identity must
// compare against those frames, not an empty fixture: a future parallel-tools
// adversarial case would otherwise be rejected by a phantom identity loss.
func finishAdversarial(ac adversarialCase, v oracleVector, trace emittedTrace) string {
	if ac.normalizes {
		if violations := checkTraceInvariants(v, trace); len(violations) != 0 {
			return strings.Join(violations, ",")
		}
		return "normalized"
	}
	if trace.Terminals > 1 || len(trace.TerminalHits) > 1 {
		return "duplicate_terminal"
	}
	if trace.Terminals == 0 {
		return "missing_terminal"
	}
	return "accepted"
}

func oracleFrames(direction, feature string) ([]SSEEvent, string) {
	d := oracleDirectionForName(direction)
	switch d.upstream {
	case UpstreamChatCompletions:
		return oracleChatFrames(feature), "[DONE]"
	case UpstreamResponses:
		return oracleResponsesFrames(feature), "eof"
	case UpstreamGemini:
		return oracleGeminiFrames(feature), "eof"
	case UpstreamMessages:
		return oracleMessagesFrames(feature), "eof"
	}
	panic("unknown upstream")
}

func TestIntegrationSimulator(t *testing.T) {
	if !*integrationFlag {
		return
	}
	vectors := oracleVectors()
	adversarial := adversarialCases()
	mutants := oracleMutants()
	var clean, rejected, normalized, caught int
	for _, v := range vectors {
		trace := driveConverter(t, oracleConverter(t, oracleDirectionForName(v.direction)), v)
		if violations := checkTraceInvariants(v, trace); len(violations) != 0 {
			t.Fatalf("%s/%s: %v", v.direction, v.feature, violations)
		}
		clean++
	}
	// Reasoning preservation is capability-gated: the default strict profile
	// drops provider reasoning under a named loss. Drive the reasoning
	// fixtures again with the sanctioned capability so exact source-to-emitted
	// reasoning order is actually exercised on the render paths that preserve
	// it, rather than checked vacuously on traces with no reasoning tokens.
	for _, v := range vectors {
		if v.feature != "reasoning" && v.feature != "signature_reasoning" {
			continue
		}
		trace := driveConverter(t, oracleConverterWithCapabilities(t, oracleDirectionForName(v.direction), ChatCapabilities{ProviderReasoningThinking: true}), v)
		if violations := checkReasoningOrder(v, trace); len(violations) != 0 {
			t.Fatalf("%s/%s capability reasoning: %v", v.direction, v.feature, violations)
		}
	}
	for _, ac := range adversarial {
		rule := runAdversarialCase(t, ac)
		t.Logf("adversarial %s outcome %s", ac.name, rule)
		if rule == "accepted" {
			t.Fatalf("adversarial %s was not rejected", ac.name)
		}
		if !strings.HasPrefix(rule, ac.wantRule) {
			t.Fatalf("adversarial %s: rule %q, want prefix %q", ac.name, rule, ac.wantRule)
		}
		if ac.normalizes {
			normalized++
		} else {
			rejected++
		}
	}
	for _, m := range mutants {
		seedDirection := m.direction
		if seedDirection == "" {
			seedDirection = "responses_chat"
		}
		seedFeature := m.feature
		if seedFeature == "" {
			seedFeature = "text"
		}
		frames, sentinel := oracleFrames(seedDirection, seedFeature)
		seedVector := oracleVector{direction: seedDirection, feature: seedFeature, frames: frames, sentinel: sentinel}
		currentSeed := driveConverter(t, oracleConverterWithCapabilities(t, oracleDirectionForName(seedDirection), m.capabilities), seedVector)
		if m.name == "strip_is_error" {
			// The stream converters record no request-side loss for a stream
			// text vector. This mutant must mutate a real ConversionReport, so
			// seed it from the permissive request conversion that actually
			// records the is_error loss under a named policy decision.
			report, _ := convertIsErrorRequest(t, LossPolicy{Allowed: map[Feature]struct{}{FeatureToolResultErrorStatus: {}}})
			currentSeed.Report = cloneConversionReport(report)
		}
		if cleanViolations := m.check(t, currentSeed); len(cleanViolations) != 0 {
			t.Fatalf("mutant %s seed already fails: %v", m.name, cleanViolations)
		}
		trace := cloneEmittedTrace(currentSeed)
		m.mutate(&trace)
		violations := m.check(t, trace)
		found := false
		for _, v := range violations {
			if v == m.detector || strings.HasPrefix(v, m.detector+":") {
				found = true
			}
		}
		if !found {
			t.Fatalf("mutant %s evaded detector %s: %v", m.name, m.detector, violations)
		}
		caught++
	}
	invariants := []string{
		"terminal_lifecycle", "tool_identity", "dense_tool_ordinals", "zero_arg_braces",
		"strict_canonical_json", "real_report_gate", "policy_refusal_gate",
		"content_order", "source_text_order", "source_tool_identity",
		"emitted_bracket_balance", "gemini_terminal_visibility", "usage_order", "usage_arithmetic", "adversarial_corpus", "mutation_detection",
	}
	directions := make([]string, 0, len(oracleDirections()))
	for _, d := range oracleDirections() {
		directions = append(directions, d.name)
	}
	fmt.Printf("integration: directions=%d [%s] vectors=%d invariants=%d [%s] adversarial=%d mutants=%d clean=%d rejected=%d normalized=%d caught=%d\n",
		len(directions), strings.Join(directions, ","), len(vectors), len(invariants), strings.Join(invariants, ","),
		len(adversarial), len(mutants), clean, rejected, normalized, caught)
}

// An upstream failure may cut an open block: the error terminal is legal, a
// success terminal over the same open block is not.
func TestEmittedBracketsAtErrorTerminal(t *testing.T) {
	v := oracleVector{direction: "messages_responses", feature: "text"}
	v.frames = append(oracleResponsesFrames("text")[:5:5], SSEEvent{
		Event: "response.failed",
		Data:  []byte(`{"type":"response.failed","sequence_number":9,"response":{"id":"resp_o","object":"response","created_at":1710000000,"status":"failed","incomplete_details":null,"error":{"code":"server_error","message":"x"},"model":"m","output":[],"usage":null}}`),
	})
	converter := oracleConverter(t, oracleDirectionForName(v.direction))
	trace := emittedTrace{}
	for _, f := range v.frames {
		batch, err := converter.Convert(f)
		if err != nil {
			t.Fatal(err)
		}
		appendBatch(t, v, &trace, batch)
	}
	if n := len(trace.Frames); n == 0 || trace.Frames[n-1].Type != "error" {
		t.Fatalf("seed did not end in an error event: %d frames", n)
	}
	if got := checkEmittedBrackets(trace); len(got) != 0 {
		t.Fatalf("error terminal over an open block was rejected: %v", got)
	}
	trace.Frames[len(trace.Frames)-1].Type = "message_stop"
	if got := checkEmittedBrackets(trace); len(got) == 0 || !strings.HasPrefix(got[0], "bracket_open_at_terminal") {
		t.Fatalf("success terminal over an open block was accepted: %v", got)
	}
	trace.Frames[len(trace.Frames)-1].Type = "error"
	trace.Frames = append(trace.Frames, emittedFrame{Type: "content_block_start", Decoded: map[string]any{"index": json.Number("1")}})
	if got := checkEmittedBrackets(trace); len(got) == 0 || got[0] != "bracket_after_terminal" {
		t.Fatalf("block opened after an error terminal was accepted: %v", got)
	}
}

func TestEmittedTerminalLabelRecognizesGeminiError(t *testing.T) {
	v := oracleVector{direction: "gemini_responses", feature: "text"}
	frame, ok := oracleConverter(t, oracleDirectionForName(v.direction)).(interface {
		ErrorEvent(error) (frameEvent, bool)
	}).ErrorEvent(errors.New("boom"))
	if !ok {
		t.Fatal("converter rendered no error frame")
	}
	if label := emittedTerminalLabel(decodeEmittedFrame(t, v, frame)); label == "" {
		t.Fatalf("Gemini error frame is not a terminal: %s", frame.Data)
	}
}

func TestEmittedContainsKeyIsRecursive(t *testing.T) {
	frames := []emittedFrame{{Decoded: decodeOracleJSON([]byte(`{"candidates":[{"content":{"parts":[{"thoughtSignature":"sig","text":""}]}}]}`))}}
	if !emittedContainsKey(frames, "thoughtSignature") {
		t.Fatal("nested key not found")
	}
	if emittedContainsKey(frames, "text") || emittedContainsKey(frames, "signature") {
		t.Fatal("empty or absent key reported present")
	}
}

func TestCloneEmittedTraceIsolatesReport(t *testing.T) {
	seed := emittedTrace{Report: &ConversionReport{Losses: []ConversionLoss{
		{Feature: FeatureToolResultErrorStatus, Kind: LossRecord}, {Feature: FeatureUsageUnknown, Kind: LossRecord},
	}}}
	clone := cloneEmittedTrace(seed)
	stripIsErrorFromReport(clone.Report)
	if !hasIsErrorReportEntry(seed.Report) || len(seed.Report.Losses) != 2 {
		t.Fatalf("mutating a clone changed its seed: %+v", seed.Report.Losses)
	}
}
