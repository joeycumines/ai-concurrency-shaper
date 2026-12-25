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

// checkVendorPin asserts the CLI exited cleanly.
func checkVendorPin(t *testing.T, key string, result sshResult) {
	t.Helper()
	if result.ExitCode != 0 {
		t.Errorf("VENDOR %s exited %d (stdout %q stderr %q)",
			key, result.ExitCode, truncate(result.Stdout, 300), truncate(result.Stderr, 3000))
	}
}
