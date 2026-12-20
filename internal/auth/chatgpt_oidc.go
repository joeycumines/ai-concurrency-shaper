package auth

import (
	"context"
	"crypto"
	"crypto/rsa"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	jsonv2 "encoding/json/v2"
	"errors"
	"math/big"
	"net/http"
	"net/url"
	"strings"
	"time"
)

func (s *ChatGPTSource) verifySIWCIdentity(ctx context.Context, token, clientID, nonce string) error {
	invalid := errors.New("SIWC ID token verification failed")
	parts := strings.Split(token, ".")
	if len(parts) != 3 {
		return invalid
	}
	var header struct {
		Algorithm string   `json:"alg"`
		KeyID     string   `json:"kid"`
		Critical  []string `json:"crit"`
	}
	decoded, err := base64.RawURLEncoding.DecodeString(parts[0])
	if err != nil || jsonv2.Unmarshal(decoded, &header) != nil || header.Algorithm != "RS256" || header.KeyID == "" || len(header.Critical) != 0 {
		return invalid
	}
	var claims struct {
		Issuer          string          `json:"iss"`
		Subject         string          `json:"sub"`
		Audience        json.RawMessage `json:"aud"`
		Exp             int64           `json:"exp"`
		Nonce           string          `json:"nonce"`
		AuthorizedParty string          `json:"azp"`
	}
	decoded, err = base64.RawURLEncoding.DecodeString(parts[1])
	if err != nil || jsonv2.Unmarshal(decoded, &claims) != nil || claims.Issuer != s.cfg.Issuer || claims.Subject == "" || claims.Exp <= time.Now().Unix() || (nonce != "" && claims.Nonce != nonce) {
		return invalid
	}
	var single string
	var audiences []string
	if json.Unmarshal(claims.Audience, &single) == nil {
		audiences = []string{single}
	} else if json.Unmarshal(claims.Audience, &audiences) != nil {
		return invalid
	}
	matching := false
	for _, aud := range audiences {
		if aud == clientID {
			matching = true
		}
	}
	if !matching || (len(audiences) > 1 && claims.AuthorizedParty != clientID) || (claims.AuthorizedParty != "" && claims.AuthorizedParty != clientID) {
		return invalid
	}
	var discovery struct {
		Issuer string `json:"issuer"`
		JWKS   string `json:"jwks_uri"`
	}
	if err = s.oidcGET(ctx, s.cfg.Issuer+"/.well-known/openid-configuration", &discovery); err != nil || discovery.Issuer != s.cfg.Issuer {
		return invalid
	}
	jwksURL, err := url.Parse(discovery.JWKS)
	if err != nil || jwksURL.Scheme != "https" || jwksURL.User != nil || jwksURL.Host == "" {
		return invalid
	}
	var keys struct {
		Keys []struct {
			KeyID      string   `json:"kid"`
			Algorithm  string   `json:"alg"`
			Use        string   `json:"use"`
			Type       string   `json:"kty"`
			N          string   `json:"n"`
			E          string   `json:"e"`
			Operations []string `json:"key_ops"`
		} `json:"keys"`
	}
	if s.oidcGET(ctx, jwksURL.String(), &keys) != nil {
		return invalid
	}
	sig, err := base64.RawURLEncoding.DecodeString(parts[2])
	if err != nil {
		return invalid
	}
	digest := sha256.Sum256([]byte(parts[0] + "." + parts[1]))
	var public *rsa.PublicKey
	for _, key := range keys.Keys {
		if key.KeyID != header.KeyID {
			continue
		}
		if public != nil || key.Type != "RSA" || key.Algorithm != "" && key.Algorithm != "RS256" || key.Use != "" && key.Use != "sig" {
			return invalid
		}
		if len(key.Operations) > 0 {
			verify := false
			for _, op := range key.Operations {
				if op == "verify" {
					verify = true
				}
			}
			if !verify {
				return invalid
			}
		}
		n, nerr := base64.RawURLEncoding.DecodeString(key.N)
		e, eerr := base64.RawURLEncoding.DecodeString(key.E)
		if nerr != nil || eerr != nil || len(n) < 256 || len(n) > 1024 || len(e) > 4 {
			return invalid
		}
		exponent := new(big.Int).SetBytes(e)
		if !exponent.IsInt64() || exponent.Int64() < 3 || exponent.Int64() > 2147483647 {
			return invalid
		}
		public = &rsa.PublicKey{N: new(big.Int).SetBytes(n), E: int(exponent.Int64())}
	}
	if public == nil || rsa.VerifyPKCS1v15(public, crypto.SHA256, digest[:], sig) != nil {
		return invalid
	}
	return nil
}
func (s *ChatGPTSource) oidcGET(ctx context.Context, endpoint string, dst any) error {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, endpoint, nil)
	if err != nil {
		return err
	}
	resp, err := s.cfg.HTTPClient.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if resp.StatusCode != 200 {
		return errors.New("OIDC metadata unavailable")
	}
	return decodeChatGPTJSON(resp.Body, dst)
}
