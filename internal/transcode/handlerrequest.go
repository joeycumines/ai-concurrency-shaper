package transcode

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"slices"
	"sync/atomic"
	"time"
)

// readRequestBody reads and bounds the client request body.
var errRequestBodyTooLarge = errors.New("request body too large")

// errDecodedRequestTooLarge marks a decoded/rendered request that amplified
// beyond the decoded-request body limit. It renders as 413 RequestEntityTooLarge
// in the client dialect, not the generic conversion 400.
var errDecodedRequestTooLarge = errors.New("decoded request exceeds the decoded-request body limit")

// errEchoTooLarge marks a Responses request whose echo exceeds the echo
// bound (checkEchoSize): the echo renders into every response envelope at up
// to 6x JSON escaping, so it is bounded as a fail-closed resource limit. It
// renders as 413 like the decoded-request bound.
// errReadDeadlineExceeded marks a body read the stamped admission
// deadline (queue timeout) cut short. It renders as the queue-timeout
// outcome (504), never a generic 400: the client can be told truthfully
// that the bound it hit is the admission bound. A client disconnect
// during the read classifies as client abort instead (the request
// context itself is done), so this fires only while r.Context() lives.
var errReadDeadlineExceeded = errors.New("read request body: admission deadline exceeded")

var errEchoTooLarge = errors.New("responses request echo exceeds the echo body limit")

func (h *TranscodeHandler) readRequestBody(w http.ResponseWriter, r *http.Request) ([]byte, error) {
	limit := h.cfg.BodyLimits.AcceptedRequestBytes
	if limit <= 0 {
		limit = 32 << 20
	}
	// The read is interruptible by the stamped admission deadline plus
	// client disconnect: (*http.body).Read holds the body mutex across
	// the socket read, so Close alone cannot break a stalled upload —
	// move the read deadline to now through the ResponseController
	// (unwrapping the flow tap and status recorder), with Close as the
	// fallback for writers without deadline support. Close alone is
	// NOT sufficient: it blocks on the same mutex the read holds.
	//
	// The interrupt is armed ONLY when an admission deadline is stamped:
	// with none (direct handler use, tests, unlimited passthrough) the
	// plain read runs — arming on the bare request context would close
	// the body under a pre-cancelled context and misclassify the
	// exchange (client-abort races belong to classification, not here).
	origBody := r.Body
	readCtx := r.Context()
	// Parent state captured BEFORE the interrupt arms: SetReadDeadline
	// poisoning can cancel the server request context after it fires,
	// so only a parent already done before arming proves a disconnect
	// (as opposed to our own deadline).
	parentDoneBeforeArm := readCtx.Err() != nil
	var cancel context.CancelFunc
	var stopInterrupt func() bool
	if deadline := AdmissionDeadlineFromContext(readCtx); !deadline.IsZero() {
		readCtx, cancel = context.WithDeadline(readCtx, deadline)
		defer cancel()
		// interruptDone closes only after an already-started callback has
		// finished, so the deadline reset below cannot race the callback's
		// own SetReadDeadline(time.Now()) and leave an expired deadline on
		// the connection/stream after the reset (the callback may also
		// Close origBody, which races the Close below without the wait).
		interruptDone := make(chan struct{})
		var interruptStarted atomic.Bool
		stopInterrupt = context.AfterFunc(readCtx, func() {
			interruptStarted.Store(true)
			defer close(interruptDone)
			if http.NewResponseController(w).SetReadDeadline(time.Now()) != nil {
				_ = origBody.Close()
			}
		})
		defer func() {
			if stopInterrupt() || !interruptStarted.Load() {
				return
			}
			<-interruptDone
		}()
	}
	body, err := io.ReadAll(io.LimitReader(origBody, limit+1))
	// Capture attribution BEFORE lifting the deadline / closing: the
	// interrupt's own socket poison can cancel the parent context a
	// moment later, which would flip a deadline expiry into a phantom
	// client disconnect. The test is therefore pre-arm parent state
	// (parentDoneBeforeArm) plus derived-deadline-done at failure time:
	// a disconnect landing in the gap after the read failed but before
	// this sample still classifies as the timeout (local provenance,
	// probe cancelled) — bounded, never an upstream outcome.
	deadlineHit := stopInterrupt != nil && !parentDoneBeforeArm && errors.Is(readCtx.Err(), context.DeadlineExceeded)
	if stopInterrupt != nil {
		stopInterrupt()
	}
	_ = origBody.Close()
	// Lift the connection read deadline this read armed before dispatch
	// (HTTP/2 stream deadlines outlive the handler otherwise; HTTP/1.1
	// next-read bookkeeping can race it) — the suite handler's precedent.
	if stopInterrupt != nil {
		_ = http.NewResponseController(w).SetReadDeadline(time.Time{})
	}
	// A body that arrived whole is served even if the deadline fired in
	// the gap after the final read: rejecting it would spuriously fail
	// a compliant client at the bound. Only a failed read is attributed:
	// stamped-deadline expiry is the typed timeout; a client disconnect
	// (request context done) keeps the transport error for the caller's
	// client-abort classification.
	// Attribution (captured above, before cancel/restore): derived
	// deadline done + parent alive BEFORE arming is the queue-timeout
	// outcome. A disconnect landing after the read failed reads as the
	// timeout (local provenance, probe cancelled) — disclosed in the
	// capture comment above; bounded, never an upstream outcome.
	if err != nil && deadlineHit {
		return nil, errReadDeadlineExceeded
	}
	if err != nil {
		return nil, err
	}
	if int64(len(body)) > limit {
		return nil, errRequestBodyTooLarge
	}
	return body, nil
}

// convertRequest decodes the source request into the canonical IR and renders
// the target request body, building the exchange context.
func (h *TranscodeHandler) convertRequest(
	r *http.Request,
	body []byte,
) ([]byte, *ExchangeContext, error) {
	policy := h.cfg.Mapping.LossPolicy
	mapping := h.cfg.Mapping

	context := &ExchangeContext{
		IDs:          NewExchangeIDs(),
		LossPolicy:   policy,
		Capabilities: mapping.ChatCapabilities,
		// Stream intent precedence: the request body's
		// stream field, when explicitly present, is authoritative; only when
		// absent does the client Accept header select the representation
		// (parsed below with full media-range and q-value semantics — q=0
		// excludes, malformed ranges are ignored). The response media type
		// must agree with the resolved intent.
		StreamIntent:         AcceptIsEventStream(r.Header.Get("Accept")),
		GeminiSignatures:     h.cfg.GeminiSignatures,
		GeminiSignatureScope: h.cfg.GeminiSignatureScope,
		ReasoningCodec:       mapping.ReasoningCodec,
		ReasoningProvider:    mapping.ReasoningProvider + "/" + string(mapping.UpstreamProtocol),
		ReasoningAccount:     mapping.ReasoningAccount,
	}

	// Resolve the client model through the mapping once the decoded request
	// reveals it. The client-facing alias is returned in the response; the
	// upstream model is used on the outbound request. Profile-aware
	// resolution: if the client model matches a profile name, use the
	// profile's model and tier; otherwise fall through to ModelMap.Resolve.
	resolveMapped := func(clientModel string, report *ConversionReport) error {
		// Try profile resolution first.
		if profileModel, profileTier, ok := h.cfg.Mapping.ProfileMap.ResolveProfile(clientModel); ok {
			// Profile found. Resolve the profile's target model through ModelMap.
			mappingModel, err := h.cfg.Mapping.ModelMap.Resolve(profileModel)
			if err != nil {
				return fmt.Errorf("profile %q targets unmapped model %q: %w", clientModel, profileModel, err)
			}
			// Profile model is mapped. Record Note if tier collapsed.
			if profileTier != "" && mappingModel.ReasoningTier != "" && profileTier != mappingModel.ReasoningTier {
				if err := report.Note(
					FeatureProfileRouting,
					"model",
					fmt.Sprintf("profile %q requested tier %q but model mapping pins tier %q", clientModel, profileTier, mappingModel.ReasoningTier),
				); err != nil {
					return err
				}
				context.ResolvedReasoningTier = mappingModel.ReasoningTier
			} else if profileTier != "" {
				context.ResolvedReasoningTier = profileTier
			} else {
				context.ResolvedReasoningTier = mappingModel.ReasoningTier
			}
			context.RequestedClientModel = clientModel
			context.UpstreamModel = mappingModel.UpstreamModel
			context.ModelMaxOutputTokens = mappingModel.MaxOutput
			return nil
		}
		// No profile match. Fall through to ModelMap.Resolve.
		mappingModel, err := h.cfg.Mapping.ModelMap.Resolve(clientModel)
		if err != nil {
			return err
		}
		context.RequestedClientModel = mappingModel.ClientResponseModel
		context.UpstreamModel = mappingModel.UpstreamModel
		context.ResolvedReasoningTier = mappingModel.ReasoningTier
		context.ModelMaxOutputTokens = mappingModel.MaxOutput
		return nil
	}
	// A Gemini upstream carries the model in the URL path, so the resolved
	// model must be a bare id. Identity mapping passes the client's own
	// spelling through (the Gemini SDK writes "models/gemini-2.5-pro"), so
	// the check runs on the resolved model and fails the request as a
	// conversion error naming the model, never as an opaque URL-build fault.
	resolveModel := func(clientModel string, report *ConversionReport) error {
		if err := resolveMapped(clientModel, report); err != nil {
			return err
		}
		if mapping.UpstreamProtocol == UpstreamGemini && !ValidCatalogIdent(context.UpstreamModel) {
			return fmt.Errorf(
				"model %q resolves to upstream model %q, which is not a bare Gemini model id (no models/ prefix, no '/' or ':')",
				clientModel,
				context.UpstreamModel,
			)
		}
		return nil
	}

	// Query selection and its loss report share one policy with outbound
	// URL construction, so a reported drop cannot still reach the upstream.
	_, queryReport, err := h.mappedClientQuery(r)
	if err != nil {
		return nil, nil, err
	}

	switch mapping.ClientProtocol {
	case ClientResponses:
		result, echo, err := DecodeResponsesRequest(body, policy)
		if err != nil {
			return nil, nil, err
		}
		// The request body's stream field, when explicitly present, is
		// authoritative over the Accept header: an
		// explicit stream:false is never merged into streaming.
		if result.StreamSet {
			context.StreamIntent = result.Request.Stream
		}
		// Write the resolved intent back into the canonical request so the
		// upstream renderer emits the stream value matching the negotiated
		// mode: an Accept-only stream request must not
		// ask the upstream for JSON while the handler expects SSE.
		result.Request.Stream = context.StreamIntent
		if err := resolveModel(result.Request.ClientModel, &result.Report); err != nil {
			return nil, nil, err
		}
		context.OriginalResponsesRequest = echo
		context.ToolNames = result.ToolNames
		result.Request.ClientModel = context.UpstreamModel

		// Opt-in continuity (statefulness decision: OFF by default — a nil
		// store skips this entirely and previous_response_id keeps its
		// existing observable loss at render). When the store is set and
		// the request carries a previous_response_id, resolve the retained
		// conversation and prepend it ahead of the request's own turns; a
		// miss (unknown, expired, or foreign id) falls through to the
		// existing loss, never a failure.
		if h.cfg.Continuity != nil && echo.PreviousResponseID != nil &&
			*echo.PreviousResponseID != "" {
			if _, err := h.continueFrom(*echo.PreviousResponseID, &result, context); err != nil {
				return nil, nil, err
			}
		}
		// The retained chain must include the reconstructed history, so the
		// record call in convertResponse stores the post-merge turns.
		context.RequestTurns = inheritedTurns(result)

		if err := resolveReasoning(&result.Request, context, &result.Report); err != nil {
			return nil, nil, err
		}
		var rendered []byte
		var report ConversionReport
		switch mapping.UpstreamProtocol {
		case UpstreamChatCompletions:
			rendered, report, err = RenderChatRequest(
				result.Request,
				context,
				h.cfg.Mapping.ChatCapabilities,
			)
		case UpstreamResponses:
			rendered, report, err = RenderResponsesRequest(result.Request, context)
		case UpstreamMessages:
			rendered, report, err = RenderMessagesRequest(result.Request, context)
		case UpstreamGemini:
			rendered, report, err = RenderGeminiRequest(result.Request, context)
		case UpstreamInteractions:
			rendered, report, err = RenderInteractionsRequest(result.Request, context)
		default:
			return nil, nil, fmt.Errorf(
				"unsupported upstream protocol %q for responses client",
				mapping.UpstreamProtocol,
			)
		}
		if err != nil {
			return nil, nil, err
		}
		if err := h.checkDecodedRequestSize(rendered); err != nil {
			return nil, nil, err
		}
		report.Losses = append(report.Losses, result.Report.Losses...)
		report.Losses = append(report.Losses, queryReport.Losses...)
		h.logConversionReport(report, r, "request")
		return rendered, context, nil

	case ClientMessages:
		result, err := DecodeMessagesRequest(body, policy)
		if err != nil {
			return nil, nil, err
		}
		// The request body's stream field, when explicitly present, is
		// authoritative over the Accept header: an
		// explicit stream:false is never merged into streaming.
		if result.StreamSet {
			context.StreamIntent = result.Request.Stream
		}
		// Write the resolved intent back into the canonical request so the
		// upstream renderer emits the stream value matching the negotiated
		// mode: an Accept-only stream request must not
		// ask the upstream for JSON while the handler expects SSE.
		result.Request.Stream = context.StreamIntent
		if err := resolveModel(result.Request.ClientModel, &result.Report); err != nil {
			return nil, nil, err
		}
		context.OriginalMessagesRequest = &MessagesRequestContext{
			MaxTokens: derefInt(result.Request.MaxOutputTokens),
			Metadata:  result.Request.Metadata,
		}
		result.Request.ClientModel = context.UpstreamModel

		if err := resolveReasoning(&result.Request, context, &result.Report); err != nil {
			return nil, nil, err
		}
		var rendered []byte
		var report ConversionReport
		switch mapping.UpstreamProtocol {
		case UpstreamResponses:
			rendered, report, err = RenderResponsesRequest(result.Request, context)
		case UpstreamChatCompletions:
			rendered, report, err = RenderChatRequest(
				result.Request,
				context,
				h.cfg.Mapping.ChatCapabilities,
			)
		case UpstreamGemini:
			rendered, report, err = RenderGeminiRequest(result.Request, context)
		case UpstreamInteractions:
			rendered, report, err = RenderInteractionsRequest(result.Request, context)
		default:
			return nil, nil, fmt.Errorf(
				"unsupported upstream protocol %q for messages client",
				mapping.UpstreamProtocol,
			)
		}
		if err != nil {
			return nil, nil, err
		}
		if err := h.checkDecodedRequestSize(rendered); err != nil {
			return nil, nil, err
		}
		report.Losses = append(report.Losses, result.Report.Losses...)
		report.Losses = append(report.Losses, queryReport.Losses...)
		h.logConversionReport(report, r, "request")
		return rendered, context, nil

	case ClientGemini:
		match, ok := MatchGeminiRequestPath(r.Method, r.URL.Path)
		if !ok {
			return nil, nil, errors.New("request path does not match a Gemini generateContent route")
		}
		if err := geminiClientQuery(match, r.URL.RawQuery); err != nil {
			return nil, nil, err
		}
		result, facts, err := DecodeGeminiRequest(body, policy, mapping.UpstreamProtocol)
		if err != nil {
			return nil, nil, err
		}
		if err := geminiBodyModel(facts, match.Model, &result.Report); err != nil {
			return nil, nil, err
		}
		// The route alone selects the representation: streamGenerateContent
		// streams and generateContent returns JSON, whatever the Accept header
		// says.
		stream := match.Operation == GeminiStream
		context.StreamIntent = stream
		result.Request.Stream = stream
		if err := resolveModel(match.Model, &result.Report); err != nil {
			return nil, nil, err
		}
		context.GeminiIncludeThoughts = facts.IncludeThoughts
		context.RequestTurns = result.Request.Turns
		result.Request.ClientModel = context.UpstreamModel

		if err := resolveReasoning(&result.Request, context, &result.Report); err != nil {
			return nil, nil, err
		}
		var rendered []byte
		var report ConversionReport
		switch mapping.UpstreamProtocol {
		case UpstreamChatCompletions:
			rendered, report, err = RenderChatRequest(
				result.Request,
				context,
				h.cfg.Mapping.ChatCapabilities,
			)
		case UpstreamResponses:
			rendered, report, err = RenderResponsesRequest(result.Request, context)
		case UpstreamMessages:
			rendered, report, err = RenderMessagesRequest(result.Request, context)
		case UpstreamInteractions:
			rendered, report, err = RenderInteractionsRequest(result.Request, context)
		default:
			return nil, nil, fmt.Errorf(
				"unsupported upstream protocol %q for gemini client",
				mapping.UpstreamProtocol,
			)
		}
		if err != nil {
			return nil, nil, err
		}
		if err := h.checkDecodedRequestSize(rendered); err != nil {
			return nil, nil, err
		}
		report.Losses = append(report.Losses, result.Report.Losses...)
		report.Losses = append(report.Losses, queryReport.Losses...)
		h.logConversionReport(report, r, "request")
		return rendered, context, nil

	case ClientInteractions:
		result, facts, err := DecodeInteractionsRequest(body, policy)
		if err != nil {
			return nil, nil, err
		}
		if result.StreamSet {
			context.StreamIntent = result.Request.Stream
		}
		result.Request.Stream = context.StreamIntent
		if err := resolveModel(result.Request.ClientModel, &result.Report); err != nil {
			return nil, nil, err
		}
		context.GeminiIncludeThoughts = facts.Summaries
		context.NoStore = facts.NoStore
		result.Request.ClientModel = context.UpstreamModel
		if facts.Previous != "" {
			found, err := h.continueFrom(facts.Previous, &result, context)
			if err != nil {
				return nil, nil, err
			}
			if !found {
				if err := result.Report.Lose(policy, FeaturePreviousResponseID, "previous_interaction_id",
					"the stored conversation is not available here"); err != nil {
					return nil, nil, err
				}
			}
		}
		context.RequestTurns = inheritedTurns(result)

		if err := resolveReasoning(&result.Request, context, &result.Report); err != nil {
			return nil, nil, err
		}
		var rendered []byte
		var report ConversionReport
		switch mapping.UpstreamProtocol {
		case UpstreamChatCompletions:
			rendered, report, err = RenderChatRequest(result.Request, context, h.cfg.Mapping.ChatCapabilities)
		case UpstreamResponses:
			rendered, report, err = RenderResponsesRequest(result.Request, context)
		case UpstreamMessages:
			rendered, report, err = RenderMessagesRequest(result.Request, context)
		case UpstreamGemini:
			rendered, report, err = RenderGeminiRequest(result.Request, context)
		default:
			return nil, nil, fmt.Errorf("unsupported upstream protocol %q for interactions client", mapping.UpstreamProtocol)
		}
		if err != nil {
			return nil, nil, err
		}
		if err := h.checkDecodedRequestSize(rendered); err != nil {
			return nil, nil, err
		}
		report.Losses = append(report.Losses, result.Report.Losses...)
		report.Losses = append(report.Losses, queryReport.Losses...)
		h.logConversionReport(report, r, "request")
		return rendered, context, nil

	default:
		return nil, nil, fmt.Errorf("unknown client protocol %q", mapping.ClientProtocol)
	}
}

// continueFrom prepends the retained conversation a previous reply's id names.
// It reports whether one was found.
func (h *TranscodeHandler) continueFrom(previous string, result *DecodeResult, context *ExchangeContext) (bool, error) {
	if h.cfg.Continuity == nil {
		return false, nil
	}
	prior, depth, ok := resolveContinuityChain(h.cfg.Continuity, h.cfg.ContinuityKey, previous)
	if !ok {
		return false, nil
	}
	merged := make([]CanonicalTurn, 0, len(prior)+len(result.Request.Turns))
	merged = append(merged, prior...)
	merged = append(merged, result.Request.Turns...)
	result.Request.Turns = merged
	// Record how much of the prefix is proxy-reconstructed, so the render's
	// request-side gates judge only the turns this request actually authored.
	result.Request.RetainedTurns = len(prior)
	context.RequestDepth = depth
	return true, continuityNote(&result.Report, depth, previous)
}

// sortedQueryNames returns the query parameter names in sorted order, so the
// per-parameter loss report and the unallowed-parameter rejection are
// deterministic regardless of map iteration order.
func sortedQueryNames(query url.Values) []string {
	names := make([]string, 0, len(query))
	for name := range query {
		names = append(names, name)
	}
	slices.Sort(names)
	return names
}

// mappedClientQuery selects the client parameters forwarded by this mapping
// and reports any approved drops. GenerateContent and Interactions have no
// mapping for client query controls; other targets forward allowed parameters.
// The configured upstream base query is independent and is always retained.
func (h *TranscodeHandler) mappedClientQuery(r *http.Request) (url.Values, ConversionReport, error) {
	var report ConversionReport
	clientQuery, err := upstreamClientQuery(r, h.cfg.Mapping.ClientProtocol)
	if err != nil {
		return nil, report, err
	}
	drop := h.cfg.Mapping.UpstreamProtocol == UpstreamGemini || h.cfg.Mapping.UpstreamProtocol == UpstreamInteractions
	for _, name := range sortedQueryNames(clientQuery) {
		if _, allowed := h.cfg.Mapping.AllowedClientQuery[name]; !allowed {
			return nil, report, fmt.Errorf(
				"%w %q is not allowed on transcoded routes",
				errClientQueryParameter,
				name,
			)
		}
		if drop {
			if err := report.Lose(
				h.cfg.Mapping.LossPolicy,
				FeatureGeminiClientQuery,
				"?"+name,
				"this allowed client query parameter has no target representation and is not forwarded to the "+string(h.cfg.Mapping.UpstreamProtocol)+" API",
			); err != nil {
				return nil, report, err
			}
		}
	}
	if drop {
		clientQuery = nil
	}
	return clientQuery, report, nil
}

// buildUpstreamRequest builds the outbound request: hop-by-hop sanitization,
// source auth stripping, target auth application, recomputed Content-Length,
// the outbound Accept rewritten to the negotiated stream mode, and the client
// context carried so downstream cancellation aborts upstream. The exchange
// context selects the URL shape (a Gemini upstream carries the model and
// operation in the path) and receives the dropped-client-query loss report.
func (h *TranscodeHandler) buildUpstreamRequest(
	r *http.Request,
	body []byte,
	context *ExchangeContext,
) (*http.Request, error) {
	clientQuery, _, err := h.mappedClientQuery(r)
	if err != nil {
		return nil, err
	}
	var targetURL *url.URL
	if h.cfg.Mapping.UpstreamProtocol == UpstreamGemini {
		// The Gemini GenerateContent API carries the model and operation in
		// the path; client query parameters were already validated and
		// recorded by mappedClientQuery in convertRequest.
		targetURL, err = BuildGeminiURL(h.cfg.Upstream, h.cfg.Mapping.UpstreamPath, context.UpstreamModel, context.StreamIntent)
		if err != nil {
			return nil, err
		}
	} else {
		targetURL, err = BuildMappedURL(
			h.cfg.Upstream,
			h.cfg.Mapping.UpstreamPath,
			clientQuery,
			h.cfg.Mapping.AllowedClientQuery,
		)
		if err != nil {
			return nil, err
		}
	}

	// The outbound request uses an explicit allowlist: NOTHING the client
	// sent is forwarded unless it is on the list.
	// Cookies, forwarding headers, range/conditional controls, idempotency
	// keys, source-provider controls, and unknown credential or extension
	// headers never reach the target provider; hop-by-hop and
	// transformed-representation metadata are structurally absent.
	headers := http.Header{}
	// The outbound Accept is rewritten to the representation actually
	// requested upstream: text/event-stream when the exchange streams,
	// otherwise application/json. The client's Accept describes its own
	// preferences, not the mode of the converted request, and must never
	// reach the target provider unnormalized.
	if context.StreamIntent {
		headers.Set("Accept", "text/event-stream")
	} else {
		headers.Set("Accept", "application/json")
	}
	headers.Set("Content-Type", "application/json")

	outReq, err := BuildConvertedRequest(r.Context(), r.Method, targetURL.String(), body, headers)
	if err != nil {
		return nil, err
	}

	// Extract the inbound credential from the CLIENT's original headers when
	// the policy requires inbound credentials, then strip and re-apply per policy.
	var inbound Credential
	if h.cfg.Mapping.Auth.Inbound && h.cfg.Mapping.Auth.Mode != AuthNone {
		var err error
		inbound, err = ExtractInboundCredential(r.Header)
		if err != nil {
			return nil, err
		}
	}
	if err := ApplyTargetAuthentication(
		r.Context(),
		outReq,
		h.cfg.Mapping.UpstreamProtocol,
		h.cfg.Mapping.Auth,
		inbound,
	); err != nil {
		return nil, err
	}

	return outReq, nil
}

// checkDecodedRequestSize rejects decoded requests that amplify beyond the
// decoded-request body limit (the decoded limit is separate
// from the accepted raw-body limit). The typed error renders as 413 in the
// client dialect, never the generic conversion 400.
func (h *TranscodeHandler) checkDecodedRequestSize(rendered []byte) error {
	limit := h.cfg.BodyLimits.DecodedRequestBytes
	if limit <= 0 {
		return nil
	}
	if int64(len(rendered)) > limit {
		return errDecodedRequestTooLarge
	}
	return nil
}

// inheritedTurns is the conversation a follow-up continues: this request's
// without the instructions that are scoped to it.
func inheritedTurns(result DecodeResult) []CanonicalTurn {
	turns, retained := result.Request.Turns, result.Request.RetainedTurns
	if result.InstructionTurns == 0 {
		return turns
	}
	return slices.Concat(turns[:retained], turns[retained+result.InstructionTurns:])
}
