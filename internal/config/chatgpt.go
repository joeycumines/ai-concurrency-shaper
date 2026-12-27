package config

import (
	"context"
	"crypto/tls"
	"crypto/x509"
	"errors"
	"fmt"
	"io"
	"net/http"

	"github.com/joeycumines/ai-concurrency-shaper/internal/auth"
	"github.com/joeycumines/ai-concurrency-shaper/internal/rcclient"
)

func (p *Provider) chatGPTConfig() auth.ChatGPTConfig {
	profile := auth.ChatGPTProfile(p.ChatGPTProfile)
	if p.ChatGPTProfile == "codex-fedramp" {
		profile = auth.ChatGPTCodex
	}
	cfg := auth.ChatGPTConfig{
		Profile:                profile,
		CredentialFile:         p.ChatGPTCredentialFile,
		SharedCodex:            p.ChatGPTSharedCodex,
		Issuer:                 p.ChatGPTIssuer,
		ClientID:               p.ChatGPTClientID,
		HostIDFile:             p.ChatGPTHostIDFile,
		AccountID:              p.ChatGPTAccountID,
		UserID:                 p.ChatGPTUserID,
		GatewayInferenceHeader: p.ChatGPTGatewayHeader,
	}
	if p.ChatGPTProfile == "codex" || p.ChatGPTProfile == "codex-fedramp" {
		expected := p.ChatGPTProfile == "codex-fedramp"
		cfg.ExpectedFedRAMP = &expected
	}
	return cfg
}

func (p *Provider) validateChatGPT() error {
	if p.ChatGPTProfile == "" {
		if p.ChatGPTCredentialFile != "" || p.ChatGPTSharedCodex || p.ChatGPTIssuer != "" ||
			p.ChatGPTClientID != "" || p.ChatGPTHostIDFile != "" || p.ChatGPTAccountID != "" ||
			p.ChatGPTUserID != "" || p.ChatGPTOAuthCA != "" || p.ChatGPTLogin != "" || p.ChatGPTCallback != "" || p.ChatGPTTransport != "" ||
			p.ChatGPTGatewayHeader != "" || p.ChatGPTResponsesLite || p.ChatGPTCatalogClientVersion != "" {
			return errors.New("-chatgpt-* options require -chatgpt-profile")
		}
		return nil
	}
	switch p.ChatGPTProfile {
	case "codex", "codex-fedramp", "siwc":
	default:
		return errors.New("-chatgpt-profile must be codex, codex-fedramp, or siwc")
	}
	if p.AuthSource != "" || p.AuthMode != "" || p.AuthHeader != "" ||
		p.AuthSourceTTL != 0 || p.explicitProviderFlag("auth-source-timeout") {
		return errors.New("-chatgpt-profile supplies authentication and cannot be combined with -auth-* options")
	}
	if p.TranscodeAuth != "" || p.TranscodeAuthHeader != "" ||
		(p.TranscodeAuthSource != "" && p.TranscodeAuthSource != "provider") {
		return errors.New("-chatgpt-profile requires subscription authentication for transcoded routes")
	}
	if p.ChatGPTLogin != "" && p.ChatGPTLogin != "pkce" && p.ChatGPTLogin != "device" {
		return errors.New("-chatgpt-login must be pkce or device")
	}
	if p.ChatGPTCallback != "" && p.ChatGPTLogin != "pkce" {
		return errors.New("-chatgpt-callback requires -chatgpt-login pkce")
	}
	if p.ChatGPTTransport != "" && p.ChatGPTTransport != "sse" && p.ChatGPTTransport != "websocket" {
		return errors.New("-chatgpt-transport must be sse or websocket")
	}
	if p.ChatGPTProfile == "siwc" && p.ChatGPTTransport == "websocket" {
		return errors.New("-chatgpt-transport websocket requires a Codex profile")
	}
	if p.ChatGPTGatewayHeader != "" {
		if p.ChatGPTProfile == "siwc" {
			return errors.New("-chatgpt-gateway-inference-header requires a Codex profile")
		}
		if p.ChatGPTCredentialFile != "" || p.ChatGPTSharedCodex {
			return errors.New("-chatgpt-gateway-inference-header cannot be combined with -chatgpt-credentials or -chatgpt-shared-codex")
		}
		if p.ChatGPTLogin != "" {
			return errors.New("-chatgpt-gateway-inference-header cannot be combined with -chatgpt-login: a gateway mount holds no stored credential to log in to")
		}
	}
	if p.ChatGPTProfile != "siwc" && p.ChatGPTHostIDFile != "" {
		return errors.New("-chatgpt-host-id-file requires -chatgpt-profile siwc")
	}
	_, err := auth.NewChatGPTSource(p.chatGPTConfig())
	return err
}

func (p *Provider) newChatGPTSource() (*auth.ChatGPTSource, error) {
	cfg := p.chatGPTConfig()
	if p.ChatGPTOAuthCA != "" {
		pem, err := rcclient.DecodeMaterial(p.ChatGPTOAuthCA)
		if err != nil {
			return nil, fmt.Errorf("-chatgpt-oauth-ca: %w", err)
		}
		pool := x509.NewCertPool()
		if !pool.AppendCertsFromPEM(pem) {
			return nil, errors.New("-chatgpt-oauth-ca: no certificate found")
		}
		cfg.HTTPClient = &http.Client{
			Transport: &http.Transport{
				ForceAttemptHTTP2: true,
				TLSClientConfig:   &tls.Config{RootCAs: pool, MinVersion: tls.VersionTLS12},
			},
		}
	}
	return auth.NewChatGPTSource(cfg)
}

func (p *Provider) buildChatGPTAuth() error {
	if p.ChatGPTLogin != "" {
		return errors.New("-chatgpt-login is a login-only operation")
	}
	if p.upstream.Scheme != "https" || p.upstream.User != nil || p.upstream.Fragment != "" ||
		p.UpstreamInsecure {
		return errors.New("-chatgpt-profile requires a verified HTTPS upstream without URL credentials or fragment")
	}
	source, err := p.newChatGPTSource()
	if err != nil {
		return err
	}
	p.authPolicy = &auth.AuthPolicy{Mode: auth.AuthBearer, Secret: source}
	return p.authPolicy.Validate()
}

// validateChatGPTCredential reads (and may refresh) the subscription credential
// only after every route and flag has been validated, so a rejected
// configuration never rotates or writes credentials as a side effect.
func (p *Provider) validateChatGPTCredential() error {
	if p.ChatGPTProfile == "" || p.ChatGPTGatewayHeader != "" {
		// Gateway mode carries one caller credential per request.
		return nil
	}
	source, ok := p.authPolicy.Secret.(*auth.ChatGPTSource)
	if !ok {
		return errors.New("ChatGPT subscription authentication was not resolved")
	}
	if _, err := source.Snapshot(context.Background()); err != nil {
		return fmt.Errorf("ChatGPT subscription credentials: %w", err)
	}
	return nil
}

// resolveChatGPTSubscription verifies the subscription credential and applies
// the capabilities its model catalog reports.
func (p *Provider) resolveChatGPTSubscription(ctx context.Context) error {
	if err := p.validateChatGPTCredential(); err != nil {
		return err
	}
	if err := p.fetchChatGPTCatalog(ctx); err != nil {
		return err
	}
	for i := range p.transcodeMappings {
		p.transcodeMappings[i].Mapping.SubscriptionLiteModels = p.chatGPTLiteModels
	}
	return nil
}

// LoginChatGPT handles a login-only invocation without opening proxy listeners
// or constructing the provider's admission state.
func (c *Config) LoginChatGPT(ctx context.Context, output io.Writer) (bool, error) {
	for _, p := range c.Providers {
		if p.ChatGPTLogin == "" {
			continue
		}
		if len(c.Providers) != 1 {
			return true, errors.New("-chatgpt-login requires exactly one provider")
		}
		if err := p.validateChatGPT(); err != nil {
			return true, err
		}
		source, err := p.newChatGPTSource()
		if err != nil {
			return true, err
		}
		if p.ChatGPTLogin == "device" {
			return true, source.LoginDevice(ctx, func(verificationURL, userCode string) error {
				_, err := fmt.Fprintf(output, "Open %s and enter code %s\n", verificationURL, userCode)
				return err
			})
		}
		return true, source.LoginPKCE(ctx, p.ChatGPTCallback, func(authorizationURL string) error {
			_, err := fmt.Fprintf(output, "Open %s to sign in\n", authorizationURL)
			return err
		})
	}
	return false, nil
}
