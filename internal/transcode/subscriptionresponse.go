package transcode

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
)

// subscriptionJSONResponse consumes a complete upstream Responses SSE
// exchange before rendering one downstream JSON response. The same strict
// lifecycle validator used by streaming converters checks every model event.
func (h *TranscodeHandler) subscriptionJSONResponse(w http.ResponseWriter, r *http.Request, resp *http.Response, exchange *ExchangeContext) {
	body, err := readSubscriptionTerminal(resp.Body, h.cfg.BodyLimits, func() error {
		return exchange.subscriptionResponseReport.Lose(exchange.lossPolicy(), FeatureResponsesMetadata, "response.metadata", "subscription response metadata has no client equivalent")
	}, func(status int) {
		exchange.inBandStatus = Optional[int]{Value: status, Set: true}
	}, h.cfg.RateLimitsObserver)
	_ = resp.Body.Close() // The upstream segment has ended, or is being abandoned.
	if err != nil {
		if r.Context().Err() != nil && isContextCancellationError(err) {
			h.recordOutcome(r, Outcome{Provenance: ProvenanceClientAbort, ClientAborted: true})
			return
		}
		apiErr := CanonicalAPIError{
			Status: http.StatusBadGateway, Type: "api_error", Code: "upstream_body_error",
			Message: h.boundErrorMessage(err.Error()),
		}
		if exchange.inBandStatus.Set {
			// The stream's own error frame named the upstream status; it is
			// what this exchange observed even though the HTTP status was 200.
			apiErr = normalizeCanonicalError(CanonicalAPIError{Status: exchange.inBandStatus.Value, Message: apiErr.Message})
			h.writeUpstreamSemanticFailure(r, w, apiErr, exchange.inBandStatus.Value)
			return
		}
		provenance := ProvenanceUpstreamBodyError
		if _, ok := errors.AsType[*UnsupportedFeatureError](err); ok {
			// A valid event this conversion does not support is a local
			// failure, exactly as on the streaming path.
			provenance = ProvenanceLocalResponseConversionError
			apiErr.Code = "response_conversion_error"
		}
		h.writeDialectHTTPError(r, w, apiErr, provenance)
		return
	}
	resp.Body = io.NopCloser(bytes.NewReader(body))
	resp.Header.Set("Content-Type", "application/json")
	h.jsonResponse(w, r, resp, exchange)
}

func readSubscriptionTerminal(body io.Reader, limits BodyLimits, onMetadata func() error, onErrorStatus func(int), onRateLimits func([]byte)) ([]byte, error) {
	limit := limits.SuccessfulResponseBytes
	if limit <= 0 {
		limit = 32 << 20
	}
	bounded := &io.LimitedReader{R: body, N: limit + 1}
	reader := NewSSEReaderWithLimits(bounded, limits.SSELineBytes, limits.SSEFrameBytes)
	reader.subscriptionFrames = &subscriptionFrameState{onMetadata: onMetadata, onErrorStatus: onErrorStatus, onRateLimits: onRateLimits}
	fsm := newResponsesStreamFSM()
	for {
		frame, err := reader.Next()
		if err != nil && !errors.Is(err, io.EOF) {
			return nil, err
		}
		if bounded.N == 0 {
			return nil, errors.New("subscription response exceeds the configured limit")
		}
		if len(frame.Data) == 0 {
			if errors.Is(err, io.EOF) {
				return nil, errStreamTruncated
			}
			continue
		}
		// The frame state has already checked the event name and consumed the
		// transport telemetry.
		var probe struct {
			Response json.RawMessage `json:"response"`
		}
		if err := json.Unmarshal(frame.Data, &probe); err != nil {
			return nil, err
		}
		event, err := decodeResponsesSSEEvent(frame.Data)
		if err != nil {
			return nil, err
		}
		if err := fsm.Validate(event); err != nil {
			return nil, err
		}
		switch e := event.(type) {
		case ResponseCompletedEvent, ResponseIncompleteEvent, ResponseFailedEvent:
			// Retain the terminal's original envelope, including tolerated
			// response-level vendor extensions consumed by the batch decoder.
			return probe.Response, nil
		case ResponseErrorEvent:
			return nil, fmt.Errorf("subscription response failed: %s", e.Message)
		}
	}
}
