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

package auth

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"strings"
)

// AuthMode is the configured target authentication mode.
type AuthMode string

// AuthMode values.
const (
	// AuthAuto asks for derivation from the upstream host. It must be
	// resolved to a concrete mode via ResolveMode before a policy is built;
	// Validate rejects it so an unresolved mode can never reach requests.
	AuthAuto AuthMode = "auto"
	// AuthNone strips every credential and protocol header (Cookie exempt;
	// see StripCredentials) without injecting anything: credential hygiene
	// without custody.
	AuthNone AuthMode = "none"
	// AuthBearer injects "Authorization: Bearer <secret>" (OpenAI-compatible).
	AuthBearer AuthMode = "bearer"
	// AuthXAPIKey injects "X-Api-Key: <secret>" plus "Anthropic-Version"
	// (Anthropic Messages).
	AuthXAPIKey AuthMode = "x-api-key"
	// AuthAPIKey injects "Api-Key: <secret>" (Azure key-based auth).
	AuthAPIKey AuthMode = "api-key"
	// AuthCustomHeader injects the secret under Policy.CustomHeader, for a
	// vendor header that the proxy does not reserve. Gemini uses
	// AuthGoogAPIKey instead.
	AuthCustomHeader AuthMode = "header"
	// AuthGoogAPIKey injects "X-Goog-Api-Key: <secret>" (Gemini Developer API).
	AuthGoogAPIKey AuthMode = "goog-api-key"
)

// DefaultAnthropicVersion is the default Anthropic API version header applied
// when authenticating upstream Anthropic Messages requests.
const DefaultAnthropicVersion = "2023-06-01"

// AuthPolicy describes how an upstream request is authenticated. The zero
// value is not a valid policy; construct one with a concrete resolved Mode,
// and for every mode except none a non-nil Secret.
//
// A policy carries no mutable state of its own after construction and is
// safe for concurrent use by multiple requests; a DynamicSecretSource keeps
// its refresh state internally synchronized.
type AuthPolicy struct {
	// Mode is the resolved authentication mode. It must never hold AuthAuto:
	// resolve once at configuration time via ResolveMode.
	Mode AuthMode

	// Secret supplies the upstream credential. It is consulted on every
	// authenticated request; configurations that resolve their source once
	// at startup wrap the resolved value in a staticSecretSource, while a
	// DynamicSecretSource (exec:) is kept live.
	Secret SecretSource

	// CustomHeader names the injection target when Mode is header.
	CustomHeader string

	// AnthropicVersion is set as the Anthropic-Version header when Mode is
	// x-api-key.
	AnthropicVersion string
}

// Validate checks the policy is internally consistent and complete enough to
// authenticate requests. It runs before any socket binds so a misconfiguration
// fails at startup rather than as a per-request 5xx.
func (p *AuthPolicy) Validate() error {
	switch p.Mode {
	case AuthNone, AuthBearer, AuthXAPIKey, AuthAPIKey, AuthGoogAPIKey:
	case AuthCustomHeader:
		if p.CustomHeader == "" {
			return errors.New("custom auth header is empty")
		}
		if !ValidHeaderName(p.CustomHeader) {
			return fmt.Errorf("custom auth header %q is not a valid HTTP header name", p.CustomHeader)
		}
	case AuthAuto:
		return fmt.Errorf("auth mode %q must be resolved before use (see ResolveMode)", AuthAuto)
	default:
		return fmt.Errorf("unknown auth mode %q", p.Mode)
	}

	// Every mode except none needs a way to obtain the secret. A missing
	// source would otherwise pass startup and fail every request.
	if p.Mode != AuthNone && p.Secret == nil {
		return fmt.Errorf("auth mode %q requires a secret source", p.Mode)
	}

	if p.Mode == AuthXAPIKey && strings.TrimSpace(p.AnthropicVersion) == "" {
		return errors.New("x-api-key authentication requires an anthropic-version")
	}
	return nil
}

// ResolveMode resolves the configured mode against the upstream host: auto
// derives from documented host conventions (Anthropic hosts speak x-api-key,
// the Gemini Developer API host speaks goog-api-key, and everything else
// defaults to bearer) and any other mode passes through.
func ResolveMode(mode AuthMode, host string) (AuthMode, error) {
	if mode != AuthAuto {
		return mode, nil
	}
	if host == "" {
		return "", errors.New(`auto auth requires an upstream host`)
	}
	return DeriveMode(host), nil
}

// DeriveMode returns the default auth mode for an upstream host:
// api.anthropic.com and *.anthropic.com speak x-api-key,
// generativelanguage.googleapis.com speaks goog-api-key, and everything else
// defaults to bearer. The rule is deliberately narrow and deterministic;
// providers outside it configure an explicit mode.
func DeriveMode(host string) AuthMode {
	h := strings.ToLower(strings.TrimSpace(host))
	if h == "api.anthropic.com" || strings.HasSuffix(h, ".anthropic.com") {
		return AuthXAPIKey
	}
	if h == "generativelanguage.googleapis.com" {
		return AuthGoogAPIKey
	}
	return AuthBearer
}

// ValidHeaderName reports whether name is a non-empty HTTP/1.1 header field
// name: every byte must be an RFC 7230 tchar. The strictness is a security
// requirement, not style: the name is injected into upstream requests, so
// spaces, colons, or control characters would smuggle extra headers or
// response-splitting payloads past this process.
func ValidHeaderName(name string) bool {
	if name == "" {
		return false
	}
	for i := 0; i < len(name); i++ {
		c := name[i]
		switch {
		case c >= 'a' && c <= 'z', c >= 'A' && c <= 'Z', c >= '0' && c <= '9':
		case strings.IndexByte("!#$%&'*+-.^_`|~", c) >= 0:
		default:
			return false
		}
	}
	return true
}

// ApplyUpstreamAuthentication strips every client credential and protocol
// header from req (Cookie exempt — see StripCredentials) and attaches exactly
// the policy's upstream credential. It must run after the outbound URL and
// Host are final and before the request is sent - inside
// httputil.ReverseProxy's Rewrite hook, where stdlib has already removed
// hop-by-hop headers from the outbound clone, so headers set here cannot be
// stripped by a client Connection list.
//
// Apply never returns an error for validated policies whose Secret was
// resolved at startup: stripping is unconditional and injection only fails if
// the secret source itself fails at call time. A credential drawn from a
// DynamicSecretSource additionally marks the request (see
// AttachReauthentication) so the sending transport can recover from an
// upstream rejection of a rotated credential.
func ApplyUpstreamAuthentication(ctx context.Context, req *http.Request, policy *AuthPolicy) error {
	if err := policy.Validate(); err != nil {
		return err
	}

	StripCredentials(req.Header)

	if policy.Mode == AuthNone {
		return nil
	}
	if source, ok := policy.Secret.(*ChatGPTSource); ok {
		return ApplySubscriptionAuthentication(ctx, req, source)
	}

	secret, err := resolveSecret(ctx, policy.Secret)
	if err != nil {
		return err
	}

	var header, scheme string
	switch policy.Mode {
	case AuthBearer:
		header, scheme = "Authorization", "Bearer "
	case AuthXAPIKey:
		header = "X-Api-Key"
		req.Header.Set("Anthropic-Version", policy.AnthropicVersion)
	case AuthAPIKey:
		header = "Api-Key"
	case AuthGoogAPIKey:
		header = "X-Goog-Api-Key"
	case AuthCustomHeader:
		header = policy.CustomHeader
	default:
		// Unreachable: Validate rejects unknown modes above.
		return fmt.Errorf("unsupported auth mode %q", policy.Mode)
	}
	req.Header.Set(header, scheme+secret)
	AttachReauthentication(req, policy.Secret, secret, header, scheme)
	return nil
}

// resolveSecret obtains the upstream secret from the source and enforces that
// it is present and non-blank: an empty credential must fail loudly, never
// emit an empty Bearer scheme or blank header upstream.
func resolveSecret(ctx context.Context, source SecretSource) (string, error) {
	if source == nil {
		return "", errors.New("no configured upstream secret source")
	}
	secret, err := source.Secret(ctx)
	if err != nil {
		return "", err
	}
	trimmed := strings.TrimSpace(secret)
	if trimmed == "" {
		return "", errors.New("configured upstream secret is empty")
	}
	return trimmed, nil
}

// FreezeAuthPolicy returns a copy of policy whose credential is resolved once
// and pinned, so a mutable custom SecretSource or caller mutation of the
// original policy cannot change behavior after construction. AuthNone needs
// no secret and keeps Secret nil; every authenticated mode resolves the
// secret eagerly through resolveSecret and wraps it in a static source, so a
// missing or failing credential surfaces here, at construction time, instead
// of on the first request. A DynamicSecretSource is the one exception: it is
// resolved eagerly for the same fail-fast check but retained, because its
// value is meant to change (short-lived credentials). A nil policy returns
// nil.
func FreezeAuthPolicy(ctx context.Context, policy *AuthPolicy) (*AuthPolicy, error) {
	if policy == nil {
		return nil, nil
	}
	frozen := *policy
	if frozen.Mode == AuthNone {
		frozen.Secret = nil
		return &frozen, nil
	}
	// A gateway-managed subscription has no stored credential to resolve:
	// the enterprise gateway supplies it on each request.
	if source, ok := frozen.Secret.(*ChatGPTSource); ok && source.GatewayManaged() {
		return &frozen, nil
	}
	secret, err := resolveSecret(ctx, frozen.Secret)
	if err != nil {
		return nil, err
	}
	if _, dynamic := frozen.Secret.(DynamicSecretSource); dynamic {
		return &frozen, nil
	}
	frozen.Secret = NewStaticSecretSource(secret)
	return &frozen, nil
}
