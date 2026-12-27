package config

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strings"
	"time"

	"github.com/joeycumines/ai-concurrency-shaper/internal/auth"
)

// chatGPTCatalogLimit bounds one model-catalog document.
const chatGPTCatalogLimit = 4 << 20

// chatGPTCatalog is the subset of the Codex model catalog the proxy consumes.
// Every field is optional metadata: an absent capability is simply not set.
type chatGPTCatalog struct {
	Models []struct {
		Slug             string `json:"slug"`
		UseResponsesLite bool   `json:"use_responses_lite"`
	} `json:"models"`
}

// fetchChatGPTCatalog reads the Codex model catalog when the operator enabled
// it, recording each model's advertised capabilities. It runs only after every
// configuration check, so a rejected configuration performs no network I/O.
func (p *Provider) fetchChatGPTCatalog(ctx context.Context) error {
	p.chatGPTLiteModels = nil // A previous resolve's catalog is not this one's.
	if p.ChatGPTCatalogClientVersion == "" {
		return nil
	}
	source, ok := p.authPolicy.Secret.(*auth.ChatGPTSource)
	if !ok {
		return errors.New("-chatgpt-catalog-client-version requires ChatGPT subscription authentication")
	}
	if source.GatewayManaged() {
		return errors.New("-chatgpt-catalog-client-version requires a stored subscription credential, not gateway credentials")
	}
	credential, err := source.Snapshot(ctx)
	if err != nil {
		return fmt.Errorf("ChatGPT subscription credentials: %w", err)
	}
	tlsConfig, err := p.UpstreamTLSConfig()
	if err != nil {
		return err
	}
	endpoint := *p.upstream
	endpoint.Path = strings.TrimRight(endpoint.Path, "/") + "/models"
	endpoint.RawQuery = url.Values{"client_version": {p.ChatGPTCatalogClientVersion}}.Encode()
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, endpoint.String(), nil)
	if err != nil {
		return fmt.Errorf("-chatgpt-catalog-client-version: %w", err)
	}
	req.Header.Set("Accept", "application/json")
	req.Header.Set("Authorization", "Bearer "+credential.AccessToken)
	if credential.AccountID != "" {
		req.Header.Set("ChatGPT-Account-Id", credential.AccountID)
	}
	if credential.FedRAMP {
		req.Header.Set("X-OpenAI-Fedramp", "true")
	}
	transport := &http.Transport{TLSClientConfig: tlsConfig, ForceAttemptHTTP2: true}
	p.ConfigureUpstreamDial(transport)
	defer transport.CloseIdleConnections()
	client := &http.Client{
		Timeout:   30 * time.Second,
		Transport: transport,
		// The credential belongs to the configured upstream only.
		CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
	}
	resp, err := client.Do(req)
	if err != nil {
		return fmt.Errorf("ChatGPT model catalog: %w", err)
	}
	defer resp.Body.Close()
	body, err := io.ReadAll(io.LimitReader(resp.Body, chatGPTCatalogLimit+1))
	if err != nil {
		return fmt.Errorf("ChatGPT model catalog: %w", err)
	}
	if resp.StatusCode != http.StatusOK {
		return fmt.Errorf("ChatGPT model catalog: upstream status %d", resp.StatusCode)
	}
	if len(body) > chatGPTCatalogLimit {
		return errors.New("ChatGPT model catalog exceeds size bound")
	}
	var catalog chatGPTCatalog
	if err := json.Unmarshal(body, &catalog); err != nil {
		return fmt.Errorf("ChatGPT model catalog: %w", err)
	}
	for _, model := range catalog.Models {
		if model.Slug == "" || !model.UseResponsesLite {
			continue
		}
		if p.chatGPTLiteModels == nil {
			p.chatGPTLiteModels = make(map[string]struct{})
		}
		p.chatGPTLiteModels[model.Slug] = struct{}{}
	}
	return nil
}
