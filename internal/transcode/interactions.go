package transcode

import (
	"encoding/json"
	"fmt"
	"net/http"

	"github.com/joeycumines/ai-concurrency-shaper/internal/transcode/wire"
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
	for i, t := range req.Tools {
		if t.Type != "" && t.Type != "function" {
			return DecodeResult{}, &UnsupportedFeatureError{
				Protocol: "gemini-interactions",
				Path:     fmt.Sprintf("tools[%d].type", i),
				Feature:  t.Type,
			}
		}
		out.Request.Tools = append(out.Request.Tools, CanonicalTool{
			Name:        t.Name,
			Description: t.Description,
			JSONSchema:  t.Parameters,
		})
	}

	// Input may be a plain JSON string or a strict chronological []Step array.
	var textInput string
	if wire.Decode(req.Input, &textInput) == nil {
		out.Request.Turns = append(out.Request.Turns, CanonicalTurn{
			Role:  CanonicalUser,
			Parts: []CanonicalPart{CanonicalText{Text: textInput}},
		})
	} else {
		var steps []geminiinteractions.Step
		if err := wire.Decode(req.Input, &steps); err != nil {
			return DecodeResult{}, fmt.Errorf("interactions request input must be a string or strict step array: %w", err)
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
				if s.Signature != "" && IsProxyOwnedSignature(s.Signature) {
					if s.Signature == SyntheticThinkingSignature {
						continue
					}
					out.Request.Turns = append(out.Request.Turns, CanonicalTurn{
						Role:  CanonicalAssistant,
						Parts: []CanonicalPart{CanonicalReasoning{ReadableText: s.Text, Envelope: s.Signature}},
					})
					continue
				}
				if err := out.Report.Lose(policy, FeatureGeminiThoughtSignature, fmt.Sprintf("input[%d]", i), "thought step dropped on cross-dialect conversion"); err != nil {
					return DecodeResult{}, err
				}
			case "function_call":
				args := s.Arguments
				if len(args) == 0 {
					args = json.RawMessage("{}")
				}
				fc := CanonicalFunctionCall{
					ItemID:    s.ID,
					CallID:    s.ID,
					Name:      s.Name,
					Arguments: args,
				}
				if s.Signature != "" && IsProxyOwnedSignature(s.Signature) && s.Signature != SyntheticThinkingSignature {
					fc.ThoughtEnvelope = s.Signature
				}
				out.Request.Turns = append(out.Request.Turns, CanonicalTurn{
					Role:  CanonicalAssistant,
					Parts: []CanonicalPart{fc},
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
// Interactions POST /v1beta/interactions body, gating every non-portable part
// or control under its named loss policy key (never silently dropping).
func RenderInteractionsRequest(request CanonicalRequest, context *ExchangeContext) ([]byte, ConversionReport, error) {
	var report ConversionReport
	policy := context.lossPolicy()
	if err := ValidateCanonicalRequest(request); err != nil {
		return nil, report, err
	}
	if err := RequirePortableArtifacts(request, policy, &report); err != nil {
		return nil, report, err
	}
	model := request.ClientModel
	if context != nil && context.UpstreamModel != "" {
		model = context.UpstreamModel
	}
	var sys string
	var steps []geminiinteractions.Step
	for ti, turn := range request.Turns {
		turnPath := fmt.Sprintf("turns[%d]", ti)
		switch turn.Role {
		case CanonicalSystem, CanonicalDeveloper:
			for pi, p := range turn.Parts {
				switch v := p.(type) {
				case CanonicalText:
					if v.Text != "" {
						if sys != "" {
							sys += "\n"
						}
						sys += v.Text
					}
				case CanonicalThinkingPart:
					continue
				default:
					if err := report.Lose(policy, FeatureSystemNonTextContent, fmt.Sprintf("%s.parts[%d]", turnPath, pi), "non-text system part cannot be carried in Interactions system_instruction"); err != nil {
						return nil, report, err
					}
				}
			}
		case CanonicalUser:
			for pi, p := range turn.Parts {
				partPath := fmt.Sprintf("%s.parts[%d]", turnPath, pi)
				switch v := p.(type) {
				case CanonicalText:
					steps = append(steps, geminiinteractions.Step{Type: "user_input", Text: v.Text})
				case CanonicalImage:
					if err := report.Lose(policy, FeatureImageInput, partPath, "image input is not modeled in Interactions step payload"); err != nil {
						return nil, report, err
					}
				case CanonicalDocument:
					if err := report.Lose(policy, FeatureDocumentInput, partPath, "document input is not modeled in Interactions step payload"); err != nil {
						return nil, report, err
					}
				case CanonicalThinkingPart:
					continue
				case CanonicalFunctionResult:
					var txt string
					for rpi, rp := range v.Parts {
						if t, ok := rp.(CanonicalText); ok {
							txt += t.Text
						} else {
							if err := report.Lose(policy, FeatureToolResultMultimodalContent, fmt.Sprintf("%s.result[%d]", partPath, rpi), "non-text function_result part cannot be carried in Interactions JSON result"); err != nil {
								return nil, report, err
							}
						}
					}
					resJSON, _ := json.Marshal(map[string]any{"output": txt})
					steps = append(steps, geminiinteractions.Step{
						Type:    "function_result",
						CallID:  v.CallID,
						Result:  resJSON,
						IsError: v.IsError,
					})
				default:
					return nil, report, fmt.Errorf("%s: unsupported user part %T for gemini-interactions", partPath, p)
				}
			}
		case CanonicalAssistant:
			for pi, p := range turn.Parts {
				partPath := fmt.Sprintf("%s.parts[%d]", turnPath, pi)
				switch v := p.(type) {
				case CanonicalText:
					steps = append(steps, geminiinteractions.Step{Type: "model_output", Text: v.Text})
				case CanonicalRefusal:
					if err := report.Note(FeatureGeminiRefusalText, partPath, "refusal content rendered as model_output text in Interactions"); err != nil {
						return nil, report, err
					}
					steps = append(steps, geminiinteractions.Step{Type: "model_output", Text: v.Text})
				case CanonicalThinkingPart:
					continue
				case CanonicalReasoning:
					opaque, _, ok, err := resolveEnvelopeForTarget(context, v.Envelope, []string{EnvelopeKindGeminiThoughtSignature}, policy, &report, partPath)
					if err != nil {
						return nil, report, err
					}
					if ok {
						steps = append(steps, geminiinteractions.Step{Type: "thought", Text: v.ReadableText, Signature: string(opaque)})
					}
				case CanonicalFunctionCall:
					step := geminiinteractions.Step{
						Type:      "function_call",
						ID:        v.CallID,
						Name:      v.Name,
						Arguments: v.Arguments,
					}
					if v.ThoughtEnvelope != "" {
						opaque, _, ok, err := resolveEnvelopeForTarget(context, v.ThoughtEnvelope, []string{EnvelopeKindGeminiThoughtSignature}, policy, &report, partPath+".signature")
						if err != nil {
							return nil, report, err
						}
						if ok {
							step.Signature = string(opaque)
						}
					}
					steps = append(steps, step)
				default:
					return nil, report, fmt.Errorf("%s: unsupported assistant part %T for gemini-interactions", partPath, p)
				}
			}
		}
	}

	// Gate non-portable request controls explicitly (never silently drop).
	if request.ToolChoice != nil {
		if err := report.Lose(policy, FeatureResponsesControls, "tool_choice", "tool_choice is not modeled in Interactions request"); err != nil {
			return nil, report, err
		}
	}
	if request.ParallelTools != nil {
		if err := report.Lose(policy, FeatureParallelToolCalls, "parallel_tool_calls", "parallel_tool_calls is not modeled in Interactions request"); err != nil {
			return nil, report, err
		}
	}
	if request.StructuredOutput != nil {
		if err := report.Lose(policy, FeatureStructuredOutput, "structured_output", "structured output schema is not modeled in Interactions request"); err != nil {
			return nil, report, err
		}
	}
	if len(request.Metadata) > 0 {
		if err := report.Lose(policy, FeatureMetadata, "metadata", "request metadata is not modeled in Interactions request"); err != nil {
			return nil, report, err
		}
	}
	if request.TopK != nil {
		if err := report.Lose(policy, FeatureTopK, "top_k", "top_k is not modeled in Interactions request"); err != nil {
			return nil, report, err
		}
	}
	if request.Thinking != nil {
		if err := report.Lose(policy, FeatureRequestReasoning, "thinking", "request reasoning control is not modeled in Interactions request"); err != nil {
			return nil, report, err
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
	status := CanonicalResponseCompleted
	switch resp.Status {
	case "incomplete":
		status = CanonicalResponseIncomplete
	case "failed":
		status = CanonicalResponseFailed
	}
	out := CanonicalResponse{
		ID:     resp.ID,
		Model:  resp.Model,
		Status: status,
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
// Interactions JSON response without silently dropping status or parts.
func RenderInteractionsResponse(resp CanonicalResponse, context *ExchangeContext) ([]byte, ConversionReport, error) {
	var report ConversionReport
	policy := context.lossPolicy()
	status := "completed"
	switch resp.Status {
	case CanonicalResponseIncomplete:
		status = "incomplete"
	case CanonicalResponseFailed:
		status = "failed"
	}
	out := geminiinteractions.Response{
		ID:     resp.ID,
		Model:  resp.Model,
		Status: status,
	}
	if context != nil && context.RequestedClientModel != "" {
		out.Model = context.RequestedClientModel
	}
	for i, item := range resp.Items {
		switch v := item.(type) {
		case *CanonicalMessageItem:
			for j, p := range v.Parts {
				switch part := p.(type) {
				case CanonicalText:
					out.Steps = append(out.Steps, geminiinteractions.Step{Type: "model_output", Text: part.Text})
				case CanonicalRefusal:
					if err := report.Note(FeatureGeminiRefusalText, fmt.Sprintf("items[%d].parts[%d]", i, j), "refusal rendered as model_output text in Interactions"); err != nil {
						return nil, report, err
					}
					out.Steps = append(out.Steps, geminiinteractions.Step{Type: "model_output", Text: part.Text})
				case CanonicalThinkingPart:
					out.Steps = append(out.Steps, geminiinteractions.Step{Type: "thought", Text: part.Text, Signature: part.Signature})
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
		case *CanonicalReasoningItem:
			if sealed, ok := context.sealReasoning(EnvelopeKindResponsesReasoning, v.Raw); ok {
				out.Steps = append(out.Steps, geminiinteractions.Step{Type: "thought", Signature: sealed})
			} else if err := report.Lose(policy, FeatureReasoningSummary, fmt.Sprintf("items[%d]", i), "reasoning item cannot be reproduced in Interactions response"); err != nil {
				return nil, report, err
			}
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
// into real OpenAI Responses SSE frames with complete item/part/terminal lifecycle.
type interactionsToResponsesConverter struct {
	deliveryGate
	responseID   string
	model        string
	createdAt    float64
	report       ConversionReport
	started      bool
	textItemOpen bool
	textItemID   string
	textBuf      string
	completed    bool
	streamError  error
}

func newInteractionsToResponsesConverter(responseID, model string, createdAt float64) *interactionsToResponsesConverter {
	return &interactionsToResponsesConverter{
		responseID: responseID,
		model:      model,
		createdAt:  createdAt,
	}
}

func (c *interactionsToResponsesConverter) emitEvent(typ string, payload map[string]any) frameEvent {
	payload["type"] = typ
	payload["sequence_number"] = c.nextDeliveredSequence()
	raw, _ := json.Marshal(payload)
	return frameEvent{Type: typ, Data: raw}
}

func (c *interactionsToResponsesConverter) ensureStarted() []frameEvent {
	if c.started {
		return nil
	}
	c.started = true
	env := map[string]any{
		"id":         c.responseID,
		"object":     "response",
		"created_at": c.createdAt,
		"model":      c.model,
		"status":     "in_progress",
		"output":     []any{},
	}
	return []frameEvent{
		c.emitEvent("response.created", map[string]any{"response": env}),
		c.emitEvent("response.in_progress", map[string]any{"response": env}),
	}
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
		if ev.Interaction != nil && ev.Interaction.ID != "" {
			c.responseID = ev.Interaction.ID
		}
		return c.gate(convertedBatch{Events: c.ensureStarted()})

	case "step.delta":
		if ev.Delta != nil && ev.Delta.Type == "text" {
			events := c.ensureStarted()
			if !c.textItemOpen {
				c.textItemOpen = true
				c.textItemID = c.responseID + "_msg_0"
				events = append(events,
					c.emitEvent("response.output_item.added", map[string]any{
						"output_index": 0,
						"item": map[string]any{
							"id":      c.textItemID,
							"type":    "message",
							"status":  "in_progress",
							"role":    "assistant",
							"content": []any{},
						},
					}),
					c.emitEvent("response.content_part.added", map[string]any{
						"item_id":       c.textItemID,
						"output_index":  0,
						"content_index": 0,
						"part":          map[string]any{"type": "output_text", "text": "", "annotations": []any{}},
					}),
				)
			}
			c.textBuf += ev.Delta.Text
			events = append(events, c.emitEvent("response.output_text.delta", map[string]any{
				"item_id":       c.textItemID,
				"output_index":  0,
				"content_index": 0,
				"delta":         ev.Delta.Text,
			}))
			return c.gate(convertedBatch{Events: events})
		}
		return convertedBatch{}, nil

	case "interaction.completed":
		events := c.ensureStarted()
		var outputItems []any
		if c.textItemOpen {
			c.textItemOpen = false
			part := map[string]any{"type": "output_text", "text": c.textBuf, "annotations": []any{}}
			item := map[string]any{
				"id":      c.textItemID,
				"type":    "message",
				"status":  "completed",
				"role":    "assistant",
				"content": []any{part},
			}
			events = append(events,
				c.emitEvent("response.output_text.done", map[string]any{
					"item_id":       c.textItemID,
					"output_index":  0,
					"content_index": 0,
					"text":          c.textBuf,
				}),
				c.emitEvent("response.content_part.done", map[string]any{
					"item_id":       c.textItemID,
					"output_index":  0,
					"content_index": 0,
					"part":          part,
				}),
				c.emitEvent("response.output_item.done", map[string]any{
					"output_index": 0,
					"item":         item,
				}),
			)
			outputItems = append(outputItems, item)
		} else {
			outputItems = []any{}
		}
		c.completed = true
		events = append(events, c.emitEvent("response.completed", map[string]any{
			"response": map[string]any{
				"id":         c.responseID,
				"object":     "response",
				"created_at": c.createdAt,
				"model":      c.model,
				"status":     "completed",
				"output":     outputItems,
			},
		}))
		return c.gate(convertedBatch{Events: events, Terminal: true})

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

// interactionsToMessagesConverter translates Gemini Interactions SSE events
// into Anthropic Messages SSE frames (message_start -> content_block_* ->
// message_delta -> message_stop).
type interactionsToMessagesConverter struct {
	deliveryGate
	msgID       string
	model       string
	report      ConversionReport
	started     bool
	blockOpen   bool
	completed   bool
	streamError error
}

func newInteractionsToMessagesConverter(msgID, model string) *interactionsToMessagesConverter {
	return &interactionsToMessagesConverter{msgID: msgID, model: model}
}

func (c *interactionsToMessagesConverter) emit(typ string, payload map[string]any) frameEvent {
	payload["type"] = typ
	raw, _ := json.Marshal(payload)
	return frameEvent{Type: typ, Data: raw}
}

func (c *interactionsToMessagesConverter) ensureStarted() []frameEvent {
	if c.started {
		return nil
	}
	c.started = true
	return []frameEvent{
		c.emit("message_start", map[string]any{
			"message": map[string]any{
				"id":            c.msgID,
				"type":          "message",
				"role":          "assistant",
				"model":         c.model,
				"content":       []any{},
				"stop_reason":   nil,
				"stop_sequence": nil,
				"usage":         map[string]any{"input_tokens": 0, "output_tokens": 0},
			},
		}),
	}
}

func (c *interactionsToMessagesConverter) Convert(frame SSEEvent) (convertedBatch, error) {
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
		return c.gate(convertedBatch{Events: c.ensureStarted()})
	case "step.delta":
		if ev.Delta != nil && ev.Delta.Type == "text" {
			events := c.ensureStarted()
			if !c.blockOpen {
				c.blockOpen = true
				events = append(events, c.emit("content_block_start", map[string]any{
					"index":         0,
					"content_block": map[string]any{"type": "text", "text": ""},
				}))
			}
			events = append(events, c.emit("content_block_delta", map[string]any{
				"index": 0,
				"delta": map[string]any{"type": "text_delta", "text": ev.Delta.Text},
			}))
			return c.gate(convertedBatch{Events: events})
		}
		return convertedBatch{}, nil
	case "interaction.completed":
		events := c.ensureStarted()
		if c.blockOpen {
			c.blockOpen = false
			events = append(events, c.emit("content_block_stop", map[string]any{"index": 0}))
		}
		c.completed = true
		events = append(events,
			c.emit("message_delta", map[string]any{
				"delta": map[string]any{"stop_reason": "end_turn", "stop_sequence": nil},
				"usage": map[string]any{"output_tokens": 0},
			}),
			c.emit("message_stop", map[string]any{}),
		)
		return c.gate(convertedBatch{Events: events, Terminal: true})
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

func (c *interactionsToMessagesConverter) FinalizeEOF() (convertedBatch, error) {
	if c.streamError != nil {
		return convertedBatch{}, c.streamError
	}
	if !c.completed {
		c.streamError = upstreamWireError(UpstreamGeminiInteractions, http.StatusOK, errStreamTruncated)
		return convertedBatch{}, c.streamError
	}
	return convertedBatch{Terminal: true}, nil
}

func (c *interactionsToMessagesConverter) ErrorEvent(err error) (frameEvent, bool) {
	return anthropicErrorFrame(err)
}

func (c *interactionsToMessagesConverter) ConversionReport() *ConversionReport {
	return &c.report
}

// responsesBackedInteractionsConverter wraps any Responses-emitting stream
// converter (Chat->Responses, Messages->Responses, Gemini->Responses, or native
// Responses frames) and renders Gemini Interactions SSE events.
type responsesBackedInteractionsConverter struct {
	deliveryGate
	inner       frameConverter
	id          string
	model       string
	started     bool
	completed   bool
	streamError error
}

func newResponsesBackedInteractionsConverter(inner frameConverter, id, model string) *responsesBackedInteractionsConverter {
	return &responsesBackedInteractionsConverter{inner: inner, id: id, model: model}
}

func (c *responsesBackedInteractionsConverter) emit(ev geminiinteractions.StreamEvent) frameEvent {
	raw, _ := json.Marshal(ev)
	return frameEvent{Type: ev.EventType, Data: raw}
}

func (c *responsesBackedInteractionsConverter) translateResponsesFrame(data []byte) []frameEvent {
	var env struct {
		Type  string `json:"type"`
		Delta string `json:"delta"`
	}
	if err := json.Unmarshal(data, &env); err != nil {
		return nil
	}
	var out []frameEvent
	if !c.started {
		c.started = true
		out = append(out, c.emit(geminiinteractions.StreamEvent{
			EventType:   "interaction.created",
			Interaction: &geminiinteractions.Response{ID: c.id, Model: c.model, Status: "in_progress"},
		}))
	}
	switch env.Type {
	case "response.output_text.delta":
		out = append(out, c.emit(geminiinteractions.StreamEvent{
			EventType: "step.delta",
			StepIndex: 0,
			Delta:     &geminiinteractions.Delta{Type: "text", Text: env.Delta},
		}))
	case "response.function_call_arguments.delta":
		out = append(out, c.emit(geminiinteractions.StreamEvent{
			EventType: "step.delta",
			StepIndex: 0,
			Delta:     &geminiinteractions.Delta{Type: "function_call_arguments", Arguments: env.Delta},
		}))
	case "response.completed", "response.incomplete":
		status := "completed"
		if env.Type == "response.incomplete" {
			status = "incomplete"
		}
		c.completed = true
		out = append(out, c.emit(geminiinteractions.StreamEvent{
			EventType:   "interaction.completed",
			Interaction: &geminiinteractions.Response{ID: c.id, Model: c.model, Status: status},
		}))
	}
	return out
}

func (c *responsesBackedInteractionsConverter) Convert(frame SSEEvent) (convertedBatch, error) {
	if c.streamError != nil {
		return convertedBatch{}, c.streamError
	}
	if c.inner == nil {
		events := c.translateResponsesFrame(trimJSONSpace(frame.Data))
		return c.gate(convertedBatch{Events: events, Terminal: c.completed})
	}
	batch, err := c.inner.Convert(frame)
	if err != nil {
		c.streamError = err
		return convertedBatch{}, err
	}
	var events []frameEvent
	for _, ev := range batch.Events {
		events = append(events, c.translateResponsesFrame(ev.Data)...)
	}
	return c.gate(convertedBatch{Events: events, Terminal: batch.Terminal || c.completed})
}

func (c *responsesBackedInteractionsConverter) FinalizeEOF() (convertedBatch, error) {
	if c.streamError != nil {
		return convertedBatch{}, c.streamError
	}
	if c.inner != nil {
		batch, err := c.inner.FinalizeEOF()
		if err != nil {
			c.streamError = err
			return convertedBatch{}, err
		}
		var events []frameEvent
		for _, ev := range batch.Events {
			events = append(events, c.translateResponsesFrame(ev.Data)...)
		}
		return c.gate(convertedBatch{Events: events, Terminal: batch.Terminal || c.completed})
	}
	if !c.completed {
		c.streamError = errStreamTruncated
		return convertedBatch{}, c.streamError
	}
	return convertedBatch{Terminal: true}, nil
}

func (c *responsesBackedInteractionsConverter) ErrorEvent(err error) (frameEvent, bool) {
	ev := geminiinteractions.StreamEvent{
		EventType: "error",
		Error:     &geminiinteractions.APIError{Code: "transcode_error", Message: err.Error()},
	}
	return c.emit(ev), true
}

func (c *responsesBackedInteractionsConverter) ConversionReport() *ConversionReport {
	if c.inner != nil {
		return c.inner.ConversionReport()
	}
	return &ConversionReport{}
}
