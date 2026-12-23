// Core v2 reasoning-envelope suite: drives the production shaper against a
// scripted upstream hosted by this process. Assertions cover envelope sealing
// and restoration, the 3-axis scope (principal, account, target), keyless
// native scrubbing, the request budget, rejections, post-commit refusal, and
// the exported metric families -- never natural-language prose.
package integration

import (
	"bytes"
	"encoding/base64"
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
	shaperURL  = "http://shaper:8080"
	metricsURL = "http://shaper:9090"
	// upstreamAddr is where the shaper reaches this driver's scripted
	// upstream (service name "main" on the compose network).
	upstreamAddr = ":18080"

	// upstreamSignature is the vendor reasoning artifact the scripted
	// upstream issues: a successful replay must return exactly this value.
	upstreamSignature = "upstream-secret-signature"

	// envelopeFamily is the v2 family prefix every proxy token starts with.
	envelopeFamily = "YWNzLWVudmVsb3Bl"
	// macOffset is the first MAC byte of an inline envelope: the 78-byte
	// outer header ends with the 32-byte MAC.
	macOffset = 78 - 32
)

// scripted is the process-wide scripted upstream.
var scripted = newScriptedUpstream()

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
	if err := runHarnessctl("wait", "-metrics", metricsURL+"/metrics", "-timeout", "120s"); err != nil {
		log.Fatalf("wait for shaper: %v", err)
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

// scriptedUpstream serves one Responses endpoint and records every request
// body per path, so the test can assert exactly what the shaper forwarded.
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

	switch {
	case strings.HasSuffix(r.URL.Path, "/v1/responses"):
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, `{
			"id":"resp_up_1","object":"response","created_at":1710000000,"status":"completed","model":"wire",
			"output":[
				{"id":"rs_up_1","type":"reasoning","status":"completed","summary":[],"encrypted_content":"`+upstreamSignature+`"},
				{"id":"msg_up_1","type":"message","role":"assistant","status":"completed","content":[{"type":"output_text","text":"answer","annotations":[]}]}
			],
			"usage":{"input_tokens":5,"output_tokens":3,"total_tokens":8,"output_tokens_details":{"reasoning_tokens":2}}
		}`)
	default:
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, `{"ok":true}`)
	}
}

// last returns the most recent request body recorded for path.
func (u *scriptedUpstream) last(path string) string {
	u.mu.Lock()
	defer u.mu.Unlock()
	bodies := u.requests[path]
	if len(bodies) == 0 {
		return ""
	}
	return string(bodies[len(bodies)-1])
}

// post sends one JSON request and returns status, content type, and body.
func post(t *testing.T, url, body string, header map[string]string) (int, string, string) {
	t.Helper()
	client := &http.Client{Timeout: 60 * time.Second}
	req, err := http.NewRequest(http.MethodPost, url, strings.NewReader(body))
	if err != nil {
		t.Fatal(err)
	}
	req.Header.Set("Content-Type", "application/json")
	for name, value := range header {
		req.Header.Set(name, value)
	}
	resp, err := client.Do(req)
	if err != nil {
		t.Fatalf("POST %s: %v", url, err)
	}
	defer resp.Body.Close()
	data, err := io.ReadAll(resp.Body)
	if err != nil {
		t.Fatalf("read response: %v", err)
	}
	return resp.StatusCode, resp.Header.Get("Content-Type"), string(data)
}

// thinkingRequest is a Messages request that asks for reasoning, so the
// scripted Responses upstream returns a signed reasoning item.
func thinkingRequest(model string) string {
	return `{"model":"` + model + `","max_tokens":64,"thinking":{"type":"enabled","budget_tokens":1024},` +
		`"messages":[{"role":"user","content":"hi"}]}`
}

// replayRequest replays the assistant content a previous turn returned.
func replayRequest(model string, content json.RawMessage) string {
	return `{"model":"` + model + `","max_tokens":64,"thinking":{"type":"enabled","budget_tokens":1024},` +
		`"messages":[{"role":"user","content":"hi"},{"role":"assistant","content":` + string(content) + `},` +
		`{"role":"user","content":"next"}]}`
}

// messagesTurn decodes a Messages response and returns its content blocks.
func messagesTurn(t *testing.T, body string) []map[string]any {
	t.Helper()
	var doc struct {
		Content []map[string]any `json:"content"`
	}
	if err := json.Unmarshal([]byte(body), &doc); err != nil {
		t.Fatalf("decode messages response: %v: %.500s", err, body)
	}
	return doc.Content
}

// thinkingSignature returns the signature of the response's first thinking
// block.
func thinkingSignature(t *testing.T, body string) string {
	t.Helper()
	for _, block := range messagesTurn(t, body) {
		if block["type"] == "thinking" {
			signature, _ := block["signature"].(string)
			if signature == "" {
				t.Fatalf("thinking block carries no signature: %s", body)
			}
			return signature
		}
	}
	t.Fatalf("no thinking block in %s", body)
	return ""
}

// sealTurn runs one thinking turn on the provider prefix and returns its
// response content and the envelope signature it carried.
func sealTurn(t *testing.T, prefix, model string) (json.RawMessage, string) {
	t.Helper()
	status, _, body := post(t, shaperURL+prefix+"/v1/messages", thinkingRequest(model), nil)
	if status != http.StatusOK {
		t.Fatalf("seal turn: %d %s", status, body)
	}
	signature := thinkingSignature(t, body)
	if !strings.HasPrefix(signature, envelopeFamily) {
		t.Fatalf("thinking signature is not a proxy envelope: %.80s", signature)
	}
	if strings.Contains(signature, upstreamSignature) {
		t.Fatal("the envelope leaks the upstream signature")
	}
	var content json.RawMessage
	var doc struct {
		Content json.RawMessage `json:"content"`
	}
	if err := json.Unmarshal([]byte(body), &doc); err != nil {
		t.Fatal(err)
	}
	content = doc.Content
	return content, signature
}

// mutateEnvelope flips one MAC byte, keeping the key identifier intact.
func mutateEnvelope(t *testing.T, token string) string {
	t.Helper()
	raw, err := base64.StdEncoding.DecodeString(token)
	if err != nil {
		t.Fatal(err)
	}
	raw[macOffset] ^= 1
	return base64.StdEncoding.EncodeToString(raw)
}

// metricsBody scrapes the shaper's /metrics endpoint.
func metricsBody(t *testing.T) string {
	t.Helper()
	resp, err := http.Get(metricsURL + "/metrics")
	if err != nil {
		t.Fatalf("scrape metrics: %v", err)
	}
	defer resp.Body.Close()
	data, err := io.ReadAll(resp.Body)
	if err != nil {
		t.Fatal(err)
	}
	return string(data)
}

// metricSeries returns the sample value of the first line matching family and
// every label fragment, or -1 when the series is absent.
func metricSeries(t *testing.T, family string, labels ...string) float64 {
	t.Helper()
	for line := range strings.SplitSeq(metricsBody(t), "\n") {
		if !strings.HasPrefix(line, family) {
			continue
		}
		matched := true
		for _, label := range labels {
			if !strings.Contains(line, label) {
				matched = false
				break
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
		if _, err := fmt.Sscanf(fields[1], "%g", &value); err != nil {
			t.Fatalf("parse metric line %q: %v", line, err)
		}
		return value
	}
	return -1
}

// TestSealAndRestore proves a signed upstream reasoning item crosses to the
// Messages client as an opaque envelope and is restored bit-exactly on replay.
func TestSealAndRestore(t *testing.T) {
	content, _ := sealTurn(t, "/a", "model-a")
	status, _, body := post(t, shaperURL+"/a/v1/messages", replayRequest("model-a", content), nil)
	if status != http.StatusOK {
		t.Fatalf("replay: %d %s", status, body)
	}
	if got := scripted.last("/a/v1/responses"); !strings.Contains(got, upstreamSignature) {
		t.Fatalf("the upstream artifact was not restored on replay: %s", got)
	}
	if got := metricSeries(t, "shaper_reasoning_envelope_operations_total", `provider="envelopes-a"`, `op="seal"`, `outcome="ok"`); got < 1 {
		t.Fatalf("seal operations = %v, want at least 1", got)
	}
	if got := metricSeries(t, "shaper_reasoning_envelope_operations_total", `provider="envelopes-a"`, `op="open"`, `outcome="ok"`); got < 1 {
		t.Fatalf("open operations = %v, want at least 1", got)
	}
	if got := metricSeries(t, "shaper_reasoning_envelope_bytes_count", `provider="envelopes-a"`, `op="open"`); got < 1 {
		t.Fatalf("open bytes count = %v, want at least 1", got)
	}
}

// TestForeignAccountDropsEnvelope proves the account axis: the same envelope
// replayed to a provider with a different credential source is dropped
// observably, never forwarded and never refused.
func TestForeignAccountDropsEnvelope(t *testing.T) {
	content, _ := sealTurn(t, "/a", "model-a")
	status, _, body := post(t, shaperURL+"/b/v1/messages", replayRequest("model-b", content), nil)
	if status != http.StatusOK {
		t.Fatalf("foreign replay: %d %s", status, body)
	}
	if got := scripted.last("/b/v1/responses"); strings.Contains(got, upstreamSignature) {
		t.Fatalf("another account restored the envelope: %s", got)
	}
	if got := metricSeries(t, "shaper_reasoning_envelope_misses_total", `provider="envelopes-b"`, `reason="account_mismatch"`); got < 1 {
		t.Fatalf("account_mismatch misses = %v, want at least 1", got)
	}
}

// TestTargetMismatchDropsEnvelope proves the target axis: a replay under a
// different resolved model does not restore the artifact.
func TestTargetMismatchDropsEnvelope(t *testing.T) {
	content, _ := sealTurn(t, "/a", "model-a")
	// Same provider and account, but model-a2 resolves another upstream model.
	status, _, body := post(t, shaperURL+"/a/v1/messages", replayRequest("model-a2", content), nil)
	if status != http.StatusOK {
		t.Fatalf("target-mismatch replay: %d %s", status, body)
	}
	if got := scripted.last("/a/v1/responses"); strings.Contains(got, upstreamSignature) {
		t.Fatalf("a different target restored the envelope: %s", got)
	}
	if got := metricSeries(t, "shaper_reasoning_envelope_misses_total", `provider="envelopes-a"`, `reason="target_mismatch"`); got < 1 {
		t.Fatalf("target_mismatch misses = %v, want at least 1", got)
	}
}

// TestNativeRouteScrubsEnvelope proves a native route strips proxy-owned
// envelopes keylessly before forwarding.
func TestNativeRouteScrubsEnvelope(t *testing.T) {
	_, signature := sealTurn(t, "/a", "model-a")
	body := `{"model":"model-a","input":[{"type":"reasoning","summary":[],"encrypted_content":"` + signature + `"},` +
		`{"type":"message","role":"user","content":"hi"}]}`
	status, _, reply := post(t, shaperURL+"/a/v1/responses", body, nil)
	if status != http.StatusOK {
		t.Fatalf("native route: %d %s", status, reply)
	}
	if got := scripted.last("/a/v1/responses"); strings.Contains(got, signature) {
		t.Fatalf("the native route forwarded the proxy envelope: %s", got)
	}
	if got := metricSeries(t, "shaper_reasoning_native_scrubbed_total", `provider="envelopes-a"`, `kind="v2"`); got < 1 {
		t.Fatalf("native scrubbed = %v, want at least 1", got)
	}
}

// TestBudgetDegradesToLoss proves the request-side work budget stops opening
// envelopes once exhausted: the first token restores, the second is dropped
// under authenticated_thinking (size_limit_exceeded), and the exchange stays
// servable instead of returning a 413.
func TestBudgetDegradesToLoss(t *testing.T) {
	_, signature := sealTurn(t, "/budget", "model-budget")
	body := `{"model":"model-budget","max_tokens":64,"messages":[{"role":"user","content":"hi"},` +
		`{"role":"assistant","content":[{"type":"thinking","thinking":"x","signature":"` + signature + `"},` +
		`{"type":"thinking","thinking":"y","signature":"` + signature + `"}]},{"role":"user","content":"next"}]}`
	status, _, reply := post(t, shaperURL+"/budget/v1/messages", body, nil)
	if status != http.StatusOK {
		t.Fatalf("over-budget status = %d, want 200 (servable): %s", status, reply)
	}
	if got := strings.Count(scripted.last("/budget/v1/responses"), upstreamSignature); got != 1 {
		t.Fatalf("restored upstream signatures = %d, want 1 (the first token): %s", got, scripted.last("/budget/v1/responses"))
	}
	if got := metricSeries(t, "shaper_reasoning_envelope_misses_total", `provider="envelopes-budget"`, `reason="size_limit_exceeded"`); got < 1 {
		t.Fatalf("size_limit_exceeded misses = %v, want at least 1", got)
	}
}

// TestTamperedEnvelopeRejected proves a MAC failure is a hard 400 and is
// counted by reason.
func TestTamperedEnvelopeRejected(t *testing.T) {
	content, signature := sealTurn(t, "/a", "model-a")
	var blocks []map[string]any
	if err := json.Unmarshal(content, &blocks); err != nil {
		t.Fatal(err)
	}
	for _, block := range blocks {
		if block["type"] == "thinking" {
			block["signature"] = mutateEnvelope(t, signature)
		}
	}
	mutated, err := json.Marshal(blocks)
	if err != nil {
		t.Fatal(err)
	}
	status, _, reply := post(t, shaperURL+"/a/v1/messages", replayRequest("model-a", mutated), nil)
	if status != http.StatusBadRequest {
		t.Fatalf("tampered envelope status = %d, want 400: %s", status, reply)
	}
	if got := metricSeries(t, "shaper_reasoning_envelope_rejections_total", `provider="envelopes-a"`, `reason="mac_mismatch"`); got < 1 {
		t.Fatalf("mac_mismatch rejections = %v, want at least 1", got)
	}
	if got := metricSeries(t, "shaper_reasoning_envelope_operations_total", `provider="envelopes-a"`, `op="open"`, `outcome="reject"`); got < 1 {
		t.Fatalf("rejected open operations = %v, want at least 1", got)
	}
}

// TestPostCommitRefusalIsDialectError proves a refusal after the queue-comment
// commit is a dialect SSE error event, not an HTTP status.
func TestPostCommitRefusalIsDialectError(t *testing.T) {
	content, signature := sealTurn(t, "/a", "model-a")
	var blocks []map[string]any
	if err := json.Unmarshal(content, &blocks); err != nil {
		t.Fatal(err)
	}
	for _, block := range blocks {
		if block["type"] == "thinking" {
			block["signature"] = mutateEnvelope(t, signature)
		}
	}
	mutated, err := json.Marshal(blocks)
	if err != nil {
		t.Fatal(err)
	}
	body := `{"model":"model-a","max_tokens":64,"stream":true,"thinking":{"type":"enabled","budget_tokens":1024},` +
		`"messages":[{"role":"user","content":"hi"},{"role":"assistant","content":` + string(mutated) + `},{"role":"user","content":"next"}]}`
	status, contentType, reply := post(t, shaperURL+"/a/v1/messages", body, map[string]string{"Accept": "text/event-stream"})
	if status != http.StatusOK || !strings.Contains(contentType, "text/event-stream") {
		t.Fatalf("committed refusal status = %d (%s): %s", status, contentType, reply)
	}
	if !strings.Contains(reply, "event: error") {
		t.Fatalf("committed refusal is not a dialect error event: %s", reply)
	}
}
