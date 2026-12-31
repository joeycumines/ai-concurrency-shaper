package transcode

import (
	"encoding/json"
	"errors"
	"fmt"
	"strings"

	"github.com/joeycumines/ai-concurrency-shaper/internal/transcode/wire"
)

// subscriptionFrameState remembers authoritative output_item.done snapshots.
// The Codex backend can omit terminal output when it has already streamed the
// complete items. Reconstruction applies only to a configured subscription.
type subscriptionFrameState struct {
	items map[int]json.RawMessage
	bytes int
	// sequence is the highest sequence number observed, so an error frame that
	// carries none can take the next one.
	sequence             int64
	lastResponseSequence int64
	hasResponseSequence  bool
	// onErrorStatus receives the status an in-band error frame carries.
	onErrorStatus func(int)
	// onRateLimits receives each in-band codex.rate_limits telemetry frame the
	// stream consumes, so vendor quota reaches the metrics on every transport
	// (the WebSocket generation stream observes the same frames).
	onRateLimits func([]byte)
	onMetadata   func() error
}

func (s *subscriptionFrameState) process(frame SSEEvent) (SSEEvent, error) {
	if len(frame.Data) == 0 {
		return frame, nil
	}
	var probe struct {
		Type     string          `json:"type"`
		Status   *int            `json:"status"`
		Sequence *int64          `json:"sequence_number"`
		Index    *int            `json:"output_index"`
		Item     json.RawMessage `json:"item"`
		Response json.RawMessage `json:"response"`
	}
	if err := json.Unmarshal(frame.Data, &probe); err != nil {
		return frame, err
	}
	if frame.Event != "" {
		if err := validateEventNameMatchesJSONType(frame); err != nil {
			return frame, err
		}
	}
	if strings.HasPrefix(probe.Type, "response.") && probe.Sequence != nil {
		if *probe.Sequence < 0 || (s.hasResponseSequence && *probe.Sequence <= s.lastResponseSequence) {
			return frame, errors.New("subscription response sequence is not strictly increasing")
		}
		s.lastResponseSequence = *probe.Sequence
		s.hasResponseSequence = true
	}
	if probe.Sequence != nil && *probe.Sequence > s.sequence {
		s.sequence = *probe.Sequence
	}
	if probe.Type == "error" && s.onErrorStatus != nil && probe.Status != nil && *probe.Status >= 400 && *probe.Status <= 599 {
		s.onErrorStatus(*probe.Status)
	}
	switch probe.Type {
	case "error":
		return s.flattenError(frame, probe.Sequence)
	case "codex.rate_limits":
		if s.onRateLimits != nil {
			s.onRateLimits(frame.Data)
		}
		return SSEEvent{}, nil
	case "codex.response.metadata":
		return SSEEvent{}, nil
	case "response.metadata":
		var metadata struct {
			Type       string                     `json:"type"`
			ResponseID string                     `json:"response_id"`
			Metadata   map[string]json.RawMessage `json:"metadata"`
			Headers    map[string]json.RawMessage `json:"headers"`
			Sequence   wire.Field[int64]          `json:"sequence_number"`
		}
		if err := wire.DecodeTolerant(frame.Data, &metadata); err != nil {
			return frame, err
		}
		if metadata.Sequence.Null {
			return frame, errors.New("subscription metadata sequence cannot be null")
		}
		if s.onMetadata == nil {
			return frame, nil
		}
		if err := s.onMetadata(); err != nil {
			return SSEEvent{}, err
		}
		return SSEEvent{}, nil
	case "response.output_item.done":
		if probe.Index == nil || *probe.Index < 0 || *probe.Index >= 4096 || len(probe.Item) == 0 {
			return frame, errors.New("invalid subscription output item snapshot")
		}
		if s.items == nil {
			s.items = make(map[int]json.RawMessage)
		}
		if _, exists := s.items[*probe.Index]; exists {
			return frame, errors.New("duplicate subscription output item snapshot")
		}
		s.bytes += len(probe.Item)
		if s.bytes > 32<<20 {
			return frame, errors.New("subscription output snapshots exceed limit")
		}
		s.items[*probe.Index] = probe.Item
	case "response.completed", "response.incomplete":
		if len(s.items) == 0 {
			return frame, nil
		}
		var response map[string]json.RawMessage
		if err := json.Unmarshal(probe.Response, &response); err != nil {
			return frame, err
		}
		var output []json.RawMessage
		if raw, ok := response["output"]; ok {
			if err := json.Unmarshal(raw, &output); err != nil {
				return frame, err
			}
		}
		if len(output) != 0 {
			return frame, nil
		}
		// The backend's empty or absent output is corrected only from fully completed,
		// contiguous snapshots. Never fabricate missing or partial items.
		output = make([]json.RawMessage, len(s.items))
		for index, item := range s.items {
			if index >= len(output) {
				return frame, fmt.Errorf("subscription output item snapshot gap at index %d", index)
			}
			output[index] = item
		}
		var err error
		response["output"], err = json.Marshal(output)
		if err != nil {
			return frame, err
		}
		var event map[string]json.RawMessage
		if err := json.Unmarshal(frame.Data, &event); err != nil {
			return frame, err
		}
		event["response"], err = json.Marshal(response)
		if err != nil {
			return frame, err
		}
		frame.Data, err = json.Marshal(event)
		return frame, err
	}
	return frame, nil
}

// flattenError rewrites the backend's nested error object into the Responses
// error event, whose code, message and param sit at the top level. Without it
// the client would read a complaint about the frame's shape instead of the
// upstream's own message. A frame that already has a top-level message, or
// names no error at all, passes through unchanged.
func (s *subscriptionFrameState) flattenError(frame SSEEvent, sequence *int64) (SSEEvent, error) {
	var event struct {
		Message string `json:"message"`
		Error   struct {
			Type    json.RawMessage `json:"type"`
			Code    json.RawMessage `json:"code"`
			Message string          `json:"message"`
			Param   json.RawMessage `json:"param"`
		} `json:"error"`
	}
	if wire.DecodeTolerant(frame.Data, &event) != nil {
		// Corrupt wire is never repaired here: the event decoder refuses it.
		return frame, nil
	}
	code := firstNonEmpty(rawScalarString(event.Error.Code), rawScalarString(event.Error.Type))
	message := firstNonEmpty(event.Error.Message, code)
	if event.Message != "" || message == "" {
		return frame, nil
	}
	next := s.sequence + 1
	if sequence != nil {
		next = *sequence
	}
	var err error
	frame.Data, err = MarshalResponsesEvent(ResponseErrorEvent{
		Type:           "error",
		SequenceNumber: next,
		Code:           code,
		Message:        message,
		Param:          rawScalarString(event.Error.Param),
	})
	return frame, err
}
