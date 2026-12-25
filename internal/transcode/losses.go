package transcode

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"strings"

	"github.com/joeycumines/ai-concurrency-shaper/internal/transcode/wire"
)

// The granular loss registry. Every non-portable feature
// is gated by exactly one granular, direction-specific loss key; the
// registry below is the SINGLE source of truth for the CLI, the converters,
// and the runtime reporting. The legacy broad
// permission names that are NOT granular in their own right are REMOVED —
// the feature is unreleased, so there are no deprecated aliases and no
// startup expansion log. Names that
// survived as granular keys keep their string (e.g. reasoning_summary,
// image_input, top_k) with narrowed, single-semantic meaning. MIGRATION.md
// documents the old-to-new mapping for pre-release users.

// Feature names a semantic that is not portable between two dialects.
// Whether losing it is acceptable is decided by the LossPolicy in effect for
// the mapping.
type Feature string

// The granular loss keys. The order below is the canonical registry order
// used by the runtime reporting.
const (
	// PreviousResponseID covers the Responses previous_response_id request
	// field (and Responses-specific conversation-state references such as
	// item_reference input items): the target request cannot reproduce them.
	// Input item ids (the id of an easy message, a previous output message, a
	// function call, or a function call output) are also conversation-state
	// references; they cannot cross either and their unconditional drop is
	// noted observably rather than loss-gated.
	FeaturePreviousResponseID Feature = "previous_response_id"
	// RequestTopLogprobs covers the Responses top_logprobs request field.
	FeatureRequestTopLogprobs Feature = "request_top_logprobs"
	// RequestServiceTier covers the Responses service_tier request field.
	FeatureRequestServiceTier Feature = "request_service_tier"
	// RequestTruncation covers the Responses truncation request field.
	FeatureRequestTruncation Feature = "request_truncation"
	// MultipleSystemTurns covers multiple system turns that cannot be
	// expressed in the target's single system/instructions shape.
	FeatureMultipleSystemTurns Feature = "multiple_system_turns"
	// SystemNonTextContent covers non-text system prompt content that cannot
	// be expressed in the target's system/instructions shape.
	FeatureSystemNonTextContent Feature = "system_non_text_content"
	// MidConversationSystem covers system-channel turns that cannot keep
	// their position in a chat request: open-weights chat templates reject
	// any system-role message after index 0, including a second leading
	// one. Under this permission system-channel turns consolidate into one
	// leading system message (position/timing lost, content and authority
	// preserved). The MERGE of several system turns is a separate decision
	// under MultipleSystemTurns, filed identically by every target. The
	// system_anywhere chat capability restores positional rendering for
	// upstreams that accept system messages anywhere.
	FeatureMidConversationSystem Feature = "mid_conversation_system"
	// FeatureToolSchemaStrictness covers a source tool schema that carries
	// no strictness semantic (Messages tools have none). Responses function
	// tools require an explicit strict on the wire; when the source cannot
	// provide one, the conversion emits explicit strict:false (the
	// non-tightening value) only under this loss decision, and is rejected
	// under strict policy.
	FeatureToolSchemaStrictness Feature = "tool_schema_strictness"
	// ToolResultErrorStatus covers a tool result marked as an error
	// (Anthropic tool_result.is_error): the target dialects cannot carry the
	// error status, so it is rejected by default. A permissive policy may
	// encode the status into visible content only with the named
	// error_status_prefix encoding, which is reported.
	FeatureToolResultErrorStatus Feature = "tool_result_error_status"
	// ToolResultMultimodalContent covers multimodal tool-result content
	// (images, documents, mixed results) that a Chat tool message cannot
	// carry: rejected under strict policy, deterministically encoded as the
	// tool_result_json_envelope text under its own loss key when approved.
	FeatureToolResultMultimodalContent Feature = "tool_result_multimodal_content"
	// ToolResultTextJoin is the SANCTIONED-ENCODING note for a multi-part
	// all-text tool result rendered to a Chat tool message: the chat dialect
	// carries tool content as a single string, so multiple text parts are
	// joined with '\n'. Every content byte is preserved — the part
	// boundaries are structural metadata the target cannot carry — so the
	// join is recorded as a Note (a sanctioned encoding, never a
	// policy-gated loss and never silent
	// acceptance). Deliberately NOT in lossRegistry: it is not a loss, so
	// it is not policy-addressable via -transcode-allow-loss.
	FeatureToolResultTextJoin Feature = "tool_result_text_join"
	// The next four are notes about chat stream defects that have exactly one
	// reading, so they are absorbed; like the join above they are not losses.
	FeatureChatContentDuringToolCall Feature = "chat_content_during_tool_call"
	FeatureChatStreamToolIndex       Feature = "chat_stream_tool_index_missing"
	FeatureChatStreamObject          Feature = "chat_stream_object_missing"
	FeatureChatStreamIdentity        Feature = "chat_stream_identity_missing"
	// InteractionsTerminalSteps records complete output first supplied in the
	// terminal resource, after its streamed prefix has been reconciled.
	FeatureInteractionsTerminalSteps Feature = "interactions_terminal_steps"
	// AgentContextOutput and GeminiInlineText are notes too: the content keeps
	// its bytes and its authority in another shape.
	FeatureAgentContextOutput Feature = "agent_context_output"
	FeatureGeminiInlineText   Feature = "gemini_inline_text"
	// ChatContentOrder is a note: a chat message cannot order its text against
	// its tool calls.
	FeatureChatContentOrder Feature = "chat_content_order"
	// InvalidToolArguments is a note: every byte is kept.
	FeatureInvalidToolArguments Feature = "invalid_tool_arguments"
	// NamespaceReplayUndeclared covers replayed history whose function call
	// names a namespace the rendering exchange does not declare. The
	// qualifier stays on the canonical part (a Responses target carries it
	// natively, and continuity-retained history never passes through decode),
	// and each flattening renderer decides it for its own exchange: the
	// qualifier cannot be mapped, so the call is forwarded under its bare
	// child name, the only representation a flattening target can receive.
	// It is approved by default because a Codex auto-compaction request
	// declares no tools at all while replaying the thread's namespaced calls
	// (observed 2026-11-10), so the loss is normal client traffic; deny it
	// with -transcode-allow-loss !namespace_replay_undeclared (or withdraw
	// every default with -transcode-strict-defaults) to restore the strict
	// refusal. When the bare name IS owned by a surviving tool the conversion
	// is refused outright instead - a reinterpretation of client-sent history
	// is never a loss the operator can approve.
	FeatureNamespaceReplayUndeclared Feature = "namespace_replay_undeclared"
	// OutputItemBoundaries covers output item boundaries (and
	// conversation-state output items such as function_call_output) that the
	// target cannot reproduce: renderers may merge or drop items only under
	// this named loss.
	FeatureOutputItemBoundaries Feature = "output_item_boundaries"
	// OutputPhase covers an output message phase (commentary vs
	// final_answer), including the phase of a previous output message reused
	// as input: the target dialect has no phase, so the distinction is a
	// loss/reject decision.
	FeatureOutputPhase Feature = "output_phase"
	// UsageUnknown covers a source that provided no token usage at all: the
	// required target usage cannot be reproduced.
	FeatureUsageUnknown Feature = "usage_unknown"
	// ReportOverflow is the aggregated note recorded when the conversion
	// report reaches its entry bound: further entries are dropped (their
	// count tracked on the report), and the exchange completes — report
	// saturation is an observability fact, never an exchange failure
	// (the report-overflow bound).
	FeatureReportOverflow Feature = "report_overflow"
	// UsageTotalMismatch covers a source whose usage totals are
	// arithmetically inconsistent (total_tokens != input + output). Real
	// gateways emit such totals routinely (cache/reasoning accounting the
	// proxy cannot see, gateway-side rounding); the EMITTED values are
	// relayed with the mismatch recorded — the check is observability, never
	// an exchange failure (operator-observed 2026-09-08: a gateway total
	// 293640 against a 293360 + 221 component sum on a 293K-token exchange
	// failed the client, which retried 8 times).
	FeatureUsageTotalMismatch Feature = "usage_total_mismatch"
	// UsageTotalDerived covers a source usage tail that omitted exactly one
	// of prompt/completion/total: the missing total is derived from the two
	// present values (never defaulted to zero) and the derivation is
	// recorded so it stays observable. Two or more missing totals cannot be
	// derived and remain a typed upstream wire error.
	FeatureUsageTotalDerived Feature = "usage_total_derived"
	// UsageTotalMerged covers a repeated terminal frame whose accounting
	// REPLACES the totals already recorded, rather than completing a missing
	// one. It is a distinct event and gets a distinct key: operators grep the
	// feature name, and filing a merge under "derived" would make the two
	// indistinguishable in the per-request log. Deliberately NOT in
	// lossRegistry - it is not a loss, so it is not policy-addressable.
	FeatureUsageTotalMerged Feature = "usage_total_merged"
	// ImageDetailOriginal covers the Responses-only image detail value
	// "original": the Chat dialect defines only auto|low|high, so the value
	// is mapped to "high" (the closest truthful semantic — the full-fidelity
	// request), never forwarded unvalidated. The CLIENT asked for the
	// fidelity, so the downgrade is a POLICY-GATED loss (report.Lose), not an
	// ungated note: only the operator can refuse it. It is in
	// defaultTranscodeLosses, so a default deployment keeps working.
	FeatureImageDetailOriginal Feature = "image_detail_original"
	// ImageDetailInvented covers an image rendered with a detail value the
	// SOURCE dialect could not express (the Anthropic Messages image block
	// has no detail field at all), where the proxy chooses the documented
	// "auto" default: the invention is recorded as an ungated note so it is
	// never mistaken for a client-requested value.
	FeatureImageDetailInvented Feature = "image_detail_invented"
	// UsageCacheReadUnknown covers a source that provided no cache-read
	// token breakdown.
	FeatureUsageCacheReadUnknown Feature = "usage_cache_read_unknown"
	// UsageCacheWriteUnknown covers a source that provided no cache-write
	// token breakdown.
	FeatureUsageCacheWriteUnknown Feature = "usage_cache_write_unknown"
	// UsageReasoningUnknown covers a source that provided no reasoning-token
	// breakdown.
	FeatureUsageReasoningUnknown Feature = "usage_reasoning_unknown"
	// UsageCacheExceedsInput covers a source whose cached breakdown exceeds
	// the input total: the cached components are clamped to the input total so
	// the rendered usage stays arithmetically valid (an upstream whose usage
	// is arithmetically inconsistent is a subject-to-change provider value,
	// never an exchange failure).
	FeatureUsageCacheExceedsInput Feature = "usage_cache_exceeds_input"
	// UsageNegativeCounts covers a source reporting negative token counts:
	// each negative count is clamped to zero so the rendered usage stays
	// nonnegative (the same subject-to-change provider value rule).
	FeatureUsageNegativeCounts Feature = "usage_negative_counts"
	// ProviderReasoningText covers provider reasoning text in a RESPONSE —
	// the Chat provider extension spelled `reasoning` (OpenRouter style) or
	// `reasoning_content` (the DeepSeek/Qwen convention real open-weights
	// gateways stream) — that cannot be reproduced in the target: it may map
	// only to ordinary text, an approved loss, or a rejection. Request-side
	// reasoning controls are a separate semantic — see RequestReasoning —
	// and must never reuse this key.
	FeatureProviderReasoningText Feature = "provider_reasoning_text"
	// RequestReasoning covers request-side reasoning controls — the Anthropic
	// Messages thinking budget (an explicit enabled budget_tokens), its display
	// preference and between_tools setting, and the Responses
	// reasoning.effort — that the target request cannot reproduce.
	// It is deliberately distinct from ProviderReasoningText: an operator
	// must never have to approve losing response reasoning text just to
	// strip a request knob, or vice versa.
	FeatureRequestReasoning Feature = "request_reasoning"
	// ReasoningSummary covers reasoning summaries (Responses reasoning
	// output and the request-side reasoning.summary style) that cannot be
	// reproduced in the target.
	FeatureReasoningSummary Feature = "reasoning_summary"
	// ToolResultJSONEnvelope covers the sanctioned deterministic encoding of
	// multimodal tool results as a JSON text envelope inside a Chat tool
	// message (transcode_version 1).
	FeatureToolResultJSONEnvelope Feature = "tool_result_json_envelope"

	// The remaining keys name single, specific semantics that the granular
	// split above does not cover; they are granular in their own right.
	//
	// DeveloperRole covers a developer-role message that the target cannot
	// express distinctly.
	FeatureDeveloperRole Feature = "developer_role"
	// StructuredOutput covers a structured-output format that the target
	// cannot reproduce.
	FeatureStructuredOutput Feature = "structured_output"
	// StructuredOutputStrictness covers a dialect-enforced structured-output
	// schema (from Messages, Gemini, or Interactions) whose JSON Schema uses
	// constructs outside OpenAI's strict:true subset (such as optional
	// properties omitted from required or omitted additionalProperties:false).
	// OpenAI targets without ExtendedStructuredOutputs emit strict:false
	// with the schema bytes untouched under this loss decision, and reject
	// under strict policy.
	FeatureStructuredOutputStrictness Feature = "structured_output_strictness"
	// VacuousSchemaBounds records removal of tool-schema bounds admitting
	// every finite float64 (a note within that numeric domain, never a loss).
	FeatureVacuousSchemaBounds Feature = "vacuous_schema_bounds"
	// ToolSchemaEnumSize covers the truncation of an oversized tool-schema
	// enum (more than 250 values AND a combined string length over 15000
	// characters, the OpenAI-side limit some chat providers enforce) to
	// the longest prefix within that conditional limit. Truncation is applied
	// only when it narrows the complete schema: a policy-gated loss (default-approved
	// for the providers that reject the oversized form), rejected under
	// strict policy.
	FeatureToolSchemaEnumSize Feature = "tool_schema_enum_size"
	// Metadata covers request metadata that the configured chat provider
	// does not accept (the metadata capability is withdrawn).
	FeatureMetadata Feature = "metadata"
	// ParallelToolCalls covers the parallel-tool-calls setting that the
	// target cannot reproduce.
	FeatureParallelToolCalls Feature = "parallel_tool_calls"
	// StopSequences covers stop sequences that the target cannot reproduce.
	FeatureStopSequences Feature = "stop_sequences"
	// ImageInput covers image input that the target cannot reproduce.
	FeatureImageInput Feature = "image_input"
	// DocumentInput covers document input that the target cannot reproduce.
	FeatureDocumentInput Feature = "document_input"
	// AuthenticatedThinking covers Anthropic authenticated thinking blocks
	// (thinking + signature, redacted_thinking): they may only pass through
	// unchanged to the same protocol; crossing protocols is a loss/reject
	// decision.
	FeatureAuthenticatedThinking Feature = "authenticated_thinking"
	// TopK covers the top_k setting that the target cannot reproduce.
	FeatureTopK Feature = "top_k"
	// UnsupportedEnvelopeVersion covers a reasoning envelope written in a
	// version this proxy does not know: it cannot be opened, and replaying it
	// blind would hand the upstream a foreign token. Strict by default.
	FeatureUnsupportedEnvelopeVersion Feature = "unsupported_envelope_version"
	// ReasoningPrincipalMismatch covers an authentic reasoning envelope
	// sealed for a different caller: the artifact is dropped for this
	// request only. Default-approved for zero-config compatibility; deny it
	// with -transcode-allow-loss '!reasoning_principal_mismatch' for
	// fail-closed cross-tenant rejection.
	FeatureReasoningPrincipalMismatch Feature = "reasoning_principal_mismatch"
	// ResponsesCompactionTrigger covers a client's remote-compaction trigger
	// item, which no other dialect can express. Default-approved so Codex
	// keeps working against other upstreams.
	FeatureResponsesCompactionTrigger Feature = "responses_compaction_trigger"
	// ResponsesConfigurationUpdate covers a mid-conversation reasoning/text
	// configuration change. Default-approved.
	FeatureResponsesConfigurationUpdate Feature = "responses_configuration_update"
	// SubscriptionRequestControls covers Responses request controls the
	// ChatGPT subscription backend does not accept on its stateless
	// streaming surface (max output tokens, temperature, top-p,
	// top-logprobs, truncation, metadata, prompt cache retention): they are
	// dropped observably and the model's own limits apply. Default-approved
	// for compatibility; deny with
	// -transcode-allow-loss '!subscription_request_controls'.
	FeatureSubscriptionRequestControls Feature = "subscription_request_controls"
	// ProfileRouting is the Note-only key recorded when a profile name
	// resolves through the profile map: a collapse onto a different tier
	// than the profile requested, or a fallback to the provider default
	// model because the profile's model is unmapped. It is never a
	// policy-gated loss — the Note is the observability contract that the
	// profile was not silently forwarded as an unknown upstream model.
	FeatureProfileRouting Feature = "profile_routing"
	// MultiAgentPriming is the Note-only key recorded when the
	// multi-agent protocol reminder is injected into the leading system
	// turn. It is never a policy-gated loss — the Note is the
	// observability contract that the reminder was applied, so the
	// client's own instructions stay byte-identical and the injection is
	// visible in the per-request log.
	FeatureMultiAgentPriming Feature = "multi_agent_priming"
	// Logprobs covers response token log-probabilities that the client
	// dialects cannot reproduce.
	FeatureLogprobs Feature = "logprobs"
	// ResponsesControls covers the Responses envelope controls that are
	// tolerated observably. Request-side, include and client_metadata are
	// noted (sanctioned encodings) and prompt_cache_key is dropped under
	// this permission, and user and store are dropped under it when the
	// target models neither field (Gemini and Messages; Chat renders both);
	// the conversation-state request controls (background,
	// max_tool_calls, prompt, safety_identifier, status) are typed
	// unsupported-feature errors under every policy — this key cannot
	// un-gate them. Response-side, Responses envelope
	// controls echoed on an upstream response (background, max_tool_calls,
	// prompt, prompt_cache_key, safety_identifier) are dropped under this
	// permission.
	FeatureResponsesControls Feature = "responses_controls"
	// AnthropicControls covers the Anthropic Messages client-side envelope
	// controls: context_management, which directs server-side trimming, and
	// every member of output_config but its format. An approved loss drops them
	// observably.
	FeatureAnthropicControls Feature = "anthropic_controls"
	// AnthropicSafeguards covers the server-side safety classifiers a Messages
	// client requests (for example dangerous tool use) with its own opaque
	// context. Only the Anthropic API can run them, so a transcoded target
	// drops them observably.
	FeatureAnthropicSafeguards Feature = "anthropic_safeguards"
	// AnthropicToolChanges covers mid-conversation tool changes and replayed
	// MCP listings. A custom definition is hoisted into the global tool list;
	// its timing and any schema supersession are recorded together as a Note.
	// A changed definition also requires an approved loss before replacing
	// the earlier definition; strict policy refuses that supersession.
	// Withdrawals, references and a client's replayed MCP listing cannot be
	// reproduced and are policy-gated losses. An upstream response listing is
	// a Note. The permission is default-approved for client compatibility and
	// deniable with -transcode-allow-loss '!anthropic_tool_changes'.
	FeatureAnthropicToolChanges Feature = "anthropic_tool_changes"
	// RequestCitations covers request citations on text content blocks (e.g.
	// Anthropic Messages citations from earlier turns, web search, or documents)
	// that the target request cannot reproduce natively: an approved loss
	// drops the citations structure observably while preserving the text
	// content losslessly.
	FeatureRequestCitations Feature = "request_citations"
	// BuiltinTools covers Responses built-in tools (web_search, file_search,
	// code_interpreter, computer_use, and other non-function tool types) that
	// a chat request cannot express: an approved loss drops them from the
	// upstream request, a rejection refuses the request.
	FeatureBuiltinTools Feature = "builtin_tools"
	// AnthropicServerTools covers Anthropic Messages server-side tools and
	// server-executed REQUEST content (type-discriminated tools[]
	// definitions such as web_search_20250305, and server_tool_use /
	// web_search_tool_result / code_execution blocks replayed in a
	// request): a chat upstream executes no server tools, so an approved
	// loss drops them observably and a rejection refuses the request.
	// Approved by default (like builtin_tools): Claude Code sends
	// provider-defined tools automatically — the advisor tool rides on
	// every request under its beta — so a strict refusal would break
	// ordinary flagship-client traffic; deny with
	// -transcode-allow-loss '!anthropic_server_tools'. Server-executed
	// content on the RESPONSE surface is the separate
	// AnthropicServerToolOutput key. Client-side tools that happen to
	// arrive under a server spelling (mcp_tool_use / mcp_tool_result,
	// which carry the same fields as tool_use / tool_result) map 1:1 and
	// never touch either key.
	FeatureAnthropicServerTools Feature = "anthropic_server_tools"
	// AnthropicServerToolOutput is the response-side twin of
	// AnthropicServerTools: server-executed content an upstream Messages
	// response carries (server_tool_use, web_search_tool_result,
	// code_execution(+result) and container_upload blocks) that the
	// client dialect cannot reproduce. It is deliberately distinct from
	// the request-side key: approving the advisor-tool definition drop
	// must never silently approve losing upstream response content, so
	// the response side stays strict until named. Client-side
	// mcp_tool_use / mcp_tool_result blocks never touch either key: they
	// map 1:1 onto tool_use / tool_result.
	FeatureAnthropicServerToolOutput Feature = "anthropic_server_tool_output"
	// ResponseServiceTier covers the upstream chat service tier ACTUALLY
	// SERVED (distinct from the requested tier): the client dialects cannot
	// represent the tier served.
	FeatureResponseServiceTier Feature = "response_service_tier"
	// LegacyFunctionCall covers the legacy non-tool_calls function_call
	// spelling on upstream chat responses (message.function_call and
	// delta.function_call): the single invocation maps to one canonical
	// tool call with a synthesized id derived from the response id, recorded
	// as an ungated note naming the source.
	FeatureLegacyFunctionCall Feature = "legacy_function_call"
	// GeminiGenerationControls covers Gemini generation controls with no
	// counterpart in the target request: penalties, seed, logprobs, media
	// resolution, affective dialog, and enhanced civic answers.
	FeatureGeminiGenerationControls Feature = "gemini_generation_controls"
	// GeminiSafetySettings covers Gemini request safety settings: the target
	// applies its own safety policy, so the client's thresholds are dropped.
	FeatureGeminiSafetySettings Feature = "gemini_safety_settings"
	// GeminiRequestControls covers Gemini request controls the target cannot
	// honor: store, labels, and serviceTier.
	FeatureGeminiRequestControls Feature = "gemini_request_controls"
	// GeminiThoughtSignature covers Gemini thought material: thought summary
	// parts and thought signatures cannot be replayed to another provider.
	FeatureGeminiThoughtSignature Feature = "gemini_thought_signature"
	// GeminiPartMetadata covers per-part Gemini metadata (mediaResolution,
	// mediaProcessing, partMetadata) that the target cannot carry.
	FeatureGeminiPartMetadata Feature = "gemini_part_metadata"
	// GeminiProviderTools covers Gemini provider-executed tools (code
	// execution, search, URL context, maps, computer use, MCP servers,
	// retrieval). Dropping them changes what the model can do, so the loss is
	// not a default.
	FeatureGeminiProviderTools Feature = "gemini_provider_tools"
	// ClientQuery covers a client query parameter the target cannot express:
	// it is dropped and logged. Both the Gemini/Interactions targets (which
	// map no client query at all) and the Anthropic `beta` selector on a
	// non-Messages target report it.
	FeatureClientQuery Feature = "client_query"
	// GeminiThoughtSignaturePlaceholder covers the documented
	// skip_thought_signature_validator placeholder sent on the first
	// functionCall of a current-turn model content that has no stored
	// thought signature.
	FeatureGeminiThoughtSignaturePlaceholder Feature = "gemini_thought_signature_placeholder"
	// GeminiCandidateCollapse covers a multi-candidate Gemini response, of
	// which only the lowest-index candidate can be represented.
	FeatureGeminiCandidateCollapse Feature = "gemini_candidate_collapse"
	// GeminiSafetyMetadata covers Gemini safety ratings (prompt feedback and
	// candidate) that the target response cannot reproduce.
	FeatureGeminiSafetyMetadata Feature = "gemini_safety_metadata"
	// GeminiGroundingMetadata covers Gemini citation/grounding/url-context
	// metadata that the target response cannot reproduce.
	FeatureGeminiGroundingMetadata Feature = "gemini_grounding_metadata"
	// GeminiUsageBreakdown covers Gemini usage details the target response
	// cannot reproduce: per-modality token breakdowns and the candidate
	// token count.
	FeatureGeminiUsageBreakdown Feature = "gemini_usage_breakdown"
	// GeminiResponseThoughtSignature covers a thought signature attached to
	// a non-function-call part of a Gemini response, which the target
	// response cannot reproduce.
	FeatureGeminiResponseThoughtSignature Feature = "gemini_response_thought_signature"
	// GeminiModelStatus covers the Gemini modelStatus lifecycle/retirement
	// member, which the target response cannot reproduce.
	FeatureGeminiModelStatus Feature = "gemini_model_status"
	// GeminiToolStrictness covers a per-tool strict flag: Gemini enforces
	// schemas only in VALIDATED function-calling mode, which also changes
	// tool-choice semantics, so per-tool strictness cannot be reproduced.
	FeatureGeminiToolStrictness Feature = "gemini_tool_strictness"
	// GeminiImageDetail covers a per-image detail control (e.g. high/low)
	// that Gemini has no equivalent for.
	FeatureGeminiImageDetail Feature = "gemini_image_detail"
	// MissingStreamSentinel covers an upstream chat stream that ended after
	// a finishing chunk without the [DONE] sentinel: the completion is
	// released on EOF (the refusal cannot be reported as a truncated
	// exchange when every semantic terminal already arrived) and the quirk
	// is recorded as an ungated note so it stays observable.
	FeatureMissingStreamSentinel Feature = "missing_stream_sentinel"
	// MissingEventName covers an upstream Responses stream whose SSE frames
	// omit the event: name: the SSE event field is optional and the JSON
	// type is the authoritative discriminator, so the event is routed by
	// its decoded type and the provider quirk is recorded as an ungated
	// note. A PRESENT name that disagrees with the JSON type stays a wire
	// error.
	//
	// Registered, so the key carries a documented description and the
	// reachability oracle covers it, but it is RECORDED through report.Note:
	// it is a sanctioned encoding, never a policy decision, so no policy -
	// not even one that names it - can suppress it. Note-only siblings that
	// are not registered at all (usage_total_merged, profile_routing,
	// multi_agent_priming) have no operator-facing name by design.
	FeatureMissingEventName Feature = "missing_event_name"
	// ProviderAudioTranscript covers upstream chat audio output whose
	// transcript is mapped to ordinary text: the client dialects have no
	// audio output field, so the transcript is the only honest text
	// rendering. Recorded as a Note (sanctioned encoding, never a policy
	// decision), mirroring FeatureProviderReasoningText.
	FeatureProviderAudioTranscript Feature = "provider_audio_transcript"
	// ProviderAudioData covers the base64 audio data of an upstream chat
	// audio output: no client dialect can reproduce it, so it is an
	// approved loss or a rejection under the strict policy — never
	// silently dropped.
	FeatureProviderAudioData Feature = "provider_audio_data"
)

const toolSchemaEnumTruncateDetail = "an enum over the upstream's size limit (more than 250 values and a combined string length over 15000 characters) is truncated to the longest prefix satisfying that rule; dropped values become unselectable"

// lossEntry pairs a loss key with the description used by the per-request log
// and the startup summary. The registry order is canonical.
type lossEntry struct {
	Key         Feature
	Description string
}

// lossRegistry is the ordered granular registry — the single source for the
// CLI, the converters and the runtime reporting.
var lossRegistry = []lossEntry{
	{FeaturePreviousResponseID, "the Responses previous_response_id request field and item_reference conversation-state references cannot be reproduced in the target request; input item ids are also conversation-state references and their unconditional drop is noted observably"},
	{FeatureRequestTopLogprobs, "the Responses top_logprobs request field cannot be reproduced in the target request"},
	{FeatureRequestServiceTier, "the Responses service_tier request field cannot be reproduced in the target request"},
	{FeatureRequestTruncation, "the Responses truncation request field cannot be reproduced in the target request"},
	{FeatureMultipleSystemTurns, "multiple system turns cannot keep their TURN BOUNDARY in the target's single system/instructions shape: the text joins in order and every byte survives, but no dialect models more than one system turn, so the boundary is what is lost"},
	{FeatureSystemNonTextContent, "non-text system prompt content cannot be expressed in the target's system/instructions shape"},
	{FeatureMidConversationSystem, "mid-conversation system turns cannot keep their position in the target request; under this permission system-channel turns consolidate into the leading system field (position/timing lost, content and authority preserved). The decision is filed by every request renderer, and the merge of several system turns is the separate multiple_system_turns decision"},
	{FeatureToolSchemaStrictness, "the source tool schema has no strictness semantic; the Responses function-tool contract requires explicit strict, emitted as strict:false under this permission"},
	{FeatureToolResultErrorStatus, "the tool result error status cannot be reproduced in the target; the permissive encoding is the visible error_status_prefix text"},
	{FeatureToolResultMultimodalContent, "multimodal tool-result content cannot be carried by a Chat tool message; under this permission it is encoded as the tool_result_json_envelope text"},
	{FeatureNamespaceReplayUndeclared, "replayed function_call history names a namespace the rendering exchange does not declare for that name; the qualifier cannot be mapped to a flattening target, so the call is forwarded under its bare child name and may be unresolvable there. A target that carries the qualifier natively receives it unchanged, so no loss occurs there"},
	{FeatureOutputItemBoundaries, "output item boundaries and conversation-state output items (function_call_output) cannot be reproduced in the target"},
	{FeatureOutputPhase, "the output message phase (commentary vs final_answer) cannot be reproduced in the target"},
	{FeatureMissingStreamSentinel, "the upstream chat stream ended after a finishing chunk without the [DONE] sentinel; the completion was released on EOF and the provider quirk recorded"},
	{FeatureMissingEventName, "the upstream Responses stream omitted the SSE event: name; the event was routed by its JSON type and the provider quirk recorded"},
	{FeatureProviderAudioTranscript, "upstream chat audio output transcript mapped to ordinary text (provider_audio_transcript encoding)"},
	{FeatureProviderAudioData, "upstream chat audio output data cannot be reproduced in the target"},
	{FeatureUsageUnknown, "the source provided no token usage; the required target usage cannot be reproduced"},
	{FeatureUsageTotalMismatch, "the source usage totals are arithmetically inconsistent (total_tokens != input + output); the emitted values are relayed with the mismatch recorded (the note names the emitted counts and, where a clamp corrected a component, the source numbers)"},
	{FeatureUsageTotalDerived, "the source usage omitted exactly one total; it was derived from the two present values (never defaulted to zero) and the derivation recorded"},
	{FeatureImageDetailOriginal, "the Responses-only image detail value original has no Chat equivalent; it was mapped to high (the full-fidelity request) and the mapping recorded"},
	{FeatureImageDetailInvented, "the source dialect has no image detail field; the proxy chose the documented auto default and recorded the invention"},
	{FeatureReportOverflow, "the conversion report reached its entry bound; further entries are aggregated into this note (observability saturation, never an exchange failure)"},
	{FeatureUsageCacheReadUnknown, "the source provided no cache-read token breakdown; the required target usage breakdown cannot be reproduced"},
	{FeatureUsageCacheWriteUnknown, "the source provided no cache-write token breakdown; the required target usage breakdown cannot be reproduced"},
	{FeatureUsageReasoningUnknown, "the source provided no reasoning-token breakdown; the required target usage breakdown cannot be reproduced"},
	{FeatureUsageCacheExceedsInput, "the source usage's cached breakdown exceeds the input total; the cached components are clamped to the input total (the note names the source numbers) so the rendered usage stays arithmetically valid"},
	{FeatureUsageNegativeCounts, "the source usage reports negative token counts; each negative count is clamped to zero (the note names the source numbers) so the rendered usage stays nonnegative"},
	{FeatureProviderReasoningText, "provider reasoning text in a RESPONSE (the chat extension spelled `reasoning` or, in the DeepSeek/Qwen convention real open-weights gateways emit, `reasoning_content`) cannot be reproduced in the target; it may map only to ordinary text, an approved loss, or a rejection (request-side reasoning controls are the separate request_reasoning key)"},
	{FeatureRequestReasoning, "request-side reasoning controls (the Anthropic thinking budget, display preference, and between_tools setting, and the Responses reasoning.effort) cannot be reproduced in the target request; a control that merely delegates the decision to the model (adaptive) is a Note, because the target's default already satisfies it"},
	{FeatureReasoningSummary, "reasoning summaries (output and request-side summary style) cannot be reproduced in the target"},
	{FeatureToolResultJSONEnvelope, "multimodal tool results are encoded as the deterministic transcode JSON text envelope (transcode_version 1) inside a Chat tool message"},
	{FeatureDeveloperRole, "the developer-role distinction cannot be reproduced in the target"},
	{FeatureStructuredOutput, "the structured-output format cannot be reproduced in the target"},
	{FeatureStructuredOutputStrictness, "the structured-output schema uses constructs outside OpenAI strict mode (such as optional properties or open objects); targets without extended_structured_outputs emit strict:false with the schema unchanged under this permission; an explicit client strict:true forwards verbatim and is noted when its schema is outside the subset"},
	{FeatureVacuousSchemaBounds, "tool schema numeric bounds admitting every finite float64 are removed for a chat provider that rejects them"},
	{FeatureToolSchemaEnumSize, toolSchemaEnumTruncateDetail},
	{FeatureMetadata, "request metadata is not forwarded because the target provider does not accept it"},
	{FeatureParallelToolCalls, "the parallel-tool-calls setting cannot be reproduced in the target"},
	{FeatureStopSequences, "stop sequences cannot be reproduced in the target"},
	{FeatureImageInput, "image input cannot be reproduced in the target"},
	{FeatureDocumentInput, "document input cannot be reproduced in the target"},
	{FeatureAuthenticatedThinking, "provider-authenticated thinking (Anthropic thinking blocks, Responses reasoning items) cannot be reproduced in any target request: the canonical IR records no position for them, so no renderer can put them back, and an approved loss drops them observably while the strict policy refuses"},
	{FeatureUnsupportedEnvelopeVersion, "a reasoning envelope carries an envelope version this proxy does not know; it is dropped observably (the strict policy refuses, which is the default)"},
	{FeatureReasoningPrincipalMismatch, "an authentic reasoning envelope was sealed for a different caller; it is dropped for this request only (approved by default, deniable for fail-closed cross-tenant rejection)"},
	{FeatureResponsesCompactionTrigger, "a Responses compaction trigger has no representation in the target request; the target compacts on its own policy (approved by default so Codex keeps working)"},
	{FeatureResponsesConfigurationUpdate, "a mid-conversation reasoning/text configuration update cannot be applied by the target request (approved by default)"},
	{FeatureSubscriptionRequestControls, "a Responses request control the ChatGPT subscription backend does not accept on its stateless streaming surface was dropped (max output tokens, temperature, top-p, top-logprobs, truncation, metadata or prompt cache retention); the model's own limits and defaults apply"},
	{FeatureTopK, "the top_k setting cannot be reproduced in the target"},
	{FeatureLogprobs, "token log-probabilities in an upstream RESPONSE cannot be reproduced in the target response (the response-side key; replayed log-probabilities on a request are relayed provider metadata and are noted under request_logprobs_replay instead)"},
	{FeatureResponsesControls, "the Responses envelope controls that are tolerated observably: include and client_metadata are noted, prompt_cache_key is dropped, and user and store are dropped on a target that models neither (Chat renders both), all under this permission, and Responses envelope controls echoed on an upstream response are dropped under this permission; the request-side conversation-state controls (background, max_tool_calls, prompt, safety_identifier, status) remain typed unsupported-feature errors under every policy"},
	{FeatureAnthropicControls, "the Anthropic Messages client-side envelope controls (context_management, and output_config other than its format) have no representation in the target request; an approved loss drops them observably"},
	{FeatureAnthropicSafeguards, "the server-side safeguard classifiers a Messages client requests cannot run on the target; an approved loss drops them observably"},
	{FeatureRequestCitations, "request citations on text blocks cannot be reproduced in the target request"},
	{FeatureAnthropicToolChanges, "Anthropic mid-conversation tool changes use a global tool list: new and unchanged definitions are hoisted with a timing Note; changed definitions also require a policy-gated loss and their Note explains supersession; withdrawals, references and replayed MCP listings are policy-gated losses, while upstream response listings produce a Note"},
	{FeatureBuiltinTools, "Responses built-in tools (web_search, file_search, code_interpreter, computer_use, and other non-function tool types) cannot be reproduced in a chat request; an approved loss drops them, and a tool_choice the drop leaves dangling is reconciled (auto drops with a note, required and named references reject)"},
	{FeatureAnthropicServerTools, "Anthropic Messages server-side tools and server-executed request content (type-discriminated tools[] definitions such as the advisor tool, server_tool_use / web_search_tool_result / code_execution blocks, container_upload references) cannot be reproduced in a chat request; an approved loss drops them observably"},
	{FeatureAnthropicServerToolOutput, "Anthropic Messages server-executed response content (server_tool_use / web_search_tool_result / code_execution(+result) blocks, container_upload references) returned by an upstream cannot be reproduced in the client dialect; an approved loss drops it observably while the strict policy refuses the exchange"},
	{FeatureResponseServiceTier, "the upstream service tier actually served cannot be reproduced in the target"},
	{FeatureLegacyFunctionCall, "the upstream chat response uses the legacy non-tool_calls function_call spelling; the single invocation maps to one canonical tool call with a synthesized id derived from the response id (the note names the synthesis)"},
	{FeatureGeminiGenerationControls, "Gemini generation controls (frequency and presence penalties, seed, logprobs, media resolution, affective dialog, enhanced civic answers) cannot be reproduced in the target request"},
	{FeatureGeminiSafetySettings, "Gemini request safety settings cannot be reproduced in the target, which applies its own safety policy"},
	{FeatureGeminiRequestControls, "the Gemini request controls store, labels, and serviceTier cannot be reproduced in the target request"},
	{FeatureGeminiThoughtSignature, "Gemini thought summaries and thought signatures cannot be replayed to another provider and are dropped"},
	{FeatureGeminiPartMetadata, "Gemini per-part metadata (mediaResolution, mediaProcessing, partMetadata) cannot be reproduced in the target request"},
	{FeatureGeminiProviderTools, "Gemini provider-executed tools (code execution, search, URL context, maps, computer use, MCP servers, retrieval) cannot be reproduced and dropping them changes what the model can do"},
	{FeatureClientQuery, "a client query parameter with no mapping to the target API is not forwarded"},
	{FeatureGeminiThoughtSignaturePlaceholder, "no stored thought signature exists for this function call, so the documented skip_thought_signature_validator placeholder is sent to Gemini"},
	{FeatureGeminiCandidateCollapse, "the Gemini response carried multiple candidates and only the lowest index can be represented in the target response"},
	{FeatureGeminiSafetyMetadata, "Gemini safety ratings (prompt feedback and per-candidate) cannot be reproduced in the target response"},
	{FeatureGeminiGroundingMetadata, "Gemini citation/grounding/url-context metadata cannot be reproduced in the target response"},
	{FeatureGeminiUsageBreakdown, "Gemini usage details the target response cannot reproduce (per-modality token breakdowns, candidate token count)"},
	{FeatureGeminiResponseThoughtSignature, "a thought signature on a non-function-call Gemini response part cannot be reproduced in the target response"},
	{FeatureGeminiModelStatus, "the Gemini modelStatus (lifecycle stage/retirement) cannot be reproduced in the target response"},
	{FeatureGeminiToolStrictness, "a per-tool strict flag cannot be reproduced: Gemini enforces schemas only in VALIDATED function-calling mode, which also changes tool-choice semantics"},
	{FeatureGeminiImageDetail, "a per-image detail control (e.g. high/low) has no Gemini equivalent"},
}

// allLossKeys returns the set of every registered loss key.
func allLossKeys() map[Feature]struct{} {
	keys := RegisteredLossKeys()
	known := make(map[Feature]struct{}, len(keys))
	for _, key := range keys {
		known[key] = struct{}{}
	}
	return known
}

// LossKeyDescription returns the documented description of a loss key, or ""
// when the key is not registered.
func LossKeyDescription(feature Feature) string {
	for _, entry := range lossRegistry {
		if entry.Key == feature {
			return entry.Description
		}
	}
	return ""
}

// RegisteredLossKeys returns the canonical ordered loss keys.
func RegisteredLossKeys() []Feature {
	keys := make([]Feature, 0, len(lossRegistry))
	for _, entry := range lossRegistry {
		keys = append(keys, entry.Key)
	}
	return keys
}

// LossPolicy decides whether a non-portable feature may be dropped during a
// conversion. The zero value (nil map) is the strictest policy: no loss is
// allowed and every non-portable feature produces an error.
type LossPolicy struct {
	Allowed map[Feature]struct{}
}

// StrictLossPolicy returns a policy that allows no losses.
func StrictLossPolicy() LossPolicy {
	return LossPolicy{Allowed: make(map[Feature]struct{})}
}

// ParseLossFeatures parses comma- or space-separated feature names into a
// map for a LossPolicy, rejecting unknown names.
// Only the granular registry names are accepted; the legacy broad names are
// removed, not aliased.
func ParseLossFeatures(names ...string) (map[Feature]struct{}, error) {
	known := allLossKeys()
	allowed := make(map[Feature]struct{})
	for _, name := range names {
		for _, part := range strings.FieldsFunc(name, func(r rune) bool {
			return r == ',' || r == ' '
		}) {
			feature := Feature(part)
			if _, ok := known[feature]; !ok {
				return nil, fmt.Errorf("unknown loss feature %q", part)
			}
			allowed[feature] = struct{}{}
		}
	}
	return allowed, nil
}

// Allows reports whether the policy permits losing the feature.
func (p LossPolicy) Allows(feature Feature) bool {
	_, ok := p.Allowed[feature]
	return ok
}

// refusal returns the error Lose reports when the policy does not permit
// losing the feature at path, or nil when it does. A conversion that must
// decide a loss before the encoding it describes commits peeks here and
// records with Lose afterwards; both report the same refusal by construction.
func (p LossPolicy) refusal(feature Feature, path string) error {
	if p.Allows(feature) {
		return nil
	}
	return &UnsupportedFeatureError{
		Protocol: "transcode",
		Path:     path,
		Feature:  string(feature),
	}
}

// UnsupportedFeatureError reports a request or response field that uses a
// feature this transcoder does not support in the target dialect.
type UnsupportedFeatureError struct {
	Protocol string
	Path     string
	Feature  string
}

func (e *UnsupportedFeatureError) Error() string {
	return fmt.Sprintf(
		"%s field %s uses unsupported feature %q",
		e.Protocol,
		e.Path,
		e.Feature,
	)
}

// LossKind distinguishes an approved loss from a Note (a sanctioned encoding).
type LossKind uint8

const (
	// LossRecord is an approved loss (Lose): a feature dropped because the
	// policy allows it.
	LossRecord LossKind = iota
	// NoteRecord is a Note (Note): a sanctioned encoding recorded without a
	// policy decision; it is observable but is NOT a loss.
	NoteRecord
)

// ConversionLoss records a feature that was dropped under an approved loss
// policy (LossRecord) or a sanctioned encoding noted without a policy decision
// (NoteRecord).
type ConversionLoss struct {
	Feature Feature
	Path    string
	Detail  string
	// Cause is an optional actionable classification of an approved loss,
	// logged per request alongside feature at path (for example an
	// envelope-miss reason). It is distinct from Detail, which may carry the
	// full rationale for the flow record.
	Cause string
	Kind  LossKind
}

// ConversionReport accumulates approved losses for one conversion. When the
// entry bound saturates, recording stops and Dropped counts the dropped
// entries (the aggregated note carries the observable fact; the report-overflow bound).
type ConversionReport struct {
	Losses []ConversionLoss
	// Dropped counts entries discarded after the bound was reached. Zero
	// means every entry was recorded.
	Dropped int
	// overflowNoted records that the single aggregated report_overflow note
	// has been emitted.
	overflowNoted bool
}

// reserve enforces the shared report bound for both entry paths. A report
// overflow is an OBSERVABILITY saturation, never an exchange failure
// (the report-overflow bound, operator-observed 2026-09-08: a 1.25MB Claude Code
// agentic request replays hundreds of tool results per turn and exhausted
// the 4096-entry bound, 502-ing the session — the report exists to make
// losses observable, and failing the exchange for report growth inverts
// that purpose). On overflow the report stops recording and one aggregated
// note names the saturation; the Dropped count surfaces the scale.
func (r *ConversionReport) reserve() error {
	if len(r.Losses) < maxStreamConversionReportEntries {
		return nil
	}
	// Count the entry BEFORE the note is written: the note interpolates the
	// count, so a note written first would report the number of entries
	// dropped so far rather than the entry that just overflowed, which on the
	// first saturation is zero.
	r.Dropped++
	r.noteOverflow()
	return errEntryDropped
}

// overflowDetail spells the aggregated note's detail from a dropped count. It
// says "beyond the observable bound" rather than "past the N-entry bound"
// because the entries may have been dropped by an absorbed scratch report that
// saturated while this report never did: the fact the note states is that
// entries were dropped, which is true on both paths.
func overflowDetail(dropped int) string {
	return fmt.Sprintf(
		"conversion report dropped %d entry(ies) beyond the %d-entry observable bound; further entries are aggregated here (observability saturation, never an exchange failure)",
		dropped,
		maxStreamConversionReportEntries,
	)
}

// noteOverflow records the single aggregated report_overflow note, or refreshes
// its detail when one already exists. reserve, absorb and restore all go
// through it so the note has exactly one spelling, can never be emitted twice,
// and never states a count that a later drop has made stale.
func (r *ConversionReport) noteOverflow() {
	if r.overflowNoted {
		for i := range r.Losses {
			if r.Losses[i].Feature == FeatureReportOverflow {
				r.Losses[i].Detail = overflowDetail(r.Dropped)
				return
			}
		}
		// The note is no longer in the slice, so the flag described a state
		// the entries disagree with: record it again rather than lose it.
	}
	r.overflowNoted = true
	r.Losses = append(r.Losses, ConversionLoss{
		Feature: FeatureReportOverflow,
		Path:    "report",
		Detail:  overflowDetail(r.Dropped),
		Kind:    NoteRecord,
	})
}

// errEntryDropped is the internal sentinel reserve returns once the report
// has saturated: Lose and Note swallow it (the entry is intentionally not
// recorded; the aggregated note + Dropped carry the fact), so the exchange
// never fails on report growth.
var errEntryDropped = errors.New("conversion report entry dropped after the bound")

// Lose records a loss of the feature, or returns an UnsupportedFeatureError
// when the policy does not allow it. The report is bounded: see reserve.
func (r *ConversionReport) Lose(
	policy LossPolicy,
	feature Feature,
	path string,
	detail string,
) error {
	return r.lose(policy, feature, path, detail, "")
}

// loseWithCause is Lose with an actionable cause classification recorded for
// the per-request log and the flow record.
func (r *ConversionReport) loseWithCause(
	policy LossPolicy,
	feature Feature,
	path string,
	detail string,
	cause string,
) error {
	return r.lose(policy, feature, path, detail, cause)
}

func (r *ConversionReport) lose(
	policy LossPolicy,
	feature Feature,
	path string,
	detail string,
	cause string,
) error {
	if err := policy.refusal(feature, path); err != nil {
		return err
	}
	if err := r.reserve(); err != nil {
		if errors.Is(err, errEntryDropped) {
			return nil
		}
		return err
	}
	r.Losses = append(r.Losses, ConversionLoss{
		Feature: feature,
		Path:    path,
		Detail:  detail,
		Cause:   cause,
		Kind:    LossRecord,
	})
	return nil
}

// Note records a named encoding that the conversion applied without a policy
// decision — the encoding is sanctioned by a capability or an approved loss
// — so it is observable even though no loss occurred.
// The report is bounded exactly like Lose: see reserve.
func (r *ConversionReport) Note(feature Feature, path string, detail string) error {
	if err := r.reserve(); err != nil {
		if errors.Is(err, errEntryDropped) {
			return nil
		}
		return err
	}
	r.Losses = append(r.Losses, ConversionLoss{
		Feature: feature,
		Path:    path,
		Detail:  detail,
		Kind:    NoteRecord,
	})
	return nil
}

// absorb folds a scratch report into r through the SAME bounded path Lose and
// Note use, so a transactional sub-render can collect into its own report and
// commit on success without exceeding the entry bound.
//
// The scratch's own FeatureReportOverflow entry is a META-entry, not a feature
// record: it is skipped, because r synthesizes its own note at the point r
// saturates. Carrying the flag across instead would suppress that note (r would
// finish with dropped entries and no explanation) and would also count the
// meta-entry itself as a dropped feature record.
//
// The scratch's already-dropped count is carried as a COUNT, not replayed as
// entries: replaying it through reserve would silently lose it whenever r still
// had room, because reserve only counts an entry when the bound is reached. The
// overflow note is emitted through the same guard the other entry paths use, so
// the invariant "a report with Dropped > 0 says so, once" holds for the report
// as a whole; when r has NOT reached its bound the note is still correct,
// because it records that entries were dropped rather than claiming a saturation
// that did not happen.
func (r *ConversionReport) absorb(other ConversionReport) {
	for _, loss := range other.Losses {
		if loss.Feature == FeatureReportOverflow {
			continue
		}
		if err := r.reserve(); err != nil {
			// reserve has already recorded the overflow fact (the note once,
			// the Dropped count per entry); the entry itself is intentionally
			// not recorded, matching Lose and Note.
			continue
		}
		r.Losses = append(r.Losses, loss)
	}
	r.Dropped += other.Dropped
	if r.Dropped > 0 {
		r.noteOverflow()
	}
}

// reportMark is the observable prefix of a ConversionReport. A converter call
// takes one before it runs and restores it when the call fails, so no entry a
// failed call recorded stays in the report the handler logs.
type reportMark struct {
	losses        int
	dropped       int
	overflowNoted bool
}

// mark returns the report's observable prefix.
func (r *ConversionReport) mark() reportMark {
	return reportMark{losses: len(r.Losses), dropped: r.Dropped, overflowNoted: r.overflowNoted}
}

// restore discards every entry and count recorded after the mark. An overflow
// note that survives the mark keeps its PLACE but not its stale count: the
// refresh a later drop performed wrote into that entry, so the count is
// rewritten to the restored value here.
func (r *ConversionReport) restore(m reportMark) {
	r.Losses = r.Losses[:m.losses]
	r.Dropped = m.dropped
	r.overflowNoted = m.overflowNoted
	if r.overflowNoted {
		r.noteOverflow()
	}
}

// decodeJSONObject ensures function-call arguments are objects before
// converting them to Anthropic tool_use.input, whose final input must be an
// object. It delegates to the wire layer's shared strict object decoder so
// the object rule has exactly one implementation.
func decodeJSONObject(raw string) (map[string]json.RawMessage, error) {
	return wire.JSONObject(raw)
}

// trimJSONSpace returns data with surrounding whitespace removed.
func trimJSONSpace(data []byte) []byte {
	return bytes.TrimSpace(data)
}
