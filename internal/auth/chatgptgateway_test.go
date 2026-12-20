package auth

import (
	"context"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

func gatewaySource(t *testing.T, account, user string) *ChatGPTSource {
	t.Helper()
	source, err := NewChatGPTSource(ChatGPTConfig{
		Profile:                ChatGPTCodex,
		GatewayInferenceHeader: "X-Inference-Authorization",
		AccountID:              account,
		UserID:                 user,
	})
	if err != nil {
		t.Fatal(err)
	}
	return source
}

func TestChatGPTGatewayCredentialPromotion(t *testing.T) {
	token := testChatGPTJWT(t, "acct", "user", time.Now().Add(time.Hour))
	source := gatewaySource(t, "acct", "user")
	req := httptest.NewRequest("POST", "/v1/responses", nil)
	req.Header.Set("Authorization", "Bearer gateway-token")
	req.Header.Set("X-Inference-Authorization", "Bearer "+token)
	req.Header.Set("Cookie", "auth-openid=gateway")
	req.Header.Set("ChatGPT-Account-Id", "spoofed")
	req.Header.Set("X-OpenAI-Fedramp", "true")
	if err := ApplySubscriptionAuthentication(context.Background(), req, source); err != nil {
		t.Fatal(err)
	}
	if got := req.Header.Get("Authorization"); got != "Bearer "+token {
		t.Errorf("Authorization = %q, want the promoted inference credential", got)
	}
	if got := req.Header.Get("ChatGPT-Account-Id"); got != "acct" {
		t.Errorf("ChatGPT-Account-Id = %q, want the credential account", got)
	}
	for _, name := range []string{"X-Inference-Authorization", "Cookie", "X-OpenAI-Fedramp"} {
		if got := req.Header.Get(name); got != "" {
			t.Errorf("%s = %q, want it stripped", name, got)
		}
	}
	credential, ok := SubscriptionCredential(req.Context(), source)
	if !ok || credential.AccountID != "acct" || credential.UserID != "user" {
		t.Fatalf("pinned credential = %+v, %v", credential, ok)
	}
}

func TestChatGPTGatewayCredentialRefusals(t *testing.T) {
	token := testChatGPTJWT(t, "acct", "user", time.Now().Add(time.Hour))
	for _, tc := range []struct {
		name   string
		source *ChatGPTSource
		header string
		want   string
	}{
		{"missing header", gatewaySource(t, "", ""), "", "missing X-Inference-Authorization"},
		{"not a bearer", gatewaySource(t, "", ""), "Basic abc", "missing X-Inference-Authorization"},
		{"pinned account mismatch", gatewaySource(t, "other", ""), "Bearer " + token, "differs from configured owner"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			req := httptest.NewRequest("POST", "/v1/responses", nil)
			if tc.header != "" {
				req.Header.Set("X-Inference-Authorization", tc.header)
			}
			err := ApplySubscriptionAuthentication(context.Background(), req, tc.source)
			if err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("error = %v, want it to name %q", err, tc.want)
			}
		})
	}
}

func TestChatGPTGatewayCredentialFedRAMP(t *testing.T) {
	token := testChatGPTJWT(t, "acct", "user", time.Now().Add(time.Hour))
	source := gatewaySource(t, "", "")
	req := httptest.NewRequest("POST", "/v1/responses", nil)
	req.Header.Set("X-Inference-Authorization", "Bearer "+token)
	if err := ApplySubscriptionAuthentication(context.Background(), req, source); err != nil {
		t.Fatal(err)
	}
	if got := req.Header.Get("X-OpenAI-Fedramp"); got != "" {
		t.Errorf("X-OpenAI-Fedramp = %q, want it omitted for a non-FedRAMP credential", got)
	}
}

func TestChatGPTGatewayConfigValidation(t *testing.T) {
	for _, tc := range []struct {
		name string
		cfg  ChatGPTConfig
		want string
	}{
		{"stored credential", ChatGPTConfig{Profile: ChatGPTCodex, GatewayInferenceHeader: "X-Inference-Authorization", CredentialFile: "/tmp/auth.json"}, "cannot be combined"},
		{"siwc", ChatGPTConfig{Profile: ChatGPTSIWC, GatewayInferenceHeader: "X-Inference-Authorization"}, "codex profile"},
		{"invalid header", ChatGPTConfig{Profile: ChatGPTCodex, GatewayInferenceHeader: "Bad Header"}, "not a valid HTTP header name"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if _, err := NewChatGPTSource(tc.cfg); err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("error = %v, want it to name %q", err, tc.want)
			}
		})
	}
}
