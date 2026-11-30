package transcode

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"
)

func TestGatewayContractAllowedResponseHeaders(t *testing.T) {
	for _, h := range []string{
		"x-should-retry",
		"Retry-After",
		"anthropic-ratelimit-unified-5h-status",
		"anthropic-ratelimit-requests-remaining",
		"x-request-id",
	} {
		if !isAllowedResponseHeader(h) {
			t.Errorf("expected response header %q to be forwarded", h)
		}
	}
	for _, blocked := range []string{"Set-Cookie", "Authorization", "X-Internal-Secret"} {
		if isAllowedResponseHeader(blocked) {
			t.Errorf("expected response header %q to be stripped", blocked)
		}
	}
}

func TestGatewayContractCapabilityRejectedTokens(t *testing.T) {
	cases := map[Feature]string{
		FeatureMidConversationSystem: "capability_rejected: mid_conv_system",
		FeatureAuthenticatedThinking: "capability_rejected: thinking_signature",
		FeatureStructuredOutput:      "capability_rejected: structured_outputs_unsupported",
		FeatureRequestReasoning:      "capability_rejected: effort_unsupported",
		FeatureImageInput:            "capability_rejected: image_block",
		FeatureDocumentInput:         "capability_rejected: document_block",
	}
	for f, want := range cases {
		got, ok := CapabilityRejectedToken(f)
		if !ok || got != want {
			t.Errorf("CapabilityRejectedToken(%s) = (%q, %v), want (%q, true)", f, got, ok, want)
		}
	}
	if got, ok := CapabilityRejectedToken(FeatureStopSequences); ok {
		t.Errorf("unexpected token for stop_sequences: %q", got)
	}
}

func TestGatewayContractCountTokensNotSupported(t *testing.T) {
	rec := httptest.NewRecorder()
	WriteCountTokensNotSupported(rec)
	if rec.Code != http.StatusNotImplemented {
		t.Fatalf("status = %d, want 501", rec.Code)
	}
	var doc struct {
		Type  string `json:"type"`
		Error struct {
			Type    string `json:"type"`
			Message string `json:"message"`
		} `json:"error"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &doc); err != nil {
		t.Fatal(err)
	}
	if doc.Type != "error" || doc.Error.Type != "not_supported" {
		t.Fatalf("unexpected body: %+v", doc)
	}
}
