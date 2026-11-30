package transcode

import (
	"encoding/json"
	"net/http"
)

// CapabilityRejectedToken maps a proxy-refused feature on a Messages client
// route to the stable `capability_rejected: <class>` token documented by the
// Claude Code gateway contract. Returning ok=false means no stable recovery
// token exists for the feature, so the proxy must never invent one.
func CapabilityRejectedToken(feature Feature) (string, bool) {
	switch feature {
	case FeatureMidConversationSystem:
		return "capability_rejected: mid_conv_system", true
	case FeatureAuthenticatedThinking:
		return "capability_rejected: thinking_signature", true
	case FeatureStructuredOutput:
		return "capability_rejected: structured_outputs_unsupported", true
	case FeatureRequestReasoning:
		return "capability_rejected: effort_unsupported", true
	case FeatureImageInput:
		return "capability_rejected: image_block", true
	case FeatureDocumentInput:
		return "capability_rejected: document_block", true
	default:
		return "", false
	}
}

// WriteCountTokensNotSupported answers POST /v1/messages/count_tokens on a
// transcoded route whose upstream has no token counter with the documented
// Anthropic 501 not_supported error envelope so Claude Code falls back cleanly.
func WriteCountTokensNotSupported(w http.ResponseWriter) {
	body, _ := json.Marshal(struct {
		Type  string `json:"type"`
		Error struct {
			Type    string `json:"type"`
			Message string `json:"message"`
		} `json:"error"`
	}{
		Type: "error",
		Error: struct {
			Type    string `json:"type"`
			Message string `json:"message"`
		}{
			Type:    "not_supported",
			Message: "token counting is not supported on this transcoded upstream",
		},
	})
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(http.StatusNotImplemented)
	_, _ = w.Write(body)
}
