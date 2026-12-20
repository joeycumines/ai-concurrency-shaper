package auth

import (
	"context"
	"net/http"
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

// ApplySubscriptionAuthentication installs the exact credential associated with
// the exchange, or acquires a snapshot for an unconverted request.
func ApplySubscriptionAuthentication(ctx context.Context, req *http.Request, source *ChatGPTSource) error {
	credential, ok := SubscriptionCredential(ctx, source)
	if !ok {
		var err error
		credential, err = source.Snapshot(ctx)
		if err != nil {
			return err
		}
	}
	for _, name := range []string{"ChatGPT-Account-Id", "X-Inference-Authorization", "Cookie", "OpenAI-Organization", "OpenAI-Project", "X-OpenAI-Fedramp", "X-OpenAI-Internal-Codex-Residency", "X-OpenAI-Account-Routing-Override", "X-OpenAI-Internal-Codex-Responses-Lite"} {
		req.Header.Del(name)
	}
	req.Header.Set("Authorization", "Bearer "+credential.AccessToken)
	if source.cfg.Profile == ChatGPTCodex {
		req.Header.Set("ChatGPT-Account-Id", credential.AccountID)
		if credential.FedRAMP {
			req.Header.Set("X-OpenAI-Fedramp", "true")
		}
	}
	*req = *req.WithContext(WithSubscriptionCredential(req.Context(), source, credential))
	AttachReauthentication(req, source, credential.AccessToken, "Authorization", "Bearer ")
	return nil
}
