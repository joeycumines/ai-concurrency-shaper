package auth

import (
	"context"
	"fmt"
	"net/http"
	"strings"
)

type subscriptionCredentialKey struct{}

type subscriptionCredential struct {
	source *ChatGPTSource
	value  ChatGPTCredential
}

// WithSubscriptionCredential pins the authentication snapshot used to authorize
// a converted request's reasoning scope.
func WithSubscriptionCredential(ctx context.Context, source *ChatGPTSource, credential ChatGPTCredential) context.Context {
	if routing, ok := SubscriptionRoutingFromContext(ctx); ok {
		routing.Revision = credential.Revision
		ctx = WithSubscriptionRouting(ctx, routing)
	}
	return context.WithValue(ctx, subscriptionCredentialKey{}, subscriptionCredential{source, credential})
}

func SubscriptionCredential(ctx context.Context, source *ChatGPTSource) (ChatGPTCredential, bool) {
	v, ok := ctx.Value(subscriptionCredentialKey{}).(subscriptionCredential)
	return v.value, ok && v.source == source
}

// GatewayManaged reports whether this mount takes its credential from an
// enterprise gateway per request instead of a stored grant.
func (s *ChatGPTSource) GatewayManaged() bool { return s.cfg.GatewayInferenceHeader != "" }

// GatewayInbound derives the caller credential an enterprise gateway delivered
// in the configured inference header. The second result reports whether gateway
// mode is configured at all. The gateway is the trust boundary: the token's
// claims are read for account scoping, never as authorization.
func (s *ChatGPTSource) GatewayInbound(req *http.Request) (ChatGPTCredential, bool, error) {
	name := s.cfg.GatewayInferenceHeader
	if name == "" {
		return ChatGPTCredential{}, false, nil
	}
	value := strings.TrimSpace(req.Header.Get(name))
	scheme, token, ok := strings.Cut(value, " ")
	if !ok || !strings.EqualFold(scheme, "Bearer") || strings.TrimSpace(token) == "" {
		return ChatGPTCredential{}, true, fmt.Errorf("missing %s inference credential", name)
	}
	credential, err := s.identity(chatGPTTokens{AccessToken: strings.TrimSpace(token)})
	if err != nil {
		return ChatGPTCredential{}, true, err
	}
	return credential, true, nil
}

// ExchangeCredential is the one subscription identity an exchange uses: the
// caller's gateway-delivered credential when gateway mode is configured,
// otherwise the mount's stored snapshot.
func (s *ChatGPTSource) ExchangeCredential(ctx context.Context, req *http.Request) (ChatGPTCredential, error) {
	if credential, gateway, err := s.GatewayInbound(req); gateway {
		return credential, err
	}
	return s.Snapshot(ctx)
}

// stripSubscriptionRequestHeaders removes every inbound credential and
// gateway-managed header from a subscription request. It runs on the success
// and failure paths alike so a gateway inference token or cookie never survives
// an authentication error.
func stripSubscriptionRequestHeaders(h http.Header, gateway string) {
	StripCredentials(h)
	for _, name := range []string{"Authorization", "ChatGPT-Account-Id", "X-Inference-Authorization", "Cookie", "OpenAI-Organization", "OpenAI-Project", "X-OpenAI-Fedramp", "X-OpenAI-Internal-Codex-Residency", "X-OpenAI-Account-Routing-Override", "X-OpenAI-Internal-Codex-Responses-Lite"} {
		h.Del(name)
	}
	if gateway != "" {
		h.Del(gateway)
	}
}

// ApplySubscriptionAuthentication installs the exact credential associated with
// the exchange, or acquires a snapshot for an unconverted request.
func ApplySubscriptionAuthentication(ctx context.Context, req *http.Request, source *ChatGPTSource) error {
	credential, ok := SubscriptionCredential(ctx, source)
	if !ok {
		var err error
		credential, err = source.ExchangeCredential(ctx, req)
		stripSubscriptionRequestHeaders(req.Header, source.cfg.GatewayInferenceHeader)
		if err != nil {
			return err
		}
	} else {
		stripSubscriptionRequestHeaders(req.Header, source.cfg.GatewayInferenceHeader)
	}
	req.Header.Set("Authorization", "Bearer "+credential.AccessToken)
	if source.cfg.Profile == ChatGPTCodex {
		if credential.AccountID != "" {
			req.Header.Set("ChatGPT-Account-Id", credential.AccountID)
		}
		if credential.FedRAMP {
			req.Header.Set("X-OpenAI-Fedramp", "true")
		}
	}
	*req = *req.WithContext(WithSubscriptionCredential(req.Context(), source, credential))
	AttachReauthentication(req, source, credential.AccessToken, "Authorization", "Bearer ")
	return nil
}
