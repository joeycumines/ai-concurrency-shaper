package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"os"
	"strings"
	"sync"
)

// endpointClass identifies one of the supported free-tier upstream endpoints.
type endpointClass string

const (
	endpointGemini              endpointClass = "gemini"
	endpointOpenRouterChat      endpointClass = "openrouter-chat"
	endpointOpenRouterResponses endpointClass = "openrouter-responses"
	endpointOpenRouterMessages  endpointClass = "openrouter-messages"
	endpointCopilotResponses    endpointClass = "copilot-responses"
	endpointCopilotMessages     endpointClass = "copilot-messages"
	endpointNVIDIAChat          endpointClass = "nvidia-chat"
)

const (
	defaultGeminiModel     = "gemini-3.5-flash-lite"
	defaultOpenRouterModel = "nvidia/nemotron-3.5-lightning:free"
	defaultCopilotOpenAI   = "gpt-6-luna"
	defaultCopilotClaude   = "claude-haiku-4.5"
	defaultNVIDIAModel     = "mistral-large-4-1t-a52b-nvidia"
)

// credentials holds secrets read from an opencode auth.json file.
// Values must never be logged, printed, or written to disk.
type credentials struct {
	googleKey      string
	openRouterKey  string
	copilotRefresh string
	secrets        []string
}

func loadCredentials(path string) (credentials, error) {
	if path == "" {
		return credentials{}, nil
	}
	data, err := os.ReadFile(path)
	if err != nil {
		return credentials{}, fmt.Errorf("read credentials: %w", err)
	}
	var raw map[string]struct {
		Key     string `json:"key"`
		Refresh string `json:"refresh"`
		Access  string `json:"access"`
	}
	if err := json.Unmarshal(data, &raw); err != nil {
		return credentials{}, fmt.Errorf("parse credentials json: %w", err)
	}
	var c credentials
	c.googleKey = strings.TrimSpace(raw["google"].Key)
	c.openRouterKey = strings.TrimSpace(raw["openrouter"].Key)
	c.copilotRefresh = strings.TrimSpace(raw["github-copilot"].Refresh)
	for _, entry := range raw {
		for _, s := range []string{entry.Key, entry.Refresh, entry.Access} {
			s = strings.TrimSpace(s)
			if len(s) >= 6 {
				c.secrets = append(c.secrets, s)
			}
		}
	}
	return c, nil
}

// guard enforces cost-free and budget invariants before every outbound HTTP call.
type guard struct {
	mu            sync.Mutex
	maxRequests   int
	usedRequests  int
	allowCopilot  int
	usedCopilot   int
	gatewayBase   string
	baseOverrides map[endpointClass]string // test-only override for httptest servers
}

func newGuard(budget, allowCopilot int, gatewayBase string) (*guard, error) {
	if budget < 0 {
		return nil, fmt.Errorf("-budget must be non-negative, got %d", budget)
	}
	if allowCopilot < 0 {
		return nil, fmt.Errorf("-allow-copilot must be non-negative, got %d", allowCopilot)
	}
	if gatewayBase != "" {
		if err := validateLoopbackURL(gatewayBase); err != nil {
			return nil, fmt.Errorf("-gateway: %w", err)
		}
	}
	return &guard{
		maxRequests:  budget,
		allowCopilot: allowCopilot,
		gatewayBase:  strings.TrimRight(gatewayBase, "/"),
	}, nil
}

func validateLoopbackURL(raw string) error {
	u, err := url.Parse(raw)
	if err != nil {
		return fmt.Errorf("invalid url: %w", err)
	}
	if u.Scheme != "http" && u.Scheme != "https" {
		return fmt.Errorf("unsupported scheme %q", u.Scheme)
	}
	host := u.Hostname()
	if host == "localhost" {
		return nil
	}
	ip := net.ParseIP(host)
	if ip == nil || !ip.IsLoopback() {
		return fmt.Errorf("gateway host %q must be loopback", host)
	}
	return nil
}

// validateTarget checks static cost/safety rules for an endpoint+model pair.
func (g *guard) validateTarget(ep endpointClass, model string) error {
	if strings.TrimSpace(model) == "" {
		return fmt.Errorf("endpoint %s requires a non-empty model", ep)
	}
	switch ep {
	case endpointOpenRouterChat, endpointOpenRouterResponses, endpointOpenRouterMessages:
		if !strings.HasSuffix(model, ":free") {
			return fmt.Errorf("openrouter model %q refused: only :free models are permitted", model)
		}
	case endpointGemini:
		if strings.Contains(model, "pro") && !strings.Contains(model, "flash") {
			return fmt.Errorf("gemini model %q refused: free-tier pro models exhaust quota; use a flash model", model)
		}
	case endpointCopilotResponses, endpointCopilotMessages:
		if g.allowCopilot <= 0 {
			return fmt.Errorf("copilot endpoint %s refused: pass -allow-copilot <N> to spend scarce copilot quota", ep)
		}
	case endpointNVIDIAChat:
		if g.gatewayBase == "" {
			return errors.New("nvidia-chat requires a loopback -gateway URL (never invokes 1Password)")
		}
		if err := validateLoopbackURL(g.gatewayBase); err != nil {
			return err
		}
	default:
		return fmt.Errorf("unknown endpoint class %q", ep)
	}
	return nil
}

// reserve consumes one request slot from the global (and, if applicable, copilot) budget.
func (g *guard) reserve(ep endpointClass, model string) error {
	g.mu.Lock()
	defer g.mu.Unlock()
	if err := g.validateTarget(ep, model); err != nil {
		return err
	}
	if g.usedRequests >= g.maxRequests {
		return fmt.Errorf("request budget exhausted (%d/%d)", g.usedRequests, g.maxRequests)
	}
	if ep == endpointCopilotResponses || ep == endpointCopilotMessages {
		if g.usedCopilot >= g.allowCopilot {
			return fmt.Errorf("copilot request cap exhausted (%d/%d)", g.usedCopilot, g.allowCopilot)
		}
		g.usedCopilot++
	}
	g.usedRequests++
	return nil
}

func (g *guard) buildHTTPRequest(ctx context.Context, ep endpointClass, model string, body []byte, creds credentials) (*http.Request, error) {
	if err := g.validateTarget(ep, model); err != nil {
		return nil, err
	}
	override := ""
	if g.baseOverrides != nil {
		override = strings.TrimRight(g.baseOverrides[ep], "/")
	}

	var targetURL string
	headers := http.Header{
		"Content-Type": []string{"application/json"},
	}

	switch ep {
	case endpointGemini:
		if creds.googleKey == "" && override == "" {
			return nil, errors.New("missing google key in credentials file")
		}
		base := "https://generativelanguage.googleapis.com"
		if override != "" {
			base = override
		}
		targetURL = fmt.Sprintf("%s/v1beta/models/%s:generateContent", base, url.PathEscape(model))
		if creds.googleKey != "" {
			headers.Set("x-goog-api-key", creds.googleKey)
		}

	case endpointOpenRouterChat, endpointOpenRouterResponses, endpointOpenRouterMessages:
		if creds.openRouterKey == "" && override == "" {
			return nil, errors.New("missing openrouter key in credentials file")
		}
		base := "https://openrouter.ai/api/v1"
		if override != "" {
			base = override
		}
		switch ep {
		case endpointOpenRouterChat:
			targetURL = base + "/chat/completions"
		case endpointOpenRouterResponses:
			targetURL = base + "/responses"
		case endpointOpenRouterMessages:
			targetURL = base + "/messages"
		}
		if creds.openRouterKey != "" {
			headers.Set("Authorization", "Bearer "+creds.openRouterKey)
		}

	case endpointCopilotResponses, endpointCopilotMessages:
		if creds.copilotRefresh == "" && override == "" {
			return nil, errors.New("missing github-copilot refresh token in credentials file")
		}
		base := "https://api.githubcopilot.com"
		if override != "" {
			base = override
		}
		if ep == endpointCopilotResponses {
			targetURL = base + "/responses"
		} else {
			targetURL = base + "/v1/messages"
			headers.Set("anthropic-version", "2023-06-01")
		}
		if creds.copilotRefresh != "" {
			headers.Set("Authorization", "Bearer "+creds.copilotRefresh)
		}
		headers.Set("openai-intent", "conversation-edits")
		headers.Set("x-initiator", "user")

	case endpointNVIDIAChat:
		base := g.gatewayBase
		if override != "" {
			base = override
		}
		targetURL = base + "/v1/chat/completions"
	}

	req, err := http.NewRequestWithContext(ctx, http.MethodPost, targetURL, bytes.NewReader(body))
	if err != nil {
		return nil, err
	}
	req.Header = headers
	return req, nil
}

func sendRequest(ctx context.Context, client *http.Client, g *guard, ep endpointClass, model string, body []byte, creds credentials) (int, []byte, error) {
	if err := g.reserve(ep, model); err != nil {
		return 0, nil, err
	}
	req, err := g.buildHTTPRequest(ctx, ep, model, body, creds)
	if err != nil {
		return 0, nil, err
	}
	resp, err := client.Do(req)
	if err != nil {
		return 0, nil, err
	}
	defer resp.Body.Close()
	respBody, err := io.ReadAll(io.LimitReader(resp.Body, 4<<20))
	if err != nil {
		return resp.StatusCode, nil, err
	}
	return resp.StatusCode, respBody, nil
}
