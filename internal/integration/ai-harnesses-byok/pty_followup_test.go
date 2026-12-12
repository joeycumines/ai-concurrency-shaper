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

// runPTYScript drives one interactive session through a PTY and returns the
// ANSI-stripped transcript.
func runPTYScript(t *testing.T, service, command string, steps []map[string]any) string {
	t.Helper()
	encoded, err := json.Marshal(map[string]any{"steps": steps})
	if err != nil {
		t.Fatalf("marshal script: %v", err)
	}
	path := filepath.Join(t.TempDir(), "pty.json")
	if err := os.WriteFile(path, encoded, 0o600); err != nil {
		t.Fatalf("write script: %v", err)
	}
	stdout, ptyErr := runHarnessctlOutput("pty",
		"-target", service,
		"-cmd", command,
		"-script", path,
		"-timeout", "240s",
	)
	if ptyErr != nil {
		t.Fatalf("pty: %v", ptyErr)
	}
	var out struct {
		Transcript string `json:"transcript"`
	}
	if err := json.Unmarshal(stdout, &out); err != nil {
		t.Fatalf("decode pty output: %v (%s)", err, truncate(string(stdout), 600))
	}
	return out.Transcript
}

// requestBodies decodes every recorded upstream request body of the profile.
func requestBodies(t *testing.T, profile string) []string {
	t.Helper()
	var bodies []string
	for _, request := range simRequests(t, profile) {
		body, err := base64.StdEncoding.DecodeString(request.BodyBase64)
		if err != nil {
			t.Fatalf("decode recorded request body: %v", err)
		}
		bodies = append(bodies, string(body))
	}
	return bodies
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
			transcript := runPTYScript(t, target.service, target.command, []map[string]any{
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
			})
			sshRun(t, target.service, target.cleanup, 30*time.Second)
			held := false
			for _, event := range simEvents(t, target.profile) {
				if event.HeldAtChunk > 0 {
					held = true
				}
			}
			if !held {
				t.Errorf("the first stream was never held, so the follow-up was not typed mid-turn")
			}
			bodies := requestBodies(t, target.profile)
			delivered := false
			for _, body := range bodies[1:] {
				if strings.Contains(body, "make it shorter") {
					delivered = true
					break
				}
			}
			if !delivered {
				t.Errorf("no upstream request after the first carries the mid-turn follow-up (%d requests; transcript %s)",
					len(bodies), truncate(transcript, 1200))
			}
		})
	}
}

// TestBYOKModelSwitch proves pi switches models mid-session: Ctrl+P moves the
// session from its Messages mount to its Gemini mount, and each prompt reaches
// the upstream of the model that was selected when it was sent.
func TestBYOKModelSwitch(t *testing.T) {
	simReset(t)
	for _, profile := range []string{"gemini-gc-strict-v4", "anthropic-fable-strict"} {
		simScript(t, profile, []map[string]any{
			{"text": "first answer"},
			{"text": "second answer"},
			{"text": "third answer"},
		})
	}
	runPTYScript(t, "pi", `cd /workspace && pi --offline --no-approve --models "pi-messages/*,pi-gemini/*" --provider pi-messages --model model-pi-gemini`, []map[string]any{
		{"sleep": "2s"},
		{"send": "Say hello"},
		{"send": "\r"},
		{"sleep": "3s"},
		{"send": "\u0010"}, // Ctrl+P cycles the enabled models.
		{"sleep": "2s"},
		{"send": "Say hello again"},
		{"send": "\r"},
		{"sleep": "4s"},
		{"ctrlc": true},
		{"ctrlc": true},
		{"sleep": "500ms"},
	})
	sshRun(t, "pi", `pkill -KILL -f "model-pi-" || true`, 30*time.Second)

	first := requestBodies(t, "gemini-gc-strict-v4")
	second := requestBodies(t, "anthropic-fable-strict")
	if len(first) == 0 || len(second) == 0 {
		t.Fatalf("both mounts must serve one prompt each after the switch (gemini %d, messages %d)", len(first), len(second))
	}
	if !strings.Contains(first[0], "Say hello") {
		t.Errorf("the first prompt did not reach the initial mount")
	}
	if !strings.Contains(second[0], "Say hello again") {
		t.Errorf("the post-switch prompt did not reach the switched mount")
	}
}
