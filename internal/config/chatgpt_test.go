package config

import (
	"path/filepath"
	"strings"
	"testing"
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
