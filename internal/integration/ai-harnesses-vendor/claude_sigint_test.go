package integration

import (
	"fmt"
	"testing"
	"time"
)

// TestClaudeCodeSIGINT cancels a headless Claude Code run mid-stream and proves
// the simulator observed the upstream cancel, the slot was released, and a
// recovery prompt is served afterwards.
func TestClaudeCodeSIGINT(t *testing.T) {
	simReset(t)
	simScript(t, "anthropic-fable-strict", []map[string]any{
		{"text": "held answer", "holdAfterChunk": 1},
		{"text": "recovery answer"},
	})

	start := sshRun(t, "claude-code",
		`cd /workspace && rm -f /tmp/claude.pid /tmp/claude.out && (ANTHROPIC_BASE_URL=http://shaper:8080/claude-code-messages nohup claude -p "Tell me a long story" --model model-claude-code-messages > /tmp/claude.out 2>&1 & echo $! > /tmp/claude.pid)`,
		30*time.Second)
	if start.ExitCode != 0 {
		t.Fatalf("start claude: exit %d stdout %q stderr %q", start.ExitCode, start.Stdout, start.Stderr)
	}
	harnessctlJSON(t, &map[string]any{}, "sim", "wait-held", "-profile", "anthropic-fable-strict", "-timeout", "20s")

	interrupt := sshRun(t, "claude-code", `kill -INT "$(cat /tmp/claude.pid)"`, 30*time.Second)
	if interrupt.ExitCode != 0 {
		t.Fatalf("send SIGINT: exit %d stderr %q", interrupt.ExitCode, interrupt.Stderr)
	}

	waitFor(t, "the simulator to observe the upstream cancel", 15*time.Second, func() error {
		for _, event := range simEvents(t, "anthropic-fable-strict") {
			if event.UpstreamCanceled {
				return nil
			}
		}
		return fmt.Errorf("no canceled event yet")
	})
	waitFor(t, "shaper_active to return to 0", 15*time.Second, func() error {
		if active := activeSessions(t); active != 0 {
			return fmt.Errorf("active sessions = %g", active)
		}
		return nil
	})

	recovery := sshRun(t, "claude-code",
		`cd /workspace && ANTHROPIC_BASE_URL=http://shaper:8080/claude-code-messages claude -p "Recover" --model model-claude-code-messages`,
		90*time.Second)
	if recovery.ExitCode != 0 {
		t.Fatalf("recovery run exited %d: stdout %q stderr %q", recovery.ExitCode, recovery.Stdout, recovery.Stderr)
	}
	if requests := simRequests(t, "anthropic-fable-strict"); len(requests) < 2 {
		t.Errorf("the recovery prompt did not reach the upstream (%d requests)", len(requests))
	}
}
