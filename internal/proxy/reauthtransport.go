// Copyright (C) 2026 Joseph Cumines
//
// This program is free software: you can redistribute it and/or modify
// it under the terms of the GNU General Public License as published by
// the Free Software Foundation, either version 3 of the License, or
// (at your option) any later version.
//
// This program is distributed in the hope that it will be useful,
// but WITHOUT ANY WARRANTY; without even the implied warranty of
// MERCHANTABILITY or FITNESS FOR A PARTICULAR PURPOSE.  See the
// GNU General Public License for more details.
//
// You should have received a copy of the GNU General Public License
// along with this program.  If not, see <https://www.gnu.org/licenses/>.

package proxy

import (
	"bytes"
	"encoding/json"
	"io"
	"net/http"
	"strings"
	"time"

	"github.com/joeycumines/ai-concurrency-shaper/internal/auth"
	"github.com/joeycumines/ai-concurrency-shaper/internal/circuitbreaker"
	"github.com/joeycumines/ai-concurrency-shaper/internal/transcode"
)

// reauthTransport recovers from an upstream rejection of a rotating
// credential. A request whose credential came from an
// auth.DynamicSecretSource (marked via auth.AttachReauthentication) that is
// answered 401, or 403 without rate-limit signals, invalidates the
// credential; when the body can be replayed and the source yields a
// different value, the request is re-sent exactly once with it. Every
// attempt is sent with the source's current value, so retries after a
// refresh carry the fresh credential.
//
// Requests without the marker (static env:/file: credentials, inbound
// forwarding, no auth) pass through untouched, so their retry behavior is
// exactly that of the surrounding retry transport.
type reauthTransport struct {
	inner http.RoundTripper
}

func (t *reauthTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	reauth, ok := auth.ReauthenticationFromContext(req.Context())
	if !ok {
		return t.inner.RoundTrip(req)
	}
	if source, ok := reauth.Source.(*auth.ChatGPTSource); ok {
		return t.roundTripSubscription(req, source, reauth)
	}

	// The retry layer re-sends the same request on every attempt, carrying
	// the credential applied when it was built. Each attempt is sent with
	// the source's current value instead, so an attempt after a refresh
	// never repeats a credential the upstream already rejected.
	send, used := req, reauth.Secret
	if current, err := reauth.Source.Secret(req.Context()); err == nil {
		if current = strings.TrimSpace(current); current != "" && current != used {
			send = req.Clone(req.Context())
			reauth.Apply(send.Header, current)
			used = current
		}
	}

	resp, err := t.inner.RoundTrip(send)
	if err != nil || resp == nil || !credentialRejected(resp) {
		return resp, err
	}
	reauth.Source.Invalidate(used)

	replayable := req.Body == nil || req.Body == http.NoBody || req.GetBody != nil
	if !replayable {
		return resp, nil
	}
	// Only this refused request waits for the replacement; whether other
	// callers wait as well is the source's policy.
	fresh, serr := reauth.Source.Reacquire(req.Context(), used)
	fresh = strings.TrimSpace(fresh)
	if serr != nil || fresh == "" || fresh == used {
		// No different credential to try (the refresh is rate-limited,
		// failed, or returned the same value): the rejection stands.
		return resp, nil
	}

	resend := req.Clone(req.Context())
	if req.GetBody != nil {
		body, berr := req.GetBody()
		if berr != nil {
			return resp, nil
		}
		resend.Body = body
	}
	reauth.Apply(resend.Header, fresh)

	// The resend is a NEW attempt: whatever attempt marker an earlier attempt
	// set must not make a local failure of THIS resend (e.g. a signer error
	// inside the inner chain) look like an upstream transport error. Clear the
	// marker before the resend enters the chain; attemptMarkingTransport sets
	// it again only if this attempt actually reaches the base transport.
	if state := upstreamAttemptStateFromContext(resend.Context()); state != nil {
		state.started.Store(false)
	}

	// Closed without draining: reading the rejected body could block on a
	// slow upstream, and this path is rare enough that losing the
	// connection for reuse costs nothing.
	if resp.Body != nil {
		_ = resp.Body.Close()
	}
	return t.inner.RoundTrip(resend)
}

func (t *reauthTransport) roundTripSubscription(req *http.Request, source *auth.ChatGPTSource, reauth auth.Reauthentication) (*http.Response, error) {
	credential, ok := auth.SubscriptionCredential(req.Context(), source)
	if !ok {
		return t.inner.RoundTrip(req)
	}
	// A retry after another exchange refreshed the grant must not resend the
	// old token. The source validates that the owner is unchanged. A
	// gateway-managed mount has no stored grant: its credential is the one
	// already pinned for this exchange.
	current := credential
	if !source.GatewayManaged() {
		// A snapshot failure is a local credential-source condition, not an
		// upstream one: returning it here would be retried as a transport
		// error and fed to the circuit breaker, violating the admission
		// invariant that only definitive upstream outcomes count. The pinned
		// credential is the best available (exactly the generic path's
		// policy), and an upstream rejection still takes the refresh path
		// below.
		if snapshot, err := source.Snapshot(req.Context()); err == nil {
			current = snapshot
		}
	}
	send := req.Clone(auth.WithSubscriptionCredential(req.Context(), source, current))
	reauth.Apply(send.Header, current.AccessToken)
	resp, err := t.inner.RoundTrip(send)
	if err != nil || resp == nil || transcode.CommittedStreamFromContext(req.Context()) || !subscriptionCredentialRejected(resp) {
		return resp, err
	}
	if req.Body != nil && req.Body != http.NoBody && req.GetBody == nil {
		return resp, nil
	}
	fresh, err := source.Refresh(req.Context(), current)
	if err != nil || fresh.AccessToken == current.AccessToken ||
		fresh.AccountID != credential.AccountID || fresh.UserID != credential.UserID {
		return resp, nil
	}
	resend := req.Clone(auth.WithSubscriptionCredential(req.Context(), source, fresh))
	if req.GetBody != nil {
		body, err := req.GetBody()
		if err != nil {
			return resp, nil
		}
		resend.Body = body
	}
	reauth.Apply(resend.Header, fresh.AccessToken)
	if state := upstreamAttemptStateFromContext(resend.Context()); state != nil {
		state.started.Store(false)
	}
	if resp.Body != nil {
		_ = resp.Body.Close() // Discard the refused attempt before resending.
	}
	return t.inner.RoundTrip(resend)
}

// subscriptionResponseBody preserves the inspected response prefix for the
// regular error-conversion path when refresh is not appropriate or fails.
type subscriptionResponseBody struct {
	io.Reader
	io.Closer
}

func subscriptionCredentialRejected(resp *http.Response) bool {
	if resp.StatusCode != http.StatusUnauthorized || resp.Body == nil {
		return false
	}
	const maxErrorBytes = 64 << 10
	body := resp.Body
	prefix, err := io.ReadAll(io.LimitReader(body, maxErrorBytes+1))
	resp.Body = subscriptionResponseBody{Reader: io.MultiReader(bytes.NewReader(prefix), body), Closer: body}
	if err != nil || len(prefix) > maxErrorBytes {
		return false
	}
	var failure struct {
		Detail string `json:"detail"`
		Error  struct {
			Code string `json:"code"`
		} `json:"error"`
	}
	if json.Unmarshal(prefix, &failure) != nil {
		return false
	}
	return failure.Detail == "Unauthorized" || failure.Error.Code == "token_expired" || failure.Error.Code == "invalid_token"
}

// Unwrap exposes the inner transport to the retry/breaker detection walk.
func (t *reauthTransport) Unwrap() http.RoundTripper {
	if t == nil {
		return nil
	}
	return t.inner
}

// credentialRejected reports whether resp rejects the request's credential:
// any 401, or a 403 that is not a rate-limit ban (a 403 carrying
// Retry-After or rate-limit headers is the circuit breaker's temporary-ban
// signal, not an authentication failure).
func credentialRejected(resp *http.Response) bool {
	switch resp.StatusCode {
	case http.StatusUnauthorized:
		return true
	case http.StatusForbidden:
		now := time.Now()
		return !circuitbreaker.IsTemporaryBanResponse(resp.Header, now, now)
	default:
		return false
	}
}
