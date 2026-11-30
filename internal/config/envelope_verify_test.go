package config

import (
	"os"
	"path/filepath"
	"testing"
)

func TestTranscodeEnvelopeKeyAndVerifyFlags(t *testing.T) {
	tmp := t.TempDir()
	key1Path := filepath.Join(tmp, "k1")
	key2Path := filepath.Join(tmp, "k2")
	if err := os.WriteFile(key1Path, []byte("primary-envelope-secret-key\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(key2Path, []byte("rotated-envelope-secret-key\n"), 0o600); err != nil {
		t.Fatal(err)
	}

	cfg, err := Parse([]string{
		"-upstream", "https://api.example.com",
		"-transcode-messages-chat",
		"-transcode-envelope-key", "file:" + key1Path,
		"-transcode-envelope-key", "file:" + key2Path,
		"-transcode-verify", "observe",
	})
	if err != nil {
		t.Fatalf("ParseArgs: %v", err)
	}
	if err := cfg.ResolveAndValidate(); err != nil {
		t.Fatalf("ResolveAndValidate: %v", err)
	}
	mappings := cfg.Providers[0].TranscodeMappings()
	if len(mappings) == 0 {
		t.Fatal("expected transcode mapping")
	}
	m := mappings[0].Mapping
	if m.EnvelopeCodec == nil || m.AccountScopeDigest == "" {
		t.Fatalf("expected envelope codec and account scope digest, got %+v", m)
	}
	if m.VerifyMode != "observe" {
		t.Fatalf("VerifyMode = %q, want observe", m.VerifyMode)
	}
	tok, err := m.SealReasoning("gpt-5", "responses_reasoning", []byte("opaque"))
	if err != nil {
		t.Fatalf("SealReasoning: %v", err)
	}
	got, err := m.OpenReasoning("gpt-5", "responses_reasoning", tok)
	if err != nil || string(got) != "opaque" {
		t.Fatalf("OpenReasoning: %q, %v", got, err)
	}

	// Invalid verify mode fails validation.
	cfgBad, err := Parse([]string{
		"-upstream", "https://api.example.com",
		"-transcode-messages-chat",
		"-transcode-verify", "enforce",
	})
	if err != nil {
		t.Fatalf("ParseArgs bad: %v", err)
	}
	if err := cfgBad.ResolveAndValidate(); err == nil {
		t.Fatal("expected invalid -transcode-verify mode to fail")
	}
}
