package integration

import (
	"testing"
	"time"
)

// byokTarget is one CLI direction driven through the shaper.
type byokTarget struct {
	name    string
	service string
	profile string
	command string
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
}

// byokPin is the pinned CURRENT behaviour of one direction.
type byokPin struct {
	exitOK bool
}

// byokPins records directions whose current behaviour differs from the default
// (a clean exit). Filled only from observed runs.
var byokPins = map[string]byokPin{}

// expectByok resolves a direction's pin.
func expectByok(key string) byokPin {
	if pin, ok := byokPins[key]; ok {
		return pin
	}
	return byokPin{exitOK: true}
}

// TestBYOKHeadless drives every listed direction and pins its outcome.
func TestBYOKHeadless(t *testing.T) {
	for _, target := range byokTargets {
		target := target
		t.Run(target.name, func(t *testing.T) {
			simReset(t)
			simScript(t, target.profile, []map[string]any{{"text": "byok answer"}})
			result := sshRun(t, target.service, `cd /workspace && `+target.command, 240*time.Second)
			want := expectByok(target.name)
			got := byokPin{exitOK: result.ExitCode == 0}
			if got != want {
				t.Errorf("PIN BYOK %s exitOK=%v (pinned %v; exit %d stdout %q stderr %q)",
					target.name, got.exitOK, want.exitOK, result.ExitCode, truncate(result.Stdout, 300), truncate(result.Stderr, 800))
			}
		})
	}
}
