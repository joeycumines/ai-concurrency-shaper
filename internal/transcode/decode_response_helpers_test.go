package transcode

// DecodeGeminiResponse decodes a reply outside an exchange.
func DecodeGeminiResponse(body []byte, capabilities ChatCapabilities, policy LossPolicy, ids *ExchangeIDs, names *ToolNames) (CanonicalResponse, ConversionReport, error) {
	return decodeGeminiReply(body, &ExchangeContext{
		Capabilities: capabilities, LossPolicy: policy, IDs: ids, ToolNames: names,
	})
}

// DecodeMessagesResponse decodes a reply outside an exchange.
func DecodeMessagesResponse(body []byte, policy LossPolicy) (CanonicalResponse, ConversionReport, error) {
	return decodeMessagesResponse(body, &ExchangeContext{LossPolicy: policy})
}
