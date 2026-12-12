package transcode

import (
	"encoding/base64"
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
				want := geminiReplayBlocks(t, bodyText, stream, true)
				if got := readRequest(t, UpstreamGemini, received); !sameOpaque(got, want) {
					t.Fatalf("shown thought duplicated or altered on replay: got %+v, want %+v", got, want)
				}
			})
		}
	}
}

func TestGeminiSignedThoughtRespectsPartBoundaries(t *testing.T) {
	for name, tc := range map[string]struct {
		parts  arr
		chunks []arr
		want   arr
	}{
		"ordinary text ends the thought": {
			parts: arr{obj{"text": "earlier", "thought": true}, obj{"text": "answer"}, obj{"text": "later", "thought": true, "thoughtSignature": "c2ln"}},
			want:  arr{obj{"text": "later", "thought": true, "thoughtSignature": "c2ln"}},
		},
		"a call ends the thought": {
			parts: arr{obj{"text": "earlier", "thought": true}, obj{"functionCall": obj{"id": "call", "name": "f", "args": obj{}}}, obj{"text": "later", "thought": true, "thoughtSignature": "c2ln"}},
			want:  arr{obj{"text": "later", "thought": true, "thoughtSignature": "c2ln"}},
		},
		"a signature-only part ends the thought": {
			parts: arr{obj{"text": "earlier", "thought": true}, obj{"thoughtSignature": "b3RoZXI="}, obj{"text": "later", "thought": true, "thoughtSignature": "c2ln"}},
			want:  arr{obj{"thoughtSignature": "b3RoZXI="}, obj{"text": "later", "thought": true, "thoughtSignature": "c2ln"}},
		},
		"separate thought parts in one chunk": {
			parts: arr{obj{"text": "earlier", "thought": true}, obj{"text": "later", "thought": true, "thoughtSignature": "c2ln"}},
			want:  arr{obj{"text": "later", "thought": true, "thoughtSignature": "c2ln"}},
		},
		"a signed part ends the thought": {
			parts: arr{obj{"text": "first", "thought": true, "thoughtSignature": "Zmlyc3Q="}, obj{"text": "second", "thought": true, "thoughtSignature": "c2ln"}},
			want:  arr{obj{"text": "first", "thought": true, "thoughtSignature": "Zmlyc3Q="}, obj{"text": "second", "thought": true, "thoughtSignature": "c2ln"}},
		},
		"thought fragments end with signed text": {
			parts: arr{obj{"text": "earlier", "thought": true}, obj{"text": "answer"}, obj{"text": "lat", "thought": true}, obj{"text": "er", "thought": true, "thoughtSignature": "c2ln"}},
			chunks: []arr{
				{obj{"text": "earlier", "thought": true}, obj{"text": "answer"}},
				{obj{"text": "lat", "thought": true}},
				{obj{"text": "er", "thought": true, "thoughtSignature": "c2ln"}},
			},
			want: arr{obj{"text": "er", "thought": true, "thoughtSignature": "c2ln"}},
		},
		"thought fragments end with a signature-only tail": {
			parts: arr{obj{"text": "earlier", "thought": true}, obj{"text": "answer"}, obj{"text": "lat", "thought": true}, obj{"text": "er", "thought": true}, obj{"thought": true, "thoughtSignature": "c2ln"}},
			chunks: []arr{
				{obj{"text": "earlier", "thought": true}, obj{"text": "answer"}},
				{obj{"text": "lat", "thought": true}},
				{obj{"text": "er", "thought": true}},
				{obj{"thought": true, "thoughtSignature": "c2ln"}},
			},
			want: arr{obj{"thought": true, "thoughtSignature": "c2ln"}},
		},
		"a signature-only thought preserves absent text": {
			parts: arr{obj{"text": "earlier", "thought": true}, obj{"text": "answer"}, obj{"thought": true, "thoughtSignature": "c2ln"}},
			want:  arr{obj{"thought": true, "thoughtSignature": "c2ln"}},
		},
		"a signature-only thought preserves empty text": {
			parts: arr{obj{"text": "earlier", "thought": true}, obj{"text": "answer"}, obj{"text": "", "thought": true, "thoughtSignature": "c2ln"}},
			want:  arr{obj{"text": "", "thought": true, "thoughtSignature": "c2ln"}},
		},
	} {
		batch := func(parts arr, finish bool) string {
			candidate := obj{"index": 0, "content": obj{"role": "model", "parts": parts}}
			if finish {
				candidate["finishReason"] = "STOP"
			}
			return modelJSON(obj{
				"modelVersion": "m", "candidates": arr{candidate},
				"usageMetadata": obj{"promptTokenCount": 1, "candidatesTokenCount": 1, "totalTokenCount": 2},
			})
		}
		chunks := tc.chunks
		if chunks == nil {
			chunks = []arr{tc.parts}
		}
		var streamReply strings.Builder
		for i, parts := range chunks {
			streamReply.WriteString("data: " + batch(parts, i == len(chunks)-1) + "\n\n")
		}
		for _, direction := range envelopeDirections() {
			if direction.upstream.protocol != UpstreamGemini {
				continue
			}
			for _, stream := range []bool{false, true} {
				for _, display := range []string{"hidden", "thinking", "text"} {
					t.Run(fmt.Sprintf("%s/%s/stream=%v/%s", name, direction.name(), stream, display), func(t *testing.T) {
						edit := func(mapping *Mapping) {
							mapping.ChatCapabilities.ProviderReasoningThinking = display == "thinking"
							mapping.ChatCapabilities.ProviderReasoningText = display == "text"
						}
						reply := batch(tc.parts, true)
						if stream {
							reply = streamReply.String()
						}
						path, body := direction.client.request(stream)
						first, _ := direction.envelopeExchange(t, testReasoningCodec(t, "key"), stream, path, body, reply, edit)
						history := direction.history(t, first, stream)
						path, body = direction.continuation(history, modelReply{})
						second, received := direction.envelopeExchange(t, testReasoningCodec(t, "key"), false, path, body, batch(tc.parts, true), edit)
						if second.Code != http.StatusOK {
							t.Fatalf("continuation rejected: %s", second.Body)
						}
						var request obj
						if err := json.Unmarshal(received, &request); err != nil {
							t.Fatal(err)
						}
						var signed arr
						for _, content := range list(request["contents"]) {
							for _, part := range list(sub(content, "parts")) {
								if str(sub(part, "thoughtSignature")) != "" && sub(part, "functionCall") == nil {
									signed = append(signed, part)
								}
							}
						}
						if !reflect.DeepEqual(signed, tc.want) {
							t.Fatalf("signed parts changed on replay:\ngot  %s\nwant %s\nrequest %s", modelJSON(signed), modelJSON(tc.want), received)
						}
					})
				}
			}
		}
	}
}

// TestResolveGeminiSignaturePlaceholder proves the flag grammar: documented
// literals, raw:, base64:, and the malformed forms.
func TestResolveGeminiSignaturePlaceholder(t *testing.T) {
	for raw, want := range map[string]string{
		"":                                     skipThoughtSignatureValidator,
		"skip_thought_signature_validator":     skipThoughtSignatureValidator,
		"context_engineering_is_the_way_to_go": "context_engineering_is_the_way_to_go",
		"raw:custom-literal":                   "custom-literal",
		"base64:" + base64.StdEncoding.EncodeToString([]byte("decoded")): "decoded",
	} {
		got, err := ResolveGeminiSignaturePlaceholder(raw)
		if err != nil || got != want {
			t.Errorf("resolve(%q) = %q, %v; want %q", raw, got, err, want)
		}
	}
	for _, raw := range []string{"raw:", "base64:!!", "bogus"} {
		if _, err := ResolveGeminiSignaturePlaceholder(raw); err == nil {
			t.Errorf("resolve(%q) accepted a malformed value", raw)
		}
	}
}

// TestContinuationHandleForwarding proves a token reaches a forwarding sink and
// is refused when no sink is wired.
func TestContinuationHandleForwarding(t *testing.T) {
	handle := &continuationHandle{}
	var delivered string
	handle.deliver = func(token string) error {
		delivered = token
		return nil
	}
	if err := handle.offer("next"); err != nil || delivered != "next" {
		t.Fatalf("offer = %q, %v; want next", delivered, err)
	}
	var nilHandle *continuationHandle
	if err := nilHandle.offer("x"); err == nil {
		t.Fatal("a token without a sink was accepted")
	}
	if err := (&continuationHandle{}).offer("x"); err == nil {
		t.Fatal("a token without a deliver function was accepted")
	}
}
