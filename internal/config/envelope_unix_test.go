//go:build unix

package config

import (
	"bytes"
	"encoding/base64"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/joeycumines/ai-concurrency-shaper/internal/transcode"
)

func TestReasoningEnvelopeKeepsExecCredentialArgumentsPrivate(t *testing.T) {
	const secret = "upstream-only-credential"
	source, _ := execAuthSource(t, `printf '%s\n' "$4"`)
	var argv []string
	if err := json.Unmarshal([]byte(strings.TrimPrefix(source, "exec:")), &argv); err != nil {
		t.Fatal(err)
	}
	command, err := json.Marshal(append(argv, secret))
	if err != nil {
		t.Fatal(err)
	}
	t.Setenv("TEST_ENVELOPE_KEY", testKey("k"))
	cfg, err := Parse([]string{
		"-upstream", "https://upstream.example",
		"-auth-source", "exec:" + string(command),
		"-auth-mode", "bearer", "-auth-source-ttl", "1h",
		"-transcode-responses-messages", "-transcode-envelope-key", "env:TEST_ENVELOPE_KEY",
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := cfg.ResolveAndValidate(); err != nil {
		t.Fatal(err)
	}
	h := transcode.NewTranscodeHandler(transcode.HandlerConfig{
		Mapping:  cfg.Providers[0].TranscodeMappings()[0].Mapping,
		Upstream: &url.URL{Scheme: "https", Host: "upstream.example"},
	}, func(r *http.Request) (*http.Response, error) {
		if r.Header.Get("X-Api-Key") != secret {
			t.Fatal("the exec credential did not authenticate the upstream request")
		}
		return &http.Response{
			StatusCode: http.StatusOK, Header: http.Header{"Content-Type": {"application/json"}},
			Body: io.NopCloser(strings.NewReader(`{"id":"msg_1","type":"message","role":"assistant","model":"m","content":[{"type":"thinking","thinking":"kept","signature":"opaque"},{"type":"text","text":"answer"}],"stop_reason":"end_turn","stop_sequence":null,"usage":{"input_tokens":1,"output_tokens":2}}`)),
		}, nil
	}, nil)
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest(http.MethodPost, "/v1/responses", strings.NewReader(`{"model":"m","input":"hi","max_output_tokens":64}`)))
	if rec.Code != http.StatusOK {
		t.Fatalf("status %d: %s", rec.Code, rec.Body)
	}
	var response struct {
		Output []struct {
			EncryptedContent string `json:"encrypted_content"`
		} `json:"output"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &response); err != nil {
		t.Fatal(err)
	}
	envelopes := 0
	for _, item := range response.Output {
		if item.EncryptedContent == "" {
			continue
		}
		envelopes++
		raw, err := base64.StdEncoding.DecodeString(item.EncryptedContent)
		if err != nil {
			t.Fatal(err)
		}
		if bytes.Contains(raw, []byte(secret)) || bytes.Contains(raw, []byte(argv[0])) {
			t.Fatal("the client can read private credential-helper arguments from the reasoning envelope")
		}
	}
	if envelopes != 1 {
		t.Fatalf("reasoning envelopes = %d, want 1", envelopes)
	}
}

// TestInitEnvelopeKeyFileSymlinkRules proves only a symlink at the LEAF key
// path is refused: a symlinked ancestor directory (macOS /var, t.TempDir) is
// followed normally.
func TestInitEnvelopeKeyFileSymlinkRules(t *testing.T) {
	realDir := t.TempDir()
	ancestor := filepath.Join(t.TempDir(), "ancestor")
	if err := os.Symlink(realDir, ancestor); err != nil {
		t.Fatalf("create ancestor symlink: %v", err)
	}
	// A symlinked ancestor is fine.
	path := filepath.Join(ancestor, "envelope.key")
	keys, err := initEnvelopeKeyFile(path)
	if err != nil || len(keys) != 1 {
		t.Fatalf("symlinked ancestor: %d keys, %v", len(keys), err)
	}
	// A leaf symlink is refused.
	leafDir := t.TempDir()
	target := filepath.Join(leafDir, "target.key")
	if err := os.WriteFile(target, []byte(testKey("leaf")+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	leaf := filepath.Join(leafDir, "envelope.key")
	if err := os.Symlink(target, leaf); err != nil {
		t.Fatal(err)
	}
	if _, err := initEnvelopeKeyFile(leaf); err == nil || !strings.Contains(err.Error(), "symlink") {
		t.Fatalf("leaf symlink error = %v, want a symlink refusal", err)
	}
}

// TestInitEnvelopeKeyFileAcceptsOperatorEdits proves the framed checksum is
// validated only in the lock path: an operator-prepended key line still loads
// through the ordinary parser.
func TestInitEnvelopeKeyFileAcceptsOperatorEdits(t *testing.T) {
	path := filepath.Join(t.TempDir(), "envelope.key")
	if _, err := initEnvelopeKeyFile(path); err != nil {
		t.Fatal(err)
	}
	original, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	// Prepend a rotated-in key, leaving a stale checksum header behind.
	edited := []byte(testKey("prepended") + "\n" + string(original))
	if err := os.WriteFile(path, edited, 0o600); err != nil {
		t.Fatal(err)
	}
	keys, err := initEnvelopeKeyFile(path)
	if err != nil || len(keys) != 2 {
		t.Fatalf("edited keyfile: %d keys, %v", len(keys), err)
	}
	// A second creator keeps the operator's file untouched.
	if _, err := initEnvelopeKeyFile(path); err != nil {
		t.Fatal(err)
	}
	after, err := os.ReadFile(path)
	if err != nil || !bytes.Equal(after, edited) {
		t.Fatalf("the edited file was modified: %v", err)
	}
}
