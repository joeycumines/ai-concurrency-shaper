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
	"net/http"
	"net/url"
	"os"
	"slices"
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

type oracleDirection struct {
	name     string
	client   ClientProtocol
	upstream UpstreamProtocol
	upPath   string
}

func oracleDirections() []oracleDirection {
	return []oracleDirection{
		{"responses_chat", ClientResponses, UpstreamChatCompletions, "/v1/chat/completions"},
		{"gemini_chat", ClientGemini, UpstreamChatCompletions, "/v1/chat/completions"},
		{"gemini_responses", ClientGemini, UpstreamResponses, "/v1/responses"},
		{"gemini_messages", ClientGemini, UpstreamMessages, "/v1/messages"},
		{"messages_responses", ClientMessages, UpstreamResponses, "/v1/responses"},
		{"responses_gemini", ClientResponses, UpstreamGemini, "/v1beta/models"},
		{"messages_gemini", ClientMessages, UpstreamGemini, "/v1beta/models"},
		{"messages_chat", ClientMessages, UpstreamChatCompletions, "/v1/chat/completions"},
	}
}

func oracleDirectionForName(name string) oracleDirection {
	for _, d := range oracleDirections() {
		if d.name == name {
			return d
		}
	}
	panic("unknown direction " + name)
}

func oraclePolicy() LossPolicy {
	features := []Feature{
		FeatureToolSchemaStrictness, FeatureReasoningSummary, FeatureProviderReasoningText,
		FeatureUsageUnknown, FeatureUsageCacheReadUnknown, FeatureUsageCacheWriteUnknown,
		FeatureUsageReasoningUnknown,
		FeatureGeminiThoughtSignature, FeatureGeminiResponseThoughtSignature,
		FeatureGeminiCallIDSynthesized, FeatureGeminiUsageBreakdown,
		FeatureResponseServiceTier, FeatureMissingEventName,
		FeatureOutputItemBoundaries, FeatureOutputPhase,
		// Stream thinking carries source-authenticated signatures. This
		// permission is required only for vectors that actually carry an
		// authenticated thinking block; the report assertion below makes the
		// decision observable rather than an unchecked blanket allowance.
		FeatureAuthenticatedThinking,
	}
	allowed := make(map[Feature]struct{}, len(features))
	for _, f := range features {
		allowed[f] = struct{}{}
	}
	return LossPolicy{Allowed: allowed}
}

func oracleHandler(t testing.TB, d oracleDirection) *TranscodeHandler {
	t.Helper()
	route := "/v1/" + d.name
	if d.client == ClientGemini {
		route = "/v1beta/models/{model}:generateContent"
	}
	key, err := NewRouteKey(http.MethodPost, route)
	if err != nil {
		t.Fatal(err)
	}
	mapping := Mapping{
		ClientRoute:      key,
		ClientProtocol:   d.client,
		UpstreamProtocol: d.upstream,
		UpstreamPath:     d.upPath,
		Auth:             AuthPolicy{Mode: AuthNone},
		ModelMap:         ModelMap{AllowIdentity: true},
		LossPolicy:       oraclePolicy(),
	}
	u, err := url.Parse("https://upstream.example")
	if err != nil {
		t.Fatal(err)
	}
	return NewTranscodeHandler(
		HandlerConfig{Mapping: mapping, Upstream: u},
		func(*http.Request) (*http.Response, error) { return nil, errors.New("oracle does not call upstream") },
		nil,
	)
}

// oracleConverter is the only construction path used by every vector. The
// context fields are exactly those newFrameConverter reads.
func oracleConverter(t testing.TB, d oracleDirection) frameConverter {
	return oracleConverterWithCapabilities(t, d, ChatCapabilities{})
}

// oracleConverterWithCapabilities builds the same production converter with an
// explicit capability profile. It exists so an adversarial case can exercise a
// capability-gated render path (for example provider_reasoning_thinking) that
// the default strict profile would drop with a named loss before rendering.
func oracleConverterWithCapabilities(t testing.TB, d oracleDirection, caps ChatCapabilities) frameConverter {
	t.Helper()
	h := oracleHandler(t, d)
	// newFrameConverter reads the mapping's capability profile when it builds
	// the render state (e.g. Messages->Responses reads
	// h.cfg.Mapping.ChatCapabilities), so set both it and the exchange context.
	h.cfg.Mapping.ChatCapabilities = caps
	ctx := &ExchangeContext{
		IDs:                  NewExchangeIDs(),
		RequestedClientModel: "m",
		UpstreamModel:        "m",
		LossPolicy:           h.cfg.Mapping.LossPolicy,
		Capabilities:         caps,
		GeminiSignatures:     NewGeminiSignatureStore(GeminiSignatureConfig{}),
		GeminiSignatureScope: "oracle",
	}
	converter, err := h.newFrameConverter(ctx)
	if err != nil {
		t.Fatalf("%s: newFrameConverter: %v", d.name, err)
	}
	return converter
}

// ---------------------------------------------------------------------------
// Generated vector matrix: 8 directions x 7 feature families
// ---------------------------------------------------------------------------

var oracleFeatures = []string{
	"text", "reasoning", "zero_arg_tool", "parallel_tools",
	"finish_usage", "refusal", "signature_reasoning",
}

type oracleVector struct {
	direction string
	feature   string
	frames    []SSEEvent
	sentinel  string
}

func oracleVectors() []oracleVector {
	var out []oracleVector
	for _, d := range oracleDirections() {
		for _, feature := range oracleFeatures {
			v := oracleVector{direction: d.name, feature: feature}
			switch d.upstream {
			case UpstreamChatCompletions:
				v.frames, v.sentinel = oracleChatFrames(feature), "[DONE]"
			case UpstreamResponses:
				v.frames, v.sentinel = oracleResponsesFrames(feature), "eof"
			case UpstreamGemini:
				v.frames, v.sentinel = oracleGeminiFrames(feature), "eof"
			case UpstreamMessages:
				v.frames, v.sentinel = oracleMessagesFrames(feature), "eof"
			}
			out = append(out, v)
		}
	}
	return out
}

func chatChunkJSON(delta, finish, usage string) []byte {
	var b strings.Builder
	b.WriteString(`{"id":"chatcmpl-oracle","object":"chat.completion.chunk","created":1710000000,"model":"m","choices":[{"index":0,"delta":`)
	b.WriteString(delta)
	b.WriteString(`,"finish_reason":`)
	if finish == "" {
		b.WriteString(`null`)
	} else {
		fmt.Fprintf(&b, "%q", finish)
	}
	b.WriteString(`}]`)
	if usage != "" {
		b.WriteString(`,"usage":` + usage)
	}
	b.WriteString(`}`)
	return []byte(b.String())
}

func oracleChatFrames(feature string) []SSEEvent {
	f := func(delta, finish, usage string) SSEEvent {
		return SSEEvent{Data: chatChunkJSON(delta, finish, usage)}
	}
	switch feature {
	case "text":
		return []SSEEvent{
			f(`{"role":"assistant","content":"hel"}`, "", ""),
			f(`{"content":"lo"}`, "", ""),
			f(`{}`, "stop", ""),
		}
	case "reasoning":
		return []SSEEvent{
			// Two fragments so the capability-gated reasoning projection can
			// be checked for ORDER, not just presence, by swapping them.
			f(`{"role":"assistant","reasoning_content":"wh"}`, "", ""),
			f(`{"reasoning_content":"y"}`, "", ""),
			f(`{"content":"answer"}`, "", ""),
			f(`{}`, "stop", ""),
		}
	case "zero_arg_tool":
		return []SSEEvent{
			f(`{"role":"assistant","tool_calls":[{"index":0,"id":"call_zero","type":"function","function":{"name":"f","arguments":""}}]}`, "", ""),
			f(`{}`, "tool_calls", ""),
		}
	case "parallel_tools":
		return []SSEEvent{
			f(`{"role":"assistant","tool_calls":[{"index":0,"id":"call_a","type":"function","function":{"name":"f","arguments":"{\"a\":1}"}}]}`, "", ""),
			f(`{"tool_calls":[{"index":1,"id":"call_b","type":"function","function":{"name":"g","arguments":"{\"b\":2}"}}]}`, "", ""),
			f(`{}`, "tool_calls", ""),
		}
	case "finish_usage":
		return []SSEEvent{
			f(`{"role":"assistant","content":"x"}`, "", ""),
			f(`{}`, "stop", ""),
			{Data: []byte(`{"id":"chatcmpl-oracle","object":"chat.completion.chunk","created":1710000000,"model":"m","choices":[],"usage":{"prompt_tokens":5,"completion_tokens":2,"total_tokens":7}}`)},
		}
	case "refusal":
		return []SSEEvent{
			f(`{"role":"assistant","refusal":"I will not"}`, "", ""),
			f(`{}`, "content_filter", ""),
		}
	case "signature_reasoning":
		return []SSEEvent{
			f(`{"role":"assistant","reasoning":"secret"}`, "", ""),
			f(`{"content":"done"}`, "", ""),
			f(`{}`, "stop", ""),
		}
	}
	panic("unknown feature " + feature)
}

const oracleResponsesEnvelope = `"object":"response","created_at":1710000000,"status":"%s","error":null,"incomplete_details":null,"instructions":null,"max_output_tokens":256,"model":"m","output":[],"parallel_tool_calls":true,"previous_response_id":null,"reasoning":null,"store":false,"temperature":1,"text":{"format":{"type":"text"}},"tool_choice":"auto","tools":[],"top_p":1,"truncation":"disabled","usage":%s,"user":null,"metadata":null`

func oracleResponsesEvent(name string, seq int, status, usage string) SSEEvent {
	data := fmt.Sprintf(`{"type":%q,"sequence_number":%d,"response":{"id":"resp_o",`, name, seq)
	data += fmt.Sprintf(oracleResponsesEnvelope, status, usage) + `}}`
	return SSEEvent{Event: name, Data: []byte(data)}
}

func oracleResponsesFrames(feature string) []SSEEvent {
	event := func(name, data string) SSEEvent { return SSEEvent{Event: name, Data: []byte(data)} }
	created := oracleResponsesEvent("response.created", 0, "in_progress", "null")
	inProgress := oracleResponsesEvent("response.in_progress", 1, "in_progress", "null")
	completed := oracleResponsesEvent("response.completed", 99, "completed", "null")
	switch feature {
	case "text":
		return []SSEEvent{
			created, inProgress,
			event("response.output_item.added", `{"type":"response.output_item.added","sequence_number":2,"output_index":0,"item":{"id":"msg_o","type":"message","status":"in_progress","role":"assistant","content":[]}}`),
			event("response.content_part.added", `{"type":"response.content_part.added","sequence_number":3,"item_id":"msg_o","output_index":0,"content_index":0,"part":{"type":"output_text","text":"","annotations":[]}}`),
			event("response.output_text.delta", `{"type":"response.output_text.delta","sequence_number":4,"item_id":"msg_o","output_index":0,"content_index":0,"delta":"hello","logprobs":[]}`),
			event("response.output_text.done", `{"type":"response.output_text.done","sequence_number":5,"item_id":"msg_o","output_index":0,"content_index":0,"text":"hello","logprobs":[]}`),
			event("response.content_part.done", `{"type":"response.content_part.done","sequence_number":6,"item_id":"msg_o","output_index":0,"content_index":0,"part":{"type":"output_text","text":"hello","annotations":[]}}`),
			event("response.output_item.done", `{"type":"response.output_item.done","sequence_number":7,"output_index":0,"item":{"id":"msg_o","type":"message","status":"completed","role":"assistant","content":[{"type":"output_text","text":"hello","annotations":[]}]}}`),
			completed,
		}
	case "reasoning", "signature_reasoning":
		return []SSEEvent{
			created, inProgress,
			event("response.output_item.added", `{"type":"response.output_item.added","sequence_number":2,"output_index":0,"item":{"id":"rs_o","type":"reasoning","status":"in_progress","summary":[]}}`),
			event("response.reasoning_summary_part.added", `{"type":"response.reasoning_summary_part.added","sequence_number":3,"item_id":"rs_o","output_index":0,"summary_index":0,"part":{"type":"summary_text","text":""}}`),
			event("response.reasoning_summary_text.delta", `{"type":"response.reasoning_summary_text.delta","sequence_number":4,"item_id":"rs_o","output_index":0,"summary_index":0,"delta":"think"}`),
			event("response.reasoning_summary_text.done", `{"type":"response.reasoning_summary_text.done","sequence_number":5,"item_id":"rs_o","output_index":0,"summary_index":0,"text":"think"}`),
			event("response.reasoning_summary_part.done", `{"type":"response.reasoning_summary_part.done","sequence_number":6,"item_id":"rs_o","output_index":0,"summary_index":0,"part":{"type":"summary_text","text":"think"}}`),
			event("response.output_item.done", `{"type":"response.output_item.done","sequence_number":7,"output_index":0,"item":{"id":"rs_o","type":"reasoning","status":"completed","summary":[{"type":"summary_text","text":"think"}]}}`),
			completed,
		}
	case "zero_arg_tool", "parallel_tools":
		calls, seq := 1, 2
		if feature == "parallel_tools" {
			calls = 2
		}
		frames := []SSEEvent{created, inProgress}
		for i := 0; i < calls; i++ {
			id, name, args := "call_zero", "f", "{}"
			if i == 1 {
				id, name, args = "call_second", "g", `{"b":2}`
			}
			frames = append(frames,
				event("response.output_item.added", fmt.Sprintf(`{"type":"response.output_item.added","sequence_number":%d,"output_index":%d,"item":{"id":"item_%s","type":"function_call","status":"in_progress","call_id":%q,"name":%q,"arguments":""}}`, seq, i, id, id, name)),
			)
			seq++
			frames = append(frames, event("response.function_call_arguments.done", fmt.Sprintf(`{"type":"response.function_call_arguments.done","sequence_number":%d,"item_id":"item_%s","output_index":%d,"arguments":%q}`, seq, id, i, args)))
			seq++
			frames = append(frames, event("response.output_item.done", fmt.Sprintf(`{"type":"response.output_item.done","sequence_number":%d,"output_index":%d,"item":{"id":"item_%s","type":"function_call","status":"completed","call_id":%q,"name":%q,"arguments":%q}}`, seq, i, id, id, name, args)))
			seq++
		}
		return append(frames, completed)
	case "finish_usage":
		text := oracleResponsesFrames("text")
		usage := `{"input_tokens":5,"output_tokens":2,"total_tokens":7,"input_tokens_details":null,"output_tokens_details":null}`
		return append(text[:len(text)-1], oracleResponsesEvent("response.completed", 99, "completed", usage))
	case "refusal":
		return []SSEEvent{
			created, inProgress,
			event("response.output_item.added", `{"type":"response.output_item.added","sequence_number":2,"output_index":0,"item":{"id":"msg_o","type":"message","status":"in_progress","role":"assistant","content":[]}}`),
			event("response.content_part.added", `{"type":"response.content_part.added","sequence_number":3,"item_id":"msg_o","output_index":0,"content_index":0,"part":{"type":"refusal","refusal":""}}`),
			event("response.refusal.delta", `{"type":"response.refusal.delta","sequence_number":4,"item_id":"msg_o","output_index":0,"content_index":0,"delta":"no"}`),
			event("response.refusal.done", `{"type":"response.refusal.done","sequence_number":5,"item_id":"msg_o","output_index":0,"content_index":0,"refusal":"no"}`),
			event("response.content_part.done", `{"type":"response.content_part.done","sequence_number":6,"item_id":"msg_o","output_index":0,"content_index":0,"part":{"type":"refusal","refusal":"no"}}`),
			event("response.output_item.done", `{"type":"response.output_item.done","sequence_number":7,"output_index":0,"item":{"id":"msg_o","type":"message","status":"completed","role":"assistant","content":[{"type":"refusal","refusal":"no"}]}}`),
			completed,
		}
	}
	panic("unknown feature " + feature)
}

func oracleGeminiFrames(feature string) []SSEEvent {
	c := func(data string) SSEEvent { return SSEEvent{Data: []byte(data)} }
	switch feature {
	case "text":
		return []SSEEvent{
			c(`{"candidates":[{"content":{"role":"model","parts":[{"text":"hello"}]},"index":0}]}`),
			c(`{"candidates":[{"finishReason":"STOP","index":0}]}`),
			c(`{"usageMetadata":{"promptTokenCount":5,"candidatesTokenCount":2,"totalTokenCount":7}}`),
		}
	case "reasoning":
		return []SSEEvent{
			c(`{"candidates":[{"content":{"role":"model","parts":[{"text":"think","thought":true}]},"index":0}]}`),
			c(`{"candidates":[{"content":{"role":"model","parts":[{"text":"answer"}]},"index":0}]}`),
			c(`{"candidates":[{"finishReason":"STOP","index":0}]}`),
		}
	case "zero_arg_tool", "parallel_tools":
		frames := []SSEEvent{c(`{"candidates":[{"content":{"role":"model","parts":[{"functionCall":{"id":"call_zero","name":"f","args":{}}}]},"index":0}]}`)}
		if feature == "parallel_tools" {
			frames = append(frames, c(`{"candidates":[{"content":{"role":"model","parts":[{"functionCall":{"id":"call_second","name":"g","args":{"b":2}}}]},"index":0}]}`))
		}
		return append(frames, c(`{"candidates":[{"finishReason":"STOP","index":0}]}`))
	case "finish_usage":
		return []SSEEvent{
			c(`{"candidates":[{"content":{"role":"model","parts":[{"text":"x"}]},"finishReason":"STOP","index":0}]}`),
			c(`{"usageMetadata":{"promptTokenCount":5,"candidatesTokenCount":2,"totalTokenCount":7}}`),
		}
	case "refusal":
		return []SSEEvent{
			c(`{"candidates":[{"content":{"role":"model","parts":[{"text":"blocked"}]},"index":0}]}`),
			c(`{"candidates":[{"finishReason":"SAFETY","finishMessage":"blocked by safety","index":0}]}`),
		}
	case "signature_reasoning":
		return []SSEEvent{
			c(`{"candidates":[{"content":{"role":"model","parts":[{"functionCall":{"id":"call_sig","name":"f","args":{}},"thoughtSignature":"sig-abc"}]},"index":0}]}`),
			c(`{"candidates":[{"finishReason":"STOP","index":0}]}`),
		}
	}
	panic("unknown feature " + feature)
}

func oracleMessagesFrames(feature string) []SSEEvent {
	f := func(name, data string) SSEEvent { return SSEEvent{Event: name, Data: []byte(data)} }
	start := f("message_start", `{"type":"message_start","message":{"id":"msg_o","type":"message","role":"assistant","content":[],"model":"m","stop_reason":null,"stop_sequence":null,"usage":{"input_tokens":5,"output_tokens":1}}}`)
	stop := f("message_delta", `{"type":"message_delta","delta":{"stop_reason":"end_turn","stop_sequence":null},"usage":{"output_tokens":2}}`)
	messageStop := f("message_stop", `{"type":"message_stop"}`)
	switch feature {
	case "text":
		return []SSEEvent{
			start,
			f("content_block_start", `{"type":"content_block_start","index":0,"content_block":{"type":"text","text":""}}`),
			f("content_block_delta", `{"type":"content_block_delta","index":0,"delta":{"type":"text_delta","text":"hello"}}`),
			f("content_block_stop", `{"type":"content_block_stop","index":0}`),
			stop, messageStop,
		}
	case "reasoning", "signature_reasoning":
		return []SSEEvent{
			start,
			f("content_block_start", `{"type":"content_block_start","index":0,"content_block":{"type":"thinking","thinking":"","signature":""}}`),
			f("content_block_delta", `{"type":"content_block_delta","index":0,"delta":{"type":"thinking_delta","thinking":"think"}}`),
			f("content_block_delta", `{"type":"content_block_delta","index":0,"delta":{"type":"signature_delta","signature":"sig-real"}}`),
			f("content_block_stop", `{"type":"content_block_stop","index":0}`),
			stop, messageStop,
		}
	case "zero_arg_tool", "parallel_tools":
		frames := []SSEEvent{
			start,
			f("content_block_start", `{"type":"content_block_start","index":0,"content_block":{"type":"tool_use","id":"call_zero","name":"f","input":{}}}`),
			f("content_block_stop", `{"type":"content_block_stop","index":0}`),
		}
		if feature == "parallel_tools" {
			frames = append(frames,
				f("content_block_start", `{"type":"content_block_start","index":1,"content_block":{"type":"tool_use","id":"call_second","name":"g","input":{}}}`),
				f("content_block_delta", `{"type":"content_block_delta","index":1,"delta":{"type":"input_json_delta","partial_json":"{\"b\":2}"}}`),
				f("content_block_stop", `{"type":"content_block_stop","index":1}`),
			)
		}
		return append(frames, stop, messageStop)
	case "finish_usage":
		return []SSEEvent{start, stop, messageStop}
	case "refusal":
		return []SSEEvent{
			start,
			f("content_block_start", `{"type":"content_block_start","index":0,"content_block":{"type":"text","text":""}}`),
			f("content_block_delta", `{"type":"content_block_delta","index":0,"delta":{"type":"text_delta","text":"I cannot"}}`),
			f("content_block_stop", `{"type":"content_block_stop","index":0}`),
			f("message_delta", `{"type":"message_delta","delta":{"stop_reason":"refusal","stop_sequence":null},"usage":{"output_tokens":2}}`),
			messageStop,
		}
	}
	panic("unknown feature " + feature)
}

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
}

var terminalEventTypes = map[string]bool{
	"response.completed": true, "response.incomplete": true,
	"response.failed": true, "error": true, "message_stop": true,
}

// isErrorTerminal reports whether a terminal label ends the stream with an
// error. An error may cut an open block; a success terminal may not.
func isErrorTerminal(label string) bool {
	return label == "error" || label == "response.failed" || label == "gemini.error"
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
		return trace
	}
	batch, err := converter.FinalizeEOF()
	if err != nil {
		trace.EOFError = err
	}
	appendBatch(t, v, &trace, batch)
	trace.Report = converter.ConversionReport()
	return trace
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

// --- Source-to-emitted preservation checks ---------------------------------
//
// The checks above prove that emitted frames are individually well formed and
// that a terminal is delivered once. They do not, on their own, prove that the
// content and tool identity the SOURCE carried survived the conversion: a
// converter that reordered text deltas or rewrote a call id would still pass.
// The helpers below derive the expected ordered facts from the fixture frames
// themselves and compare them with the ordered facts in the emitted trace.
// Both sides are decoded with UseNumber so no identity token is collapsed.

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
			!strings.Contains(joined, "sig") && !emittedContainsKey(trace.Frames, "thoughtSignature", "signature", "thought") {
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
