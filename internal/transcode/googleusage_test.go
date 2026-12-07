package transcode

import (
	"encoding/json"
	"fmt"
	"math"
	"strings"
	"testing"
)

func TestGoogleUsageNormalizesComponentsBeforeSumming(t *testing.T) {
	for _, tc := range []struct {
		name                                        string
		input, toolInput, output, reasoning, cached int64
		total                                       int64
		wantInput, wantOutput, wantReasoning        int64
		wantCached, wantTotal                       int64
		negative, saturated                         bool
	}{
		{name: "ordinary", input: 10, toolInput: 2, output: 3, reasoning: 1, cached: 4, total: 16, wantInput: 12, wantOutput: 4, wantReasoning: 1, wantCached: 4, wantTotal: 16},
		{name: "negative thought", input: 10, output: 3, reasoning: -1, total: 13, wantInput: 10, wantOutput: 3, wantTotal: 13, negative: true},
		{name: "negative output", input: 10, output: -3, reasoning: 2, total: 12, wantInput: 10, wantOutput: 2, wantReasoning: 2, wantTotal: 12, negative: true},
		{name: "negative input", input: -10, toolInput: 4, output: 3, total: 7, wantInput: 4, wantOutput: 3, wantTotal: 7, negative: true},
		{name: "negative tool input", input: 10, toolInput: -4, output: 3, total: 13, wantInput: 10, wantOutput: 3, wantTotal: 13, negative: true},
		{name: "negative cached", input: 10, output: 3, cached: -2, total: 13, wantInput: 10, wantOutput: 3, wantTotal: 13, negative: true},
		{name: "negative total", input: 10, output: 3, total: -1, wantInput: 10, wantOutput: 3, negative: true},
		{name: "minimum signed counts", input: math.MinInt64, toolInput: math.MinInt64, output: math.MinInt64, reasoning: math.MinInt64, cached: math.MinInt64, total: math.MinInt64, negative: true},
		{name: "input saturation", input: math.MaxInt64, toolInput: 1, total: math.MaxInt64, wantInput: math.MaxInt64, wantTotal: math.MaxInt64, saturated: true},
		{name: "output saturation", output: math.MaxInt64, reasoning: 1, total: math.MaxInt64, wantOutput: math.MaxInt64, wantReasoning: 1, wantTotal: math.MaxInt64, saturated: true},
		{name: "cache bound", input: 2, toolInput: 1, cached: 5, total: 3, wantInput: 3, wantCached: 3, wantTotal: 3},
	} {
		for _, d := range modelDirections() {
			if d.client.protocol != ClientResponses || (d.upstream.protocol != UpstreamInteractions && d.upstream.protocol != UpstreamGemini) {
				continue
			}
			t.Run(tc.name+"/"+d.name(), func(t *testing.T) {
				r := modelReply{Blocks: modelBlocksOf(modelText), Stop: "end"}
				usage, original := obj{}, obj{}
				switch d.upstream.protocol {
				case UpstreamInteractions:
					original = encodeInteractionsUsage(r.Usage)
					usage = obj{"total_input_tokens": tc.input, "total_tool_use_tokens": tc.toolInput, "total_output_tokens": tc.output,
						"total_thought_tokens": tc.reasoning, "total_cached_tokens": tc.cached, "total_tokens": tc.total}
				case UpstreamGemini:
					original = geminiModelUsage(r.Usage)
					usage = obj{"promptTokenCount": tc.input, "toolUsePromptTokenCount": tc.toolInput, "candidatesTokenCount": tc.output,
						"thoughtsTokenCount": tc.reasoning, "cachedContentTokenCount": tc.cached, "totalTokenCount": tc.total}
				}
				batch := strings.ReplaceAll(d.upstream.batch(r), modelJSON(original), modelJSON(usage))
				context := &ExchangeContext{IDs: NewExchangeIDs(), UpstreamModel: "m", LossPolicy: allLossesPolicy()}
				var report ConversionReport
				var err error
				if d.upstream.protocol == UpstreamInteractions {
					_, report, err = decodeInteractionsResponse([]byte(batch), context)
				} else {
					_, report, err = decodeGeminiResponse([]byte(batch), context)
				}
				if err != nil {
					t.Fatal(err)
				}
				if reportHasFeature(report, FeatureUsageNegativeCounts) != tc.negative {
					t.Fatalf("negative-count note = %v, want %v: %+v", reportHasFeature(report, FeatureUsageNegativeCounts), tc.negative, report)
				}
				if tc.saturated {
					found := false
					for _, loss := range report.Losses {
						found = found || loss.Feature == FeatureUsageTotalMismatch && strings.Contains(loss.Detail, "saturated")
					}
					if !found {
						t.Fatalf("saturation is not recorded: %+v", report)
					}
				}
				for _, stream := range []bool{false, true} {
					t.Run(fmt.Sprintf("stream=%v", stream), func(t *testing.T) {
						body := batch
						if stream {
							body = strings.ReplaceAll(strings.Join(d.upstream.stream(r, splitWhole), ""), modelJSON(original), modelJSON(usage))
						}
						rec, outcome := d.exchange(t, stream, body, 37)
						var envelope struct {
							Usage *ResponsesUsage `json:"usage"`
						}
						if stream {
							for line := range strings.SplitSeq(rec.Body.String(), "\n") {
								var event struct {
									Type     string `json:"type"`
									Response struct {
										Usage *ResponsesUsage `json:"usage"`
									} `json:"response"`
								}
								if strings.HasPrefix(line, "data: ") && json.Unmarshal([]byte(strings.TrimPrefix(line, "data: ")), &event) == nil && event.Type == "response.completed" {
									envelope.Usage = event.Response.Usage
								}
							}
						} else if err := json.Unmarshal(rec.Body.Bytes(), &envelope); err != nil {
							t.Fatal(err)
						}
						if outcome.UpstreamFailure || outcome.LocalFailure || !outcome.DownstreamComplete {
							t.Fatalf("accounting quirk failed the exchange: %+v\n%s", outcome, rec.Body)
						}
						assertMessagesResponsesUsage(t, envelope.Usage, tc.wantInput, tc.wantCached, tc.wantOutput, tc.wantReasoning, tc.wantTotal)
					})
				}
			})
		}
	}
}

func TestInteractionsUsageKeepsAbsentComponentsUnknown(t *testing.T) {
	for _, tc := range []struct {
		name  string
		usage any
		want  CanonicalUsage
	}{
		{"absent", nil, CanonicalUsage{}},
		{"empty", obj{}, CanonicalUsage{}},
		{"input only", obj{"total_input_tokens": 10}, CanonicalUsage{InputTokens: 10, InputKnown: true}},
		{"explicit zero", obj{"total_input_tokens": 0, "total_output_tokens": 0, "total_cached_tokens": 0, "total_thought_tokens": 0, "total_tokens": 0}, CanonicalUsage{InputKnown: true, OutputKnown: true, CacheReadKnown: true, ReasoningKnown: true, TotalKnown: true}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			doc := encodeInteraction(modelReply{}, "completed")
			doc["usage"] = tc.usage
			out, _, err := decodeInteractionsResponse([]byte(modelJSON(doc)), &ExchangeContext{UpstreamModel: "m"})
			if err != nil {
				t.Fatal(err)
			}
			if out.Usage != tc.want {
				t.Fatalf("usage = %+v, want %+v", out.Usage, tc.want)
			}
		})
	}
}
