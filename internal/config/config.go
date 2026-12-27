// Copyright (C) 2026 Joseph Cumines
//
// This program is free software: you can redistribute it and/or modify
// it under the terms of the GNU General Public License as published by
// the Free Software Foundation, either version 3 of the License, or
// (at your option) any later version.
//
// This program is distributed in the hope that it will be useful,
// but WITHOUT ANY WARRANTY; without even the implied warranty of
// MERCHANTABILITY or FITNESS FOR A PARTICULAR PURPOSE.  See the
// GNU General Public License for more details.
//
// You should have received a copy of the GNU General Public License
// along with this program.  If not, see <https://www.gnu.org/licenses/>.

// Package config models the sectioned, provider-centric configuration of
// ai-concurrency-shaper.
//
// The concept model is Provider → Account → Access. A Provider is an upstream
// LLM system (identity + connection + upstream-behavior tuning). Accounts are a
// reserved, future layer for per-account limits under a provider-scoped shared
// ceiling. Access (the -prefix mount and route patterns) is an orthogonal
// concern: how a provider is exposed on the shared HTTP server.
//
// Stage 1 exercises exactly one provider per mount with a single anonymous
// account, but the model (and the parser's section registry below) keeps the
// three layers distinct.
package config

import (
	"context"
	"crypto/tls"
	"crypto/x509"
	"errors"
	"fmt"
	"maps"
	"net/http"
	"net/url"
	"sync"
	"time"

	"github.com/joeycumines/ai-concurrency-shaper/internal/auth"
	"github.com/joeycumines/ai-concurrency-shaper/internal/circuitbreaker"
	"github.com/joeycumines/ai-concurrency-shaper/internal/metrics"
	"github.com/joeycumines/ai-concurrency-shaper/internal/proxy"
	"github.com/joeycumines/ai-concurrency-shaper/internal/queue"
	"github.com/joeycumines/ai-concurrency-shaper/internal/rcclient"
	"github.com/joeycumines/ai-concurrency-shaper/internal/route"
	"github.com/joeycumines/ai-concurrency-shaper/internal/transcode"
)

// Scope identifies a configuration section type. Section scopes are the parser's
// registry of what a flag may do and where it may appear. scopeAccount exists
// so the concept is materialized and reserved, even though account sections are
// rejected before use.
type Scope int

const (
	scopeServer Scope = iota
	scopeProvider
	scopeAccount // reserved: not yet user-facing
)

func (s Scope) String() string {
	switch s {
	case scopeServer:
		return "server"
	case scopeProvider:
		return "provider"
	case scopeAccount:
		return "account"
	default:
		return fmt.Sprintf("scope(%d)", int(s))
	}
}

// Config is the root of the parsed configuration: server-wide settings plus one
// Provider per --provider section (or a single implicit provider in legacy mode).
//
// Config is safe to read after Parse and ResolveAndValidate complete; it is not
// safe to mutate concurrently.
type Config struct {
	Server    Server
	Providers []*Provider

	// modelTable holds the parsed and validated -model-table entries, frozen
	// by resolveModelTable during ResolveAndValidate. Empty means the table is
	// not configured and every provider keeps its legacy model resolution.
	modelTable []modelTableEntry
	// modelTableByProvider holds, per effective provider name, the frozen
	// entries that name that provider in input order.
	modelTableByProvider map[string][]modelTableEntry
	// catalogSuites holds the validated -catalog-suite mounts.
	catalogSuites []CatalogSuiteConfig
	// ephemeralReasoningCodec is the process-scoped codec shared by every
	// provider that transcodes without a configured envelope key. It is
	// rebuilt by ResolveAndValidate and cleared by Close.
	ephemeralReasoningCodec *transcode.ReasoningCodec
	// principalResolvers holds one resolver per distinct effective principal
	// configuration, shared by every provider that resolves to it and closed
	// by Close.
	principalResolvers []transcode.PrincipalResolver
	// serverCollector holds server-scope metrics (JWKS refresh outcomes),
	// rebuilt by ResolveAndValidate.
	serverCollector *metrics.ServerCollector
	// referenceStores holds one reference store per distinct configuration,
	// shared by every provider that resolves to it and closed by Close.
	referenceStores []transcode.ReasoningReferenceStore
	// referenceStoresByIdentity reuses a live store across resolves: a second
	// ResolveAndValidate with the same store configuration must not dial a
	// second pool while requests may still hold the first. Close closes each
	// accumulated store exactly once.
	referenceStoresByIdentity map[string]transcode.ReasoningReferenceStore
	// keyring is the fleet-wide atomically reloadable envelope key state.
	keyring *transcode.EnvelopeKeyring
	// envelopeSettings and envelopeStores are the resolved per-provider
	// transport configuration, re-applied to every reloaded codec so a key
	// reload never changes modes or stores.
	envelopeSettings []envelopeSettings
	envelopeStores   []transcode.ReasoningReferenceStore
	// reloadMu serializes keyring reloads.
	reloadMu sync.Mutex
}

// Server holds the server/global section settings (legacy -bind/-tui/-version).
type Server struct {
	Bind    string
	TUI     bool
	Version bool
	// BindTLS enables inbound TLS on the listen address (-bind-tls), with
	// BindCert/BindKey as its certificate and BindClientCA enabling verified
	// client certificates (mTLS). Material flags accept file:PATH or
	// base64:VALUE.
	BindTLS      bool
	BindCert     string
	BindKey      string
	BindClientCA string
	inboundTLS   *tls.Config
	// MetricsBind is the dedicated listen address for the Prometheus
	// /metrics endpoint (-metrics-bind). Empty disables the endpoint.
	MetricsBind string
	// ModelTable holds the raw -model-table entries: each occurrence names one
	// global model identity as surrogate@provider=wire[;facts]. The table is a
	// single global namespace; ResolveAndValidate parses and freezes it.
	ModelTable []string
	// CatalogSuites holds the raw -catalog-suite entries mounting virtual catalog suites.
	CatalogSuites []string
	// TranscodeEnvelopeKeys holds the raw server-scope
	// -transcode-envelope-key sources. A provider section may override them
	// with its own; an empty server list and an empty provider list enable
	// the ephemeral process key on providers that transcode.
	TranscodeEnvelopeKeys []string
	// Principal holds the server-scope principal-resolver settings; a
	// provider inherits every field it does not set itself.
	Principal principalSettings
	// Envelope holds the server-scope reasoning-envelope tuning; a provider
	// inherits every field it does not set itself.
	Envelope envelopeSettings
	// TranscodeEnvelopeKeyExecTimeout bounds an exec: key helper.
	TranscodeEnvelopeKeyExecTimeout time.Duration
	// TranscodeEnvelopeKeyReloadInterval enables periodic keyring reloads.
	TranscodeEnvelopeKeyReloadInterval time.Duration
	// Help is set by -h/-help at server scope (or legacy top level): the
	// caller prints usage and exits 0 instead of running the proxy.
	Help bool

	// ---- Embedded RC server (server scope) ----

	// RCBind is the listen address for the embedded RemoteControl.NetConn
	// gRPC server (-rc-server-bind). Empty disables the embedded server.
	RCBind string
	// RCTLS enables TLS on the embedded RC server listener.
	RCTLS bool
	// RCCA is the CA for client certificate verification on the embedded RC
	// server (file:|base64:). When set, mTLS is enforced.
	RCCA string
	// RCCert is the server certificate for the embedded RC server (file:|base64:).
	RCCert string
	// RCKey is the server private key for the embedded RC server (file:|base64:).
	RCKey string

	// rcServerConfig is the resolved embedded RC server configuration,
	// populated by ResolveAndValidate. Nil when -rc-server-bind is empty.
	rcServerConfig *rcclient.ServerConfig
}

// Provider is one upstream LLM system plus its access mount and upstream-behavior
// tuning. All upstream-behavior knobs default at provider scope; a future
// Account layer inherits them with per-account overrides.
type Provider struct {
	// Name is the display/identity label. Empty derives from the upstream host
	// when multiple providers are configured. A single unnamed provider renders
	// as "⚡ shaper" in the TUI.
	Name string
	// Upstream is the base URL of the provider (scheme + host required).
	Upstream string
	// Prefix is the access mount path; "" = bare root. With more than one
	// provider every provider needs a distinct, non-overlapping prefix.
	Prefix string
	// Limits holds repeatable -limit route patterns for this provider.
	Limits []string
	// Help is set by -h/-help inside a --provider section: the caller prints
	// usage and exits 0 instead of running the proxy.
	Help bool

	// ---- Upstream-behavior tuning (provider scope) ----

	Concurrency       int
	GlobalConcurrency int
	LimitAll          bool
	QueueTimeout      time.Duration
	QueueDepth        int
	QueueComments     time.Duration
	RetryMax          int
	// RetryMaxBodyMB is the max request body size in MiB retained for replay by
	// the proxy retry transport. It propagates as the default RetryReplayBytes
	// for any transcoded route mapping where RetryReplayBytes is unset (zero).
	RetryMaxBodyMB         int64
	RetryWaitMin           time.Duration
	RetryWaitMax           time.Duration
	RetryMinDelay          time.Duration
	RetrySkipOn429         bool
	ReleaseCooldown        time.Duration
	CancelCooldown         time.Duration
	FailureHold            time.Duration
	AdaptiveHeadroom       bool
	AdaptiveHeadroomWindow time.Duration
	DisableKeepAlives      bool

	// ---- Upstream authentication (provider scope) ----

	// AuthSource names where the upstream credential comes from:
	// "env:VAR", "file:PATH", "exec:<JSON argv>", or the literal "none"
	// (strip-only hygiene). Credentials from "env:VAR" and "file:PATH" are
	// resolved once at startup and wrapped as static secrets across both
	// passthrough and transcoded routes; rotating them requires a restart.
	// "exec:" is the rotation exception: the command's output is cached
	// for AuthSourceTTL and re-acquired while the process runs.
	// Empty disables upstream authentication entirely: requests are
	// forwarded verbatim, exactly as they always have been.
	AuthSource string
	// AuthSourceTTL is how long an exec: credential is used before it is
	// re-acquired. Required (> 0) with exec:, rejected with any other
	// source.
	AuthSourceTTL time.Duration
	// AuthSourceTimeout bounds one run of the exec: command. Must be > 0;
	// setting it with any other source is rejected.
	AuthSourceTimeout time.Duration
	// AuthMode selects how the credential is attached upstream:
	// "auto" (default when a source is set), "none", "bearer", "x-api-key",
	// "api-key", "goog-api-key", or "header:<NAME>". Auto derives from the upstream host.
	AuthMode string
	// AuthHeader names the injection target when AuthMode is header.
	AuthHeader string
	// AnthropicVersion is applied as the Anthropic-Version header when the
	// resolved mode is x-api-key.
	AnthropicVersion string

	// ChatGPT subscription authentication is explicitly selected per mount.
	ChatGPTProfile        string
	ChatGPTCredentialFile string
	ChatGPTSharedCodex    bool
	ChatGPTIssuer         string
	ChatGPTClientID       string
	ChatGPTHostIDFile     string
	ChatGPTAccountID      string
	ChatGPTUserID         string
	ChatGPTOAuthCA        string
	ChatGPTLogin          string
	ChatGPTCallback       string
	ChatGPTTransport      string
	// ChatGPTGatewayHeader names the inbound header an enterprise gateway
	// delivers the caller's inference credential in. It replaces the mount's
	// stored credential for every exchange and is consumed before forwarding.
	ChatGPTGatewayHeader string
	// ChatGPTResponsesLite selects the Responses-Lite request shape.
	ChatGPTResponsesLite bool
	// ChatGPTCatalogClientVersion enables the startup model-catalog fetch,
	// sent as client_version. Empty disables it.
	ChatGPTCatalogClientVersion string

	// chatGPTLiteModels are the upstream models the fetched catalog marks as
	// Responses-Lite.
	chatGPTLiteModels map[string]struct{}

	// ---- Transcoding (provider scope) ----

	TranscodeRoutes            []string
	TranscodeResponsesChat     bool
	TranscodeResponsesMessages bool
	TranscodeMessagesChat      bool
	TranscodeGeminiChat        bool
	TranscodeGeminiResponses   bool
	TranscodeGeminiMessages    bool
	TranscodeResponsesGemini   bool
	TranscodeMessagesGemini    bool
	TranscodeMessagesResponses bool
	// NativeRouteFlags holds the raw -native-route values; resolved into
	// NativeRoute declarations by resolveTranscode.
	NativeRouteFlags []string
	// NativeTruncateEnums opts this provider's native routes into
	// oversized tool-schema enum truncation (-native-truncate-enums),
	// gated by the merged loss policy's tool_schema_enum_size approval.
	// Off by default: native serving stays byte-identical.
	NativeTruncateEnums bool
	// NativeNormalizeAgentContext opts this provider's native Responses
	// routes into rewriting call_id-less named function_call_output items
	// (Codex untrusted agent context) as user messages carrying the
	// <external_NAME>...</external_NAME> markup (-native-normalize-agent-context).
	// Off by default: native serving stays byte-identical.
	NativeNormalizeAgentContext bool
	// Opencode enables first-party header emission for this provider.
	Opencode bool
	// OpencodeUserAgent and OpencodeClient override the pinned
	// first-party values when the client did not supply its own.
	OpencodeUserAgent           string
	OpencodeClient              string
	TranscodeStrictDefaults     bool
	TranscodeAllowLosses        []string
	TranscodeChatCapabilities   []string
	TranscodeAllowClientQuery   []string
	TranscodeConsumeClientQuery []string
	TranscodeModelMap           []string
	TranscodeProfiles           []string
	TranscodeMaxRequestMB       int64
	TranscodeFlowLogDir         string
	TranscodeMaxResponseMB      int64
	TranscodeContinuity         bool
	TranscodeContinuityCap      int
	TranscodeContinuityTTL      time.Duration
	TranscodeSignatureCap       int
	TranscodeSignatureTTL       time.Duration
	TranscodeSignatureMaxBytes  int64
	TranscodeSignatureMaxEntry  int
	TranscodeAuth               string
	TranscodeAuthSource         string
	TranscodeAuthHeader         string
	TranscodeAnthropicVersion   string
	TranscodeAnthropicPing      time.Duration
	// TranscodeChatReasoningReplay selects which provider reasoning member is
	// captured and restored on chat exchanges.
	TranscodeChatReasoningReplay string
	// TranscodeGeminiSignaturePlaceholder is the literal sent for a Gemini
	// function call with no stored thought signature.
	TranscodeGeminiSignaturePlaceholder string
	// TranscodeGeminiAutoContinue follows the upstream's continuation hops
	// automatically, and TranscodeGeminiMaxContinuations bounds them.
	TranscodeGeminiAutoContinue     bool
	TranscodeGeminiMaxContinuations int
	// TranscodeAnthropicBlockBinding is the provider's thinking block_binding
	// prefix-mismatch behavior for a Messages upstream: off, error, or
	// drop_block.
	TranscodeAnthropicBlockBinding string
	// TranscodeAnthropicThinkingCascade is the thinking-run gap policy for a
	// Messages upstream: prune-prefix, drop-all, or none.
	TranscodeAnthropicThinkingCascade string
	// TranscodeResponsesReasoningIDPolicy is preserve or omit for replayed
	// Responses reasoning ids.
	TranscodeResponsesReasoningIDPolicy string
	// TranscodeResponsesIncludeEncryptedReasoning adds the encrypted-reasoning
	// include to a Responses request (default true).
	TranscodeResponsesIncludeEncryptedReasoning bool
	TranscodeEnvelopeKeys                       []string

	// Principal holds this provider's principal-resolver settings, merged
	// over the server scope field by field.
	Principal principalSettings
	// Envelope holds this provider's reasoning-envelope tuning, merged over
	// the server scope field by field.
	Envelope envelopeSettings
	// principalResolver is the resolved pre-admission resolver (nil in auto
	// mode), assigned by ResolveAndValidate.
	principalResolver transcode.PrincipalResolver
	// TranscodeEnvelopeAccountDomain is the explicit account-domain override
	// for reasoning envelopes; empty derives it from the upstream target and
	// the credential source.
	TranscodeEnvelopeAccountDomain string
	// TranscodeReasoningGroup widens the target-compatibility axis to a
	// named group of models known to share a backend.
	TranscodeReasoningGroup string

	// ---- Circuit breaker (provider scope) ----

	CBEnabled     bool
	CBThreshold   int
	CBWindow      time.Duration
	CBOpenTimeout time.Duration
	CBMaxOpen     time.Duration
	CBPenalty     time.Duration
	CBMaxPenalty  time.Duration

	// ---- Upstream connection TLS trust (provider scope) ----
	//
	// These configure the TLS handshake the PROXY performs itself over the
	// connection it opens: direct dialing, and the RC tunnel when the RC
	// server only moves bytes (-rc-server without -rc-terminate-tls). They
	// are rejected under -rc-terminate-tls, where the handshake happens at
	// the RC server and only the -rc-target-* options apply.
	//
	// UpstreamCA is a CA for verifying the upstream certificate
	// (file:|base64:). UpstreamInsecure skips verification. UpstreamServerName
	// overrides the expected server name.
	UpstreamCA         string
	UpstreamInsecure   bool
	UpstreamServerName string

	// ---- Upstream transport and Sesame endpoint options (provider scope) ----

	// Transport is the upstream transport mode: direct | sesame.
	Transport string
	// SesameEndpoint is the sesame endpoint URL (e.g. https://host:port).
	SesameEndpoint string
	// SesameTokenEnv is the environment variable name providing the sesame token.
	SesameTokenEnv string
	// SesameCACert/ClientCert/ClientKey/ServerName configure mTLS to the sesame endpoint.
	SesameCACert     string
	SesameClientCert string
	SesameClientKey  string
	SesameServerName string

	// ---- RemoteControl.NetConn dial target (provider scope) ----

	// RCServer is the RC server address (host:port) for this provider's
	// upstream dialing (-rc-server). Empty disables RC dialing.
	RCServer string
	// RCChannelTLS enables TLS on the gRPC channel to the RC server.
	RCChannelTLS bool
	// RCChannelCert/RCChannelKey are the client certificate and key for
	// mTLS on the gRPC channel (file:|base64:).
	RCChannelCert string
	RCChannelKey  string
	// RCChannelCA is the CA for verifying the RC server's certificate (file:|base64:).
	RCChannelCA string
	// RCChannelServerName overrides the TLS SNI for the gRPC channel.
	RCChannelServerName string
	// RCChannelInsecure disables TLS certificate verification on the gRPC channel.
	RCChannelInsecure bool
	// RCDialTimeout bounds the remote dial operation.
	RCDialTimeout time.Duration
	// RCTerminateTLS requests TLS termination at the RC server. The
	// RCTarget* fields below configure that handshake and are rejected
	// unless RCTerminateTLS is set.
	RCTerminateTLS bool
	// RCTargetServerName is the SNI for the remote TLS handshake.
	RCTargetServerName string
	// RCTargetALPN is the ALPN protocol list for the remote TLS handshake.
	RCTargetALPN []string
	// RCTargetMinVersion/RCTargetMaxVersion constrain the remote TLS version.
	RCTargetMinVersion string
	RCTargetMaxVersion string
	// RCTargetClientHello is the decomposed wire-level ClientHelloSpec for
	// the upstream handshake, as protojson (file:PATH, base64:DATA, or
	// inline JSON). Empty leaves the engine default; the server fails
	// closed on any dimension it cannot honour exactly.
	RCTargetClientHello string
	// RCTargetInsecure disables certificate verification on the remote TLS handshake.
	RCTargetInsecure bool
	// RCTargetCA/RCTargetCert/RCTargetKey are the CA and client credentials
	// for the remote TLS handshake (file:|base64:).
	RCTargetCA   string
	RCTargetCert string
	RCTargetKey  string
	// RCProxyHop is the repeatable proxy hop specification for egress
	// chaining ahead of the target dial: TYPE@ADDRESS[;user=U][;pass=P][;header=H].
	RCProxyHop []string
	// RCFlowControl advertises flow-control support on the stream.
	RCFlowControl bool
	// RCOpportunisticTLS advertises opportunistic TLS upgrade support.
	RCOpportunisticTLS bool
	// RCWindowSize is the flow-control window size (0 = server default).
	// Requires RCFlowControl.
	RCWindowSize int

	// -- resolved state (populated by ResolveAndValidate) --

	upstream          *url.URL
	patterns          []route.Pattern
	matcher           *route.Matcher
	defaultLimiter    *queue.Limiter
	globalLimiter     *queue.Limiter
	routeLimiters     map[string]*queue.Limiter
	breaker           *circuitbreaker.Breaker
	maxIdlePerHost    int
	authPolicy        *auth.AuthPolicy
	transcodeMappings []proxy.TranscodeMapping
	nativeRoutes      []proxy.NativeRoute
	opencodePreset    transcode.OpencodePreset
	// rcDialer is the resolved RC dialer for this provider, or nil when RC
	// dialing is not configured.
	rcDialer *rcclient.Dialer
	// rcToken is the sesame channel credential resolved once from
	// -sesame-token-env during resolveRC, or empty. Held for the RC
	// channel's per-RPC credentials; never logged or journaled.
	rcToken string
	// derivedSesame records which sesame/RCServer fields the LAST resolve
	// computed rather than read from operator input. A repeated resolve
	// clears exactly those, so a value the caller set directly (a Provider
	// built programmatically, without Parse) survives, while a value derived
	// from a since-removed flag does not linger.
	derivedSesame derivedSesameFields
	// derivedName is the Name the last resolve derived from the upstream
	// host (multi-provider mode), or empty. The next resolve clears Name
	// while it still holds that value, so the name follows the upstream.
	derivedName string
	// explicitFlags maps the provider-scoped flag names the operator set
	// (as opposed to defaults) to their parsed value strings, recorded by
	// Parse via FlagSet.Visit. Resolution uses it only where a value is
	// semantically required; explicitness is explicitProviderFlags.
	explicitFlags map[string]string
	// explicitProviderFlags records only which provider-scoped flags were
	// set, keeping provenance separate from recorded values.
	explicitProviderFlags map[string]struct{}
	// modelCatalog is this provider's frozen catalog snapshot, built from its
	// model-table subset and resolved mappings. Nil when no table names it.
	modelCatalog *transcode.CatalogConfig
	// continuityStore is the shared continuity store for this provider's
	// transcoded routes. Nil when continuity is not enabled.
	continuityStore *transcode.ContinuityStore
	// geminiSignatureStore is the shared thought-signature store for this
	// provider's Gemini-upstream mappings. Nil when no mapping targets
	// gemini.
	geminiSignatureStore *transcode.GeminiSignatureStore
}

// TranscodeMappings returns the resolved transcode route mappings for this provider,
// deep-cloning internal maps to prevent caller mutations.
func (p *Provider) TranscodeMappings() []proxy.TranscodeMapping {
	out := make([]proxy.TranscodeMapping, len(p.transcodeMappings))
	for i, m := range p.transcodeMappings {
		out[i] = cloneTranscodeMapping(m)
	}
	return out
}

func cloneTranscodeMapping(m proxy.TranscodeMapping) proxy.TranscodeMapping {
	cloned := m
	if m.Mapping.ModelMap.Exact != nil {
		exact := make(map[string]transcode.ModelMapping, len(m.Mapping.ModelMap.Exact))
		maps.Copy(exact, m.Mapping.ModelMap.Exact)
		cloned.Mapping.ModelMap.Exact = exact
	}
	if m.Mapping.ProfileMap.Profiles != nil {
		profiles := make(map[string]transcode.ProfileMapping, len(m.Mapping.ProfileMap.Profiles))
		maps.Copy(profiles, m.Mapping.ProfileMap.Profiles)
		cloned.Mapping.ProfileMap.Profiles = profiles
	}
	if m.Mapping.LossPolicy.Allowed != nil {
		allowed := make(map[transcode.Feature]struct{}, len(m.Mapping.LossPolicy.Allowed))
		maps.Copy(allowed, m.Mapping.LossPolicy.Allowed)
		cloned.Mapping.LossPolicy.Allowed = allowed
	}
	if m.Mapping.AllowedClientQuery != nil {
		query := make(map[string]struct{}, len(m.Mapping.AllowedClientQuery))
		maps.Copy(query, m.Mapping.AllowedClientQuery)
		cloned.Mapping.AllowedClientQuery = query
	}
	if m.Mapping.ConsumedClientQuery != nil {
		query := make(map[string]struct{}, len(m.Mapping.ConsumedClientQuery))
		maps.Copy(query, m.Mapping.ConsumedClientQuery)
		cloned.Mapping.ConsumedClientQuery = query
	}
	if m.Mapping.SubscriptionLiteModels != nil {
		lite := make(map[string]struct{}, len(m.Mapping.SubscriptionLiteModels))
		maps.Copy(lite, m.Mapping.SubscriptionLiteModels)
		cloned.Mapping.SubscriptionLiteModels = lite
	}
	return cloned
}

// NativeRoutes returns the resolved natively served routes for this
// provider, deep-cloning internal maps to prevent caller mutations.
func (p *Provider) NativeRoutes() []proxy.NativeRoute {
	out := make([]proxy.NativeRoute, len(p.nativeRoutes))
	for i, n := range p.nativeRoutes {
		cloned := n
		if n.ModelMap.Exact != nil {
			exact := make(map[string]transcode.ModelMapping, len(n.ModelMap.Exact))
			maps.Copy(exact, n.ModelMap.Exact)
			cloned.ModelMap.Exact = exact
		}
		if n.LossPolicy.Allowed != nil {
			allowed := make(map[transcode.Feature]struct{}, len(n.LossPolicy.Allowed))
			maps.Copy(allowed, n.LossPolicy.Allowed)
			cloned.LossPolicy.Allowed = allowed
		}
		out[i] = cloned
	}
	return out
}

// OpencodePreset returns the resolved first-party header preset for this
// provider. The zero preset is disabled.
func (p *Provider) OpencodePreset() transcode.OpencodePreset {
	return p.opencodePreset
}

// UpstreamURL returns the parsed upstream URL.
func (p *Provider) UpstreamURL() *url.URL { return p.upstream }

// Patterns returns the provider's parsed route patterns.
func (p *Provider) Patterns() []route.Pattern {
	out := make([]route.Pattern, len(p.patterns))
	copy(out, p.patterns)
	return out
}

// Matcher returns the provider's route matcher.
func (p *Provider) Matcher() *route.Matcher { return p.matcher }

// DefaultLimiter returns the provider's default concurrency limiter.
func (p *Provider) DefaultLimiter() *queue.Limiter { return p.defaultLimiter }

// GlobalLimiter returns the provider's global limiter, or nil when disabled.
func (p *Provider) GlobalLimiter() *queue.Limiter { return p.globalLimiter }

// RouteLimiters returns a copy of the provider's per-route/group limiters,
// so caller mutation cannot change live provider behavior.
func (p *Provider) RouteLimiters() map[string]*queue.Limiter {
	if p.routeLimiters == nil {
		return nil
	}
	out := make(map[string]*queue.Limiter, len(p.routeLimiters))
	maps.Copy(out, p.routeLimiters)
	return out
}

// Breaker returns the provider's circuit breaker, or nil when disabled.
func (p *Provider) Breaker() *circuitbreaker.Breaker { return p.breaker }

// MaxIdleConnsPerHost returns the transport's per-host idle connection pool
// size derived from the provider's limiters.
func (p *Provider) MaxIdleConnsPerHost() int { return p.maxIdlePerHost }

// AuthPolicy returns the provider's resolved upstream authentication policy,
// or nil when no -auth-source/-auth-mode was configured: nil means requests
// are forwarded verbatim with no stripping or injection.
func (p *Provider) AuthPolicy() *auth.AuthPolicy { return p.authPolicy }

// RCDialer returns the provider's resolved RemoteControl.NetConn dialer, or
// nil when -rc-server was not configured: nil means upstream connections
// dial directly through the default transport.
func (p *Provider) RCDialer() *rcclient.Dialer { return p.rcDialer }

// ConfigureUpstreamDial routes a transport's upstream connections through the
// provider's RemoteControl.NetConn stream when -rc-server is configured.
func (p *Provider) ConfigureUpstreamDial(transport *http.Transport) {
	if p.rcDialer == nil {
		return
	}
	transport.DialContext = p.rcDialer.DialContext
	if p.rcDialer.RemoteTerminate() {
		// TLS is terminated at the RC server: the returned connection already
		// carries the decrypted stream, so the transport must not perform its
		// own TLS handshake over it.
		transport.DialTLSContext = p.rcDialer.DialContext
	}
}

// UpstreamTLSConfig builds the TLS configuration for the proxy's own
// upstream handshake (direct dialing, or the RC tunnel where the RC server
// only moves bytes). It returns nil when no trust flag is set, keeping the
// previous behavior of verifying against the system roots. The CA reference
// is decoded at startup — once discarded during resolve validation, once
// rebuilt when the transport is constructed — so a CA that fails to parse
// as PEM is a startup error, never a per-request surprise.
func (p *Provider) UpstreamTLSConfig() (*tls.Config, error) {
	if p.UpstreamCA == "" && !p.UpstreamInsecure && p.UpstreamServerName == "" {
		return nil, nil
	}
	cfg := &tls.Config{
		ServerName:         p.UpstreamServerName,
		InsecureSkipVerify: p.UpstreamInsecure,
	}
	ca, err := rcclient.DecodeMaterial(p.UpstreamCA)
	if err != nil {
		return nil, fmt.Errorf("upstream CA: %w", err)
	}
	if len(ca) > 0 {
		pool := x509.NewCertPool()
		if !pool.AppendCertsFromPEM(ca) {
			return nil, errors.New("upstream CA: invalid PEM")
		}
		cfg.RootCAs = pool
	}
	return cfg, nil
}

// RCServerConfig returns the resolved embedded RC server configuration, or
// nil when -rc-server-bind was not configured.
func (s *Server) RCServerConfig() *rcclient.ServerConfig { return s.rcServerConfig }

// Account is reserved for the future multi-account layer: per-account keys and
// limits cooperating under a provider-scoped shared ceiling. Declared as a type
// now so the concept is materialized, but stage 1 never populates it and the
// CLI rejects --account sections.
type Account struct {
	Name   string
	Config Provider // inherits provider defaults, overrides per-account (reserved)
}

// ResolveAndValidate normalizes the parsed configuration and constructs each
// provider's runtime objects: route limiters, the default/global limiters, the
// route matcher, the circuit breaker, and the transport's per-host idle
// connection count. It must run before any socket binds, so every failure here is
// reported before the server starts.
//
// Parse handles mode legality (legacy vs sectioned). This function owns the
// semantic rules:
//
//  1. No providers → error.
//  2. Per-provider -upstream required; URL must parse with an http(s) scheme.
//  3. Value validation: concurrency >= 1, cooldowns/durations >= 0 (the
//     queue limiter constructor panics on invalid input, and stdlib flag does not
//     reject negative durations). Every duration/size value that reaches the
//     limiter, the proxy, or the circuit breaker is rejected here first, so the
//     panicking constructors are unreachable with invalid input; breaker values
//     are only checked (strictly positive) when the breaker is enabled.
//  4. -limit patterns parse via route.Parse.
//  5. With >1 providers: every provider needs a non-empty -prefix; prefixes
//     normalize to trailing-slash-free paths and must not overlap; unnamed
//     providers get derived names that must be unique.
func (c *Config) ResolveAndValidate() error {
	if err := c.resolveAndValidate(); err != nil {
		// A failed resolution must not leave live resources behind: each
		// provider's RC dialer holds an open gRPC channel, and main.go
		// registers its close defer only after a SUCCESSFUL resolve. Closing
		// here is idempotent, so a caller that keeps a partially resolved
		// Config for inspection still owns nothing that leaks.
		c.Close()
		return err
	}
	return nil
}

// Close releases every resource the resolved configuration owns. It is
// idempotent and safe to call on a partially resolved Config.
func (c *Config) Close() {
	c.Server.inboundTLS = nil
	c.Server.rcServerConfig = nil
	c.ephemeralReasoningCodec = nil
	for _, resolver := range c.principalResolvers {
		_ = resolver.Close()
	}
	c.principalResolvers = nil
	for _, store := range c.referenceStores {
		_ = store.Close()
	}
	c.referenceStores = nil
	// The identity map would hand a closed store to the next resolve; a
	// re-resolve after Close must build fresh ones.
	c.referenceStoresByIdentity = nil
	c.envelopeStores = nil
	for _, p := range c.Providers {
		p.closeRCDialer()
		// The channel credential belongs to the dialer: a failed resolve
		// may not have reached this provider's reset, and must not leave the
		// earlier secret attached to it. So do the derived name and values
		// derived from a former sesame endpoint: a failed resolve that never
		// reached resolveRC must not leave them behind on the provider.
		p.rcToken = ""
		p.resetDerivedResolveState()
		for i := range p.transcodeMappings {
			p.transcodeMappings[i].Mapping.ReasoningCodec = nil
		}
	}
}

// resetDerivedResolveState clears the provider state a previous resolve
// derived rather than read from input: a name derived from the upstream host
// (unless the caller has since assigned a different one) and the values
// derived from -sesame-endpoint.
func (p *Provider) resetDerivedResolveState() {
	if p.derivedName != "" && p.Name == p.derivedName {
		p.Name = ""
	}
	p.derivedName = ""
	p.resetDerivedSesameState()
}

func (c *Config) resolveAndValidate() error {
	if len(c.Providers) == 0 && len(c.Server.CatalogSuites) == 0 {
		return errors.New("no providers configured")
	}

	c.ephemeralReasoningCodec = nil

	multi := len(c.Providers) > 1

	// A name an earlier resolve derived from the upstream host is derived
	// state, not input: it is recomputed from the current upstream. A name
	// the caller assigned since (anything but the derived value) survives.
	// Values derived from -sesame-endpoint are likewise reset before any
	// check can fail.
	for _, p := range c.Providers {
		p.resetDerivedResolveState()
	}

	for i, p := range c.Providers {
		if err := p.validateBasic(i, multi); err != nil {
			return err
		}
	}

	if multi {
		if err := validateMulti(c.Providers); err != nil {
			return err
		}
	}

	if err := c.resolveModelTable(); err != nil {
		return err
	}

	if err := c.resolveCatalogSuites(); err != nil {
		return err
	}

	if err := c.Server.resolveRC(); err != nil {
		return err
	}
	if err := c.Server.validateInboundTLS(); err != nil {
		return err
	}
	for _, p := range c.Providers {
		if err := p.validatePrincipalSettings(p.effectivePrincipalSettings(c.Server.Principal), &c.Server); err != nil {
			return fmt.Errorf("provider %q: %w", effectiveName(p), err)
		}
	}

	for i, p := range c.Providers {
		if err := p.resolve(i, multi, c.modelTableByProvider[effectiveName(p)]); err != nil {
			return err
		}
	}

	// The server collector exists before the stores are created: their
	// operation counters and gauges register with it.
	c.serverCollector = metrics.NewServerCollector()
	// Envelope codecs are assigned after every provider resolves: a provider
	// with an explicit key must recognise another provider's key identifier as
	// a sibling, which is only knowable once every key list has been loaded.
	if err := c.resolveReasoningEnvelopes(); err != nil {
		return err
	}
	// Principal resolvers depend on the bind TLS settings, so they resolve
	// once every provider and the server are final.
	if err := c.resolvePrincipalResolvers(); err != nil {
		return err
	}
	// Reading a subscription credential can refresh and persist tokens, and the
	// catalog fetch is network I/O with it, so both wait until every check on
	// every provider has passed.
	for i, p := range c.Providers {
		if err := p.resolveChatGPTSubscription(context.Background()); err != nil {
			if multi {
				return fmt.Errorf("provider section %d: %w", i+1, err)
			}
			return err
		}
	}
	return nil
}

// EffectiveName is the provider name the global model table references: the
// validated Name when set, otherwise the same host derivation validateMulti
// applies, so the single-provider legacy mode has a stable table key too.
func (p *Provider) EffectiveName() string {
	if p.Name != "" {
		return p.Name
	}
	if p.upstream == nil {
		return ""
	}
	return deriveName(p.upstream.Hostname())
}

func effectiveName(p *Provider) string {
	return p.EffectiveName()
}

// validateMulti enforces the multi-provider access rules: distinct non-empty,
// non-overlapping prefixes, and unique derived names.
func validateMulti(providers []*Provider) error {
	for i, p := range providers {
		if p.Prefix == "" {
			if p.Name == "" {
				return fmt.Errorf("provider section %d: requires -prefix when multiple providers are configured", i+1)
			}
			return fmt.Errorf("provider %q requires -prefix when multiple providers are configured", p.Name)
		}
	}

	// Derive names first so the overlap error below can name each provider
	// even when -name was not given (its derived label appears, not the raw
	// upstream host). Derived names must be unique; explicit names collide
	// with anything.
	seen := make(map[string]int, len(providers))
	for i, p := range providers {
		if p.Name == "" {
			p.Name = deriveName(p.upstream.Hostname())
			p.derivedName = p.Name
		}
		if p.Name == "" {
			return fmt.Errorf("provider section %d: unable to derive a name from upstream %q", i+1, p.upstream.Host)
		}
		if prev, dup := seen[p.Name]; dup {
			return fmt.Errorf("duplicate provider name %q (providers %d and %d)", p.Name, prev+1, i+1)
		}
		seen[p.Name] = i
	}

	// Overlap: reject any pair where one prefix is a segment-wise prefix of
	// the other (they would alias each other on the shared dispatcher).
	for a := range providers {
		for b := a + 1; b < len(providers); b++ {
			if segmentsOverlap(providers[a].Prefix, providers[b].Prefix) {
				return fmt.Errorf(
					"provider prefixes overlap: %q (%s) and %q (%s)",
					providers[a].Prefix, nameLabel(providers[a]),
					providers[b].Prefix, nameLabel(providers[b]),
				)
			}
		}
	}
	return nil
}

// resolve constructs the provider's runtime objects. It runs after validateBasic
// and validateMulti, so the values are known-good. modelTable is this provider's
// frozen subset of the global -model-table (nil when the table is not configured).
func (p *Provider) resolve(index int, multi bool, modelTable []modelTableEntry) error {
	ctx := func() string {
		if !multi {
			return ""
		}
		return fmt.Sprintf("provider section %d: ", index+1)
	}

	patterns, err := p.parsePatterns()
	if err != nil {
		return fmt.Errorf("%s%w", ctx(), err)
	}
	p.patterns = patterns
	p.matcher = route.NewMatcher(patterns)

	p.defaultLimiter = queue.NewLimiterWithCooldown(p.Concurrency, p.ReleaseCooldown)

	// Optional runtime objects are rebuilt from the current inputs: one an
	// earlier resolve built must not survive its flag being turned off.
	p.globalLimiter = nil
	p.breaker = nil

	p.routeLimiters = routeLimiters(p.Limits, p.ReleaseCooldown)

	if p.GlobalConcurrency > 0 {
		p.globalLimiter = queue.NewLimiterWithCooldown(p.GlobalConcurrency, p.ReleaseCooldown)
	}

	if p.CBEnabled {
		p.breaker, err = circuitbreaker.New(
			circuitbreaker.WithFailureThreshold(p.CBThreshold),
			circuitbreaker.WithWindow(p.CBWindow),
			circuitbreaker.WithOpenTimeout(p.CBOpenTimeout),
			circuitbreaker.WithMaxOpenTimeout(p.CBMaxOpen),
			circuitbreaker.WithBasePenalty(p.CBPenalty),
			circuitbreaker.WithMaxPenalty(p.CBMaxPenalty),
		)
		if err != nil {
			return fmt.Errorf("%scircuit breaker config: %w", ctx(), err)
		}
	}

	if err := p.buildAuthPolicy(); err != nil {
		return fmt.Errorf("%s%w", ctx(), err)
	}

	if _, err := p.UpstreamTLSConfig(); err != nil {
		return fmt.Errorf("%s%w", ctx(), err)
	}

	if err := p.resolveTranscode(modelTable); err != nil {
		return fmt.Errorf("%s%w", ctx(), err)
	}

	if err := p.resolveRC(); err != nil {
		return fmt.Errorf("%s%w", ctx(), err)
	}

	p.resolveModelCatalog(modelTable)

	p.maxIdlePerHost = proxy.MaxIdleConnsPerHost(p.GlobalConcurrency, p.Concurrency, patterns, p.routeLimiters, p.LimitAll)
	return nil
}

// resolveRC validates the embedded RC server configuration when
// -rc-server-bind is set. Without it, stray server options are rejected
// rather than ignored. No socket is bound here; run() owns the listener.
func (s *Server) resolveRC() error {
	// A previous resolve may have installed a server config the current
	// inputs no longer ask for (or that fails to validate below): leaving it
	// would make main.go start an RC server they do not describe.
	s.rcServerConfig = nil
	if s.RCBind == "" {
		if s.RCTLS || s.RCCA != "" || s.RCCert != "" || s.RCKey != "" {
			return errors.New("rc-server TLS options require -rc-server-bind")
		}
		return nil
	}
	cfg := rcclient.ServerConfig{
		Bind: s.RCBind,
		TLS:  s.RCTLS,
		CA:   s.RCCA,
		Cert: s.RCCert,
		Key:  s.RCKey,
	}
	if err := cfg.Validate(); err != nil {
		return err
	}
	s.rcServerConfig = &cfg
	return nil
}
