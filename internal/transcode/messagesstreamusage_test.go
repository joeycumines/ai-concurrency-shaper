package transcode

import (
	"encoding/json"
	"fmt"
	"io"
	"math"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"testing"
)

func TestMessagesStreamRetainsEachCumulativeUsageField(t *testing.T) {
	for _, tc := range []struct {
		name, start, first, last         string
		input, cached, output, reasoning int64
	}{
		{
			name:  "late input and cache survive output-only final update",
			start: `{"input_tokens":0,"output_tokens":0}`,
			first: `{"input_tokens":7,"cache_read_input_tokens":3,"cache_creation_input_tokens":4,"output_tokens":1,"output_tokens_details":{"thinking_tokens":1}}`,
			last:  `{"output_tokens":2}`,
			input: 14, cached: 3, output: 2, reasoning: 1,
		},
		{
			name:   "present zeros replace earlier counts",
			start:  `{"input_tokens":7,"cache_read_input_tokens":3,"cache_creation_input_tokens":4,"output_tokens":1,"output_tokens_details":{"thinking_tokens":1}}`,
			first:  `{"input_tokens":0,"cache_read_input_tokens":0,"cache_creation_input_tokens":0,"output_tokens":0,"output_tokens_details":{"thinking_tokens":0}}`,
			last:   `{"output_tokens":2}`,
			output: 2,
		},
		{
			name:  "null optional counts retain earlier values",
			start: `{"input_tokens":7,"cache_read_input_tokens":3,"cache_creation_input_tokens":4,"output_tokens":1,"output_tokens_details":{"thinking_tokens":1}}`,
			first: `{"input_tokens":null,"cache_read_input_tokens":null,"cache_creation_input_tokens":null,"output_tokens":1,"output_tokens_details":null}`,
			last:  `{"output_tokens":2}`,
			input: 14, cached: 3, output: 2, reasoning: 1,
		},
		{
			name:  "latest cumulative value replaces rather than maximizes",
			start: `{"input_tokens":20,"output_tokens":1}`,
			first: `{"input_tokens":5,"output_tokens":1}`,
			last:  `{"output_tokens":2}`,
			input: 5, output: 2,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			stream := messagesUsageSSE(tc.start, tc.first, tc.last)
			envelope := messagesResponsesUsageFromHandler(t, stream)
			assertMessagesResponsesUsage(t, envelope.Usage, tc.input, tc.cached, tc.output, tc.reasoning, tc.input+tc.output)
		})
	}
}

func TestMessagesUsageNormalizationMatchesBatchAndStream(t *testing.T) {
	for _, tc := range []struct {
		name, usage                             string
		input, cached, output, reasoning, total int64
		note                                    Feature
	}{
		{"negative output", `{"input_tokens":3,"output_tokens":-2}`, 3, 0, 0, 0, 3, FeatureUsageNegativeCounts},
		{"negative uncached input", `{"input_tokens":-5,"cache_read_input_tokens":3,"output_tokens":2}`, 3, 3, 2, 0, 5, FeatureUsageNegativeCounts},
		{"negative cache read", `{"input_tokens":5,"cache_read_input_tokens":-3,"output_tokens":2}`, 5, 0, 2, 0, 7, FeatureUsageNegativeCounts},
		{"negative cache creation", `{"input_tokens":5,"cache_creation_input_tokens":-3,"output_tokens":2}`, 5, 0, 2, 0, 7, FeatureUsageNegativeCounts},
		{"negative reasoning", `{"input_tokens":3,"output_tokens":2,"output_tokens_details":{"thinking_tokens":-1}}`, 3, 0, 2, 0, 5, FeatureUsageNegativeCounts},
		{"input overflow", fmt.Sprintf(`{"input_tokens":%d,"cache_read_input_tokens":3,"output_tokens":2}`, int64(math.MaxInt64)), math.MaxInt64, 3, 2, 0, math.MaxInt64, FeatureUsageTotalMismatch},
		{"total overflow", fmt.Sprintf(`{"input_tokens":%d,"output_tokens":2}`, int64(math.MaxInt64)), math.MaxInt64, 0, 2, 0, math.MaxInt64, FeatureUsageTotalMismatch},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if strconv.IntSize < 64 && strings.Contains(tc.name, "overflow") {
				t.Skip("Messages int-valued wire counts cannot represent this int64 boundary on 32-bit architectures")
			}
			body := []byte(`{"id":"m","type":"message","role":"assistant","model":"m","content":[],"stop_reason":"end_turn","usage":` + tc.usage + `}`)
			response, decodeReport, err := DecodeMessagesResponse(body, permissiveLossPolicy())
			if err != nil {
				t.Fatal(err)
			}
			ctx := testStreamContext()
			ctx.LossPolicy = permissiveLossPolicy()
			batch, report, err := RenderResponsesResponse(response, ctx)
			if err != nil {
				t.Fatal(err)
			}
			report.Losses = append(report.Losses, decodeReport.Losses...)
			var envelope ResponseEnvelope
			if err := json.Unmarshal(batch, &envelope); err != nil {
				t.Fatal(err)
			}
			assertMessagesResponsesUsage(t, envelope.Usage, tc.input, tc.cached, tc.output, tc.reasoning, tc.total)
			mustNoteDetail(t, &report, tc.note, "batch usage correction")

			state := newAnthropicUpstreamResponsesStreamState("resp_1", "m", permissiveLossPolicy())
			state.ctx = testStreamContext()
			state.echo = &ResponsesRequestEcho{}
			frames, err := readAllEvents(t, messagesUsageSSE(tc.usage, tc.usage))
			if err != nil {
				t.Fatal(err)
			}
			var streamed *ResponsesUsage
			for _, frame := range frames {
				event, err := decodeAnthropicStreamFrame(frame)
				if err != nil {
					t.Fatal(err)
				}
				out, err := state.Convert(event)
				if err != nil {
					t.Fatal(err)
				}
				for _, item := range out {
					if terminal, ok := item.(ResponseCompletedEvent); ok {
						streamed = terminal.Response.Usage
					}
				}
			}
			assertMessagesResponsesUsage(t, streamed, tc.input, tc.cached, tc.output, tc.reasoning, tc.total)
			mustNoteDetail(t, &state.report, tc.note, "stream usage correction")
		})
	}
}

func TestMessagesStreamClampsNegativeUsageBeforeSuccess(t *testing.T) {
	envelope := messagesResponsesUsageFromHandler(t, messagesUsageSSE(`{"input_tokens":3,"output_tokens":1}`, `{"output_tokens":-2}`))
	assertMessagesResponsesUsage(t, envelope.Usage, 3, 0, 0, 0, 3)
}

func messagesUsageSSE(start string, deltas ...string) string {
	stream := strings.Replace(anthropicStartSSE, `{"input_tokens":3,"output_tokens":1}`, start, 1) + anthropicTextBlockSSE
	for i, usage := range deltas {
		stop := "null"
		if i == len(deltas)-1 {
			stop = `"end_turn"`
		}
		stream += "event: message_delta\n" + `data: {"type":"message_delta","delta":{"stop_reason":` + stop + `,"stop_sequence":null},"usage":` + usage + `}` + "\n\n"
	}
	return stream + "event: message_stop\ndata: {\"type\":\"message_stop\"}\n\n"
}

func messagesResponsesUsageFromHandler(t *testing.T, stream string) ResponseEnvelope {
	t.Helper()
	mapping := Mapping{
		ClientProtocol: ClientResponses, UpstreamProtocol: UpstreamMessages,
		ClientRoute: RouteKey{Method: http.MethodPost, Path: "/v1/responses"}, UpstreamPath: "/v1/messages",
		ModelMap: ModelMap{AllowIdentity: true}, Auth: AuthPolicy{Mode: AuthNone}, LossPolicy: permissiveLossPolicy(),
	}
	h := NewTranscodeHandler(HandlerConfig{Mapping: mapping, Upstream: mustParseURL(t, "https://upstream.example")},
		func(*http.Request) (*http.Response, error) {
			return &http.Response{StatusCode: http.StatusOK, Header: http.Header{"Content-Type": []string{"text/event-stream"}}, Body: io.NopCloser(strings.NewReader(stream))}, nil
		}, nil)
	r := httptest.NewRequest(http.MethodPost, "/v1/responses", strings.NewReader(`{"model":"claude-x","input":"hello","max_output_tokens":16,"stream":true}`))
	r.Header.Set("Content-Type", "application/json")
	ctx, sink := WithOutcomeSink(r.Context())
	w := httptest.NewRecorder()
	h.ServeHTTP(w, r.WithContext(ctx))
	outcome, ok := sink.Load()
	if !ok || outcome.Provenance != ProvenanceUpstreamHTTP || !outcome.DownstreamComplete || outcome.UpstreamFailure || outcome.LocalFailure {
		t.Fatalf("unexpected handler outcome: %+v\n%s", outcome, w.Body.String())
	}
	frames, err := readAllEvents(t, w.Body.String())
	if err != nil {
		t.Fatal(err)
	}
	var terminal *ResponseEnvelope
	for _, frame := range frames {
		event, err := decodeResponsesSSEEvent(frame.Data)
		if err != nil {
			t.Fatal(err)
		}
		if completed, ok := event.(ResponseCompletedEvent); ok {
			if terminal != nil {
				t.Fatal("repeated completed event")
			}
			terminal = &completed.Response
		}
	}
	if terminal == nil {
		t.Fatalf("stream did not complete: %s", w.Body.String())
	}
	return *terminal
}

func assertMessagesResponsesUsage(t *testing.T, usage *ResponsesUsage, input, cached, output, reasoning, total int64) {
	t.Helper()
	if usage == nil || usage.InputTokensDetails == nil || usage.OutputTokensDetails == nil {
		t.Fatalf("missing usage components: %+v", usage)
	}
	if usage.InputTokens != input || usage.InputTokensDetails.CachedTokens != cached || usage.OutputTokens != output ||
		usage.OutputTokensDetails.ReasoningTokens != reasoning || usage.TotalTokens != total {
		t.Fatalf("usage=%+v cache=%+v reasoning=%+v, want input=%d cached=%d output=%d reasoning=%d total=%d",
			usage, usage.InputTokensDetails, usage.OutputTokensDetails, input, cached, output, reasoning, total)
	}
}
