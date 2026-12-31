package transcode

import (
	"bytes"
	"encoding/base64"
	"encoding/json"
	"fmt"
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
			if tc.name == "in-band error" && !strings.Contains(rec.Body.String(), "usage limit reached") {
				t.Fatalf("the upstream's own message was replaced: %s", rec.Body.String())
			}
			if tc.status == http.StatusOK && !strings.Contains(rec.Body.String(), "The weather in Tokyo") {
				t.Fatalf("missing complete response text: %s", rec.Body.String())
			}
		})
	}
}

func TestSubscriptionResponsesAcceptSSEWithIncorrectMediaType(t *testing.T) {
	claims, err := json.Marshal(map[string]any{
		"sub": "subscription-user", "exp": time.Now().Add(time.Hour).Unix(),
		"https://api.openai.com/auth": map[string]string{"chatgpt_account_id": "account", "chatgpt_user_id": "user"},
	})
	if err != nil {
		t.Fatal(err)
	}
	doc, err := json.Marshal(map[string]any{"auth_mode": "chatgpt", "tokens": map[string]string{
		"access_token": "e30." + base64.RawURLEncoding.EncodeToString(claims) + ".mock",
	}})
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
	fixture := bytes.ReplaceAll(testcorpus.ResponsesStreamSSE(), []byte(`"type":"function","name":"get_weather"`), []byte(`"type":"function","name":"get_weather","output_schema":null`))
	// The Responses API may omit status on reasoning items, including in
	// output_item.added, output_item.done, and the terminal response.
	fixture = bytes.ReplaceAll(fixture, []byte(`"type":"reasoning","status":"in_progress",`), []byte(`"type":"reasoning",`))
	fixture = bytes.ReplaceAll(fixture, []byte(`"type":"reasoning","status":"completed",`), []byte(`"type":"reasoning",`))
	fixture = bytes.Replace(fixture, []byte("event: response.completed\n"), []byte("event: response.metadata\ndata: {\"type\":\"response.metadata\",\"metadata\":{\"openai_chatgpt_moderation_metadata\":{\"presentation\":\"inline\"}}}\n\nevent: response.completed\n"), 1)
	for _, mediaType := range []string{"", "text/plain; charset=utf-8", "text/event-stream"} {
		for _, streaming := range []bool{false, true} {
			t.Run(fmt.Sprintf("media=%q/stream=%t", mediaType, streaming), func(t *testing.T) {
				mapping := messagesMapping(t, UpstreamResponses)
				mapping.ModelMap = ModelMap{AllowIdentity: true}
				mapping.Auth = AuthPolicy{Mode: AuthBearer, Secret: source}
				mapping.LossPolicy = allLossesPolicy()
				handler := NewTranscodeHandler(HandlerConfig{Mapping: mapping, Upstream: mustParseURL(t, "https://upstream.example")}, func(*http.Request) (*http.Response, error) {
					return &http.Response{StatusCode: http.StatusOK, Header: http.Header{"Content-Type": {mediaType}}, Body: io.NopCloser(bytes.NewReader(fixture))}, nil
				}, nil)
				req := httptest.NewRequest(http.MethodPost, "/v1/messages", strings.NewReader(fmt.Sprintf(`{"model":"mock","stream":%t,"max_tokens":100,"messages":[{"role":"user","content":"Weather?"}]}`, streaming)))
				rec := httptest.NewRecorder()
				handler.ServeHTTP(rec, req)
				if rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), "The weather in Tokyo") {
					t.Fatalf("status=%d body=%s", rec.Code, rec.Body.String())
				}
			})
		}
	}
	for _, streaming := range []bool{false, true} {
		t.Run(fmt.Sprintf("metadata denied/stream=%t", streaming), func(t *testing.T) {
			mapping := messagesMapping(t, UpstreamResponses)
			mapping.ModelMap = ModelMap{AllowIdentity: true}
			mapping.Auth = AuthPolicy{Mode: AuthBearer, Secret: source}
			mapping.LossPolicy = allLossesPolicy()
			delete(mapping.LossPolicy.Allowed, FeatureResponsesMetadata)
			handler := NewTranscodeHandler(HandlerConfig{Mapping: mapping, Upstream: mustParseURL(t, "https://upstream.example")}, func(*http.Request) (*http.Response, error) {
				return &http.Response{StatusCode: http.StatusOK, Header: http.Header{"Content-Type": {"text/plain"}}, Body: io.NopCloser(bytes.NewReader(fixture))}, nil
			}, nil)
			req := httptest.NewRequest(http.MethodPost, "/v1/messages", strings.NewReader(fmt.Sprintf(`{"model":"mock","stream":%t,"max_tokens":100,"messages":[{"role":"user","content":"Weather?"}]}`, streaming)))
			ctx, sink := WithOutcomeSink(req.Context())
			rec := httptest.NewRecorder()
			handler.ServeHTTP(rec, req.WithContext(ctx))
			if !strings.Contains(rec.Body.String(), "responses_metadata") || strings.Contains(rec.Body.String(), "message_stop") {
				t.Fatalf("policy denial not delivered: status=%d body=%s", rec.Code, rec.Body.String())
			}
			outcome, ok := sink.Load()
			if !ok || outcome.UpstreamFailure || !outcome.LocalFailure {
				t.Fatalf("policy denial outcome=%+v, recorded=%t", outcome, ok)
			}
		})
	}
}

// TestSubscriptionInBandFailureClassification proves a failure inside a 200
// stream classifies the same way for a JSON and a streaming client: a refused
// request and an unsupported event never count against the upstream's health,
// a rate limit does, and the client always reads the upstream's own message.
func TestSubscriptionInBandFailureClassification(t *testing.T) {
	claims, err := json.Marshal(map[string]any{
		"sub":                         "subscription-user",
		"exp":                         time.Now().Add(time.Hour).Unix(),
		"https://api.openai.com/auth": map[string]string{"chatgpt_account_id": "account", "chatgpt_user_id": "user"},
	})
	if err != nil {
		t.Fatal(err)
	}
	doc, err := json.Marshal(map[string]any{"auth_mode": "chatgpt", "tokens": map[string]string{
		"access_token": "e30." + base64.RawURLEncoding.EncodeToString(claims) + ".mock",
	}})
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
	created, _, ok := strings.Cut(string(testcorpus.ResponsesStreamSSE()), "event: response.output_item.added")
	if !ok {
		t.Fatal("missing fixture item")
	}
	for _, tc := range []struct {
		name            string
		frames          string
		message         string
		status          int // 0: no in-band status to observe
		upstreamFailure bool
		localFailure    bool
	}{
		{"refused request", `event: error` + "\n" + `data: {"type":"error","status":400,"error":{"code":"context_length_exceeded","message":"input is too long"}}` + "\n\n",
			"input is too long", http.StatusBadRequest, false, false},
		{"rate limit after the stream began", created + `event: error` + "\n" + `data: {"type":"error","status":429,"error":{"type":"usage_limit_reached","message":"usage limit reached"}}` + "\n\n",
			"usage limit reached", http.StatusTooManyRequests, true, false},
		{"unsupported event", created + `event: response.brand_new` + "\n" + `data: {"type":"response.brand_new","sequence_number":900}` + "\n\n",
			"response.brand_new", 0, false, true},
	} {
		for _, stream := range []string{"false", "true"} {
			t.Run(tc.name+" stream="+stream, func(t *testing.T) {
				mapping := messagesMapping(t, UpstreamResponses)
				mapping.ModelMap = ModelMap{AllowIdentity: true}
				mapping.Auth = AuthPolicy{Mode: AuthBearer, Secret: source}
				mapping.LossPolicy = allLossesPolicy()
				handler := NewTranscodeHandler(HandlerConfig{
					Mapping:  mapping,
					Upstream: mustParseURL(t, "https://upstream.example"),
				}, func(*http.Request) (*http.Response, error) {
					return &http.Response{StatusCode: http.StatusOK, Header: http.Header{"Content-Type": {"text/event-stream"}}, Body: io.NopCloser(strings.NewReader(tc.frames))}, nil
				}, nil)
				req := httptest.NewRequest(http.MethodPost, "/v1/messages",
					strings.NewReader(`{"model":"mock","stream":`+stream+`,"max_tokens":100,"messages":[{"role":"user","content":"Weather?"}]}`))
				ctx, sink := WithOutcomeSink(req.Context())
				rec := httptest.NewRecorder()
				handler.ServeHTTP(rec, req.WithContext(ctx))
				if !strings.Contains(rec.Body.String(), tc.message) {
					t.Errorf("body = %s, want %q", rec.Body.String(), tc.message)
				}
				outcome, ok := sink.Load()
				if !ok {
					t.Fatal("no outcome recorded")
				}
				if outcome.UpstreamFailure != tc.upstreamFailure || outcome.LocalFailure != tc.localFailure {
					t.Errorf("outcome = %+v, want upstream failure %v and local failure %v", outcome, tc.upstreamFailure, tc.localFailure)
				}
				if tc.status != 0 && outcome.UpstreamStatus.Value != tc.status {
					t.Errorf("observed status = %d, want %d", outcome.UpstreamStatus.Value, tc.status)
				}
			})
		}
	}
}

// TestSubscriptionCredentialFailureIsLocalServiceError proves a credential
// source failure after construction (the file disappears before the request)
// is a local service failure: the client gets a sanitized 502 api_error
// without local paths, and the exchange is neither an upstream attempt nor an
// upstream error.
func TestSubscriptionCredentialFailureIsLocalServiceError(t *testing.T) {
	credentialPath := filepath.Join(t.TempDir(), "credential.json")
	document := []byte(`{"auth_mode":"chatgpt","tokens":{"access_token":"e30.eyJzdWIiOiJ1c2VyIiwiZXhwIjo0MTAyNDQ0ODAwLCJodHRwczovL2FwaS5vcGVuYWkuY29tL2F1dGgiOnsiY2hhdGdwdF9hY2NvdW50X2lkIjoiYWNjdCIsImNoYXRncHRfdXNlcl9pZCI6InVzZXIifX0.test","refresh_token":"rt"}}`)
	if err := os.WriteFile(credentialPath, document, 0o600); err != nil {
		t.Fatal(err)
	}
	source, err := auth.NewChatGPTSource(auth.ChatGPTConfig{Profile: auth.ChatGPTCodex, CredentialFile: credentialPath})
	if err != nil {
		t.Fatal(err)
	}
	mapping := messagesMapping(t, UpstreamResponses)
	mapping.ModelMap = ModelMap{AllowIdentity: true}
	mapping.Auth = AuthPolicy{Mode: AuthBearer, Secret: source}
	mapping.LossPolicy = allLossesPolicy()
	handler := NewTranscodeHandler(HandlerConfig{
		Mapping:  mapping,
		Upstream: mustParseURL(t, "https://upstream.example"),
	}, func(req *http.Request) (*http.Response, error) {
		t.Fatal("the upstream must not be called when subscription authentication fails")
		return nil, nil
	}, nil)
	if err := os.Remove(credentialPath); err != nil {
		t.Fatal(err)
	}
	req := httptest.NewRequest(http.MethodPost, "/v1/messages",
		strings.NewReader(`{"model":"mock","max_tokens":100,"messages":[{"role":"user","content":"Weather?"}]}`))
	ctx, sink := WithOutcomeSink(req.Context())
	rec := httptest.NewRecorder()
	handler.ServeHTTP(rec, req.WithContext(ctx))
	if rec.Code != http.StatusBadGateway {
		t.Fatalf("status = %d, want 502; body = %s", rec.Code, rec.Body.String())
	}
	body := rec.Body.String()
	if strings.Contains(body, credentialPath) || strings.Contains(body, filepath.Dir(credentialPath)) || strings.Contains(body, "no such file") {
		t.Fatalf("client error leaked local credential detail: %s", body)
	}
	if !strings.Contains(body, "subscription authentication failed") {
		t.Fatalf("client error = %s, want the sanitized authentication failure", body)
	}
	if !strings.Contains(body, `"type":"api_error"`) {
		t.Fatalf("client error = %s, want api_error type", body)
	}
	outcome, ok := sink.Load()
	if !ok {
		t.Fatal("no outcome recorded")
	}
	if !outcome.LocalFailure || outcome.UpstreamAttempted || outcome.UpstreamError() {
		t.Fatalf("outcome = %+v, want a local failure with no upstream attempt", outcome)
	}
}
