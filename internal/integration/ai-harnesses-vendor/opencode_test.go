package integration

import (
	"strings"
	"testing"
	"time"
)

// TestOpencodeHeadless drives the pinned opencode v2 CLI headlessly against a
// Messages upstream and a native Chat upstream (its OpenAI-compatible mode).
func TestOpencodeHeadless(t *testing.T) {
	t.Run("messages", func(t *testing.T) {
		simReset(t)
		// The first reply carries an omitted-display thinking block (empty
		// text, populated signature) that the resumed turn replays.
		simScript(t, "anthropic-fable-strict", []map[string]any{
			{"text": "opencode first answer", "thinking": map[string]any{"text": "hidden reasoning", "display": "omitted"}},
			{"text": "opencode second answer"},
		})
		result := sshRun(t, "opencode",
			`cd /workspace && opencode run --standalone --print-logs --log-level debug --auto -m shaper-messages/model-opencode-messages "Say hello"`,
			180*time.Second)
		checkVendorPin(t, "opencode/messages", result)
		if result.ExitCode != 0 {
			return
		}
		if requests := simRequests(t, "anthropic-fable-strict"); len(requests) == 0 {
			t.Fatalf("no upstream request recorded (stdout %q stderr %q)", result.Stdout, result.Stderr)
		}
		beforeResume := len(simRequests(t, "anthropic-fable-strict"))
		second := sshRun(t, "opencode",
			`cd /workspace && opencode run --standalone --print-logs --log-level debug --auto -c -m shaper-messages/model-opencode-messages "Continue"`,
			180*time.Second)
		checkVendorPin(t, "opencode/messages_second", second)
		requests := simRequests(t, "anthropic-fable-strict")
		if len(requests) <= beforeResume {
			t.Errorf("the resumed turn did not reach the upstream (%d requests)", len(requests))
		} else if !strings.Contains(string(requests[beforeResume].body(t)), "Say hello") {
			t.Errorf("the resumed request does not carry the prior history: %s", truncate(string(requests[beforeResume].body(t)), 1200))
		}
	})

	t.Run("native_chat", func(t *testing.T) {
		simReset(t)
		simScript(t, "chat-deepseek-kimi-strict", []map[string]any{{"text": "chat answer"}})
		result := sshRun(t, "opencode",
			`cd /workspace && opencode run --standalone --print-logs --log-level debug --auto -m shaper-chat/model-opencode-chat "Say hello"`,
			180*time.Second)
		checkVendorPin(t, "opencode/native_chat", result)
		if requests := simRequests(t, "chat-deepseek-kimi-strict"); result.ExitCode == 0 && len(requests) == 0 {
			t.Errorf("no upstream request recorded for the native chat direction")
		}
	})
}
