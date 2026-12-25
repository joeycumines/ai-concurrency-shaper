package transcode

import (
	"encoding/json"
	"testing"
	"time"
)

// Composed multi-turn stash chain: a real composed converter captures a
// provider opaque token, the store retains it, and the next turn's target
// render restores it before wire emission. This closes the repo-side gap in
// the gaps doc's "signature preservation across multi-turn replay" row:
// previously the capture and replay sites were tested only in isolation.
func TestComposedSignatureCaptureThenReplay(t *testing.T) {
	store := NewGeminiSignatureStore(GeminiSignatureConfig{Capacity: 16, TTL: time.Hour})

	// Phase 1 — Gemini upstream → Responses IR → Messages client composed
	// converter captures the thoughtSignature of a function call.
	ctx := geminiStreamTestContext()
	ctx.LossPolicy.Allowed[FeatureUsageUnknown] = struct{}{}
	ctx.GeminiSignatures = store
	ctx.GeminiSignatureScope = "prov"
	geminiState := newGeminiResponsesStreamState(ctx, ctx.LossPolicy, ChatCapabilities{}, "resp_chain", "m", 1, nil)
	anthropicState := newAnthropicResponsesStreamState(ctx, ctx.LossPolicy, ChatCapabilities{}, "msg_chain", "m", 1)
	converter := newGeminiToAnthropicConverter(geminiState, anthropicState)
	batch, err := converter.Convert(SSEEvent{Data: []byte(
		`{"candidates":[{"content":{"parts":[{"functionCall":{"id":"call_chain","name":"lookup","args":{"city":"Paris"}},"thoughtSignature":"sig-chain"}]},"index":0}]}`)})
	if err != nil {
		t.Fatalf("composed convert: %v", err)
	}
	if len(batch.Events) == 0 {
		t.Fatal("composed converter emitted no client events")
	}
	settlePendingSignatures(ctx, true)
	chainKey := store.Key("prov", "call_chain", "", "lookup", json.RawMessage(`{"city":"Paris"}`))
	if got, ok := store.Get(chainKey); !ok || got != "sig-chain" {
		t.Fatalf("stored chain signature = %q (ok=%v), want sig-chain", got, ok)
	}

	// Phase 2 — client replays the function call in a follow-up turn rendered
	// back to a Gemini upstream through the same store. The real signature
	// must be restored, never the documented placeholder.
	request := baseUserRequest()
	request.Turns = append(request.Turns,
		CanonicalTurn{Role: CanonicalAssistant, Parts: []CanonicalPart{
			CanonicalFunctionCall{CallID: "call_chain", Name: "lookup", Arguments: json.RawMessage(`{"city":"Paris"}`)},
		}},
		CanonicalTurn{Role: CanonicalUser, Parts: []CanonicalPart{CanonicalText{Text: "and now?"}}},
	)
	body, report, err := renderGemini(t, request, geminiX2GContext(permissivePolicy(), store))
	if err != nil {
		t.Fatalf("replay render: %v", err)
	}
	if reportHasFeature(report, FeatureGeminiThoughtSignaturePlaceholder) {
		t.Fatalf("placeholder recorded despite captured signature: %+v", report.Losses)
	}
	var doc struct {
		Contents []struct {
			Parts []map[string]any `json:"parts"`
		} `json:"contents"`
	}
	if err := json.Unmarshal([]byte(body), &doc); err != nil {
		t.Fatalf("unmarshal replay wire: %v", err)
	}
	if len(doc.Contents) < 2 || len(doc.Contents[1].Parts) == 0 {
		t.Fatalf("replay wire has no function-call turn: %s", body)
	}
	if got := doc.Contents[1].Parts[0]["thoughtSignature"]; got != "sig-chain" {
		t.Fatalf("replayed signature = %v, want sig-chain", got)
	}
}

// A signature-store miss surfaces the documented named loss rather than a
// fabricated signature. The store's size, capacity and TTL bounds have
// dedicated tests in geminisignatures_test.go.
func TestComposedSignatureMissSurfacesNamedLoss(t *testing.T) {
	store := NewGeminiSignatureStore(GeminiSignatureConfig{Capacity: 16, TTL: time.Hour})
	request := baseUserRequest()
	request.Turns = append(request.Turns, CanonicalTurn{Role: CanonicalAssistant, Parts: []CanonicalPart{
		CanonicalFunctionCall{CallID: "call_missing", Name: "lookup", Arguments: json.RawMessage(`{}`)},
	}})
	_, report, err := renderGemini(t, request, geminiX2GContext(permissivePolicy(), store))
	if err != nil {
		t.Fatalf("miss render: %v", err)
	}
	if !reportHasFeature(report, FeatureGeminiThoughtSignaturePlaceholder) {
		t.Fatalf("signature miss did not surface its named placeholder loss: %+v", report.Losses)
	}
}
