package auth

import (
	"context"
	"crypto"
	"crypto/rand"
	"crypto/rsa"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"math/big"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

func testChatGPTJWT(t *testing.T, account, user string, expiry time.Time) string {
	t.Helper()
	payload, err := json.Marshal(map[string]any{"sub": user, "exp": expiry.Unix(), "https://api.openai.com/auth": map[string]any{"chatgpt_account_id": account, "chatgpt_user_id": user, "chatgpt_plan_type": "plus"}})
	if err != nil {
		t.Fatal(err)
	}
	return "e30." + base64.RawURLEncoding.EncodeToString(payload) + ".test"
}
func testChatGPTFile(t *testing.T, access, refresh string) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), "auth.json")
	data, err := json.Marshal(map[string]any{"auth_mode": "chatgpt", "tokens": map[string]any{"access_token": access, "refresh_token": refresh, "oauth_provenance": "preserved", "scope": "codex-scope"}, "other_sessions": []string{"keep"}})
	if err != nil {
		t.Fatal(err)
	}
	if err = atomicChatGPTWrite(path, data); err != nil {
		t.Fatal(err)
	}
	return path
}

func TestChatGPTConcurrentRefreshAndDetachedCommit(t *testing.T) {
	old := testChatGPTJWT(t, "workspace", "user", time.Now().Add(-time.Hour))
	fresh := testChatGPTJWT(t, "workspace", "user", time.Now().Add(time.Hour))
	path := testChatGPTFile(t, old, "old-refresh")
	entered := make(chan struct{})
	release := make(chan struct{})
	var calls atomic.Int32
	server := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/oauth/token" {
			t.Errorf("unexpected path %s", r.URL.Path)
		}
		var fields map[string]string
		if err := json.NewDecoder(r.Body).Decode(&fields); err != nil || fields["refresh_token"] != "old-refresh" {
			t.Errorf("unexpected refresh grant")
		}
		if calls.Add(1) == 1 {
			close(entered)
		}
		<-release
		_ = json.NewEncoder(w).Encode(map[string]string{"access_token": fresh, "refresh_token": "new-refresh"})
	}))
	defer server.Close()
	src, err := NewChatGPTSource(ChatGPTConfig{Profile: ChatGPTCodex, CredentialFile: path, SharedCodex: true, Issuer: server.URL, HTTPClient: server.Client()})
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	first := make(chan error, 1)
	go func() {
		got, err := src.Snapshot(ctx)
		if err == nil && got.AccessToken != fresh {
			t.Error("wrong credential")
		}
		first <- err
	}()
	<-entered
	cancel()
	waiter, stop := context.WithCancel(t.Context())
	stop()
	waited := make(chan error, 1)
	go func() {
		_, err := src.Snapshot(waiter)
		waited <- err
	}()
	select {
	case err := <-waited:
		if err != context.Canceled {
			t.Errorf("canceled waiter returned %v", err)
		}
	case <-time.After(2 * time.Second):
		t.Error("canceled waiter blocked behind token exchange")
	}
	var wg sync.WaitGroup
	for range 6 {
		wg.Go(func() {
			got, err := src.Snapshot(context.Background())
			if err != nil || got.AccessToken != fresh {
				t.Errorf("snapshot after rotation: %v", err)
			}
		})
	}
	close(release)
	if err = <-first; err != nil {
		t.Fatal(err)
	}
	// The shared document is Codex's: a member this source did not obtain is
	// never blanked by the save.
	saved, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	var shared struct {
		Tokens map[string]any `json:"tokens"`
	}
	if err = json.Unmarshal(saved, &shared); err != nil {
		t.Fatal(err)
	}
	if shared.Tokens["scope"] != "codex-scope" {
		t.Fatalf("shared save blanked Codex-owned members: %+v", shared.Tokens)
	}
	wg.Wait()
	if calls.Load() != 1 {
		t.Fatalf("refresh requests = %d", calls.Load())
	}
	var doc map[string]any
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if err = json.Unmarshal(data, &doc); err != nil {
		t.Fatal(err)
	}
	tokens := doc["tokens"].(map[string]any)
	if tokens["refresh_token"] != "new-refresh" || tokens["oauth_provenance"] != "preserved" || doc["other_sessions"].([]any)[0] != "keep" {
		t.Fatal("rotation did not preserve credential document")
	}
}

func TestChatGPTExternalOwnerSwitchRefused(t *testing.T) {
	path := testChatGPTFile(t, testChatGPTJWT(t, "workspace", "first", time.Now().Add(time.Hour)), "r1")
	src, err := NewChatGPTSource(ChatGPTConfig{Profile: ChatGPTCodex, CredentialFile: path})
	if err != nil {
		t.Fatal(err)
	}
	if _, err = src.Snapshot(context.Background()); err != nil {
		t.Fatal(err)
	}
	data, err := json.Marshal(map[string]any{"auth_mode": "chatgpt", "tokens": map[string]string{"access_token": testChatGPTJWT(t, "workspace", "second", time.Now().Add(time.Hour)), "refresh_token": "r2"}})
	if err != nil {
		t.Fatal(err)
	}
	if err = atomicChatGPTWrite(path, data); err != nil {
		t.Fatal(err)
	}
	if _, err = src.Snapshot(context.Background()); err == nil {
		t.Fatal("different workspace seat was accepted")
	}
}

func TestChatGPTPKCELoginChecksStateAndExchangesCode(t *testing.T) {
	path := filepath.Join(t.TempDir(), "mount.json")
	token := testChatGPTJWT(t, "workspace", "seat", time.Now().Add(time.Hour))
	var challenge string
	server := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/oauth/token" {
			t.Errorf("unexpected token path")
			http.NotFound(w, r)
			return
		}
		if err := r.ParseForm(); err != nil {
			t.Error(err)
		}
		verifier := r.Form.Get("code_verifier")
		hash := sha256.Sum256([]byte(verifier))
		if base64.RawURLEncoding.EncodeToString(hash[:]) != challenge || r.Form.Get("code") != "valid" || r.Form.Get("grant_type") != "authorization_code" {
			t.Errorf("PKCE exchange omitted verifier or code")
		}
		_ = json.NewEncoder(w).Encode(map[string]string{"access_token": token, "refresh_token": "fresh"})
	}))
	defer server.Close()
	src, err := NewChatGPTSource(ChatGPTConfig{Profile: ChatGPTCodex, CredentialFile: path, Issuer: server.URL, HTTPClient: server.Client()})
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	err = src.LoginPKCE(ctx, "127.0.0.1:0", func(loginURL string) error {
		login, err := url.Parse(loginURL)
		if err != nil {
			return err
		}
		q := login.Query()
		challenge = q.Get("code_challenge")
		if challenge == "" || q.Get("code_challenge_method") != "S256" {
			t.Fatal("missing PKCE challenge")
		}
		callback := q.Get("redirect_uri")
		client := &http.Client{Timeout: time.Second}
		bad, err := client.Get(callback + "?state=wrong&code=invalid")
		if err != nil {
			return err
		}
		_ = bad.Body.Close()
		if bad.StatusCode != 400 {
			t.Errorf("wrong state accepted: %d", bad.StatusCode)
		}
		good, err := client.Get(callback + "?state=" + url.QueryEscape(q.Get("state")) + "&code=valid")
		if err != nil {
			return err
		}
		_ = good.Body.Close()
		if good.StatusCode != 200 {
			t.Errorf("valid callback rejected: %d", good.StatusCode)
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	credential, err := src.Snapshot(ctx)
	if err != nil || credential.AccessToken != token || credential.UserID != "seat" {
		t.Fatalf("saved credential invalid: %v", err)
	}
}

func TestChatGPTSIWCRegistersIssuedClientAndVerifiesIDToken(t *testing.T) {
	path := filepath.Join(t.TempDir(), "siwc.json")
	hostPath := filepath.Join(t.TempDir(), "host-id")
	key, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		t.Fatal(err)
	}
	var issuer, nonce string
	var exchanges atomic.Int32
	jwt := func(claims map[string]any) string {
		t.Helper()
		header := base64.RawURLEncoding.EncodeToString([]byte(`{"alg":"RS256","kid":"mock"}`))
		payload, err := json.Marshal(claims)
		if err != nil {
			t.Fatal(err)
		}
		unsigned := header + "." + base64.RawURLEncoding.EncodeToString(payload)
		digest := sha256.Sum256([]byte(unsigned))
		sig, err := rsa.SignPKCS1v15(rand.Reader, key, crypto.SHA256, digest[:])
		if err != nil {
			t.Fatal(err)
		}
		return unsigned + "." + base64.RawURLEncoding.EncodeToString(sig)
	}
	server := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/.well-known/openid-configuration":
			_ = json.NewEncoder(w).Encode(map[string]string{"issuer": issuer, "jwks_uri": issuer + "/jwks"})
		case "/jwks":
			_ = json.NewEncoder(w).Encode(map[string]any{"keys": []map[string]string{{"kty": "RSA", "kid": "mock", "alg": "RS256", "use": "sig", "n": base64.RawURLEncoding.EncodeToString(key.N.Bytes()), "e": base64.RawURLEncoding.EncodeToString(big.NewInt(int64(key.E)).Bytes())}}})
		case "/api/accounts/oauth/token":
			if err := r.ParseForm(); err != nil {
				t.Error(err)
			}
			if r.Form.Get("client_id") != "oaiapp_mock" || r.Form.Get("resource") != "https://api.openai.com/v1" {
				t.Errorf("missing issued client and resource")
			}
			count := exchanges.Add(1)
			if count == 2 && (r.Form.Get("grant_type") != "refresh_token" || r.Form.Get("refresh_token") != "rt1") {
				t.Errorf("incorrect refresh grant")
			}
			id := jwt(map[string]any{"iss": issuer, "aud": "oaiapp_mock", "sub": "user", "nonce": nonce, "exp": time.Now().Add(time.Hour).Unix()})
			access := jwt(map[string]any{"iss": issuer, "aud": "https://api.openai.com/v1", "sub": "different-opaque-access-sub", "client_id": "oaiapp_mock", "jti": count, "exp": time.Now().Add(time.Hour).Unix()})
			_ = json.NewEncoder(w).Encode(map[string]any{"id_token": id, "access_token": access, "refresh_token": fmt.Sprintf("rt%d", count), "scope": "offline_access resource.invoke chatgpt.tokens.use.direct", "expires_in": 3600})
		default:
			http.NotFound(w, r)
		}
	}))
	defer server.Close()
	issuer = server.URL
	source, err := NewChatGPTSource(ChatGPTConfig{Profile: ChatGPTSIWC, CredentialFile: path, HostIDFile: hostPath, Issuer: issuer, HTTPClient: server.Client()})
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	err = source.LoginPKCE(ctx, "127.0.0.1:0", func(raw string) error {
		login, err := url.Parse(raw)
		if err != nil {
			return err
		}
		q := login.Query()
		if login.Path != "/api/accounts/authorize" || q.Get("client_id") != "dynamic_agent_client" || !strings.HasPrefix(q.Get("ext_agent_host_id"), "urn:uuid:") || q.Get("resource") != "https://api.openai.com/v1" {
			t.Error("incorrect SIWC registration")
		}
		nonce = q.Get("nonce")
		if nonce == "" {
			t.Error("missing nonce")
		}
		resp, err := http.Get(q.Get("redirect_uri") + "?state=" + url.QueryEscape(q.Get("state")) + "&code=mock&client_id=oaiapp_mock")
		if err != nil {
			return err
		}
		return resp.Body.Close()
	})
	if err != nil {
		t.Fatal(err)
	}
	first, err := source.Snapshot(ctx)
	if err != nil || first.AccountID != "oaiapp_mock" || first.UserID != "user" {
		t.Fatalf("wrong registered owner: %v", err)
	}
	fresh, err := source.Refresh(ctx, first)
	if err != nil || fresh.AccessToken == first.AccessToken || fresh.AccountID != first.AccountID || fresh.UserID != first.UserID {
		t.Fatalf("incorrect refreshed credential: %v", err)
	}
	if exchanges.Load() != 2 {
		t.Fatalf("expected one login and one refresh, got %d", exchanges.Load())
	}
	stop := fmt.Errorf("stop before reauthorization")
	err = source.LoginPKCE(ctx, "127.0.0.1:0", func(raw string) error {
		login, err := url.Parse(raw)
		if err != nil {
			return err
		}
		q := login.Query()
		if q.Get("client_id") != "oaiapp_mock" || q.Has("id_token_hint") || q.Has("agent_name_hint") {
			t.Error("returning login must reuse the registration without printing identity tokens")
		}
		return stop
	})
	if err != stop {
		t.Fatalf("returning login: %v", err)
	}

}

func TestChatGPTDeviceLoginPollsPendingAndCommitsGrant(t *testing.T) {
	path := filepath.Join(t.TempDir(), "headless.json")
	token := testChatGPTJWT(t, "account", "seat", time.Now().Add(time.Hour))
	var polls atomic.Int32
	server := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/api/accounts/deviceauth/usercode":
			var request map[string]string
			if err := json.NewDecoder(r.Body).Decode(&request); err != nil || request["client_id"] != "app_EMoamEEZ73f0CkXaXp7hrann" {
				t.Error("unexpected device init")
			}
			_ = json.NewEncoder(w).Encode(map[string]string{"device_auth_id": "pending-device", "user_code": "USER-CODE", "interval": "1"})
		case "/api/accounts/deviceauth/token":
			var request map[string]string
			if err := json.NewDecoder(r.Body).Decode(&request); err != nil || request["device_auth_id"] != "pending-device" || request["user_code"] != "USER-CODE" {
				t.Error("device poll omitted pending grant")
			}
			if polls.Add(1) == 1 {
				w.WriteHeader(403)
				return
			}
			_ = json.NewEncoder(w).Encode(map[string]string{"authorization_code": "device-grant", "code_verifier": "device-verifier"})
		case "/oauth/token":
			if err := r.ParseForm(); err != nil || r.Form.Get("code") != "device-grant" || r.Form.Get("code_verifier") != "device-verifier" || !strings.HasSuffix(r.Form.Get("redirect_uri"), "/deviceauth/callback") {
				t.Error("device exchange omitted grant")
			}
			_ = json.NewEncoder(w).Encode(map[string]string{"access_token": token, "refresh_token": "device-refresh"})
		default:
			http.NotFound(w, r)
		}
	}))
	defer server.Close()
	source, err := NewChatGPTSource(ChatGPTConfig{Profile: ChatGPTCodex, CredentialFile: path, Issuer: server.URL, HTTPClient: server.Client()})
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	if err = source.LoginDevice(ctx, func(uri, code string) error {
		if uri != server.URL+"/codex/device" || code != "USER-CODE" {
			t.Fatal("wrong operator instructions")
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	got, err := source.Snapshot(ctx)
	if err != nil || got.AccessToken != token || polls.Load() != 2 {
		t.Fatalf("headless grant not installed: %v", err)
	}
}

// TestChatGPTStaleSaveRefusesAnExternalWriter proves the shared document is
// never clobbered: when its other owner rotates the grant while a refresh is in
// flight, the save re-reads, sees the change and refuses, leaving the external
// grant intact.
func TestChatGPTStaleSaveRefusesAnExternalWriter(t *testing.T) {
	old := testChatGPTJWT(t, "workspace", "user", time.Now().Add(-time.Hour))
	fresh := testChatGPTJWT(t, "workspace", "user", time.Now().Add(time.Hour))
	path := testChatGPTFile(t, old, "old-refresh")
	entered := make(chan struct{}, 1)
	release := make(chan struct{})
	server := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/oauth/token" {
			t.Errorf("unexpected path %s", r.URL.Path)
		}
		entered <- struct{}{}
		<-release
		_ = json.NewEncoder(w).Encode(map[string]string{"access_token": fresh, "refresh_token": "new-refresh"})
	}))
	defer server.Close()
	src, err := NewChatGPTSource(ChatGPTConfig{Profile: ChatGPTCodex, CredentialFile: path, SharedCodex: true, Issuer: server.URL, HTTPClient: server.Client()})
	if err != nil {
		t.Fatal(err)
	}
	done := make(chan error, 1)
	go func() {
		_, err := src.Snapshot(context.Background())
		done <- err
	}()
	<-entered
	// The other owner rotates its own grant while the refresh is in flight.
	external := testChatGPTJWT(t, "workspace", "user", time.Now().Add(2*time.Hour))
	data, err := json.Marshal(map[string]any{
		"auth_mode": "chatgpt",
		"tokens":    map[string]any{"access_token": external, "refresh_token": "external-refresh"},
	})
	if err != nil {
		t.Fatal(err)
	}
	if err = atomicChatGPTWrite(path, data); err != nil {
		t.Fatal(err)
	}
	close(release)
	if err = <-done; err == nil || !strings.Contains(err.Error(), "grant changed before save") {
		t.Fatalf("Snapshot = %v, want the grant-changed refusal", err)
	}
	saved, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(saved), "external-refresh") || strings.Contains(string(saved), "new-refresh") {
		t.Fatalf("the external grant was overwritten: %s", saved)
	}
}

// TestChatGPTFailedCommitResumesIssuedGrant proves a rotated grant survives a
// failed save: the replaced refresh token is single use, so the retry commits
// the grant already issued instead of presenting the spent token again.
func TestChatGPTFailedCommitResumesIssuedGrant(t *testing.T) {
	fresh := testChatGPTJWT(t, "workspace", "user", time.Now().Add(time.Hour))
	path := testChatGPTFile(t, testChatGPTJWT(t, "workspace", "user", time.Now().Add(-time.Hour)), "old-refresh")
	original, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	var exchanges atomic.Int32
	server := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		exchanges.Add(1)
		// The commit re-reads the document and refuses an unreadable one.
		if err := atomicChatGPTWrite(path, []byte("{")); err != nil {
			t.Error(err)
		}
		_ = json.NewEncoder(w).Encode(map[string]string{"access_token": fresh, "refresh_token": "new-refresh"})
	}))
	defer server.Close()
	src, err := NewChatGPTSource(ChatGPTConfig{Profile: ChatGPTCodex, CredentialFile: path, Issuer: server.URL, HTTPClient: server.Client()})
	if err != nil {
		t.Fatal(err)
	}
	if _, err = src.Snapshot(t.Context()); err == nil {
		t.Fatal("the failed commit was reported as success")
	}
	if err = atomicChatGPTWrite(path, original); err != nil {
		t.Fatal(err)
	}
	if _, err = src.Snapshot(t.Context()); err == nil {
		t.Fatal("a failed commit must back off before it is retried")
	}
	src.refreshAfter = time.Time{} // The backoff has elapsed.
	got, err := src.Snapshot(t.Context())
	if err != nil || got.AccessToken != fresh {
		t.Fatalf("resumed commit = %v, want the issued grant", err)
	}
	if n := exchanges.Load(); n != 1 {
		t.Fatalf("the spent refresh token was presented %d times, want 1", n)
	}
	saved, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(saved), "new-refresh") {
		t.Fatal("the issued refresh token was not persisted")
	}
}

// TestChatGPTRefreshFailureKeepsUnexpiredToken proves an early refresh that
// fails leaves the still valid token in service, while an upstream rejection of
// that token never falls back to it.
func TestChatGPTRefreshFailureKeepsUnexpiredToken(t *testing.T) {
	current := testChatGPTJWT(t, "workspace", "user", time.Now().Add(2*time.Minute))
	path := testChatGPTFile(t, current, "refresh")
	server := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusServiceUnavailable)
	}))
	defer server.Close()
	src, err := NewChatGPTSource(ChatGPTConfig{Profile: ChatGPTCodex, CredentialFile: path, Issuer: server.URL, HTTPClient: server.Client()})
	if err != nil {
		t.Fatal(err)
	}
	var got ChatGPTCredential
	for range 2 { // The second call takes the backoff branch.
		if got, err = src.Snapshot(t.Context()); err != nil || got.AccessToken != current {
			t.Fatalf("Snapshot = %v, want the unexpired token", err)
		}
	}
	if _, err = src.Refresh(t.Context(), got); err == nil {
		t.Fatal("a rejected token was returned as its own replacement")
	}
}

// TestChatGPTRefreshWithoutReplacementTokenKeepsPresentedOne proves a refresh
// response that omits refresh_token keeps the one that was presented.
func TestChatGPTRefreshWithoutReplacementTokenKeepsPresentedOne(t *testing.T) {
	fresh := testChatGPTJWT(t, "workspace", "user", time.Now().Add(time.Hour))
	path := testChatGPTFile(t, testChatGPTJWT(t, "workspace", "user", time.Now().Add(-time.Hour)), "kept-refresh")
	server := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_ = json.NewEncoder(w).Encode(map[string]string{"access_token": fresh})
	}))
	defer server.Close()
	src, err := NewChatGPTSource(ChatGPTConfig{Profile: ChatGPTCodex, CredentialFile: path, Issuer: server.URL, HTTPClient: server.Client()})
	if err != nil {
		t.Fatal(err)
	}
	if got, err := src.Snapshot(t.Context()); err != nil || got.AccessToken != fresh {
		t.Fatalf("Snapshot = %v, want the refreshed token", err)
	}
	saved, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(saved), "kept-refresh") {
		t.Fatal("the presented refresh token was dropped")
	}
}
