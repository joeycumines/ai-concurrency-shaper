// Telemetry suite: a real Prometheus scrapes the shaper's metrics endpoint and
// the driver queries it through the Prometheus HTTP API, so every asserted
// family is verified as an operator would see it.
package integration

import (
	"bytes"
	"crypto/tls"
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
	"regexp"
	"strings"
	"sync"
	"testing"
	"time"
)

var integrationTestEnabled = flag.Bool("integration", false, "Run integration tests.")

const (
	shaperURL     = "http://shaper:8080"
	prometheusURL = "http://prometheus:9090"
	upstreamAddr  = ":18080"
)

// scripted is the process-wide scripted chat upstream.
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
	// The JWKS binds first: the shaper starts once the driver is healthy, and
	// its health endpoint only exists with the upstream listener below.
	stopJWKS := startJWKS()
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
	if err := runHarnessctl("wait",
		"-metrics", "http://shaper:9090/metrics",
		"-http", prometheusURL+"/-/ready",
		"-timeout", "180s",
	); err != nil {
		log.Fatalf("wait for dependencies: %v", err)
	}
	code := m.Run()
	_ = server.Close()
	stopJWKS()
	os.Exit(code)
}

// runHarnessctl executes the driver helper.
func runHarnessctl(args ...string) error {
	cmd := exec.Command("harnessctl", args...)
	var stdout, stderr bytes.Buffer
	cmd.Stdout, cmd.Stderr = &stdout, &stderr
	if err := cmd.Run(); err != nil {
		return fmt.Errorf("harnessctl %v: %w (stdout %q stderr %q)", args, err, stdout.String(), stderr.String())
	}
	return nil
}

// scriptedUpstream answers chat completions with reasoning so the shaper
// produces envelope records.
type scriptedUpstream struct {
	mu        sync.Mutex
	continued bool
}

func newScriptedUpstream() *scriptedUpstream { return &scriptedUpstream{} }

func (u *scriptedUpstream) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	if r.URL.Path == "/healthz" {
		w.WriteHeader(http.StatusOK)
		return
	}
	_, _ = io.ReadAll(r.Body)
	u.mu.Lock()
	hop := ""
	if strings.HasPrefix(r.URL.Path, "/g/") {
		// The first Gemini hop asks for one more; the next one does not.
		if !u.continued {
			u.continued = true
			hop = `,"continuationToken":"next-hop"`
		}
		u.mu.Unlock()
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, `{"candidates":[{"content":{"role":"model","parts":[{"text":"answer"},{"functionCall":{"id":"call-1","name":"lookup","args":{}},"thoughtSignature":"opaque-sig"}]},"finishReason":"STOP","index":0`+hop+`}],"usageMetadata":{"promptTokenCount":3,"candidatesTokenCount":2,"totalTokenCount":5},"modelVersion":"gemini-2.5-flash"}`)
		return
	}
	u.mu.Unlock()
	w.Header().Set("Content-Type", "application/json")
	if strings.HasPrefix(r.URL.Path, "/m/") {
		// A Messages upstream: its transformation report is the anthropic
		// dialect family.
		_, _ = io.WriteString(w, `{"id":"msg_1","type":"message","role":"assistant","model":"claude-x",`+
			`"content":[{"type":"text","text":"answer"}],"input_transformations":[{"reason":"prefix_mismatch"}],`+
			`"stop_reason":"end_turn","stop_sequence":null,"usage":{"input_tokens":3,"output_tokens":2}}`)
		return
	}
	if strings.HasPrefix(r.URL.Path, "/r/") {
		// A Responses upstream: its transformation report is the responses
		// dialect family.
		_, _ = io.WriteString(w, `{"id":"resp_1","object":"response","created_at":1,"model":"gpt-x","status":"completed",`+
			`"output":[{"type":"message","id":"msg_1","role":"assistant","status":"completed","content":[{"type":"output_text","text":"answer","annotations":[]}]}],`+
			`"input_transformations":[{"reason":"prefix_mismatch"}],`+
			`"usage":{"input_tokens":3,"output_tokens":2,"total_tokens":5}}`)
		return
	}
	_, _ = io.WriteString(w, `{
		"id":"chatcmpl-1","object":"chat.completion","created":1,"model":"m",
		"choices":[{"index":0,"finish_reason":"stop","message":{"role":"assistant","content":"answer","reasoning_content":"hidden"}}],
		"input_transformations":[{"reason":"prefix_mismatch"}],
		"usage":{"prompt_tokens":3,"completion_tokens":2,"total_tokens":5}
	}`)
}

// promSample is one Prometheus vector sample.
type promSample struct {
	Metric map[string]string
	Value  string
}

// query runs one PromQL expression through the Prometheus HTTP API.
func query(t *testing.T, expression string) []promSample {
	t.Helper()
	cmd := exec.Command("harnessctl", "promql", "-url", prometheusURL, "-query", expression)
	var stderr bytes.Buffer
	cmd.Stderr = &stderr
	out, err := cmd.Output()
	if err != nil {
		t.Fatalf("promql %q: %v (stderr %q)", expression, err, stderr.String())
	}
	var payload struct {
		ResultType string `json:"resultType"`
		Result     []struct {
			Metric map[string]string `json:"metric"`
			Value  []any             `json:"value"`
		} `json:"result"`
	}
	if err := json.Unmarshal(out, &payload); err != nil {
		t.Fatalf("promql %q: decode %q: %v", expression, string(out), err)
	}
	samples := make([]promSample, 0, len(payload.Result))
	for _, result := range payload.Result {
		value := ""
		if len(result.Value) == 2 {
			value, _ = result.Value[1].(string)
		}
		samples = append(samples, promSample{Metric: result.Metric, Value: value})
	}
	return samples
}

// waitForFamily retries until the expression has at least one sample.
func waitForFamily(t *testing.T, expression string) []promSample {
	t.Helper()
	deadline := time.Now().Add(45 * time.Second)
	for time.Now().Before(deadline) {
		if samples := query(t, expression); len(samples) > 0 {
			return samples
		}
		time.Sleep(500 * time.Millisecond)
	}
	t.Fatalf("family %q never appeared in Prometheus", expression)
	return nil
}

// post sends one JSON request to the shaper and returns status and body.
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
		t.Fatal(err)
	}
	return resp.StatusCode, string(data)
}

// TestTargetIsUp proves Prometheus is actually scraping the shaper.
func TestTargetIsUp(t *testing.T) {
	samples := waitForFamily(t, `up{job="shaper"}`)
	for _, sample := range samples {
		if sample.Metric["instance"] != "shaper:9090" || sample.Value != "1" {
			t.Fatalf("target = %+v, want shaper:9090 up", sample)
		}
	}
}

// TestEnvelopeFamiliesScraped drives one sealing exchange and one refused
// envelope, then proves the exported families reach Prometheus.
func TestEnvelopeFamiliesScraped(t *testing.T) {
	status, body := post(t, shaperURL+"/p/v1/messages",
		`{"model":"mp","max_tokens":64,"messages":[{"role":"user","content":"hi"}]}`)
	if status != http.StatusOK {
		t.Fatalf("sealing turn: %d %s", status, body)
	}
	// A tampered carrier fails authentication and feeds the rejection family.
	envelope := regexp.MustCompile(`YWNzLWVudmVsb3Bl[A-Za-z0-9+/=]*`).FindString(body)
	if envelope == "" {
		t.Fatalf("the sealing turn carried no envelope: %s", body)
	}
	raw, err := base64.StdEncoding.DecodeString(envelope)
	if err != nil {
		t.Fatal(err)
	}
	raw[len(raw)-1] ^= 1
	tampered := base64.StdEncoding.EncodeToString(raw)
	status, body = post(t, shaperURL+"/p/v1/messages",
		`{"model":"mp","max_tokens":64,"messages":[{"role":"user","content":"hi"},`+
			`{"role":"assistant","content":[{"type":"thinking","thinking":"","signature":"`+tampered+`"}]},`+
			`{"role":"user","content":"again"}]}`)
	if status != http.StatusBadRequest {
		t.Fatalf("tampered turn: %d %s", status, body)
	}
	for _, expression := range []string{
		"shaper_reasoning_envelope_operations_total",
		"shaper_reasoning_envelope_bytes_count",
		"shaper_reasoning_envelope_rejections_total",
		// The one-second reload interval publishes the keyring family.
		"shaper_envelope_keyring_reload_total",
	} {
		waitForFamily(t, expression)
	}
	// The labels carry the real operation, not just the family name.
	hasSample := func(expression string, labels map[string]string) bool {
		for _, sample := range query(t, expression) {
			matched := true
			for name, want := range labels {
				if sample.Metric[name] != want {
					matched = false
				}
			}
			if matched {
				return true
			}
		}
		return false
	}
	if !hasSample("shaper_reasoning_envelope_operations_total", map[string]string{"op": "seal", "outcome": "ok"}) {
		t.Error("no seal/ok operation sample")
	}
	if !hasSample("shaper_reasoning_envelope_rejections_total", map[string]string{"reason": "mac_mismatch"}) {
		t.Error("no mac_mismatch rejection sample")
	}
	if !hasSample("shaper_envelope_keyring_reload_total", map[string]string{"result": "success"}) {
		t.Error("no successful keyring reload sample")
	}
}

// TestAdmissionFamiliesScraped proves the live admission gauges and the
// per-status request counter are exported.
func TestAdmissionFamiliesScraped(t *testing.T) {
	for _, expression := range []string{
		`shaper_active`,
		`shaper_queued`,
		`shaper_retries_in_flight`,
		`shaper_requests_total{status="2xx"}`,
		`shaper_breaker_state`,
	} {
		waitForFamily(t, expression)
	}
}

// TestEnvelopeMissFamilyScraped proves a record sealed for one upstream
// account is dropped and counted by another mount.
func TestEnvelopeMissFamilyScraped(t *testing.T) {
	status, body := post(t, shaperURL+"/ref/v1/messages",
		`{"model":"mref","max_tokens":64,"messages":[{"role":"user","content":"seal"}]}`)
	if status != http.StatusOK {
		t.Fatalf("sealing turn: %d %s", status, body)
	}
	envelope := regexp.MustCompile(`YWNzLWVudmVsb3Bl[A-Za-z0-9+/=]*`).FindString(body)
	if envelope == "" {
		t.Fatalf("the sealing turn carried no envelope: %s", body)
	}
	status, body = post(t, shaperURL+"/g/v1/messages",
		`{"model":"mg","max_tokens":64,"messages":[{"role":"user","content":"hi"},`+
			`{"role":"assistant","content":[{"type":"thinking","thinking":"","signature":"`+envelope+`"}]},`+
			`{"role":"user","content":"again"}]}`)
	if status != http.StatusOK {
		t.Fatalf("foreign turn: %d %s", status, body)
	}
	// The handle is authentic (the same keyring verifies it) but the
	// receiving mount has no store of its own, so the record cannot resolve:
	// that is a named miss, never a restored artifact.
	waitForFamily(t, `shaper_reasoning_envelope_misses_total{reason="reference_store_error"}`)
}

// TestPrometheusScrapesCleanly proves the scrape itself is error-free.
func TestPrometheusScrapesCleanly(t *testing.T) {
	if samples := waitForFamily(t, "scrape_samples_scraped"); len(samples) == 0 {
		t.Fatal("no scrape samples")
	}
	for _, sample := range query(t, "prometheus_target_scrapes_sample_out_of_order_total") {
		if sample.Value != "0" {
			t.Fatalf("out-of-order samples = %+v, want zero", sample)
		}
	}
	if samples := query(t, "up{job=\"shaper\"}"); len(samples) != 1 || samples[0].Value != "1" {
		t.Fatalf("the shaper target is not up: %+v", samples)
	}
}

// TestReferenceStoreFamiliesScraped proves the reference-store operation and
// gauge families reach Prometheus over the in-process store.
func TestReferenceStoreFamiliesScraped(t *testing.T) {
	status, body := post(t, shaperURL+"/ref/v1/messages",
		`{"model":"mref","max_tokens":64,"messages":[{"role":"user","content":"hi"}]}`)
	if status != http.StatusOK {
		t.Fatalf("reference turn: %d %s", status, body)
	}
	waitForFamily(t, `shaper_reasoning_reference_store_operations_total{op="put",outcome="ok"}`)
	waitForFamily(t, `shaper_reasoning_reference_store_entries{backend="memory"}`)
}

// TestPrincipalRejectionFamilyScraped proves a refused caller publishes its
// mode and reason through Prometheus.
func TestPrincipalRejectionFamilyScraped(t *testing.T) {
	status, body := post(t, shaperURL+"/gate/v1/messages",
		`{"model":"mgate","max_tokens":64,"messages":[{"role":"user","content":"hi"}]}`)
	if status != http.StatusForbidden {
		t.Fatalf("untrusted caller: %d %s", status, body)
	}
	waitForFamily(t, `shaper_principal_auth_rejections_total{mode="trusted_header",reason="untrusted_proxy"}`)
}

// TestContinuationHopFamilyScraped proves the hop metric reaches Prometheus
// through a Gemini upstream that asks for one more hop.
func TestContinuationHopFamilyScraped(t *testing.T) {
	scripted.resetContinuation()
	status, body := post(t, shaperURL+"/g/v1/messages",
		`{"model":"mg","max_tokens":64,"messages":[{"role":"user","content":"continue"}]}`)
	if status != http.StatusOK {
		t.Fatalf("continuation turn: %d %s", status, body)
	}
	waitForFamily(t, `shaper_continuation_hops_total{dialect="gemini",outcome="completed"}`)
}

// startJWKS serves a static JWKS over HTTPS with the suite CA's certificate so
// the shaper's refresh loop has a real remote source. It returns a stop func.
func startJWKS() func() {
	certificate, err := tls.LoadX509KeyPair("/fixtures/jwks.pem", "/fixtures/jwks-key.pem")
	if err != nil {
		log.Fatalf("load JWKS certificate: %v", err)
	}
	mux := http.NewServeMux()
	mux.HandleFunc("/jwks", func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, `{"keys":[{"kty":"RSA","kid":"k1","alg":"RS256","use":"sig","n":"AAAA","e":"AQAB"}]}`)
	})
	server := &http.Server{
		Addr:      ":18443",
		Handler:   mux,
		TLSConfig: &tls.Config{MinVersion: tls.VersionTLS12, Certificates: []tls.Certificate{certificate}},
	}
	listener, err := net.Listen("tcp", ":18443")
	if err != nil {
		log.Fatalf("listen JWKS: %v", err)
	}
	go func() {
		if err := server.ServeTLS(listener, "", ""); err != nil && err != http.ErrServerClosed {
			log.Printf("JWKS server: %v", err)
		}
	}()
	return func() { _ = server.Close() }
}

// TestJWKSRefreshFamilyScraped proves the periodic JWKS refresh publishes its
// result through Prometheus.
func TestJWKSRefreshFamilyScraped(t *testing.T) {
	waitForFamily(t, `shaper_principal_jwks_refresh_total{scope="jwt",result="success"}`)
}

// TestSignatureStoreFamilyScraped proves the Gemini signature store's
// operations reach Prometheus through a signed function call.
func TestSignatureStoreFamilyScraped(t *testing.T) {
	status, body := post(t, shaperURL+"/g/v1/messages",
		`{"model":"mg","max_tokens":64,"messages":[{"role":"user","content":"sign"}]}`)
	if status != http.StatusOK {
		t.Fatalf("signed turn: %d %s", status, body)
	}
	waitForFamily(t, `shaper_gemini_signature_store_operations_total{op="put",outcome="ok"}`)
}

// TestNativeScrubFamilyScraped proves a proxy envelope in a native request body
// is scrubbed keylessly and counted.
func TestNativeScrubFamilyScraped(t *testing.T) {
	status, body := post(t, shaperURL+"/p/v1/messages",
		`{"model":"mp","max_tokens":64,"messages":[{"role":"user","content":"hi"}]}`)
	if status != http.StatusOK {
		t.Fatalf("sealing turn: %d %s", status, body)
	}
	envelope := regexp.MustCompile(`YWNzLWVudmVsb3Bl[A-Za-z0-9+/=]*`).FindString(body)
	if envelope == "" {
		t.Fatalf("the sealing turn carried no envelope: %s", body)
	}
	status, body = post(t, shaperURL+"/n/v1/messages",
		`{"model":"mn","max_tokens":64,"messages":[{"role":"user","content":"hi"},`+
			`{"role":"assistant","content":[{"type":"thinking","thinking":"","signature":"`+envelope+`"}]},`+
			`{"role":"user","content":"again"}]}`)
	if status != http.StatusOK {
		t.Fatalf("native turn: %d %s", status, body)
	}
	waitForFamily(t, `shaper_reasoning_native_scrubbed_total{kind="v2"}`)
}

// TestInputTransformationsFamilyScraped proves the upstream's transformation
// report increments the metric through Prometheus.
func TestInputTransformationsFamilyScraped(t *testing.T) {
	status, body := post(t, shaperURL+"/p/v1/messages",
		`{"model":"mp","max_tokens":64,"messages":[{"role":"user","content":"transform"}]}`)
	if status != http.StatusOK {
		t.Fatalf("transformation turn: %d %s", status, body)
	}
	waitForFamily(t, `shaper_upstream_reasoning_transformations_total{dialect="chat"}`)
}

// resetContinuation lets a test own the one scripted hop.
func (u *scriptedUpstream) resetContinuation() {
	u.mu.Lock()
	u.continued = false
	u.mu.Unlock()
}

// TestAnthropicInputTransformationsFamilyScraped proves a Messages upstream's
// transformation report increments the anthropic-dialect metric through
// Prometheus.
func TestAnthropicInputTransformationsFamilyScraped(t *testing.T) {
	status, body := post(t, shaperURL+"/m/v1/responses", `{"model":"mm","input":"transform"}`)
	if status != http.StatusOK {
		t.Fatalf("anthropic transformation turn: %d %s", status, body)
	}
	waitForFamily(t, `shaper_upstream_reasoning_transformations_total{dialect="messages"}`)
}

// TestResponsesInputTransformationsFamilyScraped proves a Responses upstream's
// transformation report increments the responses-dialect metric.
func TestResponsesInputTransformationsFamilyScraped(t *testing.T) {
	status, body := post(t, shaperURL+"/r/v1/messages",
		`{"model":"mr","max_tokens":64,"messages":[{"role":"user","content":"transform"}]}`)
	if status != http.StatusOK {
		t.Fatalf("responses transformation turn: %d %s", status, body)
	}
	waitForFamily(t, `shaper_upstream_reasoning_transformations_total{dialect="responses"}`)
}
