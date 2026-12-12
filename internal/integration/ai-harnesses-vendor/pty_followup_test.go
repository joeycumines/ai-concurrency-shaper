package integration

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// ptyTarget is one CLI's interactive steering recipe.
type ptyTarget struct {
	name    string
	service string
	profile string
	command string
	marker  string // the TUI prompt marker
	// ready overrides the marker expect when a TUI gives no stable marker.
	ready map[string]any
	// expectFollowUp is false when the TUI does not accept a scripted
	// mid-turn follow-up under the pre-rework proxy (a pinned baseline fact).
	expectFollowUp bool
}

var ptyTargets = []ptyTarget{
	{
		name:           "claude-code",
		service:        "claude-code",
		profile:        "anthropic-fable-strict",
		command:        `cd /workspace && ANTHROPIC_BASE_URL=http://shaper:8080/claude-code-messages claude --model model-claude-code-messages`,
		marker:         "❯",
		expectFollowUp: true,
	},
	{
		name:    "codex",
		service: "codex",
		profile: "responses-openai-gpt62-strict",
		command: `cd /workspace && OPENAI_API_KEY=test-key codex -c model_providers.shaper.base_url="http://shaper:8080/codex-responses/v1" -m model-codex-responses`,
		marker:  "›",
		// OBSERVED: the Codex TUI never submits the prompt under scripted PTY
		// input (no upstream request is recorded), with either a single write
		// or split text/Enter writes and with approval/sandbox overrides. The
		// pinned baseline records that; a later milestone can flip it.
		expectFollowUp: false,
	},
	{
		// OBSERVED: the Gemini CLI TUI renders but never submits the
		// scripted prompt.
		name:           "gemini-cli",
		service:        "gemini-cli",
		profile:        "gemini-gc-strict-v4",
		command:        `cd /workspace && GOOGLE_GEMINI_BASE_URL=http://shaper:8080/gemini-cli-gemini GEMINI_API_KEY=test-key gemini -m model-gemini-cli-gemini`,
		ready:          map[string]any{"expect": "Type your message", "timeout": "60s"},
		expectFollowUp: false,
	},
	{
		name:           "opencode",
		service:        "opencode",
		profile:        "anthropic-fable-strict",
		command:        `cd /workspace && opencode`,
		ready:          map[string]any{"expect": "Ask anything", "timeout": "60s"},
		expectFollowUp: true,
	},
	{
		name:           "opencode-v1",
		service:        "opencode-v1",
		profile:        "anthropic-fable-strict",
		command:        `cd /workspace && opencode -m shaper-messages/model-opencode-v1-messages`,
		ready:          map[string]any{"expect": "Ask anything", "timeout": "60s"},
		expectFollowUp: true,
	},
	{
		name:    "copilot",
		service: "copilot",
		profile: "anthropic-fable-strict",
		command: `cd /workspace && COPILOT_PROVIDER_TYPE=anthropic COPILOT_PROVIDER_BASE_URL=http://shaper:8080/copilot-messages COPILOT_PROVIDER_API_KEY=test-key copilot --model model-copilot-messages`,
		ready:   map[string]any{"expect": "❯", "timeout": "60s"},
		// OBSERVED: the Copilot TUI renders its prompt but never submits the
		// scripted input.
		expectFollowUp: false,
	},
}

// TestCLIPTYFollowUp proves mid-turn steering: while the simulator holds the
// stream, a follow-up typed into the interactive TUI is delivered to a later
// upstream request.
func TestCLIPTYFollowUp(t *testing.T) {
	for _, target := range ptyTargets {
		target := target
		t.Run(target.name, func(t *testing.T) {
			simReset(t)
			simScript(t, target.profile, []map[string]any{
				{"text": "held first answer", "holdAfterChunk": 1},
				{"text": "follow-up answer"},
			})
			ready := map[string]any{"expect": target.marker, "timeout": "120s"}
			if target.ready != nil {
				ready = target.ready
			}
			script := map[string]any{"steps": []map[string]any{
				ready,
				{"sleep": "1500ms"},
				{"send": "Tell me a long story"},
				{"send": "\r"},
				{"simWaitHeld": target.profile, "timeout": "60s"},
				{"send": "Now make it shorter"},
				{"send": "\r"},
				{"simRelease": target.profile},
				{"sleep": "8000ms"},
				{"ctrlc": true},
				{"ctrlc": true},
				{"sleep": "500ms"},
			}}
			encoded, err := json.Marshal(script)
			if err != nil {
				t.Fatalf("marshal script: %v", err)
			}
			path := filepath.Join(t.TempDir(), "pty.json")
			if err := os.WriteFile(path, encoded, 0o600); err != nil {
				t.Fatalf("write script: %v", err)
			}
			stdout, ptyErr := runHarnessctlOutput("pty",
				"-target", target.service,
				"-cmd", target.command,
				"-script", path,
				"-timeout", "240s",
			)
			if !target.expectFollowUp {
				if ptyErr == nil {
					t.Errorf("PIN VENDOR %s/pty_followup submitted=true (pinned false)", target.name)
				}
				// The pin must distinguish "ignores input" from "never
				// started": the readiness marker has to be in the transcript.
				if marker, ok := ready["expect"].(string); ok {
					var rendered struct {
						Transcript string `json:"transcript"`
					}
					if err := json.Unmarshal(stdout, &rendered); err != nil || !strings.Contains(rendered.Transcript, marker) {
						t.Errorf("PIN VENDOR %s/pty_followup rendered=false (the TUI never showed %q)", target.name, marker)
					}
				}
				if requests := simRequests(t, target.profile); len(requests) > 0 {
					t.Errorf("PIN VENDOR %s/pty_followup upstreamRequests=%d (pinned 0: the TUI never submits)", target.name, len(requests))
				}
				return
			}
			if ptyErr != nil {
				t.Fatalf("pty: %v", ptyErr)
			}
			var transcript struct {
				Transcript string `json:"transcript"`
			}
			if err := json.Unmarshal(stdout, &transcript); err != nil {
				t.Fatalf("decode pty output: %v (%s)", err, truncate(string(stdout), 600))
			}
			requests := simRequests(t, target.profile)
			// The script sends the follow-up only after the simulator parked the
			// first stream (simWaitHeld step), so it is typed mid-turn; the CLI
			// queues it and delivers it in a later request.
			delivered := false
			for _, request := range requests[1:] {
				if strings.Contains(string(request.body(t)), "make it shorter") {
					delivered = true
					break
				}
			}
			if !delivered {
				t.Errorf("no upstream request after the first carries the mid-turn follow-up (%d requests; transcript %s)",
					len(requests), truncate(transcript.Transcript, 1200))
			}
		})
	}
}
