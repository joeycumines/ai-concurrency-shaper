package transcode

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"maps"

	"sort"
	"strings"

	"github.com/joeycumines/ai-concurrency-shaper/internal/transcode/wire"
)

// Chat reasoning replay: the mode in force decides which provider reasoning
// member is captured into a sealed record and restored on the next request.

// ChatReplayFacts is what a chat reply carries for the replay layer.
type ChatReplayFacts struct {
	ReasoningText string
	SourceField   string
	// ReasoningDetails is the canonical structured reasoning array.
	ReasoningDetails []byte
	// ExtraContentMessage is the message-level Gemini-compat signature.
	ExtraContentMessage string
	// ExtraContentCalls maps a tool call id to its Gemini-compat signature.
	ExtraContentCalls map[string]string
	// InputTransformations is the upstream's raw transformation report.
	InputTransformations json.RawMessage
}

// chatReplayFacts extracts the replay-relevant members of a chat reply, so the
// decoder itself stays free of replay concerns.
func chatReplayFacts(body []byte) (ChatReplayFacts, error) {
	var facts ChatReplayFacts
	var envelope struct {
		InputTransformations json.RawMessage `json:"input_transformations"`
		Choices              []struct {
			Message *ChatAssistantMessage `json:"message"`
		} `json:"choices"`
	}
	if err := wire.DecodeTolerant(body, &envelope); err != nil {
		return facts, upstreamWireError(UpstreamChatCompletions, 0, err)
	}
	facts.InputTransformations = envelope.InputTransformations
	for _, choice := range envelope.Choices {
		message := choice.Message
		if message == nil {
			continue
		}
		reasoningText, reasoningPath, _ := resolveChatReasoningSpelling(
			message.Reasoning, message.ReasoningContent,
			"choices[].message.reasoning", "choices[].message.reasoning_content",
		)
		if reasoningText != "" {
			facts.ReasoningText = reasoningText
			facts.SourceField = strings.TrimPrefix(reasoningPath, "choices[].message.")
		}
		if len(message.ReasoningDetails) > 0 {
			canonical, err := CanonicalJSON(message.ReasoningDetails)
			if err != nil {
				return facts, upstreamWireError(UpstreamChatCompletions, 0, fmt.Errorf("reasoning_details: %w", err))
			}
			facts.ReasoningDetails = canonical
		}
		if len(message.ExtraContent) > 0 {
			facts.ExtraContentMessage = googleThoughtSignature(message.ExtraContent)
		}
		for _, call := range message.ToolCalls {
			if len(call.ExtraContent) == 0 || call.ID == nil {
				continue
			}
			if signature := googleThoughtSignature(call.ExtraContent); signature != "" {
				if facts.ExtraContentCalls == nil {
					facts.ExtraContentCalls = make(map[string]string)
				}
				facts.ExtraContentCalls[*call.ID] = signature
			}
		}
		break
	}
	return facts, nil
}

// chatReplayFactsOrLoss reads the replay facts. In a replay mode a malformed
// extension is fatal (the mode cannot work without it); in mode off the
// extension is inert, so a body the strict decoder accepted but the facts
// reader cannot is one observable loss instead of a failed exchange.
func chatReplayFactsOrLoss(body []byte, context *ExchangeContext, report *ConversionReport) (ChatReplayFacts, bool, error) {
	facts, err := chatReplayFacts(body)
	if err == nil {
		return facts, true, nil
	}
	if context.chatReplayMode() != "" {
		return ChatReplayFacts{}, false, err
	}
	if loseErr := report.Lose(context.lossPolicy(), FeatureProviderReasoningText, "choices[].message",
		"the provider reasoning extension could not be read"); loseErr != nil {
		return ChatReplayFacts{}, false, loseErr
	}
	return ChatReplayFacts{}, false, nil
}

// sealChatReasoning captures the active mode's reasoning text as a
// chat_reasoning_text record and prepends its carrier to the response.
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
	seal := func(signature, level, callID, namespace, fnName string, args json.RawMessage) error {
		record, err := json.Marshal(map[string]string{"signature": signature, "level": level})
		if err != nil {
			return err
		}
		unit, err := replayUnitFromArtifact(reasoningChatExtraContentSignature, record)
		if err != nil {
			return err
		}
		unit.Anchor.CallID = callID
		if callID != "" {
			unit.Anchor.Namespace, unit.Anchor.FnName, unit.Anchor.ArgsSHA256 = namespace, fnName, canonicalArgsSHA256(args)
		}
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
		if err := seal(facts.ExtraContentMessage, "message", "", "", "", nil); err != nil {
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
		if err := seal(signature, "tool_call", call.CallID, call.Namespace, call.Name, call.Arguments.Object); err != nil {
			return err
		}
		response.Source.GeminiCallSignatures = append(response.Source.GeminiCallSignatures, GeminiCallSignature{
			CallID: call.CallID, Namespace: call.Namespace, Function: call.Name, Arguments: call.Arguments.Object, Signature: signature,
		})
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
	var text strings.Builder
	text.WriteString(s.reasoningSeen.String())
	// Reasoning held behind an incomplete tool call has not been converted yet,
	// but it belongs to this turn: it is released after the seal, so reading
	// only the converted text would drop it from the record.
	for _, held := range s.heldContent {
		heldText, _, _ := resolveChatReasoningSpelling(held.Reasoning, held.ReasoningContent, "reasoning", "reasoning_content")
		text.WriteString(heldText)
	}
	record, err := json.Marshal(map[string]string{"text": text.String(), "source_field": sourceField})
	if err != nil {
		return nil, err
	}
	unit, err := replayUnitFromArtifact(reasoningChatReasoningText, record)
	if err != nil {
		return nil, err
	}
	token, ok := s.ctx.sealReasoningUnits(nil, unit)
	if !ok {
		return nil, s.report.Lose(s.policy, FeatureAuthenticatedThinking, "choices[].delta.reasoning",
			"the assistant reasoning text cannot be carried for this exchange")
	}
	if err := s.budget.addItem(); err != nil {
		return nil, s.wireError(err)
	}
	// The carrier is a separate item: close whatever block is still open first.
	closes, err := s.closeOpenMessageItem()
	if err != nil {
		return nil, err
	}
	reasoningCloses, err := s.closeOpenReasoningItem()
	if err != nil {
		return nil, err
	}
	item := sealedReasoningItem(s.ctx.IDs.New("rs_"), token)
	outputIndex := s.itemIndex
	s.itemIndex++
	s.items = append(s.items, openResponsesItem{outputIndex: outputIndex, openPartIndex: -1, item: item})
	// Hold the carrier for the terminal release: a tool-use block can still be
	// open here, and a reasoning item emitted inside it fails the downstream
	// stream lifecycle. The held events are built after the item closures.
	s.heldCarriers = append(s.heldCarriers, heldCarrier{outputIndex: outputIndex, item: item})
	return append(closes, reasoningCloses...), nil
}

// mergeReasoningDetailsFragment folds one streamed details array into the
// per-index merge: text, summary, and data concatenate; signature, id, and
// format take the last non-empty value; other members keep the first value;
// and a shared index must agree on its identity.
func (s *chatResponsesStreamState) mergeReasoningDetailsFragment(raw json.RawMessage) error {
	// A delta may carry one entry object or an array of them.
	trimmed := bytes.TrimSpace(raw)
	if len(trimmed) > 0 && trimmed[0] == '{' {
		trimmed = append(append([]byte("["), trimmed...), ']')
	}
	var entries []map[string]json.RawMessage
	if err := json.Unmarshal(trimmed, &entries); err != nil {
		return s.wireError(fmt.Errorf("reasoning_details: %w", err))
	}
	if s.detailsMerged == nil {
		s.detailsMerged = make(map[int]map[string]any)
	}
	for _, entry := range entries {
		var index int
		rawIndex, ok := entry["index"]
		if !ok || json.Unmarshal(rawIndex, &index) != nil {
			return s.wireError(errors.New("a reasoning_details entry has no numeric index"))
		}
		merged, ok := s.detailsMerged[index]
		if !ok {
			merged = make(map[string]any)
			s.detailsMerged[index] = merged
		}
		for name, value := range entry {
			if name == "index" {
				continue
			}
			var text string
			isString := json.Unmarshal(value, &text) == nil
			switch name {
			case "type", "id", "format":
				if !isString {
					return s.wireError(fmt.Errorf("reasoning_details %s is not a string", name))
				}
				if existing, present := merged[name].(string); present && existing != "" && text != "" && existing != text {
					return s.wireError(fmt.Errorf("reasoning_details index %d disagrees on %s", index, name))
				}
				if text != "" {
					merged[name] = text
				}
			case "text", "summary", "data":
				if !isString {
					return s.wireError(fmt.Errorf("reasoning_details %s is not a string", name))
				}
				if existing, ok := merged[name].(string); ok {
					merged[name] = existing + text
				} else {
					merged[name] = text
				}
			case "signature":
				if text != "" {
					merged[name] = text
				}
			default:
				if _, present := merged[name]; !present {
					merged[name] = value
				}
			}
		}
	}
	return nil
}

// mergedReasoningDetails renders the merged entries in ascending index order.
func (s *chatResponsesStreamState) mergedReasoningDetails() ([]byte, error) {
	if len(s.detailsMerged) == 0 {
		return nil, nil
	}
	indexes := make([]int, 0, len(s.detailsMerged))
	for index := range s.detailsMerged {
		indexes = append(indexes, index)
	}
	sort.Ints(indexes)
	out := make([]map[string]any, 0, len(indexes))
	for _, index := range indexes {
		entry := map[string]any{"index": index}
		maps.Copy(entry, s.detailsMerged[index])
		out = append(out, entry)
	}
	return json.Marshal(out)
}

// hasHeldReasoning reports whether content held behind an incomplete tool call
// carries reasoning the sealed record must still include.
func (s *chatResponsesStreamState) hasHeldReasoning() bool {
	for _, held := range s.heldContent {
		if derefStr(held.Reasoning) != "" || derefStr(held.ReasoningContent) != "" {
			return true
		}
	}
	return false
}

// sealStreamReplay seals the active mode's streamed artifacts into carriers.
func (s *chatResponsesStreamState) sealStreamReplay() ([]ResponsesSSEEvent, error) {
	mode := s.ctx.chatReplayMode()
	if mode == "" || s.replayNoted {
		return nil, nil
	}
	s.replayNoted = true
	switch mode {
	case "reasoning_content", "reasoning":
		if s.reasoningSeen.Len() == 0 && !s.hasHeldReasoning() {
			return nil, nil
		}
		return s.sealStreamReasoning()
	case "reasoning_details":
		// Content held behind an incomplete tool call is released after the
		// seal, so its details are folded in here before the merge is read.
		for _, held := range s.heldContent {
			if len(held.ReasoningDetails) > 0 {
				if err := s.mergeReasoningDetailsFragment(held.ReasoningDetails); err != nil {
					return nil, err
				}
			}
		}
		details, err := s.mergedReasoningDetails()
		if err != nil || len(details) == 0 {
			return nil, err
		}
		return s.sealStreamCarrier(reasoningChatReasoningDetails, details)
	case "google_extra_content":
		return s.sealStreamExtraContent()
	}
	return nil, nil
}

// sealStreamCarrier seals one artifact as a carrier reasoning item.
func (s *chatResponsesStreamState) sealStreamCarrier(family reasoningFamily, artifact []byte) ([]ResponsesSSEEvent, error) {
	unit, err := replayUnitFromArtifact(family, artifact)
	if err != nil {
		return nil, err
	}
	token, ok := s.ctx.sealReasoningUnits(nil, unit)
	if !ok {
		return nil, s.report.Lose(s.policy, FeatureAuthenticatedThinking, "choices[].delta",
			"the streamed reasoning cannot be carried for this exchange")
	}
	if err := s.budget.addItem(); err != nil {
		return nil, s.wireError(err)
	}
	// The carrier is a separate item: close whatever block is still open first.
	closes, err := s.closeOpenMessageItem()
	if err != nil {
		return nil, err
	}
	reasoningCloses, err := s.closeOpenReasoningItem()
	if err != nil {
		return nil, err
	}
	item := sealedReasoningItem(s.ctx.IDs.New("rs_"), token)
	outputIndex := s.itemIndex
	s.itemIndex++
	s.items = append(s.items, openResponsesItem{outputIndex: outputIndex, openPartIndex: -1, item: item})
	// Held like the reasoning-text carrier: it must follow the terminal's item
	// closures, never interrupt an open tool-use block.
	s.heldCarriers = append(s.heldCarriers, heldCarrier{outputIndex: outputIndex, item: item})
	return append(closes, reasoningCloses...), nil
}

// sealStreamExtraContent seals the streamed Google thought signatures.
func (s *chatResponsesStreamState) sealStreamExtraContent() ([]ResponsesSSEEvent, error) {
	// The carriers are separate items: close whatever block is open first.
	closures, err := s.closeOpenMessageItem()
	if err != nil {
		return nil, err
	}
	reasoningClosures, err := s.closeOpenReasoningItem()
	if err != nil {
		return nil, err
	}
	events := append(closures, reasoningClosures...)
	seal := func(signature, level, callID, namespace, fnName, args string) error {
		record, err := json.Marshal(map[string]string{"signature": signature, "level": level})
		if err != nil {
			return err
		}
		unit, err := replayUnitFromArtifact(reasoningChatExtraContentSignature, record)
		if err != nil {
			return err
		}
		unit.Anchor.CallID = callID
		if callID != "" {
			unit.Anchor.Namespace, unit.Anchor.FnName, unit.Anchor.ArgsSHA256 = namespace, fnName, canonicalArgsSHA256(json.RawMessage(args))
		}
		token, ok := s.ctx.sealReasoningUnits(nil, unit)
		if !ok {
			return s.report.Lose(s.policy, FeatureAuthenticatedThinking, "choices[].delta.extra_content",
				"the thought signature cannot be carried for this exchange")
		}
		if err := s.budget.addItem(); err != nil {
			return s.wireError(err)
		}
		item := sealedReasoningItem(s.ctx.IDs.New("rs_"), token)
		outputIndex := s.itemIndex
		s.itemIndex++
		s.items = append(s.items, openResponsesItem{outputIndex: outputIndex, openPartIndex: -1, item: item})
		s.heldCarriers = append(s.heldCarriers, heldCarrier{outputIndex: outputIndex, item: item})
		return nil
	}
	if s.extraMessage != "" {
		if err := seal(s.extraMessage, "message", "", "", "", ""); err != nil {
			return nil, err
		}
	}
	ids := make([]string, 0, len(s.extraCalls))
	for id := range s.extraCalls {
		ids = append(ids, id)
	}
	sort.Strings(ids)
	for _, id := range ids {
		namespace, name, arguments, found := s.streamCallIdentity(id)
		if !found {
			namespace, name, arguments = "", "", ""
		}
		if err := seal(s.extraCalls[id], "tool_call", id, namespace, name, arguments); err != nil {
			return nil, err
		}
		// The store write is deferred to stream success like every other
		// streamed signature, so a truncated stream retains nothing. An
		// unknown call still seals under its call id; it just cannot be
		// addressed in the identity-keyed store.
		if s.ctx.GeminiSignatures == nil || !found {
			continue
		}
		key := s.ctx.GeminiSignatures.Key(s.ctx.GeminiSignatureScope, id, namespace, name, json.RawMessage(arguments))
		s.ctx.pendingSignatures = append(s.ctx.pendingSignatures, pendingSignature{key: key, signature: s.extraCalls[id]})
	}
	return events, nil
}

// streamCallIdentity returns the identity a streamed call was emitted with:
// the same namespace, name and materialized arguments the client received.
// Sealed calls live in closedCalls rather than items, so both are searched.
func (s *chatResponsesStreamState) streamCallIdentity(id string) (namespace, name, arguments string, ok bool) {
	for _, pending := range s.closedCalls {
		if pending.callID == id {
			name, namespace = s.ctx.ToolNames.clientCallName(pending.name)
			arguments = pending.complete.String()
			if arguments == "" {
				arguments = "{}"
			}
			return namespace, name, arguments, true
		}
	}
	for _, pending := range s.pendingCalls {
		if pending.callID == id {
			name, namespace = s.ctx.ToolNames.clientCallName(pending.name)
			arguments = pending.complete.String()
			if arguments == "" {
				arguments = "{}"
			}
			return namespace, name, arguments, true
		}
	}
	return "", "", "", false
}
