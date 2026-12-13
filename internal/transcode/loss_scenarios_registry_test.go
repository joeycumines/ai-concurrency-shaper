package transcode

import (
	"slices"
	"testing"
)

// lossScenariosReachable aggregates the per-area loss-key reachability
// scenarios. The gemini_* keys are covered by loss_scenarios_gemini_test.go,
// which lands together with the Gemini conversion directions.
func lossScenariosReachable(t *testing.T) []lossScenario {
	return slices.Concat(
		lossScenariosRequestConversion(t),
		lossScenariosMessagesUsage(t),
		lossScenariosReasoning(t),
		lossScenariosRequestFidelity(t),
		lossScenariosResponseProvenance(t),
		lossScenariosStreamQuirks(t),
		lossScenariosImageMetadata(t),
		lossScenariosGemini(t),
		lossScenariosAnthropicToolChanges(t),
		lossScenariosAnthropicServerToolOutput(t),
		lossScenariosToolResultContentDropped(t),
	)
}

// lossScenariosAnthropicToolChanges covers the mid-conversation tool-change
// key. A tool_definition is hoisted (a Note, so its scenario lists no
// permission); a withdrawal is the policy-gated loss, driven here so the key
// is reachable on a strict-refusing path and is recorded only by its own
// permission.
func lossScenariosAnthropicToolChanges(t *testing.T) []lossScenario {
	t.Helper()
	return []lossScenario{
		{
			key:  FeatureAnthropicToolChanges,
			perm: []Feature{FeatureAnthropicToolChanges},
			run: func(policy LossPolicy) (ConversionReport, error) {
				result, err := DecodeMessagesRequest([]byte(`{"model":"m","max_tokens":16,`+
					`"tools":[{"name":"get_weather","input_schema":{"type":"object"}}],`+
					`"messages":[{"role":"user","content":"hi"},`+
					`{"role":"system","content":[{"type":"tool_removal",`+
					`"tool":{"type":"tool_reference","name":"get_weather"}}]},`+
					`{"role":"assistant","content":"ok"},`+
					`{"role":"user","content":"go"}]}`), policy)
				return result.Report, err
			},
		},
	}
}

// lossScenariosAnthropicServerToolOutput covers the response-side
// server-tool key: a Messages upstream response carrying a
// web_search_tool_result block is refused under strict policy and under
// the request-side key alone, and drops observably under its own key.
func lossScenariosAnthropicServerToolOutput(t *testing.T) []lossScenario {
	t.Helper()
	return []lossScenario{
		{
			key:  FeatureAnthropicServerToolOutput,
			perm: []Feature{FeatureAnthropicServerToolOutput},
			run: func(policy LossPolicy) (ConversionReport, error) {
				_, report, err := DecodeMessagesResponse([]byte(
					`{"id":"msg_1","type":"message","role":"assistant","model":"claude-x",`+
						`"content":[{"type":"web_search_tool_result","tool_use_id":"srv_1","content":[]}],`+
						`"stop_reason":"end_turn","stop_sequence":null,`+
						`"usage":{"input_tokens":3,"output_tokens":2}}`,
				), policy)
				return report, err
			},
		},
	}
}

// lossScenariosToolResultContentDropped covers the gated content-drop
// loss: with the drop capability granted, a non-empty tool result is
// refused under strict policy and rendered content-less under its own
// approval.
func lossScenariosToolResultContentDropped(t *testing.T) []lossScenario {
	t.Helper()
	return []lossScenario{
		{
			key:  FeatureToolResultContentDropped,
			perm: []Feature{FeatureToolResultContentDropped},
			run: func(policy LossPolicy) (ConversionReport, error) {
				report := ConversionReport{}
				_, err := renderChatToolResult(
					CanonicalFunctionResult{CallID: "call_1", Parts: []CanonicalPart{CanonicalText{Text: "bytes"}}},
					"turns[0].parts[0]",
					ChatCapabilities{ToolResultContentDrop: true},
					policy,
					&report,
				)
				return report, err
			},
		},
	}
}
