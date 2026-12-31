package transcode

import (
	"errors"
	"fmt"
	"io"
	"net/http"
	"time"

	"github.com/joeycumines/ai-concurrency-shaper/internal/circuitbreaker"
)

// streamResponse translates an upstream SSE stream into client SSE events,
// delegating copy and cancellation to stream.Proxy and sealing downstream
// writes before returning.
func (h *TranscodeHandler) streamResponse(
	w http.ResponseWriter,
	r *http.Request,
	resp *http.Response,
	context *ExchangeContext,
	receivedAt time.Time,
) {
	converter, err := h.newFrameConverter(context)
	if err != nil {
		// writeLocalError -> writeDialectHTTPError records the outcome
		// exactly once.
		h.logRequestError(r, fmt.Errorf("[%s] build stream converter: %s", ProvenanceLocalRequestConversionError, h.boundErrorMessage(err.Error())))
		h.writeLocalError(r, w,
			http.StatusInternalServerError, "build stream converter: "+err.Error(),
			ProvenanceLocalRequestConversionError)
		return
	}
	if context.subscriptionMediaTypeNote {
		if err := converter.ConversionReport().Note(FeatureMetadata, "response.headers.content-type", "subscription SSE carried a missing or plain-text media type"); err != nil {
			h.writeLocalError(r, w, http.StatusInternalServerError, "record response media type note", ProvenanceLocalResponseConversionError)
			return
		}
	}

	// Copy entity headers without Connection (the SSE writer must not
	// reintroduce a hop-by-hop header, which is invalid for HTTP/2) and
	// without transformed-representation headers: the translated stream is
	// a different representation than the upstream body, so Content-Length,
	// ETag, and Digest from the upstream would be stale and corrupting.
	// Connection-nominated tokens are resolved from the upstream source
	// before the copy (the copy itself skips the Connection header).
	RemoveHopByHopHeaders(resp.Header)
	h.copyResponseHeaders(w.Header(), resp.Header)
	RemoveTransformedRepresentationHeaders(w.Header())
	w.Header().Set("Content-Type", "text/event-stream")
	w.Header().Set("Cache-Control", "no-cache")
	w.WriteHeader(resp.StatusCode)

	// A Gemini upstream can ask for more hops: the reader switches bodies so the
	// converter sees one continuous stream.
	body := io.ReadCloser(resp.Body)
	hopActive := false
	if handle := context.streamContinuation; handle != nil {
		hops := 0
		if h.cfg.Mapping.AutoContinue {
			maxHops := MaxContinuations(h.cfg.Mapping.MaxContinuations)
			handle.auto = func(string) bool {
				if hops >= maxHops {
					context.noteContinuationHop("hop_limit")
					return false
				}
				if r.Context().Err() != nil {
					context.noteContinuationHop("client_canceled")
					return false
				}
				hops++
				return true
			}
		}
		body = newContinuationReader(r, handle, resp.Body, func(hop *http.Request) (io.ReadCloser, error) {
			if hopActive && handle.ready {
				context.noteContinuationHop("completed")
				hopActive = false
			}
			if !handle.hopPending() || !handle.ready {
				return nil, nil
			}
			next, err := h.openContinuationHop(hop, context, handle.takePending())
			hopActive = err == nil
			return next, err
		})
	}

	sourceReader := NewSSEReaderWithLimits(
		body,
		h.cfg.BodyLimits.SSELineBytes,
		h.cfg.BodyLimits.SSEFrameBytes,
	)
	if context.subscriptionCredential.AccessToken != "" {
		sourceReader.subscriptionFrames = &subscriptionFrameState{onMetadata: func() error {
			return converter.ConversionReport().Lose(context.lossPolicy(), FeatureResponsesMetadata, "response.metadata", "subscription response metadata has no client equivalent")
		}, onErrorStatus: func(status int) {
			context.inBandStatus = Optional[int]{Value: status, Set: true}
		}, onRateLimits: h.cfg.RateLimitsObserver}
	}
	if h.cfg.Mapping.UpstreamProtocol == UpstreamResponses && h.cfg.Mapping.ClientProtocol != ClientGemini && context.sealsReasoning() {
		sourceReader.pairResponses = true
	}
	reader := newConvertingReaderWithLimits(sourceReader, converter,
		h.cfg.BodyLimits.GeneratedSSEFrameBytes,
		h.cfg.BodyLimits.GeneratedSSEBatchBytes,
		h.cfg.BodyLimits.ErrorMessageBytes,
	)
	var pingInterval time.Duration
	if h.cfg.Mapping.ClientProtocol == ClientMessages {
		pingInterval = h.cfg.Mapping.AnthropicPingInterval
	}
	reader.onTerminal = func() { commitPendingSignatures(context) }
	observation := runTranslatedStream(r.Context(), w, body, reader, pingInterval)
	// The copy goroutine is not joined when the client leaves: stop conversion
	// so nothing below races it.
	reader.stop()

	// DownstreamComplete reflects the actual write state, not the
	// classification bucket: a converted upstream error frame whose
	// downstream write failed was never delivered, and the exchange must
	// not be recorded as a clean completion. The streaming path needs no
	// short-write check of its own: every downstream frame is written
	// through sealedSSEWriter.writeAll, which treats a partial write as
	// io.ErrShortWrite, and the writer's first error surfaces as WriterErr.
	downstreamComplete := observation.WriterErr == nil && observation.SealErr == nil

	// Classify the outcome from explicit provenance. The classification is
	// recorded on the outcome  so downstream sinks
	// observe the truthful stream bucket for every exchange, not the zero
	// value.
	var outcome Outcome
	classification := classifyStreamObservation(observation)
	if hopActive {
		switch classification {
		case streamOutcomeSuccess:
			context.noteContinuationHop("completed")
		case streamOutcomeClientAbort, streamOutcomeDownstreamFailure:
			context.noteContinuationHop("client_canceled")
		case streamOutcomeLocalConversionFailure:
			// The hop did not fail upstream: the conversion did.
			context.noteContinuationHop("local_error")
		default:
			context.noteContinuationHop("upstream_error")
		}
	}
	outcome.StreamOutcome = classification
	switch classification {
	case streamOutcomeSuccess:
		outcome.UpstreamAttempted = true
		outcome.UpstreamStatus = Optional[int]{Value: resp.StatusCode, Set: true}
		outcome.Provenance = ProvenanceUpstreamHTTP
		outcome.DownstreamComplete = downstreamComplete
	case streamOutcomeClientAbort:
		outcome.UpstreamAttempted = true
		outcome.UpstreamStatus = Optional[int]{Value: resp.StatusCode, Set: true}
		outcome.Provenance = ProvenanceClientAbort
		outcome.ClientAborted = true
	case streamOutcomeUpstreamFailure:
		outcome.UpstreamAttempted = true
		outcome.UpstreamStatus = Optional[int]{Value: resp.StatusCode, Set: true}
		outcome.Provenance = ProvenanceUpstreamBodyError
		outcome.UpstreamFailure = true
		outcome.DownstreamComplete = downstreamComplete
		outcome.ErrorDetail = h.streamFailureDetail(observation)
		// A hold signaled on the streamed response is a header fact that
		// survives the failed stream, anchored at the TRUE header-receipt
		// time captured when the upstream response arrived: the remaining
		// hold excludes the stream duration, exactly as the JSON error
		// writers record it. Set=true whenever the upstream signaled, even
		// when already expired.
		outcome.RetryAfter = Optional[time.Duration]{
			Value: circuitbreaker.ParseRetryAfter(resp.Header, receivedAt, time.Now()),
			Set:   resp.Header.Get("Retry-After") != "",
		}
	case streamOutcomeLocalConversionFailure:
		outcome.UpstreamAttempted = true
		outcome.UpstreamStatus = Optional[int]{Value: http.StatusBadGateway, Set: true}
		outcome.Provenance = ProvenanceLocalResponseConversionError
		outcome.LocalFailure = true
		outcome.CircuitRejected = errors.Is(observation.ReaderErr, circuitbreaker.ErrCircuitOpen)
		outcome.DownstreamComplete = downstreamComplete
		h.logStreamConversionError(r, observation.ReaderErr)
	case streamOutcomeDownstreamFailure:
		outcome.UpstreamAttempted = true
		outcome.UpstreamStatus = Optional[int]{Value: resp.StatusCode, Set: true}
		outcome.Provenance = ProvenanceDownstreamWriteError
	default:
		outcome.UpstreamAttempted = true
		outcome.UpstreamStatus = Optional[int]{Value: resp.StatusCode, Set: true}
		outcome.Provenance = ProvenanceUpstreamHTTP
		outcome.DownstreamComplete = downstreamComplete
	}
	if context.inBandStatus.Set {
		// The upstream's own in-band error status is what this exchange
		// observed after the commit. The committed 200 stays the status the
		// client received (and the status metrics count).
		outcome.UpstreamAttempted = true
		outcome.UpstreamStatus = context.inBandStatus
		outcome.UpstreamFailure = semanticFailureIsUpstream(context.inBandStatus.Value)
		if outcome.ErrorDetail == "" {
			outcome.ErrorDetail = fmt.Sprintf("the upstream reported an in-band error (%d)", context.inBandStatus.Value)
		}
	}
	if context.LaterHopStatus.Set {
		// A later hop's own error classifies the exchange, exactly as it
		// does without streaming: the hop answered, so the exchange is an
		// upstream HTTP outcome, and only a failure status feeds the breaker.
		outcome.UpstreamAttempted = true
		outcome.UpstreamStatus = context.LaterHopStatus
		outcome.UpstreamFailure = context.LaterHopFailure
		outcome.RetryAfter = context.LaterHopRetryAfter
		if classification == streamOutcomeUpstreamFailure {
			outcome.Provenance = ProvenanceUpstreamHTTP
		}
	}
	h.recordOutcome(r, outcome)
	// Thought signatures are kept only on success: a truncated, aborted, or
	// failed stream, including one whose terminal could not be written, never
	// retains a signature the client did not receive.
	settlePendingSignatures(context, classification == streamOutcomeSuccess)
	// The streamed classification ran: the diagnostic record may now report
	// StreamOutcome (its zero value is a success, so an exchange that never
	// reached this point must not claim one).
	flowFromContext(r.Context()).setStreamClassified()
	// Response-side approved losses are logged with the same fidelity as
	// request-side losses.
	h.logConversionReport(*converter.ConversionReport(), r, "response")
	// Opt-in continuity for streams: on a successful Responses-client
	// stream, retain the conversation that produced the emitted id
	// (request turns + terminal assistant turns) so a follow-up works
	// exactly like the non-streaming path. Any converter implementing
	// continuityTurnSource participates; every other direction is a no-op.
	if classification == streamOutcomeSuccess && h.cfg.Continuity != nil &&
		(h.cfg.Mapping.ClientProtocol == ClientResponses || h.cfg.Mapping.ClientProtocol == ClientInteractions) {
		if src, ok := converter.(continuityTurnSource); ok && src != nil {
			if id, turns, depth, omitted, ok := src.continuityTurns(context.RequestTurns, context.RequestDepth); ok {
				if omitted > 0 {
					h.logRequestError(r, fmt.Errorf(
						"[%s] continuity retained history omitted %d item(s) that cannot be replayed; a follow-up previous_response_id replays without them",
						ProvenanceLocalResponseConversionError, omitted,
					))
				}
				store := context.storagePreference()
				storeFalse := store != nil && !*store
				h.recordContinuity(r, context, id, turns, depth, storeFalse)
			}
		}
	}
}

// streamFailureDetail returns the bounded operator-facing reason for an
// upstream stream failure: the converter's own error when there is one (a
// converted upstream error frame normally has no reader error), and the
// observed classification otherwise.
func (h *TranscodeHandler) streamFailureDetail(o streamObservation) string {
	if o.ReaderErr != nil && !errors.Is(o.ReaderErr, io.EOF) {
		// The reader error can embed an outbound URL; sanitize it exactly
		// like the transport site before it enters the log.
		return h.boundErrorMessage(sanitizeUpstreamTransportError(o.ReaderErr).Error())
	}
	if o.SawUpstreamErrorFrame {
		return "the upstream sent an error frame mid-stream"
	}
	return "the upstream stream ended without a terminal event"
}

// openContinuationHop dials the next continuation hop and returns its body.
func (h *TranscodeHandler) openContinuationHop(r *http.Request, context *ExchangeContext, token string) (io.ReadCloser, error) {
	resp, receivedAt, err := h.dialContinuationHop(r, context, token)
	if err != nil {
		switch {
		case r.Context().Err() != nil && isContextCancellationError(err):
			context.noteContinuationHop("client_canceled")
		case errors.Is(err, errContinuationHopLocal):
			context.noteContinuationHop("local_error")
		default:
			context.noteContinuationHop("upstream_error")
		}
		if errors.Is(err, circuitbreaker.ErrCircuitOpen) {
			// The failure that opened the circuit is already recorded; the
			// rejection itself says nothing about the upstream.
			err = fmt.Errorf("%w: %w", errContinuationHopLocal, err)
		}
		return nil, err
	}
	if resp.StatusCode < http.StatusOK || resp.StatusCode >= http.StatusMultipleChoices {
		defer resp.Body.Close()
		context.noteContinuationHop("upstream_error")
		apiErr, readErr := ReadCanonicalUpstreamError(resp, h.cfg.Mapping.UpstreamProtocol, h.cfg.BodyLimits.ErrorResponseBytes)
		if readErr != nil {
			apiErr.Message = "read upstream error body: " + readErr.Error()
		}
		// The later hop's status and hold signal are the exchange's
		// definitive observed outcome.
		now := time.Now()
		context.LaterHopStatus = Optional[int]{Value: resp.StatusCode, Set: true}
		context.LaterHopFailure = circuitbreaker.IsFailureStatusWithHeaders(resp.StatusCode, resp.Header, receivedAt, now)
		context.LaterHopRetryAfter = Optional[time.Duration]{
			Value: circuitbreaker.ParseRetryAfter(resp.Header, receivedAt, now),
			Set:   resp.Header.Get("Retry-After") != "",
		}
		return nil, fmt.Errorf("continuation hop upstream status %d: %s", resp.StatusCode, apiErr.Message)
	}
	return resp.Body, nil
}

// newFrameConverter builds the direction-specific stream converter.
func (h *TranscodeHandler) newFrameConverter(
	context *ExchangeContext,
) (frameConverter, error) {
	client := h.cfg.Mapping.ClientProtocol
	upstream := h.cfg.Mapping.UpstreamProtocol

	idPrefix := "resp_"
	if client == ClientInteractions {
		idPrefix = "interaction_"
	}
	responseID := context.IDs.New(idPrefix)
	createdAt := nowUnix()
	model := context.RequestedClientModel

	// Continuation handles travel from the Gemini upstream state to the client
	// sink through this shared handle.
	continuation := &continuationHandle{}
	// An Interactions client is a Gemini client that spells its chunks another
	// way.
	geminiClient := func() *geminiStreamClientState {
		state := newGeminiStreamClientState(context, upstream, h.cfg.Mapping.LossPolicy, responseID, model)
		if client == ClientInteractions {
			state.interactions = newInteractionsEncoder(responseID, model)
		}
		continuation.deliver = func(token string) error {
			state.continuationToken = token
			state.continuation = continuation
			return nil
		}
		return state
	}
	google := client == ClientGemini || client == ClientInteractions
	if upstream == UpstreamGemini || upstream == UpstreamInteractions {
		// The same handle feeds the hop reader and the client terminal.
		context.streamContinuation = continuation
	}
	geminiItems := func(echo *ResponsesRequestEcho) *geminiResponsesStreamState {
		state := newGeminiResponsesStreamState(
			context, h.cfg.Mapping.LossPolicy, h.cfg.Mapping.ChatCapabilities, responseID, model, createdAt, echo,
		)
		state.continuation = continuation
		return state
	}
	sink := func() responsesSink {
		switch {
		case google:
			return geminiClientSink{geminiClient()}
		case client == ClientMessages:
			return messagesClientSink{newAnthropicResponsesStreamState(
				context, h.cfg.Mapping.LossPolicy, h.cfg.Mapping.ChatCapabilities, context.IDs.New("msg_"), model, createdAt,
			)}
		}
		return responsesClientSink{}
	}

	switch {
	case upstream == UpstreamInteractions:
		items := geminiItems(context.OriginalResponsesRequest)
		return &composedConverter{source: interactionsSource{newInteractionsUpstreamState(items)}, sink: sink()}, nil

	case client == ClientInteractions && upstream == UpstreamGemini:
		return &composedConverter{source: geminiSource{newGeminiToResponsesConverter(geminiItems(nil))}, sink: sink()}, nil

	case client == ClientResponses && upstream == UpstreamChatCompletions:
		state := newChatResponsesStreamState(
			context,
			h.cfg.Mapping.LossPolicy,
			h.cfg.Mapping.ChatCapabilities,
			responseID,
			model,
			createdAt,
			context.OriginalResponsesRequest,
		)
		return newChatToResponsesConverter(state), nil

	case client == ClientResponses && upstream == UpstreamMessages:
		state := newAnthropicUpstreamResponsesStreamState(responseID, model, h.cfg.Mapping.LossPolicy)
		state.ctx, state.echo = context, context.OriginalResponsesRequest
		return newMessagesToResponsesConverter(state), nil

	case google && upstream == UpstreamChatCompletions:
		chat := newChatResponsesStreamState(
			context,
			h.cfg.Mapping.LossPolicy,
			h.cfg.Mapping.ChatCapabilities,
			responseID,
			model,
			createdAt,
			nil, // Responses envelope is internal to the composition
		)
		gemini := geminiClient()
		return newChatToGeminiConverter(chat, gemini), nil

	case google && upstream == UpstreamResponses:
		return newResponsesToGeminiConverter(geminiClient()), nil

	case google && upstream == UpstreamMessages:
		upstreamState := newAnthropicUpstreamResponsesStreamState(responseID, model, h.cfg.Mapping.LossPolicy)
		upstreamState.ctx = context
		gemini := geminiClient()
		return newMessagesToGeminiConverter(upstreamState, gemini), nil

	case client == ClientMessages && upstream == UpstreamResponses:
		state := newAnthropicResponsesStreamState(
			context,
			h.cfg.Mapping.LossPolicy,
			h.cfg.Mapping.ChatCapabilities,
			context.IDs.New("msg_"),
			model,
			createdAt,
		)
		return newResponsesToAnthropicConverter(state), nil

	case client == ClientResponses && upstream == UpstreamGemini:
		state := newGeminiResponsesStreamState(
			context,
			h.cfg.Mapping.LossPolicy,
			h.cfg.Mapping.ChatCapabilities,
			responseID,
			model,
			createdAt,
			context.OriginalResponsesRequest,
		)
		state.continuation = continuation
		return newGeminiToResponsesConverter(state), nil

	case client == ClientMessages && upstream == UpstreamGemini:
		gemini := newGeminiResponsesStreamState(
			context,
			h.cfg.Mapping.LossPolicy,
			h.cfg.Mapping.ChatCapabilities,
			responseID,
			model,
			createdAt,
			nil, // Responses envelope is internal to the composition
		)
		gemini.continuation = continuation
		anthropic := newAnthropicResponsesStreamState(
			context,
			h.cfg.Mapping.LossPolicy,
			h.cfg.Mapping.ChatCapabilities,
			context.IDs.New("msg_"),
			model,
			createdAt,
		)
		return newGeminiToAnthropicConverter(gemini, anthropic), nil

	case client == ClientMessages && upstream == UpstreamChatCompletions:
		chat := newChatResponsesStreamState(
			context,
			h.cfg.Mapping.LossPolicy,
			h.cfg.Mapping.ChatCapabilities,
			responseID,
			model,
			createdAt,
			nil, // Responses envelope is internal to the composition
		)
		anthropic := newAnthropicResponsesStreamState(
			context,
			h.cfg.Mapping.LossPolicy,
			h.cfg.Mapping.ChatCapabilities,
			context.IDs.New("msg_"),
			model,
			createdAt,
		)
		return newChatToAnthropicConverter(chat, anthropic), nil

	default:
		return nil, fmt.Errorf(
			"unsupported stream direction %q -> %q",
			client,
			upstream,
		)
	}
}
