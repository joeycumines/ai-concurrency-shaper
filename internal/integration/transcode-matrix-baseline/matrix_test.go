package integration

import (
	"bytes"
	"fmt"
	"strings"
	"testing"
	"time"
)

// matrixCell is one of the 20 (client dialect x upstream dialect) directions.
type matrixCell struct {
	client   clientDialect
	upstream upstreamProtocol
	native   bool
	profiles []string
}

// allChatProfiles is the six-profile chat upstream set.
var allChatProfiles = []string{
	"chat-deepseek-kimi-strict",
	"chat-vllm-modern",
	"chat-llamacpp-quirks",
	"chat-gemini-openai-compat",
	"chat-openrouter-details",
	"chat-strict-openai-groq",
}

// matrixCells is the complete 20-direction matrix.
var matrixCells = []matrixCell{
	{client: dialectMessages, upstream: upstreamMessages, native: true, profiles: []string{"anthropic-fable-strict", "anthropic-oss-unsigned"}},
	{client: dialectMessages, upstream: upstreamResponses, profiles: []string{"responses-openai-gpt62-strict", "responses-azure-stateless", "responses-meta-include-required"}},
	{client: dialectMessages, upstream: upstreamGemini, profiles: []string{"gemini-gc-strict-v4"}},
	{client: dialectMessages, upstream: upstreamInteractions, profiles: []string{"gemini-interactions-cloud", "gemini-interactions-developer"}},
	{client: dialectMessages, upstream: upstreamChat, profiles: allChatProfiles},
	{client: dialectResponses, upstream: upstreamMessages, profiles: []string{"anthropic-fable-strict", "anthropic-cohort-warn", "anthropic-oss-unsigned"}},
	{client: dialectResponses, upstream: upstreamResponses, native: true, profiles: []string{"responses-openai-gpt62-strict"}},
	{client: dialectResponses, upstream: upstreamGemini, profiles: []string{"gemini-gc-strict-v4"}},
	{client: dialectResponses, upstream: upstreamInteractions, profiles: []string{"gemini-interactions-cloud"}},
	{client: dialectResponses, upstream: upstreamChat, profiles: allChatProfiles},
	{client: dialectGemini, upstream: upstreamMessages, profiles: []string{"anthropic-fable-strict"}},
	{client: dialectGemini, upstream: upstreamResponses, profiles: []string{"responses-openai-gpt62-strict"}},
	{client: dialectGemini, upstream: upstreamGemini, native: true, profiles: []string{"gemini-gc-strict-v4"}},
	{client: dialectGemini, upstream: upstreamInteractions, profiles: []string{"gemini-interactions-cloud", "gemini-interactions-developer"}},
	{client: dialectGemini, upstream: upstreamChat, profiles: []string{"chat-gemini-openai-compat", "chat-openrouter-details", "chat-deepseek-kimi-strict"}},
	{client: dialectInteractions, upstream: upstreamMessages, profiles: []string{"anthropic-fable-strict"}},
	{client: dialectInteractions, upstream: upstreamResponses, profiles: []string{"responses-openai-gpt62-strict", "responses-openresponses-vllm"}},
	{client: dialectInteractions, upstream: upstreamGemini, profiles: []string{"gemini-gc-strict-v4"}},
	{client: dialectInteractions, upstream: upstreamInteractions, native: true, profiles: []string{"gemini-interactions-cloud"}},
	{client: dialectInteractions, upstream: upstreamChat, profiles: allChatProfiles},
}

// modelFor is the client model name used against a profile's provider. Native
// providers project a model table, so the same surrogate serves native and
// transcoded requests on that provider.
func modelFor(profile string) string { return "model-" + profile }

// providerURL is the client-facing URL of one request.
func providerURL(cell matrixCell, profile string, stream bool) string {
	return shaperURL + "/" + profile + clientPath(cell.client, modelFor(profile), stream)
}

// runTurn sends one client turn and consumes the answer.
func runTurn(t *testing.T, cell matrixCell, profile string, conv *conversation, prompt string, opts requestOptions) (httpResult, turnResult, error) {
	t.Helper()
	body := conv.renderRequest(prompt, opts)
	res := postJSON(t, providerURL(cell, profile, opts.stream), body)
	if res.Status != 200 {
		return res, turnResult{}, nil
	}
	turn, err := conv.consume(res.Body, res.ContentType, opts.stream)
	return res, turn, err
}

// assertNoEnvelopeLeak enforces S7: no upstream request body carries the
// envelope family prefix or the synthetic thinking marker.
func assertNoEnvelopeLeak(t *testing.T, profile string) {
	t.Helper()
	for i, body := range upstreamBodies(t, profile) {
		// YWNzLWVudmVsb3Bl = base64("acs-envelope") (the v2 family). The
		// pre-v2 prefix YWNzLXJlYXNvbmluZy0y = base64("acs-reasoning-2") stays
		// in the guard so a stray old-format carrier can never leak either.
		for _, prefix := range []string{"YWNzLWVudmVsb3Bl", "YWNzLXJlYXNvbmluZy0y"} {
			if bytes.Contains(body, []byte(prefix)) {
				t.Errorf("upstream request %d leaked the envelope prefix %q: %s", i+1, prefix, truncate(body, 512))
			}
		}
		if bytes.Contains(body, []byte("shaper-synth-thinking-1")) {
			t.Errorf("upstream request %d leaked the synthetic thinking marker: %s", i+1, truncate(body, 512))
		}
	}
}

func truncate(b []byte, n int) string {
	if len(b) <= n {
		return string(b)
	}
	return string(b[:n]) + "..."
}

func streamName(stream bool) string {
	if stream {
		return "stream"
	}
	return "json"
}

// drainSlots waits until the proxy has no in-flight request, so one subtest
// can never observe a previous subtest's lingering exchange.
func drainSlots(t *testing.T) {
	t.Helper()
	waitFor(t, "shaper_active to return to 0", 10*time.Second, func() error {
		if active := activeSessions(t); active != 0 {
			return fmt.Errorf("active sessions = %g", active)
		}
		return nil
	})
}

// TestTranscodeMatrixBaseline drives every direction against every assigned
// profile in both modes.
func TestTranscodeMatrixBaseline(t *testing.T) {
	for _, cell := range matrixCells {
		cell := cell
		t.Run(string(cell.client)+"_to_"+string(cell.upstream), func(t *testing.T) {
			for _, profile := range cell.profiles {
				profile := profile
				for _, stream := range []bool{false, true} {
					stream := stream
					t.Run(profile+"/"+streamName(stream), func(t *testing.T) {
						run := func(name string, fn func(*testing.T)) {
							t.Run(name, func(t *testing.T) {
								defer drainSlots(t)
								fn(t)
							})
						}
						run("s1_text", func(t *testing.T) { testS1Text(t, cell, profile, stream) })
						run("s2_tool_loop", func(t *testing.T) { testS2ToolLoop(t, cell, profile, stream) })
						run("s3_reasoning_replay", func(t *testing.T) { testS3ReasoningReplay(t, cell, profile, stream) })
						if stream {
							run("s4_cancel", func(t *testing.T) { testS4Cancel(t, cell, profile) })
						}
						run("s5_tampered", func(t *testing.T) { testS5Tampered(t, cell, profile, stream) })
						run("s6_relay", func(t *testing.T) { testS6Relay(t, cell, profile, stream) })
					})
				}
			}
		})
	}
}

// testS1Text is the single-turn text scenario: the client sends one prompt,
// the simulator answers one text turn, and the client dialect carries it.
func testS1Text(t *testing.T, cell matrixCell, profile string, stream bool) {
	simReset(t)
	answer := "S1 answer from " + profile
	simScript(t, profile, []map[string]any{{"respond": "text", "text": answer}})

	conv := newConversation(cell.client, modelFor(profile))
	res, turn, err := runTurn(t, cell, profile, conv, "Hello from the matrix", requestOptions{stream: stream})
	if err != nil && res.Status == 200 {
		t.Logf("consume answer: %v (body %s)", err, truncate(res.Body, 1024))
	}
	key := expectationKey{scenario: S1, cell: cellKey(cell), profile: profile, stream: stream}
	want := expect(S1, cell, profile, stream)
	checkOutcome(t, key, want, res, turn, err)
	if res.Status == 200 && want.status == 200 && !want.errorEvent && !strings.Contains(turn.text, answer) {
		t.Errorf("client answer %q does not carry the upstream text %q", turn.text, answer)
	}
	if res.Status == 200 && !want.errorEvent && !stream && !turn.hasUsage {
		t.Errorf("client answer carries no usage mapping")
	}
	assertNoEnvelopeLeak(t, profile)
}
