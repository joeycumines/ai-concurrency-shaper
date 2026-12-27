package transcode

import (
	"encoding/json"
	"errors"
	"slices"
	"strings"
	"testing"
)

// chatReplayStream is one converted chat stream: its state, every event a client
// received, and the items in the order their done events arrived.
type chatReplayStream struct {
	ctx    *ExchangeContext
	state  *chatResponsesStreamState
	events []ResponsesSSEEvent
}

// runChatReplayStream converts the given sseChatChunk frames in one replay mode.
func runChatReplayStream(t *testing.T, mode string, capabilities ChatCapabilities, frames ...string) chatReplayStream {
	t.Helper()
	ctx := testStreamContext()
	ctx.LossPolicy = allLossesPolicy()
	ctx.ReasoningCodec = mustEphemeralCodec(t)
	ctx.ChatReasoningReplay = mode
	out := chatReplayStream{
		ctx:   ctx,
		state: newChatResponsesStreamState(ctx, ctx.LossPolicy, capabilities, "resp_1", "m", 1, nil),
	}
	for i, frame := range frames {
		chunk, err := chatStreamChunkFromSSE(SSEEvent{Data: []byte(strings.TrimPrefix(strings.TrimSpace(frame), "data: "))})
		if err != nil {
			t.Fatalf("frame %d: %v", i, err)
		}
		events, err := out.state.Convert(chunk)
		if err != nil {
			t.Fatalf("frame %d: %v", i, err)
		}
		out.events = append(out.events, events...)
	}
	terminal, released := out.state.releaseTerminal()
	if !released {
		t.Fatal("the stream held no terminal")
	}
	out.events = append(out.events, terminal...)
	return out
}

// items decodes the output items the client received, in arrival order, with
// the output index each was announced at.
func (r chatReplayStream) items(t *testing.T, event string) (items []json.RawMessage, indexes []int64) {
	t.Helper()
	for _, e := range r.events {
		raw, err := json.Marshal(e)
		if err != nil {
			t.Fatal(err)
		}
		var decoded struct {
			Type        string          `json:"type"`
			OutputIndex int64           `json:"output_index"`
			Item        json.RawMessage `json:"item"`
		}
		if err := json.Unmarshal(raw, &decoded); err != nil {
			t.Fatal(err)
		}
		if decoded.Type == event {
			items, indexes = append(items, decoded.Item), append(indexes, decoded.OutputIndex)
		}
	}
	return items, indexes
}

// itemTypes names the type of each done item, in arrival order.
func (r chatReplayStream) itemTypes(t *testing.T) (types []string) {
	t.Helper()
	items, _ := r.items(t, "response.output_item.done")
	for _, item := range items {
		var decoded struct {
			Type string `json:"type"`
		}
		if err := json.Unmarshal(item, &decoded); err != nil {
			t.Fatal(err)
		}
		types = append(types, decoded.Type)
	}
	return types
}

// records opens every sealed carrier the client received.
func (r chatReplayStream) records(t *testing.T) (records []string) {
	t.Helper()
	items, _ := r.items(t, "response.output_item.done")
	for _, item := range items {
		var decoded struct {
			EncryptedContent string `json:"encrypted_content"`
		}
		if err := json.Unmarshal(item, &decoded); err != nil {
			t.Fatal(err)
		}
		if decoded.EncryptedContent == "" {
			continue
		}
		_, data, err := openArtifact(t, r.ctx.ReasoningCodec, r.ctx.reasoningScope(), decoded.EncryptedContent)
		if err != nil {
			t.Fatal(err)
		}
		records = append(records, string(data))
	}
	return records
}

// replay sends the received items back the way a Responses client that stores
// them in arrival order does, and returns the chat messages sent upstream.
func (r chatReplayStream) replay(t *testing.T, tail ...string) ([]chatReplayMessage, ConversionReport) {
	t.Helper()
	items, _ := r.items(t, "response.output_item.done")
	items = slices.Insert(items, 0, json.RawMessage(`{"type":"message","role":"user","content":"q"}`))
	for _, item := range tail {
		items = append(items, json.RawMessage(item))
	}
	raw, err := json.Marshal(items)
	if err != nil {
		t.Fatal(err)
	}
	var input ResponsesInput
	if err := json.Unmarshal(raw, &input); err != nil {
		t.Fatal(err)
	}
	var report ConversionReport
	var artifacts SourceArtifacts
	turns, err := responsesInputToTurns(input, r.ctx.LossPolicy, &report, &artifacts)
	if err != nil {
		t.Fatal(err)
	}
	request := CanonicalRequest{Turns: turns}
	if err := resolveReasoning(&request, r.ctx, &report); err != nil {
		t.Fatal(err)
	}
	return renderChatReplay(t, request, r.ctx)
}

// chatReplayMessage is the replay surface of one rendered chat message.
type chatReplayMessage struct {
	Role             string          `json:"role"`
	Content          json.RawMessage `json:"content"`
	ReasoningContent string          `json:"reasoning_content"`
	ReasoningDetails json.RawMessage `json:"reasoning_details"`
	ToolCalls        []struct {
		ID           string          `json:"id"`
		ExtraContent json.RawMessage `json:"extra_content"`
	} `json:"tool_calls"`
}

func renderChatReplay(t *testing.T, request CanonicalRequest, ctx *ExchangeContext) ([]chatReplayMessage, ConversionReport) {
	t.Helper()
	rendered, report, err := RenderChatRequest(request, ctx, ChatCapabilities{})
	if err != nil {
		t.Fatalf("render: %v", err)
	}
	var decoded struct {
		Messages []chatReplayMessage `json:"messages"`
	}
	if err := json.Unmarshal(rendered, &decoded); err != nil {
		t.Fatal(err)
	}
	return decoded.Messages, report
}

func sseChatCall(index, id, name, arguments, extra string) string {
	return `{"index":` + index + `,"id":"` + id + `","type":"function","function":{"name":"` + name + `","arguments":` +
		quotedJSON(arguments) + `}` + extra + `}`
}

const chatCallSignature = `,"extra_content":{"google":{"thought_signature":"call-sig"}}`

// TestChatStreamHeldDetailsMergeOnce proves reasoning details that arrive while a
// call's arguments are incomplete reach the record exactly once.
func TestChatStreamHeldDetailsMergeOnce(t *testing.T) {
	stream := runChatReplayStream(t, "reasoning_details", ChatCapabilities{},
		sseChatChunk(`{"tool_calls":[`+sseChatCall("0", "call_1", "f", "", "")+`]}`, ""),
		sseChatChunk(`{"reasoning":"abc","reasoning_details":[{"type":"reasoning.text","index":0,"text":"abc"}]}`, ""),
		sseChatChunk(`{}`, "tool_calls"),
	)
	want := `[{"index":0,"text":"abc","type":"reasoning.text"}]`
	if got := stream.records(t); len(got) != 1 || got[0] != want {
		t.Fatalf("records = %v, want %s", got, want)
	}
}

// TestChatStreamDetailsWithoutIndex proves fragments that omit the optional
// index merge into the entries they continue.
func TestChatStreamDetailsWithoutIndex(t *testing.T) {
	for name, tc := range map[string]struct {
		fragments []string
		want      string
	}{
		"continued text": {
			[]string{`[{"type":"reasoning.text","text":"a"}]`, `[{"type":"reasoning.text","text":"b"}]`, `[{"type":"reasoning.text","signature":"s"}]`},
			`[{"signature":"s","text":"ab","type":"reasoning.text"}]`,
		},
		"null index": {
			[]string{`[{"type":"reasoning.text","index":null,"text":"a"}]`, `[{"index":0,"type":"reasoning.summary","summary":"b"}]`},
			`[{"index":0,"summary":"b","type":"reasoning.summary"},{"text":"a","type":"reasoning.text"}]`,
		},
		"a signature ends its text": {
			[]string{`[{"type":"reasoning.text","text":"a","signature":"s"}]`, `[{"type":"reasoning.text","text":"b"}]`},
			`[{"signature":"s","text":"a","type":"reasoning.text"},{"text":"b","type":"reasoning.text"}]`,
		},
		"another id or type": {
			[]string{`[{"type":"reasoning.text","id":"1","text":"a"}]`, `[{"type":"reasoning.text","id":"2","text":"b"}]`, `[{"type":"reasoning.summary","summary":"c"}]`},
			`[{"id":"1","text":"a","type":"reasoning.text"},{"id":"2","text":"b","type":"reasoning.text"},{"summary":"c","type":"reasoning.summary"}]`,
		},
		"encrypted entries stay whole": {
			[]string{`[{"type":"reasoning.encrypted","data":"x"}]`, `[{"type":"reasoning.encrypted","data":"y"}]`},
			`[{"data":"x","type":"reasoning.encrypted"},{"data":"y","type":"reasoning.encrypted"}]`,
		},
	} {
		t.Run(name, func(t *testing.T) {
			var frames []string
			for _, fragment := range tc.fragments {
				frames = append(frames, sseChatChunk(`{"reasoning_details":`+fragment+`}`, ""))
			}
			stream := runChatReplayStream(t, "reasoning_details", ChatCapabilities{}, append(frames, sseChatChunk(`{}`, "stop"))...)
			if got := stream.records(t); len(got) != 1 || got[0] != tc.want {
				t.Fatalf("records = %v, want %s", got, tc.want)
			}
		})
	}
}

// TestChatExtraContentPlaceholderScope proves the placeholder goes only to the
// first call of a current-turn message: parallel calls are signed on their first
// call alone, and history is not validated.
func TestChatExtraContentPlaceholderScope(t *testing.T) {
	call := func(id string) CanonicalFunctionCall {
		return CanonicalFunctionCall{CallID: id, Name: "f", Arguments: json.RawMessage(`{}`)}
	}
	signature, err := json.Marshal(map[string]string{
		"level": "tool_call", "call_id": "c1", "fn_name": "f", "signature": "sig", "args_sha256": canonicalArgsSHA256(json.RawMessage(`{}`)),
	})
	if err != nil {
		t.Fatal(err)
	}
	user := CanonicalTurn{Role: CanonicalUser, Parts: []CanonicalPart{CanonicalText{Text: "q"}}}
	results := func(ids ...string) CanonicalTurn {
		turn := CanonicalTurn{Role: CanonicalUser}
		for _, id := range ids {
			turn.Parts = append(turn.Parts, CanonicalFunctionResult{CallID: id, Parts: []CanonicalPart{CanonicalText{Text: "r"}}})
		}
		return turn
	}
	ctx := &ExchangeContext{IDs: NewExchangeIDs(), LossPolicy: StrictLossPolicy(), ChatReasoningReplay: "google_extra_content"}

	// A strict policy refuses the placeholder, so a render proves none was needed.
	messages, _ := renderChatReplay(t, CanonicalRequest{Turns: []CanonicalTurn{
		user,
		{Role: CanonicalAssistant, Parts: []CanonicalPart{call("old")}},
		results("old"),
		user,
		{Role: CanonicalAssistant, Parts: []CanonicalPart{
			call("c1"), call("c2"), CanonicalReasoning{Kind: reasoningChatExtraContentSignature, Data: signature},
		}},
		results("c1", "c2"),
	}}, ctx)
	for _, message := range messages {
		for _, call := range message.ToolCalls {
			if signed := strings.Contains(string(call.ExtraContent), `"sig"`); signed != (call.ID == "c1") || !signed && call.ExtraContent != nil {
				t.Fatalf("call %s extra_content = %s", call.ID, call.ExtraContent)
			}
		}
	}

	ctx.LossPolicy = allLossesPolicy()
	messages, report := renderChatReplay(t, CanonicalRequest{Turns: []CanonicalTurn{
		user, {Role: CanonicalAssistant, Parts: []CanonicalPart{call("c1"), call("c2")}}, results("c1", "c2"),
	}}, ctx)
	calls := messages[1].ToolCalls
	if !strings.Contains(string(calls[0].ExtraContent), skipThoughtSignatureValidator) || calls[1].ExtraContent != nil {
		t.Fatalf("calls = %s, %s; want the placeholder on the first alone", calls[0].ExtraContent, calls[1].ExtraContent)
	}
	if got := countReportFeature(report, FeatureGeminiThoughtSignaturePlaceholder); got != 1 {
		t.Fatalf("placeholder losses = %d, want 1", got)
	}
}

// TestChatReplayModeChangeKeepsConversation proves a record another mode sealed
// is dropped under authenticated_thinking, the loss every other unusable record
// takes, that a turn holding nothing else is omitted, and that denying the loss
// still refuses the request.
func TestChatReplayModeChangeKeepsConversation(t *testing.T) {
	user := CanonicalTurn{Role: CanonicalUser, Parts: []CanonicalPart{CanonicalText{Text: "q"}}}
	for kind, data := range map[reasoningFamily]string{
		reasoningChatReasoningText:         `{"text":"why","source_field":"reasoning"}`,
		reasoningChatReasoningDetails:      `[{"type":"reasoning.text","index":0,"text":"why"}]`,
		reasoningChatExtraContentSignature: `{"level":"message","signature":"sig"}`,
	} {
		t.Run(string(kind), func(t *testing.T) {
			request := CanonicalRequest{Turns: []CanonicalTurn{
				user, {Role: CanonicalAssistant, Parts: []CanonicalPart{CanonicalReasoning{Kind: kind, Data: []byte(data)}}}, user,
			}}
			ctx := &ExchangeContext{
				IDs: NewExchangeIDs(), LossPolicy: LossPolicy{Allowed: map[Feature]struct{}{FeatureAuthenticatedThinking: {}}},
			}
			messages, report := renderChatReplay(t, request, ctx)
			if len(messages) != 2 || messages[0].Role != "user" || messages[1].Role != "user" {
				t.Fatalf("messages = %+v, want the two user messages", messages)
			}
			if got := countReportFeature(report, FeatureAuthenticatedThinking); got != 1 {
				t.Fatalf("losses = %+v, want one authenticated_thinking", report.Losses)
			}
			ctx.LossPolicy = StrictLossPolicy()
			var unsupported *UnsupportedFeatureError
			if _, _, err := RenderChatRequest(request, ctx, ChatCapabilities{}); !errors.As(err, &unsupported) || unsupported.Feature != string(FeatureAuthenticatedThinking) {
				t.Fatalf("strict: err = %v, want a refusal", err)
			}
		})
	}
}

// TestChatOrphanSignatureIsNoMessage proves a turn whose only part is the
// signature of a call the client dropped is a loss, never a bodiless message.
func TestChatOrphanSignatureIsNoMessage(t *testing.T) {
	user := CanonicalTurn{Role: CanonicalUser, Parts: []CanonicalPart{CanonicalText{Text: "q"}}}
	ctx := &ExchangeContext{IDs: NewExchangeIDs(), LossPolicy: allLossesPolicy(), ChatReasoningReplay: "google_extra_content"}
	messages, report := renderChatReplay(t, CanonicalRequest{Turns: []CanonicalTurn{
		user,
		{Role: CanonicalAssistant, Parts: []CanonicalPart{CanonicalReasoning{
			Kind: reasoningChatExtraContentSignature, Data: []byte(`{"level":"tool_call","call_id":"gone","signature":"sig"}`),
		}}},
		user,
	}}, ctx)
	if len(messages) != 2 || countReportFeature(report, FeatureAuthenticatedThinking) != 1 {
		t.Fatalf("messages = %+v, losses = %+v; want the turn omitted with one loss", messages, report.Losses)
	}
}

// TestChatReplayRecordReturnsToItsCall proves a record returns to the message
// holding the reply's call when a Responses client replays the reply as several
// assistant turns, and that it never reaches a call it does not name.
func TestChatReplayRecordReturnsToItsCall(t *testing.T) {
	const output = `{"type":"function_call_output","call_id":"call_1","output":"ok"}`
	for _, tc := range []struct {
		mode, delta string
		signed      bool
	}{
		{"reasoning_content", `{"reasoning_content":"why"}`, false},
		{"reasoning_details", `{"reasoning_details":[{"type":"reasoning.text","index":0,"text":"why"}]}`, false},
		{"google_extra_content", `{}`, true},
	} {
		t.Run(tc.mode, func(t *testing.T) {
			extra := ""
			if tc.signed {
				extra = chatCallSignature
			}
			stream := runChatReplayStream(t, tc.mode, ChatCapabilities{},
				sseChatChunk(tc.delta, ""),
				sseChatChunk(`{"tool_calls":[`+sseChatCall("0", "call_1", "f", `{"a":1}`, extra)+`]}`, ""),
				sseChatContent("after"),
				sseChatChunk(`{}`, "tool_calls"),
			)
			if got := stream.itemTypes(t); !slices.Equal(got, []string{"function_call", "message", "reasoning"}) {
				t.Fatalf("items = %v", got)
			}
			messages, report := stream.replay(t, output)
			holds := func(message chatReplayMessage) bool {
				return message.ReasoningContent == "why" || strings.Contains(string(message.ReasoningDetails), "why") ||
					len(message.ToolCalls) == 1 && strings.Contains(string(message.ToolCalls[0].ExtraContent), "call-sig")
			}
			if len(messages) != 4 || !holds(messages[1]) || holds(messages[2]) {
				t.Fatalf("messages = %+v, want the record on the call's message alone", messages)
			}
			if countReportFeature(report, FeatureAuthenticatedThinking) != 0 {
				t.Fatalf("losses = %+v", report.Losses)
			}
		})
	}
}

// TestChatReplayRecordStaysOffOtherCalls proves a record is not moved when the
// adjacent turn's call differs in any part of its identity, or is ambiguous.
func TestChatReplayRecordStaysOffOtherCalls(t *testing.T) {
	arguments := json.RawMessage(`{"a":1}`)
	anchored := CanonicalReasoning{
		Kind: reasoningChatReasoningText, Data: []byte(`{"text":"why","source_field":"reasoning_content"}`),
		Call: GeminiSignatureKey{CallID: "c1", Namespace: "ns", Function: "f", ArgsSHA256: canonicalArgsSHA256(arguments)},
	}
	own := CanonicalFunctionCall{CallID: "c1", Namespace: "ns", Name: "f", Arguments: arguments}
	turn := func(parts ...CanonicalPart) CanonicalTurn {
		return CanonicalTurn{Role: CanonicalAssistant, Parts: parts}
	}
	for name, tc := range map[string]struct {
		turns []CanonicalTurn
		want  int
	}{
		"its call":        {[]CanonicalTurn{turn(own), turn(CanonicalText{Text: "t"}, anchored)}, 0},
		"other id":        {[]CanonicalTurn{turn(CanonicalFunctionCall{CallID: "c2", Namespace: "ns", Name: "f", Arguments: arguments}), turn(CanonicalText{Text: "t"}, anchored)}, 1},
		"other name":      {[]CanonicalTurn{turn(CanonicalFunctionCall{CallID: "c1", Namespace: "ns", Name: "g", Arguments: arguments}), turn(CanonicalText{Text: "t"}, anchored)}, 1},
		"other namespace": {[]CanonicalTurn{turn(CanonicalFunctionCall{CallID: "c1", Name: "f", Arguments: arguments}), turn(CanonicalText{Text: "t"}, anchored)}, 1},
		"other arguments": {[]CanonicalTurn{turn(CanonicalFunctionCall{CallID: "c1", Namespace: "ns", Name: "f", Arguments: json.RawMessage(`{"a":2}`)}), turn(CanonicalText{Text: "t"}, anchored)}, 1},
		"ambiguous":       {[]CanonicalTurn{turn(own), turn(own), turn(CanonicalText{Text: "t"}, anchored)}, 2},
		"across a user turn": {[]CanonicalTurn{
			turn(own), {Role: CanonicalUser, Parts: []CanonicalPart{CanonicalFunctionResult{CallID: "c1"}}}, turn(CanonicalText{Text: "t"}, anchored),
		}, 2},
		"unanchored": {[]CanonicalTurn{turn(own), turn(CanonicalText{Text: "t"}, CanonicalReasoning{Kind: anchored.Kind, Data: anchored.Data})}, 1},
	} {
		t.Run(name, func(t *testing.T) {
			before := len(tc.turns[len(tc.turns)-1].Parts)
			got := -1
			for i, turn := range attachChatReplayRecords(tc.turns) {
				for _, part := range turn.Parts {
					if _, ok := part.(CanonicalReasoning); ok {
						if got >= 0 {
							t.Fatal("the record was duplicated")
						}
						got = i
					}
				}
			}
			if got != tc.want {
				t.Fatalf("the record is on turn %d, want %d", got, tc.want)
			}
			if len(tc.turns[len(tc.turns)-1].Parts) != before {
				t.Fatal("the caller's turns were modified")
			}
		})
	}
}

// TestChatStreamReplayCaptureIsBounded proves reasoning retained only for replay
// cannot grow without limit, and that outgrowing the bound costs the record, not
// the answer.
func TestChatStreamReplayCaptureIsBounded(t *testing.T) {
	big := strings.Repeat("x", maxStreamAccumulatedBytes/2)
	for _, tc := range []struct{ mode, delta string }{
		{"off", `{"reasoning_content":"` + big + `"}`},
		{"reasoning_content", `{"reasoning_content":"` + big + `"}`},
		{"reasoning_details", `{"reasoning_details":[{"type":"reasoning.text","index":0,"text":"` + big + `"}]}`},
	} {
		t.Run(tc.mode, func(t *testing.T) {
			frames := slices.Repeat([]string{sseChatChunk(tc.delta, "")}, 4)
			stream := runChatReplayStream(t, tc.mode, ChatCapabilities{}, append(frames, sseChatContent("answer"), sseChatChunk(`{}`, "stop"))...)
			if got := stream.itemTypes(t); !slices.Equal(got, []string{"message"}) {
				t.Fatalf("items = %v, want the answer alone", got)
			}
			if retained := stream.state.reasoningSeen.Len() + stream.state.details.size; retained > maxStreamAccumulatedBytes {
				t.Fatalf("retained %d bytes, bound %d", retained, maxStreamAccumulatedBytes)
			}
			want := 1
			if tc.mode == "off" {
				want = 0
			}
			if got := countReportFeature(stream.state.report, FeatureAuthenticatedThinking); got != want {
				t.Fatalf("record losses = %d, want %d: %+v", got, want, stream.state.report.Losses)
			}
		})
	}
}

// TestChatStreamThinkProbeSurvivesReasoningOverflow proves content the think
// probe holds is released, not dropped, once the reasoning it was compared with
// outgrows its bound.
func TestChatStreamThinkProbeSurvivesReasoningOverflow(t *testing.T) {
	stream := runChatReplayStream(t, "off", ChatCapabilities{},
		sseChatChunk(`{"reasoning_content":"why"}`, ""),
		sseChatContent("<"),
		sseChatChunk(`{"reasoning_content":"`+strings.Repeat("x", maxStreamAccumulatedBytes)+`"}`, ""),
		sseChatContent("b>"),
		sseChatChunk(`{}`, "stop"),
	)
	items, _ := stream.items(t, "response.output_item.done")
	if len(items) != 1 || !strings.Contains(string(items[0]), quotedJSON("<b>")) {
		t.Fatalf("items = %s, want the whole text", items)
	}
}

// TestChatReplayCarrierIsLast proves a carrier takes the last output index even
// when the finish itself releases held content, so stream order and the terminal
// envelope agree.
func TestChatReplayCarrierIsLast(t *testing.T) {
	for name, tc := range map[string]struct {
		frames []string
		want   []string
	}{
		"undecided think probe": {
			[]string{sseChatContent("<")}, []string{"message", "reasoning"},
		},
		"content held behind a call": {
			[]string{sseChatChunk(`{"tool_calls":[`+sseChatCall("0", "call_1", "f", "", "")+`]}`, ""), sseChatContent("held")},
			[]string{"function_call", "message", "reasoning"},
		},
	} {
		t.Run(name, func(t *testing.T) {
			frames := append([]string{sseChatChunk(`{"reasoning_content":"why"}`, "")}, tc.frames...)
			stream := runChatReplayStream(t, "reasoning_content", ChatCapabilities{}, append(frames, sseChatChunk(`{}`, "stop"))...)
			if got := stream.itemTypes(t); !slices.Equal(got, tc.want) {
				t.Fatalf("items = %v, want %v", got, tc.want)
			}
			if _, indexes := stream.items(t, "response.output_item.added"); !slices.Equal(indexes, []int64{0, 1, 2}[:len(tc.want)]) {
				t.Fatalf("added indexes = %v, want them ascending", indexes)
			}
		})
	}
}

// TestChatStreamThinkProbeKeepsOrder proves content the think probe still holds
// is emitted before an item that arrived after it, and never inside a reasoning
// item that resumed meanwhile.
func TestChatStreamThinkProbeKeepsOrder(t *testing.T) {
	call := sseChatChunk(`{"tool_calls":[`+sseChatCall("0", "call_1", "f", "{}", "")+`]}`, "")
	for name, tc := range map[string]struct {
		frames []string
		want   []string
	}{
		"tool call":         {[]string{call}, []string{"reasoning", "message", "function_call"}},
		"resumed reasoning": {[]string{sseChatChunk(`{"reasoning_content":"more"}`, "")}, []string{"reasoning", "reasoning", "message"}},
	} {
		t.Run(name, func(t *testing.T) {
			frames := append([]string{sseChatChunk(`{"reasoning_content":"why"}`, ""), sseChatContent("<")}, tc.frames...)
			stream := runChatReplayStream(t, "off", ChatCapabilities{ProviderReasoningThinking: true}, append(frames, sseChatChunk(`{}`, "stop"))...)
			if got := stream.itemTypes(t); !slices.Equal(got, tc.want) {
				t.Fatalf("items = %v, want %v", got, tc.want)
			}
		})
	}

	stream := runChatReplayStream(t, "off", ChatCapabilities{},
		sseChatChunk(`{"reasoning_content":"why"}`, ""), sseChatContent("<"), sseChatChunk(`{"refusal":"no"}`, "stop"))
	items, _ := stream.items(t, "response.output_item.done")
	if len(items) != 1 || strings.Index(string(items[0]), "output_text") > strings.Index(string(items[0]), `"refusal"`) {
		t.Fatalf("items = %s, want the text before the refusal", items)
	}
}

// TestChatEmptyReasoningDetailsSealNothing proves a details member without an
// entry is absent: no carrier reaches the client and nothing is replayed.
func TestChatEmptyReasoningDetailsSealNothing(t *testing.T) {
	for _, details := range []string{`null`, `[]`, `[ ]`} {
		body := `{"choices":[{"message":{"role":"assistant","content":"a","reasoning_details":` + details + `}}]}`
		facts, err := chatReplayFacts([]byte(body))
		if err != nil {
			t.Fatal(err)
		}
		ctx := &ExchangeContext{
			IDs: NewExchangeIDs(), LossPolicy: StrictLossPolicy(), ReasoningCodec: mustEphemeralCodec(t), ChatReasoningReplay: "reasoning_details",
		}
		var response CanonicalResponse
		var report ConversionReport
		if err := sealChatReasoning(&response, facts, ctx, &report); err != nil {
			t.Fatal(err)
		}
		if len(response.Items) != 0 {
			t.Fatalf("%s sealed %d items", details, len(response.Items))
		}
	}
}

// TestChatStreamCallSignatureWithoutID proves a signature on a fragment that
// does not repeat the call id belongs to the call the fragment was attributed to,
// open or already closed, and that one naming no call is a loss.
func TestChatStreamCallSignatureWithoutID(t *testing.T) {
	open := sseChatChunk(`{"tool_calls":[`+sseChatCall("0", "call_1", "f", "{}", "")+`]}`, "")
	for name, tc := range map[string]struct {
		frames []string
		sealed bool
	}{
		"no id":    {[]string{sseChatChunk(`{"tool_calls":[{"index":0,"function":{"arguments":""}`+chatCallSignature+`}]}`, "")}, true},
		"empty id": {[]string{sseChatChunk(`{"tool_calls":[{"index":0,"id":"","function":{"arguments":""}`+chatCallSignature+`}]}`, "")}, true},
		"closed call": {[]string{
			sseChatContent("after"), sseChatChunk(`{"tool_calls":[{"index":0,"function":{"arguments":""}`+chatCallSignature+`}]}`, ""),
		}, true},
		"no call": {[]string{
			sseChatContent("after"), sseChatChunk(`{"tool_calls":[{"function":{"arguments":""}`+chatCallSignature+`}]}`, ""),
		}, false},
	} {
		t.Run(name, func(t *testing.T) {
			stream := runChatReplayStream(t, "google_extra_content", ChatCapabilities{},
				append(append([]string{open}, tc.frames...), sseChatChunk(`{}`, "tool_calls"))...)
			records := stream.records(t)
			lost := countReportFeature(stream.state.report, FeatureAuthenticatedThinking)
			if !tc.sealed {
				if len(records) != 0 || lost != 1 {
					t.Fatalf("records = %v, losses = %d; want one loss", records, lost)
				}
				return
			}
			if len(records) != 1 || !strings.Contains(records[0], `"call_id":"call_1"`) || !strings.Contains(records[0], `"call-sig"`) || lost != 0 {
				t.Fatalf("records = %v, losses = %d; want the signature on call_1", records, lost)
			}
		})
	}
}

// TestChatStreamLateReplayDataIsLost proves replay data on a repeated terminal
// chunk is a recorded loss, while an exact redelivery is not.
func TestChatStreamLateReplayDataIsLost(t *testing.T) {
	signature := func(value string) string {
		return `{"extra_content":{"google":{"thought_signature":"` + value + `"}}}`
	}
	details := func(text string) string {
		return `{"reasoning_details":[{"type":"reasoning.text","index":0,"text":"` + text + `"}]}`
	}
	for name, tc := range map[string]struct {
		mode, final string
		repeats     []string
		want        int
	}{
		"new signature":         {"google_extra_content", signature("a"), []string{signature("b"), signature("c")}, 1},
		"redelivered signature": {"google_extra_content", signature("a"), []string{signature("a")}, 0},
		"new details":           {"reasoning_details", details("a"), []string{details("b")}, 1},
		"redelivered details":   {"reasoning_details", details("a"), []string{details("a")}, 0},
		"empty details":         {"reasoning_details", details("a"), []string{`{"reasoning_details":[]}`}, 0},
		"another mode":          {"reasoning_content", `{"content":"x"}`, []string{signature("b"), details("b")}, 0},
	} {
		t.Run(name, func(t *testing.T) {
			frames := []string{sseChatChunk(tc.final, "stop")}
			for _, repeat := range tc.repeats {
				frames = append(frames, sseChatChunk(repeat, "stop"))
			}
			stream := runChatReplayStream(t, tc.mode, ChatCapabilities{}, frames...)
			if got := countReportFeature(stream.state.report, FeatureAuthenticatedThinking); got != tc.want {
				t.Fatalf("losses = %d, want %d: %+v", got, tc.want, stream.state.report.Losses)
			}
		})
	}
}
