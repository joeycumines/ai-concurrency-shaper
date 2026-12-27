package config

import (
	"fmt"

	"github.com/joeycumines/ai-concurrency-shaper/internal/proxy"
	"github.com/joeycumines/ai-concurrency-shaper/internal/transcode"
)

// usesGeminiSignatureStore identifies the wire dialects that carry tool-call
// thought signatures and restore them by call identity. Interactions replays
// its opaque signed steps directly.
func (p *Provider) usesGeminiSignatureStore(upstream transcode.UpstreamProtocol) bool {
	return upstream == transcode.UpstreamGemini ||
		(upstream == transcode.UpstreamChatCompletions && p.TranscodeChatReasoningReplay == "google_extra_content")
}

// validateDialectSettings checks the resolved presets and explicit routes, so
// an operator cannot configure replay behavior that no target can exercise.
func (p *Provider) validateDialectSettings(mappings []proxy.TranscodeMapping) error {
	var chat, messages, responses, continuation, signatures, messagesClient bool
	for _, mapping := range mappings {
		switch mapping.UpstreamProtocol {
		case transcode.UpstreamChatCompletions:
			chat = true
		case transcode.UpstreamMessages:
			messages = true
		case transcode.UpstreamResponses:
			responses = true
		case transcode.UpstreamGemini, transcode.UpstreamInteractions:
			continuation = true
		}
		signatures = signatures || p.usesGeminiSignatureStore(mapping.UpstreamProtocol)
		messagesClient = messagesClient || mapping.ClientProtocol == transcode.ClientMessages
	}
	for _, requirement := range []struct {
		flag        string
		set         bool
		target      bool
		description string
	}{
		{"-transcode-chat-reasoning-replay", p.TranscodeChatReasoningReplay != "" && p.TranscodeChatReasoningReplay != "off", chat, "a Chat upstream"},
		{"-transcode-anthropic-thinking-block-binding", p.TranscodeAnthropicBlockBinding != "" && p.TranscodeAnthropicBlockBinding != "off", messages, "a Messages upstream"},
		{"-transcode-anthropic-thinking-cascade", p.TranscodeAnthropicThinkingCascade != "", messages, "a Messages upstream"},
		{"-transcode-anthropic-ping-interval", p.TranscodeAnthropicPing != 0, messagesClient, "a transcoded Messages client"},
		{"-transcode-responses-reasoning-id-policy", p.TranscodeResponsesReasoningIDPolicy != "", responses, "a Responses upstream"},
		{"-transcode-responses-include-encrypted-reasoning", p.sectionSet("transcode-responses-include-encrypted-reasoning"), responses, "a Responses upstream"},
		{"-transcode-gemini-auto-continue", p.TranscodeGeminiAutoContinue, continuation, "a Gemini or Interactions upstream"},
		{"-transcode-gemini-max-continuations", p.sectionSet("transcode-gemini-max-continuations"), continuation, "a Gemini or Interactions upstream"},
		{"-transcode-gemini-signature-placeholder", p.TranscodeGeminiSignaturePlaceholder != "", signatures, "a Gemini or google_extra_content Chat upstream"},
		{"-transcode-gemini-signature-capacity", p.TranscodeSignatureCap != 0, signatures, "a Gemini or google_extra_content Chat upstream"},
		{"-transcode-gemini-signature-ttl", p.TranscodeSignatureTTL != 0, signatures, "a Gemini or google_extra_content Chat upstream"},
		{"-transcode-gemini-signature-max-bytes", p.TranscodeSignatureMaxBytes != 0, signatures, "a Gemini or google_extra_content Chat upstream"},
		{"-transcode-gemini-signature-max-entry-bytes", p.TranscodeSignatureMaxEntry != 0, signatures, "a Gemini or google_extra_content Chat upstream"},
	} {
		if requirement.set && !requirement.target {
			return fmt.Errorf("%s requires %s", requirement.flag, requirement.description)
		}
	}
	return nil
}
