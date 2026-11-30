// Package geminiinteractions defines the wire shadow types for the Google
// Gemini Interactions API (/v1beta/interactions). Client requests decode
// strictly; upstream response envelopes decode tolerantly while step and
// stream-event unions stay strict.
package geminiinteractions

import (
	"encoding/json"
	"fmt"

	"github.com/joeycumines/ai-concurrency-shaper/internal/transcode/wire"
)

// Request is the POST /v1beta/interactions request body.
type Request struct {
	Model                 string          `json:"model"`
	Input                 json.RawMessage `json:"input"`
	SystemInstruction     string          `json:"system_instruction,omitempty"`
	Tools                 []Tool          `json:"tools,omitempty"`
	PreviousInteractionID string          `json:"previous_interaction_id,omitempty"`
	Store                 *bool           `json:"store,omitempty"`
	Background            *bool           `json:"background,omitempty"`
	Stream                *bool           `json:"stream,omitempty"`
	GenerationConfig      *GenConfig      `json:"generation_config,omitempty"`
}

// GenConfig carries optional generation controls.
type GenConfig struct {
	Temperature     *float64 `json:"temperature,omitempty"`
	TopP            *float64 `json:"top_p,omitempty"`
	MaxOutputTokens *int     `json:"max_output_tokens,omitempty"`
	StopSequences   []string `json:"stop_sequences,omitempty"`
}

// Tool declares a callable function tool.
type Tool struct {
	Type        string          `json:"type"`
	Name        string          `json:"name"`
	Description string          `json:"description,omitempty"`
	Parameters  json.RawMessage `json:"parameters,omitempty"`
}

// Step is one typed element in an Interaction's chronological steps array.
type Step struct {
	Type      string          `json:"type"` // user_input | thought | model_output | function_call | function_result
	Text      string          `json:"text,omitempty"`
	Signature string          `json:"signature,omitempty"`
	ID        string          `json:"id,omitempty"`
	CallID    string          `json:"call_id,omitempty"`
	Name      string          `json:"name,omitempty"`
	Arguments json.RawMessage `json:"arguments,omitempty"`
	Result    json.RawMessage `json:"result,omitempty"`
	IsError   bool            `json:"is_error,omitempty"`
}

// Validate enforces the closed step-type union and rejects contradictory union arms.
func (s Step) Validate() error {
	switch s.Type {
	case "user_input", "model_output":
		if s.CallID != "" || s.Name != "" || len(s.Arguments) > 0 || len(s.Result) > 0 || s.IsError {
			return fmt.Errorf("%s step carries tool-only fields", s.Type)
		}
		return nil
	case "thought":
		if s.CallID != "" || s.Name != "" || len(s.Arguments) > 0 || len(s.Result) > 0 || s.IsError {
			return fmt.Errorf("thought step carries tool-only fields")
		}
		return nil
	case "function_call":
		if s.Name == "" {
			return fmt.Errorf("function_call step requires name")
		}
		if len(s.Result) > 0 || s.IsError {
			return fmt.Errorf("function_call step carries function_result fields")
		}
		return nil
	case "function_result":
		if s.Name == "" && s.CallID == "" {
			return fmt.Errorf("function_result step requires call_id or name")
		}
		if len(s.Arguments) > 0 {
			return fmt.Errorf("function_result step carries function_call arguments")
		}
		return nil
	default:
		return fmt.Errorf("unknown interactions step type %q", s.Type)
	}
}

// Response is the non-streaming POST /v1beta/interactions response body.
type Response struct {
	ID     string `json:"id"`
	Model  string `json:"model,omitempty"`
	Status string `json:"status,omitempty"`
	Steps  []Step `json:"steps,omitempty"`
	Usage  *Usage `json:"usage,omitempty"`
}

// Usage reports token accounting for an interaction.
type Usage struct {
	InputTokens   *int64 `json:"input_tokens,omitempty"`
	OutputTokens  *int64 `json:"output_tokens,omitempty"`
	ThoughtTokens *int64 `json:"thought_tokens,omitempty"`
	CachedTokens  *int64 `json:"cached_tokens,omitempty"`
	TotalTokens   *int64 `json:"total_tokens,omitempty"`
}

// StreamEvent is one SSE event from POST /v1beta/interactions with stream=true.
type StreamEvent struct {
	EventType   string    `json:"event_type"` // interaction.created | step.start | step.delta | step.stop | interaction.completed | error
	StepIndex   int       `json:"step_index,omitempty"`
	Step        *Step     `json:"step,omitempty"`
	Delta       *Delta    `json:"delta,omitempty"`
	Interaction *Response `json:"interaction,omitempty"`
	Error       *APIError `json:"error,omitempty"`
}

// Delta carries incremental content for a step.delta event.
type Delta struct {
	Type      string `json:"type"` // text | thought | function_call_arguments
	Text      string `json:"text,omitempty"`
	Arguments string `json:"arguments,omitempty"`
	Signature string `json:"signature,omitempty"`
}

// APIError is an Interactions error payload.
type APIError struct {
	Code    string `json:"code,omitempty"`
	Message string `json:"message"`
}

// DecodeRequest strictly decodes a client Interactions request.
func DecodeRequest(body []byte) (Request, error) {
	var req Request
	if err := wire.Decode(body, &req); err != nil {
		return Request{}, err
	}
	if req.Model == "" {
		return Request{}, fmt.Errorf("interactions request: model is required")
	}
	return req, nil
}

// DecodeResponse tolerantly decodes an upstream Interactions response envelope
// while strictly validating every step union arm.
func DecodeResponse(body []byte) (Response, error) {
	var resp Response
	if err := wire.DecodeTolerant(body, &resp); err != nil {
		return Response{}, err
	}
	for i, s := range resp.Steps {
		if err := s.Validate(); err != nil {
			return Response{}, fmt.Errorf("steps[%d]: %w", i, err)
		}
	}
	return resp, nil
}

// DecodeStreamEvent tolerantly decodes an upstream Interactions SSE event
// while enforcing the closed event_type union.
func DecodeStreamEvent(body []byte) (StreamEvent, error) {
	var ev StreamEvent
	if err := wire.DecodeTolerant(body, &ev); err != nil {
		return StreamEvent{}, err
	}
	switch ev.EventType {
	case "interaction.created", "step.start", "step.delta", "step.stop", "interaction.completed", "error":
		if ev.Step != nil {
			if err := ev.Step.Validate(); err != nil {
				return StreamEvent{}, err
			}
		}
		return ev, nil
	default:
		return StreamEvent{}, fmt.Errorf("unknown interactions event_type %q", ev.EventType)
	}
}
