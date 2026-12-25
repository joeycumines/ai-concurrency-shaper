// Key lifecycle and live reload suite: two shaper replicas race an init-file
// on a shared volume, one rotates on a real SIGHUP (the driver joins its PID
// namespace) and the other on the reload interval, an exec: key helper and a
// Kubernetes-style symlinked file: source serve envelopes, a corrupt file
// rolls back, and an in-flight request completes on its pinned snapshot.
package integration

import (
	"bytes"
	"crypto/rand"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"flag"
	"fmt"
	"io"
	"log"
	"net"
	"net/http"
	"os"
	"os/exec"
	"strings"
	"sync"
	"testing"
	"time"
)

var integrationTestEnabled = flag.Bool("integration", false, "Run integration tests.")

const (
	keyFilePath    = "/keys/envelope.key"
	shaperAURL     = "http://shaper-a:8080"
	shaperBURL     = "http://shaper-b:8080"
	metricsA       = "http://shaper-a:9090"
	metricsB       = "http://shaper-b:9090"
	upstreamAddr   = ":18080"
	envelopeFamily = "YWNzLWVudmVsb3Bl"
)

// scripted is the process-wide scripted upstream.
var scripted = newScriptedUpstream()

// slowGate holds a /slow upstream request until the driver releases it.
var slowGate = struct {
	entered chan struct{}
	release chan struct{}
	once    sync.Once
}{entered: make(chan struct{}), release: make(chan struct{})}

func TestMain(m *testing.M) {
	flag.Parse()
	if len(flag.Args()) != 0 {
		log.Fatalf("unexpected arguments: %v", flag.Args())
	}
	if !*integrationTestEnabled {
		log.Println("integration tests disabled; run via Docker Compose (see integration/README.md)")
		os.Exit(0)
	}
	listener, err := net.Listen("tcp", upstreamAddr)
	if err != nil {
		log.Fatalf("listen %s: %v", upstreamAddr, err)
	}
	server := &http.Server{Handler: scripted}
	go func() {
		if err := server.Serve(listener); err != nil && err != http.ErrServerClosed {
			log.Printf("scripted upstream: %v", err)
		}
	}()
	defer server.Close()
	if err := runHarnessctl("wait",
		"-metrics", metricsA+"/metrics",
		"-metrics", metricsB+"/metrics",
		"-timeout", "180s",
	); err != nil {
		log.Fatalf("wait for dependencies: %v", err)
	}
	os.Exit(m.Run())
}

// runHarnessctl executes the driver helper.
func runHarnessctl(args ...string) error {
	cmd := exec.Command("harnessctl", args...)
	var stdout, stderr bytes.Buffer
	cmd.Stdout = &stdout
	cmd.Stderr = &stderr
	if err := cmd.Run(); err != nil {
		return fmt.Errorf("harnessctl %v: %w (stdout %q stderr %q)", args, err, stdout.String(), stderr.String())
	}
	return nil
}

// scriptedUpstream serves one Responses endpoint per provider path and records
// every request. The /slow path blocks until the driver releases it.
type scriptedUpstream struct {
	mu       sync.Mutex
	requests map[string][][]byte
}

func newScriptedUpstream() *scriptedUpstream {
	return &scriptedUpstream{requests: map[string][][]byte{}}
}

func (u *scriptedUpstream) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	body, _ := io.ReadAll(r.Body)
	u.mu.Lock()
	u.requests[r.URL.Path] = append(u.requests[r.URL.Path], body)
	u.mu.Unlock()
	if strings.HasPrefix(r.URL.Path, "/slow") {
		slowGate.once.Do(func() { close(slowGate.entered) })
		<-slowGate.release
	}
	w.Header().Set("Content-Type", "application/json")
	_, _ = io.WriteString(w, `{
		"id":"resp_up_1","object":"response","created_at":1710000000,"status":"completed","model":"wire",
		"output":[
			{"id":"rs_up_1","type":"reasoning","status":"completed","summary":[],"encrypted_content":"upstream-secret-signature"},
			{"id":"msg_up_1","type":"message","role":"assistant","status":"completed","content":[{"type":"output_text","text":"answer","annotations":[]}]}
		],
		"usage":{"input_tokens":5,"output_tokens":3,"total_tokens":8}
	}`)
}

// last returns the most recent request recorded for path.
func (u *scriptedUpstream) last(path string) string {
	u.mu.Lock()
	defer u.mu.Unlock()
	bodies := u.requests[path]
	if len(bodies) == 0 {
		return ""
	}
	return string(bodies[len(bodies)-1])
}

// post sends one JSON request and returns status and body.
func post(t *testing.T, target, body string) (int, string) {
	t.Helper()
	client := &http.Client{Timeout: 60 * time.Second}
	resp, err := client.Post(target, "application/json", strings.NewReader(body))
	if err != nil {
		t.Fatalf("POST %s: %v", target, err)
	}
	defer resp.Body.Close()
	data, err := io.ReadAll(resp.Body)
	if err != nil {
		t.Fatalf("read response: %v", err)
	}
	return resp.StatusCode, string(data)
}

// thinkingRequest asks for reasoning so the upstream returns a signed item.
func thinkingRequest() string {
	return `{"model":"m","max_tokens":64,"thinking":{"type":"enabled","budget_tokens":1024},` +
		`"messages":[{"role":"user","content":"hi"}]}`
}

// replayRequest replays a previous turn's assistant content.
func replayRequest(content json.RawMessage) string {
	return `{"model":"m","max_tokens":64,"thinking":{"type":"enabled","budget_tokens":1024},` +
		`"messages":[{"role":"user","content":"hi"},{"role":"assistant","content":` + string(content) + `},` +
		`{"role":"user","content":"next"}]}`
}

// sealTurn runs one thinking turn and returns the assistant content and its
// first envelope.
func sealTurn(t *testing.T, base, prefix string) (json.RawMessage, string) {
	t.Helper()
	status, body := post(t, base+prefix+"/v1/messages", thinkingRequest())
	if status != http.StatusOK {
		t.Fatalf("seal turn: %d %s", status, body)
	}
	var doc struct {
		Content json.RawMessage `json:"content"`
	}
	if err := json.Unmarshal([]byte(body), &doc); err != nil {
		t.Fatalf("decode seal response: %v", err)
	}
	var blocks []map[string]any
	if err := json.Unmarshal(doc.Content, &blocks); err != nil {
		t.Fatalf("decode content: %v", err)
	}
	for _, block := range blocks {
		if block["type"] == "thinking" {
			signature, _ := block["signature"].(string)
			if signature == "" {
				t.Fatalf("thinking block carries no signature: %s", body)
			}
			return doc.Content, signature
		}
	}
	t.Fatalf("no thinking block in %s", body)
	return nil, ""
}

// envelopeKid reads the key identifier from an envelope token.
func envelopeKid(t *testing.T, token string) string {
	t.Helper()
	raw, err := base64.StdEncoding.DecodeString(token)
	if err != nil {
		t.Fatalf("decode envelope: %v", err)
	}
	if len(raw) < len(envelopeFamily)+2+8 || string(raw[:len("acs-envelope")]) != "acs-envelope" {
		t.Fatalf("not a v2 envelope: %x", raw[:min(len(raw), 24)])
	}
	return hex.EncodeToString(raw[len("acs-envelope")+2 : len("acs-envelope")+2+8])
}

// freshKey returns one random printable 32-byte key line.
func freshKey(t *testing.T) string {
	t.Helper()
	raw := make([]byte, 32)
	if _, err := rand.Read(raw); err != nil {
		t.Fatal(err)
	}
	return base64.StdEncoding.EncodeToString(raw)
}

// readKeyFile returns the shared key file's content.
func readKeyFile(t *testing.T) string {
	t.Helper()
	data, err := os.ReadFile(keyFilePath)
	if err != nil {
		t.Fatalf("read key file: %v", err)
	}
	return string(data)
}

// writeKeyFile replaces the shared key file atomically enough for the shaper.
func writeKeyFile(t *testing.T, content string) {
	t.Helper()
	if err := os.WriteFile(keyFilePath, []byte(content), 0o600); err != nil {
		t.Fatalf("write key file: %v", err)
	}
}

// signalHUP sends a real SIGHUP to the shaper through the shared PID namespace.
func signalHUP(t *testing.T) {
	t.Helper()
	if err := runHarnessctl("signal", "-process", "ai-concurrency-shaper", "-sig", "HUP"); err != nil {
		t.Fatalf("signal SIGHUP: %v", err)
	}
}

// TestInitFileRace proves the two shapers racing one absent init-file converge
// on one complete framed key both can use.
func TestInitFileRace(t *testing.T) {
	content := readKeyFile(t)
	if !strings.HasPrefix(content, "# acs-keyfile-v2 sha256=") || !strings.HasSuffix(strings.TrimSpace(content), "# end") {
		t.Fatalf("the raced key file is not a complete framed record: %q", content)
	}
	sealed, handle := sealTurn(t, shaperAURL, "/p")
	if _, err := os.Stat(keyFilePath); err != nil {
		t.Fatalf("the key file vanished: %v", err)
	}
	if !strings.HasPrefix(handle, envelopeFamily) {
		t.Fatalf("the seal turn returned no envelope: %q", handle)
	}
	status, body := post(t, shaperBURL+"/p/v1/messages", replayRequest(sealed))
	if status != http.StatusOK {
		t.Fatalf("replica B replay: %d %s", status, body)
	}
	if got := scripted.last("/p/v1/responses"); !strings.Contains(got, "upstream-secret-signature") {
		t.Fatalf("replica B did not restore replica A's artifact: %.400s", got)
	}
}

// TestSIGHUPRotation proves a real SIGHUP swaps the fleet-wide keyring: the
// first key of the new file seals, and an old envelope still opens.
func TestSIGHUPRotation(t *testing.T) {
	oldFile := readKeyFile(t)
	first, firstKid := sealTurn(t, shaperAURL, "/p")

	next := freshKey(t)
	writeKeyFile(t, next+"\n"+oldFile)
	signalHUP(t)
	deadline := time.Now().Add(10 * time.Second)
	var rotatedKid string
	for time.Now().Before(deadline) {
		_, token := sealTurn(t, shaperAURL, "/p")
		rotatedKid = envelopeKid(t, token)
		if rotatedKid != firstKid {
			break
		}
		time.Sleep(100 * time.Millisecond)
	}
	if rotatedKid == firstKid {
		t.Fatal("SIGHUP did not rotate the sealing key")
	}

	// The old envelope still opens after rotation (every key verifies).
	status, body := post(t, shaperAURL+"/p/v1/messages", replayRequest(first))
	if status != http.StatusOK {
		t.Fatalf("old envelope after rotation: %d %s", status, body)
	}
	// The sealed artifact is restored: the upstream saw the reasoning item.
	if got := scripted.last("/p/v1/responses"); !strings.Contains(got, "upstream-secret-signature") {
		t.Fatalf("rotation lost an old envelope: %.400s", got)
	}
}

// TestCorruptKeyFileRollback proves a failed reload retains the previous
// snapshot: sealing keeps working and the reload error is counted.
func TestCorruptKeyFileRollback(t *testing.T) {
	good := readKeyFile(t)
	// A failure must not poison the next run's shared volume.
	t.Cleanup(func() {
		writeKeyFile(t, good)
		signalHUP(t)
	})
	_, before := sealTurn(t, shaperAURL, "/p")
	kidBefore := envelopeKid(t, before)
	writeKeyFile(t, "garbage\n")
	signalHUP(t)
	time.Sleep(500 * time.Millisecond)
	_, after := sealTurn(t, shaperAURL, "/p")
	if kid := envelopeKid(t, after); kid != kidBefore {
		t.Fatalf("a corrupt key file changed the keyring: %s then %s", kidBefore, kid)
	}
	if got := metricSeries(t, "http://shaper-a:9090", "shaper_envelope_keyring_reload_total", `result="error"`); got < 1 {
		t.Fatalf("reload error count = %v, want at least 1", got)
	}
}

// TestIntervalReload proves the second replica reloads on its interval without
// a signal.
func TestIntervalReload(t *testing.T) {
	oldFile := readKeyFile(t)
	_, token := sealTurn(t, shaperBURL, "/p")
	before := envelopeKid(t, token)
	next := freshKey(t)
	writeKeyFile(t, next+"\n"+oldFile)
	deadline := time.Now().Add(10 * time.Second)
	last := before
	for time.Now().Before(deadline) {
		_, token := sealTurn(t, shaperBURL, "/p")
		last = envelopeKid(t, token)
		if last != before {
			return
		}
		time.Sleep(200 * time.Millisecond)
	}
	t.Fatalf("the interval reload never picked up the new key (kid %s, file %q, reload success=%v error=%v)",
		last, readKeyFile(t),
		metricSeries(t, metricsB, "shaper_envelope_keyring_reload_total", `result="success"`),
		metricSeries(t, metricsB, "shaper_envelope_keyring_reload_total", `result="error"`))
}

// TestExecKeySource proves an exec: key helper serves envelopes.
func TestExecKeySource(t *testing.T) {
	_, token := sealTurn(t, shaperAURL, "/exec")
	if !strings.HasPrefix(token, envelopeFamily) {
		t.Fatalf("exec-key exchange returned no envelope: %q", token)
	}
}

// TestSymlinkSwapReload proves a file: source is re-opened by path, so a
// Kubernetes-style ..data swap plus SIGHUP picks up the new key.
func TestSymlinkSwapReload(t *testing.T) {
	_, token := sealTurn(t, shaperAURL, "/symlink")
	before := envelopeKid(t, token)
	next := freshKey(t)
	if err := os.MkdirAll("/keys/data2", 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile("/keys/data2/key", []byte(next+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	// The shaper runs unprivileged: the swapped-in key must stay readable.
	if err := os.Chmod("/keys/data2/key", 0o644); err != nil {
		t.Fatal(err)
	}
	// The atomic swap: rename a fresh symlink over the existing one.
	if err := os.Symlink("data2/key", "/keys/current.tmp"); err != nil {
		t.Fatal(err)
	}
	if err := os.Rename("/keys/current.tmp", "/keys/current"); err != nil {
		t.Fatal(err)
	}
	signalHUP(t)
	deadline := time.Now().Add(10 * time.Second)
	for time.Now().Before(deadline) {
		_, token := sealTurn(t, shaperAURL, "/symlink")
		if envelopeKid(t, token) != before {
			return
		}
		time.Sleep(100 * time.Millisecond)
	}
	t.Fatalf("the symlinked key swap was not picked up (kid %s, reload success=%v error=%v)",
		before,
		metricSeries(t, metricsA, "shaper_envelope_keyring_reload_total", `result="success"`),
		metricSeries(t, metricsA, "shaper_envelope_keyring_reload_total", `result="error"`))
}

// TestInFlightRequestCompletesOnPinnedSnapshot proves a request already in
// flight when the keyring rotates finishes with its pinned old snapshot.
func TestInFlightRequestCompletesOnPinnedSnapshot(t *testing.T) {
	oldFile := readKeyFile(t)
	_, before := sealTurn(t, shaperAURL, "/p")
	pinnedKid := envelopeKid(t, before)

	// Start a request that blocks in the upstream.
	type result struct {
		status int
		body   string
		err    error
	}
	done := make(chan result, 1)
	go func() {
		client := &http.Client{Timeout: 60 * time.Second}
		resp, err := client.Post(shaperAURL+"/slow/v1/messages", "application/json", strings.NewReader(thinkingRequest()))
		if err != nil {
			done <- result{err: err}
			return
		}
		defer resp.Body.Close()
		data, err := io.ReadAll(resp.Body)
		done <- result{status: resp.StatusCode, body: string(data), err: err}
	}()
	select {
	case <-slowGate.entered:
	case <-time.After(10 * time.Second):
		t.Fatal("the slow request never reached the upstream")
	}

	// Rotate while it is in flight, and wait until the rotated keyring is
	// actually active before releasing the slow upstream: otherwise the request
	// can finish before the reload lands and the pinned-snapshot assertion
	// proves nothing.
	writeKeyFile(t, freshKey(t)+"\n"+oldFile)
	signalHUP(t)
	reloadDeadline := time.Now().Add(10 * time.Second)
	for {
		_, token := sealTurn(t, shaperAURL, "/p")
		if envelopeKid(t, token) != pinnedKid {
			break
		}
		if time.Now().After(reloadDeadline) {
			t.Fatal("the rotated keyring never became active")
		}
		time.Sleep(50 * time.Millisecond)
	}
	close(slowGate.release)

	select {
	case res := <-done:
		if res.err != nil {
			t.Fatalf("in-flight request failed: %v", res.err)
		}
		if res.status != http.StatusOK {
			t.Fatalf("in-flight request failed: %d %s", res.status, res.body)
		}
		var doc struct {
			Content []map[string]any `json:"content"`
		}
		if err := json.Unmarshal([]byte(res.body), &doc); err != nil {
			t.Fatal(err)
		}
		for _, block := range doc.Content {
			if block["type"] == "thinking" {
				signature, _ := block["signature"].(string)
				if kid := envelopeKid(t, signature); kid != pinnedKid {
					t.Fatalf("in-flight request sealed with %s, want its pinned %s", kid, pinnedKid)
				}
				return
			}
		}
		t.Fatalf("in-flight response carried no envelope: %s", res.body)
	case <-time.After(30 * time.Second):
		t.Fatal("the in-flight request never completed")
	}
}

// metricSeries returns one metric sample value, or -1 when absent.
func metricSeries(t *testing.T, endpoint, family string, labels ...string) float64 {
	t.Helper()
	resp, err := http.Get(endpoint + "/metrics")
	if err != nil {
		t.Fatalf("scrape metrics: %v", err)
	}
	defer resp.Body.Close()
	data, err := io.ReadAll(resp.Body)
	if err != nil {
		t.Fatal(err)
	}
	for line := range strings.SplitSeq(string(data), "\n") {
		if !strings.HasPrefix(line, family) {
			continue
		}
		matched := true
		for _, label := range labels {
			if !strings.Contains(line, label) {
				matched = false
			}
		}
		if !matched {
			continue
		}
		fields := strings.Fields(line)
		if len(fields) != 2 {
			continue
		}
		var value float64
		if _, err := fmt.Sscanf(fields[1], "%g", &value); err == nil {
			return value
		}
	}
	return -1
}
