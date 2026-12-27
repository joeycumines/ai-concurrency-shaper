package config

import (
	"encoding/base64"
	"encoding/json"
	"encoding/pem"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/joeycumines/ai-concurrency-shaper/internal/auth"
)

func TestChatGPTOptionsRequireValidProfile(t *testing.T) {
	for _, tc := range []struct {
		name string
		args []string
		want string
	}{
		{"option without profile", []string{"-chatgpt-transport", "sse"}, "-chatgpt-profile"},
		{"unknown profile", []string{"-chatgpt-profile", "other"}, "-chatgpt-profile"},
		{"profile with auth source", []string{"-chatgpt-profile", "codex", "-auth-source", "env:TOKEN"}, "-auth-"},
		{"siwc websocket", []string{"-chatgpt-profile", "siwc", "-chatgpt-transport", "websocket"}, "Codex"},
		{"callback without pkce", []string{"-chatgpt-profile", "codex", "-chatgpt-callback", "127.0.0.1:0"}, "pkce"},
		{"host id outside siwc", []string{"-chatgpt-profile", "codex", "-chatgpt-host-id-file", "/tmp/host"}, "siwc"},
		{"unknown transport", []string{"-chatgpt-profile", "codex", "-chatgpt-transport", "quic"}, "-chatgpt-transport"},
		{"plaintext upstream", []string{"-upstream", "http://api.example.com", "-chatgpt-profile", "codex", "-chatgpt-credentials", "/tmp/credentials.json"}, "HTTPS"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			args := append([]string{"-upstream", "https://api.example.com"}, tc.args...)
			cfg, err := Parse(args)
			if err != nil {
				t.Fatal(err)
			}
			defer cfg.Close()
			if err := cfg.ResolveAndValidate(); err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("ResolveAndValidate=%v, want a refusal naming %s", err, tc.want)
			}
		})
	}
}

func TestChatGPTGatewayModeConfiguration(t *testing.T) {
	for _, tc := range []struct {
		name string
		args []string
		want string
	}{
		{"without profile", []string{"-chatgpt-gateway-inference-header", "X-Inference-Authorization"}, "-chatgpt-profile"},
		{"with stored credential", []string{"-chatgpt-profile", "codex", "-chatgpt-gateway-inference-header", "X-Inference-Authorization", "-chatgpt-credentials", "/tmp/auth.json"}, "cannot be combined"},
		{"with shared codex", []string{"-chatgpt-profile", "codex", "-chatgpt-gateway-inference-header", "X-Inference-Authorization", "-chatgpt-shared-codex"}, "cannot be combined"},
		{"with siwc", []string{"-chatgpt-profile", "siwc", "-chatgpt-gateway-inference-header", "X-Inference-Authorization", "-chatgpt-host-id-file", "/tmp/host"}, "Codex profile"},
		{"with login", []string{"-chatgpt-profile", "codex", "-chatgpt-gateway-inference-header", "X-Inference-Authorization", "-chatgpt-login", "device"}, "cannot be combined with -chatgpt-login"},
		{"invalid header", []string{"-chatgpt-profile", "codex", "-chatgpt-gateway-inference-header", "Bad Header"}, "header name"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			args := append([]string{"-upstream", "https://api.example.com"}, tc.args...)
			cfg, err := Parse(args)
			if err != nil {
				t.Fatal(err)
			}
			defer cfg.Close()
			if err := cfg.ResolveAndValidate(); err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("ResolveAndValidate=%v, want a refusal naming %s", err, tc.want)
			}
		})
	}

	// Gateway mode needs no stored credential at all.
	cfg, err := Parse([]string{"-upstream", "https://api.example.com", "-chatgpt-profile", "codex", "-chatgpt-gateway-inference-header", "X-Inference-Authorization"})
	if err != nil {
		t.Fatal(err)
	}
	defer cfg.Close()
	if err := cfg.ResolveAndValidate(); err != nil {
		t.Fatalf("gateway-only mount refused: %v", err)
	}
}

func TestChatGPTResponsesLiteWiring(t *testing.T) {
	// Gateway mode keeps this test free of credential files.
	base := []string{"-upstream", "https://api.example.com", "-chatgpt-profile", "codex", "-chatgpt-gateway-inference-header", "X-Inference-Authorization"}

	cfg, err := Parse(append(append([]string{}, base...), "-chatgpt-responses-lite"))
	if err != nil {
		t.Fatal(err)
	}
	defer cfg.Close()
	if err := cfg.ResolveAndValidate(); err == nil || !strings.Contains(err.Error(), "-chatgpt-responses-lite requires a Responses upstream mapping") {
		t.Fatalf("ResolveAndValidate=%v, want a mapping requirement", err)
	}

	cfg, err = Parse(append(append([]string{}, base...), "-chatgpt-responses-lite", "-transcode-messages-responses"))
	if err != nil {
		t.Fatal(err)
	}
	defer cfg.Close()
	if err := cfg.ResolveAndValidate(); err != nil {
		t.Fatal(err)
	}
	if len(cfg.Providers) != 1 || len(cfg.Providers[0].transcodeMappings) == 0 || !cfg.Providers[0].transcodeMappings[0].Mapping.SubscriptionLite {
		t.Fatalf("the Lite shape was not wired into the mapping")
	}
}

func TestChatGPTCatalogDrivesResponsesLite(t *testing.T) {
	server := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/codex/models" || r.URL.Query().Get("client_version") != "0.177.0" {
			t.Errorf("unexpected catalog request %s", r.URL)
		}
		if !strings.HasPrefix(r.Header.Get("Authorization"), "Bearer ") || r.Header.Get("ChatGPT-Account-Id") != "acct" {
			t.Errorf("catalog request lacks the mount credential: %v", r.Header)
		}
		_, _ = w.Write([]byte(`{"models":[{"slug":"opaque-lite","use_responses_lite":true},{"slug":"opaque-classic","use_responses_lite":false}]}`))
	}))
	defer server.Close()
	dir := t.TempDir()
	caPath := filepath.Join(dir, "ca.pem")
	if err := os.WriteFile(caPath, pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: server.Certificate().Raw}), 0o600); err != nil {
		t.Fatal(err)
	}
	credentialPath := filepath.Join(dir, "auth.json")
	claims := base64.RawURLEncoding.EncodeToString([]byte(`{"sub":"user-1","https://api.openai.com/auth":{"chatgpt_account_id":"acct","chatgpt_user_id":"user-1"}}`))
	credential := `{"auth_mode":"chatgpt","tokens":{"access_token":"e30.` + claims + `.test","refresh_token":"rt"}}`
	if err := os.WriteFile(credentialPath, []byte(credential), 0o600); err != nil {
		t.Fatal(err)
	}
	cfg, err := Parse([]string{
		"-upstream", server.URL + "/codex",
		"-upstream-ca", "file:" + caPath,
		"-chatgpt-profile", "codex",
		"-chatgpt-credentials", credentialPath,
		"-chatgpt-catalog-client-version", "0.177.0",
		"-transcode-messages-responses",
	})
	if err != nil {
		t.Fatal(err)
	}
	defer cfg.Close()
	if err := cfg.ResolveAndValidate(); err != nil {
		t.Fatal(err)
	}
	mapping := cfg.Providers[0].transcodeMappings[0].Mapping
	if !mapping.SubscriptionLiteFor("opaque-lite") {
		t.Error("a catalog Lite model did not select the Lite shape")
	}
	if mapping.SubscriptionLiteFor("opaque-classic") {
		t.Error("a catalog Classic model selected the Lite shape")
	}
}

// A rejected route configuration must be reported before the subscription
// credential is read: loading it can refresh and persist tokens.
func TestChatGPTRouteValidationPrecedesCredentialRead(t *testing.T) {
	missing := filepath.Join(t.TempDir(), "missing.json")
	cfg, err := Parse([]string{"-upstream", "https://api.example.com", "-chatgpt-profile", "codex",
		"-chatgpt-credentials", missing, "-transcode-messages-chat"})
	if err != nil {
		t.Fatal(err)
	}
	defer cfg.Close()
	if err := cfg.ResolveAndValidate(); err == nil || !strings.Contains(err.Error(), "Responses upstream mapping") {
		t.Fatalf("ResolveAndValidate=%v, want the route refusal first", err)
	}

	cfg, err = Parse([]string{"-upstream", "https://api.example.com", "-chatgpt-profile", "codex",
		"-chatgpt-credentials", missing})
	if err != nil {
		t.Fatal(err)
	}
	defer cfg.Close()
	if err := cfg.ResolveAndValidate(); err == nil || !strings.Contains(err.Error(), "credentials") {
		t.Fatalf("ResolveAndValidate=%v, want the credential error once routing is valid", err)
	}
}

// TestChatGPTGatewayFedRAMPProfileEnforcesCallerIdentity proves a gateway
// mount configured as codex-fedramp rejects a non-FedRAMP caller token and
// accepts a FedRAMP one, while a plain codex mount does the opposite.
func TestChatGPTGatewayFedRAMPProfileEnforcesCallerIdentity(t *testing.T) {
	token := func(fedramp bool) string {
		payload, err := json.Marshal(map[string]any{
			"sub": "user",
			"exp": 4102444800,
			"https://api.openai.com/auth": map[string]any{
				"chatgpt_account_id":         "acct",
				"chatgpt_user_id":            "user",
				"chatgpt_account_is_fedramp": fedramp,
			},
		})
		if err != nil {
			t.Fatal(err)
		}
		return "e30." + base64.RawURLEncoding.EncodeToString(payload) + ".test"
	}
	for _, tc := range []struct {
		profile     string
		acceptToken bool
		rejectToken bool
	}{
		{"codex-fedramp", true, false},
		{"codex", false, true},
	} {
		t.Run(tc.profile, func(t *testing.T) {
			cfg, err := Parse([]string{
				"-upstream", "https://gov.chatgpt.com",
				"-chatgpt-profile", tc.profile,
				"-chatgpt-gateway-inference-header", "X-Inference-Authorization",
			})
			if err != nil {
				t.Fatal(err)
			}
			defer cfg.Close()
			if err := cfg.ResolveAndValidate(); err != nil {
				t.Fatalf("ResolveAndValidate: %v", err)
			}
			source, ok := cfg.Providers[0].authPolicy.Secret.(*auth.ChatGPTSource)
			if !ok {
				t.Fatal("gateway provider has no ChatGPT source")
			}
			check := func(fedramp bool) error {
				req := httptest.NewRequest(http.MethodPost, "/v1/responses", nil)
				req.Header.Set("X-Inference-Authorization", "Bearer "+token(fedramp))
				_, _, err := source.GatewayInbound(req)
				return err
			}
			if err := check(tc.acceptToken); err != nil {
				t.Fatalf("matching FedRAMP identity refused: %v", err)
			}
			if err := check(tc.rejectToken); err == nil || !strings.Contains(err.Error(), "FedRAMP identity") {
				t.Fatalf("mismatched FedRAMP identity error = %v, want the refusal", err)
			}
		})
	}
}

// chatGPTCatalogArgs writes a credential and the CA of server, and returns the
// flags of a mount that fetches its catalog from it.
func chatGPTCatalogArgs(t *testing.T, server *httptest.Server, profile string, fedRAMP bool) []string {
	t.Helper()
	dir := t.TempDir()
	caPath := filepath.Join(dir, "ca.pem")
	if err := os.WriteFile(caPath, pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: server.Certificate().Raw}), 0o600); err != nil {
		t.Fatal(err)
	}
	claims, err := json.Marshal(map[string]any{"sub": "user-1", "https://api.openai.com/auth": map[string]any{
		"chatgpt_account_id": "acct", "chatgpt_user_id": "user-1", "chatgpt_account_is_fedramp": fedRAMP,
	}})
	if err != nil {
		t.Fatal(err)
	}
	credentialPath := filepath.Join(dir, "auth.json")
	document, err := json.Marshal(map[string]any{"auth_mode": "chatgpt", "tokens": map[string]string{
		"access_token": "e30." + base64.RawURLEncoding.EncodeToString(claims) + ".test", "refresh_token": "rt",
	}})
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(credentialPath, document, 0o600); err != nil {
		t.Fatal(err)
	}
	return []string{
		"-upstream", server.URL + "/codex", "-upstream-ca", "file:" + caPath,
		"-chatgpt-profile", profile, "-chatgpt-credentials", credentialPath,
		"-chatgpt-catalog-client-version", "0.177.0", "-transcode-messages-responses",
	}
}

// TestChatGPTCatalogKeepsCredentialOnConfiguredUpstream proves the catalog
// fetch never follows a redirect with the subscription credential, and names
// the FedRAMP boundary like every inference request does.
func TestChatGPTCatalogKeepsCredentialOnConfiguredUpstream(t *testing.T) {
	var redirected atomic.Bool
	target := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) { redirected.Store(true) }))
	defer target.Close()
	server := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("X-OpenAI-Fedramp") != "true" {
			t.Error("the catalog request does not name the FedRAMP boundary")
		}
		http.Redirect(w, r, target.URL, http.StatusFound)
	}))
	defer server.Close()
	cfg, err := Parse(chatGPTCatalogArgs(t, server, "codex-fedramp", true))
	if err != nil {
		t.Fatal(err)
	}
	defer cfg.Close()
	if err := cfg.ResolveAndValidate(); err == nil || !strings.Contains(err.Error(), "302") {
		t.Fatalf("ResolveAndValidate = %v, want the redirect refused", err)
	}
	if redirected.Load() {
		t.Fatal("the subscription credential followed a redirect")
	}
}

// TestChatGPTCatalogUsesConfiguredTunnel proves the catalog fetch leaves
// through the provider's RC tunnel, never directly.
func TestChatGPTCatalogUsesConfiguredTunnel(t *testing.T) {
	var direct atomic.Bool
	server := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		direct.Store(true)
		_, _ = w.Write([]byte(`{"models":[]}`))
	}))
	defer server.Close()
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	unreachable := listener.Addr().String()
	_ = listener.Close()
	cfg, err := Parse(append(chatGPTCatalogArgs(t, server, "codex", false), "-rc-server", unreachable))
	if err != nil {
		t.Fatal(err)
	}
	defer cfg.Close()
	if err := cfg.ResolveAndValidate(); err == nil || !strings.Contains(err.Error(), "model catalog") {
		t.Errorf("ResolveAndValidate = %v, want the unreachable tunnel to fail the catalog fetch", err)
	}
	if direct.Load() {
		t.Error("the catalog request bypassed the configured tunnel")
	}
}

// TestChatGPTCredentialUntouchedByRejectedConfiguration proves a later
// provider's configuration error is reported before an earlier provider's
// credential is used.
func TestChatGPTCredentialUntouchedByRejectedConfiguration(t *testing.T) {
	var fetched atomic.Bool
	server := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		fetched.Store(true)
		_, _ = w.Write([]byte(`{"models":[]}`))
	}))
	defer server.Close()
	args := append([]string{"--provider", "-name", "first", "-prefix", "/first"}, chatGPTCatalogArgs(t, server, "codex", false)...)
	args = append(args, "--provider", "-name", "second", "-prefix", "/second", "-upstream", "https://b.example", "-upstream-ca", "file:"+filepath.Join(t.TempDir(), "missing.pem"))
	cfg, err := Parse(args)
	if err != nil {
		t.Fatal(err)
	}
	defer cfg.Close()
	if err := cfg.ResolveAndValidate(); err == nil || !strings.Contains(err.Error(), "missing.pem") {
		t.Fatalf("ResolveAndValidate = %v, want the second provider's CA refused", err)
	}
	if fetched.Load() {
		t.Fatal("a rejected configuration used the subscription credential")
	}
}
