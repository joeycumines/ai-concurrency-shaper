package transcode

import "testing"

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
		FeatureImageInput:            "capability_rejected: image_block",
		FeatureDocumentInput:         "capability_rejected: document_block",
	}
	for f, want := range cases {
		got, ok := capabilityRejectedToken(f)
		if !ok || got != want {
			t.Errorf("capabilityRejectedToken(%s) = (%q, %v), want (%q, true)", f, got, ok, want)
		}
	}
	// request_reasoning covers the thinking budget as well as effort, so the
	// effort recovery would not remove what was refused.
	for _, f := range []Feature{FeatureStopSequences, FeatureRequestReasoning} {
		if got, ok := capabilityRejectedToken(f); ok {
			t.Errorf("unexpected token for %s: %q", f, got)
		}
	}
}
