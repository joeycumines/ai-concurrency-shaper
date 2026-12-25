package integration

import (
	"strings"
	"testing"
	"time"
)

// codexBase is the per-direction provider URL passed as a config override.
func codexBase(direction string) string {
	return `-c model_providers.shaper.base_url="http://shaper:8080/codex-` + direction + `/v1"`
}

// TestCodexHeadless drives the pinned Codex CLI headlessly in both the native
// Responses direction and a cross direction, proving multi-turn replay.
func TestCodexHeadless(t *testing.T) {
	t.Run("native_responses", func(t *testing.T) {
		simReset(t)
		// The first reply carries a server-side compaction item, which the
		// resumed turn replays.
		simScript(t, "responses-openai-gpt62-strict", []map[string]any{
			{"text": "codex first answer", "compaction": "threshold"},
			{"text": "codex second answer"},
		})
		result := sshRun(t, "codex",
			`cd /workspace && OPENAI_API_KEY=test-key codex exec --skip-git-repo-check --dangerously-bypass-approvals-and-sandbox `+codexBase("responses")+` -m model-codex-responses "Say hello"`,
			150*time.Second)
		if result.ExitCode != 0 {
			t.Fatalf("codex exited %d: stdout %q stderr %q", result.ExitCode, result.Stdout, result.Stderr)
		}
		requests := simRequests(t, "responses-openai-gpt62-strict")
		if len(requests) == 0 {
			t.Fatalf("no upstream request recorded (stdout %q stderr %q)", result.Stdout, result.Stderr)
		}
		if !strings.Contains(string(requests[0].body(t)), `"model":"wire-codex-responses"`) {
			t.Errorf("upstream request did not carry the resolved wire model: %s", truncate(string(requests[0].body(t)), 600))
		}
		beforeResume := len(simRequests(t, "responses-openai-gpt62-strict"))
		resume := sshRun(t, "codex",
			`cd /workspace && OPENAI_API_KEY=test-key codex exec resume --last --skip-git-repo-check --dangerously-bypass-approvals-and-sandbox `+codexBase("responses")+` -m model-codex-responses "Continue"`,
			150*time.Second)
		if resume.ExitCode != 0 {
			t.Fatalf("codex resume exited %d: stdout %q stderr %q", resume.ExitCode, resume.Stdout, resume.Stderr)
		}
		requests = simRequests(t, "responses-openai-gpt62-strict")
		if len(requests) <= beforeResume {
			t.Errorf("the resumed turn did not reach the upstream (%d requests)", len(requests))
		} else if !strings.Contains(string(requests[beforeResume].body(t)), "Say hello") {
			t.Errorf("the resumed request does not carry the prior history: %s", truncate(string(requests[beforeResume].body(t)), 1200))
		}
	})

	t.Run("cross_chat", func(t *testing.T) {
		simReset(t)
		simScript(t, "chat-deepseek-kimi-strict", []map[string]any{
			{"text": "chat first answer", "thinking": map[string]any{"text": "hidden reasoning"}},
			{"text": "chat second answer"},
		})
		result := sshRun(t, "codex",
			`cd /workspace && OPENAI_API_KEY=test-key codex exec --skip-git-repo-check --dangerously-bypass-approvals-and-sandbox `+codexBase("chat")+` -m model-codex-chat "Say hello"`,
			150*time.Second)
		if result.ExitCode != 0 {
			t.Fatalf("codex exited %d: stdout %q stderr %q", result.ExitCode, result.Stdout, result.Stderr)
		}
		rotateEnvelopeKey(t)
		resume := sshRun(t, "codex",
			`cd /workspace && OPENAI_API_KEY=test-key codex exec resume --last --skip-git-repo-check --dangerously-bypass-approvals-and-sandbox `+codexBase("chat")+` -m model-codex-chat "Continue"`,
			150*time.Second)
		if resume.ExitCode != 0 {
			t.Fatalf("codex resume exited %d: stdout %q stderr %q", resume.ExitCode, resume.Stdout, resume.Stderr)
		}
		replayed := false
		for _, request := range simRequests(t, "chat-deepseek-kimi-strict") {
			if strings.Contains(string(request.body(t)), `"reasoning_content"`) {
				replayed = true
			}
		}
		if !replayed {
			t.Error("the resumed chat turn did not carry the replayed reasoning")
		}
	})

	t.Run("cross_messages", func(t *testing.T) {
		simReset(t)
		simScript(t, "anthropic-fable-strict", []map[string]any{{"text": "messages answer"}})
		result := sshRun(t, "codex",
			`cd /workspace && OPENAI_API_KEY=test-key codex exec --skip-git-repo-check --dangerously-bypass-approvals-and-sandbox `+codexBase("messages")+` -m model-codex-messages "Say hello"`,
			150*time.Second)
		if result.ExitCode != 0 {
			t.Fatalf("codex exited %d: stdout %q stderr %q", result.ExitCode, result.Stdout, result.Stderr)
		}
		if requests := simRequests(t, "anthropic-fable-strict"); len(requests) == 0 {
			t.Errorf("no upstream request recorded for the cross direction")
		}
	})
}
