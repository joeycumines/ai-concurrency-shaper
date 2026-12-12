package integration

import (
	"fmt"
	"strings"
	"testing"
	"time"
)

// byokTarget is one CLI direction driven through the shaper.
type byokTarget struct {
	name    string
	service string
	profile string
	command string
	// turns scripts the simulator; nil means a single plain text turn.
	turns []map[string]any
}

// terminalTurn scripts a tool call to one of the CLI's terminal completion
// tools, so an agentic CLI that expects one ends its run.
func terminalTurn(candidates []string, args map[string]any) []map[string]any {
	return []map[string]any{{
		"respond":    "tool_call",
		"toolSelect": map[string]any{"candidates": candidates, "args": args},
	}}
}

// byokTargets holds the directions driven in this suite. Each command points
// its CLI at the matching shaper mount.
var byokTargets = []byokTarget{
	{
		name:    "qwen-code/native_chat",
		service: "qwen-code",
		profile: "chat-deepseek-kimi-strict",
		command: `OPENAI_BASE_URL=http://shaper:8080/qwen-code-chat/v1 OPENAI_API_KEY=test-key OPENAI_MODEL=model-qwen-code-chat qwen -p "Say hello"`,
	},
	{
		name:    "aider/native_chat",
		service: "aider",
		profile: "chat-deepseek-kimi-strict",
		command: `OPENAI_API_BASE=http://shaper:8080/aider-chat/v1 OPENAI_API_KEY=test-key LITELLM_LOCAL_MODEL_COST_MAP=True aider --model openai/model-aider-chat --message "Say hello" --no-check-update --analytics-disable --yes-always --no-auto-commits --no-show-model-warnings`,
	},
	{
		name:    "continue-cli/native_chat",
		service: "continue-cli",
		profile: "chat-deepseek-kimi-strict",
		command: `cn -p "Say hello" --config /home/agent/.continue/config.yaml`,
	},
	{
		name:    "pi/messages_gemini",
		service: "pi",
		profile: "gemini-gc-strict-v4",
		command: `pi -p --offline --no-approve --provider pi-messages --model model-pi-gemini "Say hello"`,
	},
	{
		name:    "pi/responses_interactions",
		service: "pi",
		profile: "gemini-interactions-cloud",
		command: `pi -p --offline --no-approve --provider pi-responses --model model-pi-interactions "Say hello"`,
	},
	{
		name:    "pi/gemini_messages",
		service: "pi",
		profile: "anthropic-fable-strict",
		command: `pi -p --offline --no-approve --provider pi-gemini --model model-pi-messages "Say hello"`,
	},
	{
		name:    "pi/chat_native",
		service: "pi",
		profile: "chat-deepseek-kimi-strict",
		command: `pi -p --offline --no-approve --provider pi-chat --model model-pi-chat "Say hello"`,
	},
	{
		name:    "droid/messages_responses",
		service: "droid",
		profile: "responses-openai-gpt62-strict",
		command: `droid exec --auto low --no-telemetry --no-cloud-sync -m model-droid-responses "Say hello"`,
	},
	{
		name:    "droid/messages_gemini",
		service: "droid",
		profile: "gemini-gc-strict-v4",
		command: `droid exec --auto low --no-telemetry --no-cloud-sync -m model-droid-gemini "Say hello"`,
	},
	{
		name:    "droid/messages_chat",
		service: "droid",
		profile: "chat-deepseek-kimi-strict",
		command: `droid exec --auto low --no-telemetry --no-cloud-sync -m model-droid-chat-native "Say hello"`,
	},
	{
		name:    "droid/responses_messages",
		service: "droid",
		profile: "anthropic-fable-strict",
		// An omitted-display thinking block (empty text, populated signature)
		// crosses the real CLI exchange.
		turns:   []map[string]any{{"text": "byok answer", "thinking": map[string]any{"text": "hidden reasoning", "display": "omitted"}}},
		command: `droid exec --auto low --no-telemetry --no-cloud-sync -m model-droid-messages "Say hello"`,
	},
	{
		name:    "droid/responses_interactions",
		service: "droid",
		profile: "gemini-interactions-cloud",
		command: `droid exec --auto low --no-telemetry --no-cloud-sync -m model-droid-interactions "Say hello"`,
	},
	{
		name:    "droid/chat_native",
		service: "droid",
		profile: "chat-deepseek-kimi-strict",
		command: `droid exec --auto low --no-telemetry --no-cloud-sync -m model-droid-chat "Say hello"`,
	},
	{
		name:    "kilo/messages_responses",
		service: "kilo",
		profile: "responses-openai-gpt62-strict",
		command: `kilo run --auto -m kilo-messages/model-kilo-responses "Say hello"`,
	},
	{
		name:    "kilo/messages_chat",
		service: "kilo",
		profile: "chat-deepseek-kimi-strict",
		command: `kilo run --auto -m kilo-messages-chat/model-kilo-chat "Say hello"`,
	},
	{
		name:    "kilo/gemini_messages",
		service: "kilo",
		profile: "anthropic-fable-strict",
		command: `kilo run --auto -m kilo-gemini/model-kilo-messages "Say hello"`,
	},
	{
		name:    "kilo/chat_native",
		service: "kilo",
		profile: "chat-deepseek-kimi-strict",
		command: `kilo run --auto -m kilo-chat/model-kilo-chat "Say hello"`,
	},
	{
		name:    "crush/messages_interactions",
		service: "crush",
		profile: "gemini-interactions-developer",
		command: `crush run -y -m shaper-messages/model-crush-interactions "Say hello"`,
	},
	{
		name:    "crush/messages_chat",
		service: "crush",
		profile: "chat-deepseek-kimi-strict",
		command: `crush run -y -m shaper-messages-chat/model-crush-chat "Say hello"`,
	},
	{
		name:    "crush/chat_native",
		service: "crush",
		profile: "chat-deepseek-kimi-strict",
		command: `crush run -y -m shaper-chat/model-crush-chat "Say hello"`,
	},
	{
		name:    "goose/messages_responses",
		service: "goose",
		profile: "responses-openai-gpt62-strict",
		command: `GOOSE_PROVIDER=anthropic GOOSE_MODEL=model-goose-responses ANTHROPIC_HOST=http://shaper:8080/goose-responses ANTHROPIC_API_KEY=test-key goose run -t "Say hello" --no-session`,
	},
	{
		name:    "goose/messages_gemini",
		service: "goose",
		profile: "gemini-gc-strict-v4",
		command: `GOOSE_PROVIDER=anthropic GOOSE_MODEL=model-goose-gemini ANTHROPIC_HOST=http://shaper:8080/goose-gemini ANTHROPIC_API_KEY=test-key goose run -t "Say hello" --no-session`,
	},
	{
		name:    "goose/chat_native",
		service: "goose",
		profile: "chat-deepseek-kimi-strict",
		command: `GOOSE_PROVIDER=openai GOOSE_MODEL=model-goose-chat OPENAI_HOST=http://shaper:8080 OPENAI_BASE_PATH=/goose-chat/v1/chat/completions OPENAI_API_KEY=test-key goose run -t "Say hello" --no-session`,
	},
	{
		name:    "cline/messages_gemini",
		service: "cline",
		profile: "gemini-gc-strict-v4",
		command: `cline --config /home/agent/.cline-gemini -P anthropic -m model-cline-gemini --auto-approve true --json "Say hello"`,
		turns:   terminalTurn([]string{"submit_and_exit"}, map[string]any{"summary": "The requested task is complete.", "verified": true}),
	},
	{
		name:    "cline/messages_interactions",
		service: "cline",
		profile: "gemini-interactions-developer",
		command: `cline --config /home/agent/.cline-interactions -P anthropic -m model-cline-interactions --auto-approve true --json "Say hello"`,
		turns:   terminalTurn([]string{"submit_and_exit"}, map[string]any{"summary": "The requested task is complete.", "verified": true}),
	},
	{
		name:    "cline/chat_native",
		service: "cline",
		profile: "chat-llamacpp-quirks",
		command: `cline --config /home/agent/.cline-chat -P openai-compatible -m model-cline-chat --auto-approve true --json "Say hello"`,
		turns:   terminalTurn([]string{"submit_and_exit"}, map[string]any{"summary": "The requested task is complete.", "verified": true}),
	},
}

// byokPin is the pinned CURRENT behaviour of one direction.
type byokPin struct {
	exitOK bool
	// contains, when set, is text the observed output must carry, so a pin
	// fails when the direction starts failing for an unrelated reason.
	contains string
}

// byokPins records directions whose current behaviour differs from the default
// (a clean exit). Filled only from observed runs.
var byokPins = map[string]byokPin{
	// OBSERVED 2026-12-11: cline's `--id` resume implies an interactive
	// session, and its JSON output mode refuses interactive sessions.
	"cline/resume": {exitOK: false, contains: "JSON output mode requires a prompt argument"},
}

// expectByok resolves a direction's pin.
func expectByok(key string) byokPin {
	if pin, ok := byokPins[key]; ok {
		return pin
	}
	return byokPin{exitOK: true}
}

// checkByokPin compares one direction's observed outcome with its pin.
func checkByokPin(t *testing.T, key string, ok bool, detail string) {
	t.Helper()
	want := expectByok(key)
	got := byokPin{exitOK: ok}
	if want.contains != "" && ok == want.exitOK && !strings.Contains(detail, want.contains) {
		t.Errorf("PIN BYOK %s ok=%v (pinned %v for %q; %s)", key, ok, want.exitOK, want.contains, detail)
		return
	}
	if got != (byokPin{exitOK: want.exitOK}) {
		t.Errorf("PIN BYOK %s ok=%v (pinned %v; %s)", key, ok, want.exitOK, detail)
	}
}

// TestBYOKHeadless drives every listed direction and pins its outcome.
func TestBYOKHeadless(t *testing.T) {
	for _, target := range byokTargets {
		target := target
		t.Run(target.name, func(t *testing.T) {
			simReset(t)
			turns := target.turns
			if turns == nil {
				turns = []map[string]any{{"text": "byok answer"}}
			}
			simScript(t, target.profile, turns)
			result := sshRun(t, target.service, `cd /workspace && `+target.command, 240*time.Second)
			requests := simRequests(t, target.profile)
			if len(requests) == 0 {
				t.Errorf("no upstream request reached %s", target.profile)
			}
			for _, request := range requests {
				if request.Verdict != "accepted" {
					t.Errorf("upstream rejected request %d: %s %s", request.Index, request.Verdict, truncate(request.Rejection, 400))
				}
			}
			checkByokPin(t, target.name, result.ExitCode == 0,
				fmt.Sprintf("exit %d stdout %q stderr %q", result.ExitCode, truncate(result.Stdout, 300), truncate(result.Stderr, 800)))
		})
	}
}
