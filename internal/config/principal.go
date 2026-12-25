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

package config

import (
	"context"
	"crypto/sha256"
	"crypto/x509"
	"encoding/asn1"
	"encoding/hex"
	"errors"
	"fmt"
	"net/http"
	"net/netip"
	"strings"

	"github.com/joeycumines/ai-concurrency-shaper/internal/auth"
	"github.com/joeycumines/ai-concurrency-shaper/internal/metrics"
	"github.com/joeycumines/ai-concurrency-shaper/internal/transcode"
)

// Principal modes.
const (
	PrincipalModeAuto          = "auto"
	PrincipalModeJWT           = "jwt"
	PrincipalModeTrustedHeader = "trusted-header"
	PrincipalModeMTLS          = "mtls"
)

// mTLS identity sources.
const (
	MTLSSourceSPIFFE      = "spiffe"
	MTLSSourceSANURI      = "san-uri"
	MTLSSourceSANDNS      = "san-dns"
	MTLSSourceSANEmail    = "san-email"
	MTLSSourceCN          = "cn"
	MTLSSourceFingerprint = "fingerprint"
)

// principalSettings is one scope's principal configuration. Every field is
// dual: a provider inherits each field it leaves unset from the server scope.
type principalSettings struct {
	Mode           string
	JWKS           string
	JWKSCA         string
	JWKSRefresh    optionalDuration
	JWTHeader      string
	Issuer         string
	Audiences      []string
	Claim          string
	GrantClaims    []string
	Typ            string
	ClockSkew      optionalDuration
	Header         string
	TrustedProxies []string
	MTLSSource     string
}

// dualScalar resolves one dual flag: an explicitly set provider value wins
// even when it is the zero value; otherwise a non-zero provider value wins;
// otherwise the server value is inherited.
func dualScalar[T comparable](explicit bool, providerValue, serverValue, zero T) T {
	if explicit || providerValue != zero {
		return providerValue
	}
	return serverValue
}

// dualList resolves one repeatable dual flag, replacing rather than appending.
func dualList[T any](explicit bool, providerValue, serverValue []T) []T {
	if explicit || len(providerValue) > 0 {
		return providerValue
	}
	return serverValue
}

// sectionSet reports whether the operator explicitly set a dual flag in this
// provider's --provider section.
func (p *Provider) sectionSet(name string) bool {
	_, ok := p.explicitProviderFlags[name]
	return ok
}

// principalModeName resolves the documented default for an unset mode.
func principalModeName(mode string) string {
	if mode == "" {
		return PrincipalModeAuto
	}
	return mode
}

// effectivePrincipalSettings overlays a provider's set fields on the server's.
func (p *Provider) effectivePrincipalSettings(server principalSettings) principalSettings {
	own := p.Principal
	mode := dualScalar(p.sectionSet("transcode-principal-mode"), own.Mode, server.Mode, "")
	if principalModeName(mode) != principalModeName(server.Mode) {
		// The server's remaining settings configure the mode this provider
		// replaced; inheriting them would refuse every mode override.
		server = principalSettings{}
	}
	return principalSettings{
		Mode:           mode,
		JWKS:           dualScalar(p.sectionSet("transcode-principal-jwks"), own.JWKS, server.JWKS, ""),
		JWKSCA:         dualScalar(p.sectionSet("transcode-principal-jwks-ca"), own.JWKSCA, server.JWKSCA, ""),
		JWKSRefresh:    dualScalar(p.sectionSet("transcode-principal-jwks-refresh"), own.JWKSRefresh, server.JWKSRefresh, optionalDuration{}),
		JWTHeader:      dualScalar(p.sectionSet("transcode-principal-jwt-header"), own.JWTHeader, server.JWTHeader, ""),
		Issuer:         dualScalar(p.sectionSet("transcode-principal-issuer"), own.Issuer, server.Issuer, ""),
		Audiences:      dualList(p.sectionSet("transcode-principal-audience"), own.Audiences, server.Audiences),
		Claim:          dualScalar(p.sectionSet("transcode-principal-claim"), own.Claim, server.Claim, ""),
		GrantClaims:    dualList(p.sectionSet("transcode-principal-grant-claim"), own.GrantClaims, server.GrantClaims),
		Typ:            dualScalar(p.sectionSet("transcode-principal-typ"), own.Typ, server.Typ, ""),
		ClockSkew:      dualScalar(p.sectionSet("transcode-principal-clock-skew"), own.ClockSkew, server.ClockSkew, optionalDuration{}),
		Header:         dualScalar(p.sectionSet("transcode-principal-header"), own.Header, server.Header, ""),
		TrustedProxies: dualList(p.sectionSet("transcode-principal-trusted-proxy"), own.TrustedProxies, server.TrustedProxies),
		MTLSSource:     dualScalar(p.sectionSet("transcode-principal-mtls-source"), own.MTLSSource, server.MTLSSource, ""),
	}
}

// principalDefaults fills the documented defaults.
func principalDefaults(settings principalSettings) principalSettings {
	settings.Mode = principalModeName(settings.Mode)
	settings.JWKSRefresh = optionalDuration{value: settings.JWKSRefresh.or(defaultPrincipalJWKSRefresh), set: true}
	if settings.JWTHeader == "" {
		settings.JWTHeader = "Authorization"
	}
	if settings.Claim == "" {
		settings.Claim = "sub"
	}
	settings.ClockSkew = optionalDuration{value: settings.ClockSkew.or(defaultPrincipalClockSkew), set: true}
	if settings.MTLSSource == "" {
		settings.MTLSSource = MTLSSourceSPIFFE
	}
	return settings
}

// validatePrincipalSettings refuses an inconsistent configuration at startup,
// before any socket binds.
func (p *Provider) validatePrincipalSettings(settings principalSettings, server *Server) error {
	if settings.JWKSRefresh.set && settings.JWKSRefresh.value <= 0 {
		return errors.New("-transcode-principal-jwks-refresh must be positive")
	}
	if settings.ClockSkew.value < 0 {
		return errors.New("-transcode-principal-clock-skew must be non-negative")
	}
	mode := principalModeName(settings.Mode)
	if mode != PrincipalModeJWT && (settings.JWKS != "" || settings.JWKSCA != "" ||
		settings.JWKSRefresh.set || settings.JWTHeader != "" || settings.Issuer != "" ||
		len(settings.Audiences) != 0 || settings.Claim != "" || len(settings.GrantClaims) != 0 ||
		settings.Typ != "" || settings.ClockSkew.set) {
		return errors.New("-transcode-principal-jwks and other JWT settings require -transcode-principal-mode jwt")
	}
	if mode != PrincipalModeTrustedHeader && (settings.Header != "" || len(settings.TrustedProxies) != 0) {
		return errors.New("-transcode-principal-header and -transcode-principal-trusted-proxy require -transcode-principal-mode trusted-header")
	}
	if mode != PrincipalModeMTLS && settings.MTLSSource != "" {
		return errors.New("-transcode-principal-mtls-source requires -transcode-principal-mode mtls")
	}
	settings = principalDefaults(settings)
	switch settings.Mode {
	case PrincipalModeAuto, PrincipalModeJWT, PrincipalModeTrustedHeader, PrincipalModeMTLS:
	default:
		return fmt.Errorf("-transcode-principal-mode: want auto, jwt, trusted-header, or mtls, got %q", settings.Mode)
	}
	if settings.Mode == PrincipalModeJWT {
		if settings.JWKS == "" {
			return errors.New("-transcode-principal-mode jwt requires -transcode-principal-jwks")
		}
		if settings.JWKSCA != "" && !strings.HasPrefix(settings.JWKS, "https://") {
			return errors.New("-transcode-principal-jwks-ca applies only to an https:// JWKS source")
		}
		if settings.Issuer == "" {
			return errors.New("-transcode-principal-mode jwt requires -transcode-principal-issuer")
		}
		if !strings.EqualFold(settings.JWTHeader, "Authorization") {
			if err := p.validatePrincipalHeaderName(settings.JWTHeader); err != nil {
				return fmt.Errorf("-transcode-principal-jwt-header: %w", err)
			}
		}
		if len(settings.Audiences) == 0 {
			return errors.New("-transcode-principal-mode jwt requires at least one -transcode-principal-audience")
		}
	}
	if settings.Mode == PrincipalModeTrustedHeader {
		if settings.Header == "" {
			return errors.New("-transcode-principal-mode trusted-header requires -transcode-principal-header")
		}
		if len(settings.TrustedProxies) == 0 {
			return errors.New("-transcode-principal-mode trusted-header requires at least one -transcode-principal-trusted-proxy")
		}
		if err := p.validatePrincipalHeaderName(settings.Header); err != nil {
			return err
		}
	}
	if settings.Mode == PrincipalModeMTLS {
		switch settings.MTLSSource {
		case MTLSSourceSPIFFE, MTLSSourceSANURI, MTLSSourceSANDNS, MTLSSourceSANEmail, MTLSSourceCN, MTLSSourceFingerprint:
		default:
			return fmt.Errorf("-transcode-principal-mtls-source: want spiffe, san-uri, san-dns, san-email, cn, or fingerprint, got %q", settings.MTLSSource)
		}
		if !server.BindTLS || server.BindClientCA == "" {
			return errors.New("-transcode-principal-mode mtls requires -bind-tls and -bind-client-ca")
		}
	}
	for _, prefix := range settings.TrustedProxies {
		parsed, err := netip.ParsePrefix(prefix)
		if err != nil {
			return fmt.Errorf("-transcode-principal-trusted-proxy %q: %w", prefix, err)
		}
		if parsed.Addr().Is4In6() {
			return fmt.Errorf("-transcode-principal-trusted-proxy %q: write an IPv4-mapped prefix in its IPv4 form, because peers are matched unmapped", prefix)
		}
	}
	return nil
}

// modeledCredentialHeaders are the credential headers the upstream auth
// pipeline manages; a principal header must never collide with one.
var modeledCredentialHeaders = []string{"Authorization", "X-Api-Key", "X-Goog-Api-Key", "Api-Key"}

// validatePrincipalHeaderName refuses a principal header that collides with a
// modeled credential header (case-insensitively).
func (p *Provider) validatePrincipalHeaderName(name string) error {
	_, modeHeader, _ := strings.Cut(p.AuthMode, ":")
	for _, other := range append(append([]string{}, modeledCredentialHeaders...), p.AuthHeader, modeHeader, p.TranscodeAuthHeader, p.ChatGPTGatewayHeader) {
		if other != "" && strings.EqualFold(name, other) {
			return fmt.Errorf("principal header %q collides with the credential header %q", name, other)
		}
	}
	if !auth.ValidHeaderName(name) || transcode.ReservedHeaderName(name) ||
		(p.Opencode && transcode.PresetManagedHeaderName(name)) {
		return fmt.Errorf("principal header %q is invalid or reserved", name)
	}
	return nil
}

// ServerCollector returns the server-scope metrics collector (JWKS refresh
// outcomes), shared by every provider.
func (c *Config) ServerCollector() *metrics.ServerCollector { return c.serverCollector }

// PrincipalResolver returns this provider's pre-admission resolver, or nil in
// auto mode.
func (p *Provider) PrincipalResolver() transcode.PrincipalResolver {
	return p.principalResolver
}

// resolvePrincipalResolvers builds one resolver per distinct effective
// principal configuration and assigns it to every provider that shares it.
// Resolvers are closed by Config.Close.
func (c *Config) resolvePrincipalResolvers() error {
	// A re-resolve replaces the resolvers (and their refresh loops).
	for _, resolver := range c.principalResolvers {
		_ = resolver.Close()
	}
	c.principalResolvers = nil
	shared := map[string]transcode.PrincipalResolver{}
	for _, p := range c.Providers {
		settings := principalDefaults(p.effectivePrincipalSettings(c.Server.Principal))
		logPrincipalMode(p, settings)
		if settings.Mode == PrincipalModeAuto {
			p.principalResolver = nil
			continue
		}
		key := principalSettingsKey(settings)
		resolver, ok := shared[key]
		if !ok {
			var err error
			resolver, err = newPrincipalResolver(settings, c.serverCollector, effectiveName(p))
			if err != nil {
				return fmt.Errorf("provider %q: %w", effectiveName(p), err)
			}
			shared[key] = resolver
			c.principalResolvers = append(c.principalResolvers, resolver)
		}
		p.principalResolver = resolver
	}
	return nil
}

// principalSettingsKey identifies one effective configuration for sharing.
func principalSettingsKey(settings principalSettings) string {
	parts := []string{
		settings.Mode, settings.JWKS, settings.JWKSCA, settings.JWKSRefresh.value.String(),
		settings.JWTHeader, settings.Issuer, strings.Join(settings.Audiences, "\x00"),
		settings.Claim, strings.Join(settings.GrantClaims, "\x00"), settings.Typ,
		settings.ClockSkew.value.String(), settings.Header, strings.Join(settings.TrustedProxies, "\x00"),
		settings.MTLSSource,
	}
	sum := sha256.Sum256(lenPrefixedJoin(parts))
	return hex.EncodeToString(sum[:])
}

// lenPrefixedJoin encodes each part length-prefixed so no concatenation is
// ambiguous.
func lenPrefixedJoin(parts []string) []byte {
	var out []byte
	for _, part := range parts {
		var length [8]byte
		for i := range length {
			length[i] = byte(uint64(len(part)) >> (56 - 8*i))
		}
		out = append(out, length[:]...)
		out = append(out, part...)
	}
	return out
}

// newPrincipalResolver builds the configured resolver.
func newPrincipalResolver(settings principalSettings, server *metrics.ServerCollector, scope string) (transcode.PrincipalResolver, error) {
	switch settings.Mode {
	case PrincipalModeJWT:
		var onRefresh func(string)
		if server != nil {
			onRefresh = func(result string) { server.IncJWKSRefresh(scope, result) }
		}
		return newJWTPrincipalResolver(settings, onRefresh)
	case PrincipalModeTrustedHeader:
		return newTrustedHeaderResolver(settings)
	case PrincipalModeMTLS:
		return &mtlsPrincipalResolver{source: settings.MTLSSource}, nil
	default:
		return nil, fmt.Errorf("unknown principal mode %q", settings.Mode)
	}
}

// trustedHeaderResolver takes the principal from a header only when the peer
// is a configured trusted proxy. The header is always deleted after use.
type trustedHeaderResolver struct {
	header   string
	prefixes []netip.Prefix
}

func newTrustedHeaderResolver(settings principalSettings) (transcode.PrincipalResolver, error) {
	resolver := &trustedHeaderResolver{header: settings.Header}
	for _, raw := range settings.TrustedProxies {
		prefix, err := netip.ParsePrefix(raw)
		if err != nil {
			return nil, fmt.Errorf("-transcode-principal-trusted-proxy %q: %w", raw, err)
		}
		resolver.prefixes = append(resolver.prefixes, prefix.Masked())
	}
	return resolver, nil
}

func (r *trustedHeaderResolver) Resolve(_ context.Context, req *http.Request) (string, error) {
	peer, err := peerAddr(req.RemoteAddr)
	if err != nil || !r.trusted(peer) {
		return "", &transcode.PrincipalAuthError{
			Status:  http.StatusForbidden,
			Type:    "permission_error",
			Code:    "untrusted_principal_proxy",
			Message: "the request did not come from a trusted principal proxy",
			Reason:  "untrusted_proxy",
		}
	}
	values := req.Header.Values(r.header)
	if len(values) == 0 || strings.TrimSpace(values[0]) == "" {
		return "", &transcode.PrincipalAuthError{
			Status:  http.StatusUnauthorized,
			Type:    "authentication_error",
			Code:    "missing_principal_header",
			Message: fmt.Sprintf("the %s header carrying the principal is missing", r.header),
			Reason:  "missing",
		}
	}
	principal := strings.TrimSpace(values[0])
	for _, value := range values[1:] {
		if strings.TrimSpace(value) != principal {
			return "", &transcode.PrincipalAuthError{
				Status:  http.StatusUnauthorized,
				Type:    "authentication_error",
				Code:    "missing_principal_header",
				Message: fmt.Sprintf("the %s header carries conflicting principals", r.header),
				Reason:  "missing",
			}
		}
	}
	return principal, nil
}

func (r *trustedHeaderResolver) Close() error { return nil }

// PrincipalMode implements transcode.PrincipalModeNamer.
func (r *trustedHeaderResolver) PrincipalMode() string { return "trusted_header" }

// ConsumedHeader implements transcode.PrincipalHeader.
func (r *trustedHeaderResolver) ConsumedHeader() string { return r.header }

// KeepsForwardedHeader implements transcode.PrincipalHeader: a trusted-header
// principal is proxy metadata, never an upstream credential.
func (r *trustedHeaderResolver) KeepsForwardedHeader() bool { return false }

// trusted reports whether addr matches one configured trusted-proxy prefix.
func (r *trustedHeaderResolver) trusted(addr netip.Addr) bool {
	for _, prefix := range r.prefixes {
		if prefix.Contains(addr) {
			return true
		}
	}
	return false
}

// peerAddr parses a RemoteAddr into an unmapped address. Unmapping is
// mandatory: a dual-stack listener delivers IPv4 peers as ::ffff:a.b.c.d,
// which netip.Prefix.Contains never matches against an IPv4 prefix. A zone is
// dropped for the same reason: Contains refuses every zoned address.
func peerAddr(remote string) (netip.Addr, error) {
	addrPort, err := netip.ParseAddrPort(remote)
	if err != nil {
		return netip.Addr{}, err
	}
	return addrPort.Addr().Unmap().WithZone(""), nil
}

// mtlsPrincipalResolver extracts the verified client identity from the TLS
// connection. It never reads an unverified certificate.
type mtlsPrincipalResolver struct {
	source string
}

func (r *mtlsPrincipalResolver) Resolve(_ context.Context, req *http.Request) (string, error) {
	if req.TLS == nil || len(req.TLS.VerifiedChains) == 0 || len(req.TLS.VerifiedChains[0]) == 0 {
		return "", &transcode.PrincipalAuthError{
			Status:  http.StatusUnauthorized,
			Type:    "authentication_error",
			Code:    "invalid_principal_credentials",
			Message: "no verified client certificate is available",
			Reason:  "missing_cert",
		}
	}
	leaf := req.TLS.VerifiedChains[0][0]
	principal, ok := mtlsIdentity(leaf, r.source)
	if !ok || principal == "" {
		return "", &transcode.PrincipalAuthError{
			Status:  http.StatusUnauthorized,
			Type:    "authentication_error",
			Code:    "invalid_principal_credentials",
			Message: fmt.Sprintf("the client certificate carries no unambiguous %s identity", r.source),
			Reason:  "ambiguous_identity",
		}
	}
	return principal, nil
}

func (r *mtlsPrincipalResolver) Close() error { return nil }

// PrincipalMode implements transcode.PrincipalModeNamer.
func (r *mtlsPrincipalResolver) PrincipalMode() string { return "mtls" }

// commonNameOID is the X.520 commonName attribute type.
var commonNameOID = asn1.ObjectIdentifier{2, 5, 4, 3}

// mtlsIdentity reads exactly one identity of the requested field from a
// verified leaf certificate.
func mtlsIdentity(leaf *x509.Certificate, source string) (string, bool) {
	unique := func(values []string) (string, bool) {
		if len(values) != 1 || values[0] == "" {
			return "", false
		}
		return values[0], true
	}
	switch source {
	case MTLSSourceSPIFFE:
		// An X.509-SVID carries exactly one URI SAN; a second one of any scheme
		// makes the certificate invalid, not merely ambiguous.
		if len(leaf.URIs) != 1 || leaf.URIs[0].Scheme != "spiffe" {
			return "", false
		}
		return leaf.URIs[0].String(), true
	case MTLSSourceSANURI:
		uris := make([]string, 0, len(leaf.URIs))
		for _, uri := range leaf.URIs {
			uris = append(uris, uri.String())
		}
		return unique(uris)
	case MTLSSourceSANDNS:
		return unique(leaf.DNSNames)
	case MTLSSourceSANEmail:
		return unique(leaf.EmailAddresses)
	case MTLSSourceCN:
		// Subject.CommonName keeps only the last of several common names.
		var names []string
		for _, name := range leaf.Subject.Names {
			if value, ok := name.Value.(string); ok && name.Type.Equal(commonNameOID) {
				names = append(names, value)
			}
		}
		return unique(names)
	case MTLSSourceFingerprint:
		sum := sha256.Sum256(leaf.Raw)
		return hex.EncodeToString(sum[:]), true
	default:
		return "", false
	}
}
