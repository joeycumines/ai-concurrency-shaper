package integration

import (
	"bytes"
	"encoding/json"
	"flag"
	"fmt"
	"io"
	"log"
	"net/http"
	"os"
	"os/exec"
	"testing"
	"time"
)

var integrationTestEnabled = flag.Bool("integration", false, "Run integration tests.")

const (
	shaperURL  = "http://shaper:8080"
	metricsURL = "http://shaper:9090"
	controlURL = "http://upstream:18081"
)

func TestMain(m *testing.M) {
	flag.Parse()
	if len(flag.Args()) != 0 {
		log.Fatalf("unexpected arguments: %v", flag.Args())
	}
	if !*integrationTestEnabled {
		log.Println("integration tests disabled; run via Docker Compose (see integration/README.md)")
		os.Exit(0)
	}
	if err := runHarnessctl("wait",
		"-metrics", metricsURL+"/metrics",
		"-http", controlURL+"/control/healthz",
		"-timeout", "60s",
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

// harnessctlJSON runs the driver helper and decodes its JSON stdout into v.
// Subcommands that only report success print nothing, so empty output is not
// a decode failure.
func harnessctlJSON(t *testing.T, v any, args ...string) {
	t.Helper()
	cmd := exec.Command("harnessctl", args...)
	var stderr bytes.Buffer
	cmd.Stderr = &stderr
	out, err := cmd.Output()
	if err != nil {
		t.Fatalf("harnessctl %v: %v (stderr %q)", args, err, stderr.String())
	}
	if len(bytes.TrimSpace(out)) == 0 {
		return
	}
	if err := json.Unmarshal(out, v); err != nil {
		t.Fatalf("harnessctl %v: decode output %q: %v", args, string(out), err)
	}
}

// httpResult is one completed HTTP exchange.
type httpResult struct {
	Status      int
	ContentType string
	Body        []byte
}

// postJSON sends a client-dialect request.
func postJSON(t *testing.T, url string, body []byte) httpResult {
	t.Helper()
	client := &http.Client{Timeout: 120 * time.Second}
	req, err := http.NewRequest(http.MethodPost, url, bytes.NewReader(body))
	if err != nil {
		t.Fatalf("build request: %v", err)
	}
	req.Header.Set("Content-Type", "application/json")
	resp, err := client.Do(req)
	if err != nil {
		t.Fatalf("POST %s: %v", url, err)
	}
	defer resp.Body.Close()
	data, err := io.ReadAll(resp.Body)
	if err != nil {
		t.Fatalf("read response: %v", err)
	}
	return httpResult{Status: resp.StatusCode, ContentType: resp.Header.Get("Content-Type"), Body: data}
}

// postStream sends a request and reads at most maxBytes of the response before
// closing it (used for cancellation scenarios).
func postStream(t *testing.T, url string, body []byte, maxBytes int) httpResult {
	t.Helper()
	client := &http.Client{Timeout: 120 * time.Second}
	req, err := http.NewRequest(http.MethodPost, url, bytes.NewReader(body))
	if err != nil {
		t.Fatalf("build request: %v", err)
	}
	req.Header.Set("Content-Type", "application/json")
	resp, err := client.Do(req)
	if err != nil {
		t.Fatalf("POST %s: %v", url, err)
	}
	defer resp.Body.Close()
	data, _ := io.ReadAll(io.LimitReader(resp.Body, int64(maxBytes)))
	return httpResult{Status: resp.StatusCode, ContentType: resp.Header.Get("Content-Type"), Body: data}
}
