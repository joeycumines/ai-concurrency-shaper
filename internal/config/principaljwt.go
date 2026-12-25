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
	"bytes"
	"context"
	"crypto"
	"crypto/ecdsa"
	"crypto/ed25519"
	"crypto/elliptic"
	"crypto/rsa"
	"crypto/sha256"
	"crypto/sha512"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"hash"
	"math/big"
	"net/http"
	"slices"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/joeycumines/ai-concurrency-shaper/internal/transcode"
	"github.com/joeycumines/ai-concurrency-shaper/internal/transcode/wire"
)

// jwtPrincipalResolver verifies RFC 8725 / RFC 9068 asymmetric bearer JWTs
// against a configured JWKS. It trusts only an explicit alg allowlist and
// selects keys only from the configured set: no token can name its own key.
type jwtPrincipalResolver struct {
	header      string
	keys        *jwkSet
	issuer      string
	audiences   []string
	claim       string
	grantClaims []string
	typ         string
	skew        time.Duration
	now         func() time.Time
}

func newJWTPrincipalResolver(settings principalSettings, onRefresh func(string)) (transcode.PrincipalResolver, error) {
	keys, err := newJWKSet(settings.JWKS, settings.JWKSCA, settings.JWKSRefresh.value, onRefresh)
	if err != nil {
		return nil, err
	}
	return &jwtPrincipalResolver{
		header:      settings.JWTHeader,
		keys:        keys,
		issuer:      settings.Issuer,
		audiences:   settings.Audiences,
		claim:       settings.Claim,
		grantClaims: settings.GrantClaims,
		typ:         settings.Typ,
		skew:        settings.ClockSkew.value,
		now:         time.Now,
	}, nil
}

func (r *jwtPrincipalResolver) Close() error {
	return r.keys.Close()
}

// ConsumedHeader implements transcode.PrincipalHeader.
func (r *jwtPrincipalResolver) ConsumedHeader() string { return r.header }

// KeepsForwardedHeader implements transcode.PrincipalHeader: a JWT in
// Authorization may itself be the credential the upstream expects.
func (r *jwtPrincipalResolver) KeepsForwardedHeader() bool {
	return strings.EqualFold(r.header, "Authorization")
}

// PrincipalMode implements transcode.PrincipalModeNamer.
func (r *jwtPrincipalResolver) PrincipalMode() string { return "jwt" }

// bearerToken extracts the token from the configured header. For
// Authorization the value must be a Bearer credential; any other header
// carries the raw token.
func (r *jwtPrincipalResolver) bearerToken(req *http.Request) (string, error) {
	values := req.Header.Values(r.header)
	missing := &transcode.PrincipalAuthError{
		Status:  http.StatusUnauthorized,
		Type:    "authentication_error",
		Code:    "missing",
		Message: fmt.Sprintf("the %s header carrying the principal JWT is missing", r.header),
		Reason:  "missing",
	}
	if len(values) == 0 {
		return "", missing
	}
	tokens := make([]string, 0, len(values))
	for _, value := range values {
		value = strings.TrimSpace(value)
		if strings.EqualFold(r.header, "Authorization") {
			scheme, token, ok := strings.Cut(value, " ")
			if !ok || !strings.EqualFold(scheme, "Bearer") || strings.TrimSpace(token) == "" {
				return "", &transcode.PrincipalAuthError{
					Status:  http.StatusUnauthorized,
					Type:    "authentication_error",
					Code:    "invalid_principal_credentials",
					Message: "the Authorization header must carry a non-empty Bearer JWT",
					Reason:  "invalid_token",
				}
			}
			value = strings.TrimSpace(token)
		}
		if value == "" {
			return "", missing
		}
		tokens = append(tokens, value)
	}
	for _, token := range tokens[1:] {
		if token != tokens[0] {
			return "", &transcode.PrincipalAuthError{
				Status:  http.StatusUnauthorized,
				Type:    "authentication_error",
				Code:    "invalid_principal_credentials",
				Message: "the request carries multiple different principal JWTs",
				Reason:  "invalid_token",
			}
		}
	}
	return tokens[0], nil
}

// Resolve verifies the JWT and returns its canonical principal.
func (r *jwtPrincipalResolver) Resolve(ctx context.Context, req *http.Request) (string, error) {
	token, err := r.bearerToken(req)
	if err != nil {
		return "", err
	}
	invalid := func(reason, message string) error {
		return &transcode.PrincipalAuthError{
			Status:  http.StatusUnauthorized,
			Type:    "authentication_error",
			Code:    "invalid_principal_credentials",
			Message: message,
			Reason:  reason,
		}
	}
	header, payload, signingInput, signature, err := splitJWT(token)
	if err != nil {
		return "", invalid("invalid_token", err.Error())
	}
	head, err := decodeJWTMembers(header)
	if err != nil {
		return "", invalid("invalid_token", "the JWT header is not a JSON object")
	}
	for _, banned := range []string{"jku", "jwk", "x5u", "x5c", "crit"} {
		if _, present := head[banned]; present {
			return "", invalid("invalid_token", fmt.Sprintf("the JWT header carries the unsupported %q parameter", banned))
		}
	}
	alg, _ := head["alg"].(string)
	if alg == "" {
		return "", invalid("bad_alg", "the JWT header carries no algorithm")
	}
	if _, ok := allowedJWTAlgorithms[alg]; !ok {
		return "", invalid("bad_alg", fmt.Sprintf("the JWT algorithm %q is not allowed", alg))
	}
	kid, _ := head["kid"].(string)
	typ, _ := head["typ"].(string)
	if r.typ != "" && !jwtTypeMatches(typ, r.typ) {
		return "", invalid("bad_claim", fmt.Sprintf("the JWT type %q does not match the configured %q", typ, r.typ))
	}

	keys, err := r.keys.keysFor(ctx, kid, alg)
	if err != nil {
		return "", err
	}
	verified := false
	for _, key := range keys {
		if err := key.verify(alg, signingInput, signature); err == nil {
			verified = true
			break
		}
	}
	if !verified {
		return "", invalid("invalid_token", "the JWT signature is not valid for any configured key")
	}

	claims, err := decodeJWTMembers(payload)
	if err != nil {
		return "", invalid("invalid_token", "the JWT payload is not a JSON object")
	}
	now := r.now()
	if err := r.checkClaims(claims, now); err != nil {
		return "", invalid(claimsReason(err), err.Error())
	}
	issuer, _ := claims["iss"].(string)
	value, _ := claims[r.claim].(string)
	if value == "" {
		return "", invalid("bad_claim", fmt.Sprintf("the JWT claim %q is missing or not a string", r.claim))
	}
	return "jwt:" + string(lenPrefixedJoin([]string{issuer, value, r.grantSuffix(claims)})), nil
}

// claimsReason maps a claim failure to the closed metric reason.
func claimsReason(err error) string {
	message := err.Error()
	switch {
	case strings.Contains(message, "expired"), strings.Contains(message, "not valid yet"):
		return "expired"
	case strings.Contains(message, "audience"):
		return "bad_claim"
	case strings.Contains(message, "issuer"):
		return "bad_claim"
	default:
		return "invalid_token"
	}
}

// checkClaims enforces the temporal and registered claims.
func (r *jwtPrincipalResolver) checkClaims(claims map[string]any, now time.Time) error {
	issuer, _ := claims["iss"].(string)
	if issuer != r.issuer {
		return fmt.Errorf("the JWT issuer %q is not the configured issuer", issuer)
	}
	if !r.audienceMatches(claims["aud"]) {
		return errors.New("the JWT audience does not match the configured audience")
	}
	exp, ok := numericDate(claims["exp"])
	if !ok {
		return errors.New("the JWT carries no numeric exp claim")
	}
	if now.After(exp.Add(r.skew)) {
		return errors.New("the JWT has expired")
	}
	if raw, present := claims["nbf"]; present {
		nbf, ok := numericDate(raw)
		if !ok {
			return errors.New("the JWT nbf claim is not numeric")
		}
		if now.Add(r.skew).Before(nbf) {
			return errors.New("the JWT is not valid yet")
		}
	}
	return nil
}

// audienceMatches accepts the JWT aud as a string or an array of strings.
func (r *jwtPrincipalResolver) audienceMatches(raw any) bool {
	var got []string
	switch value := raw.(type) {
	case string:
		got = []string{value}
	case []any:
		for _, item := range value {
			text, ok := item.(string)
			if !ok {
				return false
			}
			got = append(got, text)
		}
	}
	for _, want := range r.audiences {
		if slices.Contains(got, want) {
			return true
		}
	}
	return false
}

// grantSuffix canonicalizes the configured grant claims into a deterministic
// length-prefixed suffix, so role/tenant/scope revocation cannot reuse old
// replay authority.
func (r *jwtPrincipalResolver) grantSuffix(claims map[string]any) string {
	names := append([]string(nil), r.grantClaims...)
	sort.Strings(names)
	var parts []string
	for _, name := range names {
		raw, present := claims[name]
		if !present {
			continue
		}
		var values []string
		switch value := raw.(type) {
		case string:
			if name == "scp" {
				values = strings.Fields(value)
			} else {
				values = []string{value}
			}
		case []any:
			for _, item := range value {
				encoded, _ := json.Marshal(item)
				values = append(values, string(encoded))
			}
		default:
			encoded, _ := json.Marshal(value)
			values = []string{string(encoded)}
		}
		sort.Strings(values)
		parts = append(parts, name, fmt.Sprintf("%T", raw), string(lenPrefixedJoin(values)))
	}
	return string(lenPrefixedJoin(parts))
}

// jwtTypeMatches compares the token typ with the configured one, accepting
// the optional application/ prefix per RFC 8725 §3.11 / RFC 9068 §2.1.
func jwtTypeMatches(token, configured string) bool {
	trim := func(s string) string {
		s = strings.ToLower(strings.TrimSpace(s))
		return strings.TrimPrefix(s, "application/")
	}
	return trim(token) == trim(configured)
}

// splitJWT splits and decodes the three unpadded base64url segments.
func splitJWT(token string) (header, payload, signingInput, signature []byte, err error) {
	segments := strings.Split(token, ".")
	if len(segments) != 3 {
		return nil, nil, nil, nil, errors.New("the JWT must have three dot-separated segments")
	}
	decode := func(segment string) ([]byte, error) {
		return base64.RawURLEncoding.Strict().DecodeString(segment)
	}
	if header, err = decode(segments[0]); err != nil {
		return nil, nil, nil, nil, errors.New("the JWT header is not unpadded base64url")
	}
	if payload, err = decode(segments[1]); err != nil {
		return nil, nil, nil, nil, errors.New("the JWT payload is not unpadded base64url")
	}
	if signature, err = decode(segments[2]); err != nil {
		return nil, nil, nil, nil, errors.New("the JWT signature is not unpadded base64url")
	}
	signingInput = []byte(segments[0] + "." + segments[1])
	return header, payload, signingInput, signature, nil
}

// decodeJWTMembers decodes one JSON object strictly: a duplicate member name or
// trailing data is refused, and numbers keep their exact token. RFC 7519 §4
// makes claim names unique, and a lenient parser here would invite a parser
// differential with any other service that reads the same issuer's tokens.
func decodeJWTMembers(raw []byte) (map[string]any, error) {
	// The shared wire decoder detects duplicate keys at every depth.
	var checked map[string]json.RawMessage
	if err := wire.Decode(raw, &checked); err != nil {
		return nil, err
	}
	if checked == nil {
		return nil, errors.New("not a JSON object")
	}
	decoder := json.NewDecoder(bytes.NewReader(raw))
	decoder.UseNumber()
	var members map[string]any
	if err := decoder.Decode(&members); err != nil {
		return nil, err
	}
	return members, nil
}

// numericDate reads seconds since the epoch, retaining the fractional
// nanoseconds exactly within the calendar range accepted by the proxy.
func numericDate(raw any) (time.Time, bool) {
	number, ok := raw.(json.Number)
	if !ok {
		return time.Time{}, false
	}
	spelling := number.String()
	if len(spelling) > 128 {
		return time.Time{}, false
	}
	if i := strings.IndexAny(spelling, "eE"); i >= 0 {
		exp, err := strconv.Atoi(spelling[i+1:])
		if err != nil || exp < -400 || exp > 400 {
			return time.Time{}, false
		}
	}
	rational, ok := new(big.Rat).SetString(spelling)
	if !ok {
		return time.Time{}, false
	}
	seconds, remainder := new(big.Int), new(big.Int)
	seconds.QuoRem(rational.Num(), rational.Denom(), remainder)
	if !seconds.IsInt64() || seconds.Int64() < -62135596800 || seconds.Int64() > 253402300799 {
		return time.Time{}, false
	}
	remainder.Mul(remainder, big.NewInt(int64(time.Second)))
	remainder.Quo(remainder, rational.Denom())
	return time.Unix(seconds.Int64(), remainder.Int64()), true
}

// jwtAlgorithm is one allowed asymmetric algorithm.
type jwtAlgorithm struct {
	hash   func() hash.Hash
	crypto crypto.Hash
	curve  elliptic.Curve
}

var allowedJWTAlgorithms = map[string]jwtAlgorithm{
	"RS256": {hash: sha256.New, crypto: crypto.SHA256},
	"RS384": {hash: sha512.New384, crypto: crypto.SHA384},
	"RS512": {hash: sha512.New, crypto: crypto.SHA512},
	"PS256": {hash: sha256.New, crypto: crypto.SHA256},
	"PS384": {hash: sha512.New384, crypto: crypto.SHA384},
	"PS512": {hash: sha512.New, crypto: crypto.SHA512},
	"ES256": {hash: sha256.New, crypto: crypto.SHA256, curve: elliptic.P256()},
	"ES384": {hash: sha512.New384, crypto: crypto.SHA384, curve: elliptic.P384()},
	"ES512": {hash: sha512.New, crypto: crypto.SHA512, curve: elliptic.P521()},
	"EdDSA": {},
}

// jwk is one parsed JSON Web Key.
type jwk struct {
	Kty    string               `json:"kty"`
	Kid    string               `json:"kid"`
	Alg    string               `json:"alg"`
	Use    string               `json:"use"`
	KeyOps wire.Field[[]string] `json:"key_ops"`
	Crv    string               `json:"crv"`
	N      string               `json:"n"`
	E      string               `json:"e"`
	X      string               `json:"x"`
	Y      string               `json:"y"`
}

// verify checks one signature with this key.
func (k jwk) verify(alg string, signingInput, signature []byte) error {
	algorithm, ok := allowedJWTAlgorithms[alg]
	if !ok {
		return fmt.Errorf("algorithm %q is not allowed", alg)
	}
	if k.Alg != "" && k.Alg != alg {
		return errors.New("the key algorithm does not match the token algorithm")
	}
	if k.Use != "" && k.Use != "sig" {
		return errors.New("the key is not a signing key")
	}
	if k.KeyOps.Present && (k.KeyOps.Null || !containsString(k.KeyOps.Value, "verify")) {
		return errors.New("the key does not permit verification")
	}
	digest := func() []byte {
		h := algorithm.hash()
		h.Write(signingInput)
		return h.Sum(nil)
	}
	switch alg {
	case "RS256", "RS384", "RS512", "PS256", "PS384", "PS512":
		if k.Kty != "RSA" {
			return errors.New("the key is not an RSA key")
		}
		public, err := rsaPublicKey(k)
		if err != nil {
			return err
		}
		if strings.HasPrefix(alg, "PS") {
			return rsa.VerifyPSS(public, algorithm.crypto, digest(), signature, &rsa.PSSOptions{SaltLength: rsa.PSSSaltLengthEqualsHash, Hash: algorithm.crypto})
		}
		return rsa.VerifyPKCS1v15(public, algorithm.crypto, digest(), signature)
	case "ES256", "ES384", "ES512":
		if k.Kty != "EC" {
			return errors.New("the key is not an EC key")
		}
		public, err := ecdsaPublicKey(k, algorithm.curve)
		if err != nil {
			return err
		}
		size := (algorithm.curve.Params().BitSize + 7) / 8
		if len(signature) != 2*size {
			return errors.New("the ECDSA signature has the wrong length")
		}
		r := new(big.Int).SetBytes(signature[:size])
		s := new(big.Int).SetBytes(signature[size:])
		if !ecdsa.Verify(public, digest(), r, s) {
			return errors.New("the ECDSA signature is not valid")
		}
		return nil
	case "EdDSA":
		if k.Kty != "OKP" || k.Crv != "Ed25519" {
			return errors.New("the key is not an Ed25519 key")
		}
		raw, err := base64.RawURLEncoding.DecodeString(k.X)
		if err != nil || len(raw) != ed25519.PublicKeySize {
			return errors.New("the Ed25519 key is malformed")
		}
		if len(signature) != ed25519.SignatureSize || !ed25519.Verify(ed25519.PublicKey(raw), signingInput, signature) {
			return errors.New("the Ed25519 signature is not valid")
		}
		return nil
	}
	return errors.New("unsupported algorithm")
}

// rsaPublicKey parses an RSA JWK.
func rsaPublicKey(k jwk) (*rsa.PublicKey, error) {
	n, err := base64.RawURLEncoding.DecodeString(k.N)
	if err != nil {
		return nil, errors.New("the RSA modulus is malformed")
	}
	e, err := base64.RawURLEncoding.DecodeString(k.E)
	if err != nil || len(e) == 0 || len(e) > 4 {
		return nil, errors.New("the RSA exponent is malformed")
	}
	exponent := 0
	for _, b := range e {
		exponent = exponent<<8 | int(b)
	}
	if exponent < 3 {
		return nil, errors.New("the RSA exponent is malformed")
	}
	public := &rsa.PublicKey{N: new(big.Int).SetBytes(n), E: exponent}
	// RFC 8725: keys below the 2048-bit recommendation are refused rather
	// than silently trusted.
	if public.N.BitLen() < 2048 {
		return nil, errors.New("the RSA key is smaller than 2048 bits")
	}
	return public, nil
}

// ecdsaPublicKey parses an EC JWK and checks its curve.
func ecdsaPublicKey(k jwk, want elliptic.Curve) (*ecdsa.PublicKey, error) {
	curves := map[string]elliptic.Curve{"P-256": elliptic.P256(), "P-384": elliptic.P384(), "P-521": elliptic.P521()}
	curve, ok := curves[k.Crv]
	if !ok || curve != want || k.Crv != curveName(want) {
		return nil, errors.New("the EC key curve does not match the algorithm")
	}
	x, errX := base64.RawURLEncoding.DecodeString(k.X)
	y, errY := base64.RawURLEncoding.DecodeString(k.Y)
	if errX != nil || errY != nil {
		return nil, errors.New("the EC key coordinates are malformed")
	}
	point := make([]byte, 1+len(x)+len(y))
	point[0] = 4 // SEC 1 uncompressed form
	copy(point[1:], x)
	copy(point[1+len(x):], y)
	public, err := ecdsa.ParseUncompressedPublicKey(curve, point)
	if err != nil {
		return nil, errors.New("the EC key point is invalid")
	}
	return public, nil
}

// curveName names a curve for JWK comparison.
func curveName(curve elliptic.Curve) string {
	switch curve {
	case elliptic.P256():
		return "P-256"
	case elliptic.P384():
		return "P-384"
	case elliptic.P521():
		return "P-521"
	default:
		return ""
	}
}

// containsString reports slice membership.
func containsString(values []string, want string) bool {
	return slices.Contains(values, want)
}
