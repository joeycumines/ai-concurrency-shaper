package config

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/joeycumines/ai-concurrency-shaper/internal/transcode"
)

func TestTranscodeEnvelopeKey(t *testing.T) {
	dir := t.TempDir()
	write := func(name, content string) string {
		path := filepath.Join(dir, name)
		if err := os.WriteFile(path, []byte(content), 0o600); err != nil {
			t.Fatal(err)
		}
		return path
	}
	good, short := write("good", strings.Repeat("k", 32)+"\n"), write("short", "secret")
	resolve := func(args ...string) ([]string, *transcode.ReasoningCodec, error) {
		cfg, err := Parse(append([]string{"-upstream", "https://api.example.com", "-transcode-responses-messages"}, args...))
		if err != nil {
			return nil, nil, err
		}
		if err := cfg.ResolveAndValidate(); err != nil {
			return nil, nil, err
		}
		m := cfg.Providers[0].TranscodeMappings()
		if len(m) != 1 || m[0].ClientProtocol != transcode.ClientResponses || m[0].UpstreamProtocol != transcode.UpstreamMessages {
			t.Fatalf("mappings = %+v", m)
		}
		return []string{m[0].Mapping.ReasoningProvider, m[0].Mapping.ReasoningAccount}, m[0].Mapping.ReasoningCodec, nil
	}
	if _, codec, err := resolve(); err != nil || codec != nil {
		t.Fatalf("no key: %v, %v", codec, err)
	}
	if _, codec, err := resolve("-transcode-envelope-key", "file:"+good, "-transcode-envelope-key", "file:"+good); err != nil || codec == nil {
		t.Fatalf("file key: %v, %v", codec, err)
	}
	for _, bad := range []string{"file:" + short, "file:" + filepath.Join(dir, "absent"), "literal-key", "env:", "exec:[\"x\"]"} {
		_, _, err := resolve("-transcode-envelope-key", bad)
		if err == nil || strings.Contains(err.Error(), "secret\"") {
			t.Errorf("%s: %v", bad, err)
		}
	}
}
