package integration

import (
	"encoding/base64"
	"encoding/json"
	"os"
	"path/filepath"
	"testing"
)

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

// simEvent mirrors the simulator's stream lifecycle record.
type simEvent struct {
	Index            int  `json:"index"`
	HeldAtChunk      int  `json:"heldAtChunk"`
	UpstreamCanceled bool `json:"upstreamCanceled"`
	Completed        bool `json:"completed"`
}

// simReset clears every profile's state.
func simReset(t *testing.T) {
	t.Helper()
	harnessctlJSON(t, &map[string]any{}, "sim", "reset")
}

// simScript queues scripted turns for one profile.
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

// simRequests returns every request the profile recorded.
func simRequests(t *testing.T, profile string) []simRequest {
	t.Helper()
	var out []simRequest
	harnessctlJSON(t, &out, "sim", "requests", "-profile", profile)
	return out
}

// simEvents returns every stream lifecycle record of the profile.
func simEvents(t *testing.T, profile string) []simEvent {
	t.Helper()
	var out []simEvent
	harnessctlJSON(t, &out, "sim", "events", "-profile", profile)
	return out
}

// simRelease releases a held stream.
func simRelease(t *testing.T, profile string) {
	t.Helper()
	harnessctlJSON(t, &map[string]any{}, "sim", "release", "-profile", profile)
}

// simWaitHeld waits until the profile parks a stream.
func simWaitHeld(t *testing.T, profile string) {
	t.Helper()
	harnessctlJSON(t, &map[string]any{}, "sim", "wait-held", "-profile", profile, "-timeout", "30s")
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

// upstreamBodies returns every recorded upstream request body for a profile.
func upstreamBodies(t *testing.T, profile string) [][]byte {
	t.Helper()
	requests := simRequests(t, profile)
	out := make([][]byte, 0, len(requests))
	for _, request := range requests {
		out = append(out, request.body(t))
	}
	return out
}
