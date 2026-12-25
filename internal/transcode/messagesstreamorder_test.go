package transcode

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"reflect"
	"strings"
	"testing"
)

func TestMessagesStreamInterleavedCallsKeepOutputAndContinuityOrder(t *testing.T) {
	for _, reason := range []string{"tool_use", "max_tokens", "refusal"} {
		t.Run(reason, func(t *testing.T) {
			stream := anthropicStartSSE +
				"event: content_block_start\ndata: {\"type\":\"content_block_start\",\"index\":0,\"content_block\":{\"type\":\"tool_use\",\"id\":\"first\",\"name\":\"lookup\",\"input\":{}}}\n\n" +
				"event: content_block_start\ndata: {\"type\":\"content_block_start\",\"index\":1,\"content_block\":{\"type\":\"tool_use\",\"id\":\"second\",\"name\":\"lookup\",\"input\":{}}}\n\n" +
				"event: content_block_stop\ndata: {\"type\":\"content_block_stop\",\"index\":1}\n\n" +
				"event: content_block_stop\ndata: {\"type\":\"content_block_stop\",\"index\":0}\n\n" +
				anthropicStopSSE(reason)
			store := NewContinuityStore(ContinuityConfig{})
			mapping := Mapping{
				ClientProtocol: ClientResponses, UpstreamProtocol: UpstreamMessages,
				ClientRoute: RouteKey{Method: http.MethodPost, Path: "/v1/responses"}, UpstreamPath: "/v1/messages",
				ModelMap: ModelMap{AllowIdentity: true}, Auth: AuthPolicy{Mode: AuthNone}, LossPolicy: permissiveLossPolicy(),
			}
			h := NewTranscodeHandler(HandlerConfig{
				Mapping: mapping, Upstream: mustParseURL(t, "https://upstream.example"),
				Continuity: store, ContinuityKey: "route",
			}, func(*http.Request) (*http.Response, error) {
				return &http.Response{
					StatusCode: http.StatusOK, Header: http.Header{"Content-Type": {"text/event-stream"}},
					Body: io.NopCloser(strings.NewReader(stream)),
				}, nil
			}, nil)
			r := httptest.NewRequest(http.MethodPost, "/v1/responses", strings.NewReader(`{"model":"claude-x","input":"hello","max_output_tokens":16,"stream":true}`))
			r.Header.Set("Content-Type", "application/json")
			ctx, sink := WithOutcomeSink(r.Context())
			w := httptest.NewRecorder()
			h.ServeHTTP(w, r.WithContext(ctx))
			outcome, ok := sink.Load()
			if w.Code != http.StatusOK || !ok || outcome.UpstreamFailure || outcome.LocalFailure || !outcome.DownstreamComplete {
				t.Fatalf("unexpected handler outcome: status=%d outcome=%+v\n%s", w.Code, outcome, w.Body.String())
			}
			frames, err := readAllEvents(t, w.Body.String())
			if err != nil {
				t.Fatal(err)
			}
			var envelope *ResponseEnvelope
			for _, frame := range frames {
				event, err := decodeResponsesSSEEvent(frame.Data)
				if err != nil {
					t.Fatal(err)
				}
				switch value := event.(type) {
				case ResponseCompletedEvent:
					if envelope != nil || reason != "tool_use" {
						t.Fatalf("unexpected completed terminal: %+v", value)
					}
					envelope = &value.Response
				case ResponseIncompleteEvent:
					if envelope != nil || reason == "tool_use" {
						t.Fatalf("unexpected incomplete terminal: %+v", value)
					}
					envelope = &value.Response
				case ResponseErrorEvent:
					t.Fatalf("accepted interleaved calls failed: %+v", value)
				}
			}
			if envelope == nil || len(envelope.Output) != 2 {
				t.Fatalf("missing final calls: %+v\n%s", envelope, w.Body.String())
			}
			for index, want := range []string{"first", "second"} {
				call, ok := envelope.Output[index].(*ResponsesFunctionCallOutputItem)
				if !ok || call.CallID != want {
					t.Errorf("final output[%d]=%+v, want call %q", index, envelope.Output[index], want)
				}
			}
			turns, _, ok, _ := store.Resolve(context.Background(), nil, h.continuityMappingKey("", h.accountDomain, nil), envelope.ID)
			if !ok {
				t.Fatal("successful response was not retained for continuity")
			}
			var calls []string
			for _, turn := range turns {
				for _, part := range turn.Parts {
					if call, ok := part.(CanonicalFunctionCall); ok {
						calls = append(calls, call.CallID)
					}
				}
			}
			if !reflect.DeepEqual(calls, []string{"first", "second"}) {
				t.Errorf("continuity calls=%v, want [first second]", calls)
			}
		})
	}
}

func TestMessagesStreamFinalItemsKeepAnnouncedPositions(t *testing.T) {
	for _, seals := range []bool{false, true} {
		t.Run(fmt.Sprintf("envelopes=%t", seals), func(t *testing.T) {
			state := newAnthropicUpstreamResponsesStreamState("resp_1", "claude-x", allLossesPolicy())
			state.ctx = testStreamContext()
			state.ctx.Capabilities.ProviderReasoningThinking = true
			if seals {
				state.ctx.ReasoningCodec = testReasoningCodec(t, "key")
			}
			converter := newMessagesToResponsesConverter(state)
			frames := []SSEEvent{
				ignoredAnthropicStart(),
				ignoredAnthropicBlockStart(0, `{"type":"text","text":"first"}`),
				ignoredAnthropicBlockStart(1, `{"type":"server_tool_use","id":"server","name":"web_search","input":{}}`),
				ignoredAnthropicBlockStart(2, `{"type":"tool_use","id":"call","name":"lookup","input":{}}`),
				ignoredAnthropicBlockStart(3, `{"type":"thinking","thinking":"reason","signature":"sig"}`),
				ignoredAnthropicBlockStart(4, `{"type":"text","text":"last"}`),
				ignoredAnthropicBlockStart(5, `{"type":"redacted_thinking","data":"opaque"}`),
				ignoredAnthropicBlockStart(6, anthropicListingBlockJSON),
				ignoredAnthropicBlockDelta(2, `{"type":"input_json_delta","partial_json":"{\"x\":1}"}`),
			}
			for index := 6; index >= 0; index-- {
				frames = append(frames, ignoredAnthropicBlockStop(index))
			}
			frames = append(frames, ignoredAnthropicTerminal()...)
			var announced []string
			closed := make(map[int64]ResponsesOutputItem)
			var terminal *ResponseEnvelope
			for _, frame := range frames {
				batch, err := converter.Convert(frame)
				if err != nil {
					t.Fatalf("convert %s: %v", frame.Data, err)
				}
				for _, emitted := range batch.Events {
					event, err := decodeResponsesSSEEvent(emitted.Data)
					if err != nil {
						t.Fatal(err)
					}
					switch value := event.(type) {
					case ResponseOutputItemAddedEvent:
						id := responsesOutputItemID(value.Item)
						if value.OutputIndex != int64(len(announced)) {
							t.Fatalf("announcement index=%d, want %d", value.OutputIndex, len(announced))
						}
						announced = append(announced, id)
					case ResponseOutputItemDoneEvent:
						closed[value.OutputIndex] = value.Item
					case ResponseCompletedEvent:
						if terminal != nil {
							t.Fatal("repeated terminal")
						}
						terminal = &value.Response
					}
				}
			}
			wantCount := 4 // two text items, one call, one shown summary
			if seals {
				wantCount += 2 // redacted and visible thinking each retain an artifact
			}
			if terminal == nil || len(terminal.Output) != wantCount || len(announced) != wantCount || len(closed) != wantCount {
				t.Fatalf("output incomplete: terminal=%+v announced=%v closed=%v", terminal, announced, closed)
			}
			for index, item := range terminal.Output {
				id := responsesOutputItemID(item)
				if id != announced[index] {
					t.Errorf("final output[%d] id=%q, want announced id=%q", index, id, announced[index])
				}
				got, err := json.Marshal(item)
				if err != nil {
					t.Fatal(err)
				}
				want, err := json.Marshal(closed[int64(index)])
				if err != nil {
					t.Fatal(err)
				}
				if string(got) != string(want) {
					t.Errorf("final output[%d]=%s, want completed item %s", index, got, want)
				}
			}
		})
	}
}
