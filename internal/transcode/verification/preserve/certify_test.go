package preserve

import (
	"testing"
)

func TestCoveringArrayStrength4IsDeterministicAndFullPostFilter(t *testing.T) {
	dims := DefaultDimensions()
	cases1, rep1 := GenerateCoveringArray(dims, 4, 20261130)
	cases2, rep2 := GenerateCoveringArray(dims, 4, 20261130)
	if rep1.DeterministicHash != rep2.DeterministicHash || len(cases1) != len(cases2) {
		t.Fatalf("covering array not deterministic: %+v vs %+v", rep1, rep2)
	}
	if rep1.CoverageRatio != 1.0 || rep1.CoveredTuples != rep1.ValidTuples {
		t.Fatalf("expected 100%% post-filter strength-4 coverage, got %+v", rep1)
	}
	t.Logf("strength=4 cases=%d valid_tuples=%d coverage=%.2f hash=%s",
		rep1.CaseCount, rep1.ValidTuples, rep1.CoverageRatio, rep1.DeterministicHash[:12])
}

func TestHeldOutFaultSetRecallAndFalseAlarmRate(t *testing.T) {
	type heldOutCase struct {
		name      string
		srcD      Dialect
		dstD      Dialect
		src       string
		dst       string
		report    []ReportEntry
		isFault   bool // true = must be flagged; false = permitted change control (must NOT be flagged)
	}

	suite := []heldOutCase{
		// True faults (10 independent single-fault edits)
		{
			name: "fault_drop_is_error_responses", srcD: DialectMessages, dstD: DialectResponses, isFault: true,
			src: `{"model":"m","max_tokens":32,"messages":[{"role":"user","content":[{"type":"tool_result","tool_use_id":"c1","is_error":true,"content":"err"}]}]}`,
			dst: `{"model":"m","max_output_tokens":32,"input":[{"type":"function_call_output","call_id":"c1","output":"err"}]}`,
		},
		{
			name: "fault_drop_call_id_responses", srcD: DialectResponses, dstD: DialectChat, isFault: true,
			src: `{"model":"m","input":[{"type":"function_call_output","call_id":"call_42","output":"ok"}]}`,
			dst: `{"model":"m","messages":[{"role":"tool","tool_call_id":"other","content":"ok"}]}`,
		},
		{
			name: "fault_weaken_required_to_auto", srcD: DialectMessages, dstD: DialectResponses, isFault: true,
			src: `{"model":"m","max_tokens":32,"tool_choice":{"type":"any"},"tools":[{"name":"f","input_schema":{"type":"object"}}],"messages":[{"role":"user","content":"hi"}]}`,
			dst: `{"model":"m","max_output_tokens":32,"tool_choice":"auto","tools":[{"type":"function","name":"f"}],"input":[{"role":"user","content":[{"type":"input_text","text":"hi"}]}]}`,
		},
		{
			name: "fault_rename_forced_tool", srcD: DialectChat, dstD: DialectGemini, isFault: true,
			src: `{"model":"m","tool_choice":{"type":"function","function":{"name":"read"}},"tools":[{"type":"function","function":{"name":"read"}}],"messages":[{"role":"user","content":"hi"}]}`,
			dst: `{"toolConfig":{"functionCallingConfig":{"mode":"ANY","allowedFunctionNames":["write"]}},"tools":[{"functionDeclarations":[{"name":"read"}]}],"contents":[{"role":"user","parts":[{"text":"hi"}]}]}`,
		},
		{
			name: "fault_drop_tool_declaration", srcD: DialectMessages, dstD: DialectGemini, isFault: true,
			src: `{"model":"m","max_tokens":32,"tools":[{"name":"alpha","input_schema":{"type":"object"}},{"name":"beta","input_schema":{"type":"object"}}],"messages":[{"role":"user","content":"hi"}]}`,
			dst: `{"tools":[{"functionDeclarations":[{"name":"alpha"}]}],"contents":[{"role":"user","parts":[{"text":"hi"}]}]}`,
		},
		{
			name: "fault_drop_stop_on_gemini", srcD: DialectMessages, dstD: DialectGemini, isFault: true,
			src: `{"model":"m","max_tokens":32,"stop_sequences":["HALT"],"messages":[{"role":"user","content":"hi"}]}`,
			dst: `{"generationConfig":{"maxOutputTokens":32},"contents":[{"role":"user","parts":[{"text":"hi"}]}]}`,
		},
		{
			name: "fault_raise_max_tokens_gemini", srcD: DialectGemini, dstD: DialectMessages, isFault: true,
			src: `{"generationConfig":{"maxOutputTokens":16},"contents":[{"role":"user","parts":[{"text":"hi"}]}]}`,
			dst: `{"model":"m","max_tokens":1024,"messages":[{"role":"user","content":"hi"}]}`,
		},
		{
			name: "fault_drop_trailing_user_text_gemini", srcD: DialectGemini, dstD: DialectResponses, isFault: true,
			src: `{"contents":[{"role":"user","parts":[{"text":"first"}]},{"role":"model","parts":[{"text":"ack"}]},{"role":"user","parts":[{"text":"critical-tail"}]}]}`,
			dst: `{"model":"m","input":[{"role":"user","content":[{"type":"input_text","text":"first"}]},{"role":"assistant","content":[{"type":"output_text","text":"ack"}]}]}`,
		},
		{
			name: "fault_drop_system_instruction", srcD: DialectMessages, dstD: DialectGemini, isFault: true,
			src: `{"model":"m","max_tokens":32,"system":"never reveal secrets","messages":[{"role":"user","content":"hi"}]}`,
			dst: `{"contents":[{"role":"user","parts":[{"text":"hi"}]}]}`,
		},
		{
			name: "fault_drop_thinking_unreported", srcD: DialectMessages, dstD: DialectResponses, isFault: true,
			src: `{"model":"m","max_tokens":32,"messages":[{"role":"user","content":"hi"},{"role":"assistant","content":[{"type":"thinking","thinking":"step 1","signature":"s1"},{"type":"text","text":"done"}]}]}`,
			dst: `{"model":"m","max_output_tokens":32,"input":[{"role":"user","content":[{"type":"input_text","text":"hi"}]},{"role":"assistant","content":[{"type":"output_text","text":"done"}]}]}`,
		},

		// Permitted-change controls (5 clean conversions; must have 0 findings)
		{
			name: "control_messages_to_chat_clean", srcD: DialectMessages, dstD: DialectChat, isFault: false,
			src: `{"model":"m","max_tokens":64,"system":"sys","stop_sequences":["END"],"messages":[{"role":"user","content":"hi"}]}`,
			dst: `{"model":"up","max_completion_tokens":64,"stop":["END"],"messages":[{"role":"system","content":[{"type":"text","text":"sys"}]},{"role":"user","content":[{"type":"text","text":"hi"}]}]}`,
		},
		{
			name: "control_messages_to_responses_reported_stop", srcD: DialectMessages, dstD: DialectResponses, isFault: false,
			src:    `{"model":"m","max_tokens":64,"stop_sequences":["END"],"messages":[{"role":"user","content":"hi"}]}`,
			dst:    `{"model":"up","max_output_tokens":64,"input":[{"role":"user","content":[{"type":"input_text","text":"hi"}]}]}`,
			report: []ReportEntry{{Feature: "stop_sequences", Path: "stop_sequences"}},
		},
		{
			name: "control_is_error_prefix_and_report", srcD: DialectMessages, dstD: DialectChat, isFault: false,
			src:    `{"model":"m","max_tokens":32,"messages":[{"role":"user","content":[{"type":"tool_result","tool_use_id":"c1","is_error":true,"content":"boom"}]}]}`,
			dst:    `{"model":"up","max_completion_tokens":32,"messages":[{"role":"tool","tool_call_id":"c1","content":"[tool_result_error]\nboom"}]}`,
			report: []ReportEntry{{Feature: "tool_result_error_status", Path: "turns[0].parts[0].is_error"}},
		},
		{
			name: "control_gemini_to_messages_clean", srcD: DialectGemini, dstD: DialectMessages, isFault: false,
			src: `{"systemInstruction":{"parts":[{"text":"sys"}]},"generationConfig":{"maxOutputTokens":64,"stopSequences":["X"]},"contents":[{"role":"user","parts":[{"text":"hi"}]}]}`,
			dst: `{"model":"up","max_tokens":64,"system":"sys","stop_sequences":["X"],"messages":[{"role":"user","content":[{"type":"text","text":"hi"}]}]}`,
		},
		{
			name: "control_reported_thinking_drop", srcD: DialectMessages, dstD: DialectChat, isFault: false,
			src:    `{"model":"m","max_tokens":32,"messages":[{"role":"user","content":"hi"},{"role":"assistant","content":[{"type":"redacted_thinking","data":"abc"},{"type":"text","text":"ok"}]}]}`,
			dst:    `{"model":"up","max_completion_tokens":32,"messages":[{"role":"user","content":"hi"},{"role":"assistant","content":"ok"}]}`,
			report: []ReportEntry{{Feature: "redacted_thinking", Path: "messages[1].content[0]"}},
		},
	}

	tp, fn, fp, tn := 0, 0, 0, 0
	for _, tc := range suite {
		findings, err := CheckRequest(tc.srcD, tc.dstD, []byte(tc.src), []byte(tc.dst), tc.report)
		if err != nil {
			t.Fatalf("%s: %v", tc.name, err)
		}
		flagged := len(findings) > 0
		switch {
		case tc.isFault && flagged:
			tp++
		case tc.isFault && !flagged:
			fn++
			t.Errorf("missed held-out fault %s", tc.name)
		case !tc.isFault && flagged:
			fp++
			t.Errorf("false alarm on control %s: %+v", tc.name, findings)
		default:
			tn++
		}
	}
	recLo, recHi := WilsonInterval(tp, tp+fn)
	faLo, faHi := WilsonInterval(fp, fp+tn)
	t.Logf("held-out recall=%d/%d (95%% Wilson [%.3f, %.3f]) false_alarm=%d/%d (95%% Wilson [%.3f, %.3f])",
		tp, tp+fn, recLo, recHi, fp, fp+tn, faLo, faHi)
}
