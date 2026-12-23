package transcode

import (
	"encoding/json"
	"errors"
	"fmt"
)

// subscriptionFrameState remembers authoritative output_item.done snapshots.
// The Codex backend can omit terminal output when it has already streamed the
// complete items. Reconstruction applies only to a configured subscription.
type subscriptionFrameState struct {
	items map[int]json.RawMessage
	bytes int
	// onErrorStatus receives the status an in-band error frame carries.
	onErrorStatus func(int)
	// onRateLimits receives each in-band codex.rate_limits telemetry frame the
	// stream consumes, so vendor quota reaches the metrics on every transport
	// (the WebSocket generation stream observes the same frames).
	onRateLimits func([]byte)
}

func (s *subscriptionFrameState) process(frame SSEEvent) (SSEEvent, error) {
	if len(frame.Data) == 0 {
		return frame, nil
	}
	var probe struct {
		Type     string          `json:"type"`
		Status   *int            `json:"status"`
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
	if probe.Type == "error" && s.onErrorStatus != nil && probe.Status != nil && *probe.Status >= 400 && *probe.Status <= 599 {
		s.onErrorStatus(*probe.Status)
	}
	switch probe.Type {
	case "codex.rate_limits":
		if s.onRateLimits != nil {
			s.onRateLimits(frame.Data)
		}
		return SSEEvent{}, nil
	case "codex.response.metadata":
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
		if err := json.Unmarshal(response["output"], &output); err != nil {
			return frame, err
		}
		if len(output) != 0 {
			return frame, nil
		}
		// The backend's empty array is corrected only from fully completed,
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
