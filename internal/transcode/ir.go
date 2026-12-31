package transcode

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/joeycumines/ai-concurrency-shaper/internal/auth"
)

// Canonical IR contains only semantics genuinely shared by the supported
// dialects. Provider-authenticated or provider-opaque data is not generalized.
//
// Protocol references:
// https://platform.openai.com/docs/api-reference/responses
// https://platform.openai.com/docs/api-reference/chat
// https://platform.claude.com/docs/en/api/messages

// CanonicalRole is a conversation role in the canonical IR.
type CanonicalRole string

const (
	CanonicalUser      CanonicalRole = "user"
	CanonicalAssistant CanonicalRole = "assistant"
	CanonicalSystem    CanonicalRole = "system"
	CanonicalDeveloper CanonicalRole = "developer"
)

// CanonicalPart is one content part of a canonical turn.
type CanonicalPart interface {
	isCanonicalPart()
}

// CanonicalText is ordinary text.
type CanonicalText struct {
	Text string
}

func (CanonicalText) isCanonicalPart() {}

// CanonicalRefusal is refusal content. It is a distinct part type because
// refusal has different rendering requirements than ordinary text in every
// target dialect.
type CanonicalRefusal struct {
	Text string
}

func (CanonicalRefusal) isCanonicalPart() {}

// CanonicalThinkingPart is provider plaintext reasoning rendered as a
// NATIVE Anthropic thinking block (Messages dialect) or a reasoning item
// (Responses dialect). It is produced only under the
// provider_reasoning_thinking capability and carries the proxy's synthetic
// marker signature (SyntheticThinkingSignature): the request path scrubs
// marker-signature thinking blocks out of replayed history before upstream
// rendering, so the synthetic signature never reaches an upstream
// (operator-adjudicated design, 2026-09-07).
type CanonicalThinkingPart struct {
	Text      string
	Signature string
}

func (CanonicalThinkingPart) isCanonicalPart() {}

// CanonicalImage is an image input. Exactly one of URL or Base64 is set.
type CanonicalImage struct {
	MediaType string
	URL       string
	Base64    string
	Detail    string
}

func (CanonicalImage) isCanonicalPart() {}

// CanonicalDocument is a document input. Exactly one of URL, Base64, or
// FileID is set.
type CanonicalDocument struct {
	MediaType string
	URL       string
	Base64    string
	FileID    string
	Filename  string
}

func (CanonicalDocument) isCanonicalPart() {}

// CanonicalFunctionCall is a model-initiated function call. Arguments is a
// validated complete JSON object.
//
// Namespace carries the Responses tool namespace qualifier the call was made
// under, verbatim: it is client-sent data on a replayed call and a
// source-of-truth fact on a model call, so the canonical part never drops it.
// The Responses renderer carries it on the wire item directly. The flattening
// renderers (chat, gemini, messages) have no namespace field, so each one
// resolves the qualifier for ITS exchange through namespaceReplayResolve: the
// declared pair renders its flat wire name, and a qualifier the exchange does
// not declare is rendered bare, or qualified when a surviving tool owns the
// bare name, under the namespace_replay_undeclared loss. Because the
// decision belongs to the rendering exchange, history the continuity store
// reconstructed is adjudicated exactly like inline history.
type CanonicalFunctionCall struct {
	ItemID    string
	CallID    string
	Name      string
	Namespace string
	Arguments json.RawMessage // validated complete JSON object

	// ThoughtSignature is the signature a Gemini upstream put on the call.
	ThoughtSignature string
	// BlockSignatureStore prevents a rejected carrier's signature from being recovered by a secondary store.
	BlockSignatureStore bool
}

func (CanonicalFunctionCall) isCanonicalPart() {}

// CanonicalFunctionResult is the result of a function call.
type CanonicalFunctionResult struct {
	CallID  string
	IsError bool
	Parts   []CanonicalPart
}

func (CanonicalFunctionResult) isCanonicalPart() {}

// GeminiCallSignature is one function-call thought signature a Gemini
// upstream attached, with the call identity the signature store keys on.
type GeminiCallSignature struct {
	CallID    string
	Namespace string
	Function  string
	Arguments json.RawMessage
	Signature string
}

// CanonicalTurn is one conversation turn. An assistant turn may contain
// multiple parts; turn boundaries are preserved across conversion.
type CanonicalTurn struct {
	Role  CanonicalRole
	Parts []CanonicalPart
	// Phase is the Responses message phase (commentary or final_answer) of an
	// assistant message, one value per message item. It survives continuity so
	// a Responses target can reproduce it.
	Phase Optional[string]
}

// CanonicalTool is a function tool definition.
type CanonicalTool struct {
	Name        string
	Description string
	JSONSchema  json.RawMessage
	Strict      *bool
}

// CanonicalToolChoice is the normalized tool selection mode.
type CanonicalToolChoice struct {
	Mode string // none, auto, required, named
	Name string
}

// ToolNameRef identifies the Responses namespace + bare child name a
// chat-facing flat function name was flattened from. Namespace is empty for
// an ordinary function tool.
type ToolNameRef struct {
	Namespace string
	Name      string
}

// ToolNames maps a Responses client's flattened namespace tools to the flat
// function names rendered into a chat request. Flat names are unique (a
// colliding child is qualified), so both directions are exact and this map is
// the only reverse-lookup mechanism: separators are never parsed.
type ToolNames struct {
	FlatToRef map[string]ToolNameRef
	RefToFlat map[ToolNameRef]string
}

// clientCallName maps a flattened chat function name back to the Responses
// client's view: a namespace child renders its bare name plus the separate
// qualifier; an ordinary function renders unchanged.
func (t *ToolNames) clientCallName(flat string) (name string, namespace string) {
	if t == nil {
		return flat, ""
	}
	ref, ok := t.FlatToRef[flat]
	if !ok {
		return flat, ""
	}
	return ref.Name, ref.Namespace
}

// flatName returns the chat-facing flat name for a namespace child, reporting
// false when the exchange did not declare that tool.
func (t *ToolNames) flatName(ref ToolNameRef) (string, bool) {
	if t == nil || ref.Namespace == "" {
		return "", false
	}
	flat, ok := t.RefToFlat[ref]
	return flat, ok
}

// CanonicalStructuredOutput is a structured-output schema.
type CanonicalStructuredOutput struct {
	Name        string
	Description string
	Schema      json.RawMessage
	// Strict is true when output must follow the schema (explicitly or by the
	// source dialect); StrictExplicit is true only when an OpenAI client set it.
	Strict         bool
	StrictExplicit bool
}

// SourceArtifacts carries provider-specific data that is not portable. These
// values may only be passed through unchanged to the same protocol or handled
// through an explicit loss/rejection path.
type SourceArtifacts struct {
	ResponsesReasoningItems  []json.RawMessage
	ResponsesCompactionItems []json.RawMessage
	AnthropicThinkingBlocks  []json.RawMessage
}

// CanonicalThinking is the decoded Anthropic Messages thinking
// configuration. Type is one of "enabled", "disabled", "between_tools", or
// "adaptive"; BudgetTokens is set only when Type is "enabled", and Display
// only when Type is "enabled" or "adaptive" (the official per-type member
// sets). Display is the client's thinking-visibility preference; the Messages
// target carries it natively, so the other targets take the request_reasoning
// loss instead of the decoder destroying it.
type CanonicalThinking struct {
	Type         string
	BudgetTokens *int
	// Display is the Anthropic thinking-visibility preference. The wire enum has
	// exactly three members (summarized, omitted, and the beta-gated updates)
	// and no empty one, so an empty value means ABSENT: decode rejects any
	// other spelling, which is why a plain string loses no presence for a
	// legal value.
	Display string
	// BlockBinding is the replayed-thinking prefix check behavior (error or
	// drop_block) the client asked for; empty means absent. It is valid only
	// when Type is enabled or adaptive.
	BlockBinding string
}

// CanonicalRequest is the decoded request in canonical form.
type CanonicalRequest struct {
	ClientModel string
	// ContinuationToken is the upstream's conversation-continuation handle,
	// meaningful only to the upstream that issued it.
	ContinuationToken string

	Turns []CanonicalTurn
	Tools []CanonicalTool

	// RetainedTurns is the number of LEADING turns reconstructed from the
	// opt-in continuity store rather than authored by the client on this
	// request. It is 0 (no continuity) for every ordinary request.
	//
	// Request-side portability gates exist to police CLIENT input, so a gate
	// must not charge the client for a position the client's own request did
	// not create. Retained turns were already rendered once, in the exchange
	// that produced the chain, so re-gating them re-litigates a decision that
	// was already paid. Renderers use this count to treat a retained turn's
	// position as the proxy's own: the same encoding still happens, but it is
	// recorded as a Note (a sanctioned encoding, visible in the log) instead
	// of a policy-gated loss that can reject a request the client authored
	// cleanly.
	RetainedTurns int

	ToolChoice      *CanonicalToolChoice
	ParallelTools   *bool
	MaxOutputTokens *int
	Temperature     *float64
	TopP            *float64
	// TopK is the top-k sampling cutoff. Only the Messages target carries it;
	// other targets record top_k as a loss instead.
	TopK             *int
	StopSequences    []string
	StructuredOutput *CanonicalStructuredOutput
	Stream           bool
	Metadata         map[string]string

	// Thinking is the Anthropic Messages thinking configuration (nil when
	// absent or when the source protocol has no thinking concept).
	Thinking *CanonicalThinking

	Artifacts SourceArtifacts
}

// DecodeResult is the output of a source decode.
type DecodeResult struct {
	Request CanonicalRequest
	Report  ConversionReport

	// ToolNames is the namespace flattening map of a Responses request that
	// declared namespace tools (nil otherwise). It travels with the exchange
	// so the response renderer can restore the namespace qualifier.
	ToolNames *ToolNames

	// InstructionTurns counts the leading turns that are scoped to this request
	// alone: a follow-up that names it does not inherit them.
	InstructionTurns int

	// StreamSet is true when the request body explicitly carried a stream
	// field (true or false). The handler applies the documented stream-intent
	// precedence: a present body field is authoritative over the client
	// Accept header.
	StreamSet bool
}

// ExchangeContext carries per-exchange state required to render the client
// response envelope and preserve identity across the conversion.
type ExchangeContext struct {
	RequestedClientModel string
	UpstreamModel        string

	IDs *ExchangeIDs

	// LossPolicy decides whether a non-portable feature may be dropped during
	// rendering. It is copied from the mapping.
	LossPolicy LossPolicy

	// Capabilities is the mapping's independent-verification gate for
	// fidelity-only rendering decisions, e.g. realizing an Anthropic thinking
	// budget as Responses reasoning.effort. Copied from the mapping, like
	// LossPolicy.
	Capabilities ChatCapabilities

	// Request-derived state required to reconstruct the client response
	// envelope. A stateless conversion of the body alone cannot faithfully construct
	// a Responses response.
	OriginalResponsesRequest *ResponsesRequestEcho
	OriginalMessagesRequest  *MessagesRequestContext

	// ToolNames is the request's namespace flattening map (nil when none was declared).
	ToolNames *ToolNames

	// StreamIntent records the resolved stream mode of the exchange: the
	// request body's stream field when explicitly present, otherwise the
	// client Accept header's most-preferred acceptable representation.
	// A stream/JSON mismatch on the upstream response
	// is an error rather than a silent mode change.
	StreamIntent bool

	// RequestTurns carries the decoded canonical request turns for the
	// exchange, so the opt-in continuity store can retain the conversation
	// that produced an emitted response id. It is set by convertRequest for
	// Responses clients (after continuity resolution, so the retained chain
	// already includes the reconstructed history) and left nil otherwise.
	// Canonical parts are immutable after decode; the store copies the
	// slice header, never the parts.
	RequestTurns []CanonicalTurn

	// RequestDepth carries the continuity resolution depth of this
	// exchange (0 when no previous_response_id resolved), so the record
	// call stores the depth the next resolution builds on.
	RequestDepth int

	// ResolvedReasoningTier carries the reasoning tier resolved from the
	// profile map ("low", "medium", "high", or "" when unset). The render
	// applies it to the upstream request when the capability is granted.
	ResolvedReasoningTier string

	// ModelMaxOutputTokens is the model table's max_output for the resolved
	// model (nil when the table declares none). A Messages upstream needs a
	// max_tokens value, and a Gemini client may omit maxOutputTokens.
	ModelMaxOutputTokens *int

	// GeminiIncludeThoughts records that the Gemini client asked for thought
	// parts in the response (generationConfig.thinkingConfig.includeThoughts).
	GeminiIncludeThoughts bool

	// GeminiSignatures, when non-nil, is the per-provider thought-signature
	// store a Gemini upstream's function-call signatures are retained in and
	// restored from (multi-turn tool use on Gemini 3). GeminiSignatureScope
	// is the provider name the store is keyed under. A nil store behaves as
	// an empty store.
	GeminiSignatures     *GeminiSignatureStore
	GeminiSignatureScope string

	// NoStore is a client's refusal to have its conversation retained locally
	// or by an upstream that supports a storage control.
	NoStore bool

	// ReasoningCodec, when set, carries opaque upstream reasoning through the
	// client in envelopes bound to ReasoningExchangeScope (principal, upstream
	// account domain, and target compatibility).
	ReasoningCodec         *ReasoningCodec
	ReasoningExchangeScope ExchangeScope
	// ResolvedReasoningGroup is the target-compatibility group resolved for
	// this exchange (model-table fact first, then the provider flag).
	ResolvedReasoningGroup string

	// inboundCredential is the client credential the target request forwards
	// when inbound authentication is configured. It binds the envelope to
	// that client and is never serialized or logged.
	inboundCredential Credential
	// Subscription credential is pinned before resolving or opening replay state.
	subscriptionCredential     auth.ChatGPTCredential
	subscriptionMediaTypeNote  bool
	subscriptionResponseReport ConversionReport
	subscriptionClientSession  string
	subscriptionSession        string
	subscriptionTurn           string
	// envelopeObserver, when set, receives one event per reasoning-envelope
	// operation (seal/open, ok/miss/reject) for metrics.
	envelopeObserver EnvelopeObserver
	// sealPrefixDigest is the prefix digest a sealed artifact is bound to when
	// prefix binding is enabled: the request history preceding the position
	// the artifact will occupy on replay.
	sealPrefixDigest       []byte
	envelope               envelopeExchange
	deferGeminiCarriers    bool
	deferredGeminiCarriers map[string][]ReplayUnit
	// subscriptionLite selects the ChatGPT Responses-Lite request shape
	// (tools and base instructions inside input, serial tool calls).
	subscriptionLite bool
	// inBandStatus is the status an in-band stream error frame reported after
	// the upstream response committed.
	inBandStatus Optional[int]
	// transformationObserved, when set, receives one event per upstream
	// reasoning transformation.
	transformationObserved func(dialect, reason string)
	// CanonicalRequest is the decoded request of this exchange, retained so a
	// continuation hop re-renders the same request with the next token.
	CanonicalRequest *CanonicalRequest
	// ContinuationDialect labels the hop metric with the upstream dialect.
	ContinuationDialect string
	// continuationObserved, when set, receives one event per continuation hop.
	continuationObserved func(dialect, outcome string)
	// ChatReasoningReplay selects the provider reasoning member captured and
	// restored on chat exchanges (empty or off means none).
	ChatReasoningReplay string
	// GeminiSignaturePlaceholder is the literal sent when a function call has
	// no stored thought signature (empty selects the documented default).
	GeminiSignaturePlaceholder string
	// AnthropicThinkingCascade is the provider's -transcode-anthropic-thinking-cascade
	// policy (prune-prefix, drop-all, or none) applied to a Messages target.
	AnthropicThinkingCascade string
	// AnthropicBlockBinding is the provider's -transcode-anthropic-thinking-block-binding
	// value (off, error, or drop_block), applied when the client asked for no
	// block_binding of its own.
	AnthropicBlockBinding string
	// ResponsesReasoningIDPolicy is preserve (default) or omit for replayed
	// Responses reasoning ids.
	ResponsesReasoningIDPolicy string
	// ExcludeEncryptedReasoningInclude suppresses the encrypted-reasoning
	// include member on a Responses request.
	ExcludeEncryptedReasoningInclude bool
	// UpstreamAnthropicBetas are Anthropic-Beta members the exchange requires
	// (for example the thinking block-binding beta). They are merged into the
	// outgoing header after authentication.
	UpstreamAnthropicBetas []string

	// continuityMappingKey scopes previous_response_id chains to the caller
	// and the upstream account (see ContinuityStore.ScopeDigest).
	continuityMappingKey string

	// pendingSignatures holds thought signatures the stream accepted; they
	// are written to GeminiSignatures as the terminal is released.
	pendingSignatures []pendingSignature
	// committedSignatures holds those already written, so a stream that then
	// fails can withdraw them.
	committedSignatures []pendingSignature
	// LaterHopStatus, LaterHopFailure and LaterHopRetryAfter carry a
	// continuation hop's own error facts so the exchange classifies with them,
	// not with hop one. LaterHopFailure is false for a status that says nothing
	// about upstream health, such as a 400.
	LaterHopStatus     Optional[int]
	LaterHopFailure    bool
	LaterHopRetryAfter Optional[time.Duration]
	// opencodeSession is the session value the opencode preset sends on every
	// upstream request of this exchange, continuation hops included.
	opencodeSession string
	// streamContinuation shares a continuation handle between a Gemini
	// upstream stream state and the reader that switches bodies between hops.
	streamContinuation *continuationHandle
}

// extendedStructuredOutputs reports whether the exchange granted
// extended structured-output support. The exchange context is the single
// source: production builds it from the mapping, and every OpenAI-target
// renderer (Chat argument included) resolves through here so the two
// paths can never diverge for a hand-built context.
func (c *ExchangeContext) extendedStructuredOutputs() bool {
	return c != nil && c.Capabilities.ExtendedStructuredOutputs
}

// AdmissionDeadlineKey carries the admission deadline instant stamped by
// the proxy at entry (entry + queue timeout). The deadline context itself
// never reaches handlers (it would leak into upstream classification);
// only the instant travels, so handler-phase body reads share the anchor.
// The proxy stamps it via WithAdmissionDeadline; readers use
// AdmissionDeadlineFromContext.
type AdmissionDeadlineKey struct{}

// WithAdmissionDeadline stamps the admission deadline instant on ctx.
func WithAdmissionDeadline(ctx context.Context, deadline time.Time) context.Context {
	return context.WithValue(ctx, AdmissionDeadlineKey{}, deadline)
}

// AdmissionDeadlineFromContext returns the stamped admission deadline, or
// the zero time when admission installed none.
func AdmissionDeadlineFromContext(ctx context.Context) time.Time {
	if deadline, ok := ctx.Value(AdmissionDeadlineKey{}).(time.Time); ok {
		return deadline
	}
	return time.Time{}
}

type bufferedBodyKey struct{}

// WithBufferedBody marks ctx as carrying an already-buffered in-memory request
// body (whose underlying socket already reached EOF or failed) and clears any
// stamped admission deadline. Downstream ReadBoundedRequestBody skips both
// deadline arming and oversize close-drain SetReadDeadline calls so HTTP/1.1
// connReader.backgroundRead() is never woken on a healthy client.
func WithBufferedBody(ctx context.Context) context.Context {
	ctx = WithAdmissionDeadline(ctx, time.Time{})
	return context.WithValue(ctx, bufferedBodyKey{}, true)
}

// HasBufferedBody reports whether ctx was marked with WithBufferedBody.
func HasBufferedBody(ctx context.Context) bool {
	buffered, _ := ctx.Value(bufferedBodyKey{}).(bool)
	return buffered
}

// lossPolicy returns the exchange loss policy, or the strictest policy when
// the context is nil.
func (c *ExchangeContext) lossPolicy() LossPolicy {
	if c == nil {
		return StrictLossPolicy()
	}
	return c.LossPolicy
}

// storagePreference is the request's explicit storage control. Both upstream
// rendering and local continuity use it, so an opt-out has the same meaning
// throughout the exchange. Interactions store:true is a separate loss-gated
// server-side control; only its explicit opt-out reaches NoStore.
func (c *ExchangeContext) storagePreference() *bool {
	if c == nil {
		return nil
	}
	if echo := c.OriginalResponsesRequest; echo != nil && echo.Store != nil {
		return echo.Store
	}
	if c.NoStore {
		return new(false)
	}
	return nil
}

// toolNames returns the exchange's flattened-namespace map, or nil when the
// context is nil. ToolNames methods are nil-safe, so a renderer that tolerates
// a nil context (lossPolicy and the signature store both do) keeps working.
func (c *ExchangeContext) toolNames() *ToolNames {
	if c == nil {
		return nil
	}
	return c.ToolNames
}

// RequirePortableArtifacts enforces that provider-authenticated artifacts never
// reach an upstream silently. Thinking blocks and reasoning items are opaque to
// every target: the canonical IR records no position for them, so no renderer
// can put them back where they were, and a same-protocol target would therefore
// receive a request that omitted them with no record at all. The honest
// contract is one decision for every target: an approved loss drops them
// observably, and the strict policy refuses. No same-protocol direction is
// constructible: Mapping.Validate admits only cross-protocol pairs, so a
// pass-through would need per-artifact position metadata the IR deliberately
// does not carry — recorded as a known limitation rather than implemented by
// inventing an order.
func RequirePortableArtifacts(
	request CanonicalRequest,
	policy LossPolicy,
	report *ConversionReport,
) error {
	if len(request.Artifacts.AnthropicThinkingBlocks) != 0 {
		if err := report.Lose(
			policy,
			FeatureAuthenticatedThinking,
			"messages[].content[]",
			"Anthropic thinking blocks cannot be reproduced in a target request",
		); err != nil {
			return err
		}
	}

	if len(request.Artifacts.ResponsesCompactionItems) != 0 {
		if err := report.Lose(
			policy,
			FeatureAuthenticatedThinking,
			"input[]",
			"Responses compaction items cannot be reproduced in a target request",
		); err != nil {
			return err
		}
	}

	if len(request.Artifacts.ResponsesReasoningItems) != 0 {
		if err := report.Lose(
			policy,
			FeatureReasoningSummary,
			"input[]",
			"Responses reasoning items cannot be reproduced in a target request",
		); err != nil {
			return err
		}
	}

	// The request-side Anthropic thinking configuration is a renderer-owned
	// decision, not an artifact gate: the Chat and Responses renderers map an
	// enabled budget to a reasoning effort when the exchange grants the
	// capability and record the request_reasoning loss elsewhere, so a budget
	// is never silently dropped nor double-reported.
	return nil
}

// CanonicalStopReason is the normalized terminal reason of a model response.
type CanonicalStopReason string

const (
	CanonicalStopEndTurn      CanonicalStopReason = "end_turn"
	CanonicalStopMaxTokens    CanonicalStopReason = "max_tokens"
	CanonicalStopStopSequence CanonicalStopReason = "stop_sequence"
	CanonicalStopToolUse      CanonicalStopReason = "tool_use"
	CanonicalStopRefusal      CanonicalStopReason = "refusal"
)

// Optional[T] is a presence-aware value: Set distinguishes an explicit
// value from an absent one.
type Optional[T any] struct {
	Value T
	Set   bool
}

// CanonicalUsage is the token usage of a canonical response. Breakdown
// fields are zero when the source did not provide them; the Known flags
// distinguish a real zero from an unknown value, so a renderer never
// fabricates zeros as fact. TotalTokens carries the
// source's own total when provided (TotalKnown); renderers derive the total
// from the parts only when the source total is unknown.
type CanonicalUsage struct {
	InputTokens      int64
	CacheReadTokens  int64
	CacheWriteTokens int64
	OutputTokens     int64
	ReasoningTokens  int64
	TotalTokens      int64

	InputKnown      bool
	CacheReadKnown  bool
	CacheWriteKnown bool
	OutputKnown     bool
	ReasoningKnown  bool
	TotalKnown      bool
}

// Unknown reports whether no usage value was provided by the source at all.
func (u CanonicalUsage) Unknown() bool {
	return !u.InputKnown && !u.OutputKnown &&
		!u.CacheReadKnown && !u.CacheWriteKnown && !u.ReasoningKnown && !u.TotalKnown
}

// CanonicalResponseStatus is the lifecycle status of a canonical response.
type CanonicalResponseStatus string

const (
	CanonicalResponseCompleted  CanonicalResponseStatus = "completed"
	CanonicalResponseIncomplete CanonicalResponseStatus = "incomplete"
	CanonicalResponseFailed     CanonicalResponseStatus = "failed"
)

// CanonicalStop is the normalized terminal condition of a model response.
type CanonicalStop struct {
	Reason CanonicalStopReason
	// Sequence is the custom stop sequence that terminated generation
	// (empty unless Reason is stop_sequence).
	Sequence string
}

// ToolArguments preserves model-generated function-call arguments exactly.
// Model output is not guaranteed to be valid JSON; Raw carries the original
// text byte-exact, Object carries a cloned parse when the raw text is a JSON
// object (IsObject true), and invalid model output is NOT an upstream defect
// Targets whose wire requires a string preserve Raw;
// targets whose wire requires an object (Anthropic tool_use.input) require
// IsObject and otherwise report a local unrepresentable-output error.
type ToolArguments struct {
	Raw      string
	Object   json.RawMessage
	IsObject bool
}

// ParseToolArguments parses raw model-generated arguments: on a successful
// object decode the parsed clone is stored and IsObject is true;
// otherwise the raw text is preserved and IsObject stays false.
// An empty arguments string (commonly emitted by upstream models for no-argument
// tool calls) is treated as an empty object "{}".
// The raw remarshal cannot fail (the object decode validated every value),
// so a failure falls back to the raw text — never a panic.
func ParseToolArguments(raw string) ToolArguments {
	out := ToolArguments{Raw: raw}
	if strings.TrimSpace(raw) == "" {
		out.Object = json.RawMessage("{}")
		out.IsObject = true
		return out
	}
	if object, err := decodeJSONObject(raw); err == nil {
		if marshaled, marshalErr := rawMessage(object); marshalErr == nil {
			out.Object = marshaled
			out.IsObject = true
		}
	}
	return out
}

// CanonicalResponseItem is one output item of a canonical response. Item
// boundaries, output ordering, phases, reasoning artifacts, function calls,
// and conversation-state items survive until the target renderer; renderers
// may merge items only through an explicit named loss (output_item_boundaries,
// output_phase).
type CanonicalResponseItem interface {
	isCanonicalResponseItem()
}

// CanonicalMessageItem is an assistant output message item.
type CanonicalMessageItem struct {
	// ID is the source item identity (Responses output message id; empty for
	// sources without item identity).
	ID    string
	Role  CanonicalRole
	Phase Optional[string]
	Parts []CanonicalPart
}

func (*CanonicalMessageItem) isCanonicalResponseItem() {}

// CanonicalFunctionCallItem is an output function_call item. Namespace
// carries the Responses tool namespace qualifier of a namespaced child
// (empty for an ordinary function), mirroring CanonicalFunctionCall.
type CanonicalFunctionCallItem struct {
	ItemID    string
	CallID    string
	Name      string
	Namespace string
	Arguments ToolArguments
}

func (*CanonicalFunctionCallItem) isCanonicalResponseItem() {}

// CanonicalFunctionResultItem is an output function_call_output item —
// conversation state that belongs to the NEXT request, not the model
// response. It is preserved as its own item so its identity survives until
// the target renderer decides (output_item_boundaries).
type CanonicalFunctionResultItem struct {
	ItemID  string
	CallID  string
	IsError bool
	Parts   []CanonicalPart
}

func (*CanonicalFunctionResultItem) isCanonicalResponseItem() {}

// CanonicalCompactionItem is a server-side compaction artifact: an opaque
// sealed payload only the upstream that issued it can read back. The exchange
// seals it into its carrier before the client sees it.
type CanonicalCompactionItem struct {
	ID               string
	EncryptedContent string
}

func (*CanonicalCompactionItem) isCanonicalResponseItem() {}

// CanonicalReasoningItem is an output reasoning item, passed through
// unchanged to a Responses target and loss-gated or rejected elsewhere.
type CanonicalReasoningItem struct {
	Raw json.RawMessage
	// PairedItemIDs are the actual upstream ids of the sibling output items
	// that immediately followed this reasoning item. They are recorded into the
	// sealed anchor and restored so a replayed pair keeps matching ids.
	PairedItemIDs []pairedItemID
}

func (*CanonicalReasoningItem) isCanonicalResponseItem() {}

// ResponseSourceArtifacts carries source-specific facts that drive
// loss/reject decisions at render time; they never cross protocol
// boundaries silently.
type ResponseSourceArtifacts struct {
	// ChatLogProbs reports that the upstream chat response carried token log
	// probabilities. The client dialects cannot reproduce them; the fact is
	// carried so rendering enters the explicit loss/reject decision instead
	// of silently dropping it.
	ChatLogProbs bool

	// ChatServiceTier is the upstream chat response's service tier (empty
	// when absent). The client dialects cannot represent the tier actually
	// served; a non-empty value enters the explicit loss/reject decision at
	// render time.
	ChatServiceTier string

	// ResponsesControls lists the pinned Responses envelope control fields
	// (background, max_tool_calls, prompt, prompt_cache_key,
	// safety_identifier) present in the decoded envelope. The client
	// dialects cannot reproduce them, so their presence enters the explicit
	// loss/reject decision at render time.
	ResponsesControls []string

	// ResponsesServiceTier is the upstream Responses response's service tier
	// (empty when absent). The client dialects cannot represent the tier
	// actually served; a non-empty value enters the explicit loss/reject
	// decision at render time — the same decision the chat source's tier
	// enters (the Responses→Messages drop was
	// silent).
	ResponsesServiceTier string

	// GeminiCallSignatures carries the thought signatures a Gemini upstream
	// attached to its function-call parts, with the call identity the
	// signature store keys on. They are retained so a later request replays
	// them, and never cross to another protocol.
	GeminiCallSignatures []GeminiCallSignature
}

// CanonicalResponse is the decoded model response in canonical form: an
// ordered list of output items (message, function call, function result,
// reasoning) whose boundaries and identities are preserved until the target
// renderer.
type CanonicalResponse struct {
	// ContinuationToken is the upstream's continuation handle, forwarded only
	// to a client of the same family that issued it.
	ContinuationToken string
	ID                string
	Model             string
	// CreatedAt is float64 end-to-end: the Responses contract's created_at
	// is a float64 and fractional timestamps must survive decoding, stream
	// identity pinning, and rendering without truncation. Chat's integer
	// created converts at the decode boundary.
	CreatedAt float64
	Status    CanonicalResponseStatus
	Stop      CanonicalStop
	Items     []CanonicalResponseItem
	Usage     CanonicalUsage

	// IncompleteReason is the target-dialect reason when Status is
	// incomplete, e.g. the Responses incomplete_details.reason or the Chat
	// finish_reason.
	IncompleteReason string

	// ErrorMessage is a human-readable failure message when Status is failed
	// or the upstream reported an error.
	ErrorMessage string

	// Source carries the source-specific artifacts that drive loss/reject
	// decisions at render time.
	Source ResponseSourceArtifacts
}

// ValidateCanonicalResponse checks the response IR invariants: a non-empty
// model, a valid status and stop reason, role-correct items and parts, and
// tool-call identity. Usage is NOT validated here: an arithmetically
// inconsistent source usage (negative counts, a cached breakdown exceeding
// the input total) is a subject-to-change provider value that the render
// boundaries clamp and note, never an exchange failure.
func ValidateCanonicalResponse(response CanonicalResponse) error {
	if response.Model == "" {
		return errors.New("response has no model")
	}
	switch response.Status {
	case CanonicalResponseCompleted, CanonicalResponseIncomplete, CanonicalResponseFailed:
	case "":
		return errors.New("response has no status")
	default:
		return fmt.Errorf("response has invalid status %q", response.Status)
	}
	switch response.Stop.Reason {
	case CanonicalStopEndTurn, CanonicalStopMaxTokens, CanonicalStopStopSequence,
		CanonicalStopToolUse, CanonicalStopRefusal:
	case "":
		return errors.New("response has no stop reason")
	default:
		return fmt.Errorf("response has invalid stop reason %q", response.Stop.Reason)
	}

	// Central role semantics, enforced once here (not per-renderer): only
	// assistant output messages carry content; function calls are
	// assistant-output items; function results are conversation-state items
	// whose call identity must reference a known prior call; refusal parts
	// are assistant-only.
	knownCalls := make(map[string]struct{})
	for itemIndex, item := range response.Items {
		switch value := item.(type) {
		case *CanonicalMessageItem:
			if value.Role != CanonicalAssistant {
				return fmt.Errorf(
					"response item %d: message role %q is not assistant",
					itemIndex,
					value.Role,
				)
			}
			if value.Phase.Set {
				switch value.Phase.Value {
				case "commentary", "final_answer":
				default:
					return fmt.Errorf(
						"response item %d: invalid message phase %q",
						itemIndex,
						value.Phase.Value,
					)
				}
			}
			for partIndex, part := range value.Parts {
				if part == nil {
					return fmt.Errorf(
						"response item %d part %d is nil",
						itemIndex,
						partIndex,
					)
				}
				if err := validateResponsePart(part); err != nil {
					return fmt.Errorf(
						"response item %d part %d: %w",
						itemIndex,
						partIndex,
						err,
					)
				}
			}

		case *CanonicalFunctionCallItem:
			if value.CallID == "" {
				return fmt.Errorf("response item %d: function call has empty call id", itemIndex)
			}
			if value.Name == "" {
				return fmt.Errorf("response item %d: function call has empty name", itemIndex)
			}
			knownCalls[value.CallID] = struct{}{}

		case *CanonicalFunctionResultItem:
			if value.CallID == "" {
				return fmt.Errorf("response item %d: function result has empty call id", itemIndex)
			}
			if _, ok := knownCalls[value.CallID]; !ok {
				return fmt.Errorf(
					"response item %d: function result references unknown call %q",
					itemIndex,
					value.CallID,
				)
			}
			for partIndex, part := range value.Parts {
				if part == nil {
					return fmt.Errorf(
						"response item %d result part %d is nil",
						itemIndex,
						partIndex,
					)
				}
				if err := validateCanonicalPart(part); err != nil {
					return fmt.Errorf(
						"response item %d result part %d: %w",
						itemIndex,
						partIndex,
						err,
					)
				}
			}

		case *CanonicalReasoningItem:
			if len(value.Raw) == 0 || !json.Valid(value.Raw) {
				return fmt.Errorf("response item %d: reasoning item is not valid JSON", itemIndex)
			}

		case *CanonicalCompactionItem:
			if value.EncryptedContent == "" {
				return fmt.Errorf("response item %d: compaction item has empty encrypted content", itemIndex)
			}

		default:
			return fmt.Errorf("response item %d: unknown item type %T", itemIndex, item)
		}
	}

	return nil
}

// validateResponsePart checks the per-part invariants of ASSISTANT output
// message items: text, refusal, and thinking parts are model output;
// function calls and results are their own items, and a part smuggling them
// into a message is a role violation. (A thinking part carries the marker
// signature and is scrubbed from replayed history at request decode — see
// CanonicalThinkingPart.)
func validateResponsePart(part CanonicalPart) error {
	switch part.(type) {
	case CanonicalText:
		return nil
	case CanonicalRefusal:
		return nil
	case CanonicalThinkingPart:
		return nil
	default:
		return fmt.Errorf(
			"assistant output message carries non-output part %T",
			part,
		)
	}
}

// validateCanonicalPart checks the per-part invariants shared by request and
// response IR: tool calls carry a non-empty call id and name with an
// object-shaped arguments payload, and tool results carry a non-empty call id
// ItemID is Responses-specific and may be empty
// for Chat/Messages-originated calls.
func validateCanonicalPart(part CanonicalPart) error {
	switch p := part.(type) {
	case CanonicalImage:
		// Exactly one image source.
		if (p.URL == "") == (p.Base64 == "") {
			return errors.New("image part requires exactly one of url or base64")
		}
	case CanonicalDocument:
		// Exactly one document source.
		selected := 0
		if p.URL != "" {
			selected++
		}
		if p.Base64 != "" {
			selected++
		}
		if p.FileID != "" {
			selected++
		}
		if selected != 1 {
			return errors.New("document part requires exactly one of url, base64, or file id")
		}
	case CanonicalFunctionCall:
		if p.CallID == "" {
			return errors.New("function call has empty call id")
		}
		if p.Name == "" {
			return errors.New("function call has empty name")
		}
		if _, err := decodeJSONObject(string(p.Arguments)); err != nil {
			return fmt.Errorf("function call %q arguments: %w", p.Name, err)
		}
	case CanonicalFunctionResult:
		if p.CallID == "" {
			return errors.New("function result has empty call id")
		}
		// A thinking part cannot be placed inside a tool result: the IR records
		// no position for one, so no renderer could put it back, and the
		// Responses renderer would strip it with no record at all. Everything
		// else the wire can carry stays legal here — an Anthropic tool_result's
		// content is the same Content union, so the Messages decoder
		// legitimately nests a tool_result (or a tool_use) inside one, and
		// refusing that would reject a request the client sent in its own
		// dialect.
		for partIndex, nested := range p.Parts {
			if nested == nil {
				return fmt.Errorf("function result part %d is nil", partIndex)
			}
			if _, thinking := nested.(CanonicalThinkingPart); thinking {
				return &UnsupportedFeatureError{
					Protocol: "transcode",
					Feature:  string(FeatureAuthenticatedThinking),
				}
			}
			if err := validateCanonicalPart(nested); err != nil {
				return fmt.Errorf("function result part %d: %w", partIndex, err)
			}
		}
	case CanonicalThinkingPart:
		// Thinking may cross this boundary ONLY as proxy-synthesized reasoning,
		// which every renderer scrubs — a synthetic signature must never reach
		// an upstream. RequirePortableArtifacts gates request.Artifacts, not
		// turn parts, so a part carrying any other signature is either
		// source-authenticated provenance this IR cannot place (it records no
		// position for a thinking part) or a provider artifact. Both are refused
		// here rather than dropped by the first renderer that walks past them,
		// and the check lives at this depth so it also covers a part nested
		// inside a function result.
		if p.Signature != SyntheticThinkingSignature {
			return &UnsupportedFeatureError{
				Protocol: "transcode",
				Feature:  string(FeatureAuthenticatedThinking),
			}
		}
	}
	return nil
}
