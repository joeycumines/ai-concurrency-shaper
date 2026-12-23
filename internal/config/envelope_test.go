package config

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"io"
	"io/fs"
	"log"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/joeycumines/ai-concurrency-shaper/internal/metrics"
	"github.com/joeycumines/ai-concurrency-shaper/internal/transcode"
)

// testKey is a deterministic, printable, non-degenerate 32-byte test key.
func testKey(seed string) string {
	const alphabet = "abcdefghijklmnopqrstuvwxyzABCDEFGHIJKLMNOPQRSTUVWXYZ0123456789"
	sum := sha256.Sum256([]byte("test-key\x00" + seed))
	out := make([]byte, 32)
	for i := range out {
		out[i] = alphabet[int(sum[i])%len(alphabet)]
	}
	return string(out)
}

// envelopeFixture builds a single-provider configuration with one transcode
// mapping and returns the effective mapping codec.
func envelopeFixture(t *testing.T, args ...string) (*Config, *transcode.ReasoningCodec, error) {
	t.Helper()
	cfg, err := Parse(append([]string{"-upstream", "https://api.example.com", "-transcode-responses-messages"}, args...))
	if err != nil {
		return nil, nil, err
	}
	if err := cfg.ResolveAndValidate(); err != nil {
		return cfg, nil, err
	}
	m := cfg.Providers[0].TranscodeMappings()
	if len(m) != 1 {
		t.Fatalf("mappings = %+v", m)
	}
	return cfg, m[0].Mapping.ReasoningCodec, nil
}

func writeEnvelopeFile(t *testing.T, name, content string) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), name)
	if err := os.WriteFile(path, []byte(content), 0o600); err != nil {
		t.Fatal(err)
	}
	return path
}

func TestTranscodeEnvelopeKey(t *testing.T) {
	good := writeEnvelopeFile(t, "good", testKey("k")+"\n")
	keyset := writeEnvelopeFile(t, "keyset", "# rotated keys, first seals\n"+testKey("a")+"\n\n"+testKey("b")+"\n")
	short := writeEnvelopeFile(t, "short", "secret")

	if _, codec, err := envelopeFixture(t); err != nil || codec == nil || !codec.Ephemeral() || codec.KeyCount() != 1 {
		t.Fatalf("no key: %v, %+v", err, codec)
	}
	if _, codec, err := envelopeFixture(t, "-transcode-envelope-key", "none"); err != nil || codec != nil {
		t.Fatalf("none: %v, %+v", err, codec)
	}
	if _, _, err := envelopeFixture(t, "-transcode-envelope-key", "none", "-transcode-envelope-key", "env:TEST_KEY"); err == nil {
		t.Fatal("none mixed with another source was accepted")
	}
	if _, codec, err := envelopeFixture(t, "-transcode-envelope-key", "file:"+good); err != nil || codec == nil || codec.Ephemeral() || codec.KeyCount() != 1 {
		t.Fatalf("single file key: %v, %+v", err, codec)
	}
	if _, codec, err := envelopeFixture(t, "-transcode-envelope-key", "file:"+good, "-transcode-envelope-key", "file:"+keyset); err != nil || codec == nil || codec.Ephemeral() || codec.KeyCount() != 3 {
		t.Fatalf("file keyset: %v, %+v", err, codec)
	}
	t.Setenv("TEST_SHORT_ENVELOPE_KEY", "short-env-secret")
	oversized := writeEnvelopeFile(t, "oversized", strings.Repeat("z", maxSecretFileBytes+1))
	for _, bad := range []string{
		"file:" + short,
		"file:" + oversized,
		"file:" + filepath.Join(t.TempDir(), "absent"),
		"env:TEST_SHORT_ENVELOPE_KEY",
		"literal-key",
		"env:",
		"exec:[\"x\"]",
		"init-file:",
	} {
		_, _, err := envelopeFixture(t, "-transcode-envelope-key", bad)
		if err == nil {
			t.Errorf("%s: nil error, want rejection", bad)
			continue
		}
		for _, leaked := range []string{"secret", "short-env-secret", "literal-key"} {
			if strings.Contains(err.Error(), leaked) {
				t.Errorf("%s: error leaked %q: %v", bad, leaked, err)
			}
		}
	}
}

func TestTranscodeEnvelopeKeyScopes(t *testing.T) {
	serverKey := writeEnvelopeFile(t, "server", testKey("s")+"\n")
	providerKey := writeEnvelopeFile(t, "provider", testKey("p")+"\n")

	// Legacy flat mode: the flag is server scope and every provider inherits.
	flat, err := Parse([]string{
		"-upstream", "https://api.example.com", "-transcode-responses-messages",
		"-transcode-envelope-key", "file:" + serverKey,
	})
	if err != nil {
		t.Fatal(err)
	}
	if len(flat.Server.TranscodeEnvelopeKeys) != 1 || len(flat.Providers[0].TranscodeEnvelopeKeys) != 0 {
		t.Fatalf("flat binding: server=%v provider=%v", flat.Server.TranscodeEnvelopeKeys, flat.Providers[0].TranscodeEnvelopeKeys)
	}
	if err := flat.ResolveAndValidate(); err != nil {
		t.Fatal(err)
	}
	if codec := flat.Providers[0].TranscodeMappings()[0].Mapping.ReasoningCodec; codec == nil || codec.Ephemeral() || codec.KeyCount() != 1 {
		t.Fatalf("flat inherited codec = %+v", codec)
	}

	// Sectioned mode: server scope before the marker, provider override after.
	sectioned, err := Parse([]string{
		"-transcode-envelope-key", "file:" + serverKey,
		"--provider=a", "-upstream", "https://a.example.com", "-prefix", "/a", "-transcode-responses-messages",
		"-transcode-envelope-key", "file:" + providerKey,
		"--provider=b", "-upstream", "https://b.example.com", "-prefix", "/b", "-transcode-responses-messages",
	})
	if err != nil {
		t.Fatal(err)
	}
	if len(sectioned.Server.TranscodeEnvelopeKeys) != 1 {
		t.Fatalf("sectioned server keys = %v", sectioned.Server.TranscodeEnvelopeKeys)
	}
	if err := sectioned.ResolveAndValidate(); err != nil {
		t.Fatal(err)
	}
	a := sectioned.Providers[0].TranscodeMappings()[0].Mapping.ReasoningCodec
	b := sectioned.Providers[1].TranscodeMappings()[0].Mapping.ReasoningCodec
	if a == nil || a.Ephemeral() || a.KeyCount() != 1 {
		t.Fatalf("provider a codec = %+v", a)
	}
	if b == nil || b.Ephemeral() || b.KeyCount() != 1 {
		t.Fatalf("provider b inherited server codec = %+v", b)
	}

	// A provider can disable envelopes while the server keeps a key.
	disabled, err := Parse([]string{
		"-transcode-envelope-key", "file:" + serverKey,
		"--provider=a", "-upstream", "https://a.example.com", "-prefix", "/a", "-transcode-responses-messages",
		"-transcode-envelope-key", "none",
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := disabled.ResolveAndValidate(); err != nil {
		t.Fatal(err)
	}
	if codec := disabled.Providers[0].TranscodeMappings()[0].Mapping.ReasoningCodec; codec != nil {
		t.Fatalf("provider none override codec = %+v", codec)
	}

	// The reverse override: a provider key wins over a server-scope none.
	enabled, err := Parse([]string{
		"-transcode-envelope-key", "none",
		"--provider=a", "-upstream", "https://a.example.com", "-prefix", "/a", "-transcode-responses-messages",
		"-transcode-envelope-key", "file:" + providerKey,
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := enabled.ResolveAndValidate(); err != nil {
		t.Fatal(err)
	}
	if codec := enabled.Providers[0].TranscodeMappings()[0].Mapping.ReasoningCodec; codec == nil || codec.Ephemeral() || codec.KeyCount() != 1 {
		t.Fatalf("provider key over server none codec = %+v", codec)
	}
}

func TestInitEnvelopeKeyFileCreatesOnce(t *testing.T) {
	path := filepath.Join(t.TempDir(), "envelope.key")
	first, err := initEnvelopeKeyFile(path)
	if err != nil || len(first) != 1 || len(first[0]) < minEnvelopeKeyBytes {
		t.Fatalf("init = %v, %v", first, err)
	}
	info, err := os.Stat(path)
	if err != nil {
		t.Fatal(err)
	}
	if runtime.GOOS != "windows" && info.Mode().Perm() != 0o600 {
		t.Fatalf("mode = %04o, want 0600", info.Mode().Perm())
	}
	second, err := initEnvelopeKeyFile(path)
	if err != nil || len(second) != 1 || string(second[0]) != string(first[0]) {
		t.Fatalf("re-read = %v, %v", second, err)
	}

	// Concurrent creates converge on the single file the winner linked.
	concurrent := filepath.Join(t.TempDir(), "envelope.key")
	var wg sync.WaitGroup
	results := make(chan string, 8)
	for range 8 {
		wg.Go(func() {
			keys, err := initEnvelopeKeyFile(concurrent)
			if err != nil {
				results <- "error: " + err.Error()
				return
			}
			results <- string(keys[0])
		})
	}
	wg.Wait()
	close(results)
	var want string
	for got := range results {
		if strings.HasPrefix(got, "error: ") {
			t.Fatal(got)
		}
		if want == "" {
			want = got
		} else if got != want {
			t.Fatal("concurrent starts read different keys")
		}
	}
	if want == "" {
		t.Fatal("no key read")
	}

	// An operator-managed file with wider permissions still opens; startup
	// warns rather than refusing to run.
	permissive := writeEnvelopeFile(t, "permissive", testKey("z")+"\n")
	if err := os.Chmod(permissive, 0o644); err != nil {
		t.Fatal(err)
	}
	if keys, err := initEnvelopeKeyFile(permissive); err != nil || string(keys[0]) != testKey("z") {
		t.Fatalf("permissive = %v, %v", keys, err)
	}
	if runtime.GOOS != "windows" {
		var warning bytes.Buffer
		old := log.Writer()
		log.SetOutput(&warning)
		defer log.SetOutput(old)
		if _, err := initEnvelopeKeyFile(permissive); err != nil {
			t.Fatal(err)
		}
		if !strings.Contains(warning.String(), "permissions 0644") {
			t.Fatalf("no permission warning: %s", warning.String())
		}
	}
}

func TestConfigCloseClearsResolvedEnvelopeState(t *testing.T) {
	cfg, codec, err := envelopeFixture(t, "-transcode-envelope-mode", "reference", "-transcode-envelope-store", "memory")
	if err != nil || codec == nil {
		t.Fatalf("resolve: %v, %+v", err, codec)
	}
	store := codec.Store
	if store == nil {
		t.Fatal("reference mode resolved no store")
	}
	cfg.Close()
	if cfg.ephemeralReasoningCodec != nil {
		t.Fatal("Close retained the ephemeral codec")
	}
	for i := range cfg.Providers[0].transcodeMappings {
		if cfg.Providers[0].transcodeMappings[i].Mapping.ReasoningCodec != nil {
			t.Fatal("Close retained a mapping codec")
		}
	}
	if err := cfg.ResolveAndValidate(); err != nil {
		t.Fatalf("re-resolve: %v", err)
	}
	again := cfg.Providers[0].TranscodeMappings()[0].Mapping.ReasoningCodec
	if again == nil || again == codec {
		t.Fatal("re-resolve did not rebuild the codec")
	}
	if again.Store == nil || again.Store == store {
		t.Fatal("re-resolve reused the reference store Close already closed")
	}
}

// TestEphemeralEnvelopeAutoWiringAcrossTurns proves the out-of-the-box path:
// a transcode configuration with no key flag gets one server-scoped codec, a
// same-process replay is lossless, and a fresh process (a different ephemeral
// key) degrades to the authenticated_thinking loss rather than a 400. Strict
// mode still refuses the miss.
func TestEphemeralEnvelopeAutoWiringAcrossTurns(t *testing.T) {
	envelopePrefix := transcode.EnvelopeEncodedFamily
	const reply = `{"id":"msg_1","type":"message","role":"assistant","model":"m","content":[{"type":"thinking","thinking":"kept","signature":"opaque"},{"type":"text","text":"answer"}],"stop_reason":"end_turn","stop_sequence":null,"usage":{"input_tokens":1,"output_tokens":2}}`

	resolve := func(extra ...string) *Config {
		t.Helper()
		cfg, err := Parse(append([]string{
			"-upstream", "https://upstream.example", "-transcode-responses-messages",
		}, extra...))
		if err != nil {
			t.Fatal(err)
		}
		if err := cfg.ResolveAndValidate(); err != nil {
			t.Fatal(err)
		}
		return cfg
	}
	handler := func(cfg *Config, received *string) *transcode.TranscodeHandler {
		t.Helper()
		mapping := cfg.Providers[0].TranscodeMappings()[0].Mapping
		if mapping.ReasoningCodec == nil {
			t.Fatal("a transcoding configuration without a key has no ephemeral codec")
		}
		return transcode.NewTranscodeHandler(transcode.HandlerConfig{
			Mapping:  mapping,
			Upstream: &url.URL{Scheme: "https", Host: "upstream.example"},
		}, func(r *http.Request) (*http.Response, error) {
			body, _ := io.ReadAll(r.Body)
			*received = string(body)
			return &http.Response{
				StatusCode: http.StatusOK,
				Header:     http.Header{"Content-Type": {"application/json"}},
				Body:       io.NopCloser(strings.NewReader(reply)),
			}, nil
		}, nil)
	}
	exchange := func(h *transcode.TranscodeHandler, body string) *httptest.ResponseRecorder {
		t.Helper()
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, httptest.NewRequest(http.MethodPost, "/v1/responses", strings.NewReader(body)))
		return rec
	}

	first := resolve()
	var received string
	rec := exchange(handler(first, &received), `{"model":"m","input":"hi","max_output_tokens":64}`)
	if rec.Code != http.StatusOK {
		t.Fatalf("first turn: %d %s", rec.Code, rec.Body)
	}
	var response struct {
		Output []struct {
			EncryptedContent string `json:"encrypted_content"`
		} `json:"output"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &response); err != nil {
		t.Fatal(err)
	}
	var token string
	for _, item := range response.Output {
		if strings.HasPrefix(item.EncryptedContent, envelopePrefix) {
			token = item.EncryptedContent
		}
	}
	if token == "" {
		t.Fatalf("first turn returned no reasoning envelope: %s", rec.Body)
	}
	continuation := `{"model":"m","max_output_tokens":64,"input":[{"type":"reasoning","encrypted_content":` + strconv.Quote(token) + `,"summary":[]},{"type":"message","role":"user","content":"next"}]}`

	// Same process and codec: the upstream gets its own artifact back.
	rec = exchange(handler(first, &received), continuation)
	if rec.Code != http.StatusOK {
		t.Fatalf("same-process continuation: %d %s", rec.Code, rec.Body)
	}
	if !strings.Contains(received, `"signature":"opaque"`) || strings.Contains(received, envelopePrefix) {
		t.Fatalf("same-process continuation lost the artifact: %s", received)
	}

	// A restart has a different ephemeral key: the observable loss, not a 400.
	restarted := resolve()
	rec = exchange(handler(restarted, &received), continuation)
	if rec.Code != http.StatusOK {
		t.Fatalf("restart continuation: %d %s", rec.Code, rec.Body)
	}
	if strings.Contains(received, "opaque") || strings.Contains(received, envelopePrefix) {
		t.Fatalf("restart forwarded a stale artifact: %s", received)
	}

	// Strict mode keeps the fail-closed refusal for the same miss.
	strict := resolve("-transcode-strict-defaults")
	if rec := exchange(handler(strict, &received), continuation); rec.Code != http.StatusBadRequest {
		t.Fatalf("strict restart: %d %s", rec.Code, rec.Body)
	}
}

func TestReasoningEnvelopeStartupModeLog(t *testing.T) {
	key := testKey("s")
	keyFile := writeEnvelopeFile(t, "log-key", key+"\n")

	var buf bytes.Buffer
	old := log.Writer()
	log.SetOutput(&buf)
	defer log.SetOutput(old)

	resolve := func(args ...string) {
		t.Helper()
		cfg, err := Parse(append([]string{"-upstream", "https://api.example.com", "-transcode-responses-messages"}, args...))
		if err != nil {
			t.Fatal(err)
		}
		if err := cfg.ResolveAndValidate(); err != nil {
			t.Fatal(err)
		}
	}
	buf.Reset()
	resolve()
	if !strings.Contains(buf.String(), "ephemeral process key") {
		t.Fatalf("ephemeral mode not logged: %s", buf.String())
	}
	buf.Reset()
	resolve("-transcode-envelope-key", "file:"+keyFile)
	if !strings.Contains(buf.String(), "key-count=1") || !strings.Contains(buf.String(), "sealing-kid=") {
		t.Fatalf("explicit mode not logged: %s", buf.String())
	}
	if strings.Contains(buf.String(), key) {
		t.Fatal("startup log leaked key material")
	}
	buf.Reset()
	resolve("-transcode-envelope-key", "none")
	if !strings.Contains(buf.String(), "reasoning envelopes disabled") {
		t.Fatalf("disabled mode not logged: %s", buf.String())
	}
}

// TestMultiProviderSiblingKeysDegradeNotRefuse proves the config-level key
// wiring for a session that moves between providers: a server-scoped shared
// key and distinct provider keys both degrade a foreign provider's envelope to
// the authenticated_thinking loss, never a hard 400. The distinct-key case is
// what the sibling-key hint exists for.
func TestMultiProviderSiblingKeysDegradeNotRefuse(t *testing.T) {
	const reply = `{"id":"msg_1","type":"message","role":"assistant","model":"m","content":[{"type":"thinking","thinking":"kept","signature":"opaque"},{"type":"text","text":"answer"}],"stop_reason":"end_turn","stop_sequence":null,"usage":{"input_tokens":1,"output_tokens":2}}`
	envelopePrefix := transcode.EnvelopeEncodedFamily
	keyA := writeEnvelopeFile(t, "a.key", testKey("a")+"\n")
	keyB := writeEnvelopeFile(t, "b.key", testKey("b")+"\n")

	resolve := func(serverKeys []string, providerKeys map[string]string) *Config {
		t.Helper()
		args := append([]string{}, serverKeys...)
		for _, name := range []string{"a", "b"} {
			args = append(args,
				"--provider="+name, "-upstream", "https://upstream.example",
				"-prefix", "/"+name, "-transcode-responses-messages",
			)
			if key := providerKeys[name]; key != "" {
				args = append(args, "-transcode-envelope-key", "file:"+key)
			}
		}
		cfg, err := Parse(args)
		if err != nil {
			t.Fatal(err)
		}
		if err := cfg.ResolveAndValidate(); err != nil {
			t.Fatal(err)
		}
		return cfg
	}
	handler := func(cfg *Config, index int, received *string) *transcode.TranscodeHandler {
		t.Helper()
		mapping := cfg.Providers[index].TranscodeMappings()[0].Mapping
		return transcode.NewTranscodeHandler(transcode.HandlerConfig{
			Mapping:  mapping,
			Upstream: &url.URL{Scheme: "https", Host: "upstream.example"},
		}, func(r *http.Request) (*http.Response, error) {
			body, _ := io.ReadAll(r.Body)
			*received = string(body)
			return &http.Response{
				StatusCode: http.StatusOK,
				Header:     http.Header{"Content-Type": {"application/json"}},
				Body:       io.NopCloser(strings.NewReader(reply)),
			}, nil
		}, nil)
	}
	sealWith := func(cfg *Config, index int) string {
		t.Helper()
		var received string
		rec := httptest.NewRecorder()
		handler(cfg, index, &received).ServeHTTP(
			rec, httptest.NewRequest(http.MethodPost, "/v1/responses", strings.NewReader(`{"model":"m","input":"hi","max_output_tokens":64}`)))
		if rec.Code != http.StatusOK {
			t.Fatalf("seal turn: %d %s", rec.Code, rec.Body)
		}
		var response struct {
			Output []struct {
				EncryptedContent string `json:"encrypted_content"`
			} `json:"output"`
		}
		if err := json.Unmarshal(rec.Body.Bytes(), &response); err != nil {
			t.Fatal(err)
		}
		for _, item := range response.Output {
			if strings.HasPrefix(item.EncryptedContent, envelopePrefix) {
				return item.EncryptedContent
			}
		}
		t.Fatalf("no envelope in %s", rec.Body)
		return ""
	}
	continuation := func(token string) string {
		return `{"model":"m","max_output_tokens":64,"input":[{"type":"reasoning","encrypted_content":` + strconv.Quote(token) + `,"summary":[]},{"type":"message","role":"user","content":"next"}]}`
	}
	openWith := func(cfg *Config, index int, body string) (int, string) {
		t.Helper()
		var received string
		rec := httptest.NewRecorder()
		handler(cfg, index, &received).ServeHTTP(
			rec, httptest.NewRequest(http.MethodPost, "/v1/responses", strings.NewReader(body)))
		return rec.Code, received
	}

	// The account axis is the upstream target and credential source, never the
	// provider's display label: one shared key serving the same upstream and
	// target restores across providers, while distinct provider keys are a
	// different account and degrade observably.
	for name, tc := range map[string]struct {
		cfg      *Config
		restored bool
	}{
		"shared server key": {
			cfg:      resolve([]string{"-transcode-envelope-key", "file:" + keyA}, nil),
			restored: true,
		},
		"distinct provider keys": {
			cfg: resolve(nil, map[string]string{"a": keyA, "b": keyB}),
		},
	} {
		t.Run(name, func(t *testing.T) {
			token := sealWith(tc.cfg, 0)
			code, received := openWith(tc.cfg, 1, continuation(token))
			if code != http.StatusOK || strings.Contains(received, envelopePrefix) {
				t.Fatalf("provider switch: %d\n%s", code, received)
			}
			if restored := strings.Contains(received, `"signature":"opaque"`); restored != tc.restored {
				t.Fatalf("artifact restored = %v, want %v: %s", restored, tc.restored, received)
			}
		})
	}
}

func TestSharedEphemeralCodecAcrossProviders(t *testing.T) {
	cfg, err := Parse([]string{
		"--provider=a", "-upstream", "https://a.example.com", "-prefix", "/a", "-transcode-responses-messages",
		"--provider=b", "-upstream", "https://b.example.com", "-prefix", "/b", "-transcode-responses-messages",
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := cfg.ResolveAndValidate(); err != nil {
		t.Fatal(err)
	}
	a := cfg.Providers[0].TranscodeMappings()[0].Mapping.ReasoningCodec
	b := cfg.Providers[1].TranscodeMappings()[0].Mapping.ReasoningCodec
	if a == nil || !a.Ephemeral() || a != b {
		t.Fatalf("providers do not share one ephemeral codec: a=%p b=%p", a, b)
	}
	if cfg.ephemeralReasoningCodec != a {
		t.Fatalf("ephemeral codec is not the config-owned instance: %p vs %p", cfg.ephemeralReasoningCodec, a)
	}
}

// TestMixedExplicitAndEphemeralSiblingClassification proves that in one
// process where one provider sets an explicit -transcode-envelope-key and a
// sibling inherits the default ephemeral key, moving a conversation in either
// direction classifies as sibling_key_hint (not ephemeral_key_mismatch): the
// envelope names a key a sibling provider holds, which is a foreign scope, and
// the hint never authenticates or restores anything.
func TestMixedExplicitAndEphemeralSiblingClassification(t *testing.T) {
	const reply = `{"id":"msg_1","type":"message","role":"assistant","model":"m","content":[{"type":"thinking","thinking":"kept","signature":"opaque"},{"type":"text","text":"answer"}],"stop_reason":"end_turn","stop_sequence":null,"usage":{"input_tokens":1,"output_tokens":2}}`
	envelopePrefix := transcode.EnvelopeEncodedFamily
	explicitKey := writeEnvelopeFile(t, "explicit.key", testKey("e")+"\n")

	cfg, err := Parse([]string{
		"--provider=explicit", "-upstream", "https://explicit.example", "-prefix", "/explicit",
		"-transcode-responses-messages", "-transcode-envelope-key", "file:" + explicitKey,
		"--provider=ephemeral", "-upstream", "https://ephemeral.example", "-prefix", "/ephemeral",
		"-transcode-responses-messages",
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := cfg.ResolveAndValidate(); err != nil {
		t.Fatal(err)
	}

	newHandler := func(index int, met *metrics.Collector, received *string) *transcode.TranscodeHandler {
		var observer transcode.EnvelopeObserver
		if met != nil {
			observer = envelopeObserverFunc(func(event transcode.EnvelopeEvent) {
				met.ObserveEnvelope(event.Op, event.Outcome, event.Reason, event.Bytes)
			})
		}
		return transcode.NewTranscodeHandler(transcode.HandlerConfig{
			Mapping:          cfg.Providers[index].TranscodeMappings()[0].Mapping,
			Upstream:         &url.URL{Scheme: "https", Host: "upstream.example"},
			EnvelopeObserver: observer,
		}, func(r *http.Request) (*http.Response, error) {
			body, _ := io.ReadAll(r.Body)
			*received = string(body)
			return &http.Response{
				StatusCode: http.StatusOK,
				Header:     http.Header{"Content-Type": {"application/json"}},
				Body:       io.NopCloser(strings.NewReader(reply)),
			}, nil
		}, nil)
	}
	sealFrom := func(index int) string {
		t.Helper()
		var received string
		rec := httptest.NewRecorder()
		newHandler(index, nil, &received).ServeHTTP(
			rec, httptest.NewRequest(http.MethodPost, "/v1/responses", strings.NewReader(`{"model":"m","input":"hi","max_output_tokens":64}`)),
		)
		if rec.Code != http.StatusOK {
			t.Fatalf("seal provider %d: %d %s", index, rec.Code, rec.Body)
		}
		var doc struct {
			Output []struct {
				EncryptedContent string `json:"encrypted_content"`
			} `json:"output"`
		}
		if err := json.Unmarshal(rec.Body.Bytes(), &doc); err != nil {
			t.Fatal(err)
		}
		for _, item := range doc.Output {
			if strings.HasPrefix(item.EncryptedContent, envelopePrefix) {
				return item.EncryptedContent
			}
		}
		t.Fatalf("provider %d emitted no envelope: %s", index, rec.Body)
		return ""
	}

	for _, tc := range []struct {
		name      string
		fromIndex int
		toIndex   int
	}{
		{"explicit to ephemeral", 0, 1},
		{"ephemeral to explicit", 1, 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			token := sealFrom(tc.fromIndex)
			continuation := `{"model":"m","max_output_tokens":64,"input":[{"type":"reasoning","encrypted_content":` + strconv.Quote(token) + `,"summary":[]},{"type":"message","role":"user","content":"next"}]}`
			met := metrics.NewCollector()
			var received string
			h := newHandler(tc.toIndex, met, &received)
			var logBuf bytes.Buffer
			rec := httptest.NewRecorder()
			func() {
				prev := log.Writer()
				log.SetOutput(&logBuf)
				defer log.SetOutput(prev)
				h.ServeHTTP(rec, httptest.NewRequest(http.MethodPost, "/v1/responses", strings.NewReader(continuation)))
			}()
			if rec.Code != http.StatusOK || strings.Contains(received, envelopePrefix) || strings.Contains(received, "opaque") {
				t.Fatalf("switch failed: code=%d body=%s", rec.Code, received)
			}
			misses := met.Snapshot().EnvelopeMisses
			if misses["sibling_key_hint"] != 1 || misses[transcode.ReasoningEnvelopeMissEphemeralKeyMismatch] != 0 {
				t.Fatalf("miss reasons = %+v, want sibling_key_hint=1 only", misses)
			}
			if !strings.Contains(logBuf.String(), "[cause: sibling_key_hint]") {
				t.Fatalf("per-request log missing sibling_key_hint cause: %s", logBuf.String())
			}
		})
	}
}

// TestEnvelopeInitFileNoPrematureDiskWrites proves that init-file:PATH does
// not create a key file on disk when validation or read-only key loading fails
// elsewhere in the same scope, in another provider, or at server scope.
func TestEnvelopeInitFileNoPrematureDiskWrites(t *testing.T) {
	absent := filepath.Join(t.TempDir(), "missing.key")
	for name, args := range map[string][]string{
		"mixed with none in same scope": {
			"-upstream", "https://api.example.com", "-transcode-responses-messages",
			"-transcode-envelope-key", "init-file:{{PATH}}",
			"-transcode-envelope-key", "none",
		},
		"later provider has invalid key syntax": {
			"--provider=a", "-upstream", "https://a.example.com", "-prefix", "/a",
			"-transcode-responses-messages", "-transcode-envelope-key", "init-file:{{PATH}}",
			"--provider=b", "-upstream", "https://b.example.com", "-prefix", "/b",
			"-transcode-responses-messages", "-transcode-envelope-key", "bogus",
		},
		"server scope has invalid key syntax": {
			"-transcode-envelope-key", "bogus",
			"--provider=a", "-upstream", "https://a.example.com", "-prefix", "/a",
			"-transcode-responses-messages", "-transcode-envelope-key", "init-file:{{PATH}}",
		},
		"later provider has missing file source": {
			"--provider=a", "-upstream", "https://a.example.com", "-prefix", "/a",
			"-transcode-responses-messages", "-transcode-envelope-key", "init-file:{{PATH}}",
			"--provider=b", "-upstream", "https://b.example.com", "-prefix", "/b",
			"-transcode-responses-messages", "-transcode-envelope-key", "file:" + absent,
		},
		"later provider has invalid transcode flag": {
			"--provider=a", "-upstream", "https://a.example.com", "-prefix", "/a",
			"-transcode-responses-messages", "-transcode-envelope-key", "init-file:{{PATH}}",
			"--provider=b", "-upstream", "https://b.example.com", "-prefix", "/b",
			"-transcode-max-request-mb", "-1",
		},
	} {
		t.Run(name, func(t *testing.T) {
			keyPath := filepath.Join(t.TempDir(), "should-not-exist.key")
			resolvedArgs := make([]string, len(args))
			for i, a := range args {
				resolvedArgs[i] = strings.ReplaceAll(a, "{{PATH}}", keyPath)
			}
			cfg, err := Parse(resolvedArgs)
			if err != nil {
				t.Fatalf("Parse: %v", err)
			}
			if err := cfg.ResolveAndValidate(); err == nil {
				t.Fatal("ResolveAndValidate succeeded, want validation error")
			}
			if _, statErr := os.Stat(keyPath); !errors.Is(statErr, fs.ErrNotExist) {
				t.Fatalf("init-file created %s prematurely despite validation failure (stat err: %v)", keyPath, statErr)
			}
		})
	}

	// Non-transcoding providers must still validate their -transcode-envelope-key flag.
	cfg, err := Parse([]string{
		"-upstream", "https://api.example.com",
		"-transcode-envelope-key", "bogus",
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := cfg.ResolveAndValidate(); err == nil {
		t.Fatal("non-transcoding provider accepted invalid -transcode-envelope-key")
	}
}

// TestRepeatedResolveAndValidateWithoutCloseRefreshesEnvelopeState proves that
// changing key flags and re-resolving without calling Close leaves no stale
// envelope state behind.
func TestRepeatedResolveAndValidateWithoutCloseRefreshesEnvelopeState(t *testing.T) {
	keyFile := writeEnvelopeFile(t, "k", testKey("k")+"\n")
	cfg, err := Parse([]string{
		"--provider=a", "-upstream", "https://a.example.com", "-prefix", "/a",
		"-transcode-responses-messages", "-transcode-envelope-key", "file:" + keyFile,
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := cfg.ResolveAndValidate(); err != nil {
		t.Fatal(err)
	}
	if codec := cfg.Providers[0].TranscodeMappings()[0].Mapping.ReasoningCodec; codec == nil || codec.Ephemeral() {
		t.Fatalf("initial codec = %+v, want explicit", codec)
	}

	// Clearing the provider override without Close must fall back cleanly to
	// the default ephemeral codec, never retaining the old explicit key.
	cfg.Providers[0].TranscodeEnvelopeKeys = nil
	if err := cfg.ResolveAndValidate(); err != nil {
		t.Fatal(err)
	}
	if codec := cfg.Providers[0].TranscodeMappings()[0].Mapping.ReasoningCodec; codec == nil || !codec.Ephemeral() {
		t.Fatalf("after clearing override without Close: codec = %+v, want ephemeral", codec)
	}
}

// TestInitEnvelopeKeyFilePublicationFailureLeavesNoDestination proves that a
// failed publication (unsupported or denied hard link) returns the underlying
// cause, leaves no destination file and no temporary residue, and that a later
// start can still create the key.
func TestInitEnvelopeKeyFilePublicationFailureLeavesNoDestination(t *testing.T) {
	// A filesystem without hard links falls back to the locked rename, so the
	// key is still created. A genuine permission denial propagates, leaving
	// only the coordination lockfile behind.
	t.Run("unsupported link falls back to rename", func(t *testing.T) {
		dir := t.TempDir()
		path := filepath.Join(dir, "envelope.key")
		keys, err := initEnvelopeKeyFileWithLink(path, func(_, _ string) error {
			return errors.ErrUnsupported
		})
		if err != nil || len(keys) != 1 {
			t.Fatalf("init returned %d keys, %v; want the rename fallback to succeed", len(keys), err)
		}
		if _, err := os.Stat(path); err != nil {
			t.Fatalf("the key file was not published: %v", err)
		}
	})
	t.Run("permission failure propagates", func(t *testing.T) {
		dir := t.TempDir()
		path := filepath.Join(dir, "envelope.key")
		keys, err := initEnvelopeKeyFileWithLink(path, func(_, _ string) error {
			return fs.ErrPermission
		})
		if !errors.Is(err, fs.ErrPermission) || keys != nil {
			t.Fatalf("init returned %d keys, %v; want publication failure %v", len(keys), err, fs.ErrPermission)
		}
		entries, err := os.ReadDir(dir)
		if err != nil {
			t.Fatal(err)
		}
		for _, entry := range entries {
			if entry.Name() != "envelope.key.lock" {
				t.Fatalf("failed publication left %q", entry.Name())
			}
		}
		keys, err = initEnvelopeKeyFile(path)
		if err != nil || len(keys) != 1 {
			t.Fatalf("retry after publication failure returned %d keys: %v", len(keys), err)
		}
	})
}

// TestInitEnvelopeKeyFilePreservesExistingFile proves an existing file is
// loaded (when valid) or refused immediately (when empty or too short) without
// any attempt to publish a replacement, and is never modified.
func TestInitEnvelopeKeyFilePreservesExistingFile(t *testing.T) {
	for name, content := range map[string]string{
		"valid": testKey("k") + "\n",
		"empty": "",
		"short": "short\n",
	} {
		t.Run(name, func(t *testing.T) {
			path := writeEnvelopeFile(t, "existing.key", content)
			keys, err := initEnvelopeKeyFileWithLink(path, func(_, _ string) error {
				t.Fatal("initializing an existing file attempted to publish a new key")
				return errors.ErrUnsupported
			})
			if name == "valid" {
				if err != nil || len(keys) != 1 || string(keys[0]) != testKey("k") {
					t.Fatalf("existing key was not loaded: count=%d, err=%v", len(keys), err)
				}
			} else if err == nil || keys != nil {
				t.Fatalf("invalid existing file returned %d keys, %v", len(keys), err)
			}
			got, err := os.ReadFile(path)
			if err != nil || string(got) != content {
				t.Fatalf("existing file was changed: %v", err)
			}
		})
	}
}

// TestInitEnvelopeKeyFileReadsConcurrentWinner proves that a creator losing
// the publication race to another complete file loads the winner's key and
// leaves no temporary residue behind.
func TestInitEnvelopeKeyFileReadsConcurrentWinner(t *testing.T) {
	want := testKey("w")
	winner := writeEnvelopeFile(t, "winner.key", want+"\n")
	dir := t.TempDir()
	path := filepath.Join(dir, "envelope.key")
	keys, err := initEnvelopeKeyFileWithLink(path, func(oldname, newname string) error {
		if err := os.Link(winner, newname); err != nil {
			t.Fatal(err)
		}
		return os.Link(oldname, newname)
	})
	if err != nil || len(keys) != 1 || string(keys[0]) != want {
		t.Fatalf("concurrent winner was not loaded: count=%d, err=%v", len(keys), err)
	}
	entries, err := os.ReadDir(dir)
	if err != nil {
		t.Fatal(err)
	}
	names := make([]string, 0, len(entries))
	for _, entry := range entries {
		names = append(names, entry.Name())
	}
	slices.Sort(names)
	if !slices.Equal(names, []string{"envelope.key", "envelope.key.lock"}) {
		t.Fatalf("losing creator left residue %v, want only the winner and the lock file", names)
	}
}

// envelopeObserverFunc adapts a function to transcode.EnvelopeObserver.
type envelopeObserverFunc func(transcode.EnvelopeEvent)

func (f envelopeObserverFunc) ObserveEnvelope(event transcode.EnvelopeEvent) { f(event) }

// TestEnvelopeTuningDualFlags proves the envelope tuning flags reach the codec
// at server scope, are overridden per provider, and refuse negative values.
func TestEnvelopeTuningDualFlags(t *testing.T) {
	cfg, err := Parse([]string{
		"-transcode-envelope-max-request-bytes", "9000000",
		"-transcode-envelope-pad",
		"--provider=a", "-upstream", "https://a.example.com", "-prefix", "/a", "-transcode-responses-messages",
		"-transcode-envelope-max-request-bytes", "3000000",
		"--provider=b", "-upstream", "https://b.example.com", "-prefix", "/b", "-transcode-responses-messages",
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := cfg.ResolveAndValidate(); err != nil {
		t.Fatal(err)
	}
	a := cfg.Providers[0].TranscodeMappings()[0].Mapping.ReasoningCodec
	b := cfg.Providers[1].TranscodeMappings()[0].Mapping.ReasoningCodec
	if a == nil || b == nil {
		t.Fatal("a provider has no codec")
	}
	if a.MaxRequestBytes != 3000000 {
		t.Errorf("provider a max request bytes = %d, want the explicit 3000000", a.MaxRequestBytes)
	}
	if b.MaxRequestBytes != 9000000 {
		t.Errorf("provider b max request bytes = %d, want the inherited 9000000", b.MaxRequestBytes)
	}
	if !a.Pad || !b.Pad {
		t.Errorf("the server-scope pad flag was not inherited: a=%v b=%v", a.Pad, b.Pad)
	}

	bad, err := Parse([]string{
		"-upstream", "https://api.example.com",
		"-transcode-responses-messages",
		"-transcode-envelope-max-request-bytes=-1",
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := bad.ResolveAndValidate(); err == nil || !strings.Contains(err.Error(), "-transcode-envelope-max-request-bytes") {
		t.Fatalf("negative max request bytes: error = %v, want it to name the flag", err)
	}
}

// TestEnvelopeTransportAndStoreConfig proves the transport mode and store
// flags reach the codec, and the startup validation rules reject incoherent
// combinations.
func TestEnvelopeTransportAndStoreConfig(t *testing.T) {
	resolve := func(args ...string) (*Config, error) {
		t.Helper()
		cfg, err := Parse(append([]string{"-upstream", "https://api.example.com", "-transcode-responses-messages"}, args...))
		if err != nil {
			return nil, err
		}
		return cfg, cfg.ResolveAndValidate()
	}

	cfg, err := resolve(
		"-transcode-envelope-mode", "reference",
		"-transcode-envelope-store", "memory",
		"-transcode-envelope-store-ttl", "5m",
	)
	if err != nil {
		t.Fatalf("reference over memory: %v", err)
	}
	codec := cfg.Providers[0].TranscodeMappings()[0].Mapping.ReasoningCodec
	if codec == nil || codec.Mode != transcode.EnvelopeModeReference || codec.Store == nil {
		t.Fatalf("codec = %+v, want reference mode over a store", codec)
	}
	if codec.StoreTTL != 5*time.Minute {
		t.Fatalf("store ttl = %v, want 5m", codec.StoreTTL)
	}
	// The published snapshot carries the configured codec the handler pins.
	if published := cfg.keyring.Load().Codecs["example"]; published == nil ||
		published.Mode != transcode.EnvelopeModeReference || published.Store == nil {
		t.Fatalf("published codec = %+v, want the configured reference codec", published)
	}

	if _, err := resolve("-transcode-envelope-mode", "hybrid"); err == nil || !strings.Contains(err.Error(), "-transcode-envelope-store") {
		t.Fatalf("hybrid without a store: error = %v, want it to name -transcode-envelope-store", err)
	}
	if _, err := resolve(
		"-transcode-envelope-key", "none",
		"-transcode-envelope-mode", "reference",
		"-transcode-envelope-store", "memory",
	); err == nil || !strings.Contains(err.Error(), "-transcode-envelope-key none") {
		t.Fatalf("reference with no key: error = %v, want a keyless refusal", err)
	}
	if _, err := resolve(
		"-transcode-envelope-mode", "reference",
		"-transcode-envelope-store", "postgres://db",
	); err == nil || !strings.Contains(err.Error(), "-transcode-envelope-store") {
		t.Fatalf("bad store scheme: error = %v", err)
	}
	if _, err := resolve("-transcode-envelope-mode", "sideways"); err == nil || !strings.Contains(err.Error(), "-transcode-envelope-mode") {
		t.Fatalf("bad mode: error = %v", err)
	}
	if _, err := resolve("-transcode-envelope-store-timeout=-1s"); err == nil || !strings.Contains(err.Error(), "-transcode-envelope-store-timeout") {
		t.Fatalf("negative timeout: error = %v", err)
	}
}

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
	if _, err := cfg.ReloadEnvelopeKeys(context.Background()); err != nil {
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
	if reloaded.SealKeyID != initial.SealKeyID {
		t.Fatal("rotation changed the sealing key; the first key seals")
	}

	// A corrupt file retains the prior snapshot.
	if err := os.WriteFile(keyFile, []byte("short\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := cfg.ReloadEnvelopeKeys(context.Background()); err == nil {
		t.Fatal("a corrupt key file reloaded cleanly")
	}
	retained := cfg.keyring.Load()
	if retained.Generation != 2 || retained.Codecs[effectiveName(provider)].KeyCount() != 2 {
		t.Fatalf("failed reload changed the snapshot: %+v", retained)
	}
}

// TestServerCollectorSeesReferenceStoreOps proves the server-scope collector
// exists before the reference stores resolve and receives their operations: a
// single sealing exchange through a reference-mode mapping records a store op.
func TestServerCollectorSeesReferenceStoreOps(t *testing.T) {
	const reply = `{"id":"msg_1","type":"message","role":"assistant","model":"m","content":[{"type":"thinking","thinking":"kept","signature":"opaque"},{"type":"text","text":"answer"}],"stop_reason":"end_turn","stop_sequence":null,"usage":{"input_tokens":1,"output_tokens":2}}`
	cfg, err := Parse([]string{
		"-upstream", "https://api.example.com",
		"-transcode-responses-messages",
		"-transcode-envelope-mode", "reference",
		"-transcode-envelope-store", "memory",
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := cfg.ResolveAndValidate(); err != nil {
		t.Fatal(err)
	}
	mapping := cfg.Providers[0].TranscodeMappings()[0].Mapping
	handler := transcode.NewTranscodeHandler(transcode.HandlerConfig{
		Mapping:  mapping,
		Upstream: &url.URL{Scheme: "https", Host: "upstream.example"},
	}, func(*http.Request) (*http.Response, error) {
		return &http.Response{
			StatusCode: http.StatusOK,
			Header:     http.Header{"Content-Type": {"application/json"}},
			Body:       io.NopCloser(strings.NewReader(reply)),
		}, nil
	}, nil)
	rec := httptest.NewRecorder()
	handler.ServeHTTP(rec, httptest.NewRequest(http.MethodPost, "/v1/responses",
		strings.NewReader(`{"model":"m","input":"hi","max_output_tokens":64}`)))
	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d: %s", rec.Code, rec.Body)
	}
	if ops := cfg.ServerCollector().Snapshot().StoreOps; len(ops) == 0 {
		t.Fatalf("the server collector saw no store operations: %+v", ops)
	}
}

func TestEnvelopeInvalidStoreConfigurationRefusedBeforeDial(t *testing.T) {
	for _, tc := range []struct {
		name string
		args []string
		flag string
	}{
		{"redis ephemeral", []string{"-transcode-envelope-store", "redis://127.0.0.1:1"}, "-transcode-envelope-key"},
		{"redis none", []string{"-transcode-envelope-store", "redis://127.0.0.1:1", "-transcode-envelope-key", "none"}, "-transcode-envelope-key"},
		{"plaintext ca", []string{"-transcode-envelope-store", "redis://127.0.0.1:1", "-transcode-envelope-store-ca", "file:/missing"}, "rediss://"},
		{"memory auth", []string{"-transcode-envelope-store", "memory", "-transcode-envelope-store-auth", "env:UNSET"}, "-transcode-envelope-store-auth"},
		{"unused spill", []string{"-transcode-envelope-spill-bytes", "100"}, "-transcode-envelope-spill-bytes"},
		{"unused single use", []string{"-transcode-envelope-reference-single-use"}, "-transcode-envelope-reference-single-use"},
		{"disabled padding", []string{"-transcode-envelope-key", "none", "-transcode-envelope-pad"}, "-transcode-envelope-key"},
		{"inverted bounds", []string{"-transcode-envelope-max-artifact-bytes", "100", "-transcode-envelope-max-request-bytes", "99"}, "-transcode-envelope-max-artifact-bytes"},
		{"fast reload", []string{"-transcode-envelope-key-reload-interval", "500ms"}, "-transcode-envelope-key-reload-interval"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			cfg, err := Parse(append([]string{"-upstream", "https://api.example.com", "-transcode-responses-messages"}, tc.args...))
			if err != nil {
				t.Fatal(err)
			}
			defer cfg.Close()
			if err := cfg.ResolveAndValidate(); err == nil || !strings.Contains(err.Error(), tc.flag) {
				t.Fatalf("got %v, want refusal naming %s", err, tc.flag)
			}
		})
	}
}

// TestRepeatedResolveReusesReferenceStores proves a re-resolve with the same
// store configuration reuses the live store instead of dialing a second pool:
// in-flight requests may still hold the first, and Close closes each once.
func TestRepeatedResolveReusesReferenceStores(t *testing.T) {
	cfg, err := Parse([]string{
		"--provider=a", "-upstream", "https://a.example.com", "-prefix", "/a",
		"-transcode-responses-messages", "-transcode-envelope-mode", "reference",
		"-transcode-envelope-store", "memory",
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := cfg.ResolveAndValidate(); err != nil {
		t.Fatal(err)
	}
	first := len(cfg.referenceStores)
	if first == 0 {
		t.Fatal("no reference store resolved")
	}
	if err := cfg.ResolveAndValidate(); err != nil {
		t.Fatal(err)
	}
	if got := len(cfg.referenceStores); got != first {
		t.Fatalf("reference stores accumulated across re-resolve without Close: %d then %d", first, got)
	}
}
