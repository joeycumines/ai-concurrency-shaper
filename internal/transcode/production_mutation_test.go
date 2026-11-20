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
			detector: "__FULL_PACKAGE_SUITE__", detectorID: "opencode_option",
		},
		{
			name: "batch_auth_0", pkg: "./internal/config", file: "internal/config/auth.go",
			from:     "func (c *Config) UnprotectedProviderCount() int {",
			to:       "func (c *Config) UnprotectedProviderCount() int { return 0 // MUTANT",
			detector: "__FULL_PACKAGE_SUITE__", detectorID: "UnprotectedProviderCount",
		},
		{
			name: "batch_auth_1", pkg: "./internal/config", file: "internal/config/auth.go",
			from:     "func (p *Provider) buildAuthPolicy() error {",
			to:       "func (p *Provider) buildAuthPolicy() error { return nil // MUTANT",
			detector: "__FULL_PACKAGE_SUITE__", detectorID: "buildAuthPolicy",
		},
		{
			name: "batch_auth_2", pkg: "./internal/config", file: "internal/config/auth.go",
			from:     "func validEnvVarName(s string) bool {",
			to:       "func validEnvVarName(s string) bool { return false // MUTANT",
			detector: "__FULL_PACKAGE_SUITE__", detectorID: "validEnvVarName",
		},
		{
			name: "batch_auth_3", pkg: "./internal/config", file: "internal/config/auth.go",
			from:     "func (p *Provider) validateAuth() error {",
			to:       "func (p *Provider) validateAuth() error { return nil // MUTANT",
			detector: "__FULL_PACKAGE_SUITE__", detectorID: "validateAuth",
		},
		{
			name: "batch_catalogsuite_4", pkg: "./internal/config", file: "internal/config/catalogsuite.go",
			from:     "func (c *Config) CatalogSuites() []CatalogSuiteConfig {",
			to:       "func (c *Config) CatalogSuites() []CatalogSuiteConfig { return nil // MUTANT",
			detector: "__FULL_PACKAGE_SUITE__", detectorID: "CatalogSuites",
		},
		{
			name: "batch_catalogsuite_5", pkg: "./internal/config", file: "internal/config/catalogsuite.go",
			from:     "func (c *Config) resolveCatalogSuites() error {",
			to:       "func (c *Config) resolveCatalogSuites() error { return nil // MUTANT",
			detector: "__FULL_PACKAGE_SUITE__", detectorID: "resolveCatalogSuites",
		},
		{
			name: "batch_catalogsuite_6", pkg: "./internal/config", file: "internal/config/catalogsuite.go",
			from:     "func validCatalogSuiteName(name string) bool {",
			to:       "func validCatalogSuiteName(name string) bool { return false // MUTANT",
			detector: "__FULL_PACKAGE_SUITE__", detectorID: "validCatalogSuiteName",
		},
		{
			name: "batch_config_7", pkg: "./internal/config", file: "internal/config/config.go",
			from:     "func (p *Provider) EffectiveName() string {",
			to:       "func (p *Provider) EffectiveName() string { return \"\" // MUTANT",
			detector: "__FULL_PACKAGE_SUITE__", detectorID: "EffectiveName",
		},
		{
			name: "batch_config_8", pkg: "./internal/config", file: "internal/config/config.go",
			from:     "func (p *Provider) NativeRoutes() []proxy.NativeRoute {",
			to:       "func (p *Provider) NativeRoutes() []proxy.NativeRoute { return nil // MUTANT",
			detector: "__FULL_PACKAGE_SUITE__", detectorID: "NativeRoutes",
		},
		{
			name: "batch_config_9", pkg: "./internal/config", file: "internal/config/config.go",
			from:     "func (p *Provider) Patterns() []route.Pattern {",
			to:       "func (p *Provider) Patterns() []route.Pattern { return nil // MUTANT",
			detector: "__FULL_PACKAGE_SUITE__", detectorID: "Patterns",
		},
		{
			name: "batch_config_10", pkg: "./internal/config", file: "internal/config/config.go",
			from:     "func (c *Config) ResolveAndValidate() error {",
			to:       "func (c *Config) ResolveAndValidate() error { return nil // MUTANT",
			detector: "__FULL_PACKAGE_SUITE__", detectorID: "ResolveAndValidate",
		},
		{
			name: "batch_config_11", pkg: "./internal/config", file: "internal/config/config.go",
			from:     "func (p *Provider) RouteLimiters() map[string]*queue.Limiter {",
			to:       "func (p *Provider) RouteLimiters() map[string]*queue.Limiter { return nil // MUTANT",
			detector: "__FULL_PACKAGE_SUITE__", detectorID: "RouteLimiters",
		},
		{
			name: "batch_config_12", pkg: "./internal/config", file: "internal/config/config.go",
			from:     "func (s Scope) String() string {",
			to:       "func (s Scope) String() string { return \"\" // MUTANT",
			detector: "__FULL_PACKAGE_SUITE__", detectorID: "String",
		},
		{
			name: "batch_config_13", pkg: "./internal/config", file: "internal/config/config.go",
			from:     "func (p *Provider) TranscodeMappings() []proxy.TranscodeMapping {",
			to:       "func (p *Provider) TranscodeMappings() []proxy.TranscodeMapping { return nil // MUTANT",
			detector: "__FULL_PACKAGE_SUITE__", detectorID: "TranscodeMappings",
		},
		{
			name: "batch_config_14", pkg: "./internal/config", file: "internal/config/config.go",
			from:     "func effectiveName(p *Provider) string {",
			to:       "func effectiveName(p *Provider) string { return \"\" // MUTANT",
			detector: "__FULL_PACKAGE_SUITE__", detectorID: "effectiveName",
		},
		{
			name: "batch_config_15", pkg: "./internal/config", file: "internal/config/config.go",
			from:     "func (p *Provider) resolve(index int, multi bool, modelTable []modelTableEntry) error {",
			to:       "func (p *Provider) resolve(index int, multi bool, modelTable []modelTableEntry) error { return nil // MUTANT",
			detector: "__FULL_PACKAGE_SUITE__", detectorID: "resolve",
		},
		{
			name: "batch_config_16", pkg: "./internal/config", file: "internal/config/config.go",
			from:     "func (c *Config) resolveAndValidate() error {",
			to:       "func (c *Config) resolveAndValidate() error { return nil // MUTANT",
			detector: "__FULL_PACKAGE_SUITE__", detectorID: "resolveAndValidate",
		},
		{
			name: "batch_config_17", pkg: "./internal/config", file: "internal/config/config.go",
			from:     "func (s *Server) resolveRC() error {",
			to:       "func (s *Server) resolveRC() error { return nil // MUTANT",
			detector: "__FULL_PACKAGE_SUITE__", detectorID: "resolveRC",
		},
		{
			name: "batch_config_18", pkg: "./internal/config", file: "internal/config/config.go",
			from:     "func validateMulti(providers []*Provider) error {",
			to:       "func validateMulti(providers []*Provider) error { return nil // MUTANT",
			detector: "__FULL_PACKAGE_SUITE__", detectorID: "validateMulti",
		},
		{
			name: "batch_flags_19", pkg: "./internal/config", file: "internal/config/flags.go",
			from:     "func (s *stringList) Set(v string) error {",
			to:       "func (s *stringList) Set(v string) error { return nil // MUTANT",
			detector: "__FULL_PACKAGE_SUITE__", detectorID: "Set",
		},
		{
			name: "batch_flags_20", pkg: "./internal/config", file: "internal/config/flags.go",
			from:     "func (s *stringList) String() string {",
			to:       "func (s *stringList) String() string { return \"\" // MUTANT",
			detector: "__FULL_PACKAGE_SUITE__", detectorID: "String",
		},
		{
			name: "batch_flags_21", pkg: "./internal/config", file: "internal/config/flags.go",
			from:     "func flagMetadata() map[string]flagMeta {",
			to:       "func flagMetadata() map[string]flagMeta { return nil // MUTANT",
			detector: "__FULL_PACKAGE_SUITE__", detectorID: "flagMetadata",
		},
		{
			name: "batch_flags_22", pkg: "./internal/config", file: "internal/config/flags.go",
			from:     "func newFlagSet(name string) *flag.FlagSet {",
			to:       "func newFlagSet(name string) *flag.FlagSet { return nil // MUTANT",
			detector: "__FULL_PACKAGE_SUITE__", detectorID: "newFlagSet",
		},
		{
			name: "batch_modeltable_23", pkg: "./internal/config", file: "internal/config/modeltable.go",
			from:     "func (c *Config) ModelTable() []transcode.CatalogModel {",
			to:       "func (c *Config) ModelTable() []transcode.CatalogModel { return nil // MUTANT",
			detector: "__FULL_PACKAGE_SUITE__", detectorID: "ModelTable",
		},
		{
			name: "batch_modeltable_24", pkg: "./internal/config", file: "internal/config/modeltable.go",
			from:     "func (c *Config) ModelTableSummary() string {",
			to:       "func (c *Config) ModelTableSummary() string { return \"\" // MUTANT",
			detector: "__FULL_PACKAGE_SUITE__", detectorID: "ModelTableSummary",
		},
		{
			name: "batch_modeltable_25", pkg: "./internal/config", file: "internal/config/modeltable.go",
			from:     "func (e modelTableEntry) factSuffix() string {",
			to:       "func (e modelTableEntry) factSuffix() string { return \"\" // MUTANT",
			detector: "__FULL_PACKAGE_SUITE__", detectorID: "factSuffix",
		},
		{
			name: "batch_modeltable_26", pkg: "./internal/config", file: "internal/config/modeltable.go",
			from:     "func hasNativeRoutes(p *Provider) bool {",
			to:       "func hasNativeRoutes(p *Provider) bool { return false // MUTANT",
			detector: "__FULL_PACKAGE_SUITE__", detectorID: "hasNativeRoutes",
		},
		{
			name: "batch_modeltable_27", pkg: "./internal/config", file: "internal/config/modeltable.go",
			from:     "func hasTranscodeRoutes(p *Provider) bool {",
			to:       "func hasTranscodeRoutes(p *Provider) bool { return false // MUTANT",
			detector: "__FULL_PACKAGE_SUITE__", detectorID: "hasTranscodeRoutes",
		},
		{
			name: "batch_modeltable_28", pkg: "./internal/config", file: "internal/config/modeltable.go",
			from:     "func (c *Config) resolveModelTable() error {",
			to:       "func (c *Config) resolveModelTable() error { return nil // MUTANT",
			detector: "__FULL_PACKAGE_SUITE__", detectorID: "resolveModelTable",
		},
		{
			name: "batch_modeltable_29", pkg: "./internal/config", file: "internal/config/modeltable.go",
			from:     "func validModelTableDecimalSyntax(value string) bool {",
			to:       "func validModelTableDecimalSyntax(value string) bool { return false // MUTANT",
			detector: "__FULL_PACKAGE_SUITE__", detectorID: "validModelTableDecimalSyntax",
		},
		{
			name: "batch3_modeltable_0", pkg: "./internal/config", file: "internal/config/modeltable.go",
			from:     "func validModelTableIdent(s string, max int) bool {",
			to:       "func validModelTableIdent(s string, max int) bool { return false // MUTANT",
			detector: "__FULL_PACKAGE_SUITE__", detectorID: "validModelTableIdent",
		},
		{
			name: "batch3_modeltable_1", pkg: "./internal/config", file: "internal/config/modeltable.go",
			from:     "func validModelTableSurrogate(s string) bool {",
			to:       "func validModelTableSurrogate(s string) bool { return false // MUTANT",
			detector: "__FULL_PACKAGE_SUITE__", detectorID: "validModelTableSurrogate",
		},
		{
			name: "batch3_modeltable_2", pkg: "./internal/config", file: "internal/config/modeltable.go",
			from:     "func validModelTableWire(s string) bool {",
			to:       "func validModelTableWire(s string) bool { return false // MUTANT",
			detector: "__FULL_PACKAGE_SUITE__", detectorID: "validModelTableWire",
		},
		{
			name: "batch3_mountidentity_3", pkg: "./internal/config", file: "internal/config/mountidentity.go",
			from:     "func deriveName(host string) string {",
			to:       "func deriveName(host string) string { return \"\" // MUTANT",
			detector: "__FULL_PACKAGE_SUITE__", detectorID: "deriveName",
		},
		{
			name: "batch3_mountidentity_4", pkg: "./internal/config", file: "internal/config/mountidentity.go",
			from:     "func nameLabel(p *Provider) string {",
			to:       "func nameLabel(p *Provider) string { return \"\" // MUTANT",
			detector: "__FULL_PACKAGE_SUITE__", detectorID: "nameLabel",
		},
		{
			name: "batch3_mountidentity_5", pkg: "./internal/config", file: "internal/config/mountidentity.go",
			from:     "func normalizePrefix(p *Provider) error {",
			to:       "func normalizePrefix(p *Provider) error { return nil // MUTANT",
			detector: "__FULL_PACKAGE_SUITE__", detectorID: "normalizePrefix",
		},
		{
			name: "batch3_mountidentity_6", pkg: "./internal/config", file: "internal/config/mountidentity.go",
			from:     "func prefixSegments(prefix string) []string {",
			to:       "func prefixSegments(prefix string) []string { return nil // MUTANT",
			detector: "__FULL_PACKAGE_SUITE__", detectorID: "prefixSegments",
		},
		{
			name: "batch3_mountidentity_7", pkg: "./internal/config", file: "internal/config/mountidentity.go",
			from:     "func segmentsOverlap(a, b string) bool {",
			to:       "func segmentsOverlap(a, b string) bool { return false // MUTANT",
			detector: "__FULL_PACKAGE_SUITE__", detectorID: "segmentsOverlap",
		},
		{
			name: "batch3_parser_8", pkg: "./internal/config", file: "internal/config/parser.go",
			from:     "func flagTokenName(tok string) string {",
			to:       "func flagTokenName(tok string) string { return \"\" // MUTANT",
			detector: "__FULL_PACKAGE_SUITE__", detectorID: "flagTokenName",
		},
		{
			name: "batch3_parser_9", pkg: "./internal/config", file: "internal/config/parser.go",
			from:     "func isTrueBool(s string) bool {",
			to:       "func isTrueBool(s string) bool { return false // MUTANT",
			detector: "__FULL_PACKAGE_SUITE__", detectorID: "isTrueBool",
		},
		{
			name: "batch3_parser_10", pkg: "./internal/config", file: "internal/config/parser.go",
			from:     "func providerMarkName(tok string) string {",
			to:       "func providerMarkName(tok string) string { return \"\" // MUTANT",
			detector: "__FULL_PACKAGE_SUITE__", detectorID: "providerMarkName",
		},
		{
			name: "batch3_parser_11", pkg: "./internal/config", file: "internal/config/parser.go",
			from:     "func serverHelpRequested(sections []section) bool {",
			to:       "func serverHelpRequested(sections []section) bool { return false // MUTANT",
			detector: "__FULL_PACKAGE_SUITE__", detectorID: "serverHelpRequested",
		},
		{
			name: "batch3_providervalidation_12", pkg: "./internal/config", file: "internal/config/providervalidation.go",
			from:     "func (p *Provider) validateBasic(index int, multi bool) error {",
			to:       "func (p *Provider) validateBasic(index int, multi bool) error { return nil // MUTANT",
			detector: "__FULL_PACKAGE_SUITE__", detectorID: "validateBasic",
		},
		{
			name: "batch3_rcdial_13", pkg: "./internal/config", file: "internal/config/rcdial.go",
			from:     "func (p *Provider) explicitProviderFlag(name string) bool {",
			to:       "func (p *Provider) explicitProviderFlag(name string) bool { return false // MUTANT",
			detector: "__FULL_PACKAGE_SUITE__", detectorID: "explicitProviderFlag",
		},
		{
			name: "batch3_rcdial_14", pkg: "./internal/config", file: "internal/config/rcdial.go",
			from:     "func isIPv6Literal(host string) bool {",
			to:       "func isIPv6Literal(host string) bool { return false // MUTANT",
			detector: "__FULL_PACKAGE_SUITE__", detectorID: "isIPv6Literal",
		},
		{
			name: "batch3_rcdial_15", pkg: "./internal/config", file: "internal/config/rcdial.go",
			from:     "func normalizeMaterial(v string) string {",
			to:       "func normalizeMaterial(v string) string { return \"\" // MUTANT",
			detector: "__FULL_PACKAGE_SUITE__", detectorID: "normalizeMaterial",
		},
		{
			name: "batch3_rcdial_16", pkg: "./internal/config", file: "internal/config/rcdial.go",
			from:     "func (p *Provider) rcFlagSet() bool {",
			to:       "func (p *Provider) rcFlagSet() bool { return false // MUTANT",
			detector: "__FULL_PACKAGE_SUITE__", detectorID: "rcFlagSet",
		},
		{
			name: "batch3_rcdial_17", pkg: "./internal/config", file: "internal/config/rcdial.go",
			from:     "func (p *Provider) resolveRC() error {",
			to:       "func (p *Provider) resolveRC() error { return nil // MUTANT",
			detector: "__FULL_PACKAGE_SUITE__", detectorID: "resolveRC",
		},
		{
			name: "batch3_rcdial_18", pkg: "./internal/config", file: "internal/config/rcdial.go",
			from:     "func (p *Provider) resolveSesameEndpoint() error {",
			to:       "func (p *Provider) resolveSesameEndpoint() error { return nil // MUTANT",
			detector: "__FULL_PACKAGE_SUITE__", detectorID: "resolveSesameEndpoint",
		},
		{
			name: "batch3_rcdial_19", pkg: "./internal/config", file: "internal/config/rcdial.go",
			from:     "func validateSesameHostPort(hostport string) error {",
			to:       "func validateSesameHostPort(hostport string) error { return nil // MUTANT",
			detector: "__FULL_PACKAGE_SUITE__", detectorID: "validateSesameHostPort",
		},
		{
			name: "batch3_routelimits_20", pkg: "./internal/config", file: "internal/config/routelimits.go",
			from:     "func routeLimiters(limitSpecs []string, releaseCooldown time.Duration) map[string]*queue.Limiter {",
			to:       "func routeLimiters(limitSpecs []string, releaseCooldown time.Duration) map[string]*queue.Limiter { return nil // MUTANT",
			detector: "__FULL_PACKAGE_SUITE__", detectorID: "routeLimiters",
		},
		{
			name: "batch3_transcode_21", pkg: "./internal/config", file: "internal/config/transcode.go",
			from:     "func (p *Provider) resolveTranscode(modelTable []modelTableEntry) error {",
			to:       "func (p *Provider) resolveTranscode(modelTable []modelTableEntry) error { return nil // MUTANT",
			detector: "__FULL_PACKAGE_SUITE__", detectorID: "resolveTranscode",
		},
		{
			name: "batch3_transcode_22", pkg: "./internal/config", file: "internal/config/transcode.go",
			from:     "func sortedNativeProtocols[V any](m map[transcode.NativeProtocol]V) []transcode.NativeProtocol {",
			to:       "func sortedNativeProtocols[V any](m map[transcode.NativeProtocol]V) []transcode.NativeProtocol { return nil // MUTANT",
			detector: "__FULL_PACKAGE_SUITE__", detectorID: "sortedNativeProtocols",
		},
		{
			name: "batch3_transcode_23", pkg: "./internal/config", file: "internal/config/transcode.go",
			from:     "func validateMBFlag(name string, value int64, shift uint) error {",
			to:       "func validateMBFlag(name string, value int64, shift uint) error { return nil // MUTANT",
			detector: "__FULL_PACKAGE_SUITE__", detectorID: "validateMBFlag",
		},
		{
			name: "batch3_transcodecli_24", pkg: "./internal/config", file: "internal/config/transcodecli.go",
			from:     "func validClientQueryName(name string) error {",
			to:       "func validClientQueryName(name string) error { return nil // MUTANT",
			detector: "__FULL_PACKAGE_SUITE__", detectorID: "validClientQueryName",
		},
		{
			name: "batch3_catalog_25", pkg: "./internal/proxy", file: "internal/proxy/catalog.go",
			from:     "func WithModelCatalog(config transcode.CatalogConfig) *ModelCatalogOption {",
			to:       "func WithModelCatalog(config transcode.CatalogConfig) *ModelCatalogOption { return nil // MUTANT",
			detector: "__FULL_PACKAGE_SUITE__", detectorID: "WithModelCatalog",
		},
		{
			name: "batch3_catalog_26", pkg: "./internal/proxy", file: "internal/proxy/catalog.go",
			from:     "func (o *ModelCatalogOption) applyProxyOption(cfg *proxyConfig) error {",
			to:       "func (o *ModelCatalogOption) applyProxyOption(cfg *proxyConfig) error { return nil // MUTANT",
			detector: "__FULL_PACKAGE_SUITE__", detectorID: "applyProxyOption",
		},
		{
			name: "batch3_catalog_27", pkg: "./internal/proxy", file: "internal/proxy/catalog.go",
			from:     "func (p *Proxy) catalogServes(r *http.Request) bool {",
			to:       "func (p *Proxy) catalogServes(r *http.Request) bool { return false // MUTANT",
			detector: "__FULL_PACKAGE_SUITE__", detectorID: "catalogServes",
		},
		{
			name: "batch3_classify_28", pkg: "./internal/proxy", file: "internal/proxy/classify.go",
			from:     "func (p *Proxy) handleAbortHandler(w http.ResponseWriter, r *http.Request, attempt *retry.BreakerAttempt, startedAt time.Time, epoch uint64) bool {",
			to:       "func (p *Proxy) handleAbortHandler(w http.ResponseWriter, r *http.Request, attempt *retry.BreakerAttempt, startedAt time.Time, epoch uint64) bool { return false // MUTANT",
			detector: "__FULL_PACKAGE_SUITE__", detectorID: "handleAbortHandler",
		},
		{
			name: "batch3_classify_29", pkg: "./internal/proxy", file: "internal/proxy/classify.go",
			from:     "func (p *Proxy) handleSuppressedAbort(w http.ResponseWriter, r *http.Request, reachedUpstream bool, attempt *retry.BreakerAttempt, startedAt time.Time, epoch uint64) bool {",
			to:       "func (p *Proxy) handleSuppressedAbort(w http.ResponseWriter, r *http.Request, reachedUpstream bool, attempt *retry.BreakerAttempt, startedAt time.Time, epoch uint64) bool { return false // MUTANT",
			detector: "__FULL_PACKAGE_SUITE__", detectorID: "handleSuppressedAbort",
		},
		{
			name: "batch3_classify_30", pkg: "./internal/proxy", file: "internal/proxy/classify.go",
			from:     "func isUpstreamFailureStatus(rec *statusRecorder, now time.Time, ctxErr error) bool {",
			to:       "func isUpstreamFailureStatus(rec *statusRecorder, now time.Time, ctxErr error) bool { return false // MUTANT",
			detector: "__FULL_PACKAGE_SUITE__", detectorID: "isUpstreamFailureStatus",
		},
		{
			name: "batch3_classify_31", pkg: "./internal/proxy", file: "internal/proxy/classify.go",
			from:     "func retryAttemptFailureForSlot(attempt *retry.BreakerAttempt, historicalFailureCanDriveSlot bool) bool {",
			to:       "func retryAttemptFailureForSlot(attempt *retry.BreakerAttempt, historicalFailureCanDriveSlot bool) bool { return false // MUTANT",
			detector: "__FULL_PACKAGE_SUITE__", detectorID: "retryAttemptFailureForSlot",
		},
		{
			name: "batch3_classify_32", pkg: "./internal/proxy", file: "internal/proxy/classify.go",
			from:     "func retryHistoricalFailureCanDriveSlot(rec *statusRecorder, finalUnclean bool) bool {",
			to:       "func retryHistoricalFailureCanDriveSlot(rec *statusRecorder, finalUnclean bool) bool { return false // MUTANT",
			detector: "__FULL_PACKAGE_SUITE__", detectorID: "retryHistoricalFailureCanDriveSlot",
		},
		{
			name: "batch4_accept_0", file: "internal/transcode/accept.go",
			from:     "func AcceptIsEventStream(accept string) bool {",
			to:       "func AcceptIsEventStream(accept string) bool { return false // MUTANT",
			detector: "__FULL_PACKAGE_SUITE__", detectorID: "AcceptIsEventStream",
		},
		{
			name: "batch4_accept_1", file: "internal/transcode/accept.go",
			from:     "func IsUpgradeRequest(r *http.Request) bool {",
			to:       "func IsUpgradeRequest(r *http.Request) bool { return false // MUTANT",
			detector: "__FULL_PACKAGE_SUITE__", detectorID: "IsUpgradeRequest",
		},
		{
			name: "batch4_accept_2", file: "internal/transcode/accept.go",
			from:     "func isEventStreamMediaType(mediaType string) bool {",
			to:       "func isEventStreamMediaType(mediaType string) bool { return false // MUTANT",
			detector: "__FULL_PACKAGE_SUITE__", detectorID: "isEventStreamMediaType",
		},
		{
			name: "batch4_accept_3", file: "internal/transcode/accept.go",
			from:     "func isUpgradeRequest(r *http.Request) bool {",
			to:       "func isUpgradeRequest(r *http.Request) bool { return false // MUTANT",
			detector: "__FULL_PACKAGE_SUITE__", detectorID: "isUpgradeRequest",
		},
		{
			name: "batch4_accept_4", file: "internal/transcode/accept.go",
			from:     "func parseAcceptRanges(accept string) []acceptRange {",
			to:       "func parseAcceptRanges(accept string) []acceptRange { return nil // MUTANT",
			detector: "__FULL_PACKAGE_SUITE__", detectorID: "parseAcceptRanges",
		},
		{
			name: "batch4_accept_5", file: "internal/transcode/accept.go",
			from:     "func splitAcceptRanges(accept string) []string {",
			to:       "func splitAcceptRanges(accept string) []string { return nil // MUTANT",
			detector: "__FULL_PACKAGE_SUITE__", detectorID: "splitAcceptRanges",
		},
		{
			name: "batch4_anthropicresponsesitems_6", file: "internal/transcode/anthropicresponsesitems.go",
			from:     "func (s *anthropicResponsesStreamState) accumulatedRefusal(key responsePartKey) string {",
			to:       "func (s *anthropicResponsesStreamState) accumulatedRefusal(key responsePartKey) string { return \"\" // MUTANT",
			detector: "__FULL_PACKAGE_SUITE__", detectorID: "accumulatedRefusal",
		},
		{
			name: "batch4_anthropicresponsesitems_7", file: "internal/transcode/anthropicresponsesitems.go",
			from:     "func (s *anthropicResponsesStreamState) accumulatedText(key responsePartKey) string {",
			to:       "func (s *anthropicResponsesStreamState) accumulatedText(key responsePartKey) string { return \"\" // MUTANT",
			detector: "__FULL_PACKAGE_SUITE__", detectorID: "accumulatedText",
		},
		{
			name: "batch4_anthropicresponsesitems_8", file: "internal/transcode/anthropicresponsesitems.go",
			from:     "func (s *anthropicResponsesStreamState) accumulatedThinking(key responsePartKey) string {",
			to:       "func (s *anthropicResponsesStreamState) accumulatedThinking(key responsePartKey) string { return \"\" // MUTANT",
			detector: "__FULL_PACKAGE_SUITE__", detectorID: "accumulatedThinking",
		},
		{
			name: "batch4_anthropicresponsesitems_9", file: "internal/transcode/anthropicresponsesitems.go",
			from:     "func (s *anthropicResponsesStreamState) anyContentBlockOpen() bool {",
			to:       "func (s *anthropicResponsesStreamState) anyContentBlockOpen() bool { return false // MUTANT",
			detector: "__FULL_PACKAGE_SUITE__", detectorID: "anyContentBlockOpen",
		},
		{
			name: "batch4_anthropicresponsesitems_10", file: "internal/transcode/anthropicresponsesitems.go",
			from:     "func (s *anthropicResponsesStreamState) checkAccumulated(builder *strings.Builder, added int, what string) error {",
			to:       "func (s *anthropicResponsesStreamState) checkAccumulated(builder *strings.Builder, added int, what string) error { return nil // MUTANT",
			detector: "__FULL_PACKAGE_SUITE__", detectorID: "checkAccumulated",
		},
		{
			name: "batch4_anthropicresponsesitems_11", file: "internal/transcode/anthropicresponsesitems.go",
			from:     "func (s *anthropicResponsesStreamState) deferToolBlock(pending *pendingToolBlock) error {",
			to:       "func (s *anthropicResponsesStreamState) deferToolBlock(pending *pendingToolBlock) error { return nil // MUTANT",
			detector: "__FULL_PACKAGE_SUITE__", detectorID: "deferToolBlock",
		},
		{
			name: "batch4_anthropicresponsesitems_12", file: "internal/transcode/anthropicresponsesitems.go",
			from:     "func jsonObjectsEqual(a, b map[string]json.RawMessage) bool {",
			to:       "func jsonObjectsEqual(a, b map[string]json.RawMessage) bool { return false // MUTANT",
			detector: "__FULL_PACKAGE_SUITE__", detectorID: "jsonObjectsEqual",
		},
		{
			name: "batch4_anthropicresponsesitems_13", file: "internal/transcode/anthropicresponsesitems.go",
			from:     "func validateFinalToolInput(arguments string) error {",
			to:       "func validateFinalToolInput(arguments string) error { return nil // MUTANT",
			detector: "__FULL_PACKAGE_SUITE__", detectorID: "validateFinalToolInput",
		},
		{
			name: "batch4_anthropicresponsesparts_14", file: "internal/transcode/anthropicresponsesparts.go",
			from:     "func (s *anthropicResponsesStreamState) gateEnvelopePhases(\n\tenvelope ResponseEnvelope,\n) error {",
			to:       "func (s *anthropicResponsesStreamState) gateEnvelopePhases(\n\tenvelope ResponseEnvelope,\n) error { return nil // MUTANT",
			detector: "__FULL_PACKAGE_SUITE__", detectorID: "gateEnvelopePhases",
		},
		{
			name: "batch4_anthropicresponsesparts_15", file: "internal/transcode/anthropicresponsesparts.go",
			from:     "func (s *anthropicResponsesStreamState) loseControlsOnce(\n\tenvelope ResponseEnvelope,\n) error {",
			to:       "func (s *anthropicResponsesStreamState) loseControlsOnce(\n\tenvelope ResponseEnvelope,\n) error { return nil // MUTANT",
			detector: "__FULL_PACKAGE_SUITE__", detectorID: "loseControlsOnce",
		},
		{
			name: "batch4_anthropicresponsesparts_16", file: "internal/transcode/anthropicresponsesparts.go",
			from:     "func (s *anthropicResponsesStreamState) losePhaseOnce(\n\tmessage *ResponsesOutputMessage,\n) error {",
			to:       "func (s *anthropicResponsesStreamState) losePhaseOnce(\n\tmessage *ResponsesOutputMessage,\n) error { return nil // MUTANT",
			detector: "__FULL_PACKAGE_SUITE__", detectorID: "losePhaseOnce",
		},
		{
			name: "batch4_anthropicresponsesparts_17", file: "internal/transcode/anthropicresponsesparts.go",
			from:     "func (s *anthropicResponsesStreamState) loseReasoningOnce() error {",
			to:       "func (s *anthropicResponsesStreamState) loseReasoningOnce() error { return nil // MUTANT",
			detector: "__FULL_PACKAGE_SUITE__", detectorID: "loseReasoningOnce",
		},
		{
			name: "batch4_anthropicresponsesstate_18", file: "internal/transcode/anthropicresponsesstate.go",
			from:     "func (s *anthropicResponsesStreamState) chargeIdentity(n int) error {",
			to:       "func (s *anthropicResponsesStreamState) chargeIdentity(n int) error { return nil // MUTANT",
			detector: "__FULL_PACKAGE_SUITE__", detectorID: "chargeIdentity",
		},
		{
			name: "batch4_anthropicresponsesstate_19", file: "internal/transcode/anthropicresponsesstate.go",
			from:     "func (s *anthropicResponsesStreamState) checkEnvelopeIdentity(\n\tenvelope ResponseEnvelope,\n) error {",
			to:       "func (s *anthropicResponsesStreamState) checkEnvelopeIdentity(\n\tenvelope ResponseEnvelope,\n) error { return nil // MUTANT",
			detector: "__FULL_PACKAGE_SUITE__", detectorID: "checkEnvelopeIdentity",
		},
		{
			name: "batch4_anthropicresponsesstate_20", file: "internal/transcode/anthropicresponsesstate.go",
			from:     "func (s *anthropicResponsesStreamState) loseUnknownUsageComponentsOnce(usage *ResponsesUsage) error {",
			to:       "func (s *anthropicResponsesStreamState) loseUnknownUsageComponentsOnce(usage *ResponsesUsage) error { return nil // MUTANT",
			detector: "__FULL_PACKAGE_SUITE__", detectorID: "loseUnknownUsageComponentsOnce",
		},
		{
			name: "batch4_anthropicresponsesstate_21", file: "internal/transcode/anthropicresponsesstate.go",
			from:     "func newAnthropicResponsesStreamState(\n\tctx *ExchangeContext,\n\tpolicy LossPolicy,\n\tcapabilities ChatCapabilities,\n\tresponseID string,\n\tmodel string,\n\tcreatedAt float64,\n) *anthropicResponsesStreamState {",
			to:       "func newAnthropicResponsesStreamState(\n\tctx *ExchangeContext,\n\tpolicy LossPolicy,\n\tcapabilities ChatCapabilities,\n\tresponseID string,\n\tmodel string,\n\tcreatedAt float64,\n) *anthropicResponsesStreamState { return nil // MUTANT",
			detector: "__FULL_PACKAGE_SUITE__", detectorID: "newAnthropicResponsesStreamState",
		},
		{
			name: "batch4_anthropicresponsesstate_22", file: "internal/transcode/anthropicresponsesstate.go",
			from:     "func (s *anthropicResponsesStreamState) wireError(err error) error {",
			to:       "func (s *anthropicResponsesStreamState) wireError(err error) error { return nil // MUTANT",
			detector: "__FULL_PACKAGE_SUITE__", detectorID: "wireError",
		},
		{
			name: "batch4_anthropicresponsesterminal_23", file: "internal/transcode/anthropicresponsesterminal.go",
			from:     "func (s *anthropicResponsesStreamState) finalizeMessage(\n\tstop CanonicalStopReason,\n\tusage *ResponsesUsage,\n) error {",
			to:       "func (s *anthropicResponsesStreamState) finalizeMessage(\n\tstop CanonicalStopReason,\n\tusage *ResponsesUsage,\n) error { return nil // MUTANT",
			detector: "__FULL_PACKAGE_SUITE__", detectorID: "finalizeMessage",
		},
		{
			name: "batch4_anthropicresponsesterminal_24", file: "internal/transcode/anthropicresponsesterminal.go",
			from:     "func (s *anthropicResponsesStreamState) reconcileTerminalOutput(\n\tenvelope ResponseEnvelope,\n) error {",
			to:       "func (s *anthropicResponsesStreamState) reconcileTerminalOutput(\n\tenvelope ResponseEnvelope,\n) error { return nil // MUTANT",
			detector: "__FULL_PACKAGE_SUITE__", detectorID: "reconcileTerminalOutput",
		},
		{
			name: "batch4_auth_25", file: "internal/transcode/auth.go",
			from:     "func ApplyTargetAuthentication(\n\tctx context.Context,\n\treq *http.Request,\n\ttarget UpstreamProtocol,\n\tpolicy AuthPolicy,\n\tinbound Credential,\n) error {",
			to:       "func ApplyTargetAuthentication(\n\tctx context.Context,\n\treq *http.Request,\n\ttarget UpstreamProtocol,\n\tpolicy AuthPolicy,\n\tinbound Credential,\n) error { return nil // MUTANT",
			detector: "__FULL_PACKAGE_SUITE__", detectorID: "ApplyTargetAuthentication",
		},
		{
			name: "batch4_auth_26", file: "internal/transcode/auth.go",
			from:     "func (p AuthPolicy) Validate(target UpstreamProtocol) error {",
			to:       "func (p AuthPolicy) Validate(target UpstreamProtocol) error { return nil // MUTANT",
			detector: "__FULL_PACKAGE_SUITE__", detectorID: "Validate",
		},
		{
			name: "batch4_catalog_27", file: "internal/transcode/catalog.go",
			from:     "func ValidCatalogIdent(s string) bool {",
			to:       "func ValidCatalogIdent(s string) bool { return false // MUTANT",
			detector: "__FULL_PACKAGE_SUITE__", detectorID: "ValidCatalogIdent",
		},
		{
			name: "batch4_catalog_28", file: "internal/transcode/catalog.go",
			from:     "func validCatalogModel(model CatalogModel) bool {",
			to:       "func validCatalogModel(model CatalogModel) bool { return false // MUTANT",
			detector: "__FULL_PACKAGE_SUITE__", detectorID: "validCatalogModel",
		},
		{
			name: "lossstr_0", file: "losses.go",
			from:     "\"previous_response_id\"",
			to:       "\"MUTANT previous_response_id\"",
			detector: "__FULL_PACKAGE_SUITE__", detectorID: "previous_response_id",
		},
		{
			name: "lossstr_1", file: "losses.go",
			from:     "\"mid_conversation_system\"",
			to:       "\"MUTANT mid_conversation_system\"",
			detector: "__FULL_PACKAGE_SUITE__", detectorID: "mid_conversation_system",
		},
		{
			name: "lossstr_2", file: "losses.go",
			from:     "\"usage_cache_read_unknown\"",
			to:       "\"MUTANT usage_cache_read_unknown\"",
			detector: "__FULL_PACKAGE_SUITE__", detectorID: "usage_cache_read_unknown",
		},
		{
			name: "lossstr_3", file: "losses.go",
			from:     "\"usage_cache_write_unknown\"",
			to:       "\"MUTANT usage_cache_write_unknown\"",
			detector: "__FULL_PACKAGE_SUITE__", detectorID: "usage_cache_write_unknown",
		},
		{
			name: "lossstr_4", file: "losses.go",
			from:     "\"usage_reasoning_unknown\"",
			to:       "\"MUTANT usage_reasoning_unknown\"",
			detector: "__FULL_PACKAGE_SUITE__", detectorID: "usage_reasoning_unknown",
		},
		{
			name: "lossstr_5", file: "losses.go",
			from:     "\"provider_reasoning_text\"",
			to:       "\"MUTANT provider_reasoning_text\"",
			detector: "__FULL_PACKAGE_SUITE__", detectorID: "provider_reasoning_text",
		},
		{
			name: "wirestr_0", pkg: "./internal/transcode/wire/openairesponses", file: "internal/transcode/wire/openairesponses/events.go",
			from:     "\"response.created\"",
			to:       "\"MUTANT response.created\"",
			detector: "__FULL_PACKAGE_SUITE__", detectorID: "response.created",
		},
		{
			name: "wirestr_1", pkg: "./internal/transcode/wire/openairesponses", file: "internal/transcode/wire/openairesponses/events.go",
			from:     "\"response.in_progress\"",
			to:       "\"MUTANT response.in_progress\"",
			detector: "__FULL_PACKAGE_SUITE__", detectorID: "response.in_progress",
		},
		{
			name: "wirestr_2", pkg: "./internal/transcode/wire/openairesponses", file: "internal/transcode/wire/openairesponses/events.go",
			from:     "\"response.output_item.added\"",
			to:       "\"MUTANT response.output_item.added\"",
			detector: "__FULL_PACKAGE_SUITE__", detectorID: "response.output_item.added",
		},
		{
			name: "wirestr_3", pkg: "./internal/transcode/wire/openairesponses", file: "internal/transcode/wire/openairesponses/events.go",
			from:     "\"response.output_item.done\"",
			to:       "\"MUTANT response.output_item.done\"",
			detector: "__FULL_PACKAGE_SUITE__", detectorID: "response.output_item.done",
		},
		{
			name: "irfn_0", file: "ir.go",
			from:     "func (c *ExchangeContext) toolNames() *ToolNames {",
			to:       "func (c *ExchangeContext) toolNames() *ToolNames { return nil // MUTANT",
			detector: "__FULL_PACKAGE_SUITE__", detectorID: "toolNames",
		},
		{
			name: "irfn_1", file: "ir.go",
			from:     "func (u CanonicalUsage) Unknown() bool {",
			to:       "func (u CanonicalUsage) Unknown() bool { return false // MUTANT",
			detector: "__FULL_PACKAGE_SUITE__", detectorID: "Unknown",
		},
		{
			name: "irfn_2", file: "ir.go",
			from:     "func ValidateCanonicalResponse(response CanonicalResponse) error {",
			to:       "func ValidateCanonicalResponse(response CanonicalResponse) error { return nil // MUTANT",
			detector: "__FULL_PACKAGE_SUITE__", detectorID: "ValidateCanonicalResponse",
		},
		{
			name: "irfn_3", file: "ir.go",
			from:     "func validateResponsePart(part CanonicalPart) error {",
			to:       "func validateResponsePart(part CanonicalPart) error { return nil // MUTANT",
			detector: "__FULL_PACKAGE_SUITE__", detectorID: "validateResponsePart",
		},
		{
			name: "irfn_4", file: "ir.go",
			from:     "func validateCanonicalPart(part CanonicalPart) error {",
			to:       "func validateCanonicalPart(part CanonicalPart) error { return nil // MUTANT",
			detector: "__FULL_PACKAGE_SUITE__", detectorID: "validateCanonicalPart",
		},
		{
			name: "auth_resolve_header", pkg: "./internal/config", file: "internal/config/auth.go",
			from:     "func resolveAuthHeader(rawMode, modeArg, flagValue string) (string, error) {",
			to:       "func resolveAuthHeader(rawMode, modeArg, flagValue string) (string, error) { return \"\", nil // MUTANT",
			detector: "TestAuthFlagGrammarHelpers", detectorID: "resolveAuthHeader",
		},
		{
			name: "auth_parse_source", pkg: "./internal/config", file: "internal/config/auth.go",
			from:     "func parseAuthSource(raw string) (kind, arg string, err error) {",
			to:       "func parseAuthSource(raw string) (kind, arg string, err error) { return \"\", \"\", nil // MUTANT",
			detector: "TestAuthFlagGrammarHelpers", detectorID: "parseAuthSource",
		},
		{
			name: "auth_split_mode", pkg: "./internal/config", file: "internal/config/auth.go",
			from:     "func splitAuthMode(raw string) (name, arg string, err error) {",
			to:       "func splitAuthMode(raw string) (name, arg string, err error) { return \"\", \"\", nil // MUTANT",
			detector: "TestAuthFlagGrammarHelpers", detectorID: "splitAuthMode",
		},
		{
			name: "cs_error_state", pkg: "./internal/proxy", file: "internal/proxy/copystate.go",
			from:     "func copyErrorStateFromContext(ctx context.Context) *copyErrorState {",
			to:       "func copyErrorStateFromContext(ctx context.Context) *copyErrorState { return nil // MUTANT",
			detector: "__FULL_PACKAGE_SUITE__", detectorID: "copyErrorStateFromContext",
		},
		{
			name: "losskey_0", file: "losses.go",
			from:     "Feature = \"mid_conversation_system\"",
			to:       "Feature = \"MUTANT_mid_conversation_system\"",
			detector: "__FULL_PACKAGE_SUITE__", detectorID: "FeatureMidConversationSystem",
		},
		{
			name: "losskey_1", file: "losses.go",
			from:     "Feature = \"output_phase\"",
			to:       "Feature = \"MUTANT_output_phase\"",
			detector: "__FULL_PACKAGE_SUITE__", detectorID: "FeatureOutputPhase",
		},
		{
			name: "losskey_2", file: "losses.go",
			from:     "Feature = \"usage_unknown\"",
			to:       "Feature = \"MUTANT_usage_unknown\"",
			detector: "__FULL_PACKAGE_SUITE__", detectorID: "FeatureUsageUnknown",
		},
		{
			name: "losskey_3", file: "losses.go",
			from:     "Feature = \"usage_cache_read_unknown\"",
			to:       "Feature = \"MUTANT_usage_cache_read_unknown\"",
			detector: "__FULL_PACKAGE_SUITE__", detectorID: "FeatureUsageCacheReadUnknown",
		},
		{
			name: "losskey_4", file: "losses.go",
			from:     "Feature = \"usage_cache_write_unknown\"",
			to:       "Feature = \"MUTANT_usage_cache_write_unknown\"",
			detector: "__FULL_PACKAGE_SUITE__", detectorID: "FeatureUsageCacheWriteUnknown",
		},
		{
			name: "losskey_5", file: "losses.go",
			from:     "Feature = \"usage_reasoning_unknown\"",
			to:       "Feature = \"MUTANT_usage_reasoning_unknown\"",
			detector: "__FULL_PACKAGE_SUITE__", detectorID: "FeatureUsageReasoningUnknown",
		},
		{
			name: "losskey_6", file: "losses.go",
			from:     "Feature = \"provider_reasoning_text\"",
			to:       "Feature = \"MUTANT_provider_reasoning_text\"",
			detector: "__FULL_PACKAGE_SUITE__", detectorID: "FeatureProviderReasoningText",
		},
		{
			name: "losskey_7", file: "losses.go",
			from:     "Feature = \"reasoning_summary\"",
			to:       "Feature = \"MUTANT_reasoning_summary\"",
			detector: "__FULL_PACKAGE_SUITE__", detectorID: "FeatureReasoningSummary",
		},
		{
			name: "losskey_8", file: "losses.go",
			from:     "Feature = \"structured_output\"",
			to:       "Feature = \"MUTANT_structured_output\"",
			detector: "__FULL_PACKAGE_SUITE__", detectorID: "FeatureStructuredOutput",
		},
		{
			name: "losskey_9", file: "losses.go",
			from:     "Feature = \"image_input\"",
			to:       "Feature = \"MUTANT_image_input\"",
			detector: "__FULL_PACKAGE_SUITE__", detectorID: "FeatureImageInput",
		},
		{
			name: "losskey_10", file: "losses.go",
			from:     "Feature = \"responses_controls\"",
			to:       "Feature = \"MUTANT_responses_controls\"",
			detector: "__FULL_PACKAGE_SUITE__", detectorID: "FeatureResponsesControls",
		},
		{
			name: "flowlog_0", file: "flowlog.go",
			from:     "func flowLosses(report ConversionReport) []flowLoss {",
			to:       "func flowLosses(report ConversionReport) []flowLoss { return nil // MUTANT",
			detector: "__FULL_PACKAGE_SUITE__", detectorID: "flowLosses",
		},
		{
			name: "flowlog_1", file: "flowlog.go",
			from:     "func flowOutcomeOf(outcome Outcome, streamClassified bool) *flowOutcome {",
			to:       "func flowOutcomeOf(outcome Outcome, streamClassified bool) *flowOutcome { return nil // MUTANT",
			detector: "__FULL_PACKAGE_SUITE__", detectorID: "flowOutcomeOf",
		},
		{
			name: "flowlog_2", file: "flowlog.go",
			from:     "func (t *teeResponseWriter) FlushError() error {",
			to:       "func (t *teeResponseWriter) FlushError() error { return nil // MUTANT",
			detector: "__FULL_PACKAGE_SUITE__", detectorID: "FlushError",
		},
		{
			name: "flowlog_3", file: "flowlog.go",
			from:     "func flowSlug(value string) string {",
			to:       "func flowSlug(value string) string { return \"\" // MUTANT",
			detector: "__FULL_PACKAGE_SUITE__", detectorID: "flowSlug",
		},
		{
			name: "flowlog_4", file: "flowlog.go",
			from:     "func flowPathSlug(path string) string {",
			to:       "func flowPathSlug(path string) string { return \"\" // MUTANT",
			detector: "__FULL_PACKAGE_SUITE__", detectorID: "flowPathSlug",
		},
		{
			name: "flowlog_5", file: "flowlog.go",
			from:     "func newFlowCapture(dir string) *flowCapture {",
			to:       "func newFlowCapture(dir string) *flowCapture { return nil // MUTANT",
			detector: "__FULL_PACKAGE_SUITE__", detectorID: "newFlowCapture",
		},
		{
			name: "flowlog_6", file: "flowlog.go",
			from:     "func flowFromContext(ctx context.Context) *flowCapture {",
			to:       "func flowFromContext(ctx context.Context) *flowCapture { return nil // MUTANT",
			detector: "__FULL_PACKAGE_SUITE__", detectorID: "flowFromContext",
		},
		{
			name: "batch5_0", file: "responses_stream_fsm.go",
			from:     "func newResponsesStreamFSM() *responsesStreamFSM {",
			to:       "func newResponsesStreamFSM() *responsesStreamFSM { return nil // MUTANT",
			detector: "__FULL_PACKAGE_SUITE__", detectorID: "newResponsesStreamFSM",
		},
		{
			name: "batch5_1", file: "responses_stream_fsm.go",
			from:     "func (f *responsesStreamFSM) created(event ResponseCreatedEvent) error {",
			to:       "func (f *responsesStreamFSM) created(event ResponseCreatedEvent) error { return nil // MUTANT",
			detector: "__FULL_PACKAGE_SUITE__", detectorID: "created",
		},
		{
			name: "batch5_2", file: "responses_stream_fsm.go",
			from:     "func (f *responsesStreamFSM) itemAdded(event ResponseOutputItemAddedEvent) error {",
			to:       "func (f *responsesStreamFSM) itemAdded(event ResponseOutputItemAddedEvent) error { return nil // MUTANT",
			detector: "__FULL_PACKAGE_SUITE__", detectorID: "itemAdded",
		},
		{
			name: "batch5_3", file: "responses_stream_fsm.go",
			from:     "func (f *responsesStreamFSM) itemDone(event ResponseOutputItemDoneEvent) error {",
			to:       "func (f *responsesStreamFSM) itemDone(event ResponseOutputItemDoneEvent) error { return nil // MUTANT",
			detector: "__FULL_PACKAGE_SUITE__", detectorID: "itemDone",
		},
		{
			name: "batch5_4", file: "responses_stream_fsm.go",
			from:     "func (f *responsesStreamFSM) partAdded(event ResponseContentPartAddedEvent) error {",
			to:       "func (f *responsesStreamFSM) partAdded(event ResponseContentPartAddedEvent) error { return nil // MUTANT",
			detector: "__FULL_PACKAGE_SUITE__", detectorID: "partAdded",
		},
		{
			name: "batch5_5", file: "responses_stream_fsm.go",
			from:     "func (f *responsesStreamFSM) partDone(event ResponseContentPartDoneEvent) error {",
			to:       "func (f *responsesStreamFSM) partDone(event ResponseContentPartDoneEvent) error { return nil // MUTANT",
			detector: "__FULL_PACKAGE_SUITE__", detectorID: "partDone",
		},
		{
			name: "batch5_6", file: "responses_stream_fsm.go",
			from:     "func (f *responsesStreamFSM) textDelta(event ResponseTextDeltaEvent) error {",
			to:       "func (f *responsesStreamFSM) textDelta(event ResponseTextDeltaEvent) error { return nil // MUTANT",
			detector: "__FULL_PACKAGE_SUITE__", detectorID: "textDelta",
		},
		{
			name: "batch5_7", file: "responses_stream_fsm.go",
			from:     "func (f *responsesStreamFSM) textDone(event ResponseTextDoneEvent) error {",
			to:       "func (f *responsesStreamFSM) textDone(event ResponseTextDoneEvent) error { return nil // MUTANT",
			detector: "__FULL_PACKAGE_SUITE__", detectorID: "textDone",
		},
		{
			name: "batch5_8", file: "responses_stream_fsm.go",
			from:     "func (f *responsesStreamFSM) refusalDelta(event ResponseRefusalDeltaEvent) error {",
			to:       "func (f *responsesStreamFSM) refusalDelta(event ResponseRefusalDeltaEvent) error { return nil // MUTANT",
			detector: "__FULL_PACKAGE_SUITE__", detectorID: "refusalDelta",
		},
		{
			name: "batch5_9", file: "responses_stream_fsm.go",
			from:     "func (f *responsesStreamFSM) refusalDone(event ResponseRefusalDoneEvent) error {",
			to:       "func (f *responsesStreamFSM) refusalDone(event ResponseRefusalDoneEvent) error { return nil // MUTANT",
			detector: "__FULL_PACKAGE_SUITE__", detectorID: "refusalDone",
		},
		{
			name: "batch5_10", file: "responses_stream_fsm.go",
			from:     "func (f *responsesStreamFSM) argumentsDelta(event ResponseFunctionCallArgumentsDeltaEvent) error {",
			to:       "func (f *responsesStreamFSM) argumentsDelta(event ResponseFunctionCallArgumentsDeltaEvent) error { return nil // MUTANT",
			detector: "__FULL_PACKAGE_SUITE__", detectorID: "argumentsDelta",
		},
		{
			name: "batch5_11", file: "responses_stream_fsm.go",
			from:     "func (f *responsesStreamFSM) argumentsDone(event ResponseFunctionCallArgumentsDoneEvent) error {",
			to:       "func (f *responsesStreamFSM) argumentsDone(event ResponseFunctionCallArgumentsDoneEvent) error { return nil // MUTANT",
			detector: "__FULL_PACKAGE_SUITE__", detectorID: "argumentsDone",
		},
		{
			name: "batch5_12", file: "responses_stream_fsm.go",
			from:     "func (f *responsesStreamFSM) reasoningAdded(event ResponseReasoningSummaryPartAddedEvent) error {",
			to:       "func (f *responsesStreamFSM) reasoningAdded(event ResponseReasoningSummaryPartAddedEvent) error { return nil // MUTANT",
			detector: "__FULL_PACKAGE_SUITE__", detectorID: "reasoningAdded",
		},
		{
			name: "batch5_13", file: "responses_stream_fsm.go",
			from:     "func (f *responsesStreamFSM) reasoningTextDone(event ResponseReasoningSummaryTextDoneEvent) error {",
			to:       "func (f *responsesStreamFSM) reasoningTextDone(event ResponseReasoningSummaryTextDoneEvent) error { return nil // MUTANT",
			detector: "__FULL_PACKAGE_SUITE__", detectorID: "reasoningTextDone",
		},
		{
			name: "batch5_14", file: "responses_stream_fsm.go",
			from:     "func (f *responsesStreamFSM) terminalEvent(envelope ResponseEnvelope, wantStatus string) error {",
			to:       "func (f *responsesStreamFSM) terminalEvent(envelope ResponseEnvelope, wantStatus string) error { return nil // MUTANT",
			detector: "__FULL_PACKAGE_SUITE__", detectorID: "terminalEvent",
		},
		{
			name: "batch5_15", file: "responses_stream_fsm.go",
			from:     "func (f *responsesStreamFSM) firstOpenItem() string {",
			to:       "func (f *responsesStreamFSM) firstOpenItem() string { return \"\" // MUTANT",
			detector: "__FULL_PACKAGE_SUITE__", detectorID: "firstOpenItem",
		},
		{
			name: "batch5_16", file: "geministreamclient.go",
			from:     "func newGeminiStreamClientState(\n\tctx *ExchangeContext,\n\tupstream UpstreamProtocol,\n\tpolicy LossPolicy,\n\tresponseID string,\n\tmodel string,\n) *geminiStreamClientState {",
			to:       "func newGeminiStreamClientState(\n\tctx *ExchangeContext,\n\tupstream UpstreamProtocol,\n\tpolicy LossPolicy,\n\tresponseID string,\n\tmodel string,\n) *geminiStreamClientState { return nil // MUTANT",
			detector: "__FULL_PACKAGE_SUITE__", detectorID: "newGeminiStreamClientState",
		},
		{
			name: "batch5_17", file: "geministreamclient.go",
			from:     "func upstreamStreamFailure(message string) error {",
			to:       "func upstreamStreamFailure(message string) error { return nil // MUTANT",
			detector: "__FULL_PACKAGE_SUITE__", detectorID: "upstreamStreamFailure",
		},
		{
			name: "batch5_18", file: "geministreamclient.go",
			from:     "func (s *geminiStreamClientState) wireError(err error) error {",
			to:       "func (s *geminiStreamClientState) wireError(err error) error { return nil // MUTANT",
			detector: "__FULL_PACKAGE_SUITE__", detectorID: "wireError",
		},
		{
			name: "batch5_19", file: "geministreamclient.go",
			from:     "func (s *geminiStreamClientState) losePhase(message *ResponsesOutputMessage) error {",
			to:       "func (s *geminiStreamClientState) losePhase(message *ResponsesOutputMessage) error { return nil // MUTANT",
			detector: "__FULL_PACKAGE_SUITE__", detectorID: "losePhase",
		},
		{
			name: "batch5_20", file: "geministreamclient.go",
			from:     "func (s *geminiStreamClientState) loseReasoning(item *ResponsesReasoningOutputItem) error {",
			to:       "func (s *geminiStreamClientState) loseReasoning(item *ResponsesReasoningOutputItem) error { return nil // MUTANT",
			detector: "__FULL_PACKAGE_SUITE__", detectorID: "loseReasoning",
		},
		{
			name: "batch5_21", file: "geministreamclient.go",
			from:     "func (s *geminiStreamClientState) loseFunctionCallOutput() error {",
			to:       "func (s *geminiStreamClientState) loseFunctionCallOutput() error { return nil // MUTANT",
			detector: "__FULL_PACKAGE_SUITE__", detectorID: "loseFunctionCallOutput",
		},
		{
			name: "batch5_22", file: "geministreamclient.go",
			from:     "func (s *geminiStreamClientState) loseLogprobs(path string) error {",
			to:       "func (s *geminiStreamClientState) loseLogprobs(path string) error { return nil // MUTANT",
			detector: "__FULL_PACKAGE_SUITE__", detectorID: "loseLogprobs",
		},
		{
			name: "batch5_23", file: "geministreamclient.go",
			from:     "func newChatToGeminiConverter(\n\tchat *chatResponsesStreamState,\n\tgemini *geminiStreamClientState,\n) *chatToGeminiConverter {",
			to:       "func newChatToGeminiConverter(\n\tchat *chatResponsesStreamState,\n\tgemini *geminiStreamClientState,\n) *chatToGeminiConverter { return nil // MUTANT",
			detector: "__FULL_PACKAGE_SUITE__", detectorID: "newChatToGeminiConverter",
		},
		{
			name: "batch5_24", file: "geministreamclient.go",
			from:     "func (c *chatToGeminiConverter) ConversionReport() *ConversionReport {",
			to:       "func (c *chatToGeminiConverter) ConversionReport() *ConversionReport { return nil // MUTANT",
			detector: "__FULL_PACKAGE_SUITE__", detectorID: "ConversionReport",
		},
		{
			name: "batch5_25", file: "geministreamclient.go",
			from:     "func newResponsesToGeminiConverter(state *geminiStreamClientState) *responsesToGeminiConverter {",
			to:       "func newResponsesToGeminiConverter(state *geminiStreamClientState) *responsesToGeminiConverter { return nil // MUTANT",
			detector: "__FULL_PACKAGE_SUITE__", detectorID: "newResponsesToGeminiConverter",
		},
		{
			name: "batch5_26", file: "geministreamclient.go",
			from:     "func (c *responsesToGeminiConverter) ConversionReport() *ConversionReport {",
			to:       "func (c *responsesToGeminiConverter) ConversionReport() *ConversionReport { return nil // MUTANT",
			detector: "__FULL_PACKAGE_SUITE__", detectorID: "ConversionReport",
		},
		{
			name: "batch5_27", file: "geministreamclient.go",
			from:     "func mergeConversionReports(a, b *ConversionReport) *ConversionReport {",
			to:       "func mergeConversionReports(a, b *ConversionReport) *ConversionReport { return nil // MUTANT",
			detector: "__FULL_PACKAGE_SUITE__", detectorID: "mergeConversionReports",
		},
		{
			name: "batch5_28", file: "messagesstreamupstream.go",
			from:     "func (s *anthropicUpstreamResponsesStreamState) wireError(err error) error {",
			to:       "func (s *anthropicUpstreamResponsesStreamState) wireError(err error) error { return nil // MUTANT",
			detector: "__FULL_PACKAGE_SUITE__", detectorID: "wireError",
		},
		{
			name: "batch5_29", file: "messagesstreamupstream.go",
			from:     "func newAnthropicUpstreamResponsesStreamState(\n\tresponseID string,\n\tmodel string,\n\tpolicy LossPolicy,\n) *anthropicUpstreamResponsesStreamState {",
			to:       "func newAnthropicUpstreamResponsesStreamState(\n\tresponseID string,\n\tmodel string,\n\tpolicy LossPolicy,\n) *anthropicUpstreamResponsesStreamState { return nil // MUTANT",
			detector: "__FULL_PACKAGE_SUITE__", detectorID: "newAnthropicUpstreamResponsesStreamState",
		},
		{
			name: "batch5_30", file: "messagesstreamupstream.go",
			from:     "func (s *anthropicUpstreamResponsesStreamState) responsesUsage() *ResponsesUsage {",
			to:       "func (s *anthropicUpstreamResponsesStreamState) responsesUsage() *ResponsesUsage { return nil // MUTANT",
			detector: "__FULL_PACKAGE_SUITE__", detectorID: "responsesUsage",
		},
		{
			name: "batch5_31", file: "messagesstreamupstream.go",
			from:     "func (s *anthropicUpstreamResponsesStreamState) nextSequence() int64 {",
			to:       "func (s *anthropicUpstreamResponsesStreamState) nextSequence() int64 { return 0 // MUTANT",
			detector: "__FULL_PACKAGE_SUITE__", detectorID: "nextSequence",
		},
		{
			name: "batch5_32", file: "messagesstreamupstream.go",
			from:     "func newMessagesToGeminiConverter(\n\tupstream *anthropicUpstreamResponsesStreamState,\n\tgemini *geminiStreamClientState,\n) *messagesToGeminiConverter {",
			to:       "func newMessagesToGeminiConverter(\n\tupstream *anthropicUpstreamResponsesStreamState,\n\tgemini *geminiStreamClientState,\n) *messagesToGeminiConverter { return nil // MUTANT",
			detector: "__FULL_PACKAGE_SUITE__", detectorID: "newMessagesToGeminiConverter",
		},
		{
			name: "batch5_33", file: "messagesstreamupstream.go",
			from:     "func (c *messagesToGeminiConverter) ConversionReport() *ConversionReport {",
			to:       "func (c *messagesToGeminiConverter) ConversionReport() *ConversionReport { return nil // MUTANT",
			detector: "__FULL_PACKAGE_SUITE__", detectorID: "ConversionReport",
		},
		{
			name: "batch5_34", file: "stream_adapter.go",
			from:     "func newChatToResponsesConverter(state *chatResponsesStreamState) *chatToResponsesConverter {",
			to:       "func newChatToResponsesConverter(state *chatResponsesStreamState) *chatToResponsesConverter { return nil // MUTANT",
			detector: "__FULL_PACKAGE_SUITE__", detectorID: "newChatToResponsesConverter",
		},
		{
			name: "batch5_35", file: "stream_adapter.go",
			from:     "func newResponsesToAnthropicConverter(\n\tstate *anthropicResponsesStreamState,\n) *responsesToAnthropicConverter {",
			to:       "func newResponsesToAnthropicConverter(\n\tstate *anthropicResponsesStreamState,\n) *responsesToAnthropicConverter { return nil // MUTANT",
			detector: "__FULL_PACKAGE_SUITE__", detectorID: "newResponsesToAnthropicConverter",
		},
		{
			name: "batch5_36", file: "stream_adapter.go",
			from:     "func newChatToAnthropicConverter(\n\tchat *chatResponsesStreamState,\n\tanthropic *anthropicResponsesStreamState,\n) *chatToAnthropicConverter {",
			to:       "func newChatToAnthropicConverter(\n\tchat *chatResponsesStreamState,\n\tanthropic *anthropicResponsesStreamState,\n) *chatToAnthropicConverter { return nil // MUTANT",
			detector: "__FULL_PACKAGE_SUITE__", detectorID: "newChatToAnthropicConverter",
		},
		{
			name: "batch5_37", file: "stream_adapter.go",
			from:     "func (c *chatToResponsesConverter) ConversionReport() *ConversionReport {",
			to:       "func (c *chatToResponsesConverter) ConversionReport() *ConversionReport { return nil // MUTANT",
			detector: "__FULL_PACKAGE_SUITE__", detectorID: "ConversionReport",
		},
		{
			name: "batch5_38", file: "stream_adapter.go",
			from:     "func (c *responsesToAnthropicConverter) ConversionReport() *ConversionReport {",
			to:       "func (c *responsesToAnthropicConverter) ConversionReport() *ConversionReport { return nil // MUTANT",
			detector: "__FULL_PACKAGE_SUITE__", detectorID: "ConversionReport",
		},
		{
			name: "batch5_39", file: "stream_adapter.go",
			from:     "func (c *chatToAnthropicConverter) ConversionReport() *ConversionReport {",
			to:       "func (c *chatToAnthropicConverter) ConversionReport() *ConversionReport { return nil // MUTANT",
			detector: "__FULL_PACKAGE_SUITE__", detectorID: "ConversionReport",
		},
		{
			name: "batch5_40", file: "stream_adapter.go",
			from:     "func boundedErrorMessage(err error) string {",
			to:       "func boundedErrorMessage(err error) string { return \"\" // MUTANT",
			detector: "__FULL_PACKAGE_SUITE__", detectorID: "boundedErrorMessage",
		},
		{
			name: "batch5_41", file: "stream_adapter.go",
			from:     "func boundedErrorMessageLimit(err error, max int) string {",
			to:       "func boundedErrorMessageLimit(err error, max int) string { return \"\" // MUTANT",
			detector: "__FULL_PACKAGE_SUITE__", detectorID: "boundedErrorMessageLimit",
		},
		{
			name: "batch5_42", file: "stream_adapter.go",
			from:     "func BoundErrorMessage(message string, max int) string {",
			to:       "func BoundErrorMessage(message string, max int) string { return \"\" // MUTANT",
			detector: "__FULL_PACKAGE_SUITE__", detectorID: "BoundErrorMessage",
		},
		{
			name: "batch5_43", file: "usage_clamp.go",
			from:     "func (c usageClamp) empty() bool {",
			to:       "func (c usageClamp) empty() bool { return false // MUTANT",
			detector: "__FULL_PACKAGE_SUITE__", detectorID: "empty",
		},
		{
			name: "batch5_44", file: "usage_clamp.go",
			from:     "func (c usageClamp) record(report *ConversionReport, path string) error {",
			to:       "func (c usageClamp) record(report *ConversionReport, path string) error { return nil // MUTANT",
			detector: "__FULL_PACKAGE_SUITE__", detectorID: "record",
		},
		{
			name: "batch5_45", file: "usage_clamp.go",
			from:     "func (n *usageClampNotes) note(report *ConversionReport, path string, clamp usageClamp) error {",
			to:       "func (n *usageClampNotes) note(report *ConversionReport, path string, clamp usageClamp) error { return nil // MUTANT",
			detector: "__FULL_PACKAGE_SUITE__", detectorID: "note",
		},
		{
			name: "batch5_46", file: "usage_clamp.go",
			from:     "func describeCount(value int64, known bool) string {",
			to:       "func describeCount(value int64, known bool) string { return \"\" // MUTANT",
			detector: "__FULL_PACKAGE_SUITE__", detectorID: "describeCount",
		},
		{
			name: "batch5_47", file: "usage_clamp.go",
			from:     "func cacheExceedsInputDetail(read, write int64, readKnown, writeKnown bool, bound int64, inputKnown bool, sourceInput int64) string {",
			to:       "func cacheExceedsInputDetail(read, write int64, readKnown, writeKnown bool, bound int64, inputKnown bool, sourceInput int64) string { return \"\" // MUTANT",
			detector: "__FULL_PACKAGE_SUITE__", detectorID: "cacheExceedsInputDetail",
		},
		{
			name: "batch5_48", file: "usage_clamp.go",
			from:     "func describeTotalCorrections(emitted, source usageTotals) string {",
			to:       "func describeTotalCorrections(emitted, source usageTotals) string { return \"\" // MUTANT",
			detector: "__FULL_PACKAGE_SUITE__", detectorID: "describeTotalCorrections",
		},
		{
			name: "batch5_49", file: "usage_clamp.go",
			from:     "func absentTotalComponents(presence usagePresence) string {",
			to:       "func absentTotalComponents(presence usagePresence) string { return \"\" // MUTANT",
			detector: "__FULL_PACKAGE_SUITE__", detectorID: "absentTotalComponents",
		},
		{
			name: "batch5_50", file: "usage_clamp.go",
			from:     "func clampNegative(v int64, changed *bool) int64 {",
			to:       "func clampNegative(v int64, changed *bool) int64 { return 0 // MUTANT",
			detector: "__FULL_PACKAGE_SUITE__", detectorID: "clampNegative",
		},
		{
			name: "batch6_0", pkg: "./internal/transcode/wire", file: "internal/transcode/wire/object.go",
			from:     "func (f *Field[T]) UnmarshalJSON(data []byte) error {",
			to:       "func (f *Field[T]) UnmarshalJSON(data []byte) error { return nil // MUTANT",
			detector: "__FULL_PACKAGE_SUITE__", detectorID: "UnmarshalJSON",
		},
		{
			name: "batch6_1", pkg: "./internal/transcode/wire", file: "internal/transcode/wire/object.go",
			from:     "func (k DecodeErrorKind) String() string {",
			to:       "func (k DecodeErrorKind) String() string { return \"\" // MUTANT",
			detector: "__FULL_PACKAGE_SUITE__", detectorID: "String",
		},
		{
			name: "batch6_2", pkg: "./internal/transcode/wire", file: "internal/transcode/wire/object.go",
			from:     "func (e *DecodeError) Error() string {",
			to:       "func (e *DecodeError) Error() string { return \"\" // MUTANT",
			detector: "__FULL_PACKAGE_SUITE__", detectorID: "Error",
		},
		{
			name: "batch6_3", pkg: "./internal/transcode/wire", file: "internal/transcode/wire/object.go",
			from:     "func (e *UnsupportedTypeError) Error() string {",
			to:       "func (e *UnsupportedTypeError) Error() string { return \"\" // MUTANT",
			detector: "__FULL_PACKAGE_SUITE__", detectorID: "Error",
		},
		{
			name: "batch6_4", pkg: "./internal/transcode/wire", file: "internal/transcode/wire/object.go",
			from:     "func Decode(data []byte, dst any) error {",
			to:       "func Decode(data []byte, dst any) error { return nil // MUTANT",
			detector: "__FULL_PACKAGE_SUITE__", detectorID: "Decode",
		},
		{
			name: "batch6_5", pkg: "./internal/transcode/wire", file: "internal/transcode/wire/object.go",
			from:     "func DecodeTolerant(data []byte, dst any) error {",
			to:       "func DecodeTolerant(data []byte, dst any) error { return nil // MUTANT",
			detector: "__FULL_PACKAGE_SUITE__", detectorID: "DecodeTolerant",
		},
		{
			name: "batch6_6", pkg: "./internal/transcode/wire", file: "internal/transcode/wire/object.go",
			from:     "func decode(data []byte, dst any, disallowUnknown bool) error {",
			to:       "func decode(data []byte, dst any, disallowUnknown bool) error { return nil // MUTANT",
			detector: "__FULL_PACKAGE_SUITE__", detectorID: "decode",
		},
		{
			name: "batch6_7", pkg: "./internal/transcode/wire", file: "internal/transcode/wire/object.go",
			from:     "func checkDuplicateKeys(data []byte) error {",
			to:       "func checkDuplicateKeys(data []byte) error { return nil // MUTANT",
			detector: "__FULL_PACKAGE_SUITE__", detectorID: "checkDuplicateKeys",
		},
		{
			name: "batch6_8", pkg: "./internal/transcode/wire", file: "internal/transcode/wire/object.go",
			from:     "func checkIllegalNulls(data []byte, dst any) error {",
			to:       "func checkIllegalNulls(data []byte, dst any) error { return nil // MUTANT",
			detector: "__FULL_PACKAGE_SUITE__", detectorID: "checkIllegalNulls",
		},
		{
			name: "batch6_9", pkg: "./internal/transcode/wire", file: "internal/transcode/wire/object.go",
			from:     "func checkNullValue(dec *json.Decoder, typ reflect.Type, path string) error {",
			to:       "func checkNullValue(dec *json.Decoder, typ reflect.Type, path string) error { return nil // MUTANT",
			detector: "__FULL_PACKAGE_SUITE__", detectorID: "checkNullValue",
		},
		{
			name: "batch6_10", pkg: "./internal/transcode/wire", file: "internal/transcode/wire/object.go",
			from:     "func checkNullToken(dec *json.Decoder, typ reflect.Type, tok json.Token, path string) error {",
			to:       "func checkNullToken(dec *json.Decoder, typ reflect.Type, tok json.Token, path string) error { return nil // MUTANT",
			detector: "__FULL_PACKAGE_SUITE__", detectorID: "checkNullToken",
		},
		{
			name: "batch6_11", pkg: "./internal/transcode/wire", file: "internal/transcode/wire/object.go",
			from:     "func checkNullObject(dec *json.Decoder, typ reflect.Type, path string) error {",
			to:       "func checkNullObject(dec *json.Decoder, typ reflect.Type, path string) error { return nil // MUTANT",
			detector: "__FULL_PACKAGE_SUITE__", detectorID: "checkNullObject",
		},
		{
			name: "batch6_12", pkg: "./internal/transcode/wire", file: "internal/transcode/wire/object.go",
			from:     "func isCustomUnmarshaler(typ reflect.Type) bool {",
			to:       "func isCustomUnmarshaler(typ reflect.Type) bool { return false // MUTANT",
			detector: "__FULL_PACKAGE_SUITE__", detectorID: "isCustomUnmarshaler",
		},
		{
			name: "batch6_13", pkg: "./internal/transcode/wire", file: "internal/transcode/wire/object.go",
			from:     "func nullCapable(typ reflect.Type) bool {",
			to:       "func nullCapable(typ reflect.Type) bool { return false // MUTANT",
			detector: "__FULL_PACKAGE_SUITE__", detectorID: "nullCapable",
		},
		{
			name: "batch6_14", pkg: "./internal/transcode/wire", file: "internal/transcode/wire/object.go",
			from:     "func skipJSONValue(dec *json.Decoder) error {",
			to:       "func skipJSONValue(dec *json.Decoder) error { return nil // MUTANT",
			detector: "__FULL_PACKAGE_SUITE__", detectorID: "skipJSONValue",
		},
		{
			name: "batch6_15", pkg: "./internal/transcode/wire", file: "internal/transcode/wire/object.go",
			from:     "func skipJSONRest(dec *json.Decoder) error {",
			to:       "func skipJSONRest(dec *json.Decoder) error { return nil // MUTANT",
			detector: "__FULL_PACKAGE_SUITE__", detectorID: "skipJSONRest",
		},
		{
			name: "batch6_16", pkg: "./internal/proxy", file: "internal/proxy/catalog.go",
			from:     "func WithModelCatalog(config transcode.CatalogConfig) *ModelCatalogOption {",
			to:       "func WithModelCatalog(config transcode.CatalogConfig) *ModelCatalogOption { return nil // MUTANT",
			detector: "__FULL_PACKAGE_SUITE__", detectorID: "WithModelCatalog",
		},
		{
			name: "batch6_17", pkg: "./internal/proxy", file: "internal/proxy/catalog.go",
			from:     "func (o *ModelCatalogOption) applyProxyOption(cfg *proxyConfig) error {",
			to:       "func (o *ModelCatalogOption) applyProxyOption(cfg *proxyConfig) error { return nil // MUTANT",
			detector: "__FULL_PACKAGE_SUITE__", detectorID: "applyProxyOption",
		},
		{
			name: "batch6_18", pkg: "./internal/proxy", file: "internal/proxy/catalog.go",
			from:     "func (p *Proxy) catalogServes(r *http.Request) bool {",
			to:       "func (p *Proxy) catalogServes(r *http.Request) bool { return false // MUTANT",
			detector: "__FULL_PACKAGE_SUITE__", detectorID: "catalogServes",
		},
		{
			name: "batch6_19", pkg: "./internal/transcode", file: "internal/transcode/catalog_render.go",
			from:     "func (h *CatalogHandler) codexPriorities(listed []int) map[int]int {",
			to:       "func (h *CatalogHandler) codexPriorities(listed []int) map[int]int { return nil // MUTANT",
			detector: "__FULL_PACKAGE_SUITE__", detectorID: "codexPriorities",
		},
		{
			name: "batch6_20", pkg: "./internal/transcode", file: "internal/transcode/catalog_render.go",
			from:     "func catalogReasoningLevels(efforts []string) []codexReasoningLevel {",
			to:       "func catalogReasoningLevels(efforts []string) []codexReasoningLevel { return nil // MUTANT",
			detector: "__FULL_PACKAGE_SUITE__", detectorID: "catalogReasoningLevels",
		},
		{
			name: "batch6_21", pkg: "./internal/transcode", file: "internal/transcode/catalog_render.go",
			from:     "func catalogModalities(modalities []string) []string {",
			to:       "func catalogModalities(modalities []string) []string { return nil // MUTANT",
			detector: "__FULL_PACKAGE_SUITE__", detectorID: "catalogModalities",
		},
		{
			name: "batch6_22", pkg: "./internal/transcode", file: "internal/transcode/catalog_render.go",
			from:     "func (h *CatalogHandler) displayName(model CatalogModel) string {",
			to:       "func (h *CatalogHandler) displayName(model CatalogModel) string { return \"\" // MUTANT",
			detector: "__FULL_PACKAGE_SUITE__", detectorID: "displayName",
		},
		{
			name: "batch6_23", pkg: "./internal/transcode", file: "internal/transcode/catalog_render.go",
			from:     "func catalogModelIndex(models []CatalogModel, surrogate string) int {",
			to:       "func catalogModelIndex(models []CatalogModel, surrogate string) int { return 0 // MUTANT",
			detector: "__FULL_PACKAGE_SUITE__", detectorID: "catalogModelIndex",
		},
		{
			name: "batch6_24", pkg: "./internal/transcode", file: "internal/transcode/catalog_render.go",
			from:     "func (h *CatalogHandler) servableSuffix() string {",
			to:       "func (h *CatalogHandler) servableSuffix() string { return \"\" // MUTANT",
			detector: "__FULL_PACKAGE_SUITE__", detectorID: "servableSuffix",
		},
		{
			name: "batch6_25", pkg: "./internal/transcode", file: "internal/transcode/catalog_render.go",
			from:     "func catalogHasFacts(model CatalogModel) bool {",
			to:       "func catalogHasFacts(model CatalogModel) bool { return false // MUTANT",
			detector: "__FULL_PACKAGE_SUITE__", detectorID: "catalogHasFacts",
		},
		{
			name: "batch6_26", pkg: "./internal/transcode", file: "internal/transcode/namespacetools.go",
			from:     "func chooseToolFlatName(\n\tnames *ToolNames,\n\treserved map[string]struct{},\n\tnamespace string,\n\tchild string,\n) string {",
			to:       "func chooseToolFlatName(\n\tnames *ToolNames,\n\treserved map[string]struct{},\n\tnamespace string,\n\tchild string,\n) string { return \"\" // MUTANT",
			detector: "__FULL_PACKAGE_SUITE__", detectorID: "chooseToolFlatName",
		},
		{
			name: "batch6_27", pkg: "./internal/transcode", file: "internal/transcode/namespacetools.go",
			from:     "func namedChoicePlainOwner(names *ToolNames, tools []CanonicalTool, flatName string) bool {",
			to:       "func namedChoicePlainOwner(names *ToolNames, tools []CanonicalTool, flatName string) bool { return false // MUTANT",
			detector: "__FULL_PACKAGE_SUITE__", detectorID: "namedChoicePlainOwner",
		},
		{
			name: "batch6_28", pkg: "./internal/transcode", file: "internal/transcode/namespacetools.go",
			from:     "func namespaceChildSharesBareName(names *ToolNames, bareName string) bool {",
			to:       "func namespaceChildSharesBareName(names *ToolNames, bareName string) bool { return false // MUTANT",
			detector: "__FULL_PACKAGE_SUITE__", detectorID: "namespaceChildSharesBareName",
		},
		{
			name: "batch6_29", pkg: "./internal/transcode", file: "internal/transcode/namespacetools.go",
			from:     "func checkNamespaceToolNames(tools []CanonicalTool, names *ToolNames) error {",
			to:       "func checkNamespaceToolNames(tools []CanonicalTool, names *ToolNames) error { return nil // MUTANT",
			detector: "__FULL_PACKAGE_SUITE__", detectorID: "checkNamespaceToolNames",
		},
		{
			name: "batch6_30", pkg: "./internal/transcode", file: "internal/transcode/namespacetools.go",
			from:     "func namespaceReplayOwnedName(tools []CanonicalTool, bareName string) bool {",
			to:       "func namespaceReplayOwnedName(tools []CanonicalTool, bareName string) bool { return false // MUTANT",
			detector: "__FULL_PACKAGE_SUITE__", detectorID: "namespaceReplayOwnedName",
		},
		{
			name: "batch7_0", pkg: "./internal/transcode", file: "internal/transcode/auth.go",
			from:     "func (p AuthPolicy) Validate(target UpstreamProtocol) error {",
			to:       "func (p AuthPolicy) Validate(target UpstreamProtocol) error { return nil // MUTANT",
			detector: "__FULL_PACKAGE_SUITE__", detectorID: "Validate",
		},
		{
			name: "batch7_1", pkg: "./internal/transcode", file: "internal/transcode/auth.go",
			from:     "func ApplyTargetAuthentication(\n\tctx context.Context,\n\treq *http.Request,\n\ttarget UpstreamProtocol,\n\tpolicy AuthPolicy,\n\tinbound Credential,\n) error {",
			to:       "func ApplyTargetAuthentication(\n\tctx context.Context,\n\treq *http.Request,\n\ttarget UpstreamProtocol,\n\tpolicy AuthPolicy,\n\tinbound Credential,\n) error { return nil // MUTANT",
			detector: "__FULL_PACKAGE_SUITE__", detectorID: "ApplyTargetAuthentication",
		},
		{
			name: "batch7_2", pkg: "./internal/transcode", file: "internal/transcode/headers.go",
			from:     "func ValidHTTPFieldName(s string) bool {",
			to:       "func ValidHTTPFieldName(s string) bool { return false // MUTANT",
			detector: "__FULL_PACKAGE_SUITE__", detectorID: "ValidHTTPFieldName",
		},
		{
			name: "batch7_3", pkg: "./internal/transcode", file: "internal/transcode/errors.go",
			from:     "func typeForStatus(status int) string {",
			to:       "func typeForStatus(status int) string { return \"\" // MUTANT",
			detector: "__FULL_PACKAGE_SUITE__", detectorID: "typeForStatus",
		},
		{
			name: "batch7_4", pkg: "./internal/transcode", file: "internal/transcode/errors.go",
			from:     "func codeForStatus(status int) string {",
			to:       "func codeForStatus(status int) string { return \"\" // MUTANT",
			detector: "__FULL_PACKAGE_SUITE__", detectorID: "codeForStatus",
		},
		{
			name: "batch7_5", pkg: "./internal/transcode", file: "internal/transcode/errors.go",
			from:     "func WriteDialectHTTPError(\n\tw http.ResponseWriter,\n\ttarget ClientProtocol,\n\tapiErr CanonicalAPIError,\n) error {",
			to:       "func WriteDialectHTTPError(\n\tw http.ResponseWriter,\n\ttarget ClientProtocol,\n\tapiErr CanonicalAPIError,\n) error { return nil // MUTANT",
			detector: "__FULL_PACKAGE_SUITE__", detectorID: "WriteDialectHTTPError",
		},
		{
			name: "batch7_6", pkg: "./internal/transcode", file: "internal/transcode/errors.go",
			from:     "func anthropicErrorType(e CanonicalAPIError) string {",
			to:       "func anthropicErrorType(e CanonicalAPIError) string { return \"\" // MUTANT",
			detector: "__FULL_PACKAGE_SUITE__", detectorID: "anthropicErrorType",
		},
		{
			name: "batch7_7", pkg: "./internal/transcode", file: "internal/transcode/errors.go",
			from:     "func sanitizeErrorText(body []byte) string {",
			to:       "func sanitizeErrorText(body []byte) string { return \"\" // MUTANT",
			detector: "__FULL_PACKAGE_SUITE__", detectorID: "sanitizeErrorText",
		},
		{
			name: "batch7_8", pkg: "./internal/transcode", file: "internal/transcode/errors.go",
			from:     "func rawScalarString(raw json.RawMessage) string {",
			to:       "func rawScalarString(raw json.RawMessage) string { return \"\" // MUTANT",
			detector: "__FULL_PACKAGE_SUITE__", detectorID: "rawScalarString",
		},
		{
			name: "batch7_9", pkg: "./internal/transcode", file: "internal/transcode/errors.go",
			from:     "func firstNonEmpty(values ...string) string {",
			to:       "func firstNonEmpty(values ...string) string { return \"\" // MUTANT",
			detector: "__FULL_PACKAGE_SUITE__", detectorID: "firstNonEmpty",
		},
		{
			name: "batch7_10", pkg: "./internal/transcode", file: "internal/transcode/errors.go",
			from:     "func (e *UpstreamWireError) Error() string {",
			to:       "func (e *UpstreamWireError) Error() string { return \"\" // MUTANT",
			detector: "__FULL_PACKAGE_SUITE__", detectorID: "Error",
		},
		{
			name: "batch7_11", pkg: "./internal/transcode", file: "internal/transcode/errors.go",
			from:     "func upstreamWireError(protocol UpstreamProtocol, status int, cause error) error {",
			to:       "func upstreamWireError(protocol UpstreamProtocol, status int, cause error) error { return nil // MUTANT",
			detector: "__FULL_PACKAGE_SUITE__", detectorID: "upstreamWireError",
		},
		{
			name: "batch7_12", pkg: "./internal/transcode", file: "internal/transcode/errors.go",
			from:     "func (e *StreamConversionError) Error() string {",
			to:       "func (e *StreamConversionError) Error() string { return \"\" // MUTANT",
			detector: "__FULL_PACKAGE_SUITE__", detectorID: "Error",
		},
		{
			name: "batch7_13", pkg: "./internal/transcode", file: "internal/transcode/errors.go",
			from:     "func (e *UpstreamSemanticFailureError) Error() string {",
			to:       "func (e *UpstreamSemanticFailureError) Error() string { return \"\" // MUTANT",
			detector: "__FULL_PACKAGE_SUITE__", detectorID: "Error",
		},
		{
			name: "batch7_14", pkg: "./internal/transcode", file: "internal/transcode/errors.go",
			from:     "func (e *UnrepresentableError) Error() string {",
			to:       "func (e *UnrepresentableError) Error() string { return \"\" // MUTANT",
			detector: "__FULL_PACKAGE_SUITE__", detectorID: "Error",
		},
		{
			name: "batch7_15", pkg: "./internal/transcode", file: "internal/transcode/ids.go",
			from:     "func NewExchangeIDs() *ExchangeIDs {",
			to:       "func NewExchangeIDs() *ExchangeIDs { return nil // MUTANT",
			detector: "__FULL_PACKAGE_SUITE__", detectorID: "NewExchangeIDs",
		},
		{
			name: "batch7_16", pkg: "./internal/transcode", file: "internal/transcode/ids.go",
			from:     "func (i *ExchangeIDs) New(prefix string) string {",
			to:       "func (i *ExchangeIDs) New(prefix string) string { return \"\" // MUTANT",
			detector: "__FULL_PACKAGE_SUITE__", detectorID: "New",
		},
		{
			name: "batch7_17", pkg: "./internal/transcode", file: "internal/transcode/limits.go",
			from:     "func minGeneratedOutputError(name string, limit, minimum any) error {",
			to:       "func minGeneratedOutputError(name string, limit, minimum any) error { return nil // MUTANT",
			detector: "__FULL_PACKAGE_SUITE__", detectorID: "minGeneratedOutputError",
		},
		{
			name: "batch7_18", pkg: "./internal/transcode", file: "internal/transcode/limits.go",
			from:     "func (l BodyLimits) Validate() error {",
			to:       "func (l BodyLimits) Validate() error { return nil // MUTANT",
			detector: "__FULL_PACKAGE_SUITE__", detectorID: "Validate",
		},
		{
			name: "batch7_19", pkg: "./internal/transcode", file: "internal/transcode/protocol.go",
			from:     "func canonicalizeRoutePath(path string) string {",
			to:       "func canonicalizeRoutePath(path string) string { return \"\" // MUTANT",
			detector: "__FULL_PACKAGE_SUITE__", detectorID: "canonicalizeRoutePath",
		},
		{
			name: "batch7_20", pkg: "./internal/transcode", file: "internal/transcode/protocol.go",
			from:     "func (m Mapping) Validate() error {",
			to:       "func (m Mapping) Validate() error { return nil // MUTANT",
			detector: "__FULL_PACKAGE_SUITE__", detectorID: "Validate",
		},
		{
			name: "batch7_21", pkg: "./internal/transcode", file: "internal/transcode/protocol.go",
			from:     "func PresetManagedHeaderName(name string) bool {",
			to:       "func PresetManagedHeaderName(name string) bool { return false // MUTANT",
			detector: "__FULL_PACKAGE_SUITE__", detectorID: "PresetManagedHeaderName",
		},
		{
			name: "batch7_22", pkg: "./internal/transcode", file: "internal/transcode/protocol.go",
			from:     "func reservedTranscodeHeaderName(name string) bool {",
			to:       "func reservedTranscodeHeaderName(name string) bool { return false // MUTANT",
			detector: "__FULL_PACKAGE_SUITE__", detectorID: "reservedTranscodeHeaderName",
		},
		{
			name: "batch7_23", pkg: "./internal/proxy", file: "internal/proxy/classify.go",
			from:     "func isUpstreamFailureStatus(rec *statusRecorder, now time.Time, ctxErr error) bool {",
			to:       "func isUpstreamFailureStatus(rec *statusRecorder, now time.Time, ctxErr error) bool { return false // MUTANT",
			detector: "__FULL_PACKAGE_SUITE__", detectorID: "isUpstreamFailureStatus",
		},
		{
			name: "batch7_24", pkg: "./internal/proxy", file: "internal/proxy/classify.go",
			from:     "func retryAttemptFailureForSlot(attempt *retry.BreakerAttempt, historicalFailureCanDriveSlot bool) bool {",
			to:       "func retryAttemptFailureForSlot(attempt *retry.BreakerAttempt, historicalFailureCanDriveSlot bool) bool { return false // MUTANT",
			detector: "__FULL_PACKAGE_SUITE__", detectorID: "retryAttemptFailureForSlot",
		},
		{
			name: "batch7_25", pkg: "./internal/proxy", file: "internal/proxy/classify.go",
			from:     "func retryHistoricalFailureCanDriveSlot(rec *statusRecorder, finalUnclean bool) bool {",
			to:       "func retryHistoricalFailureCanDriveSlot(rec *statusRecorder, finalUnclean bool) bool { return false // MUTANT",
			detector: "__FULL_PACKAGE_SUITE__", detectorID: "retryHistoricalFailureCanDriveSlot",
		},
		{
			name: "batch7_26", pkg: "./internal/proxy", file: "internal/proxy/classify.go",
			from:     "func (p *Proxy) handleAbortHandler(w http.ResponseWriter, r *http.Request, attempt *retry.BreakerAttempt, startedAt time.Time, epoch uint64) bool {",
			to:       "func (p *Proxy) handleAbortHandler(w http.ResponseWriter, r *http.Request, attempt *retry.BreakerAttempt, startedAt time.Time, epoch uint64) bool { return false // MUTANT",
			detector: "__FULL_PACKAGE_SUITE__", detectorID: "handleAbortHandler",
		},
		{
			name: "batch7_27", pkg: "./internal/proxy", file: "internal/proxy/classify.go",
			from:     "func (p *Proxy) handleSuppressedAbort(w http.ResponseWriter, r *http.Request, reachedUpstream bool, attempt *retry.BreakerAttempt, startedAt time.Time, epoch uint64) bool {",
			to:       "func (p *Proxy) handleSuppressedAbort(w http.ResponseWriter, r *http.Request, reachedUpstream bool, attempt *retry.BreakerAttempt, startedAt time.Time, epoch uint64) bool { return false // MUTANT",
			detector: "__FULL_PACKAGE_SUITE__", detectorID: "handleSuppressedAbort",
		},
		{
			name: "batch7_28", pkg: "./internal/proxy", file: "internal/proxy/native.go",
			from:     "func (r NativeRoute) Validate() error {",
			to:       "func (r NativeRoute) Validate() error { return nil // MUTANT",
			detector: "__FULL_PACKAGE_SUITE__", detectorID: "Validate",
		},
		{
			name: "batch7_29", pkg: "./internal/proxy", file: "internal/proxy/native.go",
			from:     "func WithNativeRoutes(routes ...NativeRoute) *NativeOption {",
			to:       "func WithNativeRoutes(routes ...NativeRoute) *NativeOption { return nil // MUTANT",
			detector: "__FULL_PACKAGE_SUITE__", detectorID: "WithNativeRoutes",
		},
		{
			name: "batch7_30", pkg: "./internal/proxy", file: "internal/proxy/native.go",
			from:     "func (o *NativeOption) applyProxyOption(cfg *proxyConfig) error {",
			to:       "func (o *NativeOption) applyProxyOption(cfg *proxyConfig) error { return nil // MUTANT",
			detector: "__FULL_PACKAGE_SUITE__", detectorID: "applyProxyOption",
		},
		{
			name: "batch7_31", pkg: "./internal/proxy", file: "internal/proxy/native.go",
			from:     "func (p *Proxy) lookupNativeRouteKey(key transcode.RouteKey) *NativeRoute {",
			to:       "func (p *Proxy) lookupNativeRouteKey(key transcode.RouteKey) *NativeRoute { return nil // MUTANT",
			detector: "__FULL_PACKAGE_SUITE__", detectorID: "lookupNativeRouteKey",
		},
		{
			name: "batch7_32", pkg: "./internal/proxy", file: "internal/proxy/native.go",
			from:     "func rewriteNativeResponseAlias(res *http.Response) error {",
			to:       "func rewriteNativeResponseAlias(res *http.Response) error { return nil // MUTANT",
			detector: "__FULL_PACKAGE_SUITE__", detectorID: "rewriteNativeResponseAlias",
		},
		{
			name: "batch7_33", pkg: "./internal/proxy", file: "internal/proxy/native.go",
			from:     "func isNativeUpgrade(r *http.Request) bool {",
			to:       "func isNativeUpgrade(r *http.Request) bool { return false // MUTANT",
			detector: "__FULL_PACKAGE_SUITE__", detectorID: "isNativeUpgrade",
		},
		{
			name: "batch8_0", pkg: "./internal/config", file: "internal/config/transcodecli.go",
			from:     "func validClientQueryName(name string) error {",
			to:       "func validClientQueryName(name string) error { return nil // MUTANT",
			detector: "__FULL_PACKAGE_SUITE__", detectorID: "validClientQueryName",
		},
		{
			name: "batch8_1", pkg: "./internal/proxy", file: "internal/proxy/upgrade.go",
			from:     "func isContextCancellation(err error) bool {",
			to:       "func isContextCancellation(err error) bool { return false // MUTANT",
			detector: "__FULL_PACKAGE_SUITE__", detectorID: "isContextCancellation",
		},
		{
			name: "batch8_2", pkg: "./internal/proxy", file: "internal/proxy/upgrade.go",
			from:     "func sanitizeTransportError(err error) error {",
			to:       "func sanitizeTransportError(err error) error { return nil // MUTANT",
			detector: "__FULL_PACKAGE_SUITE__", detectorID: "sanitizeTransportError",
		},
		{
			name: "batch8_3", pkg: "./internal/proxy", file: "internal/proxy/upgrade.go",
			from:     "func localSwitchingProtocolsFailure(msg string) error {",
			to:       "func localSwitchingProtocolsFailure(msg string) error { return nil // MUTANT",
			detector: "__FULL_PACKAGE_SUITE__", detectorID: "localSwitchingProtocolsFailure",
		},
		{
			name: "batch8_4", pkg: "./internal/proxy", file: "internal/proxy/upgrade.go",
			from:     "func validateSwitchingProtocolsResponse(res *http.Response) error {",
			to:       "func validateSwitchingProtocolsResponse(res *http.Response) error { return nil // MUTANT",
			detector: "__FULL_PACKAGE_SUITE__", detectorID: "validateSwitchingProtocolsResponse",
		},
		{
			name: "batch8_5", pkg: "./internal/proxy", file: "internal/proxy/upgrade.go",
			from:     "func switchingProtocolsUpgradeType(h http.Header) string {",
			to:       "func switchingProtocolsUpgradeType(h http.Header) string { return \"\" // MUTANT",
			detector: "__FULL_PACKAGE_SUITE__", detectorID: "switchingProtocolsUpgradeType",
		},
		{
			name: "batch8_6", pkg: "./internal/proxy", file: "internal/proxy/upgrade.go",
			from:     "func headerValuesContainToken(values []string, token string) bool {",
			to:       "func headerValuesContainToken(values []string, token string) bool { return false // MUTANT",
			detector: "__FULL_PACKAGE_SUITE__", detectorID: "headerValuesContainToken",
		},
		{
			name: "batch8_7", pkg: "./internal/proxy", file: "internal/proxy/upgrade.go",
			from:     "func isPrintableASCII(s string) bool {",
			to:       "func isPrintableASCII(s string) bool { return false // MUTANT",
			detector: "__FULL_PACKAGE_SUITE__", detectorID: "isPrintableASCII",
		},
		{
			name: "batch8_8", pkg: "./internal/proxy", file: "internal/proxy/upgrade.go",
			from:     "func switchingProtocolsResponseBodyStateFromContext(ctx context.Context) *switchingProtocolsResponseBodyState {",
			to:       "func switchingProtocolsResponseBodyStateFromContext(ctx context.Context) *switchingProtocolsResponseBodyState { return nil // MUTANT",
			detector: "__FULL_PACKAGE_SUITE__", detectorID: "switchingProtocolsResponseBodyStateFromContext",
		},
		{
			name: "batch8_9", pkg: "./internal/proxy", file: "internal/proxy/upgrade.go",
			from:     "func downstreamCanHijackFromContext(ctx context.Context) bool {",
			to:       "func downstreamCanHijackFromContext(ctx context.Context) bool { return false // MUTANT",
			detector: "__FULL_PACKAGE_SUITE__", detectorID: "downstreamCanHijackFromContext",
		},
		{
			name: "batch8_10", pkg: "./internal/proxy", file: "internal/proxy/upgrade.go",
			from:     "func responseWriterCanHijack(w http.ResponseWriter) bool {",
			to:       "func responseWriterCanHijack(w http.ResponseWriter) bool { return false // MUTANT",
			detector: "__FULL_PACKAGE_SUITE__", detectorID: "responseWriterCanHijack",
		},
		{
			name: "batch8_11", pkg: "./internal/proxy", file: "internal/proxy/upgrade.go",
			from:     "func isLocalSwitchingProtocolsFailure(r *http.Request, err error) bool {",
			to:       "func isLocalSwitchingProtocolsFailure(r *http.Request, err error) bool { return false // MUTANT",
			detector: "__FULL_PACKAGE_SUITE__", detectorID: "isLocalSwitchingProtocolsFailure",
		},
		{
			name: "batch8_12", pkg: "./internal/proxy", file: "internal/proxy/upgrade.go",
			from:     "func isLocalSwitchingProtocolsNonHijackerFailure(err error) bool {",
			to:       "func isLocalSwitchingProtocolsNonHijackerFailure(err error) bool { return false // MUTANT",
			detector: "__FULL_PACKAGE_SUITE__", detectorID: "isLocalSwitchingProtocolsNonHijackerFailure",
		},
		{
			name: "batch8_13", pkg: "./internal/proxy", file: "internal/proxy/recorder.go",
			from:     "func (r *statusRecorder) downstreamWriteFailed() bool {",
			to:       "func (r *statusRecorder) downstreamWriteFailed() bool { return false // MUTANT",
			detector: "__FULL_PACKAGE_SUITE__", detectorID: "downstreamWriteFailed",
		},
		{
			name: "batch8_14", pkg: "./internal/proxy", file: "internal/proxy/recorder.go",
			from:     "func (r *statusRecorder) resolveSwitchingProtocolsProbe() bool {",
			to:       "func (r *statusRecorder) resolveSwitchingProtocolsProbe() bool { return false // MUTANT",
			detector: "__FULL_PACKAGE_SUITE__", detectorID: "resolveSwitchingProtocolsProbe",
		},
		{
			name: "batch8_15", pkg: "./internal/proxy", file: "internal/proxy/recorder.go",
			from:     "func (r *statusRecorder) observedStatus() int {",
			to:       "func (r *statusRecorder) observedStatus() int { return 0 // MUTANT",
			detector: "__FULL_PACKAGE_SUITE__", detectorID: "observedStatus",
		},
		{
			name: "batch8_16", pkg: "./internal/proxy", file: "internal/proxy/recorder.go",
			from:     "func (r *statusRecorder) proxyTransportOrGeneratedError() bool {",
			to:       "func (r *statusRecorder) proxyTransportOrGeneratedError() bool { return false // MUTANT",
			detector: "__FULL_PACKAGE_SUITE__", detectorID: "proxyTransportOrGeneratedError",
		},
		{
			name: "batch8_17", pkg: "./internal/proxy", file: "internal/proxy/recorder.go",
			from:     "func (r *statusRecorder) hasRealProxyTransportError(ctxErr error) bool {",
			to:       "func (r *statusRecorder) hasRealProxyTransportError(ctxErr error) bool { return false // MUTANT",
			detector: "__FULL_PACKAGE_SUITE__", detectorID: "hasRealProxyTransportError",
		},
		{
			name: "batch8_18", pkg: "./internal/proxy", file: "internal/proxy/recorder.go",
			from:     "func (r *statusRecorder) retryCircuitOpen() bool {",
			to:       "func (r *statusRecorder) retryCircuitOpen() bool { return false // MUTANT",
			detector: "__FULL_PACKAGE_SUITE__", detectorID: "retryCircuitOpen",
		},
		{
			name: "batch8_19", pkg: "./internal/proxy", file: "internal/proxy/recorder.go",
			from:     "func (r *statusRecorder) upstreamHandoffAbandoned() bool {",
			to:       "func (r *statusRecorder) upstreamHandoffAbandoned() bool { return false // MUTANT",
			detector: "__FULL_PACKAGE_SUITE__", detectorID: "upstreamHandoffAbandoned",
		},
		{
			name: "batch8_20", pkg: "./internal/proxy", file: "internal/proxy/recorder.go",
			from:     "func (r *statusRecorder) suppressibleClientAbort(ctxErr error) bool {",
			to:       "func (r *statusRecorder) suppressibleClientAbort(ctxErr error) bool { return false // MUTANT",
			detector: "__FULL_PACKAGE_SUITE__", detectorID: "suppressibleClientAbort",
		},
		{
			name: "batch8_21", pkg: "./internal/transcode", file: "internal/transcode/stream_reader.go",
			from:     "func NewSSEReaderWithLimits(r io.Reader, lineMax, frameMax int) *SSEReader {",
			to:       "func NewSSEReaderWithLimits(r io.Reader, lineMax, frameMax int) *SSEReader { return nil // MUTANT",
			detector: "__FULL_PACKAGE_SUITE__", detectorID: "NewSSEReaderWithLimits",
		},
		{
			name: "batch8_22", pkg: "./internal/transcode", file: "internal/transcode/stream_reader.go",
			from:     "func newConvertingReaderWithLimits(\n\tsource *SSEReader,\n\tconv frameConverter,\n\tgeneratedFrameMax int,\n\tgeneratedBatchMax int,\n\terrorMessageMax int,\n) *convertingReader {",
			to:       "func newConvertingReaderWithLimits(\n\tsource *SSEReader,\n\tconv frameConverter,\n\tgeneratedFrameMax int,\n\tgeneratedBatchMax int,\n\terrorMessageMax int,\n) *convertingReader { return nil // MUTANT",
			detector: "__FULL_PACKAGE_SUITE__", detectorID: "newConvertingReaderWithLimits",
		},
		{
			name: "batch8_23", pkg: "./internal/transcode", file: "internal/transcode/stream_reader.go",
			from:     "func (r *convertingReader) appendErrorEvent(err error) error {",
			to:       "func (r *convertingReader) appendErrorEvent(err error) error { return nil // MUTANT",
			detector: "__FULL_PACKAGE_SUITE__", detectorID: "appendErrorEvent",
		},
		{
			name: "batch8_24", pkg: "./internal/transcode", file: "internal/transcode/stream_reader.go",
			from:     "func isUpstreamConversionError(err error) bool {",
			to:       "func isUpstreamConversionError(err error) bool { return false // MUTANT",
			detector: "__FULL_PACKAGE_SUITE__", detectorID: "isUpstreamConversionError",
		},
		{
			name: "batch8_25", pkg: "./internal/transcode", file: "internal/transcode/stream_reader.go",
			from:     "func (r *convertingReader) appendBatch(batch convertedBatch) error {",
			to:       "func (r *convertingReader) appendBatch(batch convertedBatch) error { return nil // MUTANT",
			detector: "__FULL_PACKAGE_SUITE__", detectorID: "appendBatch",
		},
		{
			name: "batch8_26", pkg: "./internal/transcode", file: "internal/transcode/stream_reader.go",
			from:     "func (r *convertingReader) Err() error {",
			to:       "func (r *convertingReader) Err() error { return nil // MUTANT",
			detector: "__FULL_PACKAGE_SUITE__", detectorID: "Err",
		},
		{
			name: "batch8_27", pkg: "./internal/transcode", file: "internal/transcode/stream_reader.go",
			from:     "func (r *convertingReader) SawTerminal() bool {",
			to:       "func (r *convertingReader) SawTerminal() bool { return false // MUTANT",
			detector: "__FULL_PACKAGE_SUITE__", detectorID: "SawTerminal",
		},
		{
			name: "batch8_28", pkg: "./internal/transcode", file: "internal/transcode/stream_reader.go",
			from:     "func (r *convertingReader) SawErrorEvent() bool {",
			to:       "func (r *convertingReader) SawErrorEvent() bool { return false // MUTANT",
			detector: "__FULL_PACKAGE_SUITE__", detectorID: "SawErrorEvent",
		},
		{
			name: "batch8_29", pkg: "./internal/transcode", file: "internal/transcode/stream_reader.go",
			from:     "func (r *convertingReader) SawUpstreamErrorFrame() bool {",
			to:       "func (r *convertingReader) SawUpstreamErrorFrame() bool { return false // MUTANT",
			detector: "__FULL_PACKAGE_SUITE__", detectorID: "SawUpstreamErrorFrame",
		},
		{
			name: "batch8_30", pkg: "./internal/transcode", file: "internal/transcode/stream_reader.go",
			from:     "func (r *convertingReader) UpstreamBodyError() bool {",
			to:       "func (r *convertingReader) UpstreamBodyError() bool { return false // MUTANT",
			detector: "__FULL_PACKAGE_SUITE__", detectorID: "UpstreamBodyError",
		},
		{
			name: "batch8_31", pkg: "./internal/transcode", file: "internal/transcode/stream_reader.go",
			from:     "func truncateErrorText(err error, max int) error {",
			to:       "func truncateErrorText(err error, max int) error { return nil // MUTANT",
			detector: "__FULL_PACKAGE_SUITE__", detectorID: "truncateErrorText",
		},
		{
			name: "batch8_32", pkg: "./internal/transcode", file: "internal/transcode/handlererrors.go",
			from:     "func WriteCommittedStreamError(\n\tw http.ResponseWriter,\n\tclient ClientProtocol,\n\tapiErr CanonicalAPIError,\n) error {",
			to:       "func WriteCommittedStreamError(\n\tw http.ResponseWriter,\n\tclient ClientProtocol,\n\tapiErr CanonicalAPIError,\n) error { return nil // MUTANT",
			detector: "__FULL_PACKAGE_SUITE__", detectorID: "WriteCommittedStreamError",
		},
		{
			name: "batch8_33", pkg: "./internal/transcode", file: "internal/transcode/handlererrors.go",
			from:     "func (h *TranscodeHandler) writeDialectOrCommittedStreamError(\n\tr *http.Request,\n\tw http.ResponseWriter,\n\tclient ClientProtocol,\n\tapiErr CanonicalAPIError,\n) error {",
			to:       "func (h *TranscodeHandler) writeDialectOrCommittedStreamError(\n\tr *http.Request,\n\tw http.ResponseWriter,\n\tclient ClientProtocol,\n\tapiErr CanonicalAPIError,\n) error { return nil // MUTANT",
			detector: "__FULL_PACKAGE_SUITE__", detectorID: "writeDialectOrCommittedStreamError",
		},
		{
			name: "batch8_34", pkg: "./internal/transcode", file: "internal/transcode/handlerrequest.go",
			from:     "func sortedQueryNames(query url.Values) []string {",
			to:       "func sortedQueryNames(query url.Values) []string { return nil // MUTANT",
			detector: "__FULL_PACKAGE_SUITE__", detectorID: "sortedQueryNames",
		},
		{
			name: "batch8_35", pkg: "./internal/transcode", file: "internal/transcode/handlerrequest.go",
			from:     "func (h *TranscodeHandler) checkDecodedRequestSize(rendered []byte) error {",
			to:       "func (h *TranscodeHandler) checkDecodedRequestSize(rendered []byte) error { return nil // MUTANT",
			detector: "__FULL_PACKAGE_SUITE__", detectorID: "checkDecodedRequestSize",
		},
		{
			name: "batch8_36", pkg: "./internal/config", file: "internal/config/transcode.go",
			from:     "func validateMBFlag(name string, value int64, shift uint) error {",
			to:       "func validateMBFlag(name string, value int64, shift uint) error { return nil // MUTANT",
			detector: "__FULL_PACKAGE_SUITE__", detectorID: "validateMBFlag",
		},
		{
			name: "batch8_37", pkg: "./internal/config", file: "internal/config/transcode.go",
			from:     "func (p *Provider) resolveTranscode(modelTable []modelTableEntry) error {",
			to:       "func (p *Provider) resolveTranscode(modelTable []modelTableEntry) error { return nil // MUTANT",
			detector: "__FULL_PACKAGE_SUITE__", detectorID: "resolveTranscode",
		},
		{
			name: "batch9_0", pkg: "./internal/transcode", file: "internal/transcode/losses.go",
			from:     "func LossKeyDescription(feature Feature) string {",
			to:       "func LossKeyDescription(feature Feature) string { return \"\" // MUTANT",
			detector: "__FULL_PACKAGE_SUITE__", detectorID: "LossKeyDescription",
		},
		{
			name: "batch9_1", pkg: "./internal/transcode", file: "internal/transcode/losses.go",
			from:     "func RegisteredLossKeys() []Feature {",
			to:       "func RegisteredLossKeys() []Feature { return nil // MUTANT",
			detector: "__FULL_PACKAGE_SUITE__", detectorID: "RegisteredLossKeys",
		},
		{
			name: "batch9_2", pkg: "./internal/transcode", file: "internal/transcode/losses.go",
			from:     "func (p LossPolicy) Allows(feature Feature) bool {",
			to:       "func (p LossPolicy) Allows(feature Feature) bool { return false // MUTANT",
			detector: "__FULL_PACKAGE_SUITE__", detectorID: "Allows",
		},
		{
			name: "batch9_3", pkg: "./internal/transcode", file: "internal/transcode/losses.go",
			from:     "func (p LossPolicy) refusal(feature Feature, path string) error {",
			to:       "func (p LossPolicy) refusal(feature Feature, path string) error { return nil // MUTANT",
			detector: "__FULL_PACKAGE_SUITE__", detectorID: "refusal",
		},
		{
			name: "batch9_4", pkg: "./internal/transcode", file: "internal/transcode/losses.go",
			from:     "func (e *UnsupportedFeatureError) Error() string {",
			to:       "func (e *UnsupportedFeatureError) Error() string { return \"\" // MUTANT",
			detector: "__FULL_PACKAGE_SUITE__", detectorID: "Error",
		},
		{
			name: "batch9_5", pkg: "./internal/transcode", file: "internal/transcode/losses.go",
			from:     "func (r *ConversionReport) reserve() error {",
			to:       "func (r *ConversionReport) reserve() error { return nil // MUTANT",
			detector: "__FULL_PACKAGE_SUITE__", detectorID: "reserve",
		},
		{
			name: "batch9_6", pkg: "./internal/transcode", file: "internal/transcode/losses.go",
			from:     "func overflowDetail(dropped int) string {",
			to:       "func overflowDetail(dropped int) string { return \"\" // MUTANT",
			detector: "__FULL_PACKAGE_SUITE__", detectorID: "overflowDetail",
		},
		{
			name: "batch9_7", pkg: "./internal/transcode", file: "internal/transcode/losses.go",
			from:     "func (r *ConversionReport) Lose(\n\tpolicy LossPolicy,\n\tfeature Feature,\n\tpath string,\n\tdetail string,\n) error {",
			to:       "func (r *ConversionReport) Lose(\n\tpolicy LossPolicy,\n\tfeature Feature,\n\tpath string,\n\tdetail string,\n) error { return nil // MUTANT",
			detector: "__FULL_PACKAGE_SUITE__", detectorID: "Lose",
		},
		{
			name: "batch9_8", pkg: "./internal/transcode", file: "internal/transcode/losses.go",
			from:     "func (r *ConversionReport) Note(feature Feature, path string, detail string) error {",
			to:       "func (r *ConversionReport) Note(feature Feature, path string, detail string) error { return nil // MUTANT",
			detector: "__FULL_PACKAGE_SUITE__", detectorID: "Note",
		},
		{
			name: "batch9_9", pkg: "./internal/transcode", file: "internal/transcode/losses.go",
			from:     "func trimJSONSpace(data []byte) []byte {",
			to:       "func trimJSONSpace(data []byte) []byte { return nil // MUTANT",
			detector: "__FULL_PACKAGE_SUITE__", detectorID: "trimJSONSpace",
		},
		{
			name: "batch9_10", pkg: "./internal/proxy", file: "internal/proxy/options.go",
			from:     "func WithTranscodeMapping(mappings ...TranscodeMapping) *TranscodeOption {",
			to:       "func WithTranscodeMapping(mappings ...TranscodeMapping) *TranscodeOption { return nil // MUTANT",
			detector: "__FULL_PACKAGE_SUITE__", detectorID: "WithTranscodeMapping",
		},
		{
			name: "batch9_11", pkg: "./internal/proxy", file: "internal/proxy/options.go",
			from:     "func (o *TranscodeOption) applyProxyOption(cfg *proxyConfig) error {",
			to:       "func (o *TranscodeOption) applyProxyOption(cfg *proxyConfig) error { return nil // MUTANT",
			detector: "__FULL_PACKAGE_SUITE__", detectorID: "applyProxyOption",
		},
		{
			name: "batch9_12", pkg: "./internal/proxy", file: "internal/proxy/options.go",
			from:     "func WithOpencodePreset(preset transcode.OpencodePreset) *OpencodePresetOption {",
			to:       "func WithOpencodePreset(preset transcode.OpencodePreset) *OpencodePresetOption { return nil // MUTANT",
			detector: "__FULL_PACKAGE_SUITE__", detectorID: "WithOpencodePreset",
		},
		{
			name: "batch9_13", pkg: "./internal/proxy", file: "internal/proxy/options.go",
			from:     "func WithUpstream(u *url.URL) *UpstreamOption {",
			to:       "func WithUpstream(u *url.URL) *UpstreamOption { return nil // MUTANT",
			detector: "__FULL_PACKAGE_SUITE__", detectorID: "WithUpstream",
		},
		{
			name: "batch9_14", pkg: "./internal/proxy", file: "internal/proxy/options.go",
			from:     "func WithMatcher(m *route.Matcher) *MatcherOption {",
			to:       "func WithMatcher(m *route.Matcher) *MatcherOption { return nil // MUTANT",
			detector: "__FULL_PACKAGE_SUITE__", detectorID: "WithMatcher",
		},
		{
			name: "batch9_15", pkg: "./internal/proxy", file: "internal/proxy/options.go",
			from:     "func WithLimiter(l *queue.Limiter) *LimiterOption {",
			to:       "func WithLimiter(l *queue.Limiter) *LimiterOption { return nil // MUTANT",
			detector: "__FULL_PACKAGE_SUITE__", detectorID: "WithLimiter",
		},
		{
			name: "batch9_16", pkg: "./internal/proxy", file: "internal/proxy/options.go",
			from:     "func WithMetrics(m *metrics.Collector) *MetricsOption {",
			to:       "func WithMetrics(m *metrics.Collector) *MetricsOption { return nil // MUTANT",
			detector: "__FULL_PACKAGE_SUITE__", detectorID: "WithMetrics",
		},
		{
			name: "batch9_17", pkg: "./internal/proxy", file: "internal/proxy/options.go",
			from:     "func WithQueueTimeout(d time.Duration) *QueueTimeoutOption {",
			to:       "func WithQueueTimeout(d time.Duration) *QueueTimeoutOption { return nil // MUTANT",
			detector: "__FULL_PACKAGE_SUITE__", detectorID: "WithQueueTimeout",
		},
		{
			name: "batch9_18", pkg: "./internal/proxy", file: "internal/proxy/options.go",
			from:     "func WithQueueDepthLimit(n int) *QueueDepthLimitOption {",
			to:       "func WithQueueDepthLimit(n int) *QueueDepthLimitOption { return nil // MUTANT",
			detector: "__FULL_PACKAGE_SUITE__", detectorID: "WithQueueDepthLimit",
		},
		{
			name: "batch9_19", pkg: "./internal/proxy", file: "internal/proxy/options.go",
			from:     "func WithQueueComments(interval time.Duration) *QueueCommentsOption {",
			to:       "func WithQueueComments(interval time.Duration) *QueueCommentsOption { return nil // MUTANT",
			detector: "__FULL_PACKAGE_SUITE__", detectorID: "WithQueueComments",
		},
		{
			name: "batch9_20", pkg: "./internal/proxy", file: "internal/proxy/options.go",
			from:     "func WithGlobalLimiter(l *queue.Limiter) *GlobalLimiterOption {",
			to:       "func WithGlobalLimiter(l *queue.Limiter) *GlobalLimiterOption { return nil // MUTANT",
			detector: "__FULL_PACKAGE_SUITE__", detectorID: "WithGlobalLimiter",
		},
		{
			name: "batch9_21", pkg: "./internal/proxy", file: "internal/proxy/options.go",
			from:     "func WithRouteLimiters(m map[string]*queue.Limiter) *RouteLimitersOption {",
			to:       "func WithRouteLimiters(m map[string]*queue.Limiter) *RouteLimitersOption { return nil // MUTANT",
			detector: "__FULL_PACKAGE_SUITE__", detectorID: "WithRouteLimiters",
		},
		{
			name: "batch9_22", pkg: "./internal/proxy", file: "internal/proxy/options.go",
			from:     "func WithMaxRetries(n int) *MaxRetriesOption {",
			to:       "func WithMaxRetries(n int) *MaxRetriesOption { return nil // MUTANT",
			detector: "__FULL_PACKAGE_SUITE__", detectorID: "WithMaxRetries",
		},
		{
			name: "batch9_23", pkg: "./internal/proxy", file: "internal/proxy/options.go",
			from:     "func WithMaxBodyBytes(n int64) *MaxBodyBytesOption {",
			to:       "func WithMaxBodyBytes(n int64) *MaxBodyBytesOption { return nil // MUTANT",
			detector: "__FULL_PACKAGE_SUITE__", detectorID: "WithMaxBodyBytes",
		},
		{
			name: "batch9_24", pkg: "./internal/proxy", file: "internal/proxy/options.go",
			from:     "func WithRetryWaitMin(d time.Duration) *RetryWaitMinOption {",
			to:       "func WithRetryWaitMin(d time.Duration) *RetryWaitMinOption { return nil // MUTANT",
			detector: "__FULL_PACKAGE_SUITE__", detectorID: "WithRetryWaitMin",
		},
		{
			name: "batch9_25", pkg: "./internal/proxy", file: "internal/proxy/options.go",
			from:     "func WithRetryWaitMax(d time.Duration) *RetryWaitMaxOption {",
			to:       "func WithRetryWaitMax(d time.Duration) *RetryWaitMaxOption { return nil // MUTANT",
			detector: "__FULL_PACKAGE_SUITE__", detectorID: "WithRetryWaitMax",
		},
		{
			name: "batch9_26", pkg: "./internal/proxy", file: "internal/proxy/options.go",
			from:     "func WithTransport(t http.RoundTripper) *TransportOption {",
			to:       "func WithTransport(t http.RoundTripper) *TransportOption { return nil // MUTANT",
			detector: "__FULL_PACKAGE_SUITE__", detectorID: "WithTransport",
		},
		{
			name: "batch9_27", pkg: "./internal/proxy", file: "internal/proxy/options.go",
			from:     "func WithJournal(j *journal.Journal) *JournalOption {",
			to:       "func WithJournal(j *journal.Journal) *JournalOption { return nil // MUTANT",
			detector: "__FULL_PACKAGE_SUITE__", detectorID: "WithJournal",
		},
		{
			name: "batch9_28", pkg: "./internal/proxy", file: "internal/proxy/options.go",
			from:     "func WithBreaker(b *circuitbreaker.Breaker) *BreakerOption {",
			to:       "func WithBreaker(b *circuitbreaker.Breaker) *BreakerOption { return nil // MUTANT",
			detector: "__FULL_PACKAGE_SUITE__", detectorID: "WithBreaker",
		},
		{
			name: "batch9_29", pkg: "./internal/proxy", file: "internal/proxy/options.go",
			from:     "func WithRetryMinDelay(d time.Duration) *RetryMinDelayOption {",
			to:       "func WithRetryMinDelay(d time.Duration) *RetryMinDelayOption { return nil // MUTANT",
			detector: "__FULL_PACKAGE_SUITE__", detectorID: "WithRetryMinDelay",
		},
		{
			name: "batch9_30", pkg: "./internal/proxy", file: "internal/proxy/options.go",
			from:     "func WithCancelCooldown(d time.Duration) *CancelCooldownOption {",
			to:       "func WithCancelCooldown(d time.Duration) *CancelCooldownOption { return nil // MUTANT",
			detector: "__FULL_PACKAGE_SUITE__", detectorID: "WithCancelCooldown",
		},
		{
			name: "batch9_31", pkg: "./internal/proxy", file: "internal/proxy/options.go",
			from:     "func WithRetrySkipOn429(skip bool) *RetrySkipOn429Option {",
			to:       "func WithRetrySkipOn429(skip bool) *RetrySkipOn429Option { return nil // MUTANT",
			detector: "__FULL_PACKAGE_SUITE__", detectorID: "WithRetrySkipOn429",
		},
		{
			name: "batch9_32", pkg: "./internal/proxy", file: "internal/proxy/options.go",
			from:     "func WithFailureHold(d time.Duration) *FailureHoldOption {",
			to:       "func WithFailureHold(d time.Duration) *FailureHoldOption { return nil // MUTANT",
			detector: "__FULL_PACKAGE_SUITE__", detectorID: "WithFailureHold",
		},
		{
			name: "batch9_33", pkg: "./internal/proxy", file: "internal/proxy/options.go",
			from:     "func WithAdaptiveHeadroom(enabled bool) *AdaptiveHeadroomOption {",
			to:       "func WithAdaptiveHeadroom(enabled bool) *AdaptiveHeadroomOption { return nil // MUTANT",
			detector: "__FULL_PACKAGE_SUITE__", detectorID: "WithAdaptiveHeadroom",
		},
		{
			name: "batch9_34", pkg: "./internal/proxy", file: "internal/proxy/options.go",
			from:     "func WithAdaptiveHeadroomWindow(d time.Duration) *AdaptiveHeadroomWindowOption {",
			to:       "func WithAdaptiveHeadroomWindow(d time.Duration) *AdaptiveHeadroomWindowOption { return nil // MUTANT",
			detector: "__FULL_PACKAGE_SUITE__", detectorID: "WithAdaptiveHeadroomWindow",
		},
		{
			name: "batch9_35", pkg: "./internal/proxy", file: "internal/proxy/options.go",
			from:     "func WithLimitAll(enabled bool) *LimitAllOption {",
			to:       "func WithLimitAll(enabled bool) *LimitAllOption { return nil // MUTANT",
			detector: "__FULL_PACKAGE_SUITE__", detectorID: "WithLimitAll",
		},
		{
			name: "batch10_0", pkg: "./internal/transcode", file: "internal/transcode/catalog.go",
			from:     "func (h *CatalogHandler) validateQuery(shape CatalogShape, query map[string][]string) error {",
			to:       "func (h *CatalogHandler) validateQuery(shape CatalogShape, query map[string][]string) error { return nil // MUTANT",
			detector: "__FULL_PACKAGE_SUITE__", detectorID: "validateQuery",
		},
		{
			name: "batch10_1", pkg: "./internal/transcode", file: "internal/transcode/catalog.go",
			from:     "func validCatalogModel(model CatalogModel) bool {",
			to:       "func validCatalogModel(model CatalogModel) bool { return false // MUTANT",
			detector: "__FULL_PACKAGE_SUITE__", detectorID: "validCatalogModel",
		},
		{
			name: "batch10_2", pkg: "./internal/transcode", file: "internal/transcode/catalog.go",
			from:     "func ValidCatalogIdent(s string) bool {",
			to:       "func ValidCatalogIdent(s string) bool { return false // MUTANT",
			detector: "__FULL_PACKAGE_SUITE__", detectorID: "ValidCatalogIdent",
		},
		{
			name: "batch10_3", pkg: "./internal/transcode", file: "internal/transcode/catalog.go",
			from:     "func validCatalogSurrogate(s string) bool {",
			to:       "func validCatalogSurrogate(s string) bool { return false // MUTANT",
			detector: "__FULL_PACKAGE_SUITE__", detectorID: "validCatalogSurrogate",
		},
		{
			name: "batch10_4", pkg: "./internal/proxy", file: "internal/proxy/transcodedispatcher.go",
			from:     "func (d *multiTranscodeDispatcher) explicitDialects(model string) []transcode.NativeProtocol {",
			to:       "func (d *multiTranscodeDispatcher) explicitDialects(model string) []transcode.NativeProtocol { return nil // MUTANT",
			detector: "__FULL_PACKAGE_SUITE__", detectorID: "explicitDialects",
		},
		{
			name: "batch10_5", pkg: "./internal/proxy", file: "internal/proxy/transcodedispatcher.go",
			from:     "func joinDialects(dialects []transcode.NativeProtocol) string {",
			to:       "func joinDialects(dialects []transcode.NativeProtocol) string { return \"\" // MUTANT",
			detector: "__FULL_PACKAGE_SUITE__", detectorID: "joinDialects",
		},
		{
			name: "batch10_6", pkg: "./internal/proxy", file: "internal/proxy/transcodedispatcher.go",
			from:     "func (d *multiTranscodeDispatcher) nativeDialectRefusal(dialect transcode.NativeProtocol, clientModel string, sel targetSelection, miss nativeMissInfo, missed bool) string {",
			to:       "func (d *multiTranscodeDispatcher) nativeDialectRefusal(dialect transcode.NativeProtocol, clientModel string, sel targetSelection, miss nativeMissInfo, missed bool) string { return \"\" // MUTANT",
			detector: "__FULL_PACKAGE_SUITE__", detectorID: "nativeDialectRefusal",
		},
		{
			name: "batch10_7", pkg: "./internal/proxy", file: "internal/proxy/transcodedispatcher.go",
			from:     "func recorderFrom(w http.ResponseWriter) *statusRecorder {",
			to:       "func recorderFrom(w http.ResponseWriter) *statusRecorder { return nil // MUTANT",
			detector: "__FULL_PACKAGE_SUITE__", detectorID: "recorderFrom",
		},
		{
			name: "batch10_8", pkg: "./internal/config", file: "internal/config/transcodecli.go",
			from:     "func validClientQueryName(name string) error {",
			to:       "func validClientQueryName(name string) error { return nil // MUTANT",
			detector: "__FULL_PACKAGE_SUITE__", detectorID: "validClientQueryName",
		},
		{
			name: "batch10_9", pkg: "./internal/transcode", file: "internal/transcode/opencode.go",
			from:     "func (p OpencodePreset) userAgent() string {",
			to:       "func (p OpencodePreset) userAgent() string { return \"\" // MUTANT",
			detector: "__FULL_PACKAGE_SUITE__", detectorID: "userAgent",
		},
		{
			name: "batch10_10", pkg: "./internal/transcode", file: "internal/transcode/opencode.go",
			from:     "func (p OpencodePreset) client() string {",
			to:       "func (p OpencodePreset) client() string { return \"\" // MUTANT",
			detector: "__FULL_PACKAGE_SUITE__", detectorID: "client",
		},
		{
			name: "batch10_11", pkg: "./internal/transcode", file: "internal/transcode/opencode.go",
			from:     "func (p OpencodePreset) ResolveSession(in http.Header, fallback string) string {",
			to:       "func (p OpencodePreset) ResolveSession(in http.Header, fallback string) string { return \"\" // MUTANT",
			detector: "__FULL_PACKAGE_SUITE__", detectorID: "ResolveSession",
		},
		{
			name: "batch10_12", pkg: "./internal/transcode", file: "internal/transcode/opencode.go",
			from:     "func foreignClientHeader(name string) bool {",
			to:       "func foreignClientHeader(name string) bool { return false // MUTANT",
			detector: "__FULL_PACKAGE_SUITE__", detectorID: "foreignClientHeader",
		},
		{
			name: "batch10_13", pkg: "./internal/transcode", file: "internal/transcode/opencode.go",
			from:     "func DeriveConversationKey(provider, model, firstUserText string) string {",
			to:       "func DeriveConversationKey(provider, model, firstUserText string) string { return \"\" // MUTANT",
			detector: "__FULL_PACKAGE_SUITE__", detectorID: "DeriveConversationKey",
		},
		{
			name: "batch10_14", pkg: "./internal/transcode", file: "internal/transcode/opencode.go",
			from:     "func DeriveClientKey(provider, remoteAddr string) string {",
			to:       "func DeriveClientKey(provider, remoteAddr string) string { return \"\" // MUTANT",
			detector: "__FULL_PACKAGE_SUITE__", detectorID: "DeriveClientKey",
		},
		{
			name: "batch10_15", pkg: "./internal/transcode", file: "internal/transcode/opencode.go",
			from:     "func deriveSessionKey(parts ...string) string {",
			to:       "func deriveSessionKey(parts ...string) string { return \"\" // MUTANT",
			detector: "__FULL_PACKAGE_SUITE__", detectorID: "deriveSessionKey",
		},
		{
			name: "batch10_16", pkg: "./internal/transcode", file: "internal/transcode/opencode.go",
			from:     "func FirstUserText(protocol NativeProtocol, body []byte) string {",
			to:       "func FirstUserText(protocol NativeProtocol, body []byte) string { return \"\" // MUTANT",
			detector: "__FULL_PACKAGE_SUITE__", detectorID: "FirstUserText",
		},
		{
			name: "batch10_17", pkg: "./internal/transcode", file: "internal/transcode/opencode.go",
			from:     "func firstGeminiUserText(contents []json.RawMessage) string {",
			to:       "func firstGeminiUserText(contents []json.RawMessage) string { return \"\" // MUTANT",
			detector: "__FULL_PACKAGE_SUITE__", detectorID: "firstGeminiUserText",
		},
		{
			name: "batch10_18", pkg: "./internal/transcode", file: "internal/transcode/opencode.go",
			from:     "func firstChatUserText(messages []json.RawMessage) string {",
			to:       "func firstChatUserText(messages []json.RawMessage) string { return \"\" // MUTANT",
			detector: "__FULL_PACKAGE_SUITE__", detectorID: "firstChatUserText",
		},
		{
			name: "batch10_19", pkg: "./internal/transcode", file: "internal/transcode/opencode.go",
			from:     "func firstResponsesUserText(input json.RawMessage) string {",
			to:       "func firstResponsesUserText(input json.RawMessage) string { return \"\" // MUTANT",
			detector: "__FULL_PACKAGE_SUITE__", detectorID: "firstResponsesUserText",
		},
		{
			name: "batch10_20", pkg: "./internal/transcode", file: "internal/transcode/opencode.go",
			from:     "func firstStringOrTextParts(content json.RawMessage, acceptedTypes ...string) string {",
			to:       "func firstStringOrTextParts(content json.RawMessage, acceptedTypes ...string) string { return \"\" // MUTANT",
			detector: "__FULL_PACKAGE_SUITE__", detectorID: "firstStringOrTextParts",
		},
		{
			name: "batch10_21", pkg: "./internal/transcode", file: "internal/transcode/opencode.go",
			from:     "func truncateRunes(s string, n int) string {",
			to:       "func truncateRunes(s string, n int) string { return \"\" // MUTANT",
			detector: "__FULL_PACKAGE_SUITE__", detectorID: "truncateRunes",
		},
		{
			name: "batch10_22", pkg: "./internal/config", file: "internal/config/config.go",
			from:     "func (s Scope) String() string {",
			to:       "func (s Scope) String() string { return \"\" // MUTANT",
			detector: "__FULL_PACKAGE_SUITE__", detectorID: "String",
		},
		{
			name: "batch10_23", pkg: "./internal/config", file: "internal/config/config.go",
			from:     "func (p *Provider) TranscodeMappings() []proxy.TranscodeMapping {",
			to:       "func (p *Provider) TranscodeMappings() []proxy.TranscodeMapping { return nil // MUTANT",
			detector: "__FULL_PACKAGE_SUITE__", detectorID: "TranscodeMappings",
		},
		{
			name: "batch10_24", pkg: "./internal/config", file: "internal/config/config.go",
			from:     "func (p *Provider) NativeRoutes() []proxy.NativeRoute {",
			to:       "func (p *Provider) NativeRoutes() []proxy.NativeRoute { return nil // MUTANT",
			detector: "__FULL_PACKAGE_SUITE__", detectorID: "NativeRoutes",
		},
		{
			name: "batch10_25", pkg: "./internal/config", file: "internal/config/config.go",
			from:     "func (p *Provider) Patterns() []route.Pattern {",
			to:       "func (p *Provider) Patterns() []route.Pattern { return nil // MUTANT",
			detector: "__FULL_PACKAGE_SUITE__", detectorID: "Patterns",
		},
		{
			name: "batch10_26", pkg: "./internal/config", file: "internal/config/config.go",
			from:     "func (p *Provider) RouteLimiters() map[string]*queue.Limiter {",
			to:       "func (p *Provider) RouteLimiters() map[string]*queue.Limiter { return nil // MUTANT",
			detector: "__FULL_PACKAGE_SUITE__", detectorID: "RouteLimiters",
		},
		{
			name: "batch10_27", pkg: "./internal/config", file: "internal/config/config.go",
			from:     "func (c *Config) ResolveAndValidate() error {",
			to:       "func (c *Config) ResolveAndValidate() error { return nil // MUTANT",
			detector: "__FULL_PACKAGE_SUITE__", detectorID: "ResolveAndValidate",
		},
		{
			name: "batch10_28", pkg: "./internal/config", file: "internal/config/config.go",
			from:     "func (c *Config) resolveAndValidate() error {",
			to:       "func (c *Config) resolveAndValidate() error { return nil // MUTANT",
			detector: "__FULL_PACKAGE_SUITE__", detectorID: "resolveAndValidate",
		},
		{
			name: "batch10_29", pkg: "./internal/config", file: "internal/config/config.go",
			from:     "func (p *Provider) EffectiveName() string {",
			to:       "func (p *Provider) EffectiveName() string { return \"\" // MUTANT",
			detector: "__FULL_PACKAGE_SUITE__", detectorID: "EffectiveName",
		},
		{
			name: "batch10_30", pkg: "./internal/config", file: "internal/config/config.go",
			from:     "func effectiveName(p *Provider) string {",
			to:       "func effectiveName(p *Provider) string { return \"\" // MUTANT",
			detector: "__FULL_PACKAGE_SUITE__", detectorID: "effectiveName",
		},
		{
			name: "batch10_31", pkg: "./internal/config", file: "internal/config/config.go",
			from:     "func validateMulti(providers []*Provider) error {",
			to:       "func validateMulti(providers []*Provider) error { return nil // MUTANT",
			detector: "__FULL_PACKAGE_SUITE__", detectorID: "validateMulti",
		},
		{
			name: "batch10_32", pkg: "./internal/config", file: "internal/config/config.go",
			from:     "func (p *Provider) resolve(index int, multi bool, modelTable []modelTableEntry) error {",
			to:       "func (p *Provider) resolve(index int, multi bool, modelTable []modelTableEntry) error { return nil // MUTANT",
			detector: "__FULL_PACKAGE_SUITE__", detectorID: "resolve",
		},
		{
			name: "batch10_33", pkg: "./internal/config", file: "internal/config/config.go",
			from:     "func (s *Server) resolveRC() error {",
			to:       "func (s *Server) resolveRC() error { return nil // MUTANT",
			detector: "__FULL_PACKAGE_SUITE__", detectorID: "resolveRC",
		},
		{
			name: "batch10_34", pkg: "./internal/transcode", file: "internal/transcode/continuity.go",
			from:     "func NewContinuityStore(config ContinuityConfig) *ContinuityStore {",
			to:       "func NewContinuityStore(config ContinuityConfig) *ContinuityStore { return nil // MUTANT",
			detector: "__FULL_PACKAGE_SUITE__", detectorID: "NewContinuityStore",
		},
		{
			name: "batch10_35", pkg: "./internal/transcode", file: "internal/transcode/continuity.go",
			from:     "func continuityKey(mappingKey, responseID string) string {",
			to:       "func continuityKey(mappingKey, responseID string) string { return \"\" // MUTANT",
			detector: "__FULL_PACKAGE_SUITE__", detectorID: "continuityKey",
		},
		{
			name: "batch10_36", pkg: "./internal/transcode", file: "internal/transcode/continuity.go",
			from:     "func (s *ContinuityStore) RecordEvicted(mappingKey, responseID string, turns []CanonicalTurn, depth int, storeFalse bool) int {",
			to:       "func (s *ContinuityStore) RecordEvicted(mappingKey, responseID string, turns []CanonicalTurn, depth int, storeFalse bool) int { return 0 // MUTANT",
			detector: "__FULL_PACKAGE_SUITE__", detectorID: "RecordEvicted",
		},
		{
			name: "batch10_37", pkg: "./internal/transcode", file: "internal/transcode/continuity.go",
			from:     "func (s *ContinuityStore) evictLocked() int {",
			to:       "func (s *ContinuityStore) evictLocked() int { return 0 // MUTANT",
			detector: "__FULL_PACKAGE_SUITE__", detectorID: "evictLocked",
		},
		{
			name: "batch10_38", pkg: "./internal/transcode", file: "internal/transcode/continuity.go",
			from:     "func (s *ContinuityStore) Len() int {",
			to:       "func (s *ContinuityStore) Len() int { return 0 // MUTANT",
			detector: "__FULL_PACKAGE_SUITE__", detectorID: "Len",
		},
		{
			name: "batch10_39", pkg: "./internal/transcode", file: "internal/transcode/continuity.go",
			from:     "func continuityNote(report *ConversionReport, depth int, responseID string) error {",
			to:       "func continuityNote(report *ConversionReport, depth int, responseID string) error { return nil // MUTANT",
			detector: "__FULL_PACKAGE_SUITE__", detectorID: "continuityNote",
		},
		{
			name: "batch10_40", pkg: "./internal/transcode", file: "internal/transcode/anthropicresponsesparts.go",
			from:     "func (s *anthropicResponsesStreamState) gateEnvelopePhases(\n\tenvelope ResponseEnvelope,\n) error {",
			to:       "func (s *anthropicResponsesStreamState) gateEnvelopePhases(\n\tenvelope ResponseEnvelope,\n) error { return nil // MUTANT",
			detector: "__FULL_PACKAGE_SUITE__", detectorID: "gateEnvelopePhases",
		},
		{
			name: "batch10_41", pkg: "./internal/transcode", file: "internal/transcode/anthropicresponsesparts.go",
			from:     "func (s *anthropicResponsesStreamState) loseControlsOnce(\n\tenvelope ResponseEnvelope,\n) error {",
			to:       "func (s *anthropicResponsesStreamState) loseControlsOnce(\n\tenvelope ResponseEnvelope,\n) error { return nil // MUTANT",
			detector: "__FULL_PACKAGE_SUITE__", detectorID: "loseControlsOnce",
		},
		{
			name: "batch10_42", pkg: "./internal/transcode", file: "internal/transcode/anthropicresponsesparts.go",
			from:     "func (s *anthropicResponsesStreamState) losePhaseOnce(\n\tmessage *ResponsesOutputMessage,\n) error {",
			to:       "func (s *anthropicResponsesStreamState) losePhaseOnce(\n\tmessage *ResponsesOutputMessage,\n) error { return nil // MUTANT",
			detector: "__FULL_PACKAGE_SUITE__", detectorID: "losePhaseOnce",
		},
		{
			name: "batch10_43", pkg: "./internal/transcode", file: "internal/transcode/anthropicresponsesparts.go",
			from:     "func (s *anthropicResponsesStreamState) loseReasoningOnce() error {",
			to:       "func (s *anthropicResponsesStreamState) loseReasoningOnce() error { return nil // MUTANT",
			detector: "__FULL_PACKAGE_SUITE__", detectorID: "loseReasoningOnce",
		},
		{
			name: "batch11_0", pkg: "./internal/transcode", file: "internal/transcode/messagesrequest.go",
			from:     "func renderMessagesTurns(\n\trequest CanonicalRequest,\n\tcontext *ExchangeContext,\n\tout *anthropicmessages.Request,\n\treport *ConversionReport,\n) error {",
			to:       "func renderMessagesTurns(\n\trequest CanonicalRequest,\n\tcontext *ExchangeContext,\n\tout *anthropicmessages.Request,\n\treport *ConversionReport,\n) error { return nil // MUTANT",
			detector: "__FULL_PACKAGE_SUITE__", detectorID: "renderMessagesTurns",
		},
		{
			name: "batch11_1", pkg: "./internal/transcode", file: "internal/transcode/messagesrequest.go",
			from:     "func renderMessagesTools(\n\trequest CanonicalRequest,\n\tcontext *ExchangeContext,\n\tout *anthropicmessages.Request,\n\treport *ConversionReport,\n) error {",
			to:       "func renderMessagesTools(\n\trequest CanonicalRequest,\n\tcontext *ExchangeContext,\n\tout *anthropicmessages.Request,\n\treport *ConversionReport,\n) error { return nil // MUTANT",
			detector: "__FULL_PACKAGE_SUITE__", detectorID: "renderMessagesTools",
		},
		{
			name: "batch11_2", pkg: "./internal/transcode", file: "internal/transcode/handlerresponse.go",
			from:     "func conversionProvenance(err error) ExchangeProvenance {",
			to:       "func conversionProvenance(err error) ExchangeProvenance { return 0 // MUTANT",
			detector: "__FULL_PACKAGE_SUITE__", detectorID: "conversionProvenance",
		},
		{
			name: "batch11_3", pkg: "./internal/transcode", file: "internal/transcode/handlerresponse.go",
			from:     "func isAllowedResponseHeader(name string) bool {",
			to:       "func isAllowedResponseHeader(name string) bool { return false // MUTANT",
			detector: "__FULL_PACKAGE_SUITE__", detectorID: "isAllowedResponseHeader",
		},
		{
			name: "batch11_4", pkg: "./internal/transcode", file: "internal/transcode/handlerresponse.go",
			from:     "func isEventStream(resp *http.Response) bool {",
			to:       "func isEventStream(resp *http.Response) bool { return false // MUTANT",
			detector: "__FULL_PACKAGE_SUITE__", detectorID: "isEventStream",
		},
		{
			name: "batch11_5", pkg: "./internal/transcode", file: "internal/transcode/handlerresponse.go",
			from:     "func isJSON(resp *http.Response) bool {",
			to:       "func isJSON(resp *http.Response) bool { return false // MUTANT",
			detector: "__FULL_PACKAGE_SUITE__", detectorID: "isJSON",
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
		if strings.Contains(filepath.ToSlash(src), "/") {
			src = filepath.Join(root, src)
		} else {
			src = filepath.Join(root, "internal/transcode", src)
		}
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
	args := []string{"test", "-overlay", overlayPath, pkg, "-count=1"}
	if m.detector != "__FULL_PACKAGE_SUITE__" {
		args = append(args, "-run", "^"+m.detector+"$")
	}
	cmd := exec.CommandContext(ctx, "go", args...)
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
