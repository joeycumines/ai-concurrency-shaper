package integration

import (
	"strings"
	"testing"
	"time"
)

// toolTarget is one CLI's tool-loop recipe. The simulator selects the first
// candidate the CLI actually offers and fills the tool's required arguments
// from the scripted values.
type toolTarget struct {
	name       string
	service    string
	profile    string
	command    string
	candidates []string
	// prelude is how many plain text turns the CLI's auxiliary requests
	// (for example a title generation) consume before the agent turn.
	prelude int
}

const toolMarker = "matrix-tool-output"

var toolTargets = []toolTarget{
	{
		name:       "claude-code",
		service:    "claude-code",
		profile:    "anthropic-fable-strict",
		command:    `ANTHROPIC_BASE_URL=http://shaper:8080/claude-code-messages claude -p "Create /workspace/tool-output.txt with the Bash tool" --model model-claude-code-messages --allowedTools Bash --dangerously-skip-permissions`,
		candidates: []string{"Bash", "bash", "shell"},
	},
	{
		name:       "codex",
		service:    "codex",
		profile:    "responses-openai-gpt62-strict",
		command:    `OPENAI_API_KEY=test-key codex exec --skip-git-repo-check --dangerously-bypass-approvals-and-sandbox -c model_providers.shaper.base_url="http://shaper:8080/codex-responses/v1" -m model-codex-responses "Run the shell command to create /workspace/tool-output.txt"`,
		candidates: []string{"shell", "local_shell", "exec_command", "container.exec"},
	},
	{
		name:       "gemini-cli",
		service:    "gemini-cli",
		profile:    "gemini-gc-strict-v4",
		command:    `GOOGLE_GEMINI_BASE_URL=http://shaper:8080/gemini-cli-gemini GEMINI_API_KEY=test-key gemini -p "Create /workspace/tool-output.txt with the shell tool" -m model-gemini-cli-gemini -y`,
		candidates: []string{"run_shell_command", "shell", "bash"},
	},
	{
		name:       "opencode",
		service:    "opencode",
		profile:    "anthropic-fable-strict",
		command:    `opencode run --standalone --auto -m shaper-messages/model-opencode-messages "Create /workspace/tool-output.txt with the bash tool"`,
		candidates: []string{"bash", "shell"},
		prelude:    1,
	},
	{
		name:       "opencode-v1",
		service:    "opencode-v1",
		profile:    "anthropic-fable-strict",
		command:    `opencode run -m shaper-messages/model-opencode-v1-messages "Create /workspace/tool-output.txt with the bash tool"`,
		candidates: []string{"bash", "shell"},
		prelude:    1,
	},
	{
		name:       "copilot",
		service:    "copilot",
		profile:    "anthropic-fable-strict",
		command:    `COPILOT_PROVIDER_TYPE=anthropic COPILOT_PROVIDER_BASE_URL=http://shaper:8080/copilot-messages COPILOT_PROVIDER_API_KEY=test-key copilot -p "Create /workspace/tool-output.txt with the shell tool" --model model-copilot-messages --allow-all-tools`,
		candidates: []string{"bash", "shell", "run_shell_command"},
	},
}

// TestCLIToolLoop proves a real local tool execution in /workspace for every
// CLI, driven by the simulator's dynamic toolSelect.
func TestCLIToolLoop(t *testing.T) {
	for _, target := range toolTargets {
		t.Run(target.name, func(t *testing.T) {
			simReset(t)
			turns := make([]map[string]any, 0, target.prelude+2)
			for range target.prelude {
				turns = append(turns, map[string]any{"text": "Vendor Tool Loop"})
			}
			turns = append(turns, map[string]any{
				"respond": "tool_call", "toolSelect": map[string]any{
					"candidates": target.candidates,
					"args": map[string]any{
						"command":     "echo " + toolMarker + " > /workspace/tool-output.txt",
						"cmd":         "echo " + toolMarker + " > /workspace/tool-output.txt",
						"summary":     "Run the shell command",
						"description": "Run the shell command",
						"title":       "Run the shell command",
					},
				},
			}, map[string]any{"text": "the tool finished"})
			simScript(t, target.profile, turns)
			sshRun(t, target.service, `rm -f /workspace/tool-output.txt`, 30*time.Second)
			result := sshRun(t, target.service, `cd /workspace && `+target.command, 240*time.Second)

			check := sshRun(t, target.service, `cat /workspace/tool-output.txt 2>/dev/null`, 30*time.Second)
			executed := check.ExitCode == 0 && strings.Contains(check.Stdout, toolMarker)
			if result.ExitCode != 0 || !executed {
				t.Errorf("VENDOR %s/tool_loop exit=%d toolExecuted=%v (stdout %q stderr %q)",
					target.name, result.ExitCode, executed, truncate(result.Stdout, 300), truncate(result.Stderr, 800))
			}
			requests := simRequests(t, target.profile)
			for i, request := range requests {
				if request.Verdict != "accepted" {
					t.Errorf("upstream request %d was rejected (%s): %s", i+1, request.Rejection, truncate(string(request.body(t)), 800))
				}
			}
			if !executed {
				return
			}
			if len(requests) < 2 {
				t.Errorf("the tool result was not sent back upstream (%d requests)", len(requests))
			}
		})
	}
}
