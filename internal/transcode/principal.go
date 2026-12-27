package transcode

import (
	"context"
	"net/http"
)

// PrincipalResolver resolves the caller's identity before admission. It is
// implemented by the configured mode (JWT, trusted header, or mTLS) and
// installed by the proxy's principal gate; a nil resolver leaves the
// in-handler derivation (inbound credential or shared route principal).
type PrincipalResolver interface {
	// Resolve returns the canonical principal for the request, or a
	// *PrincipalAuthError when the caller cannot be authenticated.
	Resolve(ctx context.Context, r *http.Request) (string, error)
	// Close releases resources (for example a JWKS refresh loop).
	Close() error
}

// principalContextKey carries a verified principal from the gate to the
// exchange without exposing it on the request headers.
type principalContextKey struct{}

// WithPrincipal returns a context carrying the verified principal.
func WithPrincipal(ctx context.Context, principal string) context.Context {
	return context.WithValue(ctx, principalContextKey{}, principal)
}

// PrincipalFromContext returns the verified principal, or "" when no
// principal resolver ran.
func PrincipalFromContext(ctx context.Context) string {
	if ctx == nil {
		return ""
	}
	principal, _ := ctx.Value(principalContextKey{}).(string)
	return principal
}

// PrincipalModeNamer is implemented by a resolver that reports its metric
// label: jwt, trusted_header, or mtls.
type PrincipalModeNamer interface {
	PrincipalMode() string
}

// PrincipalHeader is implemented by a resolver that consumes one request
// header. The gate deletes that header before admission unless the route
// forwards the inbound credential and the resolver says the header is itself
// that credential.
type PrincipalHeader interface {
	// ConsumedHeader is the header name the resolver read.
	ConsumedHeader() string
	// KeepsForwardedHeader reports whether the header must survive when the
	// route forwards the client's own credential upstream.
	KeepsForwardedHeader() bool
}

// PrincipalAuthError is a caller-fault refusal from the principal gate. It
// carries the exact HTTP status and the dialect error fields so the gate can
// render it through the same dialect error renderer as every other refusal.
type PrincipalAuthError struct {
	Status  int
	Type    string
	Code    string
	Message string
	// Reason is the closed metric label (missing, invalid_token, expired,
	// bad_alg, bad_claim, untrusted_proxy, missing_cert, ambiguous_identity).
	Reason string
}

// Error implements error.
func (e *PrincipalAuthError) Error() string {
	if e == nil {
		return "principal authentication failed"
	}
	return e.Message
}
