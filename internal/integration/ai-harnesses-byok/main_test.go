// Extended BYOK CLI agent suite: nine agentic CLIs, each in its own isolated
// SSH container, against the offline upstream simulator through the scratch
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
	"testing"
	"time"
)

var integrationTestEnabled = flag.Bool("integration", false, "Run integration tests.")

const (
	shaperURL  = "http://shaper:8080"
	metricsURL = "http://shaper:9090"
	controlURL = "http://upstream:18081"
)

var agentServices = []string{"pi", "droid", "cline", "kilo", "qwen-code", "crush", "continue-cli", "aider", "goose"}

func TestMain(m *testing.M) {
	flag.Parse()
	if len(flag.Args()) != 0 {
		log.Fatalf("unexpected arguments: %v", flag.Args())
	}
	if !*integrationTestEnabled {
		log.Println("integration tests disabled; run via Docker Compose (see integration/README.md)")
		os.Exit(0)
	}
	args := []string{"wait", "-metrics", metricsURL + "/metrics", "-http", controlURL + "/control/healthz"}
	for _, service := range agentServices {
		args = append(args, "-ssh", service)
	}
	args = append(args, "-timeout", "150s")
	if err := runHarnessctl(args...); err != nil {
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
	path := t.TempDir() + "/script.json"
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

// sshResult is one command's result inside an agent container.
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

func truncate(s string, n int) string {
	if len(s) <= n {
		return s
	}
	return s[:n] + "..."
}
