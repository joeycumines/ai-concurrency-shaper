package transcode

import (
	"strings"
	"testing"
)

// Codex delivers a /goal objective as a tool output that answers no call; an
// earlier shaper refused its missing call_id and the session never recovered.
func TestResponsesAgentContextOutputIsCarriedAsUserContent(t *testing.T) {
	body := func(output string) []byte {
		return []byte(`{"model":"m","input":[` +
			`{"type":"message","role":"user","content":[{"type":"input_text","text":"start"}]},` +
			`{"type":"function_call_output","id":"fco_1","name":"goal_objective","namespace":"agent","output":` + output + `},` +
			`{"type":"message","role":"user","content":[{"type":"input_text","text":"continue"}]}]}`)
	}
	for name, tc := range map[string]struct{ output, want string }{
		"text":  {`"ship it"`, `<external_goal_objective>ship it</external_goal_objective>`},
		"parts": {`[{"type":"input_text","text":"ship"},{"type":"input_text","text":" it"}]`, `<external_goal_objective>`},
	} {
		t.Run(name, func(t *testing.T) {
			// The encoding loses nothing, so a strict policy accepts it.
			decoded, _, err := DecodeResponsesRequest(body(tc.output), StrictLossPolicy())
			if err != nil {
				t.Fatal(err)
			}
			if !reportHasFeature(decoded.Report, FeatureAgentContextOutput) {
				t.Fatalf("no note in %v", decoded.Report.Losses)
			}
			for _, render := range []func() ([]byte, ConversionReport, error){
				func() ([]byte, ConversionReport, error) {
					return RenderChatRequest(decoded.Request, testStreamContext(), ChatCapabilities{})
				},
				func() ([]byte, ConversionReport, error) {
					return RenderGeminiRequest(decoded.Request, testStreamContext())
				},
			} {
				raw, _, err := render()
				if err != nil {
					t.Fatal(err)
				}
				out := strings.NewReplacer(`\u003c`, "<", `\u003e`, ">").Replace(string(raw))
				if !strings.Contains(strings.ReplaceAll(strings.ReplaceAll(out, "<", `<`), ">", `>`), tc.want) {
					t.Fatalf("no %s in %s", tc.want, out)
				}
				if strings.Contains(out, `"role":"tool"`) || strings.Contains(out, "functionResponse") {
					t.Fatalf("context became a tool result: %s", out)
				}
				if start, ctx, next := strings.Index(out, "start"), strings.Index(out, "ship"), strings.Index(out, "continue"); start > ctx || ctx > next {
					t.Fatalf("context moved: %s", out)
				}
			}
		})
	}
	anonymous := strings.Replace(string(body(`"x"`)), `"name":"goal_objective",`, "", 1)
	if _, _, err := DecodeResponsesRequest([]byte(anonymous), permissiveLossPolicy()); err == nil || !strings.Contains(err.Error(), "neither call_id nor name") {
		t.Fatalf("err = %v", err)
	}
}
