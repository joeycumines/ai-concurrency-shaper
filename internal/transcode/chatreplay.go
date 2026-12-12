package transcode

// Chat reasoning replay: the mode in force decides which provider reasoning
// member is captured into a sealed record and restored on the next request.

import "encoding/json"

// sealChatReasoning captures the active mode's reasoning text as a
// chat_reasoning_text record and appends its carrier to the response.
func sealChatReasoning(
	response *CanonicalResponse,
	facts ChatReplayFacts,
	context *ExchangeContext,
	report *ConversionReport,
) error {
	switch context.chatReplayMode() {
	case "google_extra_content":
		return sealExtraContentSignatures(response, facts, context, report)
	case "reasoning_content", "reasoning":
	case "reasoning_details":
		if len(facts.ReasoningDetails) == 0 {
			return nil
		}
		unit, err := replayUnitFromArtifact(reasoningChatReasoningDetails, facts.ReasoningDetails)
		if err != nil {
			return err
		}
		unit.Anchor.NextCallID = facts.NextCallID
		token, ok := context.sealReasoningUnits(nil, unit)
		if !ok {
			return report.Lose(context.lossPolicy(), FeatureAuthenticatedThinking, "choices[].message.reasoning_details",
				"the structured reasoning cannot be carried for this exchange")
		}
		item, err := canonicalSealedReasoning(context.IDs, token)
		if err != nil {
			return err
		}
		response.Items = append(response.Items, item)
		return nil
	default:
		return nil
	}
	if facts.ReasoningText == "" {
		return nil
	}
	record, err := json.Marshal(map[string]string{
		"text":         facts.ReasoningText,
		"source_field": facts.SourceField,
	})
	if err != nil {
		return err
	}
	unit, err := replayUnitFromArtifact(reasoningChatReasoningText, record)
	if err != nil {
		return err
	}
	unit.Anchor.NextCallID = facts.NextCallID
	token, ok := context.sealReasoningUnits(nil, unit)
	if !ok {
		return report.Lose(
			context.lossPolicy(),
			FeatureAuthenticatedThinking,
			"choices[].message.reasoning",
			"the assistant reasoning text cannot be carried for this exchange",
		)
	}
	item, err := canonicalSealedReasoning(context.IDs, token)
	if err != nil {
		return err
	}
	response.Items = append(response.Items, item)
	return nil
}

// sealExtraContentSignatures seals the Gemini-compat thought signatures and
// writes call-level ones into the signature store at logical completion.
func sealExtraContentSignatures(
	response *CanonicalResponse,
	facts ChatReplayFacts,
	context *ExchangeContext,
	report *ConversionReport,
) error {
	seal := func(signature, level, callID string) error {
		record, err := json.Marshal(map[string]string{"signature": signature, "level": level})
		if err != nil {
			return err
		}
		unit, err := replayUnitFromArtifact(reasoningChatExtraContentSignature, record)
		if err != nil {
			return err
		}
		unit.Anchor.CallID = callID
		token, ok := context.sealReasoningUnits(nil, unit)
		if !ok {
			return report.Lose(context.lossPolicy(), FeatureAuthenticatedThinking, "choices[].message.extra_content",
				"the thought signature cannot be carried for this exchange")
		}
		item, err := canonicalSealedReasoning(context.IDs, token)
		if err != nil {
			return err
		}
		response.Items = append(response.Items, item)
		return nil
	}
	if facts.ExtraContentMessage != "" {
		if err := seal(facts.ExtraContentMessage, "message", ""); err != nil {
			return err
		}
	}
	if len(facts.ExtraContentCalls) == 0 {
		return nil
	}
	for _, item := range response.Items {
		call, ok := item.(*CanonicalFunctionCallItem)
		if !ok {
			continue
		}
		signature := facts.ExtraContentCalls[call.CallID]
		if signature == "" {
			continue
		}
		if err := seal(signature, "tool_call", call.CallID); err != nil {
			return err
		}
		if context.GeminiSignatures != nil {
			key := context.GeminiSignatures.Key(context.GeminiSignatureScope, call.CallID, call.Namespace, call.Name, call.Arguments.Object)
			context.GeminiSignatures.Put(key, signature)
		}
	}
	return nil
}

// sealStreamReasoning seals the streamed assistant reasoning as one record and
// returns its carrier item's events.
func (s *chatResponsesStreamState) sealStreamReasoning() ([]ResponsesSSEEvent, error) {
	sourceField := s.reasoningSourceField
	if sourceField == "" {
		sourceField = "reasoning"
	}
	record, err := json.Marshal(map[string]string{"text": s.reasoningSeen.String(), "source_field": sourceField})
	if err != nil {
		return nil, err
	}
	unit, err := replayUnitFromArtifact(reasoningChatReasoningText, record)
	if err != nil {
		return nil, err
	}
	for _, pending := range s.pendingCalls {
		unit.Anchor.NextCallID = pending.callID
		break
	}
	token, ok := s.ctx.sealReasoningUnits(nil, unit)
	if !ok {
		return nil, s.report.Lose(s.policy, FeatureAuthenticatedThinking, "choices[].delta.reasoning",
			"the assistant reasoning text cannot be carried for this exchange")
	}
	if err := s.budget.addItem(); err != nil {
		return nil, s.wireError(err)
	}
	item := sealedReasoningItem(s.ctx.IDs.New("rs_"), token)
	outputIndex := s.itemIndex
	s.itemIndex++
	s.items = append(s.items, openResponsesItem{outputIndex: outputIndex, openPartIndex: -1, item: item})
	return []ResponsesSSEEvent{
		s.builder.OutputItemAdded(outputIndex, item),
		s.builder.OutputItemDone(outputIndex, item),
	}, nil
}
