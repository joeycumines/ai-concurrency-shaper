package main

import (
	"bytes"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestFlowReplayOutputsPrivacySafeFingerprintsOnly(t *testing.T) {
	dir := t.TempDir()
	cleanRec := `{"client_protocol":"messages","upstream_protocol":"chat-completions","client_body":{"model":"m","max_tokens":32,"messages":[{"role":"user","content":"PRIVATE_USER_SECRET_XYZ"}]}}`
	if err := os.WriteFile(filepath.Join(dir, "001.json"), []byte(cleanRec), 0o600); err != nil {
		t.Fatal(err)
	}
	var stdout, stderr bytes.Buffer
	code := run([]string{"-dir", dir}, &stdout, &stderr)
	if code != 0 {
		t.Fatalf("clean replay exited %d: stdout=%s stderr=%s", code, stdout.String(), stderr.String())
	}
	if strings.Contains(stdout.String(), "PRIVATE_USER_SECRET_XYZ") || strings.Contains(stderr.String(), "PRIVATE_USER_SECRET_XYZ") {
		t.Fatalf("prompt content leaked: %s %s", stdout.String(), stderr.String())
	}
	if !strings.Contains(stdout.String(), "replayed=1 distinct_fingerprints=0") {
		t.Fatalf("unexpected summary: %s", stdout.String())
	}
}
