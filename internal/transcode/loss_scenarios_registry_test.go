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
		lossScenariosAnthropicSafeguards(t),
		lossScenariosToolSchemaPattern(t),
		lossScenariosSubscriptionMetadata(t),
	)
}

func lossScenariosSubscriptionMetadata(t *testing.T) []lossScenario {
	t.Helper()
	return []lossScenario{{
		key: FeatureResponsesMetadata, perm: []Feature{FeatureResponsesMetadata},
		run: func(policy LossPolicy) (ConversionReport, error) {
			var report ConversionReport
			state := &subscriptionFrameState{onMetadata: func() error {
				return report.Lose(policy, FeatureResponsesMetadata, "response.metadata", "subscription response metadata has no client equivalent")
			}}
			_, err := state.process(SSEEvent{Event: "response.metadata", Data: []byte(`{"type":"response.metadata","metadata":{"openai_chatgpt_moderation_metadata":{}}}`)})
			return report, err
		},
	}}
}

// lossScenariosToolSchemaPattern covers removing tool-schema pattern keywords
// when schema_patterns is withdrawn on a Chat target: refused without the
// permission and dropped observably with it.
func lossScenariosToolSchemaPattern(t *testing.T) []lossScenario {
	t.Helper()
	return []lossScenario{
		{
			key:  FeatureToolSchemaPattern,
			perm: []Feature{FeatureToolSchemaPattern},
			run: func(policy LossPolicy) (ConversionReport, error) {
				req := CanonicalRequest{
					ClientModel: "m",
					Turns:       []CanonicalTurn{{Role: CanonicalUser, Parts: []CanonicalPart{CanonicalText{Text: "hi"}}}},
					Tools: []CanonicalTool{{
						Name:       "ArtifactData",
						JSONSchema: []byte(`{"type":"object","properties":{"collection":{"type":"string","pattern":"^(?!\\.\\.?)[a-z]+$"}}}`),
					}},
				}
				ctx := testExchangeContext()
				ctx.LossPolicy = policy
				_, report, err := RenderChatRequest(req, ctx, ChatCapabilities{Float64Bounds: true})
				return report, err
			},
		},
	}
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

// lossScenariosAnthropicSafeguards covers the server-side safeguard
// classifier key: a Messages request asking the server to run a safety
// classifier is refused under strict policy and drops observably under its
// own permission.
func lossScenariosAnthropicSafeguards(t *testing.T) []lossScenario {
	t.Helper()
	return []lossScenario{
		{
			key:  FeatureAnthropicSafeguards,
			perm: []Feature{FeatureAnthropicSafeguards},
			run: func(policy LossPolicy) (ConversionReport, error) {
				result, err := DecodeMessagesRequest([]byte(`{"model":"m","max_tokens":16,`+
					`"messages":[{"role":"user","content":"hi"}],`+
					`"safeguards":[{"type":"dangerous_tool_use","classifier_context":{"v":1}}]}`), policy)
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
