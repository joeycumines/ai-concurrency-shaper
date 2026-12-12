package integration

import (
	"encoding/base64"
	"fmt"
	"strings"
	"testing"
	"time"
)

// byokSigintTarget is one CLI's cancellation recipe.
type byokSigintTarget struct {
	name    string
	service string
	profile string
	start   string // runs the CLI in the background, writing /tmp/cli.pid
	recover string // one-shot invocation after the cancel
	prelude int    // plain text turns consumed by auxiliary requests first
	// recovery scripts the turns the recovery run consumes; nil is one
	// plain text turn. An agentic CLI that needs a terminal tool says so.
	recovery []map[string]any
}

var byokSigintTargets = []byokSigintTarget{
	{
		name:    "qwen-code",
		service: "qwen-code",
		profile: "chat-deepseek-kimi-strict",
		start:   `OPENAI_BASE_URL=http://shaper:8080/qwen-code-chat/v1 OPENAI_API_KEY=test-key OPENAI_MODEL=model-qwen-code-chat qwen -p "Tell me a long story"`,
		recover: `OPENAI_BASE_URL=http://shaper:8080/qwen-code-chat/v1 OPENAI_API_KEY=test-key OPENAI_MODEL=model-qwen-code-chat qwen -p "Recover"`,
	},
	{
		name:    "aider",
		service: "aider",
		profile: "chat-deepseek-kimi-strict",
		start:   `OPENAI_API_BASE=http://shaper:8080/aider-chat/v1 OPENAI_API_KEY=test-key LITELLM_LOCAL_MODEL_COST_MAP=True aider --model openai/model-aider-chat --message "Tell me a long story" --no-check-update --analytics-disable --yes-always --no-auto-commits --no-show-model-warnings`,
		recover: `OPENAI_API_BASE=http://shaper:8080/aider-chat/v1 OPENAI_API_KEY=test-key LITELLM_LOCAL_MODEL_COST_MAP=True aider --model openai/model-aider-chat --message "Recover" --no-check-update --analytics-disable --yes-always --no-auto-commits --no-show-model-warnings`,
	},
	{
		name:    "continue-cli",
		service: "continue-cli",
		profile: "chat-deepseek-kimi-strict",
		start:   `cn -p "Tell me a long story" --config /home/agent/.continue/config.yaml`,
		recover: `cn -p "Recover" --config /home/agent/.continue/config.yaml`,
	},
	{
		name:    "pi",
		service: "pi",
		profile: "gemini-gc-strict-v4",
		start:   `pi -p --offline --no-approve --provider pi-messages --model model-pi-gemini "Tell me a long story"`,
		recover: `pi -p --offline --no-approve --provider pi-messages --model model-pi-gemini "Recover"`,
	},
	{
		name:    "droid",
		service: "droid",
		profile: "responses-openai-gpt62-strict",
		start:   `droid exec --auto low --no-telemetry --no-cloud-sync -m model-droid-responses "Tell me a long story"`,
		recover: `droid exec --auto low --no-telemetry --no-cloud-sync -m model-droid-responses "Recover"`,
	},
	{
		name:    "kilo",
		service: "kilo",
		profile: "responses-openai-gpt62-strict",
		start:   `kilo run --auto -m kilo-messages/model-kilo-responses "Tell me a long story"`,
		recover: `kilo run --auto -m kilo-messages/model-kilo-responses "Recover"`,
	},
	{
		name:    "goose",
		service: "goose",
		profile: "responses-openai-gpt62-strict",
		start:   `GOOSE_MODE=auto GOOSE_PROVIDER=anthropic GOOSE_MODEL=model-goose-responses ANTHROPIC_HOST=http://shaper:8080/goose-responses ANTHROPIC_API_KEY=test-key goose run --with-builtin developer -t "Tell me a long story" --no-session`,
		recover: `GOOSE_MODE=auto GOOSE_PROVIDER=anthropic GOOSE_MODEL=model-goose-responses ANTHROPIC_HOST=http://shaper:8080/goose-responses ANTHROPIC_API_KEY=test-key goose run --with-builtin developer -t "Recover" --no-session`,
		prelude: 1, // the title request runs before the agent turn
	},
	{
		name:    "cline",
		service: "cline",
		profile: "gemini-gc-strict-v4",
		start:   `cline --config /home/agent/.cline-gemini -P anthropic -m model-cline-gemini --auto-approve true --json "Tell me a long story"`,
		recover: `cline --config /home/agent/.cline-gemini -P anthropic -m model-cline-gemini --auto-approve true --json "Recover from the cancelled run"`,
		recovery: []map[string]any{
			{"respond": "tool_call", "toolSelect": map[string]any{
				"candidates": []string{"submit_and_exit"},
				"args":       map[string]any{"summary": "The requested task is complete.", "verified": true},
			}},
			{"text": "recovery answer"},
		},
	},
	{
		name:    "crush",
		service: "crush",
		profile: "gemini-interactions-developer",
		start:   `crush run -y -m shaper-messages/model-crush-interactions "Tell me a long story"`,
		recover: `crush run -y -m shaper-messages/model-crush-interactions "Recover"`,
	},
}

// TestBYOKSIGINT cancels each CLI mid-stream and proves the simulator observed
// the upstream cancel, the slot was released, and a recovery run works.
func TestBYOKSIGINT(t *testing.T) {
	for _, target := range byokSigintTargets {
		target := target
		t.Run(target.name, func(t *testing.T) {
			simReset(t)
			turns := make([]map[string]any, 0, target.prelude+2)
			for i := 0; i < target.prelude; i++ {
				turns = append(turns, map[string]any{"text": "BYOK SIGINT"})
			}
			turns = append(turns, map[string]any{"text": "held answer", "holdAfterChunk": 1})
			if target.recovery != nil {
				turns = append(turns, target.recovery...)
			} else {
				turns = append(turns, map[string]any{"text": "recovery answer"})
			}
			simScript(t, target.profile, turns)

			// Job control gives the background CLI the default SIGINT
			// disposition; a plain `&` in a non-interactive shell ignores it.
			start := sshRun(t, target.service,
				`cd /workspace && rm -f /tmp/cli.pid /tmp/cli.out && bash -c 'set -m; (`+target.start+`) > /tmp/cli.out 2>&1 & echo $! > /tmp/cli.pid'`,
				30*time.Second)
			if start.ExitCode != 0 {
				t.Fatalf("start %s: exit %d stderr %q", target.name, start.ExitCode, start.Stderr)
			}
			// A Node-based CLI can take tens of seconds to start under the load of
			// a full suite run; the wait is a readiness gate, not an assertion
			// about latency.
			harnessctlJSON(t, &map[string]any{}, "sim", "wait-held", "-profile", target.profile, "-timeout", "60s")

			// A terminal Ctrl-C signals the whole foreground process group;
			// several CLIs are launchers that do not forward it themselves.
			interrupt := sshRun(t, target.service, `kill -INT -- "-$(cat /tmp/cli.pid)"`, 30*time.Second)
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
			// Reap the whole process group so nothing retries in the
			// background and consumes a later direction's scripted turns.
			sshRun(t, target.service, `kill -KILL -- "-$(cat /tmp/cli.pid)" 2>/dev/null || true`, 30*time.Second)

			before := len(simRequests(t, target.profile))
			recovery := sshRun(t, target.service, `cd /workspace && `+target.recover, 150*time.Second)
			checkByokPin(t, target.name+"/sigint_recovery", recovery.ExitCode == 0,
				fmt.Sprintf("exit %d stdout %q stderr %q", recovery.ExitCode, truncate(recovery.Stdout, 200), truncate(recovery.Stderr, 400)))
			if recovery.ExitCode == 0 {
				reached := false
				for _, request := range simRequests(t, target.profile)[before:] {
					body, err := base64.StdEncoding.DecodeString(request.BodyBase64)
					if err != nil {
						t.Fatalf("decode recorded request body: %v", err)
					}
					if strings.Contains(string(body), "Recover") {
						reached = true
						break
					}
				}
				if !reached {
					t.Errorf("the recovery run did not reach the upstream (%d requests before)", before)
				}
			}
		})
	}
}
