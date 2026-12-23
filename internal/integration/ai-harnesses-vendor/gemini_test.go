package integration

import (
	"strings"
	"testing"
	"time"
)

// geminiEnv is the per-direction environment for the Gemini CLI. The base URL
// is the shaper mount prefix for that direction.
func geminiEnv(direction string) string {
	return `GOOGLE_GEMINI_BASE_URL=http://shaper:8080/gemini-cli-` + direction + ` GEMINI_API_KEY=test-key`
}

// vendorPin is the pinned CURRENT behaviour of one CLI direction.
type vendorPin struct {
	exitOK bool
	// exitAny records a nondeterministic exit code: both outcomes were observed
	// on identical code, so the pin asserts everything else and reports the exit.
	exitAny bool
}

// vendorPins records directions whose current behaviour differs from the
// default (a clean exit). Filled only from observed runs.
var vendorPins = map[string]vendorPin{
	// The pre-rework Gemini client stream renders a final chunk whose
	// content carries parts: null; the real Gemini CLI crashes on it
	// (TypeError: null is not an object (evaluating 'content.parts.length')).
	// The pre-rework proxy cannot serve these cross directions.
	"copilot_to_interactions": {exitOK: false},
	// OBSERVED FLAKY: the Gemini CLI's exit code races its own startup/shutdown
	// bookkeeping; both outcomes were observed on identical code, so the exit
	// code is reported, not pinned, and the exchange assertions carry the test.
	"gemini-cli_to_chat":         {exitAny: true},
	"gemini-cli_to_responses":    {exitAny: true},
	"gemini-cli_to_interactions": {exitAny: true},
}

// toolPin is the pinned outcome of one tool-loop direction.
type toolPin struct {
	exitOK       bool
	toolExecuted bool
}

// toolLoopPins records tool loops whose current behaviour differs from the
// default (a clean exit with a real /workspace tool effect).
var toolLoopPins = map[string]toolPin{
	// These CLIs exited cleanly but left no tool side effect in /workspace
	// under the pre-rework proxy; the test asserts exactly that observation.
	// (gemini-cli's tool loop now executes: the simulator reads the
	// parametersJsonSchema spelling the shaper renders.)
	"opencode/tool_loop":    {exitOK: true},
	"opencode-v1/tool_loop": {exitOK: true},
	"copilot/tool_loop":     {exitOK: true},
}

// expectToolPin resolves a tool-loop direction's pin.
func expectToolPin(key string) toolPin {
	if pin, ok := toolLoopPins[key]; ok {
		return pin
	}
	return toolPin{exitOK: true, toolExecuted: true}
}

// unreachedPins records pinned failures where the CLI never contacted the
// shaper (a CLI-side failure, not a proxy limitation).
var unreachedPins = map[string]bool{}

// expectVendor resolves a direction's pin.
func expectVendor(key string) vendorPin {
	if pin, ok := vendorPins[key]; ok {
		return pin
	}
	return vendorPin{exitOK: true}
}

// TestGeminiCLIHeadless drives the pinned Gemini CLI headlessly in its native
// direction and a cross direction.
func TestGeminiCLIHeadless(t *testing.T) {
	t.Run("native_gemini", func(t *testing.T) {
		simReset(t)
		simScript(t, "gemini-gc-strict-v4", []map[string]any{
			{"text": "gemini first answer"},
			{"text": "gemini second answer"},
		})
		result := sshRun(t, "gemini-cli",
			`cd /workspace && `+geminiEnv("gemini")+` gemini -p "Say hello" -m model-gemini-cli-gemini -y`,
			150*time.Second)
		checkVendorPin(t, "gemini-cli/native_gemini", result)
		requests := simRequests(t, "gemini-gc-strict-v4")
		if len(requests) == 0 {
			t.Fatalf("no upstream request recorded (stdout %q stderr %q)", result.Stdout, result.Stderr)
		}
		// Gemini carries the model in the path, not the body.
		if !strings.Contains(requests[0].Path, "wire-gemini-cli-gemini") {
			t.Errorf("upstream path did not carry the resolved model: %s", requests[0].Path)
		}
		beforeResume := len(simRequests(t, "gemini-gc-strict-v4"))
		second := sshRun(t, "gemini-cli",
			`cd /workspace && `+geminiEnv("gemini")+` gemini -p "Continue" -m model-gemini-cli-gemini -y -r latest`,
			150*time.Second)
		checkVendorPin(t, "gemini-cli/native_gemini_second", second)
		requests = simRequests(t, "gemini-gc-strict-v4")
		if len(requests) <= beforeResume {
			t.Errorf("the resumed turn did not reach the upstream (%d requests)", len(requests))
		} else if !strings.Contains(string(requests[beforeResume].body(t)), "Say hello") {
			t.Errorf("the resumed request does not carry the prior history: %s", truncate(string(requests[beforeResume].body(t)), 1200))
		}
	})

	t.Run("cross_messages", func(t *testing.T) {
		simReset(t)
		simScript(t, "anthropic-fable-strict", []map[string]any{{"text": "messages answer"}})
		result := sshRun(t, "gemini-cli",
			`cd /workspace && `+geminiEnv("messages")+` gemini -p "Say hello" -m model-gemini-cli-messages -y`,
			150*time.Second)
		checkVendorPin(t, "gemini-cli/cross_messages", result)
		if requests := simRequests(t, "anthropic-fable-strict"); len(requests) == 0 {
			t.Errorf("no upstream request recorded for the cross direction")
		}
	})
}

// checkVendorPin compares a CLI result with its pinned outcome.
func checkVendorPin(t *testing.T, key string, result sshResult) {
	t.Helper()
	want := expectVendor(key)
	if want.exitAny {
		t.Logf("VENDOR %s exit=%d (not pinned: nondeterministic)", key, result.ExitCode)
		return
	}
	if got := result.ExitCode == 0; got != want.exitOK {
		t.Errorf("PIN VENDOR %s exitOK=%v (pinned %v; exit %d stdout %q stderr %q)",
			key, got, want.exitOK, result.ExitCode, truncate(result.Stdout, 300), truncate(result.Stderr, 3000))
	}
}

// checkToolPin compares a tool-loop result with its pinned outcome.
func checkToolPin(t *testing.T, key string, result sshResult, executed bool) {
	t.Helper()
	want := expectToolPin(key)
	got := toolPin{exitOK: result.ExitCode == 0, toolExecuted: executed}
	if got != want {
		t.Errorf("PIN VENDOR %s exitOK=%v toolExecuted=%v (pinned %v %v; exit %d stdout %q stderr %q)",
			key, got.exitOK, got.toolExecuted, want.exitOK, want.toolExecuted, result.ExitCode, truncate(result.Stdout, 300), truncate(result.Stderr, 800))
	}
}
