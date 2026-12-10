package integration

import (
	"strings"
	"testing"
	"time"
)

// TestClaudeCodeToolLoop proves a real local tool execution in /workspace,
// driven by the simulator's dynamic toolSelect, reaches the upstream as a
// tool result.
func TestClaudeCodeToolLoop(t *testing.T) {
	simReset(t)
	simScript(t, "anthropic-fable-strict", []map[string]any{
		{"respond": "tool_call", "toolSelect": map[string]any{
			"candidates": []string{"Bash"},
			"args":       map[string]any{"command": "echo matrix-tool > /workspace/tool-output.txt"},
		}},
		{"text": "the tool finished"},
	})

	result := sshRun(t, "claude-code",
		`cd /workspace && rm -f tool-output.txt && ANTHROPIC_BASE_URL=http://shaper:8080/claude-code-messages claude -p "Create /workspace/tool-output.txt with the Bash tool" --model model-claude-code-messages --allowedTools Bash --dangerously-skip-permissions`,
		150*time.Second)
	if result.ExitCode != 0 {
		t.Fatalf("claude exited %d: stdout %q stderr %q", result.ExitCode, result.Stdout, result.Stderr)
	}

	check := sshRun(t, "claude-code", `cat /workspace/tool-output.txt`, 30*time.Second)
	if check.ExitCode != 0 || !strings.Contains(check.Stdout, "matrix-tool") {
		t.Fatalf("the CLI did not execute the scripted tool locally: exit %d stdout %q stderr %q", check.ExitCode, check.Stdout, check.Stderr)
	}

	requests := simRequests(t, "anthropic-fable-strict")
	if len(requests) < 2 {
		t.Fatalf("the tool result was not sent back upstream (%d requests)", len(requests))
	}
	second := string(requests[1].body(t))
	if !strings.Contains(second, "tool_result") {
		t.Errorf("the second upstream request carries no tool result: %s", truncate(second, 1200))
	}
}
