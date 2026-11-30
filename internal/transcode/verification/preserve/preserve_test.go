package preserve

import (
	"slices"
	"testing"
)

func hasRule(findings []Finding, rule string) bool {
	return slices.ContainsFunc(findings, func(f Finding) bool { return f.Rule == rule })
}

func TestPlantedFaultsCaughtByNamedRules(t *testing.T) {
	cases := []struct {
		name      string
		srcD      Dialect
		dstD      Dialect
		src       string
		dst       string
		report    []ReportEntry
		wantRule  string
		wantKind  Kind
	}{
		{
			name:     "dropped is_error without report",
			srcD:     DialectMessages,
			dstD:     DialectChat,
			src:      `{"model":"m","max_tokens":32,"messages":[{"role":"user","content":[{"type":"tool_result","tool_use_id":"c1","is_error":true,"content":"boom"}]}]}`,
			dst:      `{"model":"m","max_completion_tokens":32,"messages":[{"role":"tool","tool_call_id":"c1","content":"boom"}]}`,
			wantRule: "R01_DROPPED_IS_ERROR",
			wantKind: KindUnreportedChange,
		},
		{
			name:     "dropped functionResponse id",
			srcD:     DialectGemini,
			dstD:     DialectChat,
			src:      `{"contents":[{"role":"user","parts":[{"functionResponse":{"id":"fc_1","name":"f","response":{"output":"ok"}}}]}]}`,
			dst:      `{"model":"m","messages":[{"role":"tool","tool_call_id":"wrong_id","content":"ok"}]}`,
			wantRule: "R02_DROPPED_CALL_ID",
			wantKind: KindUnreportedChange,
		},
		{
			name:     "weakened forced tool choice",
			srcD:     DialectMessages,
			dstD:     DialectChat,
			src:      `{"model":"m","max_tokens":32,"tool_choice":{"type":"tool","name":"lookup"},"tools":[{"name":"lookup","input_schema":{"type":"object"}}],"messages":[{"role":"user","content":"hi"}]}`,
			dst:      `{"model":"m","max_completion_tokens":32,"tool_choice":"auto","tools":[{"type":"function","function":{"name":"lookup"}}],"messages":[{"role":"user","content":"hi"}]}`,
			wantRule: "R03_WEAKENED_TOOL_CHOICE",
			wantKind: KindUnreportedChange,
		},
		{
			name:     "dropped stop sequences on chat is avoidable loss",
			srcD:     DialectMessages,
			dstD:     DialectChat,
			src:      `{"model":"m","max_tokens":32,"stop_sequences":["END"],"messages":[{"role":"user","content":"hi"}]}`,
			dst:      `{"model":"m","max_completion_tokens":32,"messages":[{"role":"user","content":"hi"}]}`,
			wantRule: "R05_DROPPED_STOP_SEQUENCES",
			wantKind: KindAvoidableLoss,
		},
		{
			name:     "raised max_tokens",
			srcD:     DialectMessages,
			dstD:     DialectChat,
			src:      `{"model":"m","max_tokens":32,"messages":[{"role":"user","content":"hi"}]}`,
			dst:      `{"model":"m","max_completion_tokens":4096,"messages":[{"role":"user","content":"hi"}]}`,
			wantRule: "R06_RAISED_MAX_TOKENS",
			wantKind: KindUnreportedChange,
		},
		{
			name:     "dropped trailing user text",
			srcD:     DialectMessages,
			dstD:     DialectChat,
			src:      `{"model":"m","max_tokens":32,"messages":[{"role":"user","content":"first"},{"role":"assistant","content":"ok"},{"role":"user","content":"final-instruction"}]}`,
			dst:      `{"model":"m","max_completion_tokens":32,"messages":[{"role":"user","content":"first"},{"role":"assistant","content":"ok"}]}`,
			wantRule: "R07_DROPPED_TRAILING_USER_TEXT",
			wantKind: KindUnreportedChange,
		},
		{
			name:     "deleted mid-conversation system text",
			srcD:     DialectChat,
			dstD:     DialectResponses,
			src:      `{"model":"m","messages":[{"role":"user","content":"hi"},{"role":"system","content":"stay safe"},{"role":"user","content":"go"}]}`,
			dst:      `{"model":"m","input":[{"role":"user","content":[{"type":"input_text","text":"hi"}]},{"role":"user","content":[{"type":"input_text","text":"go"}]}]}`,
			wantRule: "R08_SYSTEM_LOST_OR_DEMOTED",
			wantKind: KindUnreportedChange,
		},
		{
			name:     "dropped redacted thinking without report",
			srcD:     DialectMessages,
			dstD:     DialectChat,
			src:      `{"model":"m","max_tokens":32,"messages":[{"role":"user","content":"hi"},{"role":"assistant","content":[{"type":"redacted_thinking","data":"abc"},{"type":"text","text":"ok"}]},{"role":"user","content":"next"}]}`,
			dst:      `{"model":"m","max_completion_tokens":32,"messages":[{"role":"user","content":"hi"},{"role":"assistant","content":"ok"},{"role":"user","content":"next"}]}`,
			wantRule: "R09_THINKING_DROPPED",
			wantKind: KindUnreportedChange,
		},
		{
			name:     "false confession on stop_sequences",
			srcD:     DialectMessages,
			dstD:     DialectResponses,
			src:      `{"model":"m","max_tokens":32,"messages":[{"role":"user","content":"hi"}]}`,
			dst:      `{"model":"m","max_output_tokens":32,"input":[{"role":"user","content":[{"type":"input_text","text":"hi"}]}]}`,
			report:   []ReportEntry{{Feature: "stop_sequences", Path: "stop_sequences"}},
			wantRule: "R14_FALSE_CONFESSION",
			wantKind: KindFalseConfession,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			findings, err := CheckRequest(tc.srcD, tc.dstD, []byte(tc.src), []byte(tc.dst), tc.report)
			if err != nil {
				t.Fatal(err)
			}
			if !hasRule(findings, tc.wantRule) {
				t.Fatalf("expected rule %s, got %+v", tc.wantRule, findings)
			}
			for _, f := range findings {
				if f.Rule == tc.wantRule && f.Kind != tc.wantKind {
					t.Fatalf("rule %s kind = %s, want %s", f.Rule, f.Kind, tc.wantKind)
				}
			}
		})
	}
}

func TestPerturbationDetectsInsensitiveLeafAndOrderSwap(t *testing.T) {
	src := []byte(`{"model":"m","user_tag":"secret","items":["first","second"]}`)
	// A buggy converter that ignores user_tag and sorts items.
	buggy := func(in []byte) ([]byte, []ReportEntry, error) {
		return []byte(`{"items":["first","second"]}`), nil, nil
	}
	obs, err := CheckLeafObservability(src, buggy)
	if err != nil {
		t.Fatal(err)
	}
	if !hasRule(obs, "P01_LEAF_OBSERVABILITY") {
		t.Fatalf("expected insensitive leaf finding, got %+v", obs)
	}
	ord, err := CheckSiblingOrder(src, buggy)
	if err != nil {
		t.Fatal(err)
	}
	if !hasRule(ord, "P02_SIBLING_ORDER") {
		t.Fatalf("expected order-insensitive finding, got %+v", ord)
	}
	prov, err := CheckLeafProvenance(src, []byte(`{"invented":"out-of-nowhere"}`), map[string]string{"auto": "ok"})
	if err != nil {
		t.Fatal(err)
	}
	if !hasRule(prov, "P03_LEAF_PROVENANCE") {
		t.Fatalf("expected unproven leaf finding, got %+v", prov)
	}
}
