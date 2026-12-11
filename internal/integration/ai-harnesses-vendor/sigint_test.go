package integration

import (
	"fmt"
	"testing"
	"time"
)

// sigintTarget is one CLI's cancellation recipe.
type sigintTarget struct {
	name    string
	service string
	profile string
	start   string // runs the CLI in the background, writing /tmp/cli.pid
	recover string // one-shot invocation after the cancel
}

var sigintTargets = []sigintTarget{
	{
		name:    "claude-code",
		service: "claude-code",
		profile: "anthropic-fable-strict",
		start:   `ANTHROPIC_BASE_URL=http://shaper:8080/claude-code-messages claude -p "Tell me a long story" --model model-claude-code-messages`,
		recover: `ANTHROPIC_BASE_URL=http://shaper:8080/claude-code-messages claude -p "Recover" --model model-claude-code-messages`,
	},
	{
		name:    "codex",
		service: "codex",
		profile: "responses-openai-gpt62-strict",
		start:   `OPENAI_API_KEY=test-key codex exec --skip-git-repo-check --dangerously-bypass-approvals-and-sandbox -c model_providers.shaper.base_url="http://shaper:8080/codex-responses/v1" -m model-codex-responses "Tell me a long story"`,
		recover: `OPENAI_API_KEY=test-key codex exec --skip-git-repo-check --dangerously-bypass-approvals-and-sandbox -c model_providers.shaper.base_url="http://shaper:8080/codex-responses/v1" -m model-codex-responses "Recover"`,
	},
	{
		name:    "gemini-cli",
		service: "gemini-cli",
		profile: "gemini-gc-strict-v4",
		start:   `GOOGLE_GEMINI_BASE_URL=http://shaper:8080/gemini-cli-gemini GEMINI_API_KEY=test-key gemini -p "Tell me a long story" -m model-gemini-cli-gemini -y`,
		recover: `GOOGLE_GEMINI_BASE_URL=http://shaper:8080/gemini-cli-gemini GEMINI_API_KEY=test-key gemini -p "Recover" -m model-gemini-cli-gemini -y`,
	},
	{
		name:    "opencode",
		service: "opencode",
		profile: "anthropic-fable-strict",
		start:   `opencode run --standalone --auto -m shaper-messages/model-opencode-messages "Tell me a long story"`,
		recover: `opencode run --standalone --auto -m shaper-messages/model-opencode-messages "Recover"`,
	},
	{
		name:    "opencode-v1",
		service: "opencode-v1",
		profile: "anthropic-fable-strict",
		start:   `opencode run -m shaper-messages/model-opencode-v1-messages "Tell me a long story"`,
		recover: `opencode run -m shaper-messages/model-opencode-v1-messages "Recover"`,
	},
	{
		name:    "copilot",
		service: "copilot",
		profile: "anthropic-fable-strict",
		start:   `COPILOT_PROVIDER_TYPE=anthropic COPILOT_PROVIDER_BASE_URL=http://shaper:8080/copilot-messages COPILOT_PROVIDER_API_KEY=test-key copilot -p "Tell me a long story" --model model-copilot-messages --allow-all-tools`,
		recover: `COPILOT_PROVIDER_TYPE=anthropic COPILOT_PROVIDER_BASE_URL=http://shaper:8080/copilot-messages COPILOT_PROVIDER_API_KEY=test-key copilot -p "Recover" --model model-copilot-messages --allow-all-tools`,
	},
}

// TestCLISIGINT cancels each CLI mid-stream and proves the simulator observed
// the upstream cancel, the slot was released, and a recovery run works.
func TestCLISIGINT(t *testing.T) {
	for _, target := range sigintTargets {
		target := target
		t.Run(target.name, func(t *testing.T) {
			simReset(t)
			simScript(t, target.profile, []map[string]any{
				{"text": "held answer", "holdAfterChunk": 1},
				{"text": "recovery answer"},
			})

			start := sshRun(t, target.service,
				`cd /workspace && rm -f /tmp/cli.pid /tmp/cli.out && (`+target.start+` > /tmp/cli.out 2>&1 & echo $! > /tmp/cli.pid)`,
				30*time.Second)
			if start.ExitCode != 0 {
				t.Fatalf("start %s: exit %d stderr %q", target.name, start.ExitCode, start.Stderr)
			}
			harnessctlJSON(t, &map[string]any{}, "sim", "wait-held", "-profile", target.profile, "-timeout", "20s")

			interrupt := sshRun(t, target.service, `kill -INT "$(cat /tmp/cli.pid)"`, 30*time.Second)
			if interrupt.ExitCode != 0 {
				t.Fatalf("send SIGINT: exit %d stderr %q", interrupt.ExitCode, interrupt.Stderr)
			}

			waitFor(t, "the simulator to observe the upstream cancel", 15*time.Second, func() error {
				for _, event := range simEvents(t, target.profile) {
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

			before := len(simRequests(t, target.profile))
			recovery := sshRun(t, target.service, `cd /workspace && `+target.recover, 150*time.Second)
			checkVendorPin(t, target.name+"/sigint_recovery", recovery)
			if recovery.ExitCode == 0 && len(simRequests(t, target.profile)) <= before {
				t.Errorf("the recovery run did not reach the upstream (%d requests before)", before)
			}
		})
	}
}
