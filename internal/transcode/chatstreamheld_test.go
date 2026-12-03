package transcode

import (
	"encoding/json"
	"fmt"
	"strings"
	"testing"
)

func sseChatChunk(delta, finish string) string {
	reason := "null"
	if finish != "" {
		reason = `"` + finish + `"`
	}
	return `data: {"id":"c","object":"chat.completion.chunk","created":1,"model":"m","choices":[{"index":0,"delta":` +
		delta + `,"finish_reason":` + reason + `}]}` + "\n\n"
}

const sseChatDone = "data: [DONE]\n\n"

func sseChatContent(text string) string { return sseChatChunk(`{"content":`+quotedJSON(text)+`}`, "") }

func sseChatToolStart(index int, id, name string) string {
	return sseChatChunk(fmt.Sprintf(`{"tool_calls":[{"index":%d,"id":%q,"type":"function","function":{"name":%q,"arguments":""}}]}`, index, id, name), "")
}

func sseChatToolArgs(index int, args string) string {
	return sseChatChunk(fmt.Sprintf(`{"tool_calls":[{"index":%d,"function":{"arguments":%s}}]}`, index, quotedJSON(args)), "")
}

func quotedJSON(s string) string {
	data, err := json.Marshal(s)
	if err != nil {
		panic(err)
	}
	return string(data)
}

// messagesClient accumulates an Anthropic stream the way a client does: blocks
// are strictly sequential and a tool runs with the input its block closed with.
type messagesClient struct {
	text     string
	tools    map[string]string // name -> input
	stop     string
	finished bool
	failed   string
}

func accumulateMessages(t *testing.T, out string) messagesClient {
	t.Helper()
	c := messagesClient{tools: map[string]string{}}
	open, name, input := -1, "", ""
	for line := range strings.Lines(out) {
		data, ok := strings.CutPrefix(strings.TrimSpace(line), "data: ")
		if !ok {
			continue
		}
		var e struct {
			Type         string
			Index        int
			ContentBlock struct{ Type, Name string } `json:"content_block"`
			Delta        struct {
				Text        string
				PartialJSON string `json:"partial_json"`
				StopReason  string `json:"stop_reason"`
			}
			Error struct{ Message string }
		}
		if err := json.Unmarshal([]byte(data), &e); err != nil {
			t.Fatalf("%s: %v", data, err)
		}
		switch e.Type {
		case "content_block_start":
			if open >= 0 {
				t.Fatalf("block %d opened inside block %d:\n%s", e.Index, open, out)
			}
			open, name, input = e.Index, e.ContentBlock.Name, ""
		case "content_block_delta":
			if open != e.Index {
				t.Fatalf("delta for block %d while %d is open:\n%s", e.Index, open, out)
			}
			c.text += e.Delta.Text
			input += e.Delta.PartialJSON
		case "content_block_stop":
			if name != "" {
				c.tools[name] = input
			}
			open = -1
		case "message_delta":
			c.stop = e.Delta.StopReason
		case "message_stop":
			c.finished = true
		case "error":
			c.failed = e.Error.Message
		}
	}
	return c
}

// A provider interleaved reasoning, text and a call's fragments. The call was
// closed with "{}" when text resumed, so the client ran it without arguments.
func TestChatToolCallKeepsItsArgumentsWhenTextInterrupts(t *testing.T) {
	rec := streamChatUpstream(t, ChatCapabilities{ProviderReasoningThinking: true},
		sseChatChunk(`{"role":"assistant","reasoning_content":"Let me read the central helper"}`, "")+
			sseChatContent("Big")+
			sseChatChunk(`{"reasoning_content":" first."}`, "")+
			sseChatContent(" cleanup, 40 f")+
			sseChatToolStart(0, "call_1", "Read")+
			sseChatContent("iles.")+
			sseChatToolArgs(0, `{"file_`)+
			sseChatChunk(`{"reasoning_content":"aside"}`, "")+
			sseChatToolArgs(0, `path":"/x"}`)+
			sseChatChunk(`{}`, "tool_calls")+sseChatDone)
	got := accumulateMessages(t, rec.Body.String())
	if got.failed != "" || !got.finished || got.stop != "tool_use" {
		t.Fatalf("stream did not succeed: %+v\n%s", got, rec.Body.String())
	}
	if got.tools["Read"] != `{"file_path":"/x"}` {
		t.Fatalf("Read ran with %q\n%s", got.tools["Read"], rec.Body.String())
	}
	if got.text != "Big cleanup, 40 files." {
		t.Fatalf("text = %q", got.text)
	}
	if !strings.Contains(rec.Body.String(), "aside") {
		t.Fatal("reasoning held behind the call was lost")
	}
}

// Every way two text fragments can fall among a call's fragments gives the
// client the same text and the same arguments.
func TestChatToolCallInterleavingsAreEquivalent(t *testing.T) {
	text := []string{sseChatContent("one "), sseChatContent("two")}
	call := []string{
		sseChatToolStart(0, "call_1", "f"),
		sseChatToolArgs(0, `{"a"`),
		sseChatToolArgs(0, `:{"b":"}"}`),
		sseChatToolArgs(0, `}`),
	}
	var merge func(prefix string, a, b []string)
	merge = func(prefix string, a, b []string) {
		if len(a) == 0 || len(b) == 0 {
			rec := streamChatUpstream(t, ChatCapabilities{},
				prefix+strings.Join(a, "")+strings.Join(b, "")+sseChatChunk(`{}`, "tool_calls")+sseChatDone)
			got := accumulateMessages(t, rec.Body.String())
			if !got.finished || got.text != "one two" || got.tools["f"] != `{"a":{"b":"}"}}` {
				t.Fatalf("%+v from\n%s", got, prefix)
			}
			return
		}
		merge(prefix+a[0], a[1:], b)
		merge(prefix+b[0], a, b[1:])
	}
	merge("", text, call)
}

func TestChatParallelCallsSurviveInterruption(t *testing.T) {
	rec := streamChatUpstream(t, ChatCapabilities{},
		sseChatToolStart(0, "call_1", "f")+
			sseChatToolArgs(0, `{"x":`)+
			sseChatToolStart(1, "call_2", "g")+
			sseChatContent("note")+
			sseChatToolArgs(1, `{"y":2}`)+
			sseChatToolArgs(0, `1}`)+
			sseChatChunk(`{}`, "tool_calls")+sseChatDone)
	got := accumulateMessages(t, rec.Body.String())
	if !got.finished || got.text != "note" || got.tools["f"] != `{"x":1}` || got.tools["g"] != `{"y":2}` {
		t.Fatalf("%+v\n%s", got, rec.Body.String())
	}
}

func TestChatCallWithoutArgumentsEndsAtFinish(t *testing.T) {
	rec := streamChatUpstream(t, ChatCapabilities{},
		sseChatToolStart(0, "call_1", "f")+sseChatContent("after")+sseChatChunk(`{}`, "tool_calls")+sseChatDone)
	got := accumulateMessages(t, rec.Body.String())
	if !got.finished || got.text != "after" || got.tools["f"] != `{}` {
		t.Fatalf("%+v\n%s", got, rec.Body.String())
	}
}

func TestChatHeldContentNeverMakesATruncatedStreamSucceed(t *testing.T) {
	rec := streamChatUpstream(t, ChatCapabilities{},
		sseChatToolStart(0, "call_1", "f")+sseChatToolArgs(0, `{"x":`)+sseChatContent("held"))
	got := accumulateMessages(t, rec.Body.String())
	if got.finished || got.failed == "" || len(got.tools) != 0 {
		t.Fatalf("%+v\n%s", got, rec.Body.String())
	}
}

func TestChatEmptyContinuationOfASealedCallIsIgnored(t *testing.T) {
	rec := streamChatUpstream(t, ChatCapabilities{},
		sseChatToolStart(0, "call_1", "f")+sseChatToolArgs(0, `{}`)+sseChatContent("x")+sseChatToolArgs(0, "")+
			sseChatChunk(`{}`, "tool_calls")+sseChatDone)
	if got := accumulateMessages(t, rec.Body.String()); !got.finished || got.tools["f"] != "{}" {
		t.Fatalf("%+v\n%s", got, rec.Body.String())
	}
	rec = streamChatUpstream(t, ChatCapabilities{},
		sseChatToolStart(0, "call_1", "f")+sseChatToolArgs(0, `{}`)+sseChatContent("x")+sseChatToolArgs(0, "more")+
			sseChatChunk(`{}`, "tool_calls")+sseChatDone)
	if got := accumulateMessages(t, rec.Body.String()); got.finished || !strings.Contains(got.failed, "sealed call") {
		t.Fatalf("%+v\n%s", got, rec.Body.String())
	}
}

func TestChatToolFragmentsWithoutIndex(t *testing.T) {
	frag := func(fields string) string { return sseChatChunk(`{"tool_calls":[{`+fields+`}]}`, "") }
	for name, tc := range map[string]struct {
		frames string
		want   map[string]string
		failed string
	}{
		"one call": {
			frames: frag(`"id":"a","type":"function","function":{"name":"f","arguments":""}`) +
				frag(`"function":{"arguments":"{\"x\":"}`) + frag(`"function":{"arguments":"1}"}`),
			want: map[string]string{"f": `{"x":1}`},
		},
		"two calls by id": {
			frames: frag(`"id":"a","type":"function","function":{"name":"f","arguments":"{\"x\":1}"}`) +
				frag(`"id":"b","type":"function","function":{"name":"g","arguments":"{"}`) +
				frag(`"id":"b","function":{"arguments":"}"}`),
			want: map[string]string{"f": `{"x":1}`, "g": `{}`},
		},
		"ambiguous": {
			frames: frag(`"id":"a","type":"function","function":{"name":"f","arguments":"{"}`) +
				frag(`"id":"b","type":"function","function":{"name":"g","arguments":"{"}`) +
				frag(`"function":{"arguments":"}"}`),
			failed: "ambiguous",
		},
	} {
		t.Run(name, func(t *testing.T) {
			rec := streamChatUpstream(t, ChatCapabilities{}, tc.frames+sseChatChunk(`{}`, "tool_calls")+sseChatDone)
			got := accumulateMessages(t, rec.Body.String())
			if tc.failed != "" {
				if got.finished || !strings.Contains(got.failed, tc.failed) {
					t.Fatalf("%+v\n%s", got, rec.Body.String())
				}
				return
			}
			if !got.finished || fmt.Sprint(got.tools) != fmt.Sprint(tc.want) {
				t.Fatalf("%+v\n%s", got, rec.Body.String())
			}
		})
	}
}

func TestChatStreamDefectNotesAreRecordedOnce(t *testing.T) {
	state := newChatResponsesStreamState(testStreamContext(), StrictLossPolicy(), ChatCapabilities{}, "resp_1", "m", 1, nil)
	stream := strings.ReplaceAll(
		sseChatChunk(`{"tool_calls":[{"id":"a","type":"function","function":{"name":"f","arguments":"{"}}]}`, "")+
			sseChatContent("x")+sseChatContent("y")+
			sseChatChunk(`{"tool_calls":[{"function":{"arguments":"}"}}]}`, ""),
		`"object":"chat.completion.chunk",`, "")
	for frame := range strings.SplitSeq(strings.TrimSpace(stream), "\n\n") {
		chunk, err := chatStreamChunkFromSSE(SSEEvent{Data: []byte(strings.TrimPrefix(frame, "data: "))})
		if err != nil {
			t.Fatal(err)
		}
		if _, err := state.Convert(chunk); err != nil {
			t.Fatal(err)
		}
	}
	counts := map[Feature]int{}
	for _, entry := range state.report.Losses {
		counts[entry.Feature]++
	}
	for _, feature := range []Feature{FeatureChatContentDuringToolCall, FeatureChatStreamToolIndex, FeatureChatStreamObject} {
		if counts[feature] != 1 {
			t.Errorf("%s recorded %d times", feature, counts[feature])
		}
	}
}

func TestChatHeldContentIsBounded(t *testing.T) {
	state := newChatResponsesStreamState(testStreamContext(), StrictLossPolicy(), ChatCapabilities{}, "resp_1", "m", 1, nil)
	text := strings.Repeat("x", maxStreamAccumulatedBytes/2+1)
	id, name := "a", "f"
	index := 0
	if _, err := state.convertDelta(&ChatStreamDelta{ToolCalls: []ChatToolCallDelta{{
		Index: &index, ID: &id, Function: ChatToolCallFunction{Name: &name, Arguments: "{"},
	}}}); err != nil {
		t.Fatal(err)
	}
	if _, err := state.convertDelta(&ChatStreamDelta{Content: &text}); err != nil {
		t.Fatal(err)
	}
	if _, err := state.convertDelta(&ChatStreamDelta{Content: &text}); err == nil {
		t.Fatal("unbounded content was held")
	}
}

func TestChatPhase2MissingObjectIsNoted(t *testing.T) {
	state := newChatResponsesStreamState(testStreamContext(), StrictLossPolicy(), ChatCapabilities{}, "resp_1", "m", 1, nil)
	first, err := chatStreamChunkFromSSE(SSEEvent{Data: []byte(`{"id":"c1","object":"chat.completion.chunk","created":1,"model":"m","choices":[{"index":0,"delta":{"content":"hi"},"finish_reason":"stop"}]}`)})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := state.Convert(first); err != nil {
		t.Fatal(err)
	}
	tail, err := chatStreamChunkFromSSE(SSEEvent{Data: []byte(`{"id":"c1","created":1,"model":"m","choices":[],"usage":{"prompt_tokens":2,"completion_tokens":1,"total_tokens":3,"prompt_tokens_details":{"cached_tokens":0},"completion_tokens_details":{"reasoning_tokens":0}}}`)})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := state.Convert(tail); err != nil {
		t.Fatal(err)
	}
	if !reportHasFeature(state.report, FeatureChatStreamObject) {
		t.Fatalf("expected %s note on phase-2 usage tail, got %v", FeatureChatStreamObject, state.report.Losses)
	}
}

func TestChatIndexlessEmptyTrailingContinuationIsIgnored(t *testing.T) {
	stream := sseChatChunk(`{"tool_calls":[{"id":"c1","type":"function","function":{"name":"f","arguments":"{\"a\":1}"}}]}`, "") +
		sseChatContent("after") +
		sseChatChunk(`{"tool_calls":[{"function":{"arguments":""}}]}`, "") +
		sseChatChunk(`{}`, "tool_calls") +
		sseChatDone
	rec := streamChatUpstream(t, ChatCapabilities{}, stream)
	got := accumulateMessages(t, rec.Body.String())
	if !got.finished || len(got.tools) != 1 || got.tools["f"] != `{"a":1}` {
		t.Fatalf("unexpected result: %+v\n%s", got, rec.Body.String())
	}
}

func TestChatToolCallLearnsItsIndexFromAnIDFragment(t *testing.T) {
	stream := sseChatChunk(`{"tool_calls":[{"id":"a","type":"function","function":{"name":"f","arguments":"{\"x\":"}}]}`, "") +
		sseChatChunk(`{"tool_calls":[{"index":0,"id":"a","function":{"arguments":"1"}}]}`, "") +
		sseChatToolArgs(0, `}`) + sseChatContent("after") + sseChatToolArgs(0, "") +
		sseChatChunk(`{}`, "tool_calls") + sseChatDone
	rec := streamChatUpstream(t, ChatCapabilities{}, stream)
	got := accumulateMessages(t, rec.Body.String())
	if !got.finished || got.failed != "" || len(got.tools) != 1 || got.tools["f"] != `{"x":1}` || got.text != "after" {
		t.Fatalf("late-index call did not complete exactly once: %+v\n%s", got, rec.Body.String())
	}
}

func TestChatIndexlessContinuationUsesTheOpenCall(t *testing.T) {
	for _, id := range []string{"", `"id":"",`} {
		t.Run(id, func(t *testing.T) {
			stream := sseChatChunk(`{"tool_calls":[{"id":"a","type":"function","function":{"name":"f","arguments":"{}"}}]}`, "") +
				sseChatContent("between") + sseChatToolStart(0, "b", "g") + sseChatToolArgs(0, `{"x":`) +
				sseChatChunk(`{"tool_calls":[{`+id+`"function":{"arguments":"1}"}}]}`, "") +
				sseChatChunk(`{}`, "tool_calls") + sseChatDone
			rec := streamChatUpstream(t, ChatCapabilities{}, stream)
			got := accumulateMessages(t, rec.Body.String())
			if !got.finished || got.failed != "" || len(got.tools) != 2 || got.tools["f"] != `{}` || got.tools["g"] != `{"x":1}` {
				t.Fatalf("indexless continuation did not reach the only open call: %+v\n%s", got, rec.Body.String())
			}
		})
	}
}

func TestChatToolCallCannotAdoptAnotherCallsIndex(t *testing.T) {
	stream := sseChatToolStart(0, "a", "f") +
		sseChatChunk(`{"tool_calls":[{"id":"b","function":{"name":"g","arguments":"{"}}]}`, "") +
		sseChatChunk(`{"tool_calls":[{"index":0,"id":"b","function":{"arguments":"}"}}]}`, "") +
		sseChatChunk(`{}`, "tool_calls") + sseChatDone
	rec := streamChatUpstream(t, ChatCapabilities{}, stream)
	got := accumulateMessages(t, rec.Body.String())
	if got.finished || !strings.Contains(got.failed, "resolves to call") {
		t.Fatalf("colliding index was accepted: %+v\n%s", got, rec.Body.String())
	}
}

func TestChatToolCallIndexDoesNotChangeAfterItIsKnown(t *testing.T) {
	stream := sseChatToolStart(0, "a", "f") +
		sseChatChunk(`{"tool_calls":[{"index":1,"id":"a","function":{"arguments":"{}"}}]}`, "") +
		sseChatChunk(`{}`, "tool_calls") + sseChatDone
	rec := streamChatUpstream(t, ChatCapabilities{}, stream)
	got := accumulateMessages(t, rec.Body.String())
	if got.finished || !strings.Contains(got.failed, "changed index") {
		t.Fatalf("changing index was accepted: %+v\n%s", got, rec.Body.String())
	}
}

func TestChatToolArgumentsCompleteOnlyAtAValidObject(t *testing.T) {
	for _, arguments := range []string{
		`{}`, " \n\t {\"a\":[1,{\"b\":true}]} \r\n",
		`{"text":"quote: \" slash: \\ braces: {}[]","nested":{"n":null}}`,
		`{"unicode":"\u005c\u0022","n":-12.3e+4}`, `{"utf8":"日本語"}`,
		`{"unfinished":"text`, `{"bad":]}`, `{"a"}`, `{"x":1,}`, `{} trailing`,
		`[{}]`, `"{}"`, `null`, `{} {}`, "\v{}", "{\"x\":\"\xff\"}",
	} {
		t.Run(arguments, func(t *testing.T) {
			var scan toolArgumentScan
			for end := 0; end <= len(arguments); end++ {
				prefix := arguments[:end]
				want := strings.HasPrefix(strings.TrimSpace(prefix), "{") && json.Valid([]byte(prefix))
				if got := scan.complete(prefix); got != want {
					t.Fatalf("prefix %q complete = %t, want %t", prefix, got, want)
				}
				if got := scan.complete(prefix); got != want {
					t.Fatalf("unchanged prefix %q complete = %t, want %t", prefix, got, want)
				}
			}
		})
	}
}

func BenchmarkChatHeldToolArguments(b *testing.B) {
	for _, n := range []int{500, 1000, 2000} {
		b.Run(fmt.Sprint(n), func(b *testing.B) {
			fragment := strings.Repeat("x", 16)
			b.ReportAllocs()
			for range b.N {
				s := newChatResponsesStreamState(testStreamContext(), StrictLossPolicy(), ChatCapabilities{}, "resp_1", "m", 1, nil)
				if _, err := s.convertDelta(&ChatStreamDelta{ToolCalls: []ChatToolCallDelta{{Index: new(0), ID: new("a"), Function: ChatToolCallFunction{Name: new("f"), Arguments: `{"payload":"`}}}}); err != nil {
					b.Fatal(err)
				}
				if _, err := s.convertDelta(&ChatStreamDelta{Content: new("held")}); err != nil {
					b.Fatal(err)
				}
				for range n {
					if _, err := s.convertDelta(&ChatStreamDelta{ToolCalls: []ChatToolCallDelta{{Index: new(0), Function: ChatToolCallFunction{Arguments: fragment}}}}); err != nil {
						b.Fatal(err)
					}
				}
				if _, err := s.convertDelta(&ChatStreamDelta{ToolCalls: []ChatToolCallDelta{{Index: new(0), Function: ChatToolCallFunction{Arguments: `"}`}}}}); err != nil {
					b.Fatal(err)
				}
			}
		})
	}
}

func TestChatEmptySealedCallContinuationResolvesByID(t *testing.T) {
	for _, index := range []string{"", `"index":0,`} {
		t.Run(index, func(t *testing.T) {
			stream := sseChatToolStart(0, "a", "f") + sseChatToolArgs(0, `{}`) + sseChatContent("after") +
				sseChatChunk(`{"tool_calls":[{`+index+`"id":"a","function":{"arguments":" "}}]}`, "") +
				sseChatChunk(`{}`, "tool_calls") + sseChatDone
			rec := streamChatUpstream(t, ChatCapabilities{}, stream)
			got := accumulateMessages(t, rec.Body.String())
			if !got.finished || got.failed != "" || len(got.tools) != 1 || got.tools["f"] != `{}` {
				t.Fatalf("inert ID-addressed continuation changed the call: %+v\n%s", got, rec.Body.String())
			}
		})
	}
}

func TestChatRekeyedCallDoesNotAliasLaterIndexlessCalls(t *testing.T) {
	stream := sseChatChunk(`{"tool_calls":[{"id":"a","function":{"name":"f","arguments":"{\"x\":"}}]}`, "") +
		sseChatChunk(`{"tool_calls":[{"index":0,"id":"a","function":{"arguments":"1"}}]}`, "") +
		sseChatChunk(`{"tool_calls":[{"id":"b","function":{"name":"g","arguments":"{\"y\":"}}]}`, "") +
		sseChatChunk(`{"tool_calls":[{"id":"b","function":{"arguments":"2}"}}]}`, "") +
		sseChatToolArgs(0, `}`) + sseChatContent("between") +
		sseChatChunk(`{"tool_calls":[{"id":"c","function":{"name":"h","arguments":"{}"}}]}`, "") +
		sseChatContent("after") + sseChatChunk(`{}`, "tool_calls") + sseChatDone
	rec := streamChatUpstream(t, ChatCapabilities{}, stream)
	got := accumulateMessages(t, rec.Body.String())
	if !got.finished || got.failed != "" || len(got.tools) != 3 || got.tools["f"] != `{"x":1}` || got.tools["g"] != `{"y":2}` || got.tools["h"] != `{}` {
		t.Fatalf("an old index alias selected a later call: %+v\n%s", got, rec.Body.String())
	}
}
