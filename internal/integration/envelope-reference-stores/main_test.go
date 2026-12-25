// Reference-handle store suite: drives real shaper replicas over real
// Redis-compatible backends (Redis 8 over TLS with an ACL user, Valkey 9,
// Redis 6.0), proving shared-store restore, authorize-then-delete semantics,
// fail-closed tampering, TTL misses, unavailable-store loss with no inline
// fallback, hybrid spillover, keyless native scrubbing, and zero stored
// plaintext. The driver hosts the scripted upstream and speaks RESP itself.
package integration

import (
	"bytes"
	"encoding/json"
	"flag"
	"fmt"
	"io"
	"log"
	"net"
	"net/http"
	"os"
	"os/exec"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"
)

var integrationTestEnabled = flag.Bool("integration", false, "Run integration tests.")

const (
	shaperA        = "http://shaper:8080"
	shaperB        = "http://shaper-b:8080"
	shaperValkey   = "http://shaper-valkey:8080"
	shaperRedis6   = "http://shaper-redis6:8080"
	shaperOutage   = "http://shaper-outage:8080"
	metricsA       = "http://shaper:9090"
	upstreamAddr   = ":18080"
	envelopeFamily = "YWNzLWVudmVsb3Bl"
)

// upstreamSignature is the small reasoning artifact the scripted upstream
// issues.
const upstreamSignature = "upstream-secret-signature"

// largeSignature is the oversized artifact (hybrid spill probe).
var largeSignature = strings.Repeat("QUFB", 4000)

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
	if err := runHarnessctl("wait",
		"-metrics", metricsA+"/metrics",
		"-metrics", "http://shaper-b:9090/metrics",
		"-metrics", "http://shaper-valkey:9090/metrics",
		"-metrics", "http://shaper-redis6:9090/metrics",
		"-metrics", "http://shaper-outage:9090/metrics",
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

// scriptedUpstream serves one Responses endpoint per provider path, records
// every request, and varies the artifact size by request content.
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
	signature := upstreamSignature
	if bytes.Contains(body, []byte("LARGE")) {
		signature = largeSignature
	}
	if strings.HasSuffix(r.URL.Path, "/v1/chat/completions") {
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, `{
			"id":"chatcmpl-1","object":"chat.completion","created":1710000000,"model":"m",
			"choices":[{"index":0,"finish_reason":"stop","message":{"role":"assistant","content":"answer"}}],
			"usage":{"prompt_tokens":3,"completion_tokens":1,"total_tokens":4}
		}`)
		return
	}
	w.Header().Set("Content-Type", "application/json")
	_, _ = io.WriteString(w, `{
		"id":"resp_up_1","object":"response","created_at":1710000000,"status":"completed","model":"wire",
		"output":[
			{"id":"rs_up_1","type":"reasoning","status":"completed","summary":[],"encrypted_content":"`+signature+`"},
			{"id":"msg_up_1","type":"message","role":"assistant","status":"completed","content":[{"type":"output_text","text":"answer","annotations":[]}]}
		],
		"usage":{"input_tokens":5,"output_tokens":3,"total_tokens":8,"output_tokens_details":{"reasoning_tokens":2}}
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

// thinkingRequest asks for reasoning so the scripted upstream returns a signed
// item; marker text selects the artifact size.
func thinkingRequest(model, marker string) string {
	return `{"model":"` + model + `","max_tokens":64,"thinking":{"type":"enabled","budget_tokens":1024},` +
		`"messages":[{"role":"user","content":"` + marker + `"}]}`
}

// replayRequest replays a previous turn's assistant content.
func replayRequest(model string, content json.RawMessage) string {
	return `{"model":"` + model + `","max_tokens":64,"thinking":{"type":"enabled","budget_tokens":1024},` +
		`"messages":[{"role":"user","content":"hi"},{"role":"assistant","content":` + string(content) + `},` +
		`{"role":"user","content":"next"}]}`
}

// modelByPrefix names the model-table surrogate each provider serves.
var modelByPrefix = map[string]string{
	"/p": "mp", "/q": "mq", "/hybrid": "mh", "/ttl": "mt", "/outage": "mp",
}

// modelForPrefix returns the surrogate for a provider prefix.
func modelForPrefix(prefix string) string { return modelByPrefix[prefix] }

// sealTurn runs one thinking turn against prefix and returns the assistant
// content and the first envelope it carried.
func sealTurn(t *testing.T, base, prefix, marker string) (json.RawMessage, string) {
	t.Helper()
	status, body := post(t, base+prefix+"/v1/messages", thinkingRequest(modelForPrefix(prefix), marker))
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

// isReference reports a 96-character reference handle.
func isReference(token string) bool {
	return len(token) == 96 && strings.HasPrefix(token, envelopeFamily)
}

// isInline reports a v2 inline envelope.
func isInline(token string) bool {
	return strings.HasPrefix(token, envelopeFamily) && !isReference(token)
}

// TestReferenceRoundTripAcrossReplicas proves two replicas sharing one Redis
// store restore each other's reference handles.
func TestReferenceRoundTripAcrossReplicas(t *testing.T) {
	content, handle := sealTurn(t, shaperA, "/p", "hi")
	if !isReference(handle) {
		t.Fatalf("sealed token is not a 96-char reference handle: %d chars", len(handle))
	}
	status, body := post(t, shaperB+"/p/v1/messages", replayRequest(modelForPrefix("/p"), content))
	if status != http.StatusOK {
		t.Fatalf("replay on the second replica: %d %s", status, body)
	}
	if got := scripted.last("/p/v1/responses"); !strings.Contains(got, upstreamSignature) {
		t.Fatalf("the second replica did not restore the artifact: %s", got)
	}
}

// TestReferenceSingleUseAuthorizeThenDelete proves a foreign account cannot
// destroy the owner's entry and that the owner's first authorized open consumes it.
func TestReferenceSingleUseAuthorizeThenDelete(t *testing.T) {
	content, _ := sealTurn(t, shaperA, "/p", "hi")
	// Another account (same key, same store) opens first: it must not delete.
	if status, body := post(t, shaperA+"/q/v1/messages", replayRequest(modelForPrefix("/q"), content)); status != http.StatusOK {
		t.Fatalf("foreign account replay: %d %s", status, body)
	}
	if got := scripted.last("/q/v1/responses"); strings.Contains(got, upstreamSignature) {
		t.Fatalf("a foreign account restored the artifact: %s", got)
	}
	// The owner still finds the entry.
	if status, body := post(t, shaperA+"/p/v1/messages", replayRequest(modelForPrefix("/p"), content)); status != http.StatusOK {
		t.Fatalf("owner replay: %d %s", status, body)
	}
	if got := scripted.last("/p/v1/responses"); !strings.Contains(got, upstreamSignature) {
		t.Fatalf("the owner did not restore the artifact after a foreign attempt: %s", got)
	}
	// And the single-use record is gone now.
	status, body := post(t, shaperA+"/p/v1/messages", replayRequest(modelForPrefix("/p"), content))
	if status != http.StatusOK {
		t.Fatalf("second owner replay: %d %s", status, body)
	}
	if got := scripted.last("/p/v1/responses"); strings.Contains(got, upstreamSignature) {
		t.Fatalf("a consumed single-use record was restored again: %s", got)
	}
}

// TestStoredValueIsCiphertextAndTamperFailsClosed proves the stored record
// holds no plaintext and a tampered value is refused with a MAC mismatch.
func TestStoredValueIsCiphertextAndTamperFailsClosed(t *testing.T) {
	client := redis8Conn(t)
	before := map[string]bool{}
	for _, key := range client.scanKeys(t, "acs:v2:ref:*") {
		before[key] = true
	}
	content, _ := sealTurn(t, shaperA, "/p", "hi")
	var sealed string
	for _, key := range client.scanKeys(t, "acs:v2:ref:*") {
		if !before[key] {
			sealed = key
		}
	}
	if sealed == "" {
		t.Fatal("no reference record was stored")
	}
	stored, ok := client.get(t, sealed)
	if !ok || stored == "" {
		t.Fatal("the reference record is empty")
	}
	for _, plaintext := range []string{upstreamSignature, "answer", "kept"} {
		if strings.Contains(stored, plaintext) {
			t.Fatalf("the stored record contains plaintext %q", plaintext)
		}
	}
	tampered := []byte(stored)
	tampered[len(tampered)-1] ^= 1
	client.set(t, sealed, string(tampered))
	status, body := post(t, shaperA+"/p/v1/messages", replayRequest(modelForPrefix("/p"), content))
	if status != http.StatusBadRequest {
		t.Fatalf("tampered record status = %d, want 400: %s", status, body)
	}
	if got := scripted.last("/p/v1/responses"); strings.Contains(got, upstreamSignature) {
		t.Fatalf("a tampered record restored the artifact: %s", got)
	}
}

// TestTTLExpiryIsCleanMiss proves an expired record degrades to the named loss.
func TestTTLExpiryIsCleanMiss(t *testing.T) {
	content, _ := sealTurn(t, shaperA, "/ttl", "hi")
	time.Sleep(1500 * time.Millisecond)
	status, body := post(t, shaperA+"/ttl/v1/messages", replayRequest(modelForPrefix("/ttl"), content))
	if status != http.StatusOK {
		t.Fatalf("expired replay: %d %s", status, body)
	}
	if got := scripted.last("/ttl/v1/responses"); strings.Contains(got, upstreamSignature) {
		t.Fatalf("an expired record restored the artifact: %s", got)
	}
	if got := metricSeries(t, metricsA, "shaper_reasoning_envelope_misses_total", `provider="ttl"`, `reason="reference_missing"`); got < 1 {
		t.Fatalf("reference_missing misses = %v, want at least 1", got)
	}
}

// TestStoreOutageIsReported proves a store that dies mid-run surfaces as the
// named reference_store_error loss, never an inline fallback and never a
// failed turn.
func TestStoreOutageIsReported(t *testing.T) {
	content, _ := sealTurn(t, shaperOutage, "/p", "hi")
	// Stop the outage backend through its own protocol.
	conn := dialRedis(t, "redis-outage:6379", nil, "", "outagepass")
	conn.shutdown(t)
	status, body := post(t, shaperOutage+"/p/v1/messages", replayRequest(modelForPrefix("/p"), content))
	if status != http.StatusOK {
		t.Fatalf("outage replay: %d %s", status, body)
	}
	if got := scripted.last("/outage/v1/responses"); strings.Contains(got, upstreamSignature) {
		t.Fatalf("a dead store restored the artifact: %s", got)
	}
	if strings.Contains(body, "YWNzLWVudmVsb3Bl") {
		t.Fatalf("a dead store fell back to an inline envelope: %s", body)
	}
	if got := metricSeries(t, "http://shaper-outage:9090", "shaper_reasoning_envelope_misses_total", `reason="reference_store_error"`); got < 1 {
		t.Fatalf("reference_store_error misses = %v, want at least 1", got)
	}
}

// TestHybridSpillThreshold proves hybrid keeps a small artifact inline and
// spills an oversized one to a reference handle.
func TestHybridSpillThreshold(t *testing.T) {
	_, small := sealTurn(t, shaperA, "/hybrid", "hi")
	if !isInline(small) {
		t.Fatalf("small artifact was not inline: %d chars", len(small))
	}
	_, large := sealTurn(t, shaperA, "/hybrid", "LARGE")
	if !isReference(large) {
		t.Fatalf("large artifact was not spilled: %d chars", len(large))
	}
}

// TestNativeRouteScrubsReferenceHandle proves a native route strips a
// reference handle keylessly before forwarding.
func TestNativeRouteScrubsReferenceHandle(t *testing.T) {
	_, handle := sealTurn(t, shaperA, "/p", "hi")
	body := `{"model":"mp","input":[{"type":"reasoning","summary":[],"encrypted_content":"` + handle + `"},` +
		`{"type":"message","role":"user","content":"hi"}]}`
	status, reply := post(t, shaperA+"/p/v1/responses", body)
	if status != http.StatusOK {
		t.Fatalf("native route: %d %s", status, reply)
	}
	if got := scripted.last("/p/v1/responses"); strings.Contains(got, handle) {
		t.Fatalf("the native route forwarded the reference handle: %s", got)
	}
}

// TestContinuitySharedAcrossReplicas proves the Redis-backed previous_response_id
// store: one replica retains a chain and another resolves it.
func TestContinuitySharedAcrossReplicas(t *testing.T) {
	status, body := post(t, shaperA+"/cont/v1/responses", `{"model":"mc","input":"first question"}`)
	if status != http.StatusOK {
		t.Fatalf("first turn: %d %s", status, body)
	}
	var envelope struct {
		ID string `json:"id"`
	}
	if err := json.Unmarshal([]byte(body), &envelope); err != nil || envelope.ID == "" {
		t.Fatalf("first turn emitted no id: %v: %s", err, body)
	}
	status, body = post(t, shaperB+"/cont/v1/responses",
		`{"model":"mc","input":"second","previous_response_id":`+strconv.Quote(envelope.ID)+`}`)
	if status != http.StatusOK {
		t.Fatalf("second turn: %d %s", status, body)
	}
	if got := scripted.last("/cont/v1/chat/completions"); !strings.Contains(got, "first question") {
		t.Fatalf("the second replica did not resolve the retained chain: %.600s", got)
	}
}

// TestValkeyBackend proves reference transport over Valkey 9.
func TestValkeyBackend(t *testing.T) {
	content, handle := sealTurn(t, shaperValkey, "/p", "hi")
	if !isReference(handle) {
		t.Fatalf("valkey token is not a reference handle: %d chars", len(handle))
	}
	status, body := post(t, shaperValkey+"/p/v1/messages", replayRequest(modelForPrefix("/p"), content))
	if status != http.StatusOK {
		t.Fatalf("valkey replay: %d %s", status, body)
	}
	if got := scripted.last("/p/v1/responses"); !strings.Contains(got, upstreamSignature) {
		t.Fatalf("valkey did not restore the artifact: %s", got)
	}
}

// TestRedis6Backend proves reference transport over Redis 6.0 with the
// single-argument AUTH form.
func TestRedis6Backend(t *testing.T) {
	content, handle := sealTurn(t, shaperRedis6, "/p", "hi")
	if !isReference(handle) {
		t.Fatalf("redis 6 token is not a reference handle: %d chars", len(handle))
	}
	status, body := post(t, shaperRedis6+"/p/v1/messages", replayRequest(modelForPrefix("/p"), content))
	if status != http.StatusOK {
		t.Fatalf("redis 6 replay: %d %s", status, body)
	}
	if got := scripted.last("/p/v1/responses"); !strings.Contains(got, upstreamSignature) {
		t.Fatalf("redis 6 did not restore the artifact: %s", got)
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
