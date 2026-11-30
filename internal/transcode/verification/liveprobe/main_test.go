package main

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestGuardRefusesPaidOpenRouterModels(t *testing.T) {
	g, err := newGuard(5, 0, "http://127.0.0.1:11239")
	if err != nil {
		t.Fatal(err)
	}
	for _, ep := range []endpointClass{endpointOpenRouterChat, endpointOpenRouterResponses, endpointOpenRouterMessages} {
		if err := g.validateTarget(ep, "openai/gpt-5"); err == nil {
			t.Errorf("%s accepted non-free model", ep)
		}
		if err := g.validateTarget(ep, "nvidia/nemotron-3.5-lightning:free"); err != nil {
			t.Errorf("%s rejected :free model: %v", ep, err)
		}
	}
}

func TestGuardRefusesCopilotWithoutExplicitCap(t *testing.T) {
	g, err := newGuard(5, 0, "http://127.0.0.1:11239")
	if err != nil {
		t.Fatal(err)
	}
	if err := g.reserve(endpointCopilotResponses, defaultCopilotOpenAI); err == nil {
		t.Fatal("expected copilot to be refused when -allow-copilot=0")
	}

	g2, err := newGuard(5, 1, "http://127.0.0.1:11239")
	if err != nil {
		t.Fatal(err)
	}
	if err := g2.reserve(endpointCopilotResponses, defaultCopilotOpenAI); err != nil {
		t.Fatalf("first copilot call should succeed: %v", err)
	}
	if err := g2.reserve(endpointCopilotResponses, defaultCopilotOpenAI); err == nil {
		t.Fatal("second copilot call must be refused when cap is 1")
	}
}

func TestGuardEnforcesGlobalBudget(t *testing.T) {
	g, err := newGuard(2, 0, "http://127.0.0.1:11239")
	if err != nil {
		t.Fatal(err)
	}
	if err := g.reserve(endpointOpenRouterChat, defaultOpenRouterModel); err != nil {
		t.Fatal(err)
	}
	if err := g.reserve(endpointGemini, defaultGeminiModel); err != nil {
		t.Fatal(err)
	}
	if err := g.reserve(endpointNVIDIAChat, defaultNVIDIAModel); err == nil {
		t.Fatal("expected budget exhaustion on 3rd request")
	}
}

func TestGuardRejectsNonLoopbackGateway(t *testing.T) {
	if _, err := newGuard(5, 0, "https://integrate.api.nvidia.com"); err == nil {
		t.Fatal("expected non-loopback gateway to be rejected")
	}
}

func TestDryRunRendersAllProbesCleanly(t *testing.T) {
	var stdout, stderr bytes.Buffer
	code := run(context.Background(), []string{"-dry-run", "-allow-copilot", "2"}, &stdout, &stderr, nil)
	if code != 0 {
		t.Fatalf("dry-run exited %d; stderr=%s stdout=%s", code, stderr.String(), stdout.String())
	}
	if !strings.Contains(stdout.String(), "openrouter-messages-to-chat-basic") {
		t.Fatalf("expected probe output, got: %s", stdout.String())
	}
}

func TestRunRedactsSecretsFromOutputAndFixtures(t *testing.T) {
	const fakeSecret = "sk-or-v1-SUPERSECRETTOKEN1234567890"
	const fakeCopilot = "gho_SUPERSECRETCOPILOTTOKEN987654321"

	tmp := t.TempDir()
	credPath := filepath.Join(tmp, "auth.json")
	credJSON := `{"openrouter":{"key":"` + fakeSecret + `"},"github-copilot":{"refresh":"` + fakeCopilot + `"}}`
	if err := os.WriteFile(credPath, []byte(credJSON), 0o600); err != nil {
		t.Fatal(err)
	}

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		// Deliberately echo the bearer token inside an error body to prove scrubbing.
		if strings.HasSuffix(r.URL.Path, "/chat/completions") {
			w.WriteHeader(http.StatusBadRequest)
			_, _ = w.Write([]byte(`{"error":{"message":"rejected auth ` + fakeSecret + ` on upstream"}}`))
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"id":"resp_1","object":"response","status":"completed","model":"gpt-6-luna","output":[{"id":"msg_1","type":"message","role":"assistant","status":"completed","content":[{"type":"output_text","text":"pong","annotations":[]}]}],"usage":{"input_tokens":5,"output_tokens":1,"total_tokens":6}}`))
	}))
	defer srv.Close()

	outDir := filepath.Join(tmp, "obs")
	var stdout, stderr bytes.Buffer
	overrides := map[endpointClass]string{
		endpointOpenRouterChat:   srv.URL,
		endpointCopilotResponses: srv.URL,
	}
	code := run(context.Background(), []string{
		"-credentials", credPath,
		"-probe", "openrouter-messages-to-chat-basic",
		"-budget", "2",
		"-out", outDir,
	}, &stdout, &stderr, overrides)
	if code != 0 {
		t.Fatalf("run exited %d; stderr=%s stdout=%s", code, stderr.String(), stdout.String())
	}
	data, err := os.ReadFile(filepath.Join(outDir, "openrouter-messages-to-chat-basic.json"))
	if err != nil {
		t.Fatal(err)
	}
	for label, text := range map[string]string{"stdout": stdout.String(), "stderr": stderr.String(), "fixture": string(data)} {
		if strings.Contains(text, fakeSecret) || strings.Contains(text, fakeCopilot) {
			t.Fatalf("credential leaked in %s: %s", label, text)
		}
	}
	var obs Observation
	if err := json.Unmarshal(data, &obs); err != nil {
		t.Fatal(err)
	}
	if obs.HTTPStatus != 400 || obs.Accepted || !strings.Contains(obs.ErrorMessage, "[REDACTED]") {
		t.Fatalf("unexpected observation: %+v", obs)
	}
}
