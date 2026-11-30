package transcode

// Production-converter preservation oracle.
//
// Every vector in the matrix is driven through the frameConverter that
// handlerstream.go's newFrameConverter selects for a real Mapping. Semantic
// facts come only from emitted frame bytes and the converter's own
// ConversionReport. Loss/note gates come from real decoder/renderer reports
// or real policy refusals, never from caller booleans.

import (
	"bytes"
	"encoding/json"
	"fmt"
	"strconv"
	"strings"
	"testing"

	"github.com/joeycumines/ai-concurrency-shaper/internal/transcode/wire"
)

type emittedFrame struct {
	Type    string
	Data    []byte // exact emitted wire bytes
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

func TestProductionConverterVectorMatrix(t *testing.T) {
	vectors := oracleVectors()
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

func TestConverterReasoningOrder(t *testing.T) {
	// The strict profile drops provider reasoning under a named loss, so the
	// order is only observable with the capability on.
	for _, v := range oracleVectors() {
		if v.feature != "reasoning" && v.feature != "signature_reasoning" {
			continue
		}
		trace := driveConverter(t, oracleConverterWithCapabilities(t, oracleDirectionForName(v.direction), ChatCapabilities{ProviderReasoningThinking: true}), v)
		if violations := checkReasoningOrder(v, trace); len(violations) != 0 {
			t.Errorf("%s/%s: %v", v.direction, v.feature, violations)
		}
	}
}

func TestConverterAdversarialStreams(t *testing.T) {
	for _, ac := range adversarialCases() {
		t.Run(ac.name, func(t *testing.T) {
			if rule := runAdversarialCase(t, ac); !strings.HasPrefix(rule, ac.wantRule) {
				t.Fatalf("rule %q, want prefix %q", rule, ac.wantRule)
			}
		})
	}
}
