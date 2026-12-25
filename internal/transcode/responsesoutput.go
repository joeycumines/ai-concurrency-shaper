package transcode

import (
	"encoding/json"
	"fmt"
)

// echoRequest fills the envelope members the Responses contract returns from
// the request.
func echoRequest(envelope *ResponseEnvelope, echo *ResponsesRequestEcho) {
	if echo == nil {
		return
	}
	envelope.Instructions = echo.Instructions
	if echo.MaxOutputTokens != nil {
		value := int64(*echo.MaxOutputTokens)
		envelope.MaxOutputTokens = &value
	}
	envelope.ParallelToolCalls = new(echo.ParallelToolCalls)
	envelope.PreviousResponseID = echo.PreviousResponseID
	envelope.Store = echo.Store
	envelope.Temperature = &echo.Temperature
	envelope.TopP = &echo.TopP
	envelope.Truncation = echo.Truncation
	envelope.User = echo.User
	envelope.Metadata = echo.Metadata
	envelope.Tools = echo.Tools
	envelope.ToolChoice = &echo.ToolChoice
	envelope.Reasoning = echo.Reasoning
	envelope.Text = echo.Text
	envelope.ServiceTier = echo.ServiceTier
	envelope.TopLogprobs = echo.TopLogprobs
}

// responsesOutputItemToCanonical preserves the content of one completed
// Responses output item. Both JSON replies and streamed continuity use the same
// conversion, so retaining a stream does not reinterpret its finished output.
func responsesOutputItemToCanonical(item ResponsesOutputItem) (CanonicalResponseItem, error) {
	switch value := item.(type) {
	case *ResponsesOutputMessage:
		parts, err := responsesOutputContentToCanonical(value.Content)
		if err != nil {
			return nil, err
		}
		return &CanonicalMessageItem{
			ID: value.ID, Role: CanonicalAssistant,
			Phase: Optional[string]{Value: value.Phase, Set: value.Phase != ""}, Parts: parts,
		}, nil
	case *ResponsesFunctionCallOutputItem:
		return &CanonicalFunctionCallItem{
			ItemID: value.ID, CallID: value.CallID, Name: value.Name, Namespace: value.Namespace,
			Arguments: ParseToolArguments(value.Arguments),
		}, nil
	case *ResponsesFunctionCallOutputResultItem:
		parts, err := responsesFunctionOutputToCanonical(value.Output)
		if err != nil {
			return nil, err
		}
		return &CanonicalFunctionResultItem{ItemID: value.ID, CallID: value.CallID, Parts: parts}, nil
	case *ResponsesCompactionOutputItem:
		// A compaction artifact is opaque provider state; the exchange seals it
		// into its carrier before the client sees it (sealCompactionItems).
		return &CanonicalCompactionItem{ID: value.ID, EncryptedContent: value.EncryptedContent}, nil
	case *ResponsesReasoningOutputItem:
		// The provider's routing marker never crosses into a client or its
		// retained history. Copy before stripping it: the stream FSM still
		// owns the original item.
		valueCopy := *value
		valueCopy.Format = nil
		raw, err := json.Marshal(&valueCopy)
		if err != nil {
			return nil, err
		}
		return &CanonicalReasoningItem{Raw: raw}, nil
	default:
		return nil, fmt.Errorf("unknown item type %T", item)
	}
}

// continueWithOutput returns the conversation a completed stream continues.
// It shares the JSON reply's retention rules, including sealing Responses
// ciphertext before retaining it for a client of another dialect.
func continueWithOutput(context *ExchangeContext, requestTurns []CanonicalTurn, items []ResponsesOutputItem) (turns []CanonicalTurn, omitted int) {
	response := CanonicalResponse{Items: make([]CanonicalResponseItem, 0, len(items))}
	for _, item := range items {
		converted, err := responsesOutputItemToCanonical(item)
		if err != nil {
			continue // Unreplayable output does not invalidate an already delivered reply.
		}
		response.Items = append(response.Items, converted)
	}
	var sealReport ConversionReport
	sealOmitted := 0
	if sealed, sealErr := sealCompactionItems(response.Items, context, &sealReport); sealErr != nil {
		// A refused seal leaves the item unreplayable: it is counted as an
		// omission the caller logs, and the follow-up drops it likewise.
		sealOmitted++
	} else {
		response.Items = sealed
	}
	outputTurns, omitted := responseItemsToTurns(response, context)
	omitted += sealOmitted
	turns = append(make([]CanonicalTurn, 0, len(requestTurns)+len(outputTurns)), requestTurns...)
	return append(turns, outputTurns...), omitted
}

func endsInReasoning(turns []CanonicalTurn) bool {
	parts := turns[len(turns)-1].Parts
	_, ok := parts[len(parts)-1].(CanonicalReasoning)
	return ok
}

// reasoningSummaryTexts returns the readable summary of a reasoning item.
func reasoningSummaryTexts(item *ResponsesReasoningOutputItem) (texts []string) {
	for _, summary := range item.Summary {
		if summary.Text != "" {
			texts = append(texts, summary.Text)
		}
	}
	return texts
}

// decodeReasoningItem reads a canonical reasoning item.
func decodeReasoningItem(item *CanonicalReasoningItem) (*ResponsesReasoningOutputItem, error) {
	var out ResponsesReasoningOutputItem
	if err := json.Unmarshal(item.Raw, &out); err != nil {
		return nil, err
	}
	return &out, nil
}

// canonicalSealedReasoning is the canonical form of a reply's opaque reasoning.
func canonicalSealedReasoning(ids *ExchangeIDs, token string) (*CanonicalReasoningItem, error) {
	raw, err := json.Marshal(sealedReasoningItem(ids.New("rs_"), token))
	if err != nil {
		return nil, err
	}
	return &CanonicalReasoningItem{Raw: raw}, nil
}
