package transcode

// capabilityRejectedToken returns the Claude Code gateway-contract message for
// a feature this proxy refused, or ok=false when the contract names none. The
// client matches the whole message, drops the capability and retries, so a
// feature is listed only when that recovery removes the refused content.
func capabilityRejectedToken(feature Feature) (string, bool) {
	switch feature {
	case FeatureMidConversationSystem:
		return "capability_rejected: mid_conv_system", true
	case FeatureAuthenticatedThinking:
		return "capability_rejected: thinking_signature", true
	case FeatureStructuredOutput:
		return "capability_rejected: structured_outputs_unsupported", true
	case FeatureImageInput:
		return "capability_rejected: image_block", true
	case FeatureDocumentInput:
		return "capability_rejected: document_block", true
	default:
		return "", false
	}
}
