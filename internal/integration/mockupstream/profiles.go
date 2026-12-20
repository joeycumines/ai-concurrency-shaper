package main

import "net/http"

// profileDef is one mounted upstream personality. The order of profiles is
// stable but carries no meaning beyond distinct signature identity bytes.
type profileDef struct {
	name     string
	protocol protoKind
	handle   func(*exchange)
	control  func(*profileState, http.ResponseWriter, *http.Request) bool
}

// profiles is the complete mounted set. Each profile serves its vendor
// protocol under /p/<name> with independent validation and emission.
var profiles = []profileDef{
	{name: "anthropic-fable-strict", protocol: protoMessages, handle: handleAnthropicFableStrict},
	{name: "anthropic-cohort-warn", protocol: protoMessages, handle: handleAnthropicCohortWarn},
	{name: "anthropic-oss-unsigned", protocol: protoMessages, handle: handleAnthropicOSSUnsigned},
	{name: "responses-openai-gpt62-strict", protocol: protoResponses, handle: handleResponsesGPT62Strict},
	{name: "responses-azure-stateless", protocol: protoResponses, handle: handleResponsesAzureStateless},
	{name: "responses-meta-include-required", protocol: protoResponses, handle: handleResponsesMetaIncludeRequired},
	{name: "responses-openresponses-vllm", protocol: protoResponses, handle: handleResponsesOpenResponsesVLLM},
	{name: "gemini-gc-strict-v4", protocol: protoGemini, handle: handleGeminiStrict},
	{name: "gemini-interactions-cloud", protocol: protoInteractions, handle: handleInteractionsCloud},
	{name: "gemini-interactions-developer", protocol: protoInteractions, handle: handleInteractionsDeveloper},
	{name: "chat-deepseek-kimi-strict", protocol: protoChat, handle: handleChatDeepseekKimiStrict},
	{name: "chat-vllm-modern", protocol: protoChat, handle: handleChatVLLMModern},
	{name: "chat-llamacpp-quirks", protocol: protoChat, handle: handleChatLlamaCPPQuirks},
	{name: "chat-gemini-openai-compat", protocol: protoChat, handle: handleChatGeminiOpenAICompat},
	{name: "chat-openrouter-details", protocol: protoChat, handle: handleChatOpenRouterDetails},
	{name: "chat-strict-openai-groq", protocol: protoChat, handle: handleChatStrictOpenAIGroq},
	{name: "codex-oauth", protocol: protoOAuth, handle: handleOAuth, control: handleOAuthControl},
	{name: "codex-subscription", protocol: protoCodex, handle: handleCodexSubscription},
	{name: "codex-subscription-nows", protocol: protoCodex, handle: handleCodexSubscriptionNoWebSocket},
}
