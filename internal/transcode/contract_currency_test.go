package transcode

import (
	"encoding/json"
	"strings"
	"testing"
)

func TestContractCurrencyAnthropic20261021StripsSamplingWithLoss(t *testing.T) {
	temp := 0.7
	topP := 0.9
	req := CanonicalRequest{
		ClientModel:     "claude-sonnet-4-7",
		MaxOutputTokens: new(128),
		Temperature:     &temp,
		TopP:            &topP,
		Turns:           []CanonicalTurn{{Role: CanonicalUser, Parts: []CanonicalPart{CanonicalText{Text: "hi"}}}},
	}
	// Strict policy refuses sampling on 2026-10-21 / 4.7+.
	strictCtx := &ExchangeContext{UpstreamModel: "claude-sonnet-4-7", AnthropicVersion: "2026-10-21", LossPolicy: StrictLossPolicy()}
	if _, _, err := RenderMessagesRequest(req, strictCtx); err == nil {
		t.Fatal("expected strict policy to refuse sampling fields on anthropic-version 2026-10-21")
	}
	// Permissive policy strips sampling fields and records anthropic_controls loss.
	permCtx := &ExchangeContext{UpstreamModel: "claude-sonnet-4-7", AnthropicVersion: "2026-10-21", LossPolicy: testAllAllowedLossPolicy()}
	rendered, rep, err := RenderMessagesRequest(req, permCtx)
	if err != nil {
		t.Fatalf("RenderMessagesRequest: %v", err)
	}
	if strings.Contains(string(rendered), `"temperature"`) || strings.Contains(string(rendered), `"top_p"`) {
		t.Fatalf("sampling fields must be omitted on 2026-10-21: %s", string(rendered))
	}
	if !reportHasFeature(rep, FeatureAnthropicControls) {
		t.Fatalf("missing anthropic_controls loss: %+v", rep.Losses)
	}
}

func TestContractCurrencyGPT6RefusesToolsOnChatCompletions(t *testing.T) {
	req := CanonicalRequest{
		ClientModel: "gpt-6-luna",
		Turns:       []CanonicalTurn{{Role: CanonicalUser, Parts: []CanonicalPart{CanonicalText{Text: "hi"}}}},
		Tools:       []CanonicalTool{{Name: "read_file", JSONSchema: json.RawMessage(`{"type":"object"}`)}},
	}
	ctx := &ExchangeContext{UpstreamModel: "gpt-6-luna", LossPolicy: testAllAllowedLossPolicy()}
	_, _, err := RenderChatRequest(req, ctx, ChatCapabilities{})
	if err == nil || !strings.Contains(err.Error(), "Responses mapping") {
		t.Fatalf("err = %v, want error naming Responses mapping for GPT-6+ tools on Chat", err)
	}
}

func TestGeminiMidSystemInlinePreservesAppendOnlyPrefix(t *testing.T) {
	policy := testAllAllowedLossPolicy()
	ctx := &ExchangeContext{
		UpstreamModel:   "gemini-3.5-flash-lite",
		LossPolicy:      policy,
		MidSystemInline: true,
	}
	t1 := CanonicalRequest{
		ClientModel: "m",
		Turns: []CanonicalTurn{
			{Role: CanonicalSystem, Parts: []CanonicalPart{CanonicalText{Text: "Be concise."}}},
			{Role: CanonicalUser, Parts: []CanonicalPart{CanonicalText{Text: "turn 1"}}},
		},
	}
	t2 := CanonicalRequest{
		ClientModel: "m",
		Turns: append(append([]CanonicalTurn{}, t1.Turns...),
			CanonicalTurn{Role: CanonicalAssistant, Parts: []CanonicalPart{CanonicalText{Text: "reply 1"}}},
			CanonicalTurn{Role: CanonicalSystem, Parts: []CanonicalPart{CanonicalText{Text: "system reminder"}}},
			CanonicalTurn{Role: CanonicalUser, Parts: []CanonicalPart{CanonicalText{Text: "turn 2"}}},
		),
	}
	b1, _, err := RenderGeminiRequest(t1, ctx)
	if err != nil {
		t.Fatalf("RenderGeminiRequest t1: %v", err)
	}
	b2, rep2, err := RenderGeminiRequest(t2, ctx)
	if err != nil {
		t.Fatalf("RenderGeminiRequest t2: %v", err)
	}
	var doc1, doc2 struct {
		SystemInstruction json.RawMessage   `json:"systemInstruction"`
		Contents          []json.RawMessage `json:"contents"`
	}
	_ = json.Unmarshal(b1, &doc1)
	_ = json.Unmarshal(b2, &doc2)
	if string(doc1.SystemInstruction) != string(doc2.SystemInstruction) {
		t.Fatalf("inline mid-system mutated systemInstruction prefix:\nt1=%s\nt2=%s", doc1.SystemInstruction, doc2.SystemInstruction)
	}
	if len(doc2.Contents) != 4 {
		t.Fatalf("expected 4 contents (user, model, inline-system-as-user, user), got %d", len(doc2.Contents))
	}
	if !reportHasFeature(rep2, FeatureMidConversationSystem) {
		t.Fatalf("missing mid_conversation_system loss: %+v", rep2.Losses)
	}
}
