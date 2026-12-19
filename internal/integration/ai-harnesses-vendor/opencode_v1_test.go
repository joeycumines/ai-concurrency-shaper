package integration

import (
	"strings"
	"testing"
	"time"
)

// TestOpencodeV1Headless drives the pinned opencode v1 CLI with the shaper's
// -opencode stealth preset, asserting the preset headers reach the upstream.
func TestOpencodeV1Headless(t *testing.T) {
	simReset(t)
	// An omitted-display thinking block (empty text, populated signature)
	// crosses the exchange.
	simScript(t, "anthropic-fable-strict", []map[string]any{{
		"text": "v1 answer", "thinking": map[string]any{"text": "hidden", "display": "omitted"},
	}})
	result := sshRun(t, "opencode-v1",
		`cd /workspace && opencode run -m shaper-messages/model-opencode-v1-messages "Say hello"`,
		180*time.Second)
	checkVendorPin(t, "opencode-v1/messages", result)
	if result.ExitCode != 0 {
		return
	}
	requests := simRequests(t, "anthropic-fable-strict")
	if len(requests) == 0 {
		t.Fatalf("no upstream request recorded (stdout %q stderr %q)", result.Stdout, result.Stderr)
	}
	beforeResume := len(simRequests(t, "anthropic-fable-strict"))
	second := sshRun(t, "opencode-v1",
		`cd /workspace && opencode run -c -m shaper-messages/model-opencode-v1-messages "Continue"`,
		180*time.Second)
	checkVendorPin(t, "opencode-v1/messages_second", second)
	requests = simRequests(t, "anthropic-fable-strict")
	if len(requests) <= beforeResume {
		t.Errorf("the resumed turn did not reach the upstream (%d requests)", len(requests))
	} else if !strings.Contains(string(requests[beforeResume].body(t)), "Say hello") {
		t.Errorf("the resumed request does not carry the prior history: %s", truncate(string(requests[beforeResume].body(t)), 1200))
	}
	userAgent := ""
	client := ""
	for name, value := range requests[0].Headers {
		switch strings.ToLower(name) {
		case "user-agent":
			userAgent = value
		case "x-opencode-client":
			client = value
		}
	}
	// The preset asserts the first-party values exactly (its pinned default
	// User-Agent and client attribution); the CLI's own values would differ.
	if userAgent != "opencode/1.18.35" {
		t.Errorf("the -opencode preset's User-Agent was not observed upstream: %q", userAgent)
	}
	if client != "cli" {
		t.Errorf("the -opencode preset's x-opencode-client was not observed upstream: %q (headers %v)", client, requests[0].Headers)
	}
}
