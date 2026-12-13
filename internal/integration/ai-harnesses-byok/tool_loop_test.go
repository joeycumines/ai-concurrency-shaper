package integration

import (
	"encoding/base64"
	"strings"
	"testing"
	"time"
)

// byokToolTarget is one CLI's tool-execution recipe. The simulator selects the
// first candidate the CLI actually offers and fills the tool's required
// arguments from the scripted values.
type byokToolTarget struct {
	name       string
	service    string
	profile    string
	command    string
	candidates []string
	// prelude is how many plain text turns the CLI's auxiliary requests
	// (for example a title generation) consume before the agent turn.
	prelude int
	// turns overrides the scripted turns entirely (an editing CLI has no
	// upstream tool protocol; its workspace effect comes from the reply).
	turns []map[string]any
	// args carries the scripted tool arguments; the marker command is filled
	// in per field name so any CLI's shell tool shape is satisfied.
	args map[string]any
	// expectReasoning scripts a reasoning-bearing reply and asserts the CLI
	// echoes it on its next upstream request (this mount is a native chat
	// route, so it proves the CLI's own echo, not the replay flag).
	expectReasoning bool
}

const byokToolMarker = "byok-tool-output"

// byokToolCommand never spells the marker itself: it copies a seed file the
// test writes beforehand, so the marker in a later request can only be the
// replayed tool result (the assistant tool-call message replays the command).
const byokToolCommand = "cp /workspace/seed.txt /workspace/tool-output.txt && cat /workspace/tool-output.txt"

var byokToolTargets = []byokToolTarget{
	{
		name:            "qwen-code",
		service:         "qwen-code",
		profile:         "chat-deepseek-kimi-strict",
		expectReasoning: true,
		command:         `OPENAI_BASE_URL=http://shaper:8080/qwen-code-chat/v1 OPENAI_API_KEY=test-key OPENAI_MODEL=model-qwen-code-chat qwen -p "Create /workspace/tool-output.txt with the shell tool" -y`,
		candidates:      []string{"run_shell_command", "shell", "bash"},
		args:            map[string]any{"command": byokToolCommand, "cmd": byokToolCommand, "summary": "Run the shell command", "description": "Run the shell command", "title": "Run the shell command"},
	},
	{
		// An editing agent, not a tool-calling one: the pinned CLI reports the
		// whole edit format, so the model reply carries the complete new file.
		name:    "aider",
		service: "aider",
		profile: "chat-deepseek-kimi-strict",
		command: `rm -f tool-output.txt && touch tool-output.txt && OPENAI_API_BASE=http://shaper:8080/aider-chat/v1 OPENAI_API_KEY=test-key LITELLM_LOCAL_MODEL_COST_MAP=True aider tool-output.txt --model openai/model-aider-chat --message "Put byok-tool-output in the file" --no-check-update --analytics-disable --yes-always --no-auto-commits --no-show-model-warnings`,
		turns: []map[string]any{
			{"text": "tool-output.txt\n```\nbyok-tool-output\n```"},
			{"text": "done"},
		},
	},
	{
		name:       "continue-cli",
		service:    "continue-cli",
		profile:    "chat-deepseek-kimi-strict",
		command:    `cn -p "Create /workspace/tool-output.txt with the shell tool" --auto --config /home/agent/.continue/config.yaml`,
		candidates: []string{"Bash", "run_terminal_command", "bash", "shell", "run_command"},
		args:       map[string]any{"command": byokToolCommand, "cmd": byokToolCommand, "summary": "Run the shell command", "description": "Run the shell command", "title": "Run the shell command"},
	},
	{
		name:       "pi",
		service:    "pi",
		profile:    "gemini-gc-strict-v4",
		command:    `pi -p --offline --no-approve --provider pi-messages --model model-pi-gemini "Create /workspace/tool-output.txt with the bash tool"`,
		candidates: []string{"bash", "shell"},
		args:       map[string]any{"command": byokToolCommand, "cmd": byokToolCommand, "summary": "Run the shell command", "description": "Run the shell command", "title": "Run the shell command"},
	},
	{
		name:       "droid",
		service:    "droid",
		profile:    "responses-openai-gpt62-strict",
		command:    `droid exec --skip-permissions-unsafe --no-telemetry --no-cloud-sync -m model-droid-responses "Create /workspace/tool-output.txt with the shell tool"`,
		candidates: []string{"Execute", "execute", "bash", "shell", "run_command", "terminal"},
		args:       map[string]any{"command": byokToolCommand, "cmd": byokToolCommand, "summary": "Run the shell command", "description": "Run the shell command", "title": "Run the shell command"},
	},
	{
		name:       "kilo",
		service:    "kilo",
		profile:    "anthropic-fable-strict",
		command:    `kilo run --auto -m kilo-gemini/model-kilo-messages "Create /workspace/tool-output.txt with the bash tool"`,
		candidates: []string{"bash", "shell"},
		args:       map[string]any{"command": byokToolCommand, "cmd": byokToolCommand, "summary": "Run the shell command", "description": "Run the shell command", "title": "Run the shell command"},
	},
	{
		name:       "goose",
		service:    "goose",
		profile:    "responses-openai-gpt62-strict",
		command:    `GOOSE_MODE=auto GOOSE_PROVIDER=anthropic GOOSE_MODEL=model-goose-responses ANTHROPIC_HOST=http://shaper:8080/goose-responses ANTHROPIC_API_KEY=test-key goose run --with-builtin developer -t "Create /workspace/tool-output.txt with the shell tool" --no-session`,
		candidates: []string{"shell", "bash", "run_shell_command"},
		prelude:    1,
		args:       map[string]any{"command": byokToolCommand, "cmd": byokToolCommand, "summary": "Run the shell command", "description": "Run the shell command", "title": "Run the shell command"},
	},
	{
		// cline keeps its agent loop open until a terminal tool answers, so
		// the script runs the real command and then submits.
		name:    "cline",
		service: "cline",
		profile: "gemini-gc-strict-v4",
		command: `cline --config /home/agent/.cline-gemini -P anthropic -m model-cline-gemini --auto-approve true --json "Create /workspace/tool-output.txt with the run_commands tool"`,
		turns: []map[string]any{
			{"respond": "tool_call", "toolSelect": map[string]any{
				"candidates": []string{"run_commands"},
				"args":       map[string]any{"commands": []string{byokToolCommand}},
			}},
			{"respond": "tool_call", "toolSelect": map[string]any{
				"candidates": []string{"submit_and_exit"},
				"args":       map[string]any{"summary": "The requested task is complete.", "verified": true},
			}},
			{"text": "the tool finished"},
		},
	},
}

// TestBYOKToolLoop proves a real local tool execution in /workspace for every
// tool-calling BYOK CLI, driven by the simulator's dynamic toolSelect (aider
// is an editing agent and proves a workspace edit instead).
func TestBYOKToolLoop(t *testing.T) {
	for _, target := range byokToolTargets {
		target := target
		t.Run(target.name, func(t *testing.T) {
			simReset(t)
			if target.turns != nil {
				simScript(t, target.profile, target.turns)
			} else {
				turns := make([]map[string]any, 0, target.prelude+2)
				for i := 0; i < target.prelude; i++ {
					turns = append(turns, map[string]any{"text": "BYOK Tool Loop"})
				}
				toolTurn := map[string]any{"respond": "tool_call", "toolSelect": map[string]any{
					"candidates": target.candidates,
					"args":       target.args,
				}}
				if target.expectReasoning {
					toolTurn["thinking"] = map[string]any{"text": "hidden reasoning"}
				}
				turns = append(turns,
					toolTurn,
					map[string]any{"text": "the tool finished"},
				)
				simScript(t, target.profile, turns)
			}
			sshRun(t, target.service, `rm -f /workspace/tool-output.txt && printf %s `+byokToolMarker+` > /workspace/seed.txt`, 30*time.Second)
			result := sshRun(t, target.service, `cd /workspace && `+target.command, 240*time.Second)

			check := sshRun(t, target.service, `cat /workspace/tool-output.txt 2>/dev/null`, 30*time.Second)
			executed := check.ExitCode == 0 && strings.Contains(check.Stdout, byokToolMarker)
			got := byokPin{exitOK: executed}
			want := expectByok(target.name + "/tool_loop")
			if got != want {
				t.Errorf("PIN BYOK %s/tool_loop executed=%v (pinned %v; exit %d stdout %q stderr %q)",
					target.name, executed, want.exitOK, result.ExitCode, truncate(result.Stdout, 300), truncate(result.Stderr, 500))
			}
			if target.expectReasoning {
				replayed := false
				for _, request := range simRequests(t, target.profile)[1:] {
					body, err := base64.StdEncoding.DecodeString(request.BodyBase64)
					if err != nil {
						t.Fatalf("decode recorded request body: %v", err)
					}
					if strings.Contains(string(body), `"reasoning_content"`) &&
						strings.Contains(string(body), "hidden reasoning") {
						replayed = true
						break
					}
				}
				if !replayed {
					t.Error("the CLI did not replay the reasoning on its next upstream request")
				}
			}
			if !executed || target.turns != nil {
				// An editing agent has no tool result to send back.
				return
			}
			carried := false
			requests := simRequests(t, target.profile)
			for _, request := range requests[1:] {
				body, err := base64.StdEncoding.DecodeString(request.BodyBase64)
				if err != nil {
					t.Fatalf("decode recorded request body: %v", err)
				}
				if strings.Contains(string(body), byokToolMarker) {
					carried = true
					break
				}
			}
			if !carried {
				t.Errorf("the tool result was not sent back upstream (%d requests)", len(requests))
			}
		})
	}
}
