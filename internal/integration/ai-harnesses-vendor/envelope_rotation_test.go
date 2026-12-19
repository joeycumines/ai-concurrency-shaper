package integration

// Live envelope-key rotation for the vendor CLI suites: the shared key file is
// rewritten and the shaper is sent a real SIGHUP between turns.

import (
	"crypto/rand"
	"encoding/base64"
	"os"
	"os/exec"
	"testing"
)

// envelopeKeyFile is the shared key file mounted into the shaper and the driver.
const envelopeKeyFile = "/keys/envelope.key"

// rotateEnvelopeKey performs the two-step zero-downtime rotation
// [old] -> [old, new] -> [new, old], signalling the shaper after each write.
// In-flight requests finish on their pinned snapshot; the next turn can open
// envelopes sealed under either key.
func rotateEnvelopeKey(t *testing.T) {
	t.Helper()
	current, err := os.ReadFile(envelopeKeyFile)
	if err != nil {
		t.Fatalf("read envelope key file: %v", err)
	}
	if len(current) > 0 && current[len(current)-1] != '\n' {
		current = append(current, '\n')
	}
	fresh := make([]byte, 32)
	if _, err := rand.Read(fresh); err != nil {
		t.Fatal(err)
	}
	next := base64.StdEncoding.EncodeToString(fresh)
	write := func(content string) {
		t.Helper()
		if err := os.WriteFile(envelopeKeyFile, []byte(content), 0o600); err != nil {
			t.Fatalf("write envelope key file: %v", err)
		}
		sighup(t)
	}
	write(string(current) + next + "\n")
	write(next + "\n" + string(current))
}

// sighup sends a real SIGHUP to the shaper through the shared PID namespace.
func sighup(t *testing.T) {
	t.Helper()
	cmd := exec.Command("harnessctl", "signal", "-process", "ai-concurrency-shaper", "-sig", "HUP")
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("signal shaper: %v (%s)", err, out)
	}
}
