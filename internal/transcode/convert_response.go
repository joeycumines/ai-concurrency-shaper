package transcode

import (
	"encoding/json"
	"errors"
	"fmt"

	"github.com/joeycumines/ai-concurrency-shaper/internal/transcode/wire"
)

// Response-direction conversions. Each upstream response decodes exactly once
// into the canonical IR and the client response renders directly from it.
// Chat responses are constrained to a single choice (n=1) both at request
// render time and at decode time.

// DecodeResponsesResponse decodes a non-streaming Responses response into the
// canonical IR. Reasoning output items are carried as source artifacts; their
// loss or rejection is decided at render time against the target protocol.
func DecodeResponsesResponse(
	body []byte,
) (CanonicalResponse, error) {
	response, _, err := decodeResponsesResponse(body, nil)
	return response, err
}

// decodeResponsesResponse converts a Responses reply and records the
// upstream's input_transformations as a metric and Notes.
func decodeResponsesResponse(body []byte, context *ExchangeContext) (CanonicalResponse, ConversionReport, error) {
	response, err := decodeResponsesReply(body)
	if err != nil {
		return CanonicalResponse{}, ConversionReport{}, err
	}
	var report ConversionReport
	var envelope struct {
		InputTransformations json.RawMessage `json:"input_transformations"`
	}
	if err := json.Unmarshal(body, &envelope); err == nil {
		if err := noteUpstreamTransformations(context, &report, TransformationDialectResponses, "input_transformations", envelope.InputTransformations); err != nil {
			return CanonicalResponse{}, report, err
		}
	}
	return response, report, nil
}

// decodeResponsesReply is the pure wire-to-canonical conversion.
func decodeResponsesReply(
	body []byte,
) (CanonicalResponse, error) {
	var envelope ResponseEnvelope
	if err := wire.DecodeTolerant(body, &envelope); err != nil {
		// A decode failure — malformed JSON or a type-corrupt modeled value —
		// is corrupt upstream wire, an
		// upstream failure. Valid features the
		// transcoder knows but does not support are rejected as
		// UnsupportedFeatureError (local) instead: the wire layer reports
		// them as wire.UnsupportedTypeError and the boundary translates
		// before the upstream-wire guard, so they can never be misclassified.
		return CanonicalResponse{}, upstreamWireError(
			UpstreamResponses,
			0,
			fmt.Errorf(
				"responses response: %w",
				wireUnsupportedToFeature(err),
			),
		)
	}

	response := CanonicalResponse{
		ID:        envelope.ID,
		Model:     envelope.Model,
		CreatedAt: envelope.CreatedAt,
	}
	switch envelope.Status {
	case "completed":
		response.Status = CanonicalResponseCompleted
	case "incomplete":
		response.Status = CanonicalResponseIncomplete
		if envelope.IncompleteDetails != nil {
			response.IncompleteReason = envelope.IncompleteDetails.Reason
		}
		// Match the streaming path: content_filter renders a refusal stop
		// reason, anything else max_tokens.
		if response.IncompleteReason == "content_filter" {
			response.Stop.Reason = CanonicalStopRefusal
		} else {
			response.Stop.Reason = CanonicalStopMaxTokens
		}
	case "failed":
		response.Status = CanonicalResponseFailed
		if envelope.Error != nil {
			response.ErrorMessage = envelope.Error.Message
		}
	case "":
		// An absent or empty status is a missing required semantic field: the
		// exchange is refused as a LOCAL conversion error, never an upstream
		// failure, so a provider that omits it cannot open the circuit
		// breaker. A PRESENT but unknown status stays an unsupported feature
		// (also local) below.
		return CanonicalResponse{}, errors.New("responses response has no status")
	default:
		return CanonicalResponse{}, &UnsupportedFeatureError{
			Protocol: "responses",
			Path:     "status",
			Feature:  envelope.Status,
		}
	}

	for _, control := range []struct {
		name    string
		present bool
	}{
		{"background", envelope.Background != nil},
		{"max_tool_calls", envelope.MaxToolCalls != nil},
		{"prompt", envelope.Prompt != nil},
		{"prompt_cache_key", envelope.PromptCacheKey != nil},
		{"safety_identifier", envelope.SafetyIdentifier != nil},
	} {
		if control.present {
			response.Source.ResponsesControls = append(response.Source.ResponsesControls, control.name)
		}
	}
	if envelope.ServiceTier != nil {
		response.Source.ResponsesServiceTier = *envelope.ServiceTier
	}

	if envelope.Usage != nil {
		response.Usage = CanonicalUsage{
			InputTokens:     envelope.Usage.InputTokens,
			OutputTokens:    envelope.Usage.OutputTokens,
			TotalTokens:     envelope.Usage.TotalTokens,
			InputKnown:      true,
			OutputKnown:     true,
			TotalKnown:      true,
			CacheReadKnown:  envelope.Usage.InputTokensDetails != nil,
			ReasoningKnown:  envelope.Usage.OutputTokensDetails != nil,
			CacheWriteKnown: false, // cache-write tokens are not part of the pinned Responses contract
		}
		if envelope.Usage.InputTokensDetails != nil {
			response.Usage.CacheReadTokens = envelope.Usage.InputTokensDetails.CachedTokens
		}
		if envelope.Usage.OutputTokensDetails != nil {
			response.Usage.ReasoningTokens = envelope.Usage.OutputTokensDetails.ReasoningTokens
		}
	}

	// Output items decode one-to-one into canonical items: item boundaries,
	// output ordering, phases, reasoning artifacts, function calls, and
	// conversation-state items survive until the target renderer.
	sawToolUse := false
	for i, item := range envelope.Output {
		converted, err := responsesOutputItemToCanonical(item)
		if err != nil {
			return CanonicalResponse{}, fmt.Errorf("output item %d: %w", i, err)
		}
		response.Items = append(response.Items, converted)
		if reasoning, ok := converted.(*CanonicalReasoningItem); ok {
			// Only actual upstream ids of the immediately following sibling
			// items are recorded: never a speculative universal graph.
			for _, sibling := range envelope.Output[i+1:] {
				if _, again := sibling.(*ResponsesReasoningOutputItem); again {
					break
				}
				id := responsesOutputItemID(sibling)
				if id == "" {
					break
				}
				reasoning.PairedItemIDs = append(reasoning.PairedItemIDs, id)
			}
		}
		if _, ok := converted.(*CanonicalFunctionCallItem); ok {
			sawToolUse = true
		}
	}

	switch response.Status {
	case CanonicalResponseCompleted:
		if sawToolUse {
			response.Stop.Reason = CanonicalStopToolUse
		} else {
			response.Stop.Reason = CanonicalStopEndTurn
		}
	case CanonicalResponseIncomplete:
		// The decode already recorded the reason-specific stop reason
		// (content_filter -> refusal, anything else max_tokens); keep it.
		if response.Stop.Reason == "" {
			response.Stop.Reason = CanonicalStopMaxTokens
		}
	case CanonicalResponseFailed:
		response.Stop.Reason = CanonicalStopEndTurn
	}

	if err := ValidateCanonicalResponse(response); err != nil {
		return CanonicalResponse{}, err
	}
	return response, nil
}

// RenderResponsesResponse renders the canonical response into a Responses
// response envelope, reconstructed from the request echo. The client-facing
// model alias is returned; the actual upstream model is never leaked. The
// returned report carries every approved loss and named encoding of the
// conversion.
func RenderResponsesResponse(
	response CanonicalResponse,
	context *ExchangeContext,
) ([]byte, ConversionReport, error) {
	if err := ValidateCanonicalResponse(response); err != nil {
		return nil, ConversionReport{}, err
	}
	if context == nil || context.IDs == nil {
		return nil, ConversionReport{}, errors.New("render responses response requires an exchange context")
	}
	// Chat response attributes the Responses envelope cannot reproduce
	// (token log-probabilities and the tier actually served) are a loss or a
	// rejection per the exchange policy — never a silent drop.
	var report ConversionReport
	if response.Source.ChatLogProbs {
		if err := report.Lose(
			context.lossPolicy(),
			FeatureLogprobs,
			"choices[].logprobs",
			"chat response logprobs cannot be reproduced in a Responses response",
		); err != nil {
			return nil, report, err
		}
	}
	if response.Source.ChatServiceTier != "" {
		if err := report.Lose(
			context.lossPolicy(),
			FeatureResponseServiceTier,
			"service_tier",
			"the upstream chat service tier actually served cannot be reproduced in a Responses response",
		); err != nil {
			return nil, report, err
		}
	}

	// Not every upstream dialect dates its replies, and the field is required.
	createdAt := response.CreatedAt
	if createdAt == 0 {
		createdAt = nowUnix()
	}
	envelope := ResponseEnvelope{
		ID:        context.IDs.New("resp_"),
		Object:    "response",
		CreatedAt: createdAt,
		Status:    string(response.Status),
		Model:     requestedClientModelAlias(response, context),
		Output:    []ResponsesOutputItem{},
	}

	// Output items render one-to-one from the canonical items; item
	// boundaries and identities are preserved.
	for _, item := range response.Items {
		switch value := item.(type) {
		case *CanonicalMessageItem:
			newMessage := func() *ResponsesOutputMessage {
				message := &ResponsesOutputMessage{
					ID:      context.IDs.New("msg_"),
					Type:    "message",
					Role:    "assistant",
					Status:  ResponsesItemCompleted,
					Content: ResponsesOutputContentParts{},
				}
				if value.Phase.Set {
					message.Phase = value.Phase.Value
				}
				return message
			}
			message := newMessage()
			for _, part := range value.Parts {
				switch partValue := part.(type) {
				case CanonicalText:
					message.Content = append(message.Content, &ResponsesOutputText{
						Type:        "output_text",
						Text:        partValue.Text,
						Annotations: []ResponsesAnnotation{},
					})
				case CanonicalThinkingPart:
					// A thinking part renders as a native Responses reasoning
					// output item: the reasoning summary carries the provider
					// reasoning text (the Responses dialect has no thinking
					// blocks; this is its native reasoning carrier). It takes its
					// place between the messages around it.
					if len(message.Content) > 0 {
						envelope.Output = append(envelope.Output, message)
						message = newMessage()
					}
					envelope.Output = append(envelope.Output, &ResponsesReasoningOutputItem{
						ID:     context.IDs.New("rs_"),
						Type:   "reasoning",
						Status: ResponsesItemCompleted,
						Summary: []ResponsesReasoningSummary{{
							Type: "summary_text",
							Text: partValue.Text,
						}},
					})
				case CanonicalRefusal:
					message.Content = append(message.Content, &ResponsesOutputRefusal{
						Type:    "refusal",
						Refusal: partValue.Text,
					})
				default:
					return nil, report, fmt.Errorf(
						"response message item: unknown canonical part %T",
						part,
					)
				}
			}
			// A message that held only reasoning is not a message.
			if len(message.Content) > 0 || len(value.Parts) == 0 {
				envelope.Output = append(envelope.Output, message)
			}

		case *CanonicalFunctionCallItem:
			// The Responses function_call arguments field is a string:
			// the model-generated raw text is preserved byte-exact. The
			// canonical item already carries the client's bare name plus
			// namespace (the decode mapped the flat upstream name back via
			// ToolNames.clientCallName where the upstream flattened it), so
			// they render directly.
			envelope.Output = append(envelope.Output, &ResponsesFunctionCallOutputItem{
				ID:        context.IDs.New("fc_"),
				Type:      "function_call",
				Status:    ResponsesItemCompleted,
				CallID:    value.CallID,
				Name:      value.Name,
				Arguments: value.Arguments.Raw,
				Namespace: value.Namespace,
			})

		case *CanonicalFunctionResultItem:
			return nil, report, &UnsupportedFeatureError{
				Protocol: "responses",
				Path:     "output[]",
				Feature:  "function result in model output",
			}

		case *CanonicalReasoningItem:
			var reasoning ResponsesReasoningOutputItem
			if err := json.Unmarshal(value.Raw, &reasoning); err != nil {
				return nil, report, fmt.Errorf("response reasoning item: %w", err)
			}
			// No clear is needed here. The canonical item's raw bytes never
			// carry the provider routing marker: the decode path strips it
			// before the canonical bytes are cut, and that is the only live
			// cut point. A defensive clear on this line was DEAD - verified by
			// removing it and observing the rendered output unchanged, with
			// and without the marker present in the raw bytes - so it is
			// deleted rather than kept as unreachable "defence in depth".
			envelope.Output = append(envelope.Output, &reasoning)

		default:
			return nil, report, fmt.Errorf(
				"response item: unknown canonical item type %T",
				item,
			)
		}
	}

	// Responses requires every usage component when the object is present.
	// Normalize arithmetic and apply the same component policy as streaming.
	usage, err := renderResponsesUsage(response.Usage, context.lossPolicy(), &report, true)
	if err != nil {
		return nil, report, err
	}
	envelope.Usage = usage

	// Failed responses carry an error object.
	if response.Status == CanonicalResponseFailed {
		envelope.Error = &ResponsesEnvelopeError{
			Message: response.ErrorMessage,
		}
	}
	if response.Status == CanonicalResponseIncomplete {
		envelope.IncompleteDetails = &ResponsesIncompleteDetails{
			Reason: response.IncompleteReason,
		}
	}

	// Request echo. The effective values were normalized at request decode
	// with the pinned API defaults, so the envelope echo always carries a
	// complete, valid value for the required fields.
	echoRequest(&envelope, context.OriginalResponsesRequest)

	body, err := json.Marshal(envelope)
	if err != nil {
		return nil, report, err
	}
	return body, report, nil
}

// requestedClientModelAlias returns the stable client-facing model alias for
// the converted response: the requested client model when the context carries
// no resolution, otherwise the context's client model (which the handler sets
// from the mapping's ClientResponseModel).
func requestedClientModelAlias(response CanonicalResponse, context *ExchangeContext) string {
	if context.RequestedClientModel != "" {
		return context.RequestedClientModel
	}
	return response.Model
}
