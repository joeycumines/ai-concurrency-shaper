package integration

import (
	"strings"
	"testing"
	"time"
)

// noRestorePins records directions where the pre-rework proxy does not
// restore replayed reasoning on the return hop (a later milestone flips them).
var noRestorePins = map[string]bool{
	"opencode/model_switch_return": true,
}

// TestOpencodeModelSwitch proves a session that switches to another upstream
// and back keeps the first upstream's replay state out of the middle hop, and
// pins whether the return hop restores it (noRestorePins records the current
// no-restore outcome; a later milestone flips it).
func TestOpencodeModelSwitch(t *testing.T) {
	simReset(t)
	const origin = "responses-openai-gpt62-strict"
	const middle = "chat-deepseek-kimi-strict"
	simScript(t, origin, []map[string]any{
		{"thinking": map[string]any{"text": "origin thought"}, "text": "origin answer"},
		{"text": "origin restored answer"},
	})
	simScript(t, middle, []map[string]any{{"text": "middle answer"}})

	first := sshRun(t, "opencode",
		`cd /workspace && opencode run --standalone --auto -m shaper-messages-responses/model-opencode-responses "Start at the origin."`,
		180*time.Second)
	checkVendorPin(t, "opencode/model_switch_origin", first)
	if first.ExitCode != 0 {
		return
	}

	second := sshRun(t, "opencode",
		`cd /workspace && opencode run --standalone --auto -c -m shaper-chat/model-opencode-chat "Switch to the middle."`,
		180*time.Second)
	checkVendorPin(t, "opencode/model_switch_middle", second)
	if second.ExitCode != 0 {
		return
	}

	third := sshRun(t, "opencode",
		`cd /workspace && opencode run --standalone --auto -c -m shaper-messages-responses/model-opencode-responses "Return to the origin."`,
		180*time.Second)
	checkVendorPin(t, "opencode/model_switch_return", third)

	// The middle upstream never receives the origin's proxy carrier.
	for _, request := range simRequests(t, middle) {
		body := string(request.body(t))
		if strings.Contains(body, "YWNzLXJlYXNvbmluZy0y") || strings.Contains(body, "YWNzLWVudmVsb3Bl") {
			t.Errorf("the middle upstream received a proxy envelope: %s", truncate(body, 800))
		}
	}
	if third.ExitCode == 0 {
		requests := simRequests(t, origin)
		if len(requests) < 2 {
			t.Errorf("the return turn did not reach the origin upstream (%d requests)", len(requests))
		} else {
			restored := strings.Contains(string(requests[len(requests)-1].body(t)), `"type":"reasoning"`)
			wantRestored := !noRestorePins["opencode/model_switch_return"]
			if restored != wantRestored {
				t.Errorf("PIN VENDOR opencode/model_switch_return restored=%v (pinned %v)", restored, wantRestored)
			}
		}
	}
}
