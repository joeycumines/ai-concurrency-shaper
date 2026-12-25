package main

import (
	"crypto/rand"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"io"
	"net/http"
	"net/url"
	"strings"
	"time"
)

// oauthGrant is the identity one issued subscription token family carries.
type oauthGrant struct {
	Account string
	User    string
	Plan    string
	FedRAMP bool
	Expires time.Time
}

// oauthState is the token registry of one OAuth profile. Refresh tokens are
// single use: a rotated token is remembered so a replay is refused exactly as
// the vendor refuses it.
type oauthState struct {
	access  map[string]oauthGrant
	refresh map[string]oauthGrant
	rotated map[string]bool
}

func newOAuthState() oauthState {
	return oauthState{
		access:  make(map[string]oauthGrant),
		refresh: make(map[string]oauthGrant),
		rotated: make(map[string]bool),
	}
}

// mintOAuthToken returns a fresh opaque token.
func mintOAuthToken(prefix string) string {
	raw := make([]byte, 18)
	_, _ = rand.Read(raw)
	return prefix + hex.EncodeToString(raw)
}

// oauthJWT mints an unsigned three-segment token carrying the claims the proxy
// reads for account, user, plan and FedRAMP identity. The signature segment is
// opaque: the proxy never verifies it offline.
func oauthJWT(grant oauthGrant, now time.Time) string {
	header := base64.RawURLEncoding.EncodeToString([]byte(`{"alg":"RS256","typ":"JWT"}`))
	claims, _ := json.Marshal(map[string]any{
		"sub": grant.User,
		"exp": now.Add(time.Hour).Unix(),
		"iat": now.Unix(),
		"https://api.openai.com/auth": map[string]any{
			"chatgpt_account_id":         grant.Account,
			"chatgpt_user_id":            grant.User,
			"chatgpt_plan_type":          grant.Plan,
			"chatgpt_account_is_fedramp": grant.FedRAMP,
		},
	})
	signature := base64.RawURLEncoding.EncodeToString([]byte("mockupstream-signature"))
	return header + "." + base64.RawURLEncoding.EncodeToString(claims) + "." + signature
}

// seedOAuth registers one usable token family. It is the control API entry.
func (p *profileState) seedOAuth(grant oauthGrant, access, refresh string) {
	p.mu.Lock()
	defer p.mu.Unlock()
	now := time.Now()
	if grant.Expires.IsZero() {
		grant.Expires = now.Add(time.Hour)
	}
	p.oauth.access[access] = grant
	if refresh != "" {
		p.oauth.refresh[refresh] = grant
	}
}

// rotateOAuth consumes one refresh token and issues its replacement. It
// returns the HTTP status and the vendor error code on refusal.
func (p *profileState) rotateOAuth(refresh string) (grant oauthGrant, next string, status int, code string) {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.oauth.rotated[refresh] {
		return oauthGrant{}, "", http.StatusBadRequest, "refresh_token_reused"
	}
	grant, ok := p.oauth.refresh[refresh]
	if !ok {
		return oauthGrant{}, "", http.StatusBadRequest, "refresh_token_invalidated"
	}
	delete(p.oauth.refresh, refresh)
	p.oauth.rotated[refresh] = true
	next = mintOAuthToken("rt_")
	grant.Expires = time.Now().Add(time.Hour)
	p.oauth.refresh[next] = grant
	return grant, next, http.StatusOK, ""
}

// registerOAuthAccess records one issued access token.
func (p *profileState) registerOAuthAccess(grant oauthGrant, access string) {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.oauth.access[access] = grant
}

// oauthAccess reports whether the access token is one this profile issued and
// still valid.
func (p *profileState) oauthAccess(token string) (oauthGrant, bool) {
	p.mu.Lock()
	defer p.mu.Unlock()
	grant, ok := p.oauth.access[token]
	if !ok || !grant.Expires.After(time.Now()) {
		return oauthGrant{}, false
	}
	return grant, true
}

// subscriptionGrant resolves an inference bearer against the OAuth profile's
// issued tokens, so the Codex backend accepts only credentials the token
// endpoint actually minted.
func (s *simulator) subscriptionGrant(token string) (oauthGrant, bool) {
	profile := s.profile("codex-oauth")
	if profile == nil {
		return oauthGrant{}, false
	}
	return profile.oauthAccess(token)
}

// oauthRequest is one parsed token-endpoint request: form or JSON.
func (ex *exchange) oauthRequest() (url.Values, error) {
	fields := url.Values{}
	contentType := ex.header("Content-Type")
	if strings.HasPrefix(contentType, "application/json") {
		var members map[string]json.RawMessage
		if err := json.Unmarshal(ex.body, &members); err != nil {
			return nil, err
		}
		for name, raw := range members {
			var value string
			if err := json.Unmarshal(raw, &value); err != nil {
				return nil, err
			}
			fields.Set(name, value)
		}
		return fields, nil
	}
	values, err := url.ParseQuery(string(ex.body))
	if err != nil {
		return nil, err
	}
	return values, nil
}

// handleOAuth serves the subscription token endpoint.
func handleOAuth(ex *exchange) {
	switch ex.path {
	case "/oauth/token", "/api/accounts/oauth/token":
	default:
		ex.reject(http.StatusNotFound, "unknown oauth path", map[string]string{"error": "not found"})
		return
	}
	fields, err := ex.oauthRequest()
	if err != nil {
		ex.reject(http.StatusBadRequest, "malformed token request", map[string]string{"error": "invalid_request"})
		return
	}
	if fields.Get("client_id") == "" {
		ex.reject(http.StatusBadRequest, "missing client_id", map[string]string{"error": "invalid_client"})
		return
	}
	if fields.Get("grant_type") != "refresh_token" {
		ex.reject(http.StatusBadRequest, "unsupported grant", map[string]string{"error": "unsupported_grant_type"})
		return
	}
	grant, next, status, code := ex.profile.rotateOAuth(fields.Get("refresh_token"))
	if status != http.StatusOK {
		ex.reject(status, code, map[string]any{"error": map[string]string{"code": code}})
		return
	}
	ex.accept()
	now := time.Now()
	access := oauthJWT(grant, now)
	ex.profile.registerOAuthAccess(grant, access)
	ex.writeJSON(http.StatusOK, map[string]any{
		"access_token":  access,
		"refresh_token": next,
		"id_token":      oauthJWT(grant, now),
		"account_id":    grant.Account,
		"token_type":    "Bearer",
		"expires_in":    int(time.Until(grant.Expires).Seconds()),
	})
}

// handleOAuthControl serves the OAuth profile's control endpoints.
func handleOAuthControl(profile *profileState, w http.ResponseWriter, r *http.Request) bool {
	if r.URL.Path != "/control/oauth" {
		return false
	}
	if r.Method != http.MethodPost {
		writePlainJSON(w, http.StatusMethodNotAllowed, map[string]string{"error": "method not allowed"})
		return true
	}
	var payload struct {
		Access  string `json:"access"`
		Refresh string `json:"refresh"`
		Account string `json:"account"`
		User    string `json:"user"`
		Plan    string `json:"plan"`
		FedRAMP bool   `json:"fedramp"`
		Expires string `json:"expires"` // RFC3339, optional
	}
	body, _ := io.ReadAll(io.LimitReader(r.Body, 1<<20))
	if err := json.Unmarshal(body, &payload); err != nil || payload.Access == "" {
		writePlainJSON(w, http.StatusBadRequest, map[string]string{"error": "access token required"})
		return true
	}
	grant := oauthGrant{Account: payload.Account, User: payload.User, Plan: payload.Plan, FedRAMP: payload.FedRAMP}
	if payload.Expires != "" {
		if parsed, err := time.Parse(time.RFC3339, payload.Expires); err == nil {
			grant.Expires = parsed
		}
	}
	profile.seedOAuth(grant, payload.Access, payload.Refresh)
	writePlainJSON(w, http.StatusOK, map[string]bool{"ok": true})
	return true
}
