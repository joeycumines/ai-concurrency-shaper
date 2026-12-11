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

// Fuzz target for the JWT parser and verifier: arbitrary token text must never
// panic, and a token that verifies must yield a non-empty principal.

import (
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/rsa"
	"net/http"
	"net/http/httptest"
	"testing"
)

// FuzzJWTPrincipal runs arbitrary token strings through the resolver.
func FuzzJWTPrincipal(f *testing.F) {
	rsaKey, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		f.Fatal(err)
	}
	ecKey, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		f.Fatal(err)
	}
	document := jwksDocument(f,
		rsaJWK(f, &rsaKey.PublicKey, "rsa-1"),
		ecJWK(f, &ecKey.PublicKey, "ec-1", "ES256"),
	)
	resolver, err := newJWTPrincipalResolver(principalDefaults(principalSettings{
		Mode:      PrincipalModeJWT,
		JWKS:      writeJWKSFile(f, document),
		Issuer:    "https://issuer.example",
		Audiences: []string{"shaper"},
	}), nil)
	if err != nil {
		f.Fatal(err)
	}
	f.Cleanup(func() { _ = resolver.Close() })
	f.Add(signJWT(f, "RS256", rsaKey, map[string]any{"alg": "RS256", "kid": "rsa-1"}, validClaims()))
	f.Add("a.b.c")
	f.Add("")
	f.Add("..")
	f.Add("eyJhbGciOiJub25lIn0.e30.")
	f.Fuzz(func(t *testing.T, token string) {
		req := httptest.NewRequest(http.MethodPost, "/v1/messages", nil)
		req.Header.Set("Authorization", "Bearer "+token)
		principal, err := resolver.Resolve(req.Context(), req)
		if err != nil {
			return
		}
		if principal == "" {
			t.Fatal("a verified token produced an empty principal")
		}
	})
}
