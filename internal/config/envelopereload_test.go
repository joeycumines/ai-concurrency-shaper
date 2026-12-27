package config

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"io/fs"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"

	"github.com/joeycumines/ai-concurrency-shaper/internal/metrics"
	"github.com/joeycumines/ai-concurrency-shaper/internal/transcode"
)

// TestEnvelopeKeyReload proves a keyring reload swaps the fleet-wide snapshot
// atomically: keys and generation advance, the sealing key follows the first
// key, and a corrupt key file retains the previous snapshot.
func TestEnvelopeKeyReload(t *testing.T) {
	keyA, keyB := testKey("a"), testKey("b")
	keyFile := writeEnvelopeFile(t, "reload.key", keyA+"\n")
	cfg, err := Parse([]string{
		"-upstream", "https://api.example.com",
		"-transcode-responses-messages",
		"-transcode-envelope-key", "file:" + keyFile,
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := cfg.ResolveAndValidate(); err != nil {
		t.Fatal(err)
	}
	if cfg.Providers[0].transcodeMappings[0].Mapping.ReasoningKeyring != cfg.keyring {
		t.Fatal("the mapping is not wired to the fleet-wide keyring")
	}
	initial := cfg.keyring.Load()
	if initial == nil || initial.Generation != 1 {
		t.Fatalf("initial snapshot = %+v", initial)
	}
	provider := cfg.Providers[0]
	initialCodec := initial.Codecs[effectiveName(provider)]
	if initialCodec == nil || initialCodec.KeyCount() != 1 {
		t.Fatalf("initial codec = %+v", initialCodec)
	}

	// Rotate: the new file carries [old, new].
	if err := os.WriteFile(keyFile, []byte(keyA+"\n"+keyB+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := cfg.ReloadEnvelopeKeys(context.Background()); err != nil {
		t.Fatalf("reload: %v", err)
	}
	reloaded := cfg.keyring.Load()
	if reloaded.Generation != 2 {
		t.Fatalf("generation = %d, want 2", reloaded.Generation)
	}
	reloadedCodec := reloaded.Codecs[effectiveName(provider)]
	if reloadedCodec == nil || reloadedCodec.KeyCount() != 2 {
		t.Fatalf("reloaded codec = %+v, want 2 keys", reloadedCodec)
	}
	if reloadedCodec.SealingKeyID() != initialCodec.SealingKeyID() {
		t.Fatal("rotation changed the sealing key; the first key seals")
	}

	// A corrupt file retains the prior snapshot.
	if err := os.WriteFile(keyFile, []byte("short\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := cfg.ReloadEnvelopeKeys(context.Background()); err == nil {
		t.Fatal("a corrupt key file reloaded cleanly")
	}
	retained := cfg.keyring.Load()
	if retained.Generation != 2 || retained.Codecs[effectiveName(provider)].KeyCount() != 2 {
		t.Fatalf("failed reload changed the snapshot: %+v", retained)
	}
}

// TestReloadRefusesMissingInitFile proves a reload never replaces a missing
// init-file: with a new key, which would strand every envelope the live key
// sealed: the reload fails, creates nothing, and keeps the previous keyring.
func TestReloadRefusesMissingInitFile(t *testing.T) {
	path := filepath.Join(t.TempDir(), "envelope.key")
	cfg, _, err := envelopeFixture(t, "-transcode-envelope-key", "init-file:"+path)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(cfg.Close)
	before := cfg.keyring.Load()
	content, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("startup did not create the key file: %v", err)
	}
	if err := os.Remove(path); err != nil {
		t.Fatal(err)
	}
	if err := cfg.ReloadEnvelopeKeys(context.Background()); !errors.Is(err, fs.ErrNotExist) {
		t.Fatalf("reload without the key file = %v, want a missing-file error", err)
	}
	if after := cfg.keyring.Load(); after != before {
		t.Fatalf("a failed reload published generation %d", after.Generation)
	}
	if _, err := os.Lstat(path); !errors.Is(err, fs.ErrNotExist) {
		t.Fatalf("the reload created a key file: %v", err)
	}

	// The same key back in place reloads.
	if err := os.WriteFile(path, content, 0o600); err != nil {
		t.Fatal(err)
	}
	if err := cfg.ReloadEnvelopeKeys(context.Background()); err != nil {
		t.Fatalf("reload with the key file restored: %v", err)
	}
	if after := cfg.keyring.Load(); after.Codecs[effectiveName(cfg.Providers[0])].SealingKeyID() != before.Codecs[effectiveName(cfg.Providers[0])].SealingKeyID() || after.Generation != before.Generation+1 {
		t.Fatalf("restored reload = %+v, want the same sealing key in a new generation", after)
	}
}

// TestCancelledReloadKeepsKeyring proves a reload whose context has ended
// publishes nothing, even though every source is readable and has changed.
func TestCancelledReloadKeepsKeyring(t *testing.T) {
	path := writeEnvelopeFile(t, "envelope.key", testKey("a")+"\n")
	cfg, _, err := envelopeFixture(t, "-transcode-envelope-key", "file:"+path)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(cfg.Close)
	before := cfg.keyring.Load()
	if err := os.WriteFile(path, []byte(testKey("b")+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	// The load and the cancellation race, so one attempt proves little.
	for range 50 {
		if err := cfg.ReloadEnvelopeKeys(ctx); !errors.Is(err, context.Canceled) {
			t.Fatalf("cancelled reload = %v, want context.Canceled", err)
		}
	}
	if after := cfg.keyring.Load(); after != before {
		t.Fatalf("a cancelled reload published generation %d", after.Generation)
	}
}

// TestHasReloadableEnvelopeKeys proves only a source an active transcoding
// scope reads, and that can change within the process, counts as reloadable.
func TestHasReloadableEnvelopeKeys(t *testing.T) {
	key := writeEnvelopeFile(t, "envelope.key", testKey("a")+"\n")
	t.Setenv("ENVELOPE_RELOAD_TEST_KEY", testKey("e"))
	upstream := []string{"-upstream", "https://api.example.com"}
	transcoding := append([]string{"-transcode-responses-messages"}, upstream...)
	for name, tc := range map[string]struct {
		args []string
		want bool
	}{
		"ephemeral":              {transcoding, false},
		"none":                   {append([]string{"-transcode-envelope-key", "none"}, transcoding...), false},
		"env":                    {append([]string{"-transcode-envelope-key", "env:ENVELOPE_RELOAD_TEST_KEY"}, transcoding...), false},
		"file":                   {append([]string{"-transcode-envelope-key", "file:" + key}, transcoding...), true},
		"init-file":              {append([]string{"-transcode-envelope-key", "init-file:" + key}, transcoding...), true},
		"file without a mapping": {append([]string{"-transcode-envelope-key", "file:" + key}, upstream...), false},
		"overridden server file": {[]string{
			"-transcode-envelope-key", "file:" + key,
			"--provider=p", "-upstream", "https://api.example.com", "-transcode-responses-messages",
			"-transcode-envelope-key", "none",
		}, false},
		"provider file": {[]string{
			"--provider=p", "-upstream", "https://api.example.com", "-transcode-responses-messages",
			"-transcode-envelope-key", "file:" + key,
		}, true},
	} {
		t.Run(name, func(t *testing.T) {
			cfg, err := Parse(tc.args)
			if err != nil {
				t.Fatal(err)
			}
			if err := cfg.ResolveAndValidate(); err != nil {
				t.Fatal(err)
			}
			t.Cleanup(cfg.Close)
			if got := cfg.HasReloadableEnvelopeKeys(); got != tc.want {
				t.Fatalf("reloadable = %v, want %v", got, tc.want)
			}
		})
	}
}

// TestReloadRefreshesEphemeralSiblings proves a provider on the process key
// still names an envelope sealed under a sibling's rotated-in key as that
// sibling's, rather than as an ephemeral key mismatch.
func TestReloadRefreshesEphemeralSiblings(t *testing.T) {
	const reply = `{"id":"msg_1","type":"message","role":"assistant","model":"m","content":[{"type":"thinking","thinking":"kept","signature":"opaque"},{"type":"text","text":"answer"}],"stop_reason":"end_turn","stop_sequence":null,"usage":{"input_tokens":1,"output_tokens":2}}`
	path := writeEnvelopeFile(t, "explicit.key", testKey("old")+"\n")
	cfg, err := Parse([]string{
		"--provider=explicit", "-upstream", "https://explicit.example", "-prefix", "/explicit",
		"-transcode-responses-messages", "-transcode-envelope-key", "file:" + path,
		"--provider=ephemeral", "-upstream", "https://ephemeral.example", "-prefix", "/ephemeral",
		"-transcode-responses-messages",
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := cfg.ResolveAndValidate(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(cfg.Close)
	exchange := func(provider int, met *metrics.Collector, body string) []byte {
		t.Helper()
		handler := transcode.NewTranscodeHandler(transcode.HandlerConfig{
			Mapping:  cfg.Providers[provider].TranscodeMappings()[0].Mapping,
			Upstream: &url.URL{Scheme: "https", Host: "upstream.example"},
			EnvelopeObserver: envelopeObserverFunc(func(event transcode.EnvelopeEvent) {
				met.ObserveEnvelope(event.Op, event.Outcome, event.Reason, event.Bytes)
			}),
		}, func(*http.Request) (*http.Response, error) {
			return &http.Response{
				StatusCode: http.StatusOK,
				Header:     http.Header{"Content-Type": {"application/json"}},
				Body:       io.NopCloser(strings.NewReader(reply)),
			}, nil
		}, nil)
		rec := httptest.NewRecorder()
		handler.ServeHTTP(rec, httptest.NewRequest(http.MethodPost, "/v1/responses", strings.NewReader(body)))
		if rec.Code != http.StatusOK {
			t.Fatalf("provider %d: %d %s", provider, rec.Code, rec.Body)
		}
		return rec.Body.Bytes()
	}

	ephemeral := cfg.keyring.Load().Codecs["ephemeral"].SealingKeyID()
	if err := os.WriteFile(path, []byte(testKey("new")+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := cfg.ReloadEnvelopeKeys(context.Background()); err != nil {
		t.Fatal(err)
	}
	if got := cfg.keyring.Load().Codecs["ephemeral"].SealingKeyID(); got != ephemeral {
		t.Fatal("the reload replaced the process key")
	}

	var sealed struct {
		Output []struct {
			EncryptedContent string `json:"encrypted_content"`
		} `json:"output"`
	}
	if err := json.Unmarshal(exchange(0, metrics.NewCollector(), `{"model":"m","input":"hi","max_output_tokens":64}`), &sealed); err != nil {
		t.Fatal(err)
	}
	var token string
	for _, item := range sealed.Output {
		if item.EncryptedContent != "" {
			token = item.EncryptedContent
		}
	}
	if token == "" {
		t.Fatal("the explicit provider emitted no envelope")
	}
	met := metrics.NewCollector()
	exchange(1, met, `{"model":"m","max_output_tokens":64,"input":[{"type":"reasoning","encrypted_content":`+strconv.Quote(token)+`,"summary":[]},{"type":"message","role":"user","content":"next"}]}`)
	misses := met.Snapshot().EnvelopeMisses
	if misses["sibling_key_hint"] != 1 || misses[transcode.ReasoningEnvelopeMissEphemeralKeyMismatch] != 0 {
		t.Fatalf("miss reasons = %+v, want sibling_key_hint=1 only", misses)
	}
}
