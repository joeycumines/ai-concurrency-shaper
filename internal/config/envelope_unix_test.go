//go:build unix

package config

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"io"
	"io/fs"
	"log"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"time"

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

// TestInitEnvelopeKeyFileRefusesPlantedSymlink proves the read that adopts a
// concurrent winner refuses a symlink that appeared after the first check, even
// one to a usable key in the same directory.
func TestInitEnvelopeKeyFileRefusesPlantedSymlink(t *testing.T) {
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "other.key"), []byte(testKey("planted")+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	keys, err := initEnvelopeKeyFileWithLink(filepath.Join(dir, "envelope.key"), func(oldname, newname string) error {
		if err := os.Symlink("other.key", newname); err != nil {
			t.Fatal(err)
		}
		return os.Link(oldname, newname)
	})
	if err == nil || keys != nil {
		t.Fatalf("a planted symlink was adopted: %d keys, %v", len(keys), err)
	}
}

// TestEnvelopeDirectorySyncTolerance proves a filesystem that cannot sync a
// directory does not fail a start whose key is already published, while a real
// I/O failure still does.
func TestEnvelopeDirectorySyncTolerance(t *testing.T) {
	var logged bytes.Buffer
	old := log.Writer()
	log.SetOutput(&logged)
	defer log.SetOutput(old)
	for _, unsupported := range []error{syscall.EINVAL, syscall.ENOTSUP, syscall.ENOSYS} {
		logged.Reset()
		if err := envelopeDirSyncResult("/keys", &fs.PathError{Op: "sync", Path: ".", Err: unsupported}); err != nil {
			t.Errorf("%v failed the start: %v", unsupported, err)
		}
		if !strings.Contains(logged.String(), "/keys") {
			t.Errorf("%v was not logged", unsupported)
		}
	}
	if err := envelopeDirSyncResult("/keys", &fs.PathError{Op: "sync", Path: ".", Err: syscall.EIO}); !errors.Is(err, syscall.EIO) {
		t.Fatalf("an I/O failure = %v, want it returned", err)
	}
}

// TestReloadEnvelopeKeysInterruptsBlockedRead proves a key source that never
// opens cannot outlast the reload's context: the reload returns and keeps the
// previous keyring.
func TestReloadEnvelopeKeysInterruptsBlockedRead(t *testing.T) {
	path := filepath.Join(t.TempDir(), "envelope.fifo")
	if err := syscall.Mkfifo(path, 0o600); err != nil {
		t.Fatal(err)
	}
	written := make(chan error, 1)
	go func() { written <- os.WriteFile(path, []byte(testKey("fifo")+"\n"), 0) }()
	cfg, _, err := envelopeFixture(t, "-transcode-envelope-key", "file:"+path)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(cfg.Close)
	if err := <-written; err != nil {
		t.Fatal(err)
	}
	before := cfg.keyring.Load()

	// Nothing writes the FIFO now, so opening it blocks.
	ctx, cancel := context.WithTimeout(context.Background(), 100*time.Millisecond)
	defer cancel()
	reloaded := make(chan error, 1)
	go func() { reloaded <- cfg.ReloadEnvelopeKeys(ctx) }()
	select {
	case err := <-reloaded:
		if !errors.Is(err, context.DeadlineExceeded) {
			t.Errorf("blocked reload = %v, want the context error", err)
		}
	case <-time.After(10 * time.Second):
		t.Error("the blocked key read outlasted the reload context")
	}
	// Release the abandoned open.
	if writer, err := os.OpenFile(path, os.O_WRONLY|syscall.O_NONBLOCK, 0); err == nil {
		writer.Close()
	}
	if t.Failed() {
		return
	}
	if after := cfg.keyring.Load(); after != before {
		t.Fatalf("an interrupted reload published generation %d", after.Generation)
	}
}

// TestEnvelopeHelperFailureNamesCause proves a failed exec: helper is reported
// by kind, for both the key and the store credential, without its arguments or
// output.
func TestEnvelopeHelperFailureNamesCause(t *testing.T) {
	const secret = "helper-secret"
	source := func(argv ...string) string {
		raw, err := json.Marshal(append(argv, secret))
		if err != nil {
			t.Fatal(err)
		}
		return string(raw)
	}
	plain := writeEnvelopeFile(t, "not-executable", "")
	for name, tc := range map[string]struct {
		argument string
		timeout  time.Duration
		want     string
	}{
		"exit status":    {source("/bin/sh", "-c", `echo "$0"; exit 7`), 0, "status 7"},
		"signal":         {source("/bin/sh", "-c", `kill -9 $$`), 0, "signal"},
		"timeout":        {source("/bin/sh", "-c", `echo "$0"; exec sleep 30`), 50 * time.Millisecond, "50ms"},
		"not found":      {source(filepath.Join(t.TempDir(), "absent")), 0, "not found"},
		"not executable": {source(plain), 0, "not executable"},
	} {
		t.Run(name, func(t *testing.T) {
			_, err := loadExecEnvelopeKey(context.Background(), tc.argument, tc.timeout)
			if err == nil || !strings.Contains(err.Error(), tc.want) || strings.Contains(err.Error(), secret) {
				t.Fatalf("key helper error = %v, want one naming %q without its arguments", err, tc.want)
			}
			if tc.timeout != 0 {
				return
			}
			_, err = resolveStoreCredential(context.Background(), "exec:"+tc.argument)
			if err == nil || !strings.Contains(err.Error(), tc.want) || strings.Contains(err.Error(), secret) {
				t.Fatalf("store helper error = %v, want one naming %q without its arguments", err, tc.want)
			}
		})
	}
}

// TestStoreTimeoutDoesNotBoundCredentialHelper proves the per-operation store
// timeout leaves a slower credential command alone.
func TestStoreTimeoutDoesNotBoundCredentialHelper(t *testing.T) {
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer listener.Close()
	go func() {
		conn, err := listener.Accept()
		if err != nil {
			return
		}
		defer conn.Close()
		// One reply each for AUTH and PING.
		buffer := make([]byte, 512)
		for _, reply := range []string{"+OK\r\n", "+PONG\r\n"} {
			if _, err := conn.Read(buffer); err != nil {
				return
			}
			if _, err := io.WriteString(conn, reply); err != nil {
				return
			}
		}
	}()
	source, _ := execAuthSource(t, "sleep 1.5; echo store-credential")
	store, err := newReferenceStore(context.Background(), envelopeSettings{
		Store:        "redis://" + listener.Addr().String(),
		StoreAuth:    source,
		StoreTimeout: time.Second,
	})
	if err != nil {
		t.Fatalf("a helper slower than one store operation failed the start: %v", err)
	}
	if err := store.Close(); err != nil {
		t.Fatal(err)
	}
}
