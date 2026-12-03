package transcode

import (
	"encoding/json"
	"strings"
	"testing"

	"github.com/joeycumines/ai-concurrency-shaper/internal/transcode/wire/anthropicmessages"
)

type renderedResponsesInput struct {
	Input []struct {
		Type    string
		Role    string
		CallID  string `json:"call_id"`
		Content []struct{ Type, Text, Refusal string }
	}
}

func renderResponsesInput(t *testing.T, request CanonicalRequest, policy LossPolicy) renderedResponsesInput {
	t.Helper()
	context := testStreamContext()
	context.LossPolicy = policy
	raw, _, err := RenderResponsesRequest(request, context)
	if err != nil {
		t.Fatal(err)
	}
	var out renderedResponsesInput
	if err := json.Unmarshal(raw, &out); err != nil {
		t.Fatal(err)
	}
	// What the endpoint answers for anything else under an assistant message:
	// "Invalid value: 'input_text'. Supported values are: 'output_text' and 'refusal'."
	for _, item := range out.Input {
		for _, part := range item.Content {
			output := part.Type == "output_text" || part.Type == "refusal"
			if output != (item.Role == "assistant") {
				t.Errorf("%s message carries %s:\n%s", item.Role, part.Type, raw)
			}
		}
	}
	return out
}

func TestMessagesHistoryReachesResponsesUpstreams(t *testing.T) {
	decoded, err := DecodeMessagesRequest([]byte(`{"model":"m","max_tokens":9,"messages":[`+
		`{"role":"user","content":"hi"},`+
		`{"role":"assistant","content":[{"type":"text","text":"looking"},{"type":"tool_use","id":"t1","name":"f","input":{}},{"type":"text","text":""}]},`+
		`{"role":"user","content":[{"type":"tool_result","tool_use_id":"t1","content":"ok"},{"type":"text","text":"go on"}]},`+
		`{"role":"assistant","content":"done"},`+
		`{"role":"user","content":"thanks"}]}`), permissiveLossPolicy())
	if err != nil {
		t.Fatal(err)
	}
	out := renderResponsesInput(t, decoded.Request, permissiveLossPolicy())
	var shape []string
	for _, item := range out.Input {
		s := item.Type + item.Role
		for _, part := range item.Content {
			s += ":" + part.Type + "=" + part.Text
		}
		shape = append(shape, s)
	}
	want := "user:input_text=hi|assistant:output_text=looking|function_call|assistant:output_text=|function_call_output|" +
		"user:input_text=go on|assistant:output_text=done|user:input_text=thanks"
	if got := strings.ReplaceAll(strings.Join(shape, "|"), "message", ""); got != want {
		t.Fatalf("input = %s\nwant    %s", got, want)
	}
}

func TestGeminiHistoryReachesResponsesUpstreams(t *testing.T) {
	decoded, _, err := DecodeGeminiRequest([]byte(`{"contents":[`+
		`{"role":"user","parts":[{"text":"hi"}]},`+
		`{"role":"model","parts":[{"text":"hello"},{"functionCall":{"id":"c1","name":"f","args":{}}}]},`+
		`{"role":"user","parts":[{"functionResponse":{"id":"c1","name":"f","response":{"output":"ok"}}}]}]}`),
		permissiveLossPolicy(), UpstreamResponses)
	if err != nil {
		t.Fatal(err)
	}
	if out := renderResponsesInput(t, decoded.Request, permissiveLossPolicy()); len(out.Input) != 4 {
		t.Fatalf("%+v", out)
	}
}

func TestAssistantRefusalIsNativeOnResponses(t *testing.T) {
	request := CanonicalRequest{Turns: []CanonicalTurn{
		{Role: CanonicalUser, Parts: []CanonicalPart{CanonicalText{Text: "x"}}},
		{Role: CanonicalAssistant, Parts: []CanonicalPart{CanonicalRefusal{Text: "no"}}},
		{Role: CanonicalUser, Parts: []CanonicalPart{CanonicalText{Text: "y"}}},
	}}
	out := renderResponsesInput(t, request, StrictLossPolicy())
	if part := out.Input[1].Content[0]; part.Type != "refusal" || part.Refusal != "no" {
		t.Fatalf("%+v", out)
	}
	for _, part := range []CanonicalPart{
		CanonicalImage{MediaType: "image/png", Base64: "aQ=="},
		CanonicalDocument{MediaType: "application/pdf", Base64: "aQ=="},
	} {
		request.Turns[1].Parts = []CanonicalPart{part}
		if _, _, err := RenderResponsesRequest(request, testStreamContext()); err == nil || !strings.Contains(err.Error(), "assistant message") {
			t.Errorf("%T: err = %v", part, err)
		}
	}
	request.Turns[1].Role = CanonicalUser
	request.Turns[1].Parts = []CanonicalPart{CanonicalRefusal{Text: "no"}}
	if _, _, err := RenderResponsesRequest(request, testStreamContext()); err == nil {
		t.Error("a refusal in a user turn was accepted")
	}
}

func TestChatReorderOfAssistantTextIsReported(t *testing.T) {
	render := func(parts ...CanonicalPart) (string, ConversionReport) {
		raw, report, err := RenderChatRequest(CanonicalRequest{Turns: []CanonicalTurn{
			{Role: CanonicalUser, Parts: []CanonicalPart{CanonicalText{Text: "x"}}},
			{Role: CanonicalAssistant, Parts: parts},
			{Role: CanonicalUser, Parts: []CanonicalPart{CanonicalFunctionResult{CallID: "c", Parts: []CanonicalPart{CanonicalText{Text: "ok"}}}}},
		}}, testStreamContext(), ChatCapabilities{})
		if err != nil {
			t.Fatal(err)
		}
		return string(raw), report
	}
	call := CanonicalFunctionCall{CallID: "c", Name: "f", Arguments: json.RawMessage(`{}`)}
	text := CanonicalText{Text: "after"}
	before, report := render(text, call)
	if reportHasFeature(report, FeatureChatContentOrder) {
		t.Fatalf("text before a call was reported: %v", report.Losses)
	}
	after, report := render(call, text)
	if !reportHasFeature(report, FeatureChatContentOrder) {
		t.Fatalf("the reorder was silent: %v", report.Losses)
	}
	if before != after {
		t.Fatalf("the chat bytes changed:\n%s\n%s", before, after)
	}
	if _, report := render(call, CanonicalText{}); reportHasFeature(report, FeatureChatContentOrder) {
		t.Fatal("an empty text has no order to lose")
	}
}

func TestChatToolWithoutDescriptionStaysWithoutOne(t *testing.T) {
	decoded, err := DecodeMessagesRequest([]byte(`{"model":"m","max_tokens":9,"messages":[{"role":"user","content":"hi"}],`+
		`"tools":[{"name":"f","input_schema":{"type":"object"}},{"name":"g","description":"does g","input_schema":{"type":"object"}}]}`), permissiveLossPolicy())
	if err != nil {
		t.Fatal(err)
	}
	raw, _, err := RenderChatRequest(decoded.Request, testStreamContext(), ChatCapabilities{})
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(raw), `"description":""`) || !strings.Contains(string(raw), `"description":"does g"`) {
		t.Fatal(string(raw))
	}
}

func TestMessagesUpstreamCumulativeUsage(t *testing.T) {
	frames := func(start, delta string) []SSEEvent {
		e := func(typ, data string) SSEEvent { return SSEEvent{Event: typ, Data: []byte(data)} }
		return []SSEEvent{
			e("message_start", `{"type":"message_start","message":{"id":"m","type":"message","role":"assistant","content":[],"model":"m","stop_reason":null,"stop_sequence":null,"usage":`+start+`}}`),
			e("content_block_start", `{"type":"content_block_start","index":0,"content_block":{"type":"text","text":""}}`),
			e("content_block_delta", `{"type":"content_block_delta","index":0,"delta":{"type":"text_delta","text":"hi"}}`),
			e("content_block_stop", `{"type":"content_block_stop","index":0}`),
			e("message_delta", `{"type":"message_delta","delta":{"stop_reason":"end_turn","stop_sequence":null},"usage":`+delta+`}`),
			e("message_stop", `{"type":"message_stop"}`),
		}
	}
	for name, tc := range map[string]struct {
		start, delta          string
		input, cached, output int64
	}{
		"known at start":        {`{"input_tokens":10,"output_tokens":1,"cache_read_input_tokens":4}`, `{"output_tokens":7}`, 14, 4, 7},
		"known only at the end": {`{"input_tokens":0,"output_tokens":0}`, `{"input_tokens":11,"cache_read_input_tokens":5,"cache_creation_input_tokens":2,"output_tokens":7}`, 18, 5, 7},
		"repeated":              {`{"input_tokens":10,"output_tokens":1}`, `{"input_tokens":10,"output_tokens":7}`, 10, 0, 7},
	} {
		t.Run(name, func(t *testing.T) {
			state := newAnthropicUpstreamResponsesStreamState("resp_1", "m", permissiveLossPolicy())
			for _, frame := range frames(tc.start, tc.delta) {
				var event anthropicmessages.StreamEvent
				if err := json.Unmarshal(frame.Data, &event); err != nil {
					t.Fatal(err)
				}
				if _, err := state.Convert(event); err != nil {
					t.Fatal(err)
				}
			}
			usage, err := state.terminalUsage()
			if err != nil {
				t.Fatal(err)
			}
			if usage.InputTokens != tc.input || usage.InputTokensDetails.CachedTokens != tc.cached || usage.OutputTokens != tc.output || usage.TotalTokens != tc.input+tc.output {
				t.Fatalf("%+v %+v", usage, usage.InputTokensDetails)
			}
		})
	}
}

func TestChatRequestOmitsAnAbsentSchemaDescription(t *testing.T) {
	request := CanonicalRequest{
		ClientModel:      "m",
		Turns:            []CanonicalTurn{{Role: CanonicalUser, Parts: []CanonicalPart{CanonicalText{Text: "hi"}}}},
		StructuredOutput: &CanonicalStructuredOutput{Name: "n", Schema: json.RawMessage(`{"type":"object"}`)},
	}
	raw, _, err := RenderChatRequest(request, testStreamContext(), ChatCapabilities{StructuredOutputs: true})
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(raw), `"description"`) {
		t.Fatal(string(raw))
	}
}
