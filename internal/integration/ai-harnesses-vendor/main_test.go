// Vendor CLI agent suite: every primary agentic CLI runs in its own isolated
// SSH container against the offline upstream simulator through the scratch
// shaper. Assertions read the simulator's recorded upstream requests and the
// agent's own /workspace effects -- never the model's prose.
package integration

import (
	"bytes"
	"encoding/base64"
	"encoding/json"
	"flag"
	"fmt"
	"log"
	"os"
	"os/exec"
	"path/filepath"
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
		"-ssh", "claude-code",
		"-ssh", "codex",
		"-ssh", "gemini-cli",
		"-ssh", "opencode",
		"-ssh", "opencode-v1",
		"-ssh", "copilot",
		"-timeout", "120s",
	); err != nil {
		log.Fatalf("wait for dependencies: %v", err)
	}
	os.Exit(m.Run())
}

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

// simRequest mirrors the simulator's recorded request.
type simRequest struct {
	Index      int               `json:"index"`
	Method     string            `json:"method"`
	Path       string            `json:"path"`
	Query      string            `json:"query"`
	Headers    map[string]string `json:"headers"`
	BodyBase64 string            `json:"bodyBase64"`
	Verdict    string            `json:"verdict"`
	Rejection  string            `json:"rejection"`
}

func (r simRequest) body(t *testing.T) []byte {
	t.Helper()
	data, err := base64.StdEncoding.DecodeString(r.BodyBase64)
	if err != nil {
		t.Fatalf("decode recorded request body: %v", err)
	}
	return data
}

func simReset(t *testing.T) {
	t.Helper()
	harnessctlJSON(t, &map[string]any{}, "sim", "reset")
}

func simScript(t *testing.T, profile string, turns []map[string]any) {
	t.Helper()
	payload, err := json.Marshal(map[string]any{"turns": turns})
	if err != nil {
		t.Fatalf("marshal script: %v", err)
	}
	path := filepath.Join(t.TempDir(), "script.json")
	if err := os.WriteFile(path, payload, 0o600); err != nil {
		t.Fatalf("write script: %v", err)
	}
	harnessctlJSON(t, &map[string]any{}, "sim", "script", "-profile", profile, "-file", path)
}

func simRequests(t *testing.T, profile string) []simRequest {
	t.Helper()
	var out []simRequest
	harnessctlJSON(t, &out, "sim", "requests", "-profile", profile)
	return out
}

// simEvent mirrors the simulator's stream lifecycle record.
type simEvent struct {
	Index            int  `json:"index"`
	HeldAtChunk      int  `json:"heldAtChunk"`
	UpstreamCanceled bool `json:"upstreamCanceled"`
	Completed        bool `json:"completed"`
}

// simEvents returns every stream lifecycle record of the profile.
func simEvents(t *testing.T, profile string) []simEvent {
	t.Helper()
	var out []simEvent
	harnessctlJSON(t, &out, "sim", "events", "-profile", profile)
	return out
}

// sshRun executes one command inside an agent container and returns its result.
type sshResult struct {
	ExitCode int    `json:"exitCode"`
	Stdout   string `json:"stdout"`
	Stderr   string `json:"stderr"`
}

func sshRun(t *testing.T, service, command string, timeout time.Duration) sshResult {
	t.Helper()
	var out sshResult
	harnessctlJSON(t, &out, "ssh", "-target", service, "-cmd", command, "-timeout", timeout.String())
	return out
}

// metricSample is one scraped Prometheus sample.
type metricSample struct {
	Name   string            `json:"name"`
	Labels map[string]string `json:"labels"`
	Value  string            `json:"value"`
}

// scrape fetches one metric family from shaper.
func scrape(t *testing.T, family string) []metricSample {
	t.Helper()
	var out []metricSample
	harnessctlJSON(t, &out, "scrape", "-url", metricsURL+"/metrics", "-family", family)
	return out
}

// waitFor polls until check succeeds or the deadline passes.
func waitFor(t *testing.T, what string, timeout time.Duration, check func() error) {
	t.Helper()
	deadline := time.Now().Add(timeout)
	var last error
	for {
		if err := check(); err == nil {
			return
		} else {
			last = err
		}
		if time.Now().After(deadline) {
			t.Fatalf("timed out after %s waiting for %s: %v", timeout, what, last)
		}
		time.Sleep(50 * time.Millisecond)
	}
}

// activeSessions reads the shaper_active gauge.
func activeSessions(t *testing.T) float64 {
	t.Helper()
	var samples []struct {
		Value string `json:"value"`
	}
	harnessctlJSON(t, &samples, "scrape", "-url", metricsURL+"/metrics", "-family", "shaper_active")
	if len(samples) == 0 {
		t.Fatalf("shaper_active has no samples")
	}
	var total float64
	for _, sample := range samples {
		var value float64
		if _, err := fmt.Sscanf(sample.Value, "%g", &value); err != nil {
			t.Fatalf("unparsable shaper_active sample %q: %v", sample.Value, err)
		}
		total += value
	}
	return total
}

// runHarnessctlOutput runs the driver helper and returns its stdout.
func runHarnessctlOutput(args ...string) ([]byte, error) {
	cmd := exec.Command("harnessctl", args...)
	var stderr bytes.Buffer
	cmd.Stderr = &stderr
	out, err := cmd.Output()
	if err != nil {
		return out, fmt.Errorf("harnessctl %v: %w (stderr %s)", args, err, stderr.String())
	}
	return out, nil
}
