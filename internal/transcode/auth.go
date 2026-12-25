package transcode

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strings"

	"github.com/joeycumines/ai-concurrency-shaper/internal/auth"
)

// Direct OpenAI clients use bearer authentication:
// https://github.com/openai/openai-go/blob/main/chatcompletion.go#L66-L70
//
// Direct Anthropic authentication and required version header:
// https://platform.claude.com/docs/en/api/overview#headers
//
// Azure OpenAI authentication:
// https://learn.microsoft.com/en-us/azure/ai-services/openai/reference#authentication
//
// Amazon Bedrock API keys:
// https://docs.aws.amazon.com/bedrock/latest/userguide/api-keys.html

// CredentialKind identifies the kind of an inbound credential.
type CredentialKind uint8

// CredentialKind values.
const (
	CredentialUnknown CredentialKind = iota
	CredentialBearer
	CredentialXAPIKey
	CredentialAPIKey
	CredentialGoogAPIKey
)

// Credential is one extracted inbound credential.
type Credential struct {
	Kind  CredentialKind
	Value string
}

// errAuthInboundCredential marks client-fault authentication errors: the
// request is rejected (4xx) rather than treated as an internal failure.
var errAuthInboundCredential = errors.New("invalid inbound credential")

// ExtractInboundCredential extracts exactly one unambiguous credential from
// the client headers. Multiple different credentials are an error; equal
// duplicate representations collapse to one.
func ExtractInboundCredential(h http.Header) (Credential, error) {
	var credentials []Credential

	for _, value := range h.Values("Authorization") {
		scheme, token, ok := strings.Cut(strings.TrimSpace(value), " ")
		if !ok || !strings.EqualFold(scheme, "Bearer") ||
			strings.TrimSpace(token) == "" {
			return Credential{}, fmt.Errorf(
				"%w: authorization must use a non-empty Bearer credential",
				errAuthInboundCredential,
			)
		}
		credentials = append(credentials, Credential{
			Kind:  CredentialBearer,
			Value: strings.TrimSpace(token),
		})
	}

	for _, value := range h.Values("X-Api-Key") {
		if value = strings.TrimSpace(value); value != "" {
			credentials = append(credentials, Credential{
				Kind:  CredentialXAPIKey,
				Value: value,
			})
		}
	}

	for _, value := range h.Values("Api-Key") {
		if value = strings.TrimSpace(value); value != "" {
			credentials = append(credentials, Credential{
				Kind:  CredentialAPIKey,
				Value: value,
			})
		}
	}

	for _, value := range h.Values("X-Goog-Api-Key") {
		if value = strings.TrimSpace(value); value != "" {
			credentials = append(credentials, Credential{
				Kind:  CredentialGoogAPIKey,
				Value: value,
			})
		}
	}

	if len(credentials) == 0 {
		return Credential{}, nil
	}

	first := credentials[0]
	for _, credential := range credentials[1:] {
		if credential.Value != first.Value {
			return Credential{}, fmt.Errorf(
				"%w: multiple different inbound credentials were supplied",
				errAuthInboundCredential,
			)
		}
	}

	// Equal duplicate representations collapse to one credential.
	return first, nil
}

// AuthMode is the configured target authentication mode.
type AuthMode string

// AuthMode values.
const (
	AuthAuto           AuthMode = "auto"
	AuthNone           AuthMode = "none"
	AuthBearer         AuthMode = "bearer"
	AuthXAPIKey        AuthMode = "x-api-key"
	AuthAPIKey         AuthMode = "api-key"
	AuthCustomHeader   AuthMode = "header"
	AuthExternalSigner AuthMode = "external-signer"
	AuthGoogAPIKey     AuthMode = "goog-api-key"
)

// SecretSource supplies an upstream secret on demand.
type SecretSource interface {
	Secret(context.Context) (string, error)
}

// staticSecretSource pins an already-resolved secret value: the mapping
// freeze contract resolves the credential once at handler construction, so
// a mutable custom source can never change live behavior.
type staticSecretSource string

func (s staticSecretSource) Secret(context.Context) (string, error) {
	return string(s), nil
}

// freezeSecretSource resolves source once. The trimmed value is pinned in a
// static source, except for an auth.DynamicSecretSource: that one is
// validated by the same eager resolution but retained, because its
// credential is meant to rotate.
func freezeSecretSource(ctx context.Context, source SecretSource) (SecretSource, error) {
	// A gateway-managed subscription has no stored credential to resolve:
	// the enterprise gateway supplies it on each request.
	if subscription, ok := source.(*auth.ChatGPTSource); ok && subscription.GatewayManaged() {
		return source, nil
	}
	secret, err := source.Secret(ctx)
	if err != nil {
		return nil, err
	}
	if _, dynamic := source.(auth.DynamicSecretSource); dynamic {
		return source, nil
	}
	return staticSecretSource(strings.TrimSpace(secret)), nil
}

// RequestSigner signs a final request. Sign runs last, after the final URL,
// query, body, Host, and representation headers are set.
type RequestSigner interface {
	Sign(context.Context, *http.Request) error
}

// AuthPolicy describes how the target request is authenticated.
type AuthPolicy struct {
	Mode AuthMode

	// Inbound=true means use the single credential extracted from the client.
	// Otherwise Secret must be configured.
	Inbound bool
	Secret  SecretSource

	CustomHeader     string
	AnthropicVersion string

	Signer RequestSigner
}

// IsZero reports whether the AuthPolicy is unconfigured (all zero values).
func (p AuthPolicy) IsZero() bool {
	return p.Mode == "" && !p.Inbound && p.Secret == nil && p.Signer == nil && p.CustomHeader == "" && p.AnthropicVersion == ""
}

// ForwardsInbound reports whether the policy authenticates the target request
// with the client's own credential. It mirrors ApplyTargetAuthentication's
// use of the inbound value: none and external-signer never resolve a secret.
func (p AuthPolicy) ForwardsInbound() bool {
	return p.Inbound && p.Mode != AuthNone && p.Mode != AuthExternalSigner
}

// FromProviderAuth converts an internal/auth.AuthPolicy into a transcode.AuthPolicy.
// When policy is nil or Mode is auth.AuthNone, it returns AuthPolicy{Mode: AuthNone}.
// When policy is non-nil with a secret source, the resulting transcode.AuthPolicy
// has Inbound=false and inherits the provider's resolved mode, secret source,
// custom header, and anthropic version.
func FromProviderAuth(policy *auth.AuthPolicy) AuthPolicy {
	if policy == nil || policy.Mode == auth.AuthNone {
		return AuthPolicy{Mode: AuthNone}
	}
	var mode AuthMode
	switch policy.Mode {
	case auth.AuthBearer:
		mode = AuthBearer
	case auth.AuthXAPIKey:
		mode = AuthXAPIKey
	case auth.AuthAPIKey:
		mode = AuthAPIKey
	case auth.AuthCustomHeader:
		mode = AuthCustomHeader
	case auth.AuthGoogAPIKey:
		mode = AuthGoogAPIKey
	default:
		mode = AuthMode(policy.Mode)
	}
	return AuthPolicy{
		Mode:             mode,
		Secret:           policy.Secret,
		CustomHeader:     policy.CustomHeader,
		AnthropicVersion: policy.AnthropicVersion,
	}
}

// FromProviderAuthForUpstream converts an internal/auth.AuthPolicy into a
// transcode.AuthPolicy adapted to the target dialect, applying the same rule
// ApplyTargetAuthentication uses to resolve auto at request time: a bearer
// mount serving the Messages upstream authenticates with X-Api-Key (plus the
// default Anthropic version when the policy carries none), an x-api-key mount
// serving the OpenAI upstreams authenticates with Bearer. Every other mode —
// and every other field — passes through verbatim: the mount's mode provides
// the secret's spelling, the upstream's dialect decides the header, so one
// mount authenticates a model identically whether served natively or
// transcoded.
func FromProviderAuthForUpstream(policy *auth.AuthPolicy, target UpstreamProtocol) AuthPolicy {
	out := FromProviderAuth(policy)
	switch out.Mode {
	case AuthBearer:
		if target == UpstreamMessages {
			out.Mode = AuthXAPIKey
			if strings.TrimSpace(out.AnthropicVersion) == "" {
				out.AnthropicVersion = auth.DefaultAnthropicVersion
			}
		}
	case AuthXAPIKey:
		switch target {
		case UpstreamResponses, UpstreamChatCompletions:
			out.Mode = AuthBearer
		case UpstreamGemini, UpstreamInteractions:
			out.Mode = AuthGoogAPIKey
		}
	case AuthAPIKey:
		if target == UpstreamGemini || target == UpstreamInteractions {
			out.Mode = AuthGoogAPIKey
		}
	case AuthGoogAPIKey:
		switch target {
		case UpstreamResponses, UpstreamChatCompletions:
			out.Mode = AuthBearer
		case UpstreamMessages:
			out.Mode = AuthXAPIKey
			if strings.TrimSpace(out.AnthropicVersion) == "" {
				out.AnthropicVersion = auth.DefaultAnthropicVersion
			}
		}
	}
	return out
}

// Validate checks the policy against the target protocol.
func (p AuthPolicy) Validate(target UpstreamProtocol) error {
	switch p.Mode {
	case "", AuthAuto, AuthNone, AuthBearer, AuthXAPIKey, AuthAPIKey, AuthGoogAPIKey:
	case AuthCustomHeader:
		if strings.TrimSpace(p.CustomHeader) == "" {
			return errors.New("custom auth header is empty")
		}
	case AuthExternalSigner:
		if p.Signer == nil {
			return errors.New("external-signer mode requires a signer")
		}
	default:
		return fmt.Errorf("unknown auth mode %q", p.Mode)
	}

	// A secret-requiring mode must have a way to obtain the secret:
	// inbound forwarding or a configured source. A missing source would
	// otherwise pass startup and fail every request.
	if p.Mode != AuthNone && p.Mode != AuthExternalSigner && !p.Inbound && p.Secret == nil {
		return errors.New("auth mode requires a secret source or inbound credentials")
	}

	if target == UpstreamMessages &&
		p.AnthropicVersion == "" &&
		p.Mode != AuthNone {
		return errors.New("messages authentication requires anthropic-version")
	}
	return nil
}

// ApplyTargetAuthentication strips every source credential and applies the
// target policy. It must run after the request is otherwise final and before
// sending.
func ApplyTargetAuthentication(
	ctx context.Context,
	req *http.Request,
	target UpstreamProtocol,
	policy AuthPolicy,
	inbound Credential,
) error {
	if err := policy.Validate(target); err != nil {
		return err
	}

	stripAuthentication(req.Header)

	if target != UpstreamMessages {
		req.Header.Del("Anthropic-Version")
		req.Header.Del("Anthropic-Beta")
	}

	if policy.Mode == AuthNone {
		return nil
	}

	if policy.Mode == AuthExternalSigner {
		// The signer is attached to the request context; the signing
		// transport inside the retry chain signs EVERY actual attempt after
		// body reconstruction.
		*req = *req.WithContext(WithRequestSigner(req.Context(), policy.Signer))
		return nil
	}
	if source, ok := policy.Secret.(*auth.ChatGPTSource); ok {
		return auth.ApplySubscriptionAuthentication(ctx, req, source)
	}

	secret, err := resolveSecret(ctx, policy, inbound)
	if err != nil {
		return err
	}

	mode := policy.Mode
	if mode == AuthAuto || mode == "" {
		switch target {
		case UpstreamMessages:
			// This default makes an OpenAI-compatible client carrying a
			// static upstream API key through Authorization work with the
			// direct Messages API. Workload-identity bearer tokens require
			// the explicit AuthBearer profile.
			mode = AuthXAPIKey
		case UpstreamResponses, UpstreamChatCompletions:
			mode = AuthBearer
		case UpstreamGemini, UpstreamInteractions:
			mode = AuthGoogAPIKey
		default:
			return fmt.Errorf("auto auth has no rule for %q", target)
		}
	}

	var header, scheme string
	switch mode {
	case AuthBearer:
		header, scheme = "Authorization", "Bearer "

	case AuthXAPIKey:
		header = "X-Api-Key"

	case AuthAPIKey:
		header = "Api-Key"

	case AuthGoogAPIKey:
		header = "X-Goog-Api-Key"

	case AuthCustomHeader:
		header = policy.CustomHeader

	default:
		return fmt.Errorf("unsupported resolved auth mode %q", mode)
	}
	req.Header.Set(header, scheme+secret)
	if !policy.Inbound {
		// A rotating provider credential (exec:) marks the request so the
		// proxy transport can invalidate it and re-send once on an upstream
		// 401/403; every other source attaches nothing.
		auth.AttachReauthentication(req, policy.Secret, secret, header, scheme)
	}

	if target == UpstreamMessages {
		req.Header.Set("Anthropic-Version", policy.AnthropicVersion)
	}
	return nil
}

// resolveSecret returns the upstream secret: the inbound credential when
// Inbound is set, otherwise the configured SecretSource.
func resolveSecret(
	ctx context.Context,
	policy AuthPolicy,
	inbound Credential,
) (string, error) {
	if policy.Inbound {
		if inbound.Value == "" {
			return "", fmt.Errorf(
				"%w: no inbound credential was supplied",
				errAuthInboundCredential,
			)
		}
		return inbound.Value, nil
	}
	if policy.Secret == nil {
		return "", errors.New("no configured upstream secret source")
	}
	secret, err := policy.Secret.Secret(ctx)
	if err != nil {
		return "", err
	}
	if strings.TrimSpace(secret) == "" {
		return "", errors.New("configured upstream secret is empty")
	}
	return strings.TrimSpace(secret), nil
}

// stripAuthentication removes every source credential and protocol header so
// no credential crosses a provider boundary. Cloud signature headers are
// removed before the target signer runs.
func stripAuthentication(h http.Header) {
	for _, name := range []string{
		"Authorization",
		"Proxy-Authorization",
		"X-Api-Key",
		"Api-Key",
		"X-Goog-Api-Key",
		"Anthropic-Version",
		"Anthropic-Beta",
	} {
		h.Del(name)
	}

	// Remove any source cloud signature before applying the target signer.
	for name := range h {
		lower := strings.ToLower(name)
		if strings.HasPrefix(lower, "x-amz-") ||
			strings.HasPrefix(lower, "x-goog-") {
			h.Del(name)
		}
	}
}

// BuildConvertedRequest ensures GetBody exists for retries and signers.
func BuildConvertedRequest(
	ctx context.Context,
	method string,
	targetURL string,
	body []byte,
	headers http.Header,
) (*http.Request, error) {
	req, err := http.NewRequestWithContext(
		ctx,
		method,
		targetURL,
		bytes.NewReader(body),
	)
	if err != nil {
		return nil, err
	}

	req.Header = headers.Clone()
	req.ContentLength = int64(len(body))
	req.GetBody = func() (io.ReadCloser, error) {
		return io.NopCloser(bytes.NewReader(body)), nil
	}
	return req, nil
}
