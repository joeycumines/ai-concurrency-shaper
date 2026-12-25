package transcode

import (
	"encoding/json"
	"testing"
)

// TestInteractionsStepSignatureAppliesToItsStep proves step-signature carriers
// are identity-keyed, not position-keyed: the batch Interactions decoder emits
// the carrier BEFORE the call it belongs to, and the renderer must still attach
// the signature to that call's step.
func TestInteractionsStepSignatureAppliesToItsStep(t *testing.T) {
	carrier, err := json.Marshal(map[string]any{
		"step_type": "function_call", "step_id": "c1", "signature": "sig-1",
	})
	if err != nil {
		t.Fatal(err)
	}
	request := CanonicalRequest{

		Turns: []CanonicalTurn{{
			Role: CanonicalAssistant,
			Parts: []CanonicalPart{
				// Carrier first, exactly as the batch decoder canonicalizes it.
				CanonicalReasoning{Kind: reasoningInteractionsStepSignature, Data: carrier},
				CanonicalFunctionCall{CallID: "c1", Name: "f", Arguments: json.RawMessage(`{}`)},
			},
		}},
	}
	ctx := testStreamContext()
	ctx.LossPolicy = allLossesPolicy()
	body, report, err := RenderInteractionsRequest(request, ctx)
	if err != nil {
		t.Fatalf("render: %v", err)
	}
	var out struct {
		Steps []struct {
			Type      string `json:"type"`
			ID        string `json:"id"`
			Signature string `json:"signature"`
		} `json:"input"`
	}
	if err := json.Unmarshal(body, &out); err != nil {
		t.Fatalf("rendered body: %v: %s", err, body)
	}
	found := false
	for _, step := range out.Steps {
		if step.Type == "function_call" && step.ID == "c1" {
			found = true
			if step.Signature != "sig-1" {
				t.Fatalf("signature = %q, want sig-1 (losses %+v)", step.Signature, report.Losses)
			}
		}
	}
	if !found {
		t.Fatalf("call step missing from %s", body)
	}
}

// TestInteractionsContinuationTokenIsOpaque proves an opaque continuation
// token round-trips byte-exactly, including control characters and quotes
// that Go-style quoting would not encode as JSON.
func TestInteractionsContinuationTokenIsOpaque(t *testing.T) {
	token := "hop-\x01-\u00e9-\"quoted\""
	request := CanonicalRequest{
		Turns: []CanonicalTurn{{
			Role:  CanonicalUser,
			Parts: []CanonicalPart{CanonicalText{Text: "hi"}},
		}},
		ContinuationToken: token,
	}
	ctx := testStreamContext()
	ctx.LossPolicy = allLossesPolicy()
	body, _, err := RenderInteractionsRequest(request, ctx)
	if err != nil {
		t.Fatalf("render: %v", err)
	}
	var out struct {
		ContinuationToken string `json:"continuation_token"`
	}
	if err := json.Unmarshal(body, &out); err != nil {
		t.Fatalf("rendered body is not valid JSON: %v: %s", err, body)
	}
	if out.ContinuationToken != token {
		t.Fatalf("continuation token = %q, want %q", out.ContinuationToken, token)
	}
}
