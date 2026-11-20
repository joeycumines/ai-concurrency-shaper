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
	src := filepath.Join(root, "internal/transcode", m.file)
	original, err := os.ReadFile(src)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(original), m.from) {
		t.Fatalf("mutation %s target not found in %s", m.name, m.file)
	}
	dir := t.TempDir()
	mutated := filepath.Join(dir, m.file)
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
	cmd := exec.CommandContext(ctx, "go", "test", "-overlay", overlayPath, "./internal/transcode", "-run", "^"+m.detector+"$", "-count=1")
	cmd.Dir = root
	out, err := cmd.CombinedOutput()
	if err != nil && (strings.Contains(string(out), "build failed") || strings.Contains(string(out), "overlay")) {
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
