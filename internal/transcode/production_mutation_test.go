package transcode

import (
	"context"
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// Production-code mutation harness (D2/A1). Unlike trace-level or spec-level
// mutants, these mutate REAL production source through `go build -overlay`,
// then run a named behavioral detector in a fresh `go test` subprocess. A
// mutant is only "caught" when that detector fails.
//
// Integration-gated: ordinary go test never recompiles the package.

type productionMutation struct {
	name       string
	pkg        string // optional; defaults to ./internal/transcode
	file       string
	from       string
	to         string
	detector   string // exact -run regex for the test that must fail
	detectorID string // named rule recorded in the ledger
}

func a1ProductionMutations() []productionMutation {
	return []productionMutation{
		{
			name: "a1_zero_arg_braces_dropped", file: "chatstreamtools.go",
			from:     "\tif arguments == \"\" {\n\t\targuments = \"{}\"\n\t}",
			to:       "\t// MUTANT: zero-argument synthesis removed",
			detector: "TestChatToResponsesEmptyToolArguments", detectorID: "zero_arg_tool_synthesis",
		},
		{
			name: "a1_service_tier_loss_dropped", file: "chatstreamstate.go",
			from:     "\tif s.serviceTierLossRecorded {\n\t\treturn nil\n\t}",
			to:       "\tif true { return nil }",
			detector: "TestChatStreamCurrentShape", detectorID: "response_service_tier_loss",
		},
		{
			name: "a1_unknown_finish_accepted", file: "chatstreamterminal.go",
			from:     "\tdefault:\n\t\treturn nil, &UnsupportedFeatureError{",
			to:       "\tdefault:\n\t\treturn events, nil // MUTANT: unknown finish accepted\n\t\t_ = &UnsupportedFeatureError{",
			detector: "TestChatStreamUnknownFinishReasonRejected", detectorID: "unknown_finish_reason_rejection",
		},
		{
			name: "a1_stream_error_latch_dropped", file: "chatstreamstate.go",
			from:     "\tif s.streamError != nil {\n\t\treturn nil, s.streamError\n\t}",
			to:       "\tif false && s.streamError != nil {\n\t\treturn nil, s.streamError\n\t}",
			detector: "TestChatStreamErrorLatchesOnSecondConvert", detectorID: "stream_error_latch",
		},
		{
			name: "a1_accumulated_bound_dropped", file: "chatstreamstate.go",
			from:     "\tif builder.Len()+added > maxStreamAccumulatedBytes {",
			to:       "\tif false && builder.Len()+added > maxStreamAccumulatedBytes {",
			detector: "TestStreamBoundProbes", detectorID: "accumulated_semantic_bound",
		},
		{
			name: "a1_repeated_terminal_not_detected", file: "chatstreamusage.go",
			from:     "\t\tif (d.Content != nil && *d.Content != \"\") ||",
			to:       "\t\tif false && (d.Content != nil && *d.Content != \"\") ||",
			detector: "TestChatStreamRepeatedTerminalRequiresEmptyDelta", detectorID: "repeated_terminal_detection",
		},
		{
			name: "a1_phase2_usage_absorb_dropped", file: "chatstreamusage.go",
			from:     "func (s *chatResponsesStreamState) absorbPhase2Accounting(chunk ChatStreamResponse) error {",
			to:       "func (s *chatResponsesStreamState) absorbPhase2Accounting(chunk ChatStreamResponse) error { return nil // MUTANT",
			detector: "TestChatStreamUsageTailProducesRealTotals", detectorID: "phase2_usage_absorption",
		},
		{
			name: "a1_missing_sentinel_note_dropped", file: "chatstreamterminal.go",
			from:     "func (s *chatResponsesStreamState) noteMissingSentinel() error {",
			to:       "func (s *chatResponsesStreamState) noteMissingSentinel() error { return nil // MUTANT",
			detector: "TestChatStreamReleasesCapturedMissingSentinelTail", detectorID: "missing_sentinel_note",
		},
		{
			name: "a1_legacy_fragment_rejected", file: "chatstreamdecode.go",
			from:     "errors.New(\"chat stream chunk legacy function_call has neither name nor arguments\")",
			to:       "errors.New(\"MUTANT legacy rejection\")",
			detector: "TestChatStreamLegacyFunctionCallWithoutContentRejected", detectorID: "legacy_fragment_parse",
		},
		{
			name: "a1_unknown_tool_closure", file: "chatstreamterminal.go",
			from:     "\t\tif !pending.started {",
			to:       "\t\tif false && !pending.started {",
			detector: "TestChatStreamUnstartedToolNeverClosed", detectorID: "unstarted_tool_rejection",
		},
		{
			name: "a1_chunk_decode_dropped", file: "chatstreamdecode.go",
			from:     "func chatStreamChunkFromSSE(frame SSEEvent) (ChatStreamResponse, error) {",
			to:       "func chatStreamChunkFromSSE(frame SSEEvent) (ChatStreamResponse, error) { return ChatStreamResponse{}, nil // MUTANT",
			detector: "TestChatStreamMalformedStreamIsUpstreamFailure", detectorID: "chunk_decode",
		},
		{
			name: "a1_done_before_terminal_allowed", file: "chatstreamdecode.go",
			from:     "func errChatDoneBeforeTerminal() error {",
			to:       "func errChatDoneBeforeTerminal() error { return nil // MUTANT",
			detector: "TestChatStreamPrematureDoneImmediateEOF", detectorID: "done_before_terminal",
		},
		{
			name: "a1_terminal_envelope_status", file: "chatstreamterminal.go",
			from:     "func (s *chatResponsesStreamState) terminalEnvelope() ResponsesSSEEvent {",
			to:       "func (s *chatResponsesStreamState) terminalEnvelope() ResponsesSSEEvent { e:=s.baseEnvelope(\"completed\"); return s.builder.Completed(e) // MUTANT",
			detector: "TestChatToResponsesIncomplete", detectorID: "terminal_envelope_status",
		},
		{
			name: "a1_convert_tool_call_dropped", file: "chatstreamtools.go",
			from:     ") ([]ResponsesSSEEvent, error) {\n\tvar events []ResponsesSSEEvent\n\n\t// Legacy function_call",
			to:       ") ([]ResponsesSSEEvent, error) {\n\tvar events []ResponsesSSEEvent\n\tif true { return nil, nil } // MUTANT\n\n\t// Legacy function_call",
			detector: "TestChatToResponsesFunctionCallStream", detectorID: "convert_tool_call",
		},
		{
			name: "a1_delta_dispatch", file: "chatstreamdelta.go",
			from:     "if delta.Content != nil && *delta.Content != \"\" {",
			to:       "if false && delta.Content != nil && *delta.Content != \"\" {",
			detector: "TestChatToResponsesTextStream", detectorID: "convert_delta",
		},
		{
			name: "a1_open_item_part", file: "chatstreamdelta.go",
			from:     "\tif !reuseTrailing {",
			to:       "\tif false && !reuseTrailing {",
			detector: "TestChatToResponsesTextStream", detectorID: "open_item_for_part",
		},
		{
			name: "a1_close_reasoning", file: "chatstreamdelta.go",
			from:     "\tif len(s.items) == 0 {",
			to:       "\tif false && len(s.items) == 0 {",
			detector: "TestChatToResponsesProviderReasoningDropped", detectorID: "close_reasoning_item",
		},
		{
			name: "a1_usage_key_null", file: "chatstreamusage.go",
			from:     "func chatUsageKeyIsNull(chunkData json.RawMessage, key string) bool {",
			to:       "func chatUsageKeyIsNull(chunkData json.RawMessage, key string) bool { return true // MUTANT",
			detector: "TestChatStreamDerivesSingleMissingTotal", detectorID: "usage_key_null",
		},
		{
			name: "a1_derived_total_note", file: "chatstreamusage.go",
			from:     "func (s *chatResponsesStreamState) noteDerivedUsageTotal(chunk ChatStreamResponse) error {",
			to:       "func (s *chatResponsesStreamState) noteDerivedUsageTotal(chunk ChatStreamResponse) error { return nil // MUTANT",
			detector: "TestChatStreamDerivedTotalNotedPreFinish", detectorID: "derived_total_note",
		},
		{
			name: "a1_same_usage", file: "chatstreamusage.go",
			from:     "func sameUsageAccounting(a, b ResponsesUsage) bool {",
			to:       "func sameUsageAccounting(a, b ResponsesUsage) bool { return true // MUTANT",
			detector: "TestChatStreamRepeatedTerminalMergeIsRecorded", detectorID: "same_usage_accounting",
		},
		{
			name: "a1_usage_conversion", file: "chatstreamusage.go",
			from:     "\tprompt := int64(usage.PromptTokens)",
			to:       "\tprompt := int64(0) // MUTANT",
			detector: "TestChatStreamUsageTailProducesRealTotals", detectorID: "usage_conversion",
		},
		{
			name: "a1_item_is_message", file: "streamitems.go",
			from:     "func (o *openResponsesItem) isMessage() bool {",
			to:       "func (o *openResponsesItem) isMessage() bool { return false // MUTANT",
			detector: "TestChatToResponsesTextStream", detectorID: "item_is_message",
		},
		{
			name: "a1_release_terminal", file: "chatstreamterminal.go",
			from:     "func (s *chatResponsesStreamState) releaseTerminal() ([]ResponsesSSEEvent, bool) {",
			to:       "func (s *chatResponsesStreamState) releaseTerminal() ([]ResponsesSSEEvent, bool) { return nil, false // MUTANT",
			detector: "TestChatStreamTerminalRelease", detectorID: "release_terminal",
		},
		{
			name: "a1_final_output_items", file: "chatstreamterminal.go",
			from:     "func (s *chatResponsesStreamState) finalOutputItems() []ResponsesOutputItem {",
			to:       "func (s *chatResponsesStreamState) finalOutputItems() []ResponsesOutputItem { return nil // MUTANT",
			detector: "TestChatToResponsesFunctionCallStream", detectorID: "final_output_items",
		},
		{
			name: "a1_continuity_turns", file: "chatstreamterminal.go",
			from:     "\tif s.streamError != nil || !s.terminalReleased {",
			to:       "\tif false && (s.streamError != nil || !s.terminalReleased) {",
			detector: "TestContinuityStreamRetains", detectorID: "continuity_turns",
		},
		{
			name: "a1_new_state", file: "chatstreamstate.go",
			from:     "\t\tctx:           ctx,",
			to:       "\t\tctx:           nil,",
			detector: "TestChatToResponsesTextStream", detectorID: "new_stream_state",
		},
		{
			name: "a1_is_message", file: "streamitems.go",
			from:     "func (o *openResponsesItem) isMessage() bool {\n\t_, ok := o.item.(*ResponsesOutputMessage)\n\treturn ok",
			to:       "func (o *openResponsesItem) isMessage() bool { return false",
			detector: "TestA1StreamItemHelpers", detectorID: "item_is_message",
		},
		{
			name: "a1_response_item_id", file: "streamitems.go",
			from:     "case *ResponsesOutputMessage:\n\t\treturn value.ID",
			to:       "case *ResponsesOutputMessage:\n\t\treturn \"\"",
			detector: "TestA1StreamItemHelpers", detectorID: "response_item_id",
		},
		{
			name: "a1_item_type_name", file: "streamitems.go",
			from:     "case *ResponsesOutputMessage:\n\t\treturn \"message\"",
			to:       "case *ResponsesOutputMessage:\n\t\treturn \"MUTANT\"",
			detector: "TestA1StreamItemHelpers", detectorID: "item_type_name",
		},
		{
			name: "a1_part_type_name", file: "streamitems.go",
			from:     "case *ResponsesOutputText:\n\t\treturn \"output_text\"",
			to:       "case *ResponsesOutputText:\n\t\treturn \"MUTANT\"",
			detector: "TestA1StreamItemHelpers", detectorID: "part_type_name",
		},
		{
			name: "a1_stream_part_type", file: "streamitems.go",
			from:     "case *ResponsesStreamOutputTextPart:\n\t\treturn \"output_text\"",
			to:       "case *ResponsesStreamOutputTextPart:\n\t\treturn \"MUTANT\"",
			detector: "TestA1StreamItemHelpers", detectorID: "stream_part_type",
		},
		{
			name: "a1_is_reasoning_item", file: "chatstreamstate.go",
			from:     "func (s *chatResponsesStreamState) isReasoningItem(item *openResponsesItem) bool {\n\t_, ok := item.item.(*ResponsesReasoningOutputItem)\n\treturn ok",
			to:       "func (s *chatResponsesStreamState) isReasoningItem(item *openResponsesItem) bool { return false",
			detector: "TestA1ChatStateHelpers", detectorID: "is_reasoning_item",
		},
		{
			name: "a1_logprobs_once", file: "chatstreamstate.go",
			from:     "if s.logprobsLossRecorded {",
			to:       "if false && s.logprobsLossRecorded {",
			detector: "TestA1ChatStateHelpers", detectorID: "logprobs_once",
		},
		{
			name: "a1_usage_components", file: "chatstreamstate.go",
			from:     "func (s *chatResponsesStreamState) loseUnknownUsageComponentsOnce(usage *ChatLLMUsage) error {",
			to:       "func (s *chatResponsesStreamState) loseUnknownUsageComponentsOnce(usage *ChatLLMUsage) error { return nil // MUTANT",
			detector: "TestA1ChatStateHelpers", detectorID: "usage_components",
		},
		{
			name: "a1_charge_identity", file: "chatstreamstate.go",
			from:     "func (s *chatResponsesStreamState) chargeIdentity(n int) error {",
			to:       "func (s *chatResponsesStreamState) chargeIdentity(n int) error { return nil // MUTANT",
			detector: "TestA1ChatStateHelpers", detectorID: "charge_identity",
		},
		{
			name: "a1_finalize_eof", file: "chatstreamterminal.go",
			from:     "func (s *chatResponsesStreamState) FinalizeEOF() ([]ResponsesSSEEvent, error) {",
			to:       "func (s *chatResponsesStreamState) FinalizeEOF() ([]ResponsesSSEEvent, error) { return nil, nil // MUTANT",
			detector: "TestChatStreamTerminalRelease", detectorID: "finalize_eof",
		},
		{
			name: "a2_fsm_terminal", file: "responses_stream_fsm.go",
			from:     "if f.terminal {",
			to:       "if false && f.terminal {",
			detector: "TestResponsesStreamFSMTransitionTable", detectorID: "fsm_terminal_class17",
		},
		{
			name: "a2_fsm_sequence", file: "responses_stream_fsm.go",
			from:     "if sequence <= f.lastSeq {",
			to:       "if false && sequence <= f.lastSeq {",
			detector: "TestResponsesStreamFSMTransitionTable", detectorID: "fsm_sequence_class3",
		},
		{
			name: "a2_fsm_before_start", file: "responses_stream_fsm.go",
			from:     "if !f.started && event.EventType() != \"response.created\" &&",
			to:       "if false && !f.started && event.EventType() != \"response.created\" &&",
			detector: "TestResponsesStreamFSMTransitionTable", detectorID: "fsm_before_start_class1",
		},
		{
			name: "a2_gate_open_items", file: "anthropicresponsesterminal.go",
			from:     "if len(s.partBlocks) > 0 || len(s.pendingToolStart) > 0 || openThinking > 0 {",
			to:       "if false && (len(s.partBlocks) > 0 || len(s.pendingToolStart) > 0 || openThinking > 0) {",
			detector: "TestTerminalRejectsOpenThinkingBlock", detectorID: "terminal_open_bracket_gate",
		},
		{
			name: "a2_gemini_open_item", file: "geministreamclient.go",
			from:     "if itemID := s.fsm.firstOpenItem(); itemID != \"\" {",
			to:       "if itemID := s.fsm.firstOpenItem(); false && itemID != \"\" {",
			detector: "TestGeminiTerminalRejectsOpenItems", detectorID: "gemini_open_item_gate",
		},
		{
			name: "a2_fsm_class2", file: "responses_stream_fsm.go",
			from:     "\tif f.started {\n\t\treturn upstreamWireError(UpstreamResponses, http.StatusOK, errors.New(\n\t\t\t\"duplicate response.created\",",
			to:       "\tif false && f.started {\n\t\treturn upstreamWireError(UpstreamResponses, http.StatusOK, errors.New(\n\t\t\t\"duplicate response.created\",",
			detector: "TestResponsesStreamFSMTransitionTable", detectorID: "fsm_class2",
		},
		{
			name: "a2_fsm_class4", file: "responses_stream_fsm.go",
			from:     "\tif _, exists := f.items[itemID]; exists {\n\t\treturn upstreamWireError(UpstreamResponses, http.StatusOK, fmt.Errorf(\n\t\t\t\"duplicate output item %q\",",
			to:       "\tif _, exists := f.items[itemID]; exists {\n\t\treturn nil // MUTANT\n\t\t_ = upstreamWireError(UpstreamResponses, http.StatusOK, fmt.Errorf(\n\t\t\t\"duplicate output item %q\",",
			detector: "TestResponsesStreamFSMTransitionTable", detectorID: "fsm_class4",
		},
		{
			name: "a2_fsm_class5", file: "responses_stream_fsm.go",
			from:     "\tif prior, exists := f.indexes[event.OutputIndex]; exists {\n\t\treturn upstreamWireError(",
			to:       "\tif prior, exists := f.indexes[event.OutputIndex]; exists {\n\t\treturn nil // MUTANT\n\t\t_ = upstreamWireError(",
			detector: "TestResponsesStreamFSMTransitionTable", detectorID: "fsm_class5",
		},
		{
			name: "a2_fsm_class12", file: "responses_stream_fsm.go",
			from:     "\t\tif part.partPhase == partPhaseAdded {",
			to:       "\t\tif false && part.partPhase == partPhaseAdded {",
			detector: "TestResponsesStreamFSMTransitionTable", detectorID: "fsm_class12",
		},
		{
			name: "a2_fsm_class7", file: "responses_stream_fsm.go",
			from:     "\tif _, exists := item.parts[event.ContentIndex]; exists {\n\t\treturn upstreamWireError(",
			to:       "\tif _, exists := item.parts[event.ContentIndex]; exists {\n\t\treturn nil // MUTANT\n\t\t_ = upstreamWireError(",
			detector: "TestResponsesStreamFSMTransitionTable", detectorID: "fsm_class7",
		},
		{
			name: "a2_fsm_class10", file: "responses_stream_fsm.go",
			from:     "\tif part.partPhase != partPhaseAdded {\n\t\t// 10:",
			to:       "\tif false && part.partPhase != partPhaseAdded {\n\t\t// 10:",
			detector: "TestResponsesStreamFSMTransitionTable", detectorID: "fsm_class10",
		},
		{
			name: "a2_fsm_class11", file: "responses_stream_fsm.go",
			from:     "\tif part.partPhase != partPhaseValueDone {\n\t\t// 11:",
			to:       "\tif false && part.partPhase != partPhaseValueDone {\n\t\t// 11:",
			detector: "TestResponsesStreamFSMTransitionTable", detectorID: "fsm_class11",
		},
		{
			name: "a2_anth_completed", file: "anthropicresponsesterminal.go",
			from:     "func (s *anthropicResponsesStreamState) completed(\n\tenvelope ResponseEnvelope,\n) ([]AnthropicStreamEvent, error) {",
			to:       "func (s *anthropicResponsesStreamState) completed(\n\tenvelope ResponseEnvelope,\n) ([]AnthropicStreamEvent, error) { return nil, nil // MUTANT",
			detector: "TestAnthropicStreamStopReasons", detectorID: "terminal_completed",
		},
		{
			name: "a2_gemini_terminal_status", file: "geministreamclient.go",
			from:     "if status == \"incomplete\" {",
			to:       "if false && status == \"incomplete\" {",
			detector: "TestGeminiStreamClientIncompleteReasonMustBeKnown", detectorID: "gemini_incomplete_status",
		},
		{
			name: "a2_stop_reason", file: "anthropicresponsesterminal.go",
			from:     "func stopReasonToAnthropic(stop CanonicalStopReason) AnthropicStopReason {\n",
			to:       "func stopReasonToAnthropic(stop CanonicalStopReason) AnthropicStopReason { return \"MUTANT\"\n",
			detector: "TestAnthropicStreamStopReasons", detectorID: "stop_reason_mapping",
		},
		{
			name: "a2_usage_mapping", file: "anthropicresponsesterminal.go",
			from:     "func responsesUsageToAnthropicUsage(usage *ResponsesUsage, presence usagePresence) (*AnthropicUsage, usageClamp, error) {\n",
			to:       "func responsesUsageToAnthropicUsage(usage *ResponsesUsage, presence usagePresence) (*AnthropicUsage, usageClamp, error) { return nil, usageClamp{}, nil // MUTANT\n",
			detector: "TestAnthropicUsageStreamNonStreamAgree", detectorID: "anth_usage_mapping",
		},
		{
			name: "a2_lose_phase", file: "geministreamclient.go",
			from:     "func (s *geminiStreamClientState) losePhase(message *ResponsesOutputMessage) error {",
			to:       "func (s *geminiStreamClientState) losePhase(message *ResponsesOutputMessage) error { return nil // MUTANT",
			detector: "TestGeminiStreamResponsesUnrenderedOutputMetadataIsGated", detectorID: "gemini_lose_phase",
		},
		{
			name: "a2_lose_reason", file: "geministreamclient.go",
			from:     "func (s *geminiStreamClientState) loseReasoning(item *ResponsesReasoningOutputItem) error {",
			to:       "func (s *geminiStreamClientState) loseReasoning(item *ResponsesReasoningOutputItem) error { return nil // MUTANT",
			detector: "TestGeminiStreamResponsesUnrenderedOutputMetadataIsGated", detectorID: "gemini_lose_reason",
		},
		{
			name: "a2_class6", file: "responses_stream_fsm.go",
			from:     "\tif item.kind != \"message\" {",
			to:       "\tif false && item.kind != \"message\" {",
			detector: "TestA2FSMHelperClasses", detectorID: "fsm_class6",
		},
		{
			name: "a2_class8", file: "responses_stream_fsm.go",
			from:     "\tif part.kind != wantKind {",
			to:       "\tif false && part.kind != wantKind {",
			detector: "TestA2FSMHelperClasses", detectorID: "fsm_class8",
		},
		{
			name: "a3_gem_upstream_convert", file: "geministreamupstream.go",
			from:     "func (s *geminiResponsesStreamState) Convert(chunk geminigeneratecontent.GenerateContentResponse) ([]ResponsesSSEEvent, error) {",
			to:       "func (s *geminiResponsesStreamState) Convert(chunk geminigeneratecontent.GenerateContentResponse) ([]ResponsesSSEEvent, error) { return nil, nil // MUTANT",
			detector: "TestGeminiUpstreamStreamTextThenFinishThenUsage", detectorID: "gem_upstream_convert",
		},
		{
			name: "a3_gem_client_convert", file: "geministreamclient.go",
			from:     "func (s *geminiStreamClientState) Convert(event ResponsesSSEEvent) ([]geminiResponse, error) {",
			to:       "func (s *geminiStreamClientState) Convert(event ResponsesSSEEvent) ([]geminiResponse, error) { return nil, nil // MUTANT",
			detector: "TestGeminiStreamResponsesToGeminiStateLatchHoldsAtEOF", detectorID: "gem_client_convert",
		},
		{
			name: "a3_gem_eof", file: "geministreamterminal.go",
			from:     "func (s *geminiResponsesStreamState) FinalizeEOF() ([]ResponsesSSEEvent, error) {",
			to:       "func (s *geminiResponsesStreamState) FinalizeEOF() ([]ResponsesSSEEvent, error) { return nil, nil // MUTANT",
			detector: "TestGeminiUpstreamStreamEOFWithoutFinishIsTruncation", detectorID: "gem_eof",
		},
		{
			name: "b1_decode_responses", file: "responsesrequest.go",
			from:     ") (DecodeResult, *ResponsesRequestEcho, error) {",
			to:       ") (DecodeResult, *ResponsesRequestEcho, error) { return DecodeResult{}, nil, nil // MUTANT",
			detector: "TestDecodeResponsesRequestFixture", detectorID: "decode_responses",
		},
		{
			name: "b1_decode_messages", file: "messagesrequestdecode.go",
			from:     ") (DecodeResult, error) {\n\tvar envelope anthropicmessages.Request",
			to:       ") (DecodeResult, error) { return DecodeResult{}, nil // MUTANT\n\tvar envelope anthropicmessages.Request",
			detector: "TestDecodeMessagesRequestFixture", detectorID: "decode_messages",
		},
		{
			name: "b1_decode_gemini", file: "geminirequest.go",
			from:     ") (DecodeResult, GeminiRequestFacts, error) {",
			to:       ") (DecodeResult, GeminiRequestFacts, error) { return DecodeResult{}, GeminiRequestFacts{}, nil // MUTANT",
			detector: "TestDecodeGeminiRequestTurnsAndText", detectorID: "decode_gemini",
		},
		{
			name: "b2_render_chat", file: "chatrequest.go",
			from:     ") ([]byte, ConversionReport, error) {\n\tvar report ConversionReport",
			to:       ") ([]byte, ConversionReport, error) { return nil, ConversionReport{}, nil // MUTANT\n\tvar report ConversionReport",
			detector: "TestRenderChatRequestFromResponses", detectorID: "render_chat",
		},
		{
			name: "b2_render_responses", file: "responsesrequestrender.go",
			from:     ") ([]byte, ConversionReport, error) {\n\tvar report ConversionReport",
			to:       ") ([]byte, ConversionReport, error) { return nil, ConversionReport{}, nil // MUTANT\n\tvar report ConversionReport",
			detector: "TestRenderResponsesRequestFromMessages", detectorID: "render_responses",
		},
		{
			name: "e1_continuity_resolve", file: "continuity.go",
			from:     "func (s *ContinuityStore) Resolve(mappingKey, responseID string) (turns []CanonicalTurn, depth int, ok bool) {",
			to:       "func (s *ContinuityStore) Resolve(mappingKey, responseID string) (turns []CanonicalTurn, depth int, ok bool) { return nil, 0, false // MUTANT",
			detector: "TestContinuityTwoTurnReplay", detectorID: "continuity_resolve",
		},
		{
			name: "e1_sig_put", file: "geminisignatures.go",
			from:     "func (s *GeminiSignatureStore) Put(scope, callID, signature string) {",
			to:       "func (s *GeminiSignatureStore) Put(scope, callID, signature string) { return // MUTANT",
			detector: "TestGeminiSignatureStorePutGet", detectorID: "signature_put",
		},
		{
			name: "e1_sig_get", file: "geminisignatures.go",
			from:     "func (s *GeminiSignatureStore) Get(scope, callID string) (string, bool) {",
			to:       "func (s *GeminiSignatureStore) Get(scope, callID string) (string, bool) { return \"\", false // MUTANT",
			detector: "TestGeminiSignatureStorePutGet", detectorID: "signature_get",
		},
		{
			name: "c1_render_gemini", file: "geminiresponserender.go",
			from:     "func RenderGeminiResponse(\n\tresponse CanonicalResponse,\n\tcontext *ExchangeContext,\n) ([]byte, ConversionReport, error) {",
			to:       "func RenderGeminiResponse(\n\tresponse CanonicalResponse,\n\tcontext *ExchangeContext,\n) ([]byte, ConversionReport, error) { return nil, ConversionReport{}, nil // MUTANT",
			detector: "TestRenderGeminiResponseFinishReasons", detectorID: "render_gemini_response",
		},
		{
			name: "c2_handler_disabled", file: "handler.go",
			from:     "func (h *TranscodeHandler) ServeHTTP(w http.ResponseWriter, r *http.Request) {",
			to:       "func (h *TranscodeHandler) ServeHTTP(w http.ResponseWriter, r *http.Request) { return // MUTANT",
			detector: "TestHandlerResponsesToChatJSON", detectorID: "handler_serve",
		},
		{
			name: "a4_reader", file: "stream_reader.go",
			from:     "func (r *convertingReader) Read(p []byte) (int, error) {",
			to:       "func (r *convertingReader) Read(p []byte) (int, error) { return 0, nil // MUTANT",
			detector: "TestConvertingReaderDrainsTerminal", detectorID: "reader_read",
		},
		{
			name: "a4_writer", file: "stream_writer.go",
			from:     "func (w *sealedSSEWriter) Write(p []byte) (int, error) {",
			to:       "func (w *sealedSSEWriter) Write(p []byte) (int, error) { return 0, nil // MUTANT",
			detector: "TestSealedSSEWriterWritesCompleteEvents", detectorID: "writer_write",
		},
		{
			name: "losses_allows", file: "losses.go",
			from:     "\t_, ok := p.Allowed[feature]",
			to:       "\t_, ok := map[Feature]struct{}{}[feature]",
			detector: "TestLossRegistryPolicyReportBehavior", detectorID: "loss_allows",
		},
		{
			name: "losses_absorb", file: "losses.go",
			from:     "\tfor _, loss := range other.Losses {",
			to:       "\tfor _, loss := range []ConversionLoss{} {",
			detector: "TestLossRegistryPolicyReportBehavior", detectorID: "loss_absorb",
		},
		{
			name: "f_opencode_option", pkg: "./internal/proxy", file: "internal/proxy/options.go",
			from:     "func WithOpencodePreset(preset transcode.OpencodePreset) *OpencodePresetOption {",
			to:       "func WithOpencodePreset(preset transcode.OpencodePreset) *OpencodePresetOption { return &OpencodePresetOption{} // MUTANT",
			detector: "TestProxyPresetPassthroughHeaders", detectorID: "opencode_option",
		},
		{
			name: "f_option_WithTranscodeMapping", pkg: "./internal/proxy", file: "internal/proxy/options.go",
			from:     "func WithTranscodeMapping(mappings ...TranscodeMapping) *TranscodeOption {",
			to:       "func WithTranscodeMapping(mappings ...TranscodeMapping) *TranscodeOption { return &TranscodeOption{} // MUTANT",
			detector: "TestDispatcher_NativeRouteProfileFallsThroughToMapping", detectorID: "option_WithTranscodeMapping",
		},
		{
			name: "f_option_WithOpencodePreset", pkg: "./internal/proxy", file: "internal/proxy/options.go",
			from:     "func WithOpencodePreset(preset transcode.OpencodePreset) *OpencodePresetOption {",
			to:       "func WithOpencodePreset(preset transcode.OpencodePreset) *OpencodePresetOption { return &OpencodePresetOption{} // MUTANT",
			detector: "TestProxyPresetPassthroughHeaders", detectorID: "option_WithOpencodePreset",
		},
		{
			name: "f_option_WithUpstream", pkg: "./internal/proxy", file: "internal/proxy/options.go",
			from:     "func WithUpstream(u *url.URL) *UpstreamOption {",
			to:       "func WithUpstream(u *url.URL) *UpstreamOption { return &UpstreamOption{} // MUTANT",
			detector: "TestProxyPresetPassthroughHeaders", detectorID: "option_WithUpstream",
		},
		{
			name: "f_option_WithMatcher", pkg: "./internal/proxy", file: "internal/proxy/options.go",
			from:     "func WithMatcher(m *route.Matcher) *MatcherOption {",
			to:       "func WithMatcher(m *route.Matcher) *MatcherOption { return &MatcherOption{} // MUTANT",
			detector: "TestProxyPresetPassthroughHeaders", detectorID: "option_WithMatcher",
		},
		{
			name: "f_option_WithLimiter", pkg: "./internal/proxy", file: "internal/proxy/options.go",
			from:     "func WithLimiter(l *queue.Limiter) *LimiterOption {",
			to:       "func WithLimiter(l *queue.Limiter) *LimiterOption { return &LimiterOption{} // MUTANT",
			detector: "TestProxyPresetPassthroughHeaders", detectorID: "option_WithLimiter",
		},
		{
			name: "f_option_WithMetrics", pkg: "./internal/proxy", file: "internal/proxy/options.go",
			from:     "func WithMetrics(m *metrics.Collector) *MetricsOption {",
			to:       "func WithMetrics(m *metrics.Collector) *MetricsOption { return &MetricsOption{} // MUTANT",
			detector: "TestProxyPresetPassthroughHeaders", detectorID: "option_WithMetrics",
		},
		{
			name: "a1_wire_error_classification_changed", file: "chatstreamstate.go",
			from:     "return upstreamWireError(UpstreamChatCompletions, http.StatusOK, err)",
			to:       "return upstreamWireError(UpstreamResponses, http.StatusBadGateway, err)",
			detector: "TestChatStreamWireErrorProtocolClass", detectorID: "wire_error_upstream_classification",
		},
	}
}

// runProductionMutation compiles the package with a one-file overlay and runs
// the named detector. It returns the detector output and whether it FAILED as
// required. An overlay that fails to apply is a harness error, not a catch.
func runProductionMutation(t *testing.T, m productionMutation) (string, bool) {
	t.Helper()
	root, err := filepath.Abs("../..")
	if err != nil {
		t.Fatal(err)
	}
	src := m.file
	if !filepath.IsAbs(src) {
		src = filepath.Join(root, src)
	}
	original, err := os.ReadFile(src)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(original), m.from) {
		t.Fatalf("mutation %s target not found in %s", m.name, m.file)
	}
	dir := t.TempDir()
	mutated := filepath.Join(dir, filepath.Base(m.file))
	if err := os.WriteFile(mutated, []byte(strings.Replace(string(original), m.from, m.to, 1)), 0o600); err != nil {
		t.Fatal(err)
	}
	overlay := struct {
		Replace map[string]string `json:"Replace"`
	}{Replace: map[string]string{src: mutated}}
	overlayPath := filepath.Join(dir, "overlay.json")
	data, _ := json.Marshal(overlay)
	if err := os.WriteFile(overlayPath, data, 0o600); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 120*time.Second)
	defer cancel()
	pkg := m.pkg
	if pkg == "" {
		pkg = "./internal/transcode"
	}
	cmd := exec.CommandContext(ctx, "go", "test", "-overlay", overlayPath, pkg, "-run", "^"+m.detector+"$", "-count=1")
	cmd.Dir = root
	out, err := cmd.CombinedOutput()
	// A mutation that prevents compilation is a harness error, never a
	// detection: only a real behavioral test failure counts.
	if err != nil && (strings.Contains(string(out), "build failed") ||
		strings.Contains(string(out), "undefined:") ||
		strings.Contains(string(out), "not enough arguments") ||
		strings.Contains(string(out), "imported and not used") ||
		strings.Contains(string(out), "declared and not used") ||
		strings.Contains(string(out), "syntax error") ||
		strings.Contains(string(out), "no required module provides package")) {
		t.Fatalf("mutation %s did not compile: %v\n%s", m.name, err, out)
	}
	return string(out), err != nil
}

func TestIntegrationProductionMutationHarness(t *testing.T) {
	if !*integrationFlag {
		return
	}
	for _, m := range a1ProductionMutations() {
		t.Run(m.name, func(t *testing.T) {
			out, caught := runProductionMutation(t, m)
			if !caught {
				t.Fatalf("production mutation %s not caught by %s (%s):\n%s", m.name, m.detector, m.detectorID, out)
			}
			t.Logf("production mutation %s caught by %s (%s)", m.name, m.detector, m.detectorID)
		})
	}
}
