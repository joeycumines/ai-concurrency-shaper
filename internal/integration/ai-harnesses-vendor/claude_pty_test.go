package integration

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// TestClaudeCodePTYFollowUp proves mid-turn steering: while the simulator holds
// the stream, a follow-up typed into the interactive TUI reaches the next
// upstream request.
func TestClaudeCodePTYFollowUp(t *testing.T) {
	simReset(t)
	simScript(t, "anthropic-fable-strict", []map[string]any{
		{"text": "held first answer", "holdAfterChunk": 1},
		{"text": "follow-up answer"},
	})

	script := map[string]any{"steps": []map[string]any{
		{"expect": "❯", "timeout": "120s"},
		{"sleep": "1500ms"},
		{"send": "Tell me a long story\r"},
		{"simWaitHeld": "anthropic-fable-strict", "timeout": "60s"},
		{"send": "Now make it shorter\r"},
		{"simRelease": "anthropic-fable-strict"},
		// The TUI redraws with cursor control sequences, so the rendered text
		// is not a reliable needle; give the queued follow-up time to be sent.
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

	var transcript struct {
		Transcript string `json:"transcript"`
	}
	harnessctlJSON(t, &transcript, "pty",
		"-target", "claude-code",
		"-cmd", "cd /workspace && ANTHROPIC_BASE_URL=http://shaper:8080/claude-code-messages claude --model model-claude-code-messages",
		"-script", path,
		"-timeout", "240s",
	)
	requests := simRequests(t, "anthropic-fable-strict")
	if len(requests) < 2 {
		t.Fatalf("the mid-turn follow-up did not reach the upstream (%d requests)", len(requests))
	}
	delivered := false
	for _, request := range requests[1:] {
		if strings.Contains(string(request.body(t)), "make it shorter") {
			delivered = true
			break
		}
	}
	if !delivered {
		t.Errorf("no upstream request after the first carries the mid-turn follow-up (%d requests; last %s)",
			len(requests), truncate(string(requests[len(requests)-1].body(t)), 1200))
	}
}
