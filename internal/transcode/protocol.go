package transcode

import (
	"errors"
	"fmt"
	"net/http"
	"slices"
	"strings"
	"time"
)

// Authoritative protocol contracts:
//
// OpenAI Responses:
// https://platform.openai.com/docs/api-reference/responses
// https://github.com/openai/openai-go/blob/main/responses/response.go
//
// OpenAI Chat Completions:
// https://platform.openai.com/docs/api-reference/chat
// https://github.com/openai/openai-go/blob/main/chatcompletion.go
//
// Anthropic Messages:
// https://platform.claude.com/docs/en/api/messages
//
// Google Gemini GenerateContent (v1beta):
// https://ai.google.dev/api/generate-content
//
// Chat is deliberately upstream-only. There must be no ClientChatCompletions
// value and no client-facing /v1/chat/completions transcoding route.
type ClientProtocol string

const (
	ClientResponses ClientProtocol = "responses"
	ClientMessages  ClientProtocol = "messages"
	ClientGemini    ClientProtocol = "gemini"

	// ClientInteractions is the Gemini Interactions API.
	ClientInteractions ClientProtocol = "interactions"
	// ClientChat is an OpenAI-compatible chat client served natively. It is
	// not a transcode source (mappings are cross-protocol only); it exists so
	// a natively served chat route can render a dialect-shaped refusal.
	ClientChat ClientProtocol = "chat"
)

type UpstreamProtocol string

const (
	UpstreamResponses       UpstreamProtocol = "responses"
	UpstreamMessages        UpstreamProtocol = "messages"
	UpstreamChatCompletions UpstreamProtocol = "chat-completions"
	UpstreamGemini          UpstreamProtocol = "gemini"
	UpstreamInteractions    UpstreamProtocol = "interactions"
)

// NativeProtocol names the upstream dialect a model serves without
// conversion. Unlike the transcode directions above it includes chat: a
// native chat route forwards the client document with only the model
// identifier rewritten, never transcoded. Chat is still never a transcode
// client protocol.
type NativeProtocol string

const (
	NativeResponses NativeProtocol = "responses"
	NativeMessages  NativeProtocol = "messages"
	NativeChat      NativeProtocol = "chat"
	NativeGemini    NativeProtocol = "gemini"

	NativeInteractions NativeProtocol = "interactions"
)

// ParseNativeProtocol resolves the -model-table via fact and -native-route
// protocol vocabulary to a NativeProtocol.
func ParseNativeProtocol(value string) (NativeProtocol, error) {
	switch NativeProtocol(value) {
	case NativeResponses, NativeMessages, NativeChat, NativeGemini, NativeInteractions:
		return NativeProtocol(value), nil
	default:
		return "", fmt.Errorf("unknown native protocol %q (want responses, messages, chat, gemini, or interactions)", value)
	}
}

// RouteKey fixes the path-only dispatch bug. Method is normalized once at
// construction and is part of the lookup key.
type RouteKey struct {
	Method string
	Path   string
}

// NewRouteKey normalizes the method and validates the path.
func NewRouteKey(method, path string) (RouteKey, error) {
	method = strings.ToUpper(strings.TrimSpace(method))
	if method == "" {
		return RouteKey{}, errors.New("transcode route method is empty")
	}
	if !strings.HasPrefix(path, "/") {
		return RouteKey{}, fmt.Errorf("transcode route path %q must be absolute", path)
	}
	// A route path is matched literally: query or fragment characters would
	// be percent-encoded into the match, so a configured path carrying them
	// is a configuration error.
	if strings.ContainsAny(path, "?#") {
		return RouteKey{}, fmt.Errorf(
			"transcode route path %q must not contain query or fragment characters",
			path,
		)
	}
	// Canonicalize the path the same way the router canonicalizes inbound
	// request paths (internal/router: segment traversal resolution, dot
	// segments removed, trailing slashes removed), so route keys and request
	// paths are always in the same canonical form — a mapping configured as
	// /v1/responses/ must match an incoming POST /v1/responses.
	path = canonicalizeRoutePath(path)
	return RouteKey{Method: method, Path: path}, nil
}

// canonicalizeRoutePath resolves a path into its traversal-resolved
// "/"-separated form, removing empty and "." segments, resolving ".." by
// popping, and removing trailing slashes — the same algorithm the router
// applies to inbound request paths (internal/router segments/joinSegments).
// It must stay behaviorally equivalent: route keys and request paths
// otherwise drift apart and mapped requests silently fall through to native
// passthrough. Unlike path.Clean it never collapses interior repeated
// slashes beyond segment skipping, and an empty result maps to "/".
func canonicalizeRoutePath(path string) string {
	var out []string
	for seg := range strings.SplitSeq(path, "/") {
		if seg == "" || seg == "." {
			continue
		}
		if seg == ".." {
			if len(out) > 0 {
				out = out[:len(out)-1]
			}
			continue
		}
		out = append(out, seg)
	}
	if len(out) == 0 {
		return "/"
	}
	var b strings.Builder
	b.Grow(len(out) * 2)
	for _, s := range out {
		b.WriteByte('/')
		b.WriteString(s)
	}
	return b.String()
}

// SyntheticThinkingSignature is the deterministic signature carried by
// proxy-synthesized Anthropic thinking blocks. It is never empty, and the
// request path recognizes it by this exact value to scrub replayed blocks
// before upstream forwarding. Never forward it to an upstream.
const SyntheticThinkingSignature = "shaper-synth-thinking-1"

// ChatCapabilities describes only independently verified upstream behavior.
// A capability must be enabled from configuration or a maintained provider
// profile; conversion code must never infer it from a successful response.
type ChatCapabilities struct {
	// Metadata forwards the client request's metadata map as Chat Completions
	// metadata. On by default. Some chat providers validate metadata values
	// against their own grammar (Amazon Bedrock rejects quotes and braces,
	// which Claude Code's structured user_id carries), so an operator can
	// withdraw it; the client's metadata is then an observable, policy-gated
	// loss under the metadata feature, never a silent drop.
	Metadata bool

	// Float64Bounds forwards tool schemas byte-exact even when they carry a
	// numeric bound at ±math.MaxFloat64 (zod-generated MCP schemas put one on
	// every plain number). On by default. Withdrawing it removes bounds that
	// admit every finite float64; restrictive signs and exclusive finite
	// endpoints remain. The rewrite is recorded as a note. Amazon Bedrock's
	// OpenAI-compatible endpoint rejects any request carrying such a bound.
	Float64Bounds bool

	// SchemaPatterns forwards JSON Schema pattern keywords in tool schemas
	// byte-exact. On by default, including under strict defaults. Withdrawing
	// it removes string-valued pattern constraints in positive schema positions
	// under the tool_schema_pattern loss (for chat providers whose grammar
	// compilers reject unsupported regex features or large bounded repetitions).
	SchemaPatterns bool

	// LargeToolEnums forwards tool enums without applying the OpenAI
	// single-enum size restriction, on the OpenAI-dialect transcoded
	// targets (Chat and Responses). Enable it for an upstream that
	// accepts the original schema; the loss policy only gates an actual
	// rewrite.
	LargeToolEnums bool

	// ExtendedStructuredOutputs preserves structured-output enforcement on
	// Chat and Responses upstreams that support schemas beyond OpenAI's
	// strict subset. Chat still requires StructuredOutputs to send a format.
	ExtendedStructuredOutputs bool

	DeveloperRole     bool
	ImageInput        bool
	StructuredOutputs bool
	ParallelToolCalls bool
	StopSequences     bool
	ReasoningEffort   bool

	// ProviderReasoningText permits an explicitly configured provider extension
	// such as a plaintext "reasoning" response field. It may be mapped only to
	// ordinary text, an approved loss, or a rejection. It must never become an
	// Anthropic thinking or redacted_thinking block.
	ProviderReasoningText bool

	// ProviderReasoningThinking maps the same provider plaintext reasoning
	// extension to NATIVE Anthropic thinking blocks (Messages-client
	// directions): the block carries the marker signature
	// (SyntheticThinkingSignature), and the request path scrubs
	// marker-signature thinking blocks out of replayed history before any
	// upstream rendering — the synthetic signature never reaches an
	// upstream. Claude Code renders these blocks with its native thinking
	// UI (operator-adjudicated design, 2026-09-07).
	ProviderReasoningThinking bool

	// SystemAnywhere renders system/developer turns positionally exactly as
	// decoded, for chat upstreams that accept system messages anywhere (e.g. the
	// genuine OpenAI chat endpoint), and keeps a mid-conversation turn in
	// place as an input item of its own role on a Responses upstream. When unset — the default —
	// system-channel turns consolidate into one leading system message
	// under the mid_conversation_system loss policy (open-weights
	// chat templates reject any system message after index 0).
	SystemAnywhere bool

	// ToolResultImages renders multimodal tool-result content as MULTIPART
	// chat tool-message content blocks (text and image_url parts, order
	// preserved) for upstreams that accept image parts inside a tool
	// message. Enabled in the CLI compatible defaults (withdrawable via
	// `!tool_result_images`, off under `-transcode-strict-defaults`): when
	// unset on a ChatCapabilities value, multimodal content falls back to
	// the deterministic tool_result_json_envelope text
	// (tool_result_multimodal_content + tool_result_json_envelope losses),
	// which blinds vision models and tokenizes inline base64 data URLs as
	// plain text. Granting it is independent of ImageInput - an upstream can
	// accept user images while rejecting image parts in tool messages - but
	// the MULTIPART FORM itself additionally needs the image_url content
	// vocabulary, so a mount that withdraws ImageInput renders the envelope
	// even with this capability on.
	ToolResultImages bool

	// MultiAgentPriming injects a bounded protocol reminder into the
	// leading system turn for models not trained on the harness
	// orchestration protocol (spawn_agent/wait_agent/close_agent
	// discipline). The reminder is appended AFTER the client's own
	// instructions so the client's bytes and order stay byte-identical.
	// Off by default, and gated on the request actually declaring one of
	// those tools (checked by their FLAT names), so the reminder never
	// names a tool the upstream was not sent. Each injection records a
	// Note (FeatureMultiAgentPriming) - subject to the same report-entry
	// bound as every other finding. The reminder text is derived from the
	// captured multi-agent namespace schema, not written from memory.
	MultiAgentPriming bool
}

// enabledSchemaCapabilities renders the schema capabilities a route
// granted, for the startup loss-profile line: " [capabilities:
// large_tool_enums, extended_structured_outputs]", or "" when neither is
// set. Naming them matters because a granted capability makes its loss
// approval inert (no truncation, no strictness downgrade ever fires).
func enabledSchemaCapabilities(c ChatCapabilities) string {
	var names []string
	if c.LargeToolEnums {
		names = append(names, "large_tool_enums")
	}
	if c.ExtendedStructuredOutputs {
		names = append(names, "extended_structured_outputs")
	}
	if c.SchemaPatterns {
		names = append(names, "schema_patterns")
	}
	if len(names) == 0 {
		return ""
	}
	return " [capabilities: " + strings.Join(names, ", ") + "]"
}

// DefaultMaxContinuations bounds automatic continuation hops when none is
// configured.
const DefaultMaxContinuations = 8

// MaxContinuations resolves a configured hop bound against the default.
func MaxContinuations(configured int) int {
	if configured <= 0 {
		return DefaultMaxContinuations
	}
	return configured
}

// Mapping declares one transcoded route: a POST client route in one client
// protocol rendered into one upstream protocol.
type Mapping struct {
	ClientRoute RouteKey

	ClientProtocol   ClientProtocol
	UpstreamProtocol UpstreamProtocol
	UpstreamPath     string

	ChatCapabilities ChatCapabilities
	LossPolicy       LossPolicy
	ModelMap         ModelMap
	ProfileMap       ProfileMap
	Auth             AuthPolicy

	// Opencode, when enabled, emits the first-party header set on the
	// converted upstream request after authentication.
	Opencode OpencodePreset

	// AllowedClientQuery is the set of client query parameters permitted on
	// the transcoded route. Unknown client query parameters are rejected.
	AllowedClientQuery map[string]struct{}

	// ConsumedClientQuery is the set of client query parameters the operator
	// configured this provider to consume instead of forwarding (for example
	// an Anthropic `beta` selector an upstream rejects). A consumed parameter
	// is still validated against AllowedClientQuery, then dropped with an
	// observable loss. Empty means the request is forwarded transparently.
	ConsumedClientQuery map[string]struct{}

	// ReasoningCodec, when set, carries opaque upstream reasoning through the
	// client (reasoningenvelope.go). The envelope's account and target axes
	// come from ReasoningAccountDomain, ReasoningAccountSourceSpec, and
	// ReasoningGroup; the codec keeps their binding private in the envelope.
	ReasoningCodec *ReasoningCodec

	// ReasoningKeyring, when set, is the fleet-wide atomically reloadable key
	// state: the handler pins ReasoningProviderKey's codec once per request.
	// ReasoningCodec stays the fallback for programmatic callers.
	ReasoningKeyring     *EnvelopeKeyring
	ReasoningProviderKey string

	// ReasoningAccountDomain is the explicit account-domain override
	// (-transcode-envelope-account-domain): when set, the account axis is
	// "explicit:" + this value instead of one derived from the upstream
	// target and auth source.
	ReasoningAccountDomain string

	// ReasoningAccountSourceSpec is the documented spelling of a rotating
	// credential source (for example an exec: argv), hashed into the account
	// axis for a dynamic source so the axis tracks the source, not a value.
	ReasoningAccountSourceSpec string
	SubscriptionWebSocket      bool
	// SubscriptionLite selects the ChatGPT Responses-Lite request shape.
	SubscriptionLite bool
	// SubscriptionLiteModels are the resolved upstream models the Codex
	// catalog marks Responses-Lite.
	SubscriptionLiteModels map[string]struct{}

	// ChatReasoningReplay selects the provider reasoning member captured and
	// restored on chat exchanges (empty or off means none).
	ChatReasoningReplay string
	// AutoContinue follows the upstream's continuation hops automatically and
	// MaxContinuations bounds them (0 selects DefaultMaxContinuations).
	AutoContinue     bool
	MaxContinuations int
	// GeminiSignaturePlaceholder is the -transcode-gemini-signature-placeholder
	// value (empty selects the documented default).
	GeminiSignaturePlaceholder string

	// AnthropicBlockBinding is the provider's thinking block_binding behavior
	// for a Messages upstream (off, error, or drop_block).
	AnthropicBlockBinding string

	// AnthropicThinkingCascade is the thinking-run gap policy for a Messages
	// upstream (prune-prefix, drop-all, or none).
	AnthropicThinkingCascade string

	// ResponsesReasoningIDPolicy is preserve (default) or omit for replayed
	// Responses reasoning ids.
	ResponsesReasoningIDPolicy string
	// ExcludeEncryptedReasoningInclude suppresses the encrypted-reasoning
	// include member on a Responses request.
	ExcludeEncryptedReasoningInclude bool

	// ReasoningGroup widens the target-compatibility axis to a named group
	// (-transcode-reasoning-group or a model-table ;reasoning_group= fact) so
	// models known to share a backend can replay each other's envelopes.
	ReasoningGroup string

	// AnthropicPingInterval, when positive on a ClientMessages route, emits
	// `event: ping` at that interval between message_start and the terminal
	// event.
	AnthropicPingInterval time.Duration
}

// SubscriptionLiteFor reports whether one resolved upstream model uses the
// ChatGPT Responses-Lite shape: the explicit mount setting or the fetched
// catalog fact for that model. Never inferred from a model name.
func (m Mapping) SubscriptionLiteFor(model string) bool {
	if m.SubscriptionLite {
		return true
	}
	_, ok := m.SubscriptionLiteModels[model]
	return ok
}

// Validate checks the whole immutable route configuration so a misconfigured
// mapping fails at startup, never on the first request:
// the route shape, the direction, the authentication policy, and the model
// map.
func (m Mapping) Validate() error {
	if m.ReasoningAccountDomain != "" && !ValidAccountDomain(m.ReasoningAccountDomain) {
		return fmt.Errorf(
			"reasoning account domain %q is invalid: want 1-256 chars of [A-Za-z0-9._:/-]",
			m.ReasoningAccountDomain,
		)
	}
	if m.ReasoningGroup != "" && !ValidReasoningGroup(m.ReasoningGroup) {
		return fmt.Errorf(
			"reasoning group %q is invalid: want 1-128 chars of [A-Za-z0-9._-]",
			m.ReasoningGroup,
		)
	}
	if m.ClientRoute.Method != http.MethodPost {
		return fmt.Errorf(
			"transcoding is supported only for POST create routes, got %s %s",
			m.ClientRoute.Method,
			m.ClientRoute.Path,
		)
	}
	if !strings.HasPrefix(m.UpstreamPath, "/") {
		return fmt.Errorf("upstream path %q must be absolute", m.UpstreamPath)
	}
	if err := m.validateGeminiShape(); err != nil {
		return err
	}

	switch {
	case m.ClientProtocol == ClientResponses &&
		m.UpstreamProtocol == UpstreamChatCompletions:

	case m.ClientProtocol == ClientResponses &&
		m.UpstreamProtocol == UpstreamMessages:

	case m.ClientProtocol == ClientGemini &&
		m.UpstreamProtocol == UpstreamChatCompletions:

	case m.ClientProtocol == ClientGemini &&
		m.UpstreamProtocol == UpstreamMessages:

	case (m.ClientProtocol == ClientMessages || m.ClientProtocol == ClientGemini || m.ClientProtocol == ClientInteractions) &&
		m.UpstreamProtocol == UpstreamResponses:
		// These mappings cannot preserve tool strictness
		// unless the tool_schema_strictness loss is explicitly approved:
		// their tools carry no strictness semantic, the Responses
		// function-tool contract requires explicit strict, and emitting
		// strict:false is that loss — rejected on every tool request
		// otherwise. The configuration cannot possibly
		// serve tool traffic, so it fails at startup instead. The check is
		// feature-specific rather than "empty policy" so the CLI's sensible
		// default loss set cannot accidentally silence it.
		if !m.LossPolicy.Allows(FeatureToolSchemaStrictness) {
			return fmt.Errorf(
				"%s-to-responses tool mapping cannot preserve tool strictness; allow the tool_schema_strictness loss (e.g. -transcode-allow-loss tool_schema_strictness)",
				m.ClientProtocol,
			)
		}

	case m.ClientProtocol == ClientMessages &&
		m.UpstreamProtocol == UpstreamChatCompletions:

	case m.ClientProtocol == ClientResponses &&
		m.UpstreamProtocol == UpstreamGemini:

	case m.ClientProtocol == ClientMessages &&
		m.UpstreamProtocol == UpstreamGemini:

	case (m.ClientProtocol == ClientResponses || m.ClientProtocol == ClientMessages || m.ClientProtocol == ClientGemini) &&
		m.UpstreamProtocol == UpstreamInteractions:

	case m.ClientProtocol == ClientInteractions &&
		(m.UpstreamProtocol == UpstreamChatCompletions || m.UpstreamProtocol == UpstreamMessages || m.UpstreamProtocol == UpstreamGemini):

	default:
		return fmt.Errorf(
			"unsupported transcode direction %q -> %q",
			m.ClientProtocol,
			m.UpstreamProtocol,
		)
	}

	if !m.Auth.IsZero() {
		// The custom-header name checks run BEFORE the policy validation so
		// an operator fixing a header-mode route sees the header-name error
		// first, then the missing-source error (
		// the missing source a startup failure).
		if m.Auth.Mode == AuthCustomHeader {
			if strings.TrimSpace(m.Auth.CustomHeader) == "" {
				return fmt.Errorf("auth policy: custom auth header is empty")
			}
			// The custom header name must be a valid HTTP field name and
			// must not collide with a header the proxy pipeline manages
			// (auth stripping, hop-by-hop removal, representation
			// sanitization).
			if !ValidHTTPFieldName(m.Auth.CustomHeader) {
				return fmt.Errorf(
					"auth policy: custom header name %q is not a valid HTTP field name",
					m.Auth.CustomHeader,
				)
			}
			if reservedTranscodeHeaderName(m.Auth.CustomHeader) ||
				(m.Opencode.Enabled && PresetManagedHeaderName(m.Auth.CustomHeader)) {
				return fmt.Errorf(
					"auth policy: custom header name %q is reserved by the proxy pipeline",
					m.Auth.CustomHeader,
				)
			}
		}
		if err := m.Auth.Validate(m.UpstreamProtocol); err != nil {
			return fmt.Errorf("auth policy: %w", err)
		}
	}

	// A model map with no explicit entries AND no usable identity fallback
	// is no model-resolution policy at all: every request model fails to
	// resolve. RequireExplicitMap disables the identity fallback even when
	// AllowIdentity is set, so it too demands explicit entries. Checked after the auth policy so a more specific auth
	// failure is reported first.
	if len(m.ModelMap.Exact) == 0 &&
		(!m.ModelMap.AllowIdentity || m.ModelMap.RequireExplicitMap) {
		return errors.New(
			"model map: no model-resolution policy; enable identity fallback or configure explicit model mappings",
		)
	}

	// Model map: every explicit entry must resolve to a real upstream model.
	for clientModel, mapping := range m.ModelMap.Exact {
		if clientModel == "" {
			return errors.New("model map: empty client model key")
		}
		if mapping.UpstreamModel == "" {
			return fmt.Errorf(
				"model map: client model %q maps to an empty upstream model",
				clientModel,
			)
		}
	}

	return nil
}

// ReservedHeaderName reports whether the header name is managed by the proxy
// pipeline on every mount and therefore cannot carry a custom authentication
// credential: the pipeline would strip, clobber, or rewrite it, so the secret
// would be lost or leaked. Exported so configuration validation enforces the
// same single list on every mount that can apply a credential, not only on
// transcode mappings.
func ReservedHeaderName(name string) bool {
	return reservedTranscodeHeaderName(name)
}

// PresetManagedHeaderName reports whether the name is one the opencode
// preset writes or removes on the outbound request. A credential cannot
// ride such a name while the preset is on, because the preset would
// overwrite or delete it after authentication has applied it. The set is
// the preset's own registration list plus the foreign-SDK strip, so a new
// fingerprint cannot silently reopen the hole, and a new preset header
// cannot either provided it is registered in presetHeaderNames.
// The rule is preset-scoped: without -opencode the name is an ordinary
// header and remains a legal credential target.
func PresetManagedHeaderName(name string) bool {
	canonical := http.CanonicalHeaderKey(name)
	if slices.Contains(presetHeaderNames, canonical) {
		return true
	}
	return foreignClientHeader(name)
}

// reservedTranscodeHeaderName reports whether the header name is managed by
// the proxy pipeline and therefore cannot be a custom authentication header:
// auth stripping (including the x-amz-*/x-goog-* cloud-signature prefixes),
// hop-by-hop removal, representation sanitization, forwarded-header
// deletion, and anti-compression would remove or rewrite it — the secret
// would be stripped, clobbered, or leaked. The opencode preset's
// foreign-client-SDK strip is additionally managed when the preset is on;
// see PresetManagedHeaderName.
func reservedTranscodeHeaderName(name string) bool {
	lower := strings.ToLower(name)
	switch lower {
	case "authorization", "x-api-key", "api-key", "x-goog-api-key", "host",
		"content-type", "anthropic-version", "anthropic-beta",
		"accept-encoding", "x-forwarded-for", "x-forwarded-host",
		"x-forwarded-proto",
		"content-length", "content-encoding", "content-md5", "content-range",
		"digest", "content-digest", "repr-digest", "signature",
		"signature-input", "etag", "last-modified", "accept-ranges",
		"if-match", "if-none-match", "if-modified-since",
		"if-unmodified-since", "if-range",
		"connection", "proxy-connection", "keep-alive", "proxy-authenticate",
		"proxy-authorization", "te", "trailer", "transfer-encoding", "upgrade":
		return true
	}
	return strings.HasPrefix(lower, "x-amz-") ||
		strings.HasPrefix(lower, "x-goog-")
}
