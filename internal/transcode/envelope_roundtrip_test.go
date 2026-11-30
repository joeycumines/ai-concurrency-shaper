package transcode

import (
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"testing"
)

func testAllAllowedLossPolicy() LossPolicy {
	p := LossPolicy{Allowed: map[Feature]struct{}{}}
	for _, k := range RegisteredLossKeys() {
		p.Allowed[k] = struct{}{}
	}
	return p
}

func TestReasoningEnvelopeTenStepToolLoopAcrossRestart(t *testing.T) {
	codec, err := NewEnvelopeCodec([]byte("restart-durable-key-v1"))
	if err != nil {
		t.Fatalf("NewEnvelopeCodec: %v", err)
	}
	policy := testAllAllowedLossPolicy()
	upstreamReasoning := func(step int) json.RawMessage {
		return json.RawMessage(fmt.Sprintf(
			`{"id":"rs_%d","type":"reasoning","status":"completed","summary":[],"encrypted_content":"opaque-ciphertext-step-%d"}`,
			step, step,
		))
	}

	type msgEntry struct {
		Role    string `json:"role"`
		Content any    `json:"content"`
	}
	history := []msgEntry{{Role: "user", Content: "start task"}}

	for step := 1; step <= 10; step++ {
		// Fresh ExchangeContext each step simulates a full proxy restart (zero in-memory stores).
		ctx := &ExchangeContext{
			RequestedClientModel:  "claude-sonnet-4-6",
			UpstreamModel:         "gpt-6-luna",
			IDs:                   NewExchangeIDs(),
			LossPolicy:            policy,
			EnvelopeCodec:         codec,
			EnvelopeProvider:      "openai",
			EnvelopeAccountDigest: AccountScopeDigest("acct-prod-1"),
		}

		// 1. Render client Messages request to Responses upstream.
		reqBody, err := json.Marshal(map[string]any{
			"model":      "claude-sonnet-4-6",
			"max_tokens": 1024,
			"messages":   history,
		})
		if err != nil {
			t.Fatalf("step %d marshal request: %v", step, err)
		}
		dec, err := DecodeMessagesRequest(reqBody, policy)
		if err != nil {
			t.Fatalf("step %d DecodeMessagesRequest: %v", step, err)
		}
		rendered, _, err := RenderResponsesRequest(dec.Request, ctx)
		if err != nil {
			t.Fatalf("step %d RenderResponsesRequest: %v", step, err)
		}

		var wireReq struct {
			Include []string          `json:"include"`
			Input   []json.RawMessage `json:"input"`
		}
		if err := json.Unmarshal(rendered, &wireReq); err != nil {
			t.Fatalf("step %d unmarshal rendered: %v", step, err)
		}
		if len(wireReq.Include) != 1 || wireReq.Include[0] != "reasoning.encrypted_content" {
			t.Fatalf("step %d include = %v, want [reasoning.encrypted_content]", step, wireReq.Include)
		}
		// Verify every prior step's opaque reasoning artifact survived byte-identical.
		for prev := 1; prev < step; prev++ {
			wantNeedle := fmt.Sprintf(`"opaque-ciphertext-step-%d"`, prev)
			if !strings.Contains(string(rendered), wantNeedle) {
				t.Fatalf("step %d missing replayed opaque artifact for step %d: %s", step, prev, string(rendered))
			}
		}

		// 2. Upstream Responses returns a reasoning item + tool call; RenderMessagesResponse seals it.
		callID := fmt.Sprintf("call_%d", step)
		respCanon := CanonicalResponse{
			ID:     fmt.Sprintf("resp_%d", step),
			Model:  "gpt-6-luna",
			Status: CanonicalResponseCompleted,
			Stop:   CanonicalStop{Reason: CanonicalStopToolUse},
			Items: []CanonicalResponseItem{
				&CanonicalReasoningItem{Raw: upstreamReasoning(step)},
				&CanonicalFunctionCallItem{
					CallID:    callID,
					Name:      "read_file",
					Arguments: ParseToolArguments(`{"path":"a.go"}`),
				},
			},
			Usage: CanonicalUsage{
				InputTokens:  100,
				OutputTokens: 20,
			},
		}
		msgRespBytes, _, err := RenderMessagesResponse(respCanon, ctx)
		if err != nil {
			t.Fatalf("step %d RenderMessagesResponse: %v", step, err)
		}
		var msgResp struct {
			Content []map[string]any `json:"content"`
		}
		if err := json.Unmarshal(msgRespBytes, &msgResp); err != nil {
			t.Fatalf("step %d unmarshal msgResp: %v", step, err)
		}
		if len(msgResp.Content) < 2 || msgResp.Content[0]["type"] != "thinking" {
			t.Fatalf("step %d expected sealed thinking block first, got %s", step, string(msgRespBytes))
		}
		sig, _ := msgResp.Content[0]["signature"].(string)
		if !strings.HasPrefix(sig, ReasoningEnvelopePrefix) {
			t.Fatalf("step %d signature = %q, want %s prefix", step, sig, ReasoningEnvelopePrefix)
		}

		// Append assistant turn (carrying the sealed thinking block + tool_use) and user tool_result.
		history = append(history,
			msgEntry{Role: "assistant", Content: msgResp.Content},
			msgEntry{Role: "user", Content: []map[string]any{
				{"type": "tool_result", "tool_use_id": callID, "content": fmt.Sprintf("ok-%d", step)},
			}},
		)
	}
}

func TestReasoningEnvelopeForeignDropAndTamperRejection(t *testing.T) {
	codec, err := NewEnvelopeCodec([]byte("key-1"))
	if err != nil {
		t.Fatalf("NewEnvelopeCodec: %v", err)
	}
	sealed, err := codec.Seal(EnvelopeScope{
		Provider:      "openai",
		UpstreamModel: "gpt-6-luna",
		AccountDigest: AccountScopeDigest("acct-1"),
		Kind:          EnvelopeKindResponsesReasoning,
	}, []byte(`{"type":"reasoning","id":"rs_1","summary":[],"encrypted_content":"secret-cipher"}`))
	if err != nil {
		t.Fatalf("Seal: %v", err)
	}

	makeReq := func(sig string) []byte {
		b, _ := json.Marshal(map[string]any{
			"model":      "claude-sonnet-4-6",
			"max_tokens": 128,
			"messages": []any{
				map[string]any{"role": "user", "content": "hi"},
				map[string]any{"role": "assistant", "content": []any{
					map[string]any{"type": "thinking", "thinking": "", "signature": sig},
					map[string]any{"type": "text", "text": "done"},
				}},
				map[string]any{"role": "user", "content": "next"},
			},
		})
		return b
	}

	// Foreign provider: authentic MAC, different provider -> dropped with ONE named loss, no 400.
	policy := testAllAllowedLossPolicy()
	dec, err := DecodeMessagesRequest(makeReq(sealed), policy)
	if err != nil {
		t.Fatalf("DecodeMessagesRequest: %v", err)
	}
	foreignCtx := &ExchangeContext{
		UpstreamModel:         "gpt-6-luna",
		LossPolicy:            policy,
		EnvelopeCodec:         codec,
		EnvelopeProvider:      "other-provider",
		EnvelopeAccountDigest: AccountScopeDigest("acct-1"),
	}
	rendered, report, err := RenderResponsesRequest(dec.Request, foreignCtx)
	if err != nil {
		t.Fatalf("foreign envelope should drop under policy, got err: %v", err)
	}
	if strings.Contains(string(rendered), "secret-cipher") {
		t.Fatalf("foreign envelope leaked into rendered request: %s", string(rendered))
	}
	if !reportHasFeature(report, FeatureAuthenticatedThinking) {
		t.Fatalf("foreign envelope drop missing authenticated_thinking loss: %+v", report.Losses)
	}

	// Tampered byte: MUST be refused with ErrInvalidEnvelope even under permissive policy.
	tampered := sealed[:len(sealed)-1] + "X"
	if tampered == sealed {
		tampered = sealed[:len(sealed)-1] + "Y"
	}
	decTampered, err := DecodeMessagesRequest(makeReq(tampered), policy)
	if err != nil {
		t.Fatalf("DecodeMessagesRequest(tampered): %v", err)
	}
	sameCtx := &ExchangeContext{
		UpstreamModel:         "gpt-6-luna",
		LossPolicy:            policy,
		EnvelopeCodec:         codec,
		EnvelopeProvider:      "openai",
		EnvelopeAccountDigest: AccountScopeDigest("acct-1"),
	}
	_, _, err = RenderResponsesRequest(decTampered.Request, sameCtx)
	if !errors.Is(err, ErrInvalidEnvelope) {
		t.Fatalf("tampered envelope error = %v, want ErrInvalidEnvelope", err)
	}
}

func TestRenderResponsesRequestPositionalSystemEmptyRefused(t *testing.T) {
	ctx := &ExchangeContext{
		UpstreamModel: "gpt-6-luna",
		LossPolicy:    testAllAllowedLossPolicy(),
		Capabilities:  ChatCapabilities{SystemAnywhere: true},
	}
	req := CanonicalRequest{
		ClientModel: "m",
		Turns: []CanonicalTurn{
			{Role: CanonicalSystem, Parts: []CanonicalPart{CanonicalText{Text: ""}}},
		},
	}
	if _, _, err := RenderResponsesRequest(req, ctx); err == nil {
		t.Fatal("expected error when positional system produces empty input[], got nil")
	}
}
