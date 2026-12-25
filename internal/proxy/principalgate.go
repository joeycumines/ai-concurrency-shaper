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
	"errors"
	"net/http"

	"github.com/joeycumines/ai-concurrency-shaper/internal/journal"
	"github.com/joeycumines/ai-concurrency-shaper/internal/transcode"
)

// principalRoute is what the principal gate needs to know about the matched
// route: the client dialect its refusal speaks, and whether the target
// forwards the client's own credential upstream.
type principalRoute struct {
	client          transcode.ClientProtocol
	forwardsInbound bool
}

// applyPrincipalGate verifies the caller's identity before admission on every
// POST to this provider's transcoded or native routes. It runs before the
// breaker peek, the queue-depth check, body reading, queue-comment
// eligibility, and slot acquisition, so a refusal consumes no queue or
// breaker state. On success it deletes the header it verified (except a JWT
// in Authorization that is itself the forwarded upstream credential) and
// stores the principal in the request context for the exchange.
//
// A request the gate does not verify passes through, but still loses a
// dedicated principal header: the credential is addressed to this proxy, and no
// upstream may receive it. Authorization stays there, because on a passed
// through request it is the client's own upstream credential.
func (p *Proxy) applyPrincipalGate(w http.ResponseWriter, r *http.Request, entry *journal.Entry) (*http.Request, bool) {
	if p.principalResolver == nil {
		return r, true
	}
	var route principalRoute
	gated := r.Method == http.MethodPost
	if gated {
		route, gated = p.principalRouteFor(r)
	}
	if !gated {
		p.deletePrincipalHeader(r, entry, true)
		return r, true
	}
	principal, err := p.principalResolver.Resolve(r.Context(), r)
	if err != nil {
		p.writePrincipalRefusal(w, route.client, err)
		return r, false
	}
	p.deletePrincipalHeader(r, entry, route.forwardsInbound)
	return r.WithContext(transcode.WithPrincipal(r.Context(), principal)), true
}

// deletePrincipalHeader removes the header the resolver consumes from the
// request and from its journal entry, which cloned the headers before the gate.
// forwarded reports that the request carries the client's own credential
// upstream, which a resolver sharing that header must leave in place.
func (p *Proxy) deletePrincipalHeader(r *http.Request, entry *journal.Entry, forwarded bool) {
	header, ok := p.principalResolver.(transcode.PrincipalHeader)
	if !ok {
		return
	}
	name := header.ConsumedHeader()
	if name == "" || (forwarded && header.KeepsForwardedHeader()) {
		return
	}
	r.Header.Del(name)
	if entry != nil {
		entry.RequestHeaders.Del(name)
	}
}

// principalRouteFor resolves the request's route target to the gate's view:
// its client dialect and whether it forwards the inbound credential.
func (p *Proxy) principalRouteFor(r *http.Request) (principalRoute, bool) {
	nr, handler := p.lookupRouteTargets(r)
	if handler != nil {
		switch h := handler.(type) {
		case *transcode.TranscodeHandler:
			return principalRoute{client: h.ClientProtocol(), forwardsInbound: h.ForwardsInbound()}, true
		case *multiTranscodeDispatcher:
			route := principalRoute{client: h.client}
			for _, target := range h.targets {
				route.forwardsInbound = route.forwardsInbound || target.forwardsInbound
			}
			return route, true
		}
	}
	if nr != nil {
		// A native route applies the provider auth policy, which never carries
		// the transcode inbound-forwarding mode: the verified JWT header is
		// consumed, not forwarded.
		switch nr.Protocol {
		case transcode.NativeResponses:
			return principalRoute{client: transcode.ClientResponses}, true
		case transcode.NativeMessages:
			return principalRoute{client: transcode.ClientMessages}, true
		case transcode.NativeGemini:
			return principalRoute{client: transcode.ClientGemini}, true
		case transcode.NativeInteractions:
			return principalRoute{client: transcode.ClientInteractions}, true
		case transcode.NativeChat:
			return principalRoute{client: transcode.ClientChat}, true
		}
	}
	return principalRoute{}, false
}

// writePrincipalRefusal renders a principal refusal in the route's client
// dialect. It is a caller-fault refusal (401/403/400), breaker-neutral and
// outside the queue: the observed status is journaled and counted by the
// exchange finalizer like any other response.
func (p *Proxy) writePrincipalRefusal(w http.ResponseWriter, client transcode.ClientProtocol, err error) {
	authErr, ok := errors.AsType[*transcode.PrincipalAuthError](err)
	if !ok {
		authErr = &transcode.PrincipalAuthError{
			Status:  http.StatusInternalServerError,
			Type:    "api_error",
			Message: "principal resolution failed",
		}
	}
	mode := "unknown"
	if namer, ok := p.principalResolver.(transcode.PrincipalModeNamer); ok {
		mode = namer.PrincipalMode()
	}
	reason := authErr.Reason
	if reason == "" {
		reason = "invalid_token"
	}
	if p.m != nil {
		p.m.IncPrincipalAuthRejection(mode, reason)
	}
	_ = transcode.WriteDialectHTTPError(w, client, transcode.CanonicalAPIError{
		Status:  authErr.Status,
		Type:    authErr.Type,
		Code:    authErr.Code,
		Message: authErr.Message,
	})
}
