package transcode

import (
	"encoding/json"
	"fmt"
	"net/http"

	"github.com/joeycumines/ai-concurrency-shaper/internal/transcode/wire/geminiinteractions"
)

// DecodeInteractionsRequest decodes a strict Gemini Interactions client request
// into the canonical IR.
func DecodeInteractionsRequest(body []byte, policy LossPolicy) (DecodeResult, error) {
	req, err := geminiinteractions.DecodeRequest(body)
	if err != nil {
		return DecodeResult{}, fmt.Errorf("interactions request: %w", err)
	}
	if req.Background != nil && *req.Background {
		return DecodeResult{}, &UnsupportedFeatureError{
			Protocol: "gemini-interactions",
			Path:     "background",
			Feature:  "background",
		}
	}
	var out DecodeResult
	out.Request.ClientModel = req.Model
	if req.Stream != nil {
		out.StreamSet = true
		out.Request.Stream = *req.Stream
	}
	if req.PreviousInteractionID != "" {
		if err := out.Report.Lose(policy, FeaturePreviousResponseID, "previous_interaction_id", "previous_interaction_id cannot be forwarded to a stateless target"); err != nil {
			return DecodeResult{}, err
		}
	}
	if req.Store != nil {
		if err := out.Report.Lose(policy, FeatureResponsesControls, "store", "store control is not forwarded"); err != nil {
			return DecodeResult{}, err
		}
	}
	if req.SystemInstruction != "" {
		out.Request.Turns = append(out.Request.Turns, CanonicalTurn{
			Role:  CanonicalSystem,
			Parts: []CanonicalPart{CanonicalText{Text: req.SystemInstruction}},
		})
	}
	if req.GenerationConfig != nil {
		out.Request.Temperature = req.GenerationConfig.Temperature
		out.Request.TopP = req.GenerationConfig.TopP
		out.Request.MaxOutputTokens = req.GenerationConfig.MaxOutputTokens
		out.Request.StopSequences = req.GenerationConfig.StopSequences
	}
	for _, t := range req.Tools {
		out.Request.Tools = append(out.Request.Tools, CanonicalTool{
			Name:        t.Name,
			Description: t.Description,
			JSONSchema:  t.Parameters,
		})
	}

	// Input may be a plain JSON string or a chronological []Step array.
	var textInput string
	if json.Unmarshal(req.Input, &textInput) == nil {
		out.Request.Turns = append(out.Request.Turns, CanonicalTurn{
			Role:  CanonicalUser,
			Parts: []CanonicalPart{CanonicalText{Text: textInput}},
		})
	} else {
		var steps []geminiinteractions.Step
		if err := json.Unmarshal(req.Input, &steps); err != nil {
			return DecodeResult{}, fmt.Errorf("interactions request input must be a string or step array: %w", err)
		}
		for i, s := range steps {
			if err := s.Validate(); err != nil {
				return DecodeResult{}, fmt.Errorf("input[%d]: %w", i, err)
			}
			switch s.Type {
			case "user_input":
				out.Request.Turns = append(out.Request.Turns, CanonicalTurn{
					Role:  CanonicalUser,
					Parts: []CanonicalPart{CanonicalText{Text: s.Text}},
				})
			case "model_output":
				out.Request.Turns = append(out.Request.Turns, CanonicalTurn{
					Role:  CanonicalAssistant,
					Parts: []CanonicalPart{CanonicalText{Text: s.Text}},
				})
			case "thought":
				if err := out.Report.Lose(policy, FeatureGeminiThoughtSignature, fmt.Sprintf("input[%d]", i), "thought step dropped on cross-dialect conversion"); err != nil {
					return DecodeResult{}, err
				}
			case "function_call":
				args := s.Arguments
				if len(args) == 0 {
					args = json.RawMessage("{}")
				}
				out.Request.Turns = append(out.Request.Turns, CanonicalTurn{
					Role: CanonicalAssistant,
					Parts: []CanonicalPart{CanonicalFunctionCall{
						ItemID:    s.ID,
						CallID:    s.ID,
						Name:      s.Name,
						Arguments: args,
					}},
				})
			case "function_result":
				out.Request.Turns = append(out.Request.Turns, CanonicalTurn{
					Role: CanonicalUser,
					Parts: []CanonicalPart{CanonicalFunctionResult{
						CallID:  s.CallID,
						IsError: s.IsError,
						Parts:   []CanonicalPart{CanonicalText{Text: string(s.Result)}},
					}},
				})
			}
		}
	}
	if err := ValidateCanonicalRequest(out.Request); err != nil {
		return DecodeResult{}, err
	}
	return out, nil
}

// RenderInteractionsRequest renders a canonical request into a Gemini
// Interactions POST /v1beta/interactions body.
func RenderInteractionsRequest(request CanonicalRequest, context *ExchangeContext) ([]byte, ConversionReport, error) {
	var report ConversionReport
	if err := ValidateCanonicalRequest(request); err != nil {
		return nil, report, err
	}
	if err := RequirePortableArtifacts(request, context.lossPolicy(), &report); err != nil {
		return nil, report, err
	}
	model := request.ClientModel
	if context != nil && context.UpstreamModel != "" {
		model = context.UpstreamModel
	}
	var sys string
	var steps []geminiinteractions.Step
	for _, turn := range request.Turns {
		switch turn.Role {
		case CanonicalSystem, CanonicalDeveloper:
			for _, p := range turn.Parts {
				if txt, ok := p.(CanonicalText); ok && txt.Text != "" {
					if sys != "" {
						sys += "\n"
					}
					sys += txt.Text
				}
			}
		case CanonicalUser:
			for _, p := range turn.Parts {
				switch v := p.(type) {
				case CanonicalText:
					steps = append(steps, geminiinteractions.Step{Type: "user_input", Text: v.Text})
				case CanonicalFunctionResult:
					var txt string
					for _, rp := range v.Parts {
						if t, ok := rp.(CanonicalText); ok {
							txt += t.Text
						}
					}
					resJSON, _ := json.Marshal(map[string]any{"output": txt})
					steps = append(steps, geminiinteractions.Step{
						Type:    "function_result",
						CallID:  v.CallID,
						Result:  resJSON,
						IsError: v.IsError,
					})
				}
			}
		case CanonicalAssistant:
			for _, p := range turn.Parts {
				switch v := p.(type) {
				case CanonicalText:
					steps = append(steps, geminiinteractions.Step{Type: "model_output", Text: v.Text})
				case CanonicalFunctionCall:
					steps = append(steps, geminiinteractions.Step{
						Type:      "function_call",
						ID:        v.CallID,
						Name:      v.Name,
						Arguments: v.Arguments,
					})
				}
			}
		}
	}
	inputRaw, err := json.Marshal(steps)
	if err != nil {
		return nil, report, err
	}
	out := geminiinteractions.Request{
		Model:             model,
		Input:             inputRaw,
		SystemInstruction: sys,
		Stream:            &request.Stream,
	}
	if request.Temperature != nil || request.TopP != nil || request.MaxOutputTokens != nil || len(request.StopSequences) > 0 {
		out.GenerationConfig = &geminiinteractions.GenConfig{
			Temperature:     request.Temperature,
			TopP:            request.TopP,
			MaxOutputTokens: request.MaxOutputTokens,
			StopSequences:   request.StopSequences,
		}
	}
	for _, t := range request.Tools {
		out.Tools = append(out.Tools, geminiinteractions.Tool{
			Type:        "function",
			Name:        t.Name,
			Description: t.Description,
			Parameters:  t.JSONSchema,
		})
	}
	raw, err := json.Marshal(out)
	return raw, report, err
}

// DecodeInteractionsResponse decodes an upstream Gemini Interactions response
// into the canonical IR.
func DecodeInteractionsResponse(body []byte, policy LossPolicy) (CanonicalResponse, ConversionReport, error) {
	var report ConversionReport
	resp, err := geminiinteractions.DecodeResponse(body)
	if err != nil {
		return CanonicalResponse{}, report, upstreamWireError(UpstreamGeminiInteractions, http.StatusOK, err)
	}
	out := CanonicalResponse{
		ID:     resp.ID,
		Model:  resp.Model,
		Status: CanonicalResponseCompleted,
		Stop:   CanonicalStop{Reason: CanonicalStopEndTurn},
	}
	for i, s := range resp.Steps {
		switch s.Type {
		case "model_output":
			out.Items = append(out.Items, &CanonicalMessageItem{
				ID:    fmt.Sprintf("msg_%d", i),
				Role:  CanonicalAssistant,
				Parts: []CanonicalPart{CanonicalText{Text: s.Text}},
			})
		case "function_call":
			out.Items = append(out.Items, &CanonicalFunctionCallItem{
				ItemID:    s.ID,
				CallID:    s.ID,
				Name:      s.Name,
				Arguments: ParseToolArguments(string(s.Arguments)),
			})
			out.Stop = CanonicalStop{Reason: CanonicalStopToolUse}
		case "thought":
			if err := report.Lose(policy, FeatureGeminiThoughtSignature, fmt.Sprintf("steps[%d]", i), "thought step dropped"); err != nil {
				return CanonicalResponse{}, report, err
			}
		}
	}
	if resp.Usage != nil {
		if resp.Usage.InputTokens != nil {
			out.Usage.InputTokens = *resp.Usage.InputTokens
			out.Usage.InputKnown = true
		}
		if resp.Usage.OutputTokens != nil {
			out.Usage.OutputTokens = *resp.Usage.OutputTokens
			out.Usage.OutputKnown = true
		}
		if resp.Usage.TotalTokens != nil {
			out.Usage.TotalTokens = *resp.Usage.TotalTokens
			out.Usage.TotalKnown = true
		}
		if resp.Usage.CachedTokens != nil {
			out.Usage.CacheReadTokens = *resp.Usage.CachedTokens
			out.Usage.CacheReadKnown = true
		}
		if resp.Usage.ThoughtTokens != nil {
			out.Usage.ReasoningTokens = *resp.Usage.ThoughtTokens
			out.Usage.ReasoningKnown = true
		}
	}
	return out, report, nil
}

// RenderInteractionsResponse renders a canonical response as a Gemini
// Interactions JSON response.
func RenderInteractionsResponse(resp CanonicalResponse, context *ExchangeContext) ([]byte, ConversionReport, error) {
	var report ConversionReport
	out := geminiinteractions.Response{
		ID:     resp.ID,
		Model:  resp.Model,
		Status: "completed",
	}
	if context != nil && context.RequestedClientModel != "" {
		out.Model = context.RequestedClientModel
	}
	for _, item := range resp.Items {
		switch v := item.(type) {
		case *CanonicalMessageItem:
			for _, p := range v.Parts {
				if txt, ok := p.(CanonicalText); ok {
					out.Steps = append(out.Steps, geminiinteractions.Step{Type: "model_output", Text: txt.Text})
				}
			}
		case *CanonicalFunctionCallItem:
			args := v.Arguments.Object
			if len(args) == 0 {
				args = json.RawMessage(v.Arguments.Raw)
			}
			out.Steps = append(out.Steps, geminiinteractions.Step{
				Type:      "function_call",
				ID:        v.CallID,
				Name:      v.Name,
				Arguments: args,
			})
		}
	}
	if !resp.Usage.Unknown() {
		u := &geminiinteractions.Usage{}
		if resp.Usage.InputKnown {
			v := resp.Usage.InputTokens
			u.InputTokens = &v
		}
		if resp.Usage.OutputKnown {
			v := resp.Usage.OutputTokens
			u.OutputTokens = &v
		}
		if resp.Usage.TotalKnown {
			v := resp.Usage.TotalTokens
			u.TotalTokens = &v
		}
		if resp.Usage.CacheReadKnown {
			v := resp.Usage.CacheReadTokens
			u.CachedTokens = &v
		}
		if resp.Usage.ReasoningKnown {
			v := resp.Usage.ReasoningTokens
			u.ThoughtTokens = &v
		}
		out.Usage = u
	}
	raw, err := json.Marshal(out)
	return raw, report, err
}

// interactionsToResponsesConverter translates Gemini Interactions SSE events
// into OpenAI Responses SSE frames.
type interactionsToResponsesConverter struct {
	deliveryGate
	report      ConversionReport
	completed   bool
	streamError error
}

func newInteractionsToResponsesConverter() *interactionsToResponsesConverter {
	return &interactionsToResponsesConverter{}
}

func (c *interactionsToResponsesConverter) Convert(frame SSEEvent) (convertedBatch, error) {
	if c.streamError != nil {
		return convertedBatch{}, c.streamError
	}
	ev, err := geminiinteractions.DecodeStreamEvent(trimJSONSpace(frame.Data))
	if err != nil {
		c.streamError = upstreamWireError(UpstreamGeminiInteractions, http.StatusOK, err)
		return convertedBatch{}, c.streamError
	}
	switch ev.EventType {
	case "interaction.created":
		return c.gate(convertedBatch{})
	case "step.delta":
		if ev.Delta != nil && ev.Delta.Type == "text" {
			return c.gate(convertedBatch{})
		}
		return convertedBatch{}, nil
	case "interaction.completed":
		c.completed = true
		return c.gate(convertedBatch{Terminal: true})
	case "error":
		msg := "interactions upstream error"
		if ev.Error != nil && ev.Error.Message != "" {
			msg = ev.Error.Message
		}
		c.streamError = upstreamWireError(UpstreamGeminiInteractions, http.StatusOK, fmt.Errorf("%s", msg))
		return convertedBatch{}, c.streamError
	default:
		return convertedBatch{}, nil
	}
}

func (c *interactionsToResponsesConverter) FinalizeEOF() (convertedBatch, error) {
	if c.streamError != nil {
		return convertedBatch{}, c.streamError
	}
	if !c.completed {
		c.streamError = upstreamWireError(UpstreamGeminiInteractions, http.StatusOK, errStreamTruncated)
		return convertedBatch{}, c.streamError
	}
	return convertedBatch{Terminal: true}, nil
}

func (c *interactionsToResponsesConverter) ErrorEvent(err error) (frameEvent, bool) {
	return responsesErrorFrame(err, c.nextDeliveredSequence())
}

func (c *interactionsToResponsesConverter) ConversionReport() *ConversionReport {
	return &c.report
}
