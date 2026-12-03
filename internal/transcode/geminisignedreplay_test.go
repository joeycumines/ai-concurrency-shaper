package transcode

import (
	"encoding/json"
	"fmt"
	"net/http"
	"reflect"
	"strings"
	"testing"
)

func TestGeminiSignedTextReturnsInItsOriginalPart(t *testing.T) {
	for _, parts := range []arr{
		{obj{"text": "answer", "thoughtSignature": "c2ln"}},
		{obj{"text": "prefix "}, obj{"text": "answer", "thoughtSignature": "c2ln"}, obj{"text": " suffix"}},
		{obj{"text": "first", "thoughtSignature": "c2lnMQ=="}, obj{"text": "second", "thoughtSignature": "c2lnMg=="}},
		{obj{"text": "answer"}, obj{"text": "", "thoughtSignature": "c2ln"}},
		{obj{"text": "answer"}, obj{"thoughtSignature": "c2ln"}},
	} {
		batch := modelJSON(obj{
			"modelVersion":  "m",
			"candidates":    arr{obj{"index": 0, "content": obj{"role": "model", "parts": parts}, "finishReason": "STOP"}},
			"usageMetadata": obj{"promptTokenCount": 1, "candidatesTokenCount": 1, "totalTokenCount": 2},
		})
		for _, direction := range envelopeDirections() {
			if direction.upstream.protocol != UpstreamGemini {
				continue
			}
			for _, stream := range []bool{false, true} {
				t.Run(fmt.Sprintf("%s/stream=%v/%s", direction.name(), stream, modelJSON(parts)), func(t *testing.T) {
					reply := batch
					if stream {
						reply = "data: " + batch + "\n\n"
					}
					path, body := direction.client.request(stream)
					first, _ := direction.envelopeExchange(t, testReasoningCodec(t, "key"), stream, path, body, reply, nil)
					history := direction.history(t, first, stream)
					path, body = direction.continuation(history, modelReply{})
					second, received := direction.envelopeExchange(t, testReasoningCodec(t, "key"), false, path, body, batch, nil)
					if second.Code != http.StatusOK {
						t.Fatalf("continuation rejected: %s", second.Body)
					}
					var request obj
					if err := json.Unmarshal(received, &request); err != nil {
						t.Fatal(err)
					}
					var got arr
					for _, content := range list(request["contents"]) {
						if str(sub(content, "role")) == "model" {
							got = append(got, list(sub(content, "parts"))...)
						}
					}
					if !reflect.DeepEqual(got, parts) {
						t.Fatalf("signed parts changed on replay:\ngot  %s\nwant %s", modelJSON(got), modelJSON(parts))
					}
				})
			}
		}
	}
}

func TestGeminiSignedTextReplayReconcilesClientTextFragments(t *testing.T) {
	for _, content := range [][]CanonicalPart{
		{CanonicalText{Text: "prefix answer"}},
		{CanonicalText{Text: "prefix "}, CanonicalText{Text: "ans"}, CanonicalText{Text: "wer"}},
	} {
		raw, err := json.Marshal(geminiSignature{Signature: "c2ln", Text: new("answer"), TextInContent: true})
		if err != nil {
			t.Fatal(err)
		}
		request := CanonicalRequest{Turns: []CanonicalTurn{{Role: CanonicalAssistant, Parts: append(content, CanonicalReasoning{Kind: reasoningGeminiPart, Data: raw})}}}
		body, _, err := RenderGeminiRequest(request, &ExchangeContext{LossPolicy: StrictLossPolicy()})
		if err != nil {
			t.Fatal(err)
		}
		got := readRequest(t, UpstreamGemini, body)
		want := []modelBlock{{Kind: modelText, Text: "prefix "}, {Kind: modelText, Text: "answer", Opaque: "c2ln"}}
		if !reflect.DeepEqual(got, want) {
			t.Fatalf("replayed text = %+v; want %+v", got, want)
		}
	}
}

func TestGeminiEditedSignedTextRequiresApprovedLoss(t *testing.T) {
	raw, err := json.Marshal(geminiSignature{Signature: "c2ln", Text: new("answer"), TextInContent: true})
	if err != nil {
		t.Fatal(err)
	}
	request := CanonicalRequest{Turns: []CanonicalTurn{{Role: CanonicalAssistant, Parts: []CanonicalPart{
		CanonicalText{Text: "edited"}, CanonicalReasoning{Kind: reasoningGeminiPart, Data: raw},
	}}}}
	if _, _, err := RenderGeminiRequest(request, &ExchangeContext{LossPolicy: StrictLossPolicy()}); err == nil {
		t.Fatal("mismatched signed text accepted without an approved loss")
	}
	policy := LossPolicy{Allowed: map[Feature]struct{}{FeatureAuthenticatedThinking: {}}}
	body, report, err := RenderGeminiRequest(request, &ExchangeContext{LossPolicy: policy})
	if err != nil {
		t.Fatal(err)
	}
	got := readRequest(t, UpstreamGemini, body)
	if len(got) != 1 || got[0].Text != "edited" || got[0].Opaque != "" {
		t.Fatalf("edited content was changed or retained its mismatched signature: %s", body)
	}
	if len(report.Losses) != 1 || report.Losses[0].Feature != FeatureAuthenticatedThinking {
		t.Fatalf("missing reasoning loss: %+v", report)
	}
}

func TestGeminiShownSignedThoughtReplaysOnce(t *testing.T) {
	for _, direction := range envelopeDirections() {
		if direction.upstream.protocol != UpstreamGemini {
			continue
		}
		for _, stream := range []bool{false, true} {
			t.Run(fmt.Sprintf("%s/stream=%v", direction.name(), stream), func(t *testing.T) {
				reply := modelReply{
					Blocks: []modelBlock{{Kind: modelReasoning, Text: "a thought", Opaque: "c2ln"}, {Kind: modelText, Text: "answer"}},
					Stop:   "end", Usage: modelUsage{Input: 1, Output: 2, Reasoning: 1},
				}
				bodyText := direction.upstream.batch(reply)
				if stream {
					bodyText = strings.Join(direction.upstream.stream(reply, splitHalves), "")
				}
				textReasoning := func(mapping *Mapping) {
					mapping.ChatCapabilities.ProviderReasoningThinking = false
					mapping.ChatCapabilities.ProviderReasoningText = true
				}
				path, body := direction.client.request(stream)
				first, _ := direction.envelopeExchange(t, testReasoningCodec(t, "key"), stream, path, body, bodyText, textReasoning)
				history := direction.history(t, first, stream)
				path, body = direction.continuation(history, modelReply{})
				second, received := direction.envelopeExchange(t, testReasoningCodec(t, "key"), false, path, body, direction.upstream.batch(reply), textReasoning)
				if second.Code != http.StatusOK {
					t.Fatalf("continuation rejected: %s", second.Body)
				}
				if got := readRequest(t, UpstreamGemini, received); !sameOpaque(got, reply.Blocks) {
					t.Fatalf("shown thought duplicated or altered on replay: got %+v, want %+v", got, reply.Blocks)
				}
			})
		}
	}
}
