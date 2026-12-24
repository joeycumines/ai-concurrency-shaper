package auth

import (
	"context"
	"encoding/base64"
	"encoding/json"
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

func testChatGPTGatewayJWT(t *testing.T, account, user string, fedramp bool) string {
	t.Helper()
	payload, err := json.Marshal(map[string]any{
		"sub": user,
		"exp": time.Now().Add(time.Hour).Unix(),
		"https://api.openai.com/auth": map[string]any{
			"chatgpt_account_id":         account,
			"chatgpt_user_id":            user,
			"chatgpt_account_is_fedramp": fedramp,
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	return "e30." + base64.RawURLEncoding.EncodeToString(payload) + ".test"
}

func TestChatGPTGatewayCredentialMustMatchProfileFedRAMP(t *testing.T) {
	sourceFor := func(expected bool) *ChatGPTSource {
		t.Helper()
		source, err := NewChatGPTSource(ChatGPTConfig{
			Profile:                ChatGPTCodex,
			GatewayInferenceHeader: "X-Inference-Authorization",
			ExpectedFedRAMP:        &expected,
		})
		if err != nil {
			t.Fatal(err)
		}
		return source
	}
	for _, tc := range []struct {
		name     string
		expected bool
		token    string
		wantErr  bool
		wantHead string
	}{
		{"fedramp profile refuses non-fedramp token", true, testChatGPTGatewayJWT(t, "acct", "user", false), true, ""},
		{"plain profile refuses fedramp token", false, testChatGPTGatewayJWT(t, "acct", "user", true), true, ""},
		{"fedramp profile accepts fedramp token", true, testChatGPTGatewayJWT(t, "acct", "user", true), false, "true"},
		{"plain profile accepts plain token", false, testChatGPTGatewayJWT(t, "acct", "user", false), false, ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			req := httptest.NewRequest("POST", "/v1/responses", nil)
			req.Header.Set("X-Inference-Authorization", "Bearer "+tc.token)
			err := ApplySubscriptionAuthentication(context.Background(), req, sourceFor(tc.expected))
			if tc.wantErr {
				if err == nil || !strings.Contains(err.Error(), "FedRAMP identity") {
					t.Fatalf("error = %v, want the FedRAMP identity refusal", err)
				}
				return
			}
			if err != nil {
				t.Fatalf("ApplySubscriptionAuthentication: %v", err)
			}
			if got := req.Header.Get("X-OpenAI-Fedramp"); got != tc.wantHead {
				t.Fatalf("X-OpenAI-Fedramp = %q, want %q", got, tc.wantHead)
			}
		})
	}
}

// TestSubscriptionAuthFailureConsumesGatewayHeaders proves an authentication
// failure still strips the gateway inference header, cookie, and managed
// identity headers from the request before returning.
func TestSubscriptionAuthFailureConsumesGatewayHeaders(t *testing.T) {
	source := gatewaySource(t, "", "")
	req := httptest.NewRequest("POST", "/v1/responses", nil)
	for name, value := range map[string]string{
		"X-Inference-Authorization": "Bearer not-a-jwt",
		"Cookie":                    "session=secret",
		"Authorization":             "Bearer client-token",
		"ChatGPT-Account-Id":        "spoofed",
		"X-OpenAI-Fedramp":          "true",
	} {
		req.Header.Set(name, value)
	}
	if err := ApplySubscriptionAuthentication(context.Background(), req, source); err == nil {
		t.Fatal("invalid gateway credential accepted")
	}
	for name := range map[string]struct{}{
		"X-Inference-Authorization": {},
		"Cookie":                    {},
		"Authorization":             {},
		"ChatGPT-Account-Id":        {},
		"X-OpenAI-Fedramp":          {},
	} {
		if got := req.Header.Get(name); got != "" {
			t.Fatalf("%s = %q survived a failed subscription authentication", name, got)
		}
	}
}
