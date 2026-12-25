package config

import (
	"strings"
	"testing"

	"github.com/joeycumines/ai-concurrency-shaper/internal/transcode"
)

func TestDialectSettingsRequireReachableTarget(t *testing.T) {
	for _, tc := range []struct {
		args []string
		flag string
	}{
		{[]string{"-transcode-chat-reasoning-replay", "reasoning_content"}, "-transcode-chat-reasoning-replay"},
		{[]string{"-transcode-anthropic-thinking-block-binding", "drop_block"}, "-transcode-anthropic-thinking-block-binding"},
		{[]string{"-transcode-anthropic-thinking-cascade", "drop-all"}, "-transcode-anthropic-thinking-cascade"},
		{[]string{"-transcode-gemini-auto-continue"}, "-transcode-gemini-auto-continue"},
		{[]string{"-transcode-gemini-max-continuations", "3"}, "-transcode-gemini-max-continuations"},
		{[]string{"-transcode-gemini-signature-capacity", "12"}, "-transcode-gemini-signature-capacity"},
		{[]string{"-transcode-gemini-signature-placeholder", "raw:placeholder"}, "-transcode-gemini-signature-placeholder"},
	} {
		t.Run(tc.flag, func(t *testing.T) {
			cfg, err := Parse(append([]string{"-upstream", "https://api.example.com", "-transcode-messages-responses"}, tc.args...))
			if err != nil {
				t.Fatal(err)
			}
			defer cfg.Close()
			if err := cfg.ResolveAndValidate(); err == nil || !strings.Contains(err.Error(), tc.flag) {
				t.Fatalf("ResolveAndValidate=%v, want refusal naming %s", err, tc.flag)
			}
		})
	}
}

func TestGoogleChatReplayGetsConfiguredSignatureStore(t *testing.T) {
	cfg, err := Parse([]string{"-upstream", "https://api.example.com", "-transcode-messages-chat",
		"-transcode-chat-reasoning-replay", "google_extra_content", "-transcode-gemini-signature-capacity", "12", "-transcode-envelope-key", "none"})
	if err != nil {
		t.Fatal(err)
	}
	defer cfg.Close()
	if err := cfg.ResolveAndValidate(); err != nil {
		t.Fatal(err)
	}
	mappings := cfg.Providers[0].TranscodeMappings()
	if len(mappings) != 1 || mappings[0].Mapping.UpstreamProtocol != transcode.UpstreamChatCompletions {
		t.Fatalf("unexpected mapping: %+v", mappings)
	}
	store := mappings[0].GeminiSignatures
	if store == nil || store.Capacity() != 12 {
		t.Fatalf("Google-compatible Chat route lost configured signature store: %+v", store)
	}
}

func TestGeminiUpstreamPresetsAcceptGlobalModelTable(t *testing.T) {
	for _, preset := range []string{"-transcode-responses-gemini", "-transcode-messages-gemini"} {
		t.Run(preset, func(t *testing.T) {
			cfg, err := Parse([]string{"-model-table", "model@gem=wire;via=gemini", "--provider=gem", "-upstream", "https://api.example.com", preset})
			if err != nil {
				t.Fatal(err)
			}
			defer cfg.Close()
			if err := cfg.ResolveAndValidate(); err != nil {
				t.Fatal(err)
			}
			mappings := cfg.Providers[0].TranscodeMappings()
			if len(mappings) != 1 {
				t.Fatalf("want one mapping, got %d", len(mappings))
			}
			resolved, err := mappings[0].Mapping.ModelMap.Resolve("model")
			if err != nil || resolved.UpstreamModel != "wire" {
				t.Fatalf("model resolution: %+v, %v", resolved, err)
			}
		})
	}
}
