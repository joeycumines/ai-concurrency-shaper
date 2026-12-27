package transcode

import (
	"bytes"
	"cmp"
	"encoding/json"
	"fmt"
	"slices"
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
		if !emptyReasoningDetails(message.ReasoningDetails) {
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

// replayCaptureLimit bounds the reasoning text and the reasoning details one
// stream retains for replay: more than one artifact may hold is never sealed.
func (s *chatResponsesStreamState) replayCaptureLimit() int {
	if codec := s.ctx.ReasoningCodec; codec != nil && codec.MaxArtifactBytes > 0 {
		return codec.MaxArtifactBytes
	}
	return maxStreamAccumulatedBytes
}

// captureReasoning retains streamed reasoning text for the replay record and for
// the think probe. Text neither needs is not retained, and text beyond the bound
// is released: the answer does not depend on it, so the stream goes on and the
// missing record is a loss.
func (s *chatResponsesStreamState) captureReasoning(text string) {
	mode := s.ctx.chatReplayMode()
	replayed := mode == "reasoning_content" || mode == "reasoning"
	if s.reasoningOverflow || !replayed && s.thinkDecided {
		return
	}
	if s.reasoningSeen.Len()+len(text) > s.replayCaptureLimit() {
		s.reasoningOverflow = true
		s.reasoningSeen.Reset()
		return
	}
	s.reasoningSeen.WriteString(text)
}

// captureCallSignature retains the Gemini-compat signature a fragment carries on
// the call the fragment was attributed to: a fragment need not repeat the id.
func (s *chatResponsesStreamState) captureCallSignature(pending *pendingToolCall, call ChatToolCallDelta) error {
	if len(call.ExtraContent) == 0 || s.ctx.chatReplayMode() != "google_extra_content" {
		return nil
	}
	signature := googleThoughtSignature(call.ExtraContent)
	if signature == "" {
		return nil
	}
	if pending == nil {
		return s.report.Lose(s.policy, FeatureAuthenticatedThinking, "choices[].delta.tool_calls[].extra_content",
			"the thought signature names no tool call of this reply")
	}
	if pending.thoughtSignature == signature {
		return nil
	}
	if err := s.chargeIdentity(len(signature)); err != nil {
		return err
	}
	pending.thoughtSignature = signature
	return nil
}

// loseLateReplay records replay data on a repeated terminal chunk: the reply is
// already sealed, so the data cannot join its record. An exact redelivery of
// what was captured loses nothing.
func (s *chatResponsesStreamState) loseLateReplay(chunk ChatStreamResponse) error {
	if s.lateReplayLost {
		return nil
	}
	for _, choice := range chunk.Choices {
		delta := choice.Delta
		if delta == nil {
			continue
		}
		late := false
		switch s.ctx.chatReplayMode() {
		case "google_extra_content":
			signature := googleThoughtSignature(delta.ExtraContent)
			late = signature != "" && signature != s.extraMessage
		case "reasoning_details":
			late = !emptyReasoningDetails(delta.ReasoningDetails) && !bytes.Equal(delta.ReasoningDetails, s.details.last)
		}
		if !late {
			continue
		}
		if err := s.report.Lose(s.policy, FeatureAuthenticatedThinking, "choices[].delta",
			"replay data that follows the finish reason cannot join the sealed record"); err != nil {
			return err
		}
		s.lateReplayLost = true
		return nil
	}
	return nil
}

// sealStreamReplay seals the active mode's streamed artifacts and returns the
// events of their carrier items. finish calls it once the whole reply has been
// converted.
func (s *chatResponsesStreamState) sealStreamReplay() ([]ResponsesSSEEvent, error) {
	switch s.ctx.chatReplayMode() {
	case "reasoning_content", "reasoning":
		if s.reasoningOverflow {
			return nil, s.loseOversizedReplay("choices[].delta.reasoning")
		}
		if s.reasoningSeen.Len() == 0 {
			return nil, nil
		}
		record, err := json.Marshal(map[string]string{"text": s.reasoningSeen.String(), "source_field": s.reasoningSourceField})
		if err != nil {
			return nil, err
		}
		return s.sealStreamCarrier(reasoningChatReasoningText, record, s.replyCallAnchor(),
			"choices[].delta.reasoning", "the assistant reasoning text cannot be carried for this exchange")
	case "reasoning_details":
		if s.details.overflow {
			return nil, s.loseOversizedReplay("choices[].delta.reasoning_details")
		}
		details, err := s.details.render()
		if err != nil || len(details) == 0 {
			return nil, err
		}
		return s.sealStreamCarrier(reasoningChatReasoningDetails, details, s.replyCallAnchor(),
			"choices[].delta.reasoning_details", "the streamed reasoning cannot be carried for this exchange")
	case "google_extra_content":
		return s.sealStreamExtraContent()
	}
	return nil, nil
}

// loseOversizedReplay records reasoning that outgrew the capture bound.
func (s *chatResponsesStreamState) loseOversizedReplay(path string) error {
	return s.report.Lose(s.policy, FeatureAuthenticatedThinking, path,
		fmt.Sprintf("the streamed reasoning exceeds the %d-byte bound of one replay record", s.replayCaptureLimit()))
}

// sealStreamCarrier seals one artifact and returns the events of its carrier
// reasoning item. lost is the detail reported when it cannot be sealed.
func (s *chatResponsesStreamState) sealStreamCarrier(
	family reasoningFamily,
	artifact []byte,
	anchor ReplayAnchor,
	path, lost string,
) ([]ResponsesSSEEvent, error) {
	unit, err := replayUnitFromArtifact(family, artifact)
	if err != nil {
		return nil, err
	}
	unit.Anchor = anchor
	token, ok := s.ctx.sealReasoningUnits(nil, unit)
	if !ok {
		return nil, s.report.Lose(s.policy, FeatureAuthenticatedThinking, path, lost)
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

// sealStreamExtraContent seals the streamed Google thought signatures: the
// message-level one, then each call's in the order the calls were announced.
func (s *chatResponsesStreamState) sealStreamExtraContent() ([]ResponsesSSEEvent, error) {
	const lost = "the thought signature cannot be carried for this exchange"
	var events []ResponsesSSEEvent
	seal := func(signature, level string, anchor ReplayAnchor) error {
		record, err := json.Marshal(map[string]string{"signature": signature, "level": level})
		if err != nil {
			return err
		}
		sealed, err := s.sealStreamCarrier(reasoningChatExtraContentSignature, record, anchor, "choices[].delta.extra_content", lost)
		if err != nil {
			return err
		}
		events = append(events, sealed...)
		return nil
	}
	if s.extraMessage != "" {
		if err := seal(s.extraMessage, "message", ReplayAnchor{}); err != nil {
			return nil, err
		}
	}
	for _, pending := range s.startedCalls() {
		if pending.thoughtSignature == "" {
			continue
		}
		namespace, name, arguments := s.streamCallIdentity(pending)
		if err := seal(pending.thoughtSignature, "tool_call", s.streamCallAnchor(pending)); err != nil {
			return nil, err
		}
		// The store write is deferred to stream success like every other
		// streamed signature, so a truncated stream retains nothing.
		if s.ctx.GeminiSignatures == nil {
			continue
		}
		key := s.ctx.GeminiSignatures.Key(s.ctx.GeminiSignatureScope, pending.callID, namespace, name, json.RawMessage(arguments))
		s.ctx.pendingSignatures = append(s.ctx.pendingSignatures, pendingSignature{key: key, signature: pending.thoughtSignature})
	}
	return events, nil
}

// startedCalls returns the announced tool calls in output order. Sealed calls
// live in closedCalls rather than pendingCalls, so both are included.
func (s *chatResponsesStreamState) startedCalls() []*pendingToolCall {
	calls := slices.Clone(s.closedCalls)
	for _, pending := range s.pendingCalls {
		if pending.started {
			calls = append(calls, pending)
		}
	}
	slices.SortFunc(calls, func(a, b *pendingToolCall) int { return cmp.Compare(a.outputIndex, b.outputIndex) })
	return calls
}

// streamCallIdentity returns the identity a streamed call was emitted with:
// the same namespace, name and materialized arguments the client received.
func (s *chatResponsesStreamState) streamCallIdentity(pending *pendingToolCall) (namespace, name, arguments string) {
	name, namespace = s.ctx.ToolNames.clientCallName(pending.name)
	arguments = pending.complete.String()
	if arguments == "" {
		arguments = "{}"
	}
	return namespace, name, arguments
}

// streamCallAnchor places a record on one streamed tool call.
func (s *chatResponsesStreamState) streamCallAnchor(pending *pendingToolCall) ReplayAnchor {
	namespace, name, arguments := s.streamCallIdentity(pending)
	return ReplayAnchor{
		CallID: pending.callID, Namespace: namespace, FnName: name, ArgsSHA256: canonicalArgsSHA256(json.RawMessage(arguments)),
	}
}

// replyCallAnchor places a reply-wide record on the reply's first tool call. A
// client that stores output items one by one may replay the reply as several
// assistant turns, and the call is what says which of them the record is for. A
// reply without calls, or whose identity no anchor can hold, stays unanchored.
func (s *chatResponsesStreamState) replyCallAnchor() ReplayAnchor {
	calls := s.startedCalls()
	if len(calls) == 0 {
		return ReplayAnchor{}
	}
	anchor := s.streamCallAnchor(calls[0])
	if encoded, err := anchor.Encode(); err != nil || len(encoded) > EnvelopeMaxAnchorBytes {
		return ReplayAnchor{}
	}
	return anchor
}

// attachChatReplayRecords moves each restored chat record that names a tool call
// to the turn holding that call, when the client replayed one reply as several
// adjacent assistant turns. Only the call's full identity, found exactly once,
// moves a record; otherwise it stays where the client put it. The turns passed in
// are not modified.
func attachChatReplayRecords(turns []CanonicalTurn) []CanonicalTurn {
	out := slices.Clone(turns)
	for start := 0; start < len(out); start++ {
		end := start
		for end < len(out) && out[end].Role == CanonicalAssistant {
			end++
		}
		if end-start > 1 {
			attachRunRecords(out[start:end])
		}
		start = max(start, end-1)
	}
	return out
}

// attachRunRecords applies attachChatReplayRecords to one run of adjacent
// assistant turns.
func attachRunRecords(run []CanonicalTurn) {
	holders := func(call GeminiSignatureKey) (indexes []int) {
		for i, turn := range run {
			for _, part := range turn.Parts {
				if value, ok := part.(CanonicalFunctionCall); ok && value.CallID == call.CallID && canonicalCallKey(value) == call {
					indexes = append(indexes, i)
				}
			}
		}
		return indexes
	}
	for i := range run {
		var kept []CanonicalPart
		moved := make(map[int][]CanonicalPart)
		content := false
		for _, part := range run[i].Parts {
			record, ok := part.(CanonicalReasoning)
			content = content || !ok
			if ok && record.Call.CallID != "" && isChatReplayFamily(record.Kind) {
				if found := holders(record.Call); len(found) == 1 && found[0] != i {
					moved[found[0]] = append(moved[found[0]], part)
					continue
				}
			}
			kept = append(kept, part)
		}
		// A turn of records alone would be left empty: it stays as it is.
		if len(moved) == 0 || !content {
			continue
		}
		run[i].Parts = kept
		for target, records := range moved {
			run[target].Parts = slices.Concat(run[target].Parts, records)
		}
	}
}

// canonicalCallKey is a call's identity in the form a record's anchor names it.
func canonicalCallKey(call CanonicalFunctionCall) GeminiSignatureKey {
	return GeminiSignatureKey{
		CallID: call.CallID, Namespace: call.Namespace, Function: call.Name, ArgsSHA256: canonicalArgsSHA256(call.Arguments),
	}
}

// isChatReplayFamily reports whether a record came from a chat upstream.
func isChatReplayFamily(family reasoningFamily) bool {
	switch family {
	case reasoningChatReasoningText, reasoningChatReasoningDetails, reasoningChatExtraContentSignature:
		return true
	}
	return false
}

// firstCurrentTurn returns the index after the last user turn that holds more
// than tool results: the assistant turns from there on are the current turn, the
// only ones whose thought signatures Gemini validates.
func firstCurrentTurn(turns []CanonicalTurn) int {
	for i, turn := range slices.Backward(turns) {
		if turn.Role != CanonicalUser {
			continue
		}
		for _, part := range turn.Parts {
			if _, result := part.(CanonicalFunctionResult); !result {
				return i + 1
			}
		}
	}
	return len(turns)
}
