package integration

import (
	"testing"
	"time"
)

// TestCopilotHeadless drives the pinned Copilot CLI through its BYOK provider
// environment against the simulator, in the Anthropic and OpenAI directions.
func TestCopilotHeadless(t *testing.T) {
	t.Run("anthropic_provider", func(t *testing.T) {
		simReset(t)
		simScript(t, "anthropic-fable-strict", []map[string]any{{"text": "copilot anthropic answer"}})
		result := sshRun(t, "copilot",
			`cd /workspace && COPILOT_PROVIDER_TYPE=anthropic COPILOT_PROVIDER_BASE_URL=http://shaper:8080/copilot-messages COPILOT_PROVIDER_API_KEY=test-key copilot -p "Say hello" --model model-copilot-messages --allow-all-tools`,
			180*time.Second)
		checkVendorPin(t, "copilot/anthropic_provider", result)
		if result.ExitCode != 0 {
			return
		}
		if requests := simRequests(t, "anthropic-fable-strict"); len(requests) == 0 {
			t.Fatalf("no upstream request recorded (stdout %q stderr %q)", result.Stdout, result.Stderr)
		}
	})

	t.Run("openai_provider", func(t *testing.T) {
		simReset(t)
		simScript(t, "responses-openai-gpt62-strict", []map[string]any{{"text": "copilot openai answer"}})
		result := sshRun(t, "copilot",
			`cd /workspace && COPILOT_PROVIDER_TYPE=openai COPILOT_PROVIDER_BASE_URL=http://shaper:8080/copilot-responses/v1 COPILOT_PROVIDER_API_KEY=test-key COPILOT_PROVIDER_WIRE_API=responses copilot -p "Say hello" --model model-copilot-responses --allow-all-tools`,
			180*time.Second)
		checkVendorPin(t, "copilot/openai_provider", result)
		if result.ExitCode != 0 {
			return
		}
		if requests := simRequests(t, "responses-openai-gpt62-strict"); len(requests) == 0 {
			t.Fatalf("no upstream request recorded (stdout %q stderr %q)", result.Stdout, result.Stderr)
		}
	})
}
