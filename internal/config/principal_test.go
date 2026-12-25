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
	"crypto"
	"crypto/ecdsa"
	"crypto/ed25519"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/rsa"
	"crypto/sha256"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/base64"
	"encoding/json"
	"encoding/pem"
	"errors"
	"math/big"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/joeycumines/ai-concurrency-shaper/internal/transcode"
)

// testLeafCertificate builds a self-signed leaf certificate carrying one
// SPIFFE URI SAN, as a verified mTLS chain would.
func testLeafCertificate(t *testing.T) *x509.Certificate {
	t.Helper()
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	spiffe, err := url.Parse("spiffe://cluster/ns/default/sa/alice")
	if err != nil {
		t.Fatal(err)
	}
	template := &x509.Certificate{
		SerialNumber: big.NewInt(7),
		Subject:      pkix.Name{CommonName: "alice"},
		NotBefore:    time.Now().Add(-time.Hour),
		NotAfter:     time.Now().Add(time.Hour),
		KeyUsage:     x509.KeyUsageDigitalSignature,
		ExtKeyUsage:  []x509.ExtKeyUsage{x509.ExtKeyUsageClientAuth},
		URIs:         []*url.URL{spiffe},
	}
	der, err := x509.CreateCertificate(rand.Reader, template, template, &key.PublicKey, key)
	if err != nil {
		t.Fatal(err)
	}
	leaf, err := x509.ParseCertificate(der)
	if err != nil {
		t.Fatal(err)
	}
	return leaf
}

// testClock is the fixed time the JWT tests verify against.
var testClock = time.Unix(1710000000, 0)

// jwksDocument renders a JWKS document for the given public JWKs.
func jwksDocument(t testing.TB, keys ...map[string]any) []byte {
	t.Helper()
	raw, err := json.Marshal(map[string]any{"keys": keys})
	if err != nil {
		t.Fatal(err)
	}
	return raw
}

// rsaJWK renders an RSA public key as a JWK.
func rsaJWK(t testing.TB, key *rsa.PublicKey, kid string) map[string]any {
	t.Helper()
	return map[string]any{
		"kty": "RSA",
		"kid": kid,
		"use": "sig",
		"alg": "RS256",
		"n":   base64.RawURLEncoding.EncodeToString(key.N.Bytes()),
		"e":   base64.RawURLEncoding.EncodeToString(big.NewInt(int64(key.E)).Bytes()),
	}
}

// ecJWK renders an EC public key as a JWK.
func ecJWK(t testing.TB, key *ecdsa.PublicKey, kid, alg string) map[string]any {
	t.Helper()
	point, err := key.Bytes()
	if err != nil {
		t.Fatal(err)
	}
	size := (len(point) - 1) / 2
	return map[string]any{
		"kty": "EC",
		"kid": kid,
		"alg": alg,
		"crv": curveName(key.Curve),
		"x":   base64.RawURLEncoding.EncodeToString(point[1 : 1+size]),
		"y":   base64.RawURLEncoding.EncodeToString(point[1+size:]),
	}
}

// edJWK renders an Ed25519 public key as a JWK.
func edJWK(t testing.TB, key ed25519.PublicKey, kid string) map[string]any {
	t.Helper()
	return map[string]any{
		"kty": "OKP",
		"kid": kid,
		"alg": "EdDSA",
		"crv": "Ed25519",
		"x":   base64.RawURLEncoding.EncodeToString(key),
	}
}

// writeJWKSFile writes a JWKS document to a temporary file and returns its
// flag value.
func writeJWKSFile(t testing.TB, document []byte) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), "jwks.json")
	if err := os.WriteFile(path, document, 0o600); err != nil {
		t.Fatal(err)
	}
	return "file:" + path
}

// jwtHeader encodes a header object.
func jwtHeader(t testing.TB, header map[string]any) string {
	t.Helper()
	raw, err := json.Marshal(header)
	if err != nil {
		t.Fatal(err)
	}
	return base64.RawURLEncoding.EncodeToString(raw)
}

// jwtClaims encodes a claims object.
func jwtClaims(t testing.TB, claims map[string]any) string {
	t.Helper()
	raw, err := json.Marshal(claims)
	if err != nil {
		t.Fatal(err)
	}
	return base64.RawURLEncoding.EncodeToString(raw)
}

// signJWT signs header.claims with key under alg.
func signJWT(t testing.TB, alg string, key any, header, claims map[string]any) string {
	t.Helper()
	signingInput := jwtHeader(t, header) + "." + jwtClaims(t, claims)
	digest := sha256.Sum256([]byte(signingInput))
	var signature []byte
	var err error
	switch alg {
	case "RS256":
		signature, err = rsa.SignPKCS1v15(rand.Reader, key.(*rsa.PrivateKey), crypto.SHA256, digest[:])
	case "ES256":
		private := key.(*ecdsa.PrivateKey)
		var r, s *big.Int
		r, s, err = ecdsa.Sign(rand.Reader, private, digest[:])
		if err == nil {
			size := (private.Curve.Params().BitSize + 7) / 8
			signature = append(r.FillBytes(make([]byte, size)), s.FillBytes(make([]byte, size))...)
		}
	case "EdDSA":
		signature = ed25519.Sign(key.(ed25519.PrivateKey), []byte(signingInput))
	default:
		t.Fatalf("unsupported test algorithm %q", alg)
	}
	if err != nil {
		t.Fatal(err)
	}
	return signingInput + "." + base64.RawURLEncoding.EncodeToString(signature)
}

// newTestJWTResolver builds the production resolver over a JWKS file.
func newTestJWTResolver(t *testing.T, jwks string, mutate func(*principalSettings)) *jwtPrincipalResolver {
	t.Helper()
	settings := principalDefaults(principalSettings{
		Mode:      PrincipalModeJWT,
		JWKS:      jwks,
		Issuer:    "https://issuer.example",
		Audiences: []string{"shaper"},
	})
	if mutate != nil {
		mutate(&settings)
	}
	resolver, err := newJWTPrincipalResolver(settings, nil)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = resolver.Close() })
	out := resolver.(*jwtPrincipalResolver)
	out.now = func() time.Time { return testClock }
	return out
}

// validClaims is a token's claim set that passes every check.
func validClaims() map[string]any {
	return map[string]any{
		"iss": "https://issuer.example",
		"aud": []string{"other", "shaper"},
		"sub": "user-1",
		"exp": testClock.Add(time.Hour).Unix(),
		"iat": testClock.Add(-time.Minute).Unix(),
	}
}

// resolveHeader runs one token through the resolver.
func resolveHeader(t *testing.T, resolver transcode.PrincipalResolver, token string) (string, error) {
	t.Helper()
	req := httptest.NewRequest(http.MethodPost, "/v1/messages", nil)
	req.Header.Set("Authorization", "Bearer "+token)
	return resolver.Resolve(req.Context(), req)
}

// TestJWTPrincipalVerifiesAlgorithms proves RS256, ES256, and EdDSA tokens
// verify against their JWKS and produce the canonical principal.
func TestJWTPrincipalVerifiesAlgorithms(t *testing.T) {
	rsaKey, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		t.Fatal(err)
	}
	ecKey, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	edPublic, edPrivate, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	jwks := writeJWKSFile(t, jwksDocument(t,
		rsaJWK(t, &rsaKey.PublicKey, "rsa-1"),
		ecJWK(t, &ecKey.PublicKey, "ec-1", "ES256"),
		edJWK(t, edPublic, "ed-1"),
	))
	for _, tc := range []struct {
		alg string
		kid string
		key any
	}{
		{"RS256", "rsa-1", rsaKey},
		{"ES256", "ec-1", ecKey},
		{"EdDSA", "ed-1", edPrivate},
	} {
		t.Run(tc.alg, func(t *testing.T) {
			resolver := newTestJWTResolver(t, jwks, nil)
			token := signJWT(t, tc.alg, tc.key,
				map[string]any{"alg": tc.alg, "typ": "JWT", "kid": tc.kid},
				validClaims())
			principal, err := resolveHeader(t, resolver, token)
			if err != nil {
				t.Fatalf("resolve: %v", err)
			}
			want := "jwt:" + string(lenPrefixedJoin([]string{"https://issuer.example", "user-1", ""}))
			if principal != want {
				t.Fatalf("principal = %q, want %q", principal, want)
			}
		})
	}
}

// TestJWTPrincipalGrantClaimsBindAuthority proves the configured grant claims
// are folded into the principal deterministically, so a grant change yields a
// different principal.
func TestJWTPrincipalGrantClaimsBindAuthority(t *testing.T) {
	rsaKey, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		t.Fatal(err)
	}
	jwks := writeJWKSFile(t, jwksDocument(t, rsaJWK(t, &rsaKey.PublicKey, "rsa-1")))
	resolver := newTestJWTResolver(t, jwks, func(s *principalSettings) {
		s.GrantClaims = []string{"scp", "tid"}
	})
	sign := func(claims map[string]any) string {
		return signJWT(t, "RS256", rsaKey, map[string]any{"alg": "RS256", "kid": "rsa-1"}, claims)
	}
	base := validClaims()
	base["tid"] = "tenant-a"
	base["scp"] = "read write"
	first, err := resolveHeader(t, resolver, sign(base))
	if err != nil {
		t.Fatal(err)
	}
	// scp tokens are space-split and sorted; claim order and token order do
	// not change the principal.
	reordered := validClaims()
	reordered["scp"] = "write read"
	reordered["tid"] = "tenant-a"
	second, err := resolveHeader(t, resolver, sign(reordered))
	if err != nil {
		t.Fatal(err)
	}
	if first != second {
		t.Fatalf("grant order changed the principal: %q vs %q", first, second)
	}
	revoked := validClaims()
	revoked["tid"] = "tenant-a"
	revoked["scp"] = "read"
	third, err := resolveHeader(t, resolver, sign(revoked))
	if err != nil {
		t.Fatal(err)
	}
	if third == first {
		t.Fatal("revoking a scope kept the same principal")
	}
}

// TestJWTPrincipalRejections proves each disallowed token shape fails as a 401
// invalid_principal_credentials refusal.
func TestJWTPrincipalRejections(t *testing.T) {
	rsaKey, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		t.Fatal(err)
	}
	otherRSA, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		t.Fatal(err)
	}
	jwks := writeJWKSFile(t, jwksDocument(t, rsaJWK(t, &rsaKey.PublicKey, "rsa-1")))
	resolver := newTestJWTResolver(t, jwks, nil)
	sign := func(header, claims map[string]any) string {
		return signJWT(t, "RS256", rsaKey, header, claims)
	}
	baseHeader := func() map[string]any { return map[string]any{"alg": "RS256", "kid": "rsa-1"} }
	expired := validClaims()
	expired["exp"] = testClock.Add(-time.Hour).Unix()
	notYet := validClaims()
	notYet["nbf"] = testClock.Add(time.Hour).Unix()
	noExp := validClaims()
	delete(noExp, "exp")
	cases := map[string]string{
		"alg none":         jwtHeader(t, map[string]any{"alg": "none", "kid": "rsa-1"}) + "." + jwtClaims(t, validClaims()) + ".",
		"alg HS256":        jwtHeader(t, map[string]any{"alg": "HS256", "kid": "rsa-1"}) + "." + jwtClaims(t, validClaims()) + ".c2ln",
		"crit parameter":   sign(map[string]any{"alg": "RS256", "kid": "rsa-1", "crit": []string{"exp"}}, validClaims()),
		"jku parameter":    sign(map[string]any{"alg": "RS256", "kid": "rsa-1", "jku": "https://evil.example/jwks"}, validClaims()),
		"jwk parameter":    sign(map[string]any{"alg": "RS256", "kid": "rsa-1", "jwk": map[string]any{"kty": "RSA"}}, validClaims()),
		"x5u parameter":    sign(map[string]any{"alg": "RS256", "kid": "rsa-1", "x5u": "https://evil.example/cert"}, validClaims()),
		"x5c parameter":    sign(map[string]any{"alg": "RS256", "kid": "rsa-1", "x5c": []string{"cert"}}, validClaims()),
		"wrong issuer":     sign(baseHeader(), func() map[string]any { c := validClaims(); c["iss"] = "https://other.example"; return c }()),
		"wrong audience":   sign(baseHeader(), func() map[string]any { c := validClaims(); c["aud"] = "other"; return c }()),
		"expired":          sign(baseHeader(), expired),
		"not yet valid":    sign(baseHeader(), notYet),
		"missing exp":      sign(baseHeader(), noExp),
		"missing subject":  sign(baseHeader(), func() map[string]any { c := validClaims(); delete(c, "sub"); return c }()),
		"unknown kid":      sign(map[string]any{"alg": "RS256", "kid": "rsa-unknown"}, validClaims()),
		"wrong key":        signJWT(t, "RS256", otherRSA, baseHeader(), validClaims()),
		"tampered payload": strings.Split(sign(baseHeader(), validClaims()), ".")[0] + "." + jwtClaims(t, func() map[string]any { c := validClaims(); c["sub"] = "admin"; return c }()) + "." + strings.Split(sign(baseHeader(), validClaims()), ".")[2],
	}
	for name, token := range cases {
		t.Run(name, func(t *testing.T) {
			_, err := resolveHeader(t, resolver, token)
			var authErr *transcode.PrincipalAuthError
			if !errors.As(err, &authErr) || authErr.Status != http.StatusUnauthorized ||
				authErr.Type != "authentication_error" || authErr.Code != "invalid_principal_credentials" {
				t.Fatalf("error = %v, want a 401 authentication_error invalid_principal_credentials refusal", err)
			}
		})
	}
}

// TestJWTPrincipalTypAndHeader proves the optional typ check and the header
// extraction rules.
func TestJWTPrincipalTypAndHeader(t *testing.T) {
	rsaKey, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		t.Fatal(err)
	}
	jwks := writeJWKSFile(t, jwksDocument(t, rsaJWK(t, &rsaKey.PublicKey, "rsa-1")))
	resolver := newTestJWTResolver(t, jwks, func(s *principalSettings) {
		s.Typ = "at+jwt"
		s.JWTHeader = "X-Principal-JWT"
	})
	if header := resolver.ConsumedHeader(); header != "X-Principal-JWT" {
		t.Fatalf("consumed header = %q", header)
	}
	if resolver.KeepsForwardedHeader() {
		t.Fatal("a dedicated JWT header must never be kept for the upstream")
	}
	sign := func(typ string) string {
		return signJWT(t, "RS256", rsaKey, map[string]any{"alg": "RS256", "kid": "rsa-1", "typ": typ}, validClaims())
	}
	req := httptest.NewRequest(http.MethodPost, "/v1/messages", nil)
	req.Header.Set("X-Principal-JWT", sign("application/at+jwt"))
	if _, err := resolver.Resolve(req.Context(), req); err != nil {
		t.Fatalf("the application/ prefix must match: %v", err)
	}
	req.Header.Set("X-Principal-JWT", sign("JWT"))
	if _, err := resolver.Resolve(req.Context(), req); err == nil {
		t.Fatal("a mismatched typ was accepted")
	}
}

// TestJWKSetHTTPSRefresh proves a remote key set is fetched over HTTPS with
// the configured CA, refreshed periodically, and that an unknown kid triggers
// at most one rate-limited on-demand refresh.
func TestJWKSetHTTPSRefresh(t *testing.T) {
	rsaKey, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		t.Fatal(err)
	}
	served := jwksDocument(t, rsaJWK(t, &rsaKey.PublicKey, "rsa-1"))
	server := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_, _ = w.Write(served)
	}))
	defer server.Close()
	caPEM := pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: server.Certificate().Raw})
	refreshes := make(chan string, 64)
	set, err := newJWKSet(
		"https://"+server.Listener.Addr().String()+"/jwks",
		"base64:"+base64.StdEncoding.EncodeToString(caPEM),
		10*time.Millisecond,
		func(result string) { refreshes <- result },
	)
	if err != nil {
		t.Fatalf("newJWKSet: %v", err)
	}
	defer set.Close()
	// The periodic loop reports successes.
	deadline := time.After(5 * time.Second)
	for {
		select {
		case result := <-refreshes:
			if result == "success" {
				goto refreshed
			}
		case <-deadline:
			t.Fatal("no successful refresh was reported")
		}
	}
refreshed:
	// A key the set does not hold triggers an on-demand refresh, and an
	// immediate second request is rate-limited.
	if _, err := set.keysFor(t.Context(), "rsa-unknown", "RS256"); err == nil {
		t.Fatal("an unknown kid resolved a key")
	}
	sawRateLimited := false
	for len(refreshes) > 0 {
		if <-refreshes == "rate_limited" {
			sawRateLimited = true
		}
	}
	if !sawRateLimited {
		t.Fatal("a repeated unknown kid was not rate-limited")
	}
}

// TestTrustedHeaderResolver proves the peer must be a trusted proxy (with
// IPv4-mapped IPv6 unmapping) and the header must be unambiguous.
func TestTrustedHeaderResolver(t *testing.T) {
	resolver, err := newTrustedHeaderResolver(principalSettings{
		Mode:           PrincipalModeTrustedHeader,
		Header:         "X-Forwarded-User",
		TrustedProxies: []string{"127.0.0.1/32", "10.0.0.0/8"},
	})
	if err != nil {
		t.Fatal(err)
	}
	resolve := func(remote, value string) (string, error) {
		req := httptest.NewRequest(http.MethodPost, "/v1/messages", nil)
		req.RemoteAddr = remote
		if value != "" {
			req.Header.Set("X-Forwarded-User", value)
		}
		return resolver.Resolve(req.Context(), req)
	}
	if principal, err := resolve("10.1.2.3:1234", "alice"); err != nil || principal != "alice" {
		t.Fatalf("trusted peer = %q, %v", principal, err)
	}
	// A dual-stack listener delivers IPv4 peers IPv4-mapped.
	if principal, err := resolve("[::ffff:127.0.0.1]:1234", "alice"); err != nil || principal != "alice" {
		t.Fatalf("IPv4-mapped trusted peer = %q, %v", principal, err)
	}
	if _, err := resolve("192.0.2.1:1234", "alice"); err == nil {
		t.Fatal("an untrusted peer was accepted")
	} else {
		var authErr *transcode.PrincipalAuthError
		if !errors.As(err, &authErr) || authErr.Status != http.StatusForbidden || authErr.Code != "untrusted_principal_proxy" {
			t.Fatalf("untrusted peer error = %v, want 403 untrusted_principal_proxy", err)
		}
	}
	if _, err := resolve("10.1.2.3:1234", ""); err == nil {
		t.Fatal("a missing principal header was accepted")
	}
}

// TestMTLSPrincipalResolver proves the verified certificate chain is the only
// source of identity.
func TestMTLSPrincipalResolver(t *testing.T) {
	resolver := &mtlsPrincipalResolver{source: MTLSSourceSPIFFE}
	if _, err := resolver.Resolve(t.Context(), httptest.NewRequest(http.MethodPost, "/", nil)); err == nil {
		t.Fatal("a plaintext request was accepted")
	}
	leaf := testLeafCertificate(t)
	req := httptest.NewRequest(http.MethodPost, "/", nil)
	req.TLS = &tls.ConnectionState{VerifiedChains: [][]*x509.Certificate{{leaf}}}
	principal, err := resolver.Resolve(req.Context(), req)
	if err != nil {
		t.Fatalf("resolve: %v", err)
	}
	if principal != "spiffe://cluster/ns/default/sa/alice" {
		t.Fatalf("principal = %q", principal)
	}
}

// TestPrincipalDualFlagScopes proves the principal flags are server scope with
// a per-provider override: an unset provider inherits, an explicit one wins,
// and an incoherent provider override fails at startup naming its flag.
func TestPrincipalDualFlagScopes(t *testing.T) {
	resolve := func(args ...string) (*Config, error) {
		t.Helper()
		cfg, err := Parse(args)
		if err != nil {
			return nil, err
		}
		return cfg, cfg.ResolveAndValidate()
	}

	// Server scope is inherited by the provider.
	cfg, err := resolve(
		"-upstream", "https://api.example.com",
		"-transcode-responses-messages",
		"-transcode-principal-mode", "trusted-header",
		"-transcode-principal-header", "X-User",
		"-transcode-principal-trusted-proxy", "10.0.0.0/8",
	)
	if err != nil {
		t.Fatalf("server-scope principal flags: %v", err)
	}
	if resolver := cfg.Providers[0].PrincipalResolver(); resolver == nil {
		t.Fatal("the provider inherited no principal resolver")
	} else {
		if mode, ok := resolver.(transcode.PrincipalModeNamer); !ok || mode.PrincipalMode() != "trusted_header" {
			t.Fatalf("inherited resolver = %T, want the trusted-header resolver", resolver)
		}
	}

	// A provider section overrides the server setting; a repeatable dual
	// flag REPLACES the server list.
	cfg, err = resolve(
		"-transcode-principal-mode", "trusted-header",
		"-transcode-principal-header", "X-User",
		"-transcode-principal-trusted-proxy", "10.0.0.0/8",
		"--provider=a", "-upstream", "https://a.example.com", "-prefix", "/a", "-transcode-responses-messages",
		"-transcode-principal-trusted-proxy", "192.0.2.0/24",
		"--provider=b", "-upstream", "https://b.example.com", "-prefix", "/b", "-transcode-responses-messages",
	)
	if err != nil {
		t.Fatalf("provider-scope override: %v", err)
	}
	a, b := cfg.Providers[0].PrincipalResolver(), cfg.Providers[1].PrincipalResolver()
	if a == nil || b == nil {
		t.Fatal("a provider lost its principal resolver")
	}
	if a == b {
		t.Fatal("providers with different trusted-proxy lists share one resolver")
	}

	// An incoherent provider override fails at startup, naming the flag.
	_, err = resolve(
		"--provider=a", "-upstream", "https://a.example.com", "-transcode-responses-messages",
		"-transcode-principal-mode", "jwt",
	)
	if err == nil || !strings.Contains(err.Error(), "-transcode-principal-jwks") {
		t.Fatalf("jwt without a JWKS: error = %v, want it to name -transcode-principal-jwks", err)
	}
	_, err = resolve(
		"--provider=a", "-upstream", "https://a.example.com", "-transcode-responses-messages",
		"-transcode-principal-mode", "mtls",
	)
	if err == nil || !strings.Contains(err.Error(), "-bind-tls") {
		t.Fatalf("mtls without inbound TLS: error = %v, want it to name -bind-tls", err)
	}
}

func TestPrincipalRejectsSettingsWithoutSuitableMode(t *testing.T) {
	for _, tc := range []struct {
		flag, value string
	}{
		{"-transcode-principal-jwks", "file:missing"},
		{"-transcode-principal-jwt-header", "X-Token"},
		{"-transcode-principal-clock-skew", "-1s"},
		{"-transcode-principal-clock-skew", "0"},
		{"-transcode-principal-clock-skew", "30s"},
		{"-transcode-principal-jwks-refresh", "-1s"},
		{"-transcode-principal-jwks-refresh", "15m"},
		{"-transcode-principal-header", "X-User"},
		{"-transcode-principal-mtls-source", "cn"},
	} {
		t.Run(tc.flag, func(t *testing.T) {
			cfg, err := Parse([]string{"-upstream", "https://example.com", tc.flag, tc.value})
			if err != nil {
				t.Fatal(err)
			}
			defer cfg.Close()
			if err := cfg.ResolveAndValidate(); err == nil || !strings.Contains(err.Error(), "-transcode-principal-") {
				t.Fatalf("expected principal configuration error, got %v", err)
			}
		})
	}
}

// TestPrincipalClockSkewFlag proves the documented 30s leeway applies when the
// flag is unset, and that an explicit zero, in either scope, allows none.
func TestPrincipalClockSkewFlag(t *testing.T) {
	rsaKey, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		t.Fatal(err)
	}
	jwks := writeJWKSFile(t, jwksDocument(t, rsaJWK(t, &rsaKey.PublicKey, "rsa-1")))
	claims := validClaims()
	claims["exp"] = testClock.Add(-10 * time.Second).Unix()
	token := signJWT(t, "RS256", rsaKey, map[string]any{"alg": "RS256", "kid": "rsa-1"}, claims)
	for _, tc := range []struct {
		name             string
		server, provider []string
		accepted         bool
	}{
		{name: "default", accepted: true},
		{name: "server zero", server: []string{"-transcode-principal-clock-skew", "0"}},
		{name: "provider zero", server: []string{"-transcode-principal-clock-skew", "1m"}, provider: []string{"-transcode-principal-clock-skew", "0"}},
		{name: "inherited", server: []string{"-transcode-principal-clock-skew", "1m"}, accepted: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			args := append([]string{
				"-transcode-principal-mode", "jwt", "-transcode-principal-jwks", jwks,
				"-transcode-principal-issuer", "https://issuer.example", "-transcode-principal-audience", "shaper",
			}, tc.server...)
			args = append(args, "--provider=a", "-upstream", "https://a.example.com", "-transcode-responses-messages")
			cfg, err := Parse(append(args, tc.provider...))
			if err != nil {
				t.Fatal(err)
			}
			defer cfg.Close()
			if err := cfg.ResolveAndValidate(); err != nil {
				t.Fatal(err)
			}
			resolver := cfg.Providers[0].PrincipalResolver().(*jwtPrincipalResolver)
			resolver.now = func() time.Time { return testClock }
			if _, err := resolveHeader(t, resolver, token); (err == nil) != tc.accepted {
				t.Fatalf("token expired 10s ago: error = %v, want accepted %v", err, tc.accepted)
			}
		})
	}
}

// TestPrincipalJWKSRefreshMustBePositive proves an explicit zero interval is
// refused instead of silently becoming the default.
func TestPrincipalJWKSRefreshMustBePositive(t *testing.T) {
	cfg, err := Parse([]string{
		"-upstream", "https://api.example.com", "-transcode-responses-messages",
		"-transcode-principal-mode", "jwt", "-transcode-principal-jwks", "https://issuer.example/jwks",
		"-transcode-principal-issuer", "https://issuer.example", "-transcode-principal-audience", "shaper",
		"-transcode-principal-jwks-refresh", "0",
	})
	if err != nil {
		t.Fatal(err)
	}
	defer cfg.Close()
	if err := cfg.ResolveAndValidate(); err == nil || !strings.Contains(err.Error(), "-transcode-principal-jwks-refresh must be positive") {
		t.Fatalf("error = %v, want the refresh interval refused", err)
	}
}

// TestDecodeJWTMembersRejectsDuplicatesAndTrailing proves the strict JWT
// member decoder refuses duplicate names, trailing data, and non-objects.
func TestDecodeJWTMembersRejectsDuplicatesAndTrailing(t *testing.T) {
	for name, raw := range map[string]string{
		"duplicate": `{"a":1,"a":2}`,
		"trailing":  `{"a":1} {"b":2}`,
		"array":     `[1]`,
		"scalar":    `"x"`,
	} {
		if _, err := decodeJWTMembers([]byte(raw)); err == nil {
			t.Errorf("%s accepted: %s", name, raw)
		}
	}
	members, err := decodeJWTMembers([]byte(`{"a":1,"b":"x"}`))
	if err != nil || members["b"] != "x" {
		t.Fatalf("valid object = %v, %v", members, err)
	}
}

// TestJWTPrincipalRefusesKeyOps proves a JWK restricted to encrypt cannot
// verify a signature.
func TestJWTPrincipalRefusesKeyOps(t *testing.T) {
	rsaKey, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		t.Fatal(err)
	}
	key := rsaJWK(t, &rsaKey.PublicKey, "rsa-1")
	key["key_ops"] = []string{"encrypt"}
	resolver := newTestJWTResolver(t, writeJWKSFile(t, jwksDocument(t, key)), nil)
	token := signJWT(t, "RS256", rsaKey, map[string]any{"alg": "RS256", "kid": "rsa-1"}, validClaims())
	if _, err := resolveHeader(t, resolver, token); err == nil {
		t.Fatal("a key restricted to encrypt verified a signature")
	}
}

func TestJWTPrincipalCustomHeaderValidationPrecedesCredentialRead(t *testing.T) {
	for _, header := range []string{"X Invalid", "Content-Length", "X-Api-Key", "X-Provider-Secret"} {
		t.Run(header, func(t *testing.T) {
			cfg, err := Parse([]string{"-upstream", "https://api.example.com", "-auth-mode", "header:X-Provider-Secret",
				"-auth-source", "file:/missing", "-transcode-principal-mode", "jwt", "-transcode-principal-jwks", "file:/missing",
				"-transcode-principal-issuer", "issuer", "-transcode-principal-audience", "audience",
				"-transcode-principal-jwt-header", header})
			if err != nil {
				t.Fatal(err)
			}
			defer cfg.Close()
			if err := cfg.ResolveAndValidate(); err == nil || !strings.Contains(err.Error(), "-transcode-principal-jwt-header") {
				t.Fatalf("ResolveAndValidate=%v, want header refusal before secret read", err)
			}
		})
	}
}

// TestPrincipalModeOverrideDropsServerModeSettings proves a provider can choose
// another mode than the server without inheriting settings that belong only to
// the mode it replaced.
func TestPrincipalModeOverrideDropsServerModeSettings(t *testing.T) {
	cfg, err := Parse([]string{
		"-transcode-principal-mode", "trusted-header",
		"-transcode-principal-header", "X-User",
		"-transcode-principal-trusted-proxy", "10.0.0.0/8",
		"--provider", "-name", "a", "-upstream", "https://a.example", "-prefix", "/a",
		"--provider", "-name", "b", "-upstream", "https://b.example", "-prefix", "/b",
		"-transcode-principal-mode", "auto",
	})
	if err != nil {
		t.Fatal(err)
	}
	defer cfg.Close()
	if err := cfg.ResolveAndValidate(); err != nil {
		t.Fatalf("ResolveAndValidate = %v, want the override accepted", err)
	}
	if cfg.Providers[0].PrincipalResolver() == nil || cfg.Providers[1].PrincipalResolver() != nil {
		t.Fatal("the mode override changed the wrong provider")
	}
}

// TestTrustedHeaderPeerForms proves a zoned link-local peer matches its prefix,
// and that a prefix no unmapped peer could match is refused at startup.
func TestTrustedHeaderPeerForms(t *testing.T) {
	addr, err := peerAddr("[fe80::1%en0]:1234")
	if err != nil || !netip.MustParsePrefix("fe80::/10").Contains(addr) {
		t.Fatalf("peerAddr = %v, %v, want an address inside fe80::/10", addr, err)
	}
	cfg, err := Parse([]string{
		"-upstream", "https://a.example",
		"-transcode-principal-mode", "trusted-header",
		"-transcode-principal-header", "X-User",
		"-transcode-principal-trusted-proxy", "::ffff:10.0.0.0/104",
	})
	if err != nil {
		t.Fatal(err)
	}
	defer cfg.Close()
	if err := cfg.ResolveAndValidate(); err == nil || !strings.Contains(err.Error(), "IPv4 form") {
		t.Fatalf("ResolveAndValidate = %v, want the mapped prefix refused", err)
	}
}

// TestMTLSCommonNameMustBeUnique proves a certificate naming two common names
// carries no unambiguous identity.
func TestMTLSCommonNameMustBeUnique(t *testing.T) {
	name := func(values ...string) *x509.Certificate {
		leaf := &x509.Certificate{}
		for _, value := range values {
			leaf.Subject.Names = append(leaf.Subject.Names, pkix.AttributeTypeAndValue{Type: commonNameOID, Value: value})
			leaf.Subject.CommonName = value
		}
		return leaf
	}
	if got, ok := mtlsIdentity(name("one"), MTLSSourceCN); !ok || got != "one" {
		t.Fatalf("single common name = %q, %v", got, ok)
	}
	if got, ok := mtlsIdentity(name("one", "two"), MTLSSourceCN); ok {
		t.Fatalf("two common names yielded %q, want a refusal", got)
	}
}

// blockingJWKSSource serves one key set once its gate opens.
type blockingJWKSSource struct {
	entered, release chan struct{}
	body             []byte
}

func (s *blockingJWKSSource) load(ctx context.Context) ([]byte, error) {
	s.entered <- struct{}{}
	select {
	case <-s.release:
		return s.body, nil
	case <-ctx.Done():
		return nil, ctx.Err()
	}
}

// TestJWKSetSharesOnDemandRefresh proves every request that names a newly
// published key is served by the one fetch that brings it, and that the caller
// who triggered the fetch cannot cancel it for the others.
func TestJWKSetSharesOnDemandRefresh(t *testing.T) {
	rsaKey, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		t.Fatal(err)
	}
	source := &blockingJWKSSource{
		entered: make(chan struct{}, 8),
		release: make(chan struct{}),
		body:    jwksDocument(t, rsaJWK(t, &rsaKey.PublicKey, "rotated")),
	}
	set := &jwkSet{source: source, refreshable: true, refreshSlot: make(chan struct{}, 1)}
	set.ctx, set.cancel = context.WithCancel(t.Context())
	defer set.cancel()

	leaderCtx, abandon := context.WithCancel(t.Context())
	leader := make(chan error, 1)
	go func() {
		_, err := set.keysFor(leaderCtx, "rotated", "RS256")
		leader <- err
	}()
	<-source.entered
	abandon()
	waiters := make(chan error, 8)
	for range cap(waiters) {
		go func() {
			_, err := set.keysFor(t.Context(), "rotated", "RS256")
			waiters <- err
		}()
	}
	close(source.release)
	if err := <-leader; err != nil {
		t.Errorf("the departing caller cancelled the shared fetch: %v", err)
	}
	for range cap(waiters) {
		if err := <-waiters; err != nil {
			t.Errorf("a concurrent request for the rotated key was refused: %v", err)
		}
	}
	if extra := len(source.entered); extra != 0 {
		t.Errorf("%d extra fetches, want one shared fetch", extra)
	}
}

// TestMTLSSPIFFERequiresOnlyURISAN proves a certificate with a second URI SAN
// is not accepted as an X.509-SVID, whatever the other scheme is.
func TestMTLSSPIFFERequiresOnlyURISAN(t *testing.T) {
	uri := func(raw string) *url.URL {
		parsed, err := url.Parse(raw)
		if err != nil {
			t.Fatal(err)
		}
		return parsed
	}
	id := uri("spiffe://example.org/workload")
	if got, ok := mtlsIdentity(&x509.Certificate{URIs: []*url.URL{id}}, MTLSSourceSPIFFE); !ok || got != id.String() {
		t.Fatalf("one SPIFFE ID = %q, %v", got, ok)
	}
	for _, second := range []string{"spiffe://example.org/other", "https://example.org/other"} {
		if got, ok := mtlsIdentity(&x509.Certificate{URIs: []*url.URL{id, uri(second)}}, MTLSSourceSPIFFE); ok {
			t.Errorf("a second URI SAN %s yielded %q, want a refusal", second, got)
		}
	}
}
