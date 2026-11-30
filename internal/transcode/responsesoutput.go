package transcode

import "encoding/json"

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

// continueWithOutput returns the conversation a completed reply continues: the
// request's turns and the reply's. Retained history is validated again by the
// renderer of the next request, which needs object arguments, so a call that
// has none is omitted and counted rather than failing a request whose client
// never sent it. Plaintext reasoning is not conversation; opaque reasoning is.
func continueWithOutput(requestTurns []CanonicalTurn, items []ResponsesOutputItem) (turns []CanonicalTurn, omitted int) {
	turns = append(make([]CanonicalTurn, 0, len(requestTurns)+2), requestTurns...)
	// A turn this reply opened may grow; the client's own last turn may not.
	open := false
	for _, item := range items {
		var parts []CanonicalPart
		joins := false
		switch value := item.(type) {
		case *ResponsesOutputMessage:
			content, err := responsesOutputContentToCanonical(value.Content)
			if err != nil {
				continue
			}
			for _, part := range content {
				if _, thinking := part.(CanonicalThinkingPart); !thinking {
					parts = append(parts, part)
				}
			}
			joins = open && endsInReasoning(turns)
		case *ResponsesFunctionCallOutputItem:
			arguments := ParseToolArguments(value.Arguments)
			if !arguments.IsObject {
				omitted++
				continue
			}
			parts = append(parts, CanonicalFunctionCall{
				CallID: value.CallID, Name: value.Name, Namespace: value.Namespace, Arguments: arguments.Object,
			})
			joins = open
		case *ResponsesReasoningOutputItem:
			if token := string(value.EncryptedContent); isReasoningEnvelope(token) {
				parts = append(parts, CanonicalReasoning{Token: token})
			}
			joins = open
		}
		if len(parts) == 0 {
			continue
		}
		if joins {
			turns[len(turns)-1].Parts = append(turns[len(turns)-1].Parts, parts...)
			continue
		}
		turns = append(turns, CanonicalTurn{Role: CanonicalAssistant, Parts: parts})
		open = true
	}
	return turns, omitted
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
