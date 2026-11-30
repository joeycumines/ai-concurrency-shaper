package transcode

import (
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"strings"
	"testing"
)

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
			c(`{"candidates":[{"content":{"role":"model","parts":[{"functionCall":{"id":"` + oracleSignedCall + `","name":"f","args":{}},"thoughtSignature":"` + oracleSignature + `"}]},"index":0}]}`),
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
