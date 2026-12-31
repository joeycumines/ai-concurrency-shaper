package transcode

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"mime"
	"net/http"
	"strings"
	"time"

	"github.com/joeycumines/ai-concurrency-shaper/internal/circuitbreaker"
)

// jsonResponse converts a non-streaming upstream response back to the client
// schema and writes it downstream.
func (h *TranscodeHandler) jsonResponse(
	w http.ResponseWriter,
	r *http.Request,
	resp *http.Response,
	context *ExchangeContext,
) {
	limit := h.cfg.BodyLimits.SuccessfulResponseBytes
	if limit <= 0 {
		limit = 32 << 20
	}
	body, err := io.ReadAll(io.LimitReader(resp.Body, limit+1))
	if err != nil {
		if r.Context().Err() != nil && isContextCancellationError(err) {
			h.recordOutcome(r, Outcome{Provenance: ProvenanceClientAbort, ClientAborted: true})
			// A cancelled client context means the exchange is already over.
			// Return normally: the proxy classifies the abort from the
			// recorded outcome, and the net/http server tolerates a handler
			// that returns without writing to a dead connection.
			return
		}
		h.writeDialectHTTPError(r, w, CanonicalAPIError{
			Status:  http.StatusBadGateway,
			Type:    "api_error",
			Code:    "upstream_body_error",
			Message: "read upstream response: " + err.Error(),
		}, ProvenanceUpstreamBodyError)
		return
	}
	if int64(len(body)) > limit {
		h.writeDialectHTTPError(r, w, CanonicalAPIError{
			Status:  http.StatusBadGateway,
			Type:    "api_error",
			Code:    "upstream_response_too_large",
			Message: "upstream response body exceeds the configured limit",
		}, ProvenanceUpstreamBodyError)
		return
	}

	// The body is fully read: close it before a continuation hop dials again.
	resp.Body.Close()
	converted, provenance, err := h.convertResponseFollowing(r, body, context, func(token string) ([]byte, error) {
		return h.fetchContinuation(w, r, context, token, limit)
	})
	if errors.Is(err, errContinuationHopReported) {
		return
	}
	if provenance == ProvenanceClientAbort {
		// The client left while a continuation hop was in flight.
		h.recordOutcome(r, Outcome{Provenance: ProvenanceClientAbort, ClientAborted: true})
		return
	}
	if err != nil {
		// The error can embed the outbound URL (a *url.Error from a
		// continuation hop), so the text that reaches the client, the journal
		// detail and the log is sanitized exactly like the transport site.
		safeErr := sanitizeUpstreamTransportError(err)
		apiErr := CanonicalAPIError{
			Status:  http.StatusBadGateway,
			Type:    "api_error",
			Code:    "response_conversion_error",
			Message: "convert response: " + safeErr.Error(),
		}
		// A typed upstream semantic failure (a 2xx envelope whose payload
		// reports failure) classifies with the UPSTREAM status and
		// UpstreamFailure=true, matching the streamed classification
		// — never a local conversion failure.
		if _, ok := errors.AsType[*UpstreamSemanticFailureError](err); ok {
			h.writeUpstreamSemanticFailure(r, w, apiErr, resp.StatusCode)
			return
		}
		// The conversion failure is logged server-side (a parse-failure
		// cascade must be visible to the operator) in addition to the bounded
		// client message below - EXCEPT an upstream body failure, which the
		// outcome funnel already logs once with its provenance and observed
		// status; logging it here too would duplicate it. Upstream-authored
		// semantic-failure text is not logged again here: the outcome funnel
		// logs it once, bounded, with its provenance.
		if provenance != ProvenanceUpstreamBodyError {
			h.logRequestError(r, safeErr)
		}
		h.writeDialectHTTPError(r, w, apiErr, provenance)
		return
	}

	// Sound behavior: strip hop-by-hop headers from the upstream response
	// BEFORE copying (copyResponseHeaders skips the Connection header, so
	// Connection-nominated tokens can only be resolved from the source),
	// then recompute Content-Length after conversion.
	RemoveHopByHopHeaders(resp.Header)
	// The complete rendered JSON response is bounded AFTER conversion and
	// BEFORE any header commits: an oversized body fails the exchange
	// without a partial response escaping.
	if int64(len(converted)) > h.cfg.BodyLimits.GeneratedResponseBytes {
		h.writeDialectHTTPError(r, w, CanonicalAPIError{
			Status:  http.StatusBadGateway,
			Type:    "api_error",
			Code:    "response_conversion_error",
			Message: "generated response exceeds the configured limit",
		}, ProvenanceLocalResponseConversionError)
		return
	}
	h.copyResponseHeaders(w.Header(), resp.Header)
	RemoveTransformedRepresentationHeaders(w.Header())
	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("Content-Length", fmt.Sprintf("%d", len(converted)))
	w.WriteHeader(resp.StatusCode)
	// A failed write after a client abort must not be recorded as a
	// successful completion (the streaming path classifies the abort the
	// same way); a write failure without a client cancel is a downstream
	// error. A short write (n < len) with a nil error violates the
	// io.Writer contract — the recorder detects it independently, and the
	// handler must never record it as a clean completion.
	n, writeErr := w.Write(converted)
	if writeErr == nil && n != len(converted) {
		writeErr = io.ErrShortWrite
	}
	switch {
	case writeErr != nil && r.Context().Err() != nil && isContextCancellationError(writeErr):
		h.recordOutcome(r, Outcome{
			// The upstream did respond (headers were committed with the
			// 2xx status); the client abandoned the exchange mid-write. The
			// completed upstream success is retained so breaker recovery and
			// monitoring still see it, matching the sibling error writers.
			UpstreamAttempted: true,
			UpstreamStatus:    Optional[int]{Value: resp.StatusCode, Set: true},
			Provenance:        ProvenanceClientAbort,
			ClientAborted:     true,
		})
	case writeErr != nil:
		h.recordOutcome(r, Outcome{
			// A downstream write failure (e.g. a short write) after a
			// successful upstream response retains the upstream success fact;
			// only the provenance changes, exactly like the error writers.
			UpstreamAttempted: true,
			UpstreamStatus:    Optional[int]{Value: resp.StatusCode, Set: true},
			Provenance:        ProvenanceDownstreamWriteError,
		})
	default:
		h.recordOutcome(r, Outcome{
			UpstreamAttempted:  true,
			UpstreamStatus:     Optional[int]{Value: resp.StatusCode, Set: true},
			Provenance:         ProvenanceUpstreamHTTP,
			DownstreamComplete: true,
		})
	}
}

// errContinuationHopReported marks a hop whose own upstream error was already
// rendered to the client.
var errContinuationHopReported = errors.New("continuation hop error reported")

// errContinuationHopLocal marks a hop that failed for a local reason:
// re-rendering the retained request, re-authenticating, building or signing it,
// or an open circuit breaker. Such a failure never feeds the circuit breaker.
var errContinuationHopLocal = errors.New("continuation hop local failure")

// continuationFetcher fetches the next hop's body for a continuation token.
type continuationFetcher func(token string) ([]byte, error)

// noteContinuationHop publishes one hop outcome.
func (c *ExchangeContext) noteContinuationHop(outcome string) {
	if c == nil || c.continuationObserved == nil {
		return
	}
	c.continuationObserved(c.ContinuationDialect, outcome)
}

// mergeContinuation folds one hop into the accumulated reply: items append in
// order, the prompt usage stays from the first hop, and generated usage sums.
func mergeContinuation(accumulated, hop CanonicalResponse) CanonicalResponse {
	merged := accumulated
	merged.Items = append(append([]CanonicalResponseItem(nil), accumulated.Items...), hop.Items...)
	merged.Status = hop.Status
	merged.Stop = hop.Stop
	merged.IncompleteReason = hop.IncompleteReason
	merged.ContinuationToken = hop.ContinuationToken
	merged.Source.GeminiCallSignatures = append(merged.Source.GeminiCallSignatures, hop.Source.GeminiCallSignatures...)
	merged.Usage.OutputTokens += hop.Usage.OutputTokens
	merged.Usage.ReasoningTokens += hop.Usage.ReasoningTokens
	// The prompt is counted once (the first hop); every later hop only
	// generated.
	merged.Usage.TotalTokens = merged.Usage.InputTokens + merged.Usage.OutputTokens
	// A sum is complete only if every segment reported its component.
	merged.Usage.OutputKnown = accumulated.Usage.OutputKnown && hop.Usage.OutputKnown
	merged.Usage.ReasoningKnown = accumulated.Usage.ReasoningKnown && hop.Usage.ReasoningKnown
	merged.Usage.TotalKnown = merged.Usage.InputKnown && merged.Usage.OutputKnown
	return merged
}

// convertResponseFollowing decodes the reply, follows the continuation hops the
// operator allowed, and renders the merged response once.
func (h *TranscodeHandler) convertResponseFollowing(
	r *http.Request,
	body []byte,
	context *ExchangeContext,
	fetch continuationFetcher,
) ([]byte, ExchangeProvenance, error) {
	response, decodeReport, err := h.decodeUpstreamResponse(body, context)
	if err != nil {
		return nil, conversionProvenance(err), err
	}
	for hops := 0; response.ContinuationToken != ""; hops++ {
		if !h.cfg.Mapping.AutoContinue || fetch == nil || context == nil || context.CanonicalRequest == nil {
			break
		}
		if hops >= MaxContinuations(h.cfg.Mapping.MaxContinuations) {
			context.noteContinuationHop("hop_limit")
			break
		}
		if r.Context().Err() != nil {
			context.noteContinuationHop("client_canceled")
			break
		}
		hopBody, fetchErr := fetch(response.ContinuationToken)
		if fetchErr != nil {
			if errors.Is(fetchErr, errContinuationHopReported) {
				context.noteContinuationHop("upstream_error")
				return nil, ProvenanceUpstreamHTTP, fetchErr
			}
			if r.Context().Err() != nil && isContextCancellationError(fetchErr) {
				context.noteContinuationHop("client_canceled")
				return nil, ProvenanceClientAbort, fetchErr
			}
			if errors.Is(fetchErr, errContinuationHopLocal) {
				// Re-rendering or re-authenticating the hop failed before any
				// upstream attempt: a local failure never feeds the breaker.
				context.noteContinuationHop("local_error")
				return nil, conversionProvenance(fetchErr), fetchErr
			}
			context.noteContinuationHop("upstream_error")
			return nil, ProvenanceUpstreamTransportError, fetchErr
		}
		hopResponse, hopReport, decodeErr := h.decodeUpstreamResponse(hopBody, context)
		if decodeErr != nil {
			context.noteContinuationHop("upstream_error")
			return nil, conversionProvenance(decodeErr), decodeErr
		}
		decodeReport.absorb(hopReport)
		response = mergeContinuation(response, hopResponse)
		context.noteContinuationHop("completed")
	}
	response.Items, err = sealCompactionItems(response.Items, context, &decodeReport)
	if err != nil {
		return nil, conversionProvenance(err), err
	}
	response.Items, err = sealMessagePhases(response.Items, context, &decodeReport)
	if err != nil {
		return nil, conversionProvenance(err), err
	}
	converted, report, err := h.renderClientResponse(response, context)
	if err != nil {
		return nil, conversionProvenance(err), err
	}
	// Retain the thought signatures a Gemini upstream attached to its function
	// calls, so a later turn replays them.
	h.storeGeminiCallSignatures(context, response)
	if h.cfg.Mapping.ClientProtocol == ClientResponses || h.cfg.Mapping.ClientProtocol == ClientInteractions {
		h.recordContinuityFromEnvelope(r, context, response, converted)
	}
	report.Losses = append(report.Losses, decodeReport.Losses...)
	report.absorb(context.subscriptionResponseReport)
	if context.subscriptionMediaTypeNote {
		if err := report.Note(FeatureMetadata, "response.headers.content-type", "subscription SSE carried a missing or plain-text media type"); err != nil {
			return nil, ProvenanceLocalResponseConversionError, err
		}
	}
	h.logConversionReport(report, r, "response")
	return converted, ProvenanceLocalResponseConversionError, nil
}

// dialContinuationHop sends the next continuation hop: it re-renders the
// retained request with the token, re-authenticates, and returns the response
// with the time its headers arrived. A render, credential or signing failure
// wraps errContinuationHopLocal; the caller classifies every other error.
func (h *TranscodeHandler) dialContinuationHop(
	r *http.Request,
	context *ExchangeContext,
	token string,
) (*http.Response, time.Time, error) {
	request := *context.CanonicalRequest
	request.ContinuationToken = token
	body, _, err := h.renderUpstream(request, context)
	if err != nil {
		return nil, time.Time{}, fmt.Errorf("%w: %w", errContinuationHopLocal, err)
	}
	outReq, err := h.buildUpstreamRequest(r, body, context)
	if err != nil {
		return nil, time.Time{}, h.continuationHopBuildError(r, err)
	}
	resp, err := h.roundTrip(outReq)
	receivedAt := time.Now()
	if err != nil {
		if resp != nil && resp.Body != nil {
			resp.Body.Close()
		}
		if signingErr, ok := errors.AsType[*SigningError](err); ok {
			err = h.continuationHopBuildError(r, signingErr)
		}
		return nil, receivedAt, err
	}
	return resp, receivedAt, nil
}

// continuationHopBuildError marks a hop's credential or signing failure as
// local. Its detail can name a secret source, so it is logged and the returned
// error, which reaches the client, stays neutral. A cancellation keeps its
// identity, because the caller classifies it as a client abort.
func (h *TranscodeHandler) continuationHopBuildError(r *http.Request, err error) error {
	if r.Context().Err() != nil && isContextCancellationError(err) {
		return fmt.Errorf("%w: %w", errContinuationHopLocal, err)
	}
	h.logRequestError(r, fmt.Errorf("[%s] build continuation hop: %s",
		ProvenanceLocalRequestConversionError, h.boundErrorMessage(err.Error())))
	return fmt.Errorf("%w: build upstream request: internal error", errContinuationHopLocal)
}

// fetchContinuation performs one continuation hop and reads its body. A non-2xx
// hop, or one the circuit breaker cut off between retries, renders its own
// error and reports errContinuationHopReported.
func (h *TranscodeHandler) fetchContinuation(
	w http.ResponseWriter,
	r *http.Request,
	context *ExchangeContext,
	token string,
	limit int64,
) ([]byte, error) {
	resp, receivedAt, err := h.dialContinuationHop(r, context, token)
	if errors.Is(err, circuitbreaker.ErrCircuitOpen) {
		h.logRequestError(r, sanitizeUpstreamTransportError(err))
		h.writeCircuitOpenError(r, w)
		return nil, errContinuationHopReported
	}
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	if resp.StatusCode < http.StatusOK || resp.StatusCode >= http.StatusMultipleChoices {
		apiErr, readErr := ReadCanonicalUpstreamError(resp, h.cfg.Mapping.UpstreamProtocol, h.cfg.BodyLimits.ErrorResponseBytes)
		if readErr != nil {
			apiErr = CanonicalAPIError{
				Status:  resp.StatusCode,
				Type:    "api_error",
				Code:    codeForStatus(resp.StatusCode),
				Message: "read upstream error body: " + readErr.Error(),
			}
		}
		h.writeUpstreamHTTPError(r, w, resp, receivedAt, apiErr)
		return nil, errContinuationHopReported
	}
	hopBody, err := io.ReadAll(io.LimitReader(resp.Body, limit+1))
	if err != nil {
		return nil, err
	}
	if int64(len(hopBody)) > limit {
		return nil, errors.New("continuation hop body exceeds the configured limit")
	}
	return hopBody, nil
}

// conversionProvenance classifies a response-conversion error: corrupt
// upstream wire data (UpstreamWireError) is an upstream body failure; valid
// source features the transcoder does not support (UnsupportedFeatureError),
// loss-policy rejections, and target-render failures stay local.
func conversionProvenance(err error) ExchangeProvenance {
	if _, ok := errors.AsType[*UpstreamWireError](err); ok {
		return ProvenanceUpstreamBodyError
	}
	return ProvenanceLocalResponseConversionError
}

// storeGeminiCallSignatures retains the thought signatures a Gemini upstream
// attached to its function calls, keyed by the client-visible call id, so a
// later turn replays them through RenderGeminiRequest. A nil store is an
// empty store: nothing is retained and the renderer falls back to the
// documented placeholder.
func (h *TranscodeHandler) storeGeminiCallSignatures(context *ExchangeContext, response CanonicalResponse) {
	if h.cfg.GeminiSignatures == nil || len(response.Source.GeminiCallSignatures) == 0 {
		return
	}
	scope := h.cfg.GeminiSignatureScope
	if context != nil {
		scope = context.GeminiSignatureScope
	}
	for _, call := range response.Source.GeminiCallSignatures {
		key := h.cfg.GeminiSignatures.Key(scope, call.CallID, call.Namespace, call.Function, call.Arguments)
		h.cfg.GeminiSignatures.Put(key, call.Signature)
	}
}

// decodeUpstreamResponse decodes a reply of the mapping's upstream dialect
// into the canonical IR. The output dialect is determined by the CLIENT
// protocol, never by the upstream protocol.
func (h *TranscodeHandler) decodeUpstreamResponse(body []byte, context *ExchangeContext) (CanonicalResponse, ConversionReport, error) {
	switch upstream := h.cfg.Mapping.UpstreamProtocol; upstream {
	case UpstreamChatCompletions:
		response, report, err := DecodeChatResponseWithPolicy(body, context.Capabilities, context.LossPolicy, context.ToolNames)
		if err != nil {
			return response, report, err
		}
		// The replay facts decode the message members the strict decoder maps
		// for display; they are only needed when a mode or an extension is in
		// play.
		facts, haveFacts, factsErr := chatReplayFactsOrLoss(body, context, &report)
		if factsErr != nil {
			return CanonicalResponse{}, ConversionReport{}, factsErr
		}
		if !haveFacts {
			return response, report, nil
		}
		if context.chatReplayMode() != "" {
			if err := sealChatReasoning(&response, facts, context, &report); err != nil {
				return CanonicalResponse{}, report, err
			}
		}
		if err := noteUpstreamTransformations(context, &report, TransformationDialectChat,
			"input_transformations", facts.InputTransformations); err != nil {
			return CanonicalResponse{}, report, err
		}
		return response, report, nil
	case UpstreamResponses:
		response, err := DecodeResponsesResponse(body)
		var report ConversionReport
		if err == nil {
			// The upstream's input_transformations extension is an
			// observability fact, never a decode failure.
			var envelope struct {
				InputTransformations json.RawMessage `json:"input_transformations"`
			}
			if jsonErr := json.Unmarshal(body, &envelope); jsonErr == nil {
				err = noteUpstreamTransformations(context, &report, TransformationDialectResponses, "input_transformations", envelope.InputTransformations)
			}
		}
		return response, report, err
	case UpstreamMessages:
		return decodeMessagesResponse(body, context)
	case UpstreamGemini:
		return decodeGeminiReply(body, context)
	case UpstreamInteractions:
		return decodeInteractionsResponse(body, context)
	default:
		return CanonicalResponse{}, ConversionReport{}, fmt.Errorf("unsupported upstream protocol %q", upstream)
	}
}

// renderClientResponse renders a reply in the mapping's client dialect.
func (h *TranscodeHandler) renderClientResponse(response CanonicalResponse, context *ExchangeContext) ([]byte, ConversionReport, error) {
	switch client := h.cfg.Mapping.ClientProtocol; client {
	case ClientResponses:
		return RenderResponsesResponse(response, context)
	case ClientMessages:
		return RenderMessagesResponse(response, context)
	case ClientGemini:
		return RenderGeminiResponse(response, context)
	case ClientInteractions:
		return RenderInteractionsResponse(response, context)
	default:
		return nil, ConversionReport{}, fmt.Errorf("unsupported client protocol %q", client)
	}
}

// copyResponseHeaders copies the upstream response headers a transcoded
// route is allowed to expose to the client-facing origin: the request-id
// family and the provider rate-limit informational headers. Everything else — Set-Cookie and other control headers,
// entity metadata, and provider extension headers — is stripped: the
// translated response is a new representation and the client's origin must
// not receive cross-provider control signals.
func (h *TranscodeHandler) copyResponseHeaders(dst, src http.Header) {
	for name, values := range src {
		if !isAllowedResponseHeader(name) {
			continue
		}
		for _, value := range values {
			dst.Add(name, value)
		}
	}
}

// isAllowedResponseHeader reports whether an upstream response header may be
// exposed on a transcoded route. The allowed set is the request-id family and
// the rate-limit informational headers of the pinned providers (OpenAI
// x-ratelimit-*, Anthropic anthropic-ratelimit-*), plus Retry-After.
func isAllowedResponseHeader(name string) bool {
	lower := strings.ToLower(name)
	switch lower {
	case "x-request-id", "request-id", "x-amzn-requestid",
		"x-amz-request-id", "x-amz-id-2", "retry-after", "x-should-retry":
		return true
	}
	return strings.HasPrefix(lower, "x-ratelimit-") ||
		strings.HasPrefix(lower, "anthropic-ratelimit-")
}

// isEventStream reports whether the response is an SSE stream, matched by
// media type exactly — text/event-streaming and other lookalikes are not
// streams.
func isEventStream(resp *http.Response) bool {
	mediaType, _, err := mime.ParseMediaType(resp.Header.Get("Content-Type"))
	return err == nil && isEventStreamMediaType(mediaType)
}

// ChatGPT subscription Responses always stream, but the service can send
// the SSE representation without its media type or with text/plain. Restrict
// this correction to those observed types; the SSE lifecycle validator still
// rejects malformed or truncated bodies.
func isSubscriptionEventStream(resp *http.Response) bool {
	value := strings.TrimSpace(resp.Header.Get("Content-Type"))
	if value == "" {
		return true
	}
	mediaType, _, err := mime.ParseMediaType(value)
	return err == nil && mediaType == "text/plain"
}

// isJSON reports whether the response is JSON: the application/json media
// type or a structured-syntax-suffix member of the JSON family
// (application/*+json). application/notjson and other lookalikes are not
// JSON. The structured-syntax suffix "+json" matches
// only within the application tree:
// text/example+json is NOT JSON, per RFC 6839 — the suffix is only defined
// for application/*.
func isJSON(resp *http.Response) bool {
	mediaType, _, err := mime.ParseMediaType(resp.Header.Get("Content-Type"))
	if err != nil {
		return false
	}
	if mediaType == "application/json" {
		return true
	}
	base, _, ok := strings.Cut(mediaType, "/")
	if !ok || base != "application" {
		return false
	}
	return strings.HasSuffix(mediaType, "+json")
}
