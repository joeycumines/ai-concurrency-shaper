package integration

import (
	"strings"
	"testing"
	"time"
)

// TestClaudeCodeHeadless validates the SSH harness plumbing and multi-turn
// replay with the pinned Claude Code CLI against the simulator.
func TestClaudeCodeHeadless(t *testing.T) {
	simReset(t)
	// The first reply carries an omitted-display thinking block: empty text
	// with a populated signature, which the CLI replays on the resumed turn.
	simScript(t, "anthropic-fable-strict", []map[string]any{
		{"text": "hello from the simulator", "thinking": map[string]any{"text": "hidden reasoning", "display": "omitted"}},
		{"text": "second simulator answer"},
	})

	// Native Messages direction.
	result := sshRun(t, "claude-code",
		`ANTHROPIC_BASE_URL=http://shaper:8080/claude-code-messages claude -p "Say hello" --model model-claude-code-messages`,
		90*time.Second)
	if result.ExitCode != 0 {
		t.Fatalf("claude exited %d: stdout %q stderr %q", result.ExitCode, result.Stdout, result.Stderr)
	}

	requests := simRequests(t, "anthropic-fable-strict")
	if len(requests) == 0 {
		t.Fatalf("no upstream request was recorded (stdout %q stderr %q)", result.Stdout, result.Stderr)
	}
	first := string(requests[0].body(t))
	if !strings.Contains(first, `"model":"wire-claude-code-messages"`) {
		t.Errorf("upstream request did not carry the resolved wire model: %s", truncate(first, 800))
	}
	if requests[0].Verdict != "accepted" {
		t.Errorf("simulator rejected the upstream request: %s", requests[0].Rejection)
	}

	// A live key rotation between turns: the session's envelope handles must
	// survive it.
	rotateEnvelopeKey(t)

	// A second headless turn resumes the same session and proves multi-turn.
	beforeResume := len(simRequests(t, "anthropic-fable-strict"))
	second := sshRun(t, "claude-code",
		`ANTHROPIC_BASE_URL=http://shaper:8080/claude-code-messages claude -p "Continue" --model model-claude-code-messages --continue`,
		90*time.Second)
	if second.ExitCode != 0 {
		t.Fatalf("claude (continue) exited %d: stdout %q stderr %q", second.ExitCode, second.Stdout, second.Stderr)
	}
	requests = simRequests(t, "anthropic-fable-strict")
	if len(requests) <= beforeResume {
		t.Errorf("the resumed turn did not reach the upstream (%d requests)", len(requests))
	} else if !strings.Contains(string(requests[beforeResume].body(t)), "Say hello") {
		t.Errorf("the resumed request does not carry the prior history: %s", truncate(string(requests[beforeResume].body(t)), 1200))
	}

	// Last, so the reset cannot disturb the assertions above: the chat
	// upstream receives the replayed reasoning on the resumed turn.
	simReset(t)
	simScript(t, "chat-deepseek-kimi-strict", []map[string]any{
		{"text": "chat first answer", "thinking": map[string]any{"text": "hidden reasoning"}},
		{"text": "chat second answer"},
	})
	chat := sshRun(t, "claude-code",
		`ANTHROPIC_BASE_URL=http://shaper:8080/claude-code-chat claude -p "Say hello" --model model-claude-code-chat`,
		90*time.Second)
	checkVendorPin(t, "claude-code/chat", chat)
	chatResume := sshRun(t, "claude-code",
		`ANTHROPIC_BASE_URL=http://shaper:8080/claude-code-chat claude -p "Continue" --model model-claude-code-chat --continue`,
		90*time.Second)
	checkVendorPin(t, "claude-code/chat_second", chatResume)
}

func truncate(s string, n int) string {
	if len(s) <= n {
		return s
	}
	return s[:n] + "..."
}
