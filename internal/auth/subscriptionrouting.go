package auth

import "context"

// SubscriptionRouting identifies one authenticated subscription conversation and
// logical turn. It contains opaque identifiers used only to restrict upstream
// transport reuse. WebSocket must be explicitly enabled by provider policy.
type SubscriptionRouting struct {
	Scope, Session, Thread, Turn, Revision string
	WebSocket                              bool
}

type subscriptionRoutingKey struct{}

func WithSubscriptionRouting(ctx context.Context, routing SubscriptionRouting) context.Context {
	return context.WithValue(ctx, subscriptionRoutingKey{}, routing)
}

func SubscriptionRoutingFromContext(ctx context.Context) (SubscriptionRouting, bool) {
	routing, ok := ctx.Value(subscriptionRoutingKey{}).(SubscriptionRouting)
	return routing, ok
}
