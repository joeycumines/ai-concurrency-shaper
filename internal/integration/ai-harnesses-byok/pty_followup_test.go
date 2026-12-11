package integration

import (
	"encoding/base64"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// byokPTYTarget is one CLI's interactive steering recipe.
type byokPTYTarget struct {
	name    string
	service string
	profile string
	command string
	// ready is the step that waits for the TUI to accept input.
	ready map[string]any
	// cleanup reaps whatever the TUI left behind.
	cleanup string
}

var byokPTYTargets = []byokPTYTarget{
	{
		name:    "pi",
		service: "pi",
		profile: "gemini-gc-strict-v4",
		command: `cd /workspace && pi --offline --no-approve --provider pi-messages --model model-pi-gemini`,
		ready:   map[string]any{"sleep": "2s"},
		cleanup: `pkill -KILL -f "model-pi-gemini" || true`,
	},
	{
		name:    "kilo",
		service: "kilo",
		profile: "responses-openai-gpt62-strict",
		command: `cd /workspace && kilo -m kilo-messages/model-kilo-responses`,
		ready:   map[string]any{"expect": "Ask anything", "timeout": "90s"},
		cleanup: `pkill -KILL -f "model-kilo-responses" || true`,
	},
	{
		name:    "crush",
		service: "crush",
		profile: "chat-deepseek-kimi-strict",
		command: `cd /workspace && crush`,
		ready:   map[string]any{"sleep": "8s"},
		cleanup: `pkill -KILL -f "crush" || true`,
	},
}

// TestBYOKPTYFollowUp proves mid-turn steering for the interactive-only
// targets: while the simulator holds the stream, a follow-up typed into the TUI
// is delivered to a later upstream request.
func TestBYOKPTYFollowUp(t *testing.T) {
	for _, target := range byokPTYTargets {
		target := target
		t.Run(target.name, func(t *testing.T) {
			simReset(t)
			simScript(t, target.profile, []map[string]any{
				{"text": "held first answer", "holdAfterChunk": 1},
				{"text": "follow-up answer"},
				{"text": "more"},
				{"text": "more"},
			})
			script := map[string]any{"steps": []map[string]any{
				target.ready,
				{"sleep": "1s"},
				{"send": "Tell me a long story"},
				{"send": "\r"},
				{"simWaitHeld": target.profile, "timeout": "60s"},
				{"send": "Now make it shorter"},
				{"send": "\r"},
				{"simRelease": target.profile},
				{"sleep": "5000ms"},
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
			sshRun(t, target.service, target.cleanup, 30*time.Second)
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
			delivered := false
			for _, request := range requests[1:] {
				body, err := base64.StdEncoding.DecodeString(request.BodyBase64)
				if err != nil {
					t.Fatalf("decode recorded request body: %v", err)
				}
				if strings.Contains(string(body), "make it shorter") {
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
