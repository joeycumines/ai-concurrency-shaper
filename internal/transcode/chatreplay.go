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
	case "reasoning_content", "reasoning":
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
