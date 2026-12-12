package transcode

// Server-side compaction items of a Responses upstream: sealed into the
// exchange carrier, restored for a Responses target, and never leaked.

import (
	"encoding/json"
	"strings"
	"testing"
)

// responsesCompactionBody is a complete Responses envelope carrying one
// compaction output item.
func responsesCompactionBody() string {
	return `{"id":"resp_1","object":"response","created_at":1,"status":"completed","model":"m",` +
		`"output":[{"id":"cmp_1","type":"compaction","encrypted_content":"opaque-compaction"}],` +
		`"error":null,"incomplete_details":null,"instructions":null,"metadata":{},"parallel_tool_calls":true,` +
		`"temperature":1,"tool_choice":"auto","tools":[],"top_p":1,` +
		`"usage":{"input_tokens":1,"output_tokens":1,"total_tokens":2,` +
		`"input_tokens_details":{"cached_tokens":0},"output_tokens_details":{"reasoning_tokens":0}}}`
}

// TestResponsesCompactionSealsAndRestores proves the compaction item crosses
// as an envelope and comes back as the compaction input for a Responses
// upstream.
func TestResponsesCompactionSealsAndRestores(t *testing.T) {
	codec := mustEphemeralCodec(t)
	context := testExchangeContext()
	context.ReasoningCodec = codec
	response, err := DecodeResponsesResponse([]byte(responsesCompactionBody()))
	if err != nil {
		t.Fatalf("decode: %v", err)
	}
	if len(response.Items) != 1 {
		t.Fatalf("items = %d, want the one compaction item", len(response.Items))
	}
	if _, ok := response.Items[0].(*CanonicalCompactionItem); !ok {
		t.Fatalf("decoded item = %T, want the canonical compaction item", response.Items[0])
	}
	var report ConversionReport
	items, err := sealCompactionItems(response.Items, context, &report)
	if err != nil {
		t.Fatal(err)
	}
	var token string
	for _, item := range items {
		reasoning, ok := item.(*CanonicalReasoningItem)
		if !ok {
			continue
		}
		var carrier struct {
			EncryptedContent string `json:"encrypted_content"`
		}
		if err := json.Unmarshal(reasoning.Raw, &carrier); err == nil {
			token = carrier.EncryptedContent
		}
	}
	if token == "" {
		t.Fatalf("no sealed carrier in %+v", items)
	}
	if strings.Contains(token, "opaque-compaction") {
		t.Fatal("the compaction payload leaked into the carrier")
	}
	family, data, err := openArtifact(t, codec, ExchangeScope{}, token)
	if err != nil {
		t.Fatal(err)
	}
	if family != reasoningResponsesCompaction {
		t.Fatalf("family = %q, want the Responses compaction family", family)
	}

	// A Responses target gets the compaction input back.
	request := CanonicalRequest{Turns: []CanonicalTurn{{
		Role:  CanonicalAssistant,
		Parts: []CanonicalPart{CanonicalReasoning{Kind: family, Data: data}},
	}}}
	rendered, _, err := RenderResponsesRequest(request, testExchangeContext())
	if err != nil {
		t.Fatalf("render: %v", err)
	}
	for _, want := range []string{`"type":"compaction"`, `"encrypted_content":"opaque-compaction"`, `"id":"cmp_1"`} {
		if !strings.Contains(string(rendered), want) {
			t.Fatalf("rendered input is missing %s: %s", want, rendered)
		}
	}
}

// TestResponsesNativeCompactionIsArtifactLoss proves a native (non-proxy)
// compaction input is a source artifact: it is loss-gated off a Responses
// target, never silently forwarded.
func TestResponsesNativeCompactionIsArtifactLoss(t *testing.T) {
	body := `{"model":"m","input":[{"type":"compaction","encrypted_content":"native-compaction"}],"stream":false}`
	result, _, err := DecodeResponsesRequest([]byte(body), LossPolicy{Allowed: map[Feature]struct{}{FeatureAuthenticatedThinking: {}}})
	if err != nil {
		t.Fatalf("approved decode: %v", err)
	}
	if len(result.Request.Artifacts.ResponsesCompactionItems) != 1 {
		t.Fatalf("artifacts = %+v, want the native compaction item", result.Request.Artifacts)
	}
	// Crossing protocols is decided at render: the strict policy refuses.
	if _, _, err := RenderChatRequest(result.Request, testExchangeContext(), ChatCapabilities{}); err == nil {
		t.Fatal("the strict policy accepted a native compaction artifact")
	}
}
