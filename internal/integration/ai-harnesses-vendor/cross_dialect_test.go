package integration

import (
	"testing"
	"time"
)

// crossTarget is one CLI invocation against a non-native upstream.
type crossTarget struct {
	name    string
	service string
	profile string
	command string
}

// crossTargets pins each CLI's cross-dialect directions: the client dialect is
// the CLI's own, the upstream is the profile's.
var crossTargets = []crossTarget{
	{
		name:    "claude-code_to_responses",
		service: "claude-code",
		profile: "responses-openai-gpt62-strict",
		command: `ANTHROPIC_BASE_URL=http://shaper:8080/claude-code-responses claude -p "Say hello" --model model-claude-code-responses`,
	},
	{
		name:    "claude-code_to_chat",
		service: "claude-code",
		profile: "chat-deepseek-kimi-strict",
		command: `ANTHROPIC_BASE_URL=http://shaper:8080/claude-code-chat claude -p "Say hello" --model model-claude-code-chat`,
	},
	{
		name:    "codex_to_gemini",
		service: "codex",
		profile: "gemini-gc-strict-v4",
		command: `OPENAI_API_KEY=test-key codex exec --skip-git-repo-check --dangerously-bypass-approvals-and-sandbox -c model_providers.shaper.base_url="http://shaper:8080/codex-gemini/v1" -m model-codex-gemini "Say hello"`,
	},
	{
		name:    "gemini-cli_to_chat",
		service: "gemini-cli",
		profile: "chat-deepseek-kimi-strict",
		command: `GOOGLE_GEMINI_BASE_URL=http://shaper:8080/gemini-cli-chat GEMINI_API_KEY=test-key gemini -p "Say hello" -m model-gemini-cli-chat -y`,
	},
	{
		name:    "opencode_to_responses",
		service: "opencode",
		profile: "responses-openai-gpt62-strict",
		command: `opencode run --standalone --auto -m shaper-responses/model-opencode-responses "Say hello"`,
	},
	{
		name:    "opencode-v1_to_responses",
		service: "opencode-v1",
		profile: "responses-openai-gpt62-strict",
		command: `opencode run -m shaper-responses/model-opencode-v1-responses "Say hello"`,
	},
	{
		name:    "copilot_to_gemini",
		service: "copilot",
		profile: "gemini-interactions-cloud",
		command: `COPILOT_PROVIDER_TYPE=google COPILOT_PROVIDER_BASE_URL=http://shaper:8080/copilot-google COPILOT_PROVIDER_API_KEY=test-key copilot -p "Say hello" --model model-copilot-google --allow-all-tools`,
	},
}

// TestCLICrossDialects runs each cross direction and pins its outcome.
func TestCLICrossDialects(t *testing.T) {
	for _, target := range crossTargets {
		target := target
		t.Run(target.name, func(t *testing.T) {
			simReset(t)
			simScript(t, target.profile, []map[string]any{{"text": "cross answer"}})
			result := sshRun(t, target.service, `cd /workspace && `+target.command, 240*time.Second)
			checkVendorPin(t, target.name, result)
		})
	}
}
