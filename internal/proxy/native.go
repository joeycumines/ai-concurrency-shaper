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
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"net/http"
	"strconv"
	"strings"

	"github.com/joeycumines/ai-concurrency-shaper/internal/transcode"
)

// NativeRoute declares one natively served client route: the request
// document's model identifier is rewritten per the model map and the
// document is otherwise forwarded verbatim through the transparent engine
// (limiter, retry, breaker, metrics, journal). It is not transcoding: no
// canonical IR is involved, so the transcoding direction rules do not apply
// and chat is a legal native protocol. A request whose model resolves
// without a known Via dialect falls through untouched; a known model on the
// wrong dialect fails closed locally.
type NativeRoute struct {
	RouteKey transcode.RouteKey
	Protocol transcode.NativeProtocol

	// Provider scopes derived conversation keys to the mount. Stamped
	// from the provider's effective name at resolve time.
	Provider string

	// ModelMap resolves surrogates to wire models and carries each
	// mapping's Via dialect. Entries without Via never serve natively.
	ModelMap transcode.ModelMap

	// BodyLimits bounds request/response bodies on this route. Zero
	// values fall back to the proxy defaults.
	BodyLimits transcode.BodyLimits

	// TruncateEnums opts this route into oversized tool-schema enum
	// truncation: a natively served request whose tool enum trips BOTH
	// arms of the OpenAI-side size limit (more than 250 values and a
	// combined string length over 15000 characters) has the enum
	// truncated to the longest in-limit prefix, splicing only the schema
	// span so every other byte is preserved. Off by default: the native
	// contract stays byte-identical and the upstream's own verdict is
	// authoritative. When on, LossPolicy gates the narrowing — a denied
	// feature refuses the exchange locally, and every truncation is
	// logged as one native request loss line.
	TruncateEnums bool

	// LossPolicy gates the opt-in enum truncation above. It is required
	// (non-nil Allowed map) whenever TruncateEnums is set, so the gate
	// can never silently default to deny-all or allow-all by accident.
	LossPolicy transcode.LossPolicy
}

// Validate checks the route shape so a misconfigured native route fails at
// startup, never on the first request.
func (r NativeRoute) Validate() error {
	if r.TruncateEnums && r.LossPolicy.Allowed == nil {
		return fmt.Errorf(
			"native route %s %s: enum truncation requires a loss policy; configure one so the narrowing is gated, never silent",
			r.RouteKey.Method, r.RouteKey.Path,
		)
	}
	if r.RouteKey.Method != http.MethodPost {
		return fmt.Errorf(
			"native serving is supported only for POST create routes, got %s %s",
			r.RouteKey.Method,
			r.RouteKey.Path,
		)
	}
	switch r.Protocol {
	case transcode.NativeResponses, transcode.NativeMessages, transcode.NativeChat, transcode.NativeInteractions:
		if strings.ContainsAny(r.RouteKey.Path, "{}") {
			return fmt.Errorf(
				"native route %s %s: route path %q contains a template placeholder; only gemini routes accept {model}",
				r.RouteKey.Method, r.RouteKey.Path, r.RouteKey.Path,
			)
		}
	case transcode.NativeGemini:
		// A Gemini client route is the canonical template of the JSON
		// operation; the stream operation shares the route key, and the
		// matcher in transcode/geminiroute.go is the only parser.
		if _, err := transcode.ParseGeminiClientRoutePath(r.RouteKey.Path); err != nil {
			return err
		}
	default:
		return fmt.Errorf("unknown native protocol %q (want responses, messages, chat, gemini, or interactions)", r.Protocol)
	}
	if len(r.ModelMap.Exact) == 0 &&
		(!r.ModelMap.AllowIdentity || r.ModelMap.RequireExplicitMap) {
		return fmt.Errorf(
			"native route %s %s: model map: no model-resolution policy; enable identity fallback or configure explicit model mappings",
			r.RouteKey.Method,
			r.RouteKey.Path,
		)
	}
	// A mapping's Via is the dialect this route decides against, so a value
	// outside the closed vocabulary could never match a route's Protocol and
	// would leave every request for that model failing closed at request
	// time. The configured paths cannot produce one, so this is defence in
	// depth for a library caller.
	for clientModel, m := range r.ModelMap.Exact {
		switch m.Via {
		case "", transcode.NativeResponses, transcode.NativeMessages, transcode.NativeChat, transcode.NativeGemini, transcode.NativeInteractions:
		default:
			return fmt.Errorf(
				"native route %s %s: model %q declares unknown native dialect %q (want responses, messages, chat, gemini, or interactions)",
				r.RouteKey.Method, r.RouteKey.Path, clientModel, m.Via,
			)
		}
		// On a Gemini route the wire model becomes a path segment, so it must
		// be a bare model id: a "/", ":", "?", "#", or "models/" prefix would
		// corrupt the rewritten action path. The same rule the transcoded
		// Gemini upstream enforces per request (BuildGeminiURL) is enforced
		// here at startup.
		if r.Protocol == transcode.NativeGemini && m.Via == transcode.NativeGemini &&
			!transcode.ValidCatalogIdent(m.UpstreamModel) {
			return fmt.Errorf(
				"native route %s %s: gemini model %q maps to upstream model %q, which is not a bare model id such as gemini-2.5-pro (no models/ prefix, no '/' or ':')",
				r.RouteKey.Method, r.RouteKey.Path, clientModel, m.UpstreamModel,
			)
		}
	}
	return nil
}

// NativeOption configures natively served routes.
type NativeOption struct {
	routes []NativeRoute
}

// WithNativeRoutes returns an option that registers natively served routes.
func WithNativeRoutes(routes ...NativeRoute) *NativeOption {
	return &NativeOption{routes: routes}
}

func (o *NativeOption) applyProxyOption(cfg *proxyConfig) error {
	for i := range o.routes {
		if err := o.routes[i].Validate(); err != nil {
			return fmt.Errorf("proxy: invalid native route: %w", err)
		}
	}
	cfg.nativeRoutes = append(cfg.nativeRoutes, o.routes...)
	return nil
}

var _ Option = (*NativeOption)(nil)

// nativeAlias carries the model rewrite applied to a natively served
// request so the response path can restore the client-facing alias. It
// also carries the conversation key for first-party header emission
// downstream in the rewrite hook.
type nativeAlias struct {
	surrogate string
	wire      string
	protocol  transcode.NativeProtocol
	// respCap bounds the response body inspected for the alias restore.
	respCap int64
	// convKey is the stable conversation key the rewrite hook should prefer:
	// derived from the request document (model plus first user text) when it
	// carries user text, else from the client address. It is never empty,
	// so the hook's empty-check is a no-op kept for defence in depth.
	convKey string
}

type nativeAliasKey struct{}

// withNativeAlias stores the alias on the request context.
func withNativeAlias(ctx context.Context, alias nativeAlias) context.Context {
	return context.WithValue(ctx, nativeAliasKey{}, alias)
}

// nativeAliasFromContext returns the alias stored on the request context.
func nativeAliasFromContext(ctx context.Context) (nativeAlias, bool) {
	alias, ok := ctx.Value(nativeAliasKey{}).(nativeAlias)
	return alias, ok
}

type nativeMissInfo struct {
	clientModel string
	via         transcode.NativeProtocol
	// nativeProtocol is the dialect of the native route that missed: a miss
	// proves the path already carries its one native route, which decides
	// what remedy a later refusal can truthfully advise.
	nativeProtocol transcode.NativeProtocol
}

type nativeMissKey struct{}

func withNativeMiss(ctx context.Context, info nativeMissInfo) context.Context {
	return context.WithValue(ctx, nativeMissKey{}, info)
}

func nativeMissFromContext(ctx context.Context) (nativeMissInfo, bool) {
	info, ok := ctx.Value(nativeMissKey{}).(nativeMissInfo)
	return info, ok
}

// lookupNativeRouteKey returns the native route for an already-built key.
// The key is built once per request and shared with the transcode lookup so
// the hot path pays route-key construction (method normalization plus full
// path canonicalization) at most once.
func (p *Proxy) lookupNativeRouteKey(key transcode.RouteKey) *NativeRoute {
	if len(p.nativeRoutes) == 0 {
		return nil
	}
	return p.nativeRouteMap[key]
}

// nativeAction is the disposition of a natively routed request.
type nativeAction int

const (
	// nativeMiss means the request is not native for its model: the
	// caller falls through to the transcode lookup.
	nativeMiss nativeAction = iota
	// nativeServe means the returned request carries the rewritten body
	// and alias context: the caller serves it with the transparent engine.
	nativeServe
	// nativeError means a local dialect error was already written: the
	// caller must stop.
	nativeError
)

// nativeRouteAction validates a natively served request and rewrites its
// model identifier from surrogate to wire. An unknown Via dialect is a
// miss (fall through with the body intact); a known model on the wrong
// dialect fails closed with a local dialect error; every other failure is
// likewise local.
//
// The framing checks (upgrade, content-encoding, body size) run BEFORE the
// model is resolved, so a request carrying any of them is refused locally
// even for a model that would have taken the miss branch and been forwarded
// verbatim. That is deliberate and matches how a transcoded route behaves —
// these are requests the native engine cannot represent at all — but it does
// mean transparency is not unconditional for those three shapes.
func (p *Proxy) nativeRouteAction(w http.ResponseWriter, r *http.Request, nr *NativeRoute) (*http.Request, nativeAction) {
	if isNativeUpgrade(r) {
		writeNativeDialectError(w, r, nr.Protocol, http.StatusBadRequest,
			"upgrade requests are not supported on natively served routes")
		return r, nativeError
	}
	if enc := r.Header.Get("Content-Encoding"); enc != "" &&
		!strings.EqualFold(strings.TrimSpace(enc), "identity") {
		writeNativeDialectError(w, r, nr.Protocol, http.StatusUnsupportedMediaType,
			"content-encoding is not supported on natively served routes")
		return r, nativeError
	}
	// A credential in the query string is refused before the body is read:
	// the URL is journaled and logged, so a query credential must never pass.
	// The scan runs over the raw query (HasQueryCredential case-folds names
	// and also sees pairs that url.ParseQuery would silently drop).
	if (nr.Protocol == transcode.NativeGemini || nr.Protocol == transcode.NativeInteractions) && transcode.HasQueryCredential(r.URL.RawQuery) {
		writeNativeDialectError(w, r, nr.Protocol, http.StatusBadRequest,
			"API keys must not be sent in the query string; use the X-Goog-Api-Key header")
		return r, nativeError
	}
	limits := nr.BodyLimits.WithDefaults()
	if r.Body == nil {
		writeNativeDialectError(w, r, nr.Protocol, http.StatusBadRequest, "missing request body")
		return r, nativeError
	}
	body, err := io.ReadAll(io.LimitReader(r.Body, limits.AcceptedRequestBytes+1))
	_ = r.Body.Close()
	if err != nil {
		// Bounded for the same reason as the decode failure below: the text
		// originates in the transport and need not be free of request bytes.
		writeNativeDialectError(w, r, nr.Protocol, http.StatusBadRequest,
			transcode.BoundErrorMessage("read request body: "+err.Error(), limits.ErrorMessageBytes))
		return r, nativeError
	}
	if int64(len(body)) > limits.AcceptedRequestBytes {
		writeNativeDialectError(w, r, nr.Protocol, http.StatusRequestEntityTooLarge, "request body too large")
		return r, nativeError
	}
	// restoreOriginal puts the consumed bytes back so a native miss falls
	// through to transcode/transparent handling with the body intact.
	restoreOriginal := func() *http.Request {
		out := *r
		out.Body = io.NopCloser(bytes.NewReader(body))
		out.GetBody = func() (io.ReadCloser, error) {
			return io.NopCloser(bytes.NewReader(body)), nil
		}
		return &out
	}

	if nr.Protocol == transcode.NativeGemini {
		return p.nativeGeminiServe(w, r, nr, limits, body, restoreOriginal)
	}

	// Structural validation only. A native path converts nothing, so the
	// client contract's feature-coverage rules do not apply: every field
	// the upstream can serve — modeled or not, required or optional —
	// must pass through. The tolerant wire decode still enforces the
	// always-reject structural set (duplicate keys at any depth, trailing
	// values, malformed syntax) because that protects this proxy's own
	// parsing, and it skips unknown envelope fields so documented
	// optional controls (service_tier, cache_control, tools without an
	// explicit strict, ...) reach the upstream that owns them. The
	// dialect's own error is authoritative for anything semantic.
	// Extraction uses the shared TopLevelModel policy so the suite router,
	// this path, and the rewriter below agree on what counts as a readable
	// model field (duplicate keys, non-string values, nested objects).
	clientModel, present, err := transcode.TopLevelModelPresent(body)
	if err != nil {
		// The decode error can quote a key name straight out of the request
		// ("duplicate JSON key %q"), so it is client-controlled text and is
		// bounded like every other client string this path reflects.
		writeNativeDialectError(w, r, nr.Protocol, http.StatusBadRequest,
			transcode.BoundErrorMessage("natively served request: "+err.Error(), limits.ErrorMessageBytes))
		return r, nativeError
	}
	if !present {
		writeNativeDialectError(w, r, nr.Protocol, http.StatusBadRequest, "natively served request: missing model field")
		return r, nativeError
	}
	if clientModel == "" {
		// A present-but-empty model resolves to nothing, like absence — but
		// the message names the empty value so operators can tell omission
		// from an empty string.
		// (TopLevelModelPresent reports a non-string model as an error above,
		// so reaching here with "" means present-but-empty, never
		// type-corrupt.)
		writeNativeDialectError(w, r, nr.Protocol, http.StatusBadRequest, "natively served request: model field must be a non-empty string")
		return r, nativeError
	}

	mapping, err := nr.ModelMap.Resolve(clientModel)
	if err != nil {
		// A client model the native route cannot resolve may still be a
		// profile (or a model mapped only by the transcode mapping on this
		// same route). Native serving converts nothing, so the mapping — not
		// the native route — owns that name; failing closed here would make
		// the documented native-plus-transcode composition unusable for
		// exactly the names the mapping exists to serve.
		if fallback := p.lookupTranscodeHandlerKey(nr.RouteKey); fallback != nil {
			restored := restoreOriginal()
			return restored.WithContext(withNativeMiss(restored.Context(), nativeMissInfo{
				clientModel:    clientModel,
				nativeProtocol: nr.Protocol,
			})), nativeMiss
		}
		writeNativeDialectError(w, r, nr.Protocol, http.StatusBadRequest,
			transcode.BoundErrorMessage("natively served request: "+err.Error(), limits.ErrorMessageBytes))
		return r, nativeError
	}
	if mapping.Via == "" {
		// Unknown native dialect (identity resolution): not native, and
		// there is nothing to say about it — fall through with the body
		// intact, preserving legacy transparent behavior. The miss is
		// stamped with the model name so a multi-target dispatcher on the
		// same route resolves it against its mappings without re-reading
		// and re-parsing the body; the empty Via decides nothing.
		restored := restoreOriginal()
		return restored.WithContext(withNativeMiss(restored.Context(), nativeMissInfo{
			clientModel:    clientModel,
			via:            mapping.Via,
			nativeProtocol: nr.Protocol,
		})), nativeMiss
	}
	// Known model, wrong dialect for this route. When a transcode mapping
	// covers the same client route, fall through so the exchange is served
	// by conversion instead — note the mapping renders whatever upstream
	// protocol it was configured with, which need not be the model's Via
	// dialect; the mapping is the operator's chosen serving mode for this
	// route. Without such a mapping, fail closed locally naming the model's
	// native dialect, because forwarding verbatim would send a surrogate
	// the upstream does not know.
	if mapping.Via != nr.Protocol {
		if fallback := p.lookupTranscodeHandlerKey(nr.RouteKey); fallback != nil {
			restored := restoreOriginal()
			return restored.WithContext(withNativeMiss(restored.Context(), nativeMissInfo{
				clientModel:    clientModel,
				via:            mapping.Via,
				nativeProtocol: nr.Protocol,
			})), nativeMiss
		}
		// The remedy cannot be "add a native route for this path": a client
		// route carries at most one native route, and this one already
		// exists. Name the dialect and the reason instead, so the operator
		// knows the model must be requested on its own path (or served here
		// by a transcode mapping).
		writeNativeDialectError(w, r, nr.Protocol, http.StatusNotFound,
			transcode.BoundErrorMessage(
				fmt.Sprintf("model %q is served natively as %s, not as %s, and no transcode mapping on %s covers the model",
					clientModel, mapping.Via, nr.Protocol, nr.RouteKey.Path),
				limits.ErrorMessageBytes))
		return r, nativeError
	}

	out, ok := rewriteTopLevelModel(body, mapping.UpstreamModel)
	if !ok {
		writeNativeDialectError(w, r, nr.Protocol, http.StatusInternalServerError, "natively served request: internal error")
		return r, nativeError
	}
	out = transcode.ScrubNativeReasoning(nr.Protocol, out)
	var enumReport transcode.ConversionReport
	if nr.TruncateEnums {
		truncated, refused := truncateNativeEnumsOrRefuse(w, r, nr, limits, out, &enumReport)
		if refused {
			return r, nativeError
		}
		out = truncated
	}
	if int64(len(out)) > limits.DecodedRequestBytes {
		writeNativeDialectError(w, r, nr.Protocol, http.StatusRequestEntityTooLarge, "request body too large")
		return r, nativeError
	}
	// The approved-loss line is logged only once the exchange is actually
	// admitted to forwarding: the size gate above can still refuse it.
	if nr.TruncateEnums {
		transcode.LogNativeConversionReport(enumReport, r)
	}

	rewritten := *r
	rewritten.Body = io.NopCloser(bytes.NewReader(out))
	rewritten.GetBody = func() (io.ReadCloser, error) {
		return io.NopCloser(bytes.NewReader(out)), nil
	}
	rewritten.ContentLength = int64(len(out))
	rewritten.TransferEncoding = nil
	convKey := transcode.DeriveClientKey(nr.Provider, r.RemoteAddr)
	if firstText := transcode.FirstUserText(nr.Protocol, body); firstText != "" {
		convKey = transcode.DeriveConversationKey(nr.Provider, clientModel, firstText)
	}
	return rewritten.WithContext(withNativeAlias(rewritten.Context(), nativeAlias{
		surrogate: mapping.ClientResponseModel,
		wire:      mapping.UpstreamModel,
		protocol:  nr.Protocol,
		respCap:   limits.SuccessfulResponseBytes,
		convKey:   convKey,
	})), nativeServe
}

// nativeGeminiServe is the NativeGemini branch of nativeRouteAction. The
// Gemini GenerateContent API carries the model in the request path, so the
// rewrite replaces the model segment of the URL — never the body unless the
// body carries a model member naming the path model — and the document is
// otherwise forwarded byte-identically through the transparent engine.
func (p *Proxy) nativeGeminiServe(
	w http.ResponseWriter,
	r *http.Request,
	nr *NativeRoute,
	limits transcode.BodyLimits,
	body []byte,
	restoreOriginal func() *http.Request,
) (*http.Request, nativeAction) {
	// The route key already matched the template, so the match cannot fail;
	// a direct programmatic caller that bypasses the lookup gets a miss so
	// the request falls through untouched rather than being mis-served.
	match, ok := transcode.MatchGeminiRequestPath(r.Method, r.URL.Path)
	if !ok {
		restored := restoreOriginal()
		return restored.WithContext(withNativeMiss(restored.Context(), nativeMissInfo{
			nativeProtocol: nr.Protocol,
		})), nativeMiss
	}
	// Structural validation only, exactly as on the other native dialects:
	// the always-reject set (duplicate keys, trailing values, malformed
	// syntax) still guards this proxy's own parsing, and unknown fields are
	// forwarded because the upstream owns the dialect contract.
	bodyModel, present, err := transcode.TopLevelModelPresent(body)
	if err != nil {
		writeNativeDialectError(w, r, nr.Protocol, http.StatusBadRequest,
			transcode.BoundErrorMessage("natively served request: "+err.Error(), limits.ErrorMessageBytes))
		return r, nativeError
	}
	// A body model naming the path model is accepted; anything else is a
	// conflict. An empty body model is treated as absent, matching the
	// transcoded Gemini path (geminiBodyModel), so the same request behaves
	// identically whether it is served natively or by conversion.
	if present && bodyModel != "" && bodyModel != match.Model && bodyModel != "models/"+match.Model {
		writeNativeDialectError(w, r, nr.Protocol, http.StatusBadRequest,
			transcode.BoundErrorMessage(
				fmt.Sprintf("body model %q conflicts with path model %q", bodyModel, match.Model),
				limits.ErrorMessageBytes))
		return r, nativeError
	}

	mapping, err := nr.ModelMap.Resolve(match.Model)
	if err != nil {
		if fallback := p.lookupTranscodeHandlerKey(nr.RouteKey); fallback != nil {
			restored := restoreOriginal()
			return restored.WithContext(withNativeMiss(restored.Context(), nativeMissInfo{
				clientModel:    match.Model,
				nativeProtocol: nr.Protocol,
			})), nativeMiss
		}
		writeNativeDialectError(w, r, nr.Protocol, http.StatusBadRequest,
			transcode.BoundErrorMessage("natively served request: "+err.Error(), limits.ErrorMessageBytes))
		return r, nativeError
	}
	if mapping.Via == "" {
		restored := restoreOriginal()
		return restored.WithContext(withNativeMiss(restored.Context(), nativeMissInfo{
			clientModel:    match.Model,
			via:            mapping.Via,
			nativeProtocol: nr.Protocol,
		})), nativeMiss
	}
	if mapping.Via != nr.Protocol {
		if fallback := p.lookupTranscodeHandlerKey(nr.RouteKey); fallback != nil {
			restored := restoreOriginal()
			return restored.WithContext(withNativeMiss(restored.Context(), nativeMissInfo{
				clientModel:    match.Model,
				via:            mapping.Via,
				nativeProtocol: nr.Protocol,
			})), nativeMiss
		}
		writeNativeDialectError(w, r, nr.Protocol, http.StatusNotFound,
			transcode.BoundErrorMessage(
				fmt.Sprintf("model %q is served natively as %s, not as %s, and no transcode mapping on %s covers the model",
					match.Model, mapping.Via, nr.Protocol, nr.RouteKey.Path),
				limits.ErrorMessageBytes))
		return r, nativeError
	}

	// Rewrite only the model segment of the path, preserving every other
	// segment and the whole query (alt=sse and friends). The final segment
	// carries the model as the prefix of "<model>:<action>". The request URL
	// is copied, never mutated, so the journal and metrics keep the client
	// path.
	u := *r.URL
	slash := strings.LastIndexByte(u.Path, '/')
	if slash < 0 || !strings.HasPrefix(u.Path[slash+1:], match.Model+":") {
		// Unreachable after a successful match; defence in depth.
		writeNativeDialectError(w, r, nr.Protocol, http.StatusInternalServerError, "natively served request: internal error")
		return r, nativeError
	}
	u.Path = u.Path[:slash+1] + mapping.UpstreamModel + u.Path[slash+1+len(match.Model):]
	u.RawPath = ""

	out := *r
	out.URL = &u
	finalBody := body
	if present && bodyModel != "" {
		// A body model naming the path model is rewritten to the wire model
		// in the same spelling form (with or without the models/ prefix).
		wireModel := mapping.UpstreamModel
		if strings.HasPrefix(bodyModel, "models/") {
			wireModel = "models/" + wireModel
		}
		rewritten, ok := rewriteTopLevelModel(body, wireModel)
		if !ok {
			writeNativeDialectError(w, r, nr.Protocol, http.StatusInternalServerError, "natively served request: internal error")
			return r, nativeError
		}
		finalBody = rewritten
	}
	finalBody = transcode.ScrubNativeReasoning(nr.Protocol, finalBody)
	var enumReport transcode.ConversionReport
	if nr.TruncateEnums {
		truncated, refused := truncateNativeEnumsOrRefuse(w, r, nr, limits, finalBody, &enumReport)
		if refused {
			return r, nativeError
		}
		finalBody = truncated
	}
	// The decoded-body bound applies to the final forwarded body in both
	// branches, exactly as the other native dialects enforce it after their
	// rewrite: the accepted-request read above bounds a different limit.
	if int64(len(finalBody)) > limits.DecodedRequestBytes {
		writeNativeDialectError(w, r, nr.Protocol, http.StatusRequestEntityTooLarge, "request body too large")
		return r, nativeError
	}
	if nr.TruncateEnums {
		transcode.LogNativeConversionReport(enumReport, r)
	}
	out.Body = io.NopCloser(bytes.NewReader(finalBody))
	out.GetBody = func() (io.ReadCloser, error) {
		return io.NopCloser(bytes.NewReader(finalBody)), nil
	}
	out.ContentLength = int64(len(finalBody))
	out.TransferEncoding = nil
	convKey := transcode.DeriveClientKey(nr.Provider, r.RemoteAddr)
	if firstText := transcode.FirstUserText(nr.Protocol, body); firstText != "" {
		convKey = transcode.DeriveConversationKey(nr.Provider, match.Model, firstText)
	}
	return out.WithContext(withNativeAlias(out.Context(), nativeAlias{
		surrogate: mapping.ClientResponseModel,
		wire:      mapping.UpstreamModel,
		protocol:  nr.Protocol,
		respCap:   limits.SuccessfulResponseBytes,
		convKey:   convKey,
	})), nativeServe
}

// rewriteTopLevelModel returns body with the top-level "model" value
// replaced by wireModel, preserving every other byte exactly. It reports
// false when the document is not a JSON object, has no single top-level model
// member, or has more than one — a duplicate is left untouched because which
// value a client reads is its parser's decision, not ours.
// It is the writer half of the model-field policy: callers run it only after
// TopLevelModel already validated the document, so its false paths are
// unreachable defence in depth, not a third verdict. It must stay
// byte-surgical (never decode-and-re-encode: that would reorder keys,
// collapse duplicates, and re-escape output), which is why extraction lives
// in TopLevelModel and only the replacement lives here.
func rewriteTopLevelModel(body []byte, wireModel string) ([]byte, bool) {
	quoted, err := json.Marshal(wireModel)
	if err != nil {
		return nil, false
	}
	dec := json.NewDecoder(bytes.NewReader(body))
	tok, err := dec.Token()
	if err != nil {
		return nil, false
	}
	if d, ok := tok.(json.Delim); !ok || d != '{' {
		return nil, false
	}
	var out []byte
	found := false
	for dec.More() {
		keyTok, err := dec.Token()
		if err != nil {
			return nil, false
		}
		key, ok := keyTok.(string)
		if !ok {
			return nil, false
		}
		afterKey := dec.InputOffset()
		var raw json.RawMessage
		if err := dec.Decode(&raw); err != nil {
			return nil, false
		}
		valueEnd := dec.InputOffset()
		if key != "model" {
			continue
		}
		if found {
			// Two top-level model keys. Which one a client reads is decided by
			// its parser, not by us, so replacing one of them could put the
			// client alias somewhere no parser looks while the value it does
			// read keeps the upstream model. Leaving the document alone is the
			// honest outcome, and it is the same rule the request path gets
			// from the always-reject duplicate-key check.
			return nil, false
		}
		// The value begins at the first non-space byte after the ':'
		// that follows the key.
		start := int(afterKey)
		for start < len(body) && body[start] != ':' {
			start++
		}
		if start >= len(body) {
			return nil, false
		}
		start++
		for start < len(body) && (body[start] == ' ' || body[start] == '\t' ||
			body[start] == '\n' || body[start] == '\r') {
			start++
		}
		end := int(valueEnd)
		if start > end {
			return nil, false
		}
		out = make([]byte, 0, len(body)-(end-start)+len(quoted))
		out = append(out, body[:start]...)
		out = append(out, quoted...)
		out = append(out, body[end:]...)
		found = true
	}
	if !found {
		return nil, false
	}
	return out, true
}

// rewriteNativeResponseAlias restores the client-facing model alias on a
// natively served non-streaming JSON response. It is tolerant by design:
// the upstream contract is subject to change, so any unexpected shape,
// encoding, or size passes through untouched — never truncated, never
// failed. Streaming responses are never buffered and stay byte-identical.
func rewriteNativeResponseAlias(res *http.Response) error {
	if res == nil || res.Request == nil {
		return nil
	}
	alias, ok := nativeAliasFromContext(res.Request.Context())
	if !ok {
		return nil
	}
	// A Gemini response carries modelVersion, which reports the real serving
	// version and is never rewritten, so native Gemini responses pass through
	// byte-identical — streamed or not.
	if alias.protocol == transcode.NativeGemini {
		return nil
	}
	ct := res.Header.Get("Content-Type")
	if strings.Contains(ct, "text/event-stream") {
		return nil
	}
	if !strings.HasPrefix(strings.TrimSpace(strings.Split(ct, ";")[0]), "application/json") {
		return nil
	}
	if enc := res.Header.Get("Content-Encoding"); enc != "" &&
		!strings.EqualFold(strings.TrimSpace(enc), "identity") {
		return nil
	}
	if res.Body == nil {
		return nil
	}
	bound := alias.respCap
	if bound <= 0 {
		return nil
	}
	// A declared length over the inspection bound skips buffering
	// entirely: the body streams through untouched.
	if res.ContentLength > bound {
		return nil
	}
	// Unknown or fitting lengths are probed without consuming: an
	// over-bound body is re-concatenated ahead of the unread remainder,
	// so the exchange can never truncate.
	probe, err := io.ReadAll(io.LimitReader(res.Body, bound+1))
	if err != nil {
		res.Body = &nativePrefixBody{Reader: io.MultiReader(bytes.NewReader(probe), res.Body), closer: res.Body}
		return nil
	}
	if int64(len(probe)) > bound {
		res.Body = &nativePrefixBody{Reader: io.MultiReader(bytes.NewReader(probe), res.Body), closer: res.Body}
		return nil
	}
	// Within bounds the limit reader reached EOF: probe holds the full
	// body, so the original can be closed and replaced safely.
	_ = res.Body.Close()
	restore := func() {
		res.Body = io.NopCloser(bytes.NewReader(probe))
	}
	// Only a response that actually carries the wire model is rewritten. One
	// naming anything else — a provider alias, a multi-model reply — is
	// forwarded exactly as it arrived, because stomping it with the client
	// alias would misreport what the upstream said.
	var named struct {
		Model *string `json:"model"`
	}
	if err := json.Unmarshal(probe, &named); err != nil ||
		named.Model == nil || *named.Model != alias.wire {
		restore()
		return nil
	}
	// The rewrite is surgical, exactly as on the request side: only the model
	// value is replaced, so every other byte the upstream sent reaches the
	// client unchanged. Re-encoding the document instead would reorder
	// top-level keys, collapse duplicates, and re-escape every '<', '>' and
	// '&' as \uXXXX — a sixfold amplification of ordinary model output, with
	// nothing bounding the result.
	out, ok := rewriteTopLevelModel(probe, alias.surrogate)
	if !ok {
		restore()
		return nil
	}
	res.Body = io.NopCloser(bytes.NewReader(out))
	res.ContentLength = int64(len(out))
	res.Header.Set("Content-Length", strconv.Itoa(len(out)))
	return nil
}

// nativePrefixBody re-concatenates probed bytes ahead of an unconsumed
// remainder. Close propagates to the original body so the upstream
// connection is never leaked by the inspection.
type nativePrefixBody struct {
	io.Reader
	closer io.Closer
}

func (b *nativePrefixBody) Close() error {
	return b.closer.Close()
}

// truncateNativeEnumsOrRefuse applies the route's opt-in enum truncation
// to a natively served request body. A denied or unsafe rewrite is answered
// locally with the dialect's 400 naming the feature and path (the upstream
// is never contacted, so the exchange classifies as a local failure); an
// unexpected truncator failure is a local 500. Successful truncation is logged as
// one native request loss line. refused reports that an error was already
// written and the caller must stop.
func truncateNativeEnumsOrRefuse(w http.ResponseWriter, r *http.Request, nr *NativeRoute, limits transcode.BodyLimits, body []byte, report *transcode.ConversionReport) ([]byte, bool) {
	out, err := transcode.TruncateNativeRequestEnums(nr.Protocol, body, nr.LossPolicy, report)
	if err != nil {
		_, refused := transcode.IsNativeEnumRefused(err)
		var unsafe *transcode.UnsafeEnumTruncationError
		if refused || errors.As(err, &unsafe) {
			writeNativeDialectError(w, r, nr.Protocol, http.StatusBadRequest,
				transcode.BoundErrorMessage("natively served request: "+err.Error(), limits.ErrorMessageBytes))
			return body, true
		}
		// The client sees only the generic 500; the operator log carries
		// the truncator's own error so the failure is diagnosable without
		// the client.
		log.Printf("native: %s %s: enum truncation failed: %s",
			transcode.LogSafeText(r.Method), transcode.LogSafeText(r.URL.Path),
			transcode.LogSafeText(err.Error()))
		writeNativeDialectError(w, r, nr.Protocol, http.StatusInternalServerError, "natively served request: internal error")
		return body, true
	}
	return out, false
}

// isNativeUpgrade reports whether the request asks for a protocol upgrade,
// which natively served routes reject like transcoded routes do. It delegates
// to the transcode handler's classifier so both boundaries classify
// identically by construction — an upgrade rejected on a transcoded route is
// rejected on a native route too, never silently forwarded where one path
// refuses it.
func isNativeUpgrade(r *http.Request) bool {
	if r == nil || r.Header == nil {
		return false
	}
	return transcode.IsUpgradeRequest(r)
}

// writeNativeDialectError renders a local error in the route's client
// dialect. Chat has no client error shape of its own, so it uses the
// OpenAI (responses) envelope like every other non-messages path.
//
// Every refusal from this path is a proxy-local fact: the upstream was never
// contacted, so the recorder's proxyGeneratedError is set for the rendered
// status at any code (4xx and 5xx alike) — the exchange classification must
// count it as a local failure, never an upstream one, and a HALF_OPEN probe
// must never close on it. A purely local bug must not open the circuit breaker
// against a healthy upstream.
//
// When the streaming representation was already committed before admission
// (SSE queue comments), the status is fixed and the request is locked to the
// stream, so the refusal is delivered as the dialect's SSE error terminal —
// never as a JSON body spliced into a committed stream, and never as the
// upstream-blame ": queue-wait failed: upstream" close comment, which would
// misattribute a purely local refusal.
func writeNativeDialectError(w http.ResponseWriter, r *http.Request, protocol transcode.NativeProtocol, status int, message string) {
	target := transcode.ClientResponses
	switch protocol {
	case transcode.NativeMessages:
		target = transcode.ClientMessages
	case transcode.NativeGemini:
		target = transcode.ClientGemini
	case transcode.NativeInteractions:
		target = transcode.ClientInteractions
	}
	{
		// Set regardless of an earlier write: under the SSE queue comments the
		// 200 commit already marked the exchange terminal, and the fact is a
		// classification input, not a WriteHeader guard. Without it a local
		// refusal would be classified from the status (or its override) as an
		// upstream outcome and could open the breaker or close a probe against
		// a healthy upstream.
		if rec := recorderFrom(w); rec != nil {
			rec.proxyGeneratedError = true
		}
	}
	apiErr := transcode.CanonicalAPIError{
		Status:  status,
		Message: message,
	}
	if r != nil && transcode.CommittedStreamFromContext(r.Context()) {
		_ = transcode.WriteCommittedStreamError(w, target, apiErr)
		return
	}
	_ = transcode.WriteDialectHTTPError(w, target, apiErr)
}
