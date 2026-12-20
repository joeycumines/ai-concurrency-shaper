package transcode

import (
	"bytes"
	"encoding/base64"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/joeycumines/ai-concurrency-shaper/internal/auth"
	"github.com/joeycumines/ai-concurrency-shaper/internal/transcode/testcorpus"
)

func TestSubscriptionJSONClientUsesUpstreamSSE(t *testing.T) {
	claims, err := json.Marshal(map[string]any{
		"sub":                         "subscription-user",
		"exp":                         time.Now().Add(time.Hour).Unix(),
		"https://api.openai.com/auth": map[string]string{"chatgpt_account_id": "account", "chatgpt_user_id": "user"},
	})
	if err != nil {
		t.Fatal(err)
	}
	token := "e30." + base64.RawURLEncoding.EncodeToString(claims) + ".mock"
	doc, err := json.Marshal(map[string]any{"auth_mode": "chatgpt", "tokens": map[string]string{"access_token": token}})
	if err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(t.TempDir(), "credential.json")
	if err := os.WriteFile(path, doc, 0600); err != nil {
		t.Fatal(err)
	}
	source, err := auth.NewChatGPTSource(auth.ChatGPTConfig{Profile: auth.ChatGPTCodex, CredentialFile: path})
	if err != nil {
		t.Fatal(err)
	}
	fixture := testcorpus.ResponsesStreamSSE()
	before, _, ok := bytes.Cut(fixture, []byte("event: response.completed"))
	if !ok {
		t.Fatal("missing fixture terminal")
	}
	for _, tc := range []struct {
		name   string
		frames []byte
		status int
	}{
		{"complete", fixture, http.StatusOK},
		{"truncated", before, http.StatusBadGateway},
		// An in-band error frame names the upstream status; the exchange
		// reports it even though the HTTP response was 200.
		{"in-band error", []byte("event: error\ndata: {\"type\":\"error\",\"status\":429,\"error\":{\"message\":\"usage limit reached\"}}\n\n"), http.StatusTooManyRequests},
	} {
		t.Run(tc.name, func(t *testing.T) {
			mapping := messagesMapping(t, UpstreamResponses)
			mapping.ModelMap = ModelMap{AllowIdentity: true}
			mapping.Auth = AuthPolicy{Mode: AuthBearer, Secret: source}
			mapping.LossPolicy = allLossesPolicy()
			handler := NewTranscodeHandler(HandlerConfig{
				Mapping:  mapping,
				Upstream: mustParseURL(t, "https://upstream.example"),
			}, func(req *http.Request) (*http.Response, error) {
				var request struct {
					Stream bool  `json:"stream"`
					Store  *bool `json:"store"`
				}
				if err := json.NewDecoder(req.Body).Decode(&request); err != nil {
					t.Fatal(err)
				}
				if !request.Stream || request.Store == nil || *request.Store || req.Header.Get("Accept") != "text/event-stream" {
					t.Fatalf("incorrect subscription wire: %+v", request)
				}
				if req.Header.Get("Authorization") != "Bearer "+token || req.Header.Get("ChatGPT-Account-Id") != "account" {
					t.Fatal("upstream credential was not bound to the subscription")
				}
				return &http.Response{StatusCode: http.StatusOK, Header: http.Header{"Content-Type": {"text/event-stream"}}, Body: io.NopCloser(bytes.NewReader(tc.frames))}, nil
			}, nil)
			req := httptest.NewRequest(http.MethodPost, "/v1/messages", strings.NewReader(`{"model":"mock","max_tokens":100,"messages":[{"role":"user","content":"Weather?"}]}`))
			rec := httptest.NewRecorder()
			handler.ServeHTTP(rec, req)
			if rec.Code != tc.status {
				t.Fatalf("status = %d, body = %s", rec.Code, rec.Body.String())
			}
			if tc.status == http.StatusOK && !strings.Contains(rec.Body.String(), "The weather in Tokyo") {
				t.Fatalf("missing complete response text: %s", rec.Body.String())
			}
		})
	}
}
