// Package integration drives the ChatGPT subscription mount end to end
// against the offline Codex backend and OAuth simulator: request shaping,
// session affinity, token refresh and persistence, selective 401 recovery,
// WebSocket v2 turn reuse, sealed reasoning and compaction round trips, the
// Responses-native ingress, in-band quota telemetry, and the shared circuit
// breaker. No product package is imported; every assertion is about what the
// shaper sent or returned.
package integration

import (
	"bytes"
	"encoding/base64"
	"encoding/json"
	"flag"
	"fmt"
	"io"
	"log"
	"maps"
	"net/http"
	"os"
	"os/exec"
	"strconv"
	"strings"
	"testing"
	"time"
)

var integrationTestEnabled = flag.Bool("integration", false, "Run integration tests.")

const (
	shaperURL      = "http://shaper:8080"
	controlURL     = "http://upstream:18081"
	credentialPath = "/credentials/auth.json"

	account = "acct"
	user    = "user-1"
)

const (
	seedAccess  = `e30.eyJzdWIiOiJ1c2VyLTEiLCJleHAiOjQxMDI0NDQ4MDAsImh0dHBzOi8vYXBpLm9wZW5haS5jb20vYXV0aCI6eyJjaGF0Z3B0X2FjY291bnRfaWQiOiJhY2N0IiwiY2hhdGdwdF91c2VyX2lkIjoidXNlci0xIiwiY2hhdGdwdF9wbGFuX3R5cGUiOiJwbHVzIn19.test`
	seedRefresh = "rt_seed"
	seedFuture  = "2099-01-01T00:00:00Z"
	oauthSeed   = `{"access":"` + seedAccess + `","refresh":"` + seedRefresh + `","account":"acct","user":"user-1","plan":"plus"}`
)

// claimsToken builds a ChatGPT-style JWT with the suite identity. exp 0 omits
// the expiry claim, so a credential file's expires_at governs the refresh.
func claimsToken(t *testing.T, exp int64) string {
	t.Helper()
	claims := map[string]any{
		"sub": user,
		"https://api.openai.com/auth": map[string]any{
			"chatgpt_account_id": account, "chatgpt_user_id": user, "chatgpt_plan_type": "plus",
		},
	}
	if exp != 0 {
		claims["exp"] = exp
	}
	payload, err := json.Marshal(claims)
	if err != nil {
		t.Fatal(err)
	}
	return "e30." + base64.RawURLEncoding.EncodeToString(payload) + ".test"
}

// resetSuite restores the simulator and the mount credential to one known
// grant, so tests never depend on each other's rotations.
func resetSuite(t *testing.T) {
	t.Helper()
	simReset(t)
	harnessctl(t, "sim", "oauth", "-profile", "codex-oauth",
		"-file", writeTemp(t, "oauth.json", oauthSeed), "-control", controlURL)
	rewriteCredential(t, map[string]any{
		"access_token":  seedAccess,
		"refresh_token": seedRefresh,
		"account_id":    account,
		"expires_at":    seedFuture,
	}, map[string]any{"other_sessions": []string{"keep"}})
}

func TestMain(m *testing.M) {
	flag.Parse()
	if len(flag.Args()) != 0 {
		log.Fatalf("unexpected arguments: %v", flag.Args())
	}
	if !*integrationTestEnabled {
		log.Println("integration tests disabled; run via Docker Compose (see integration/README.md)")
		os.Exit(0)
	}
	if err := runHarnessctl("wait", "-metrics", "http://shaper:9090/metrics", "-http", controlURL+"/control/healthz", "-ssh", "codex", "-timeout", "180s"); err != nil {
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

func harnessctl(t *testing.T, args ...string) []byte {
	t.Helper()
	cmd := exec.Command("harnessctl", args...)
	var stdout, stderr bytes.Buffer
	cmd.Stdout = &stdout
	cmd.Stderr = &stderr
	if err := cmd.Run(); err != nil {
		t.Fatalf("harnessctl %v: %v (stderr %q)", args, err, stderr.String())
	}
	return stdout.Bytes()
}

// sshResult is one command run inside an agent container.
type sshResult struct {
	ExitCode int    `json:"exitCode"`
	Stdout   string `json:"stdout"`
	Stderr   string `json:"stderr"`
}

// sshRun executes a command in an agent container over SSH.
func sshRun(t *testing.T, service, command string, timeout time.Duration) sshResult {
	t.Helper()
	var out sshResult
	raw := harnessctl(t, "ssh", "-target", service, "-cmd", command, "-timeout", timeout.String())
	if err := json.Unmarshal(raw, &out); err != nil {
		t.Fatalf("ssh result: %v: %s", err, raw)
	}
	return out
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
	raw, err := base64.StdEncoding.DecodeString(r.BodyBase64)
	if err != nil {
		t.Fatalf("request %d body: %v", r.Index, err)
	}
	return raw
}

// simRequests reads one profile's recorded requests.
func simRequests(t *testing.T, profile string) []simRequest {
	t.Helper()
	raw := harnessctl(t, "sim", "requests", "-profile", profile, "-control", controlURL)
	var requests []simRequest
	if err := json.Unmarshal(raw, &requests); err != nil {
		t.Fatalf("requests: %v: %s", err, raw)
	}
	return requests
}

// simScript appends scripted turns to one profile.
func simScript(t *testing.T, profile, script string) {
	t.Helper()
	file := writeTemp(t, "script.json", script)
	harnessctl(t, "sim", "script", "-profile", profile, "-file", file, "-control", controlURL)
}

func simReset(t *testing.T) {
	t.Helper()
	harnessctl(t, "sim", "reset", "-control", controlURL)
}

func writeTemp(t *testing.T, name, content string) string {
	t.Helper()
	path := t.TempDir() + "/" + name
	if err := os.WriteFile(path, []byte(content), 0o600); err != nil {
		t.Fatal(err)
	}
	return path
}

// post sends one request to the shaper and returns the status and body.
func post(t *testing.T, path, body string, headers map[string]string) (int, string) {
	t.Helper()
	req, err := http.NewRequest("POST", shaperURL+path, strings.NewReader(body))
	if err != nil {
		t.Fatal(err)
	}
	req.Header.Set("Content-Type", "application/json")
	for name, value := range headers {
		req.Header.Set(name, value)
	}
	resp, err := (&http.Client{Timeout: 120 * time.Second}).Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	data, err := io.ReadAll(io.LimitReader(resp.Body, 8<<20))
	if err != nil {
		t.Fatal(err)
	}
	return resp.StatusCode, string(data)
}

const messagesRequest = `{"model":"model-codex-sse","max_tokens":64,"messages":[{"role":"user","content":"hello"}]}`

// codexRequests returns only the recorded inference requests of the Codex
// profile (dropping OAuth traffic).
func codexRequests(t *testing.T) []simRequest {
	t.Helper()
	return simRequests(t, "codex-subscription")
}

// TestSubscriptionSSEShapingAndAffinity proves a converted Messages request
// reaches the Codex backend stateless, streaming, and with one consistent
// prompt-cache affinity identity.
func TestSubscriptionSSEShapingAndAffinity(t *testing.T) {
	resetSuite(t)
	status, body := post(t, "/codex-sse/v1/messages", messagesRequest, map[string]string{
		"x-api-key":         "client-secret",
		"anthropic-version": "2023-06-01",
	})
	if status != http.StatusOK || !strings.Contains(body, "default upstream reply") {
		t.Fatalf("status %d body %s", status, body)
	}
	requests := codexRequests(t)
	if len(requests) != 1 {
		t.Fatalf("%d upstream requests, want 1: %+v", len(requests), requests)
	}
	request := requests[0]
	if request.Verdict != "accepted" {
		t.Fatalf("upstream rejected the request: %s", request.Rejection)
	}
	headers := request.Headers
	if !strings.HasPrefix(headers["Authorization"], "Bearer ") {
		t.Errorf("Authorization = %q", headers["Authorization"])
	}
	if headers["Chatgpt-Account-Id"] != account {
		t.Errorf("ChatGPT-Account-ID = %q, want %q", headers["Chatgpt-Account-Id"], account)
	}
	session := headers["Session-Id"]
	if session == "" || headers["Thread-Id"] != session || headers["X-Client-Request-Id"] != session {
		t.Errorf("session affinity = %q / %q / %q", session, headers["Thread-Id"], headers["X-Client-Request-Id"])
	}
	for _, stripped := range []string{"X-Api-Key", "Anthropic-Version"} {
		if value := headers[stripped]; value != "" {
			t.Errorf("%s reached the subscription upstream: %q", stripped, value)
		}
	}
	var sent struct {
		Store          *bool  `json:"store"`
		Stream         *bool  `json:"stream"`
		PromptCacheKey string `json:"prompt_cache_key"`
		Input          []any  `json:"input"`
	}
	if err := json.Unmarshal(request.body(t), &sent); err != nil {
		t.Fatal(err)
	}
	if sent.Store == nil || *sent.Store || sent.Stream == nil || !*sent.Stream {
		t.Errorf("store/stream = %v/%v, want false/true", sent.Store, sent.Stream)
	}
	if sent.PromptCacheKey != session {
		t.Errorf("prompt_cache_key = %q, want the session id %q", sent.PromptCacheKey, session)
	}
	if len(sent.Input) == 0 {
		t.Error("input was not an array of items")
	}

	// The vendor quota headers are retained and exported with closed labels.
	var samples []struct {
		Name   string            `json:"name"`
		Labels map[string]string `json:"labels"`
		Value  string            `json:"value"`
	}
	raw := harnessctl(t, "scrape", "-url", "http://shaper:9090/metrics", "-family", "shaper_subscription_rate_limit_used_percent")
	if err := json.Unmarshal(raw, &samples); err != nil {
		t.Fatalf("scrape: %v: %s", err, raw)
	}
	primary := false
	for _, sample := range samples {
		if sample.Labels["provider"] == "codex-sse" && sample.Labels["window"] == "primary" {
			primary = sample.Value == "14.5"
		}
	}
	if !primary {
		t.Fatalf("the subscription quota series is missing: %s", raw)
	}
}

// TestSubscriptionJSONClientAggregation proves a non-streaming client gets one
// complete JSON answer even though the subscription upstream always streams.
func TestSubscriptionJSONClientAggregation(t *testing.T) {
	resetSuite(t)
	simScript(t, "codex-subscription", `{"turns":[{"respond":"text","text":"aggregated answer"}]}`)
	status, body := post(t, "/codex-sse/v1/messages", `{"model":"model-codex-sse","max_tokens":64,"stream":false,"messages":[{"role":"user","content":"hello"}]}`, nil)
	if status != http.StatusOK || !strings.Contains(body, "aggregated answer") {
		t.Fatalf("status %d body %s", status, body)
	}
	if strings.Contains(body, "event:") {
		t.Fatalf("a JSON client received an SSE stream: %s", body)
	}
	requests := codexRequests(t)
	if len(requests) != 1 {
		t.Fatalf("%d upstream requests", len(requests))
	}
	var sent struct {
		Stream *bool `json:"stream"`
	}
	if err := json.Unmarshal(requests[0].body(t), &sent); err != nil || sent.Stream == nil || !*sent.Stream {
		t.Fatalf("upstream stream = %v, want true", sent.Stream)
	}
}

// rewriteCredential replaces the mount credential (as a concurrent writer or an
// operator would) with the given document and hands ownership back to the
// proxy user.
func rewriteCredential(t *testing.T, tokens map[string]any, extra map[string]any) {
	t.Helper()
	document := map[string]any{"auth_mode": "chatgpt", "tokens": tokens}
	maps.Copy(document, extra)
	data, err := json.Marshal(document)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(credentialPath, data, 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Chown(credentialPath, 65532, 65532); err != nil {
		t.Fatal(err)
	}
}

func readCredential(t *testing.T) map[string]any {
	t.Helper()
	data, err := os.ReadFile(credentialPath)
	if err != nil {
		t.Fatal(err)
	}
	var document map[string]any
	if err := json.Unmarshal(data, &document); err != nil {
		t.Fatal(err)
	}
	return document
}

func credentialTokens(t *testing.T) map[string]any {
	t.Helper()
	tokens, ok := readCredential(t)["tokens"].(map[string]any)
	if !ok {
		t.Fatal("credential document has no tokens object")
	}
	return tokens
}

// oauthRequests returns the recorded token-endpoint requests.
func oauthRequests(t *testing.T) []simRequest {
	t.Helper()
	var out []simRequest
	for _, request := range simRequests(t, "codex-oauth") {
		if strings.HasSuffix(request.Path, "/oauth/token") {
			out = append(out, request)
		}
	}
	return out
}

// TestSubscriptionTokenRefreshPersistsRotation proves an expiring mount
// credential is refreshed exactly once, the rotated grant is persisted
// atomically with unknown members preserved, and the next request adopts it.
func TestSubscriptionTokenRefreshPersistsRotation(t *testing.T) {
	resetSuite(t)
	rewriteCredential(t, map[string]any{
		"access_token":  claimsToken(t, 0),
		"refresh_token": seedRefresh,
		"account_id":    account,
		"expires_at":    time.Now().Add(10 * time.Second).UTC().Format(time.RFC3339),
	}, map[string]any{"other_sessions": []string{"keep"}})
	status, body := post(t, "/codex-sse/v1/messages", messagesRequest, nil)
	if status != http.StatusOK {
		t.Fatalf("status %d body %s", status, body)
	}
	refreshes := oauthRequests(t)
	if len(refreshes) != 1 {
		t.Fatalf("%d refresh requests, want 1", len(refreshes))
	}
	var grant map[string]string
	if err := json.Unmarshal(refreshes[0].body(t), &grant); err != nil {
		t.Fatal(err)
	}
	if grant["grant_type"] != "refresh_token" || grant["refresh_token"] != seedRefresh || grant["client_id"] == "" {
		t.Fatalf("refresh grant = %v", grant)
	}
	after := readCredential(t)
	tokens := credentialTokens(t)
	if tokens["refresh_token"] == seedRefresh {
		t.Fatal("the rotated refresh token was not persisted")
	}
	if sessions, ok := after["other_sessions"].([]any); !ok || len(sessions) != 1 || sessions[0] != "keep" {
		t.Fatalf("unknown document members were not preserved: %v", after)
	}
	// A second request uses the persisted grant without another refresh.
	if status, body := post(t, "/codex-sse/v1/messages", messagesRequest, nil); status != http.StatusOK {
		t.Fatalf("second request: %d %s", status, body)
	}
	if got := len(oauthRequests(t)); got != 1 {
		t.Fatalf("%d refresh requests after the second exchange, want 1", got)
	}
}

// TestSubscriptionSelective401 proves an expired-token 401 refreshes and
// retries once, while a workspace refusal relays untouched.
func TestSubscriptionSelective401(t *testing.T) {
	resetSuite(t)
	simScript(t, "codex-subscription",
		`{"turns":[{"respond":"error","status":401,"errorBody":"{\"detail\":\"Unauthorized\"}"},{"respond":"text","text":"recovered"}]}`)
	status, body := post(t, "/codex-sse/v1/messages", messagesRequest, nil)
	if status != http.StatusOK || !strings.Contains(body, "recovered") {
		t.Fatalf("status %d body %s", status, body)
	}
	if got := len(oauthRequests(t)); got != 1 {
		t.Fatalf("%d refresh requests after a 401, want 1", got)
	}
	if got := len(codexRequests(t)); got != 2 {
		t.Fatalf("%d upstream attempts, want 2", got)
	}

	resetSuite(t)
	simScript(t, "codex-subscription",
		`{"turns":[{"respond":"error","status":403,"errorBody":"{\"detail\":{\"code\":\"invalid_workspace_selected\"}}"}]}`)
	status, body = post(t, "/codex-sse/v1/messages", messagesRequest, nil)
	if status != http.StatusForbidden || !strings.Contains(body, "invalid_workspace_selected") {
		t.Fatalf("workspace refusal status %d body %s, want the upstream 403 relayed", status, body)
	}
	if got := len(oauthRequests(t)); got != 0 {
		t.Fatalf("%d refresh requests after a workspace 403, want 0", got)
	}
}

// TestSubscriptionResponsesLite proves the explicit Lite shape reaches the
// backend: tools and base instructions inside input, serial tool calls, the
// all-turns reasoning context, and the Lite header.
func TestSubscriptionResponsesLite(t *testing.T) {
	resetSuite(t)
	tool := `{"type":"function","name":"lookup","description":"Look up a value.","input_schema":{"type":"object","properties":{"q":{"type":"string"}},"required":["q"]}}`
	status, body := post(t, "/codex-lite/v1/messages", `{"model":"model-codex-lite","max_tokens":64,"tools":[`+tool+`],"messages":[{"role":"user","content":"hello"}]}`, nil)
	if status != http.StatusOK {
		t.Fatalf("status %d body %s", status, body)
	}
	requests := codexRequests(t)
	if len(requests) != 1 {
		t.Fatalf("%d upstream requests, want 1", len(requests))
	}
	if got := requests[0].Headers["X-Openai-Internal-Codex-Responses-Lite"]; got != "true" {
		t.Errorf("Lite header = %q, want true", got)
	}
	var sent struct {
		Instructions json.RawMessage `json:"instructions"`
		Tools        json.RawMessage `json:"tools"`
		Parallel     *bool           `json:"parallel_tool_calls"`
		Reasoning    struct {
			Context string `json:"context"`
		} `json:"reasoning"`
		Input []struct {
			Type  string `json:"type"`
			Role  string `json:"role"`
			Tools []struct {
				Name string `json:"name"`
			} `json:"tools"`
		} `json:"input"`
	}
	if err := json.Unmarshal(requests[0].body(t), &sent); err != nil {
		t.Fatal(err)
	}
	if sent.Instructions != nil || sent.Tools != nil {
		t.Errorf("top-level instructions/tools reached a Lite upstream: %s", requests[0].body(t))
	}
	if sent.Parallel == nil || *sent.Parallel || sent.Reasoning.Context != "all_turns" {
		t.Errorf("parallel/context = %v/%q", sent.Parallel, sent.Reasoning.Context)
	}
	if len(sent.Input) == 0 || sent.Input[0].Type != "additional_tools" || sent.Input[0].Role != "developer" ||
		len(sent.Input[0].Tools) != 1 || sent.Input[0].Tools[0].Name != "lookup" {
		t.Errorf("input does not lead with the additional_tools definitions: %s", requests[0].body(t))
	}
}

// TestSubscriptionCatalogDrivesLite proves the fetched Codex catalog selects
// the Lite shape for the model it marks, with no name inference.
func TestSubscriptionCatalogDrivesLite(t *testing.T) {
	resetSuite(t)
	status, body := post(t, "/codex-catalog/v1/messages", `{"model":"model-codex-catalog","max_tokens":64,"messages":[{"role":"user","content":"hello"}]}`, nil)
	if status != http.StatusOK {
		t.Fatalf("status %d body %s", status, body)
	}
	requests := codexRequests(t)
	if len(requests) != 1 {
		t.Fatalf("%d upstream requests, want 1", len(requests))
	}
	if got := requests[0].Headers["X-Openai-Internal-Codex-Responses-Lite"]; got != "true" {
		t.Errorf("Lite header = %q, want true for a catalog Lite model", got)
	}
}

// circuitRejected reads the shaper's circuit-open rejection counter across
// every provider series.
func circuitRejected(t *testing.T) int64 {
	t.Helper()
	var samples []struct {
		Value string `json:"value"`
	}
	raw := harnessctl(t, "scrape", "-url", "http://shaper:9090/metrics", "-family", "shaper_circuit_rejected_total")
	if err := json.Unmarshal(raw, &samples); err != nil {
		t.Fatalf("scrape: %v: %s", err, raw)
	}
	var total int64
	for _, sample := range samples {
		if value, err := strconv.ParseInt(sample.Value, 10, 64); err == nil {
			total += value
		}
	}
	return total
}

// TestSubscriptionBreakerRejectsAfterUpstreamFailures proves the subscription
// mount's upstream failures feed its provider's circuit breaker: five failures
// open the circuit, and the next request is refused with 503 before it can
// reach the backend. The HALF_OPEN probe after the open timeout succeeds and
// closes it again, so the rest of the suite starts from CLOSED.
//
// It resets the suite first: the breaker is one circuit per provider, and the
// failure threshold counts failures within its window, so the earlier 401/403
// relay cases (not breaker failures) must not leave state in the count.
func TestSubscriptionBreakerRejectsAfterUpstreamFailures(t *testing.T) {
	resetSuite(t)
	turns := make([]string, 0, 6)
	for range 5 {
		turns = append(turns, `{"respond":"error","status":500,"errorBody":"{\"error\":\"boom\"}"}`)
	}
	turns = append(turns, `{"respond":"text","text":"recovered"}`)
	simScript(t, "codex-subscription", `{"turns":[`+strings.Join(turns, ",")+`]}`)
	for i := range 5 {
		status, body := post(t, "/codex-sse/v1/messages", messagesRequest, nil)
		if status < 500 {
			t.Fatalf("failure %d: status %d body %s", i+1, status, body)
		}
	}
	before := circuitRejected(t)
	status, body := post(t, "/codex-sse/v1/messages", messagesRequest, nil)
	if status != http.StatusServiceUnavailable || !strings.Contains(body, "circuit open") {
		t.Fatalf("status %d body %s, want the circuit-open refusal", status, body)
	}
	if got := circuitRejected(t); got != before+1 {
		t.Fatalf("circuit rejections %d -> %d, want exactly one", before, got)
	}
	if got := len(codexRequests(t)); got != 5 {
		t.Fatalf("%d upstream requests, want 5: the refused request must not reach the backend", got)
	}
	deadline := time.Now().Add(45 * time.Second)
	for {
		status, body = post(t, "/codex-sse/v1/messages", messagesRequest, nil)
		if status == http.StatusOK {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("the circuit never recovered: %d %s", status, body)
		}
		time.Sleep(250 * time.Millisecond)
	}
}

// TestSubscriptionInBandErrorStatus proves an SSE error frame's status is the
// status a JSON client receives, not the committed 200.
func TestSubscriptionInBandErrorStatus(t *testing.T) {
	resetSuite(t)
	simScript(t, "codex-subscription", `{"turns":[{"inBandStatus":429}]}`)
	status, body := post(t, "/codex-sse/v1/messages", messagesRequest, nil)
	if status != http.StatusTooManyRequests {
		t.Fatalf("status %d body %s, want the in-band 429", status, body)
	}
}

// TestSubscriptionSearchScrubbing proves the search endpoint never receives
// the Responses-only cache controls the backend rejects.
func TestSubscriptionSearchScrubbing(t *testing.T) {
	resetSuite(t)
	status, body := post(t, "/codex-sse/alpha/search",
		`{"model":"model-search","id":"search-1","input":[{"type":"text","text":"query"}],"prompt_cache_key":"cache","prompt_cache_retention":"24h"}`, nil)
	if status != http.StatusOK {
		t.Fatalf("status %d body %s", status, body)
	}
	var search *simRequest
	for _, request := range codexRequests(t) {
		if request.Path == "/alpha/search" {
			search = &request
		}
	}
	if search == nil {
		t.Fatal("the search request never reached the backend")
	}
	if search.Verdict != "accepted" {
		t.Fatalf("the backend rejected the search request: %s", search.Rejection)
	}
	raw := string(search.body(t))
	for _, forbidden := range []string{"prompt_cache_key", "prompt_cache_retention"} {
		if strings.Contains(raw, forbidden) {
			t.Errorf("%s reached the search endpoint: %s", forbidden, raw)
		}
	}
}

// TestSubscriptionWebSocketFallback proves a refused upgrade falls back to
// HTTP SSE with the full context replayed, and the cooldown keeps the next
// request from retrying the upgrade.
func TestSubscriptionWebSocketFallback(t *testing.T) {
	resetSuite(t)
	const request = `{"model":"model-codex-fallback","max_tokens":64,"messages":[{"role":"user","content":"hello"}]}`
	for i := range 2 {
		status, body := post(t, "/codex-fallback/v1/messages", request, nil)
		if status != http.StatusOK || !strings.Contains(body, "default upstream reply") {
			t.Fatalf("request %d: %d %s", i+1, status, body)
		}
	}
	var upgrades, generations int
	for _, recorded := range simRequests(t, "codex-subscription-nows") {
		switch recorded.Method {
		case "GET":
			upgrades++
		case "POST":
			generations++
			var sent struct {
				PreviousResponseID string            `json:"previous_response_id"`
				Input              []json.RawMessage `json:"input"`
			}
			if err := json.Unmarshal(recorded.body(t), &sent); err != nil {
				t.Fatal(err)
			}
			if sent.PreviousResponseID != "" {
				t.Errorf("the fallback replayed previous_response_id %q", sent.PreviousResponseID)
			}
			if len(sent.Input) == 0 {
				t.Error("the fallback did not replay the full context")
			}
		}
	}
	if upgrades != 1 {
		t.Errorf("%d websocket upgrade attempts, want exactly one (the cooldown must cover the second request)", upgrades)
	}
	if generations != 2 {
		t.Errorf("%d HTTP generations, want 2", generations)
	}
}

// TestSubscriptionGatewayInferenceCredential proves the enterprise-gateway
// trust boundary: the configured inbound header replaces the stored credential,
// the gateway's own headers are consumed, and the account identity comes only
// from the inference token's claims.
func TestSubscriptionGatewayInferenceCredential(t *testing.T) {
	resetSuite(t)
	status, body := post(t, "/codex-gateway/v1/messages",
		`{"model":"model-codex-gateway","max_tokens":64,"messages":[{"role":"user","content":"hello"}]}`,
		map[string]string{
			"X-Inference-Authorization": "Bearer " + seedAccess,
			"Authorization":             "Bearer gateway-own-token",
			"Cookie":                    "auth-openid=gateway-session",
			"ChatGPT-Account-ID":        "spoofed-account",
		})
	if status != http.StatusOK {
		t.Fatalf("status %d body %s", status, body)
	}
	requests := codexRequests(t)
	if len(requests) != 1 {
		t.Fatalf("%d upstream requests, want 1", len(requests))
	}
	headers := requests[0].Headers
	if got := headers["Authorization"]; got != "Bearer "+seedAccess {
		t.Errorf("Authorization = %q, want the promoted inference credential", got)
	}
	for _, consumed := range []string{"X-Inference-Authorization", "Cookie"} {
		if got := headers[consumed]; got != "" {
			t.Errorf("%s was forwarded: %q", consumed, got)
		}
	}
	if got := headers["Chatgpt-Account-Id"]; got != account {
		t.Errorf("ChatGPT-Account-ID = %q, want the token's %q, never the inbound value", got, account)
	}
}

// TestSubscriptionMalformedWebSocketFrame proves a corrupt backend frame is a
// classified upstream failure with the exact client-visible contract: the
// Messages mount answers 502 with its api_error terminal, never a successful
// completion.
func TestSubscriptionMalformedWebSocketFrame(t *testing.T) {
	resetSuite(t)
	simScript(t, "codex-subscription", `{"turns":[{"malformedFrame":true}]}`)
	status, body := post(t, "/codex-ws/v1/messages",
		`{"model":"model-codex-ws","max_tokens":64,"messages":[{"role":"user","content":"hello"}]}`, nil)
	if status != http.StatusBadGateway {
		t.Fatalf("status = %d, want 502: %s", status, body)
	}
	var reply struct {
		Type  string `json:"type"`
		Error struct {
			Type string `json:"type"`
		} `json:"error"`
	}
	if err := json.Unmarshal([]byte(body), &reply); err != nil {
		t.Fatalf("reply: %v: %s", err, body)
	}
	if reply.Type != "error" || reply.Error.Type != "api_error" {
		t.Fatalf("terminal = %s/%s, want the api_error error terminal: %s", reply.Type, reply.Error.Type, body)
	}
	for _, success := range []string{"message_stop", "content_block", `"type":"message"`} {
		if strings.Contains(body, success) {
			t.Fatalf("the failed exchange carried a success terminal (%s): %s", success, body)
		}
	}
}

// TestSubscriptionCredentialRotationEvictsSocket proves a rotated credential
// revision closes the previous revision's idle socket instead of reusing it.
func TestSubscriptionCredentialRotationEvictsSocket(t *testing.T) {
	resetSuite(t)
	tool := `{"type":"function","name":"lookup","description":"Look up a value.","input_schema":{"type":"object","properties":{"q":{"type":"string"}},"required":["q"]}}`
	simScript(t, "codex-subscription", `{"turns":[{"respond":"tool_call","toolSelect":{"candidates":["lookup"],"args":{"q":"first"}}},{"respond":"text","text":"final answer"}]}`)
	status, body := post(t, "/codex-ws/v1/messages",
		`{"model":"model-codex-ws","max_tokens":64,"tools":[`+tool+`],"messages":[{"role":"user","content":"hello"}]}`, nil)
	if status != http.StatusOK {
		t.Fatalf("first turn: %d %s", status, body)
	}
	var reply struct {
		Content []struct {
			Type string `json:"type"`
			ID   string `json:"id"`
		} `json:"content"`
	}
	if err := json.Unmarshal([]byte(body), &reply); err != nil {
		t.Fatalf("first reply: %v: %s", err, body)
	}
	callID := ""
	for _, block := range reply.Content {
		if block.Type == "tool_use" {
			callID = block.ID
		}
	}
	if callID == "" {
		t.Fatalf("first reply carried no tool call: %s", body)
	}
	// Rotate the credential: the next exchange refreshes it and carries a new
	// revision, which must supersede the parked socket.
	rewriteCredential(t, map[string]any{
		"access_token":  claimsToken(t, 0),
		"refresh_token": seedRefresh,
		"account_id":    account,
		"expires_at":    time.Now().Add(10 * time.Second).UTC().Format(time.RFC3339),
	}, nil)
	second := `{"model":"model-codex-ws","max_tokens":64,"tools":[` + tool + `],"messages":[` +
		`{"role":"user","content":"hello"},` +
		`{"role":"assistant","content":[{"type":"tool_use","id":"` + callID + `","name":"lookup","input":{"q":"first"}}]},` +
		`{"role":"user","content":[{"type":"tool_result","tool_use_id":"` + callID + `","content":"value"}]}]}`
	if status, body := post(t, "/codex-ws/v1/messages", second, nil); status != http.StatusOK {
		t.Fatalf("second turn: %d %s", status, body)
	}
	upgrades := 0
	for _, request := range simRequests(t, "codex-subscription") {
		if request.Method == "GET" {
			upgrades++
		}
	}
	if upgrades != 2 {
		t.Errorf("%d WebSocket upgrades, want 2 (the rotated revision must evict the parked socket)", upgrades)
	}
	if len(oauthRequests(t)) != 1 {
		t.Errorf("%d refresh requests, want exactly one", len(oauthRequests(t)))
	}
}

// TestSubscriptionCodexCLI drives the real Codex CLI through a subscription
// mount: the CLI's own Responses request reaches the Codex backend, which
// accepts it.
func TestSubscriptionCodexCLI(t *testing.T) {
	resetSuite(t)
	command := `cd /workspace && OPENAI_API_KEY=test-key codex exec --skip-git-repo-check --dangerously-bypass-approvals-and-sandbox ` +
		`-c model_providers.shaper.base_url="http://shaper:8080/codex-sse" -m model-codex-sse "Say hello"`
	result := sshRun(t, "codex", command, 3*time.Minute)
	if result.ExitCode != 0 {
		t.Fatalf("codex exited %d: stdout %q stderr %q", result.ExitCode, result.Stdout, result.Stderr)
	}
	requests := codexRequests(t)
	if len(requests) == 0 {
		t.Fatal("the Codex CLI never reached the subscription backend")
	}
	for _, request := range requests {
		if request.Verdict == "rejected" {
			t.Fatalf("the backend rejected the CLI request: %s", request.Rejection)
		}
	}
}

// TestSubscriptionWebSocketToolLoop proves one authenticated socket serves a
// tool loop: prewarm, then incremental frames carrying only new input.
func TestSubscriptionWebSocketToolLoop(t *testing.T) {
	resetSuite(t)
	tool := `{"type":"function","name":"lookup","description":"Look up a value.","input_schema":{"type":"object","properties":{"q":{"type":"string"}},"required":["q"]}}`
	simScript(t, "codex-subscription", `{"turns":[{"respond":"tool_call","toolSelect":{"candidates":["lookup"],"args":{"q":"first"}}},{"respond":"text","text":"final answer"}]}`)
	first := `{"model":"model-codex-ws","max_tokens":64,"tools":[` + tool + `],"messages":[{"role":"user","content":"hello"}]}`
	status, body := post(t, "/codex-ws/v1/messages", first, nil)
	if status != http.StatusOK || !strings.Contains(body, "lookup") {
		t.Fatalf("first turn: %d %s", status, body)
	}
	var reply struct {
		Content []struct {
			Type string `json:"type"`
			ID   string `json:"id"`
		} `json:"content"`
	}
	if err := json.Unmarshal([]byte(body), &reply); err != nil {
		t.Fatalf("first reply: %v: %s", err, body)
	}
	callID := ""
	for _, block := range reply.Content {
		if block.Type == "tool_use" {
			callID = block.ID
		}
	}
	if callID == "" {
		t.Fatalf("first reply carried no tool call: %s", body)
	}
	// The tool result continues the same logical turn.
	second := `{"model":"model-codex-ws","max_tokens":64,"tools":[` + tool + `],"messages":[` +
		`{"role":"user","content":"hello"},` +
		`{"role":"assistant","content":[{"type":"tool_use","id":"` + callID + `","name":"lookup","input":{"q":"first"}}]},` +
		`{"role":"user","content":[{"type":"tool_result","tool_use_id":"` + callID + `","content":"value"}]}]}`
	status, body = post(t, "/codex-ws/v1/messages", second, nil)
	if status != http.StatusOK || !strings.Contains(body, "final answer") {
		t.Fatalf("second turn: %d %s", status, body)
	}
	var frames []simRequest
	for _, request := range simRequests(t, "codex-subscription") {
		if request.Method == "WS" {
			frames = append(frames, request)
		}
	}
	if len(frames) != 3 {
		t.Fatalf("%d websocket frames, want prewarm plus two generations: %+v", len(frames), frames)
	}
	var prewarm map[string]any
	if err := json.Unmarshal(frames[0].body(t), &prewarm); err != nil {
		t.Fatal(err)
	}
	if generate, ok := prewarm["generate"].(bool); !ok || generate {
		t.Fatalf("the first frame is not a prewarm: %v", prewarm)
	}
	for i, want := range []struct {
		input    int
		previous bool
	}{{input: 0, previous: true}, {input: 1, previous: true}} {
		var frame struct {
			PreviousResponseID string            `json:"previous_response_id"`
			Input              []json.RawMessage `json:"input"`
		}
		if err := json.Unmarshal(frames[i+1].body(t), &frame); err != nil {
			t.Fatal(err)
		}
		if frame.PreviousResponseID == "" {
			t.Errorf("generation %d did not chain previous_response_id", i+1)
		}
		if len(frame.Input) != want.input {
			t.Errorf("generation %d input = %d items, want %d", i+1, len(frame.Input), want.input)
		}
	}
	var secondFrame struct {
		Input []struct {
			Type string `json:"type"`
		} `json:"input"`
	}
	if err := json.Unmarshal(frames[2].body(t), &secondFrame); err != nil {
		t.Fatal(err)
	}
	if len(secondFrame.Input) != 1 || secondFrame.Input[0].Type != "function_call_output" {
		t.Fatalf("the reused generation sent %+v, want only the tool result", secondFrame.Input)
	}
}

// replayedMessagesRequest builds the next turn of a Messages conversation by
// resending the assistant content of a delivered reply verbatim - exactly what
// the client does - followed by a follow-up user message.
func replayedMessagesRequest(t *testing.T, model, firstBody string) string {
	t.Helper()
	var reply struct {
		Content []map[string]any `json:"content"`
	}
	if err := json.Unmarshal([]byte(firstBody), &reply); err != nil {
		t.Fatalf("first reply: %v: %s", err, firstBody)
	}
	if len(reply.Content) == 0 {
		t.Fatalf("first reply carried no content: %s", firstBody)
	}
	content, err := json.Marshal(reply.Content)
	if err != nil {
		t.Fatal(err)
	}
	return `{"model":"` + model + `","max_tokens":64,"messages":[` +
		`{"role":"user","content":"hello"},` +
		`{"role":"assistant","content":` + string(content) + `},` +
		`{"role":"user","content":"again"}]}`
}

// replayUpstreamRequest replays the first reply and returns the backend's
// recorded request for the second exchange.
func replayUpstreamRequest(t *testing.T, mount, model, firstBody string) simRequest {
	t.Helper()
	status, body := post(t, mount, replayedMessagesRequest(t, model, firstBody), nil)
	if status != http.StatusOK {
		t.Fatalf("replayed turn: %d %s", status, body)
	}
	requests := codexRequests(t)
	if len(requests) != 2 {
		t.Fatalf("%d upstream requests, want 2", len(requests))
	}
	if requests[1].Verdict != "accepted" {
		t.Fatalf("the backend rejected the replayed history: %s", requests[1].Rejection)
	}
	return requests[1]
}

// stringOf reads a JSON string member.
func stringOf(value any) string {
	s, _ := value.(string)
	return s
}

// subscriptionStreamContent replays a streamed Messages reply as the assistant
// content blocks a client keeps: text, thinking and signature deltas are
// accumulated into their block.
func subscriptionStreamContent(t *testing.T, body string) []map[string]any {
	t.Helper()
	var blocks []map[string]any
	var current map[string]any
	for line := range strings.SplitSeq(body, "\n") {
		payload, ok := strings.CutPrefix(line, "data: ")
		if !ok {
			continue
		}
		var event struct {
			Type         string         `json:"type"`
			ContentBlock map[string]any `json:"content_block"`
			Delta        struct {
				Type      string `json:"type"`
				Text      string `json:"text"`
				Thinking  string `json:"thinking"`
				Signature string `json:"signature"`
			} `json:"delta"`
		}
		if err := json.Unmarshal([]byte(payload), &event); err != nil {
			t.Fatalf("stream event: %v: %s", err, payload)
		}
		switch event.Type {
		case "content_block_start":
			current = event.ContentBlock
			blocks = append(blocks, current)
		case "content_block_delta":
			if current == nil {
				t.Fatalf("delta before a block start: %s", payload)
			}
			switch event.Delta.Type {
			case "text_delta":
				current["text"] = stringOf(current["text"]) + event.Delta.Text
			case "thinking_delta":
				current["thinking"] = stringOf(current["thinking"]) + event.Delta.Thinking
			case "signature_delta":
				current["signature"] = stringOf(current["signature"]) + event.Delta.Signature
			}
		case "content_block_stop":
			current = nil
		}
	}
	if len(blocks) == 0 {
		t.Fatalf("stream carried no content blocks: %s", body)
	}
	return blocks
}

// requireReplayedReasoning asserts the backend's recorded request carries a
// reasoning item whose encrypted content was restored (never the client's
// sealed carrier).
func requireReplayedReasoning(t *testing.T, request simRequest) {
	t.Helper()
	var sent struct {
		Input []struct {
			Type             string `json:"type"`
			EncryptedContent string `json:"encrypted_content"`
		} `json:"input"`
	}
	if err := json.Unmarshal(request.body(t), &sent); err != nil {
		t.Fatal(err)
	}
	reasoning := 0
	for _, item := range sent.Input {
		if item.Type != "reasoning" {
			continue
		}
		reasoning++
		if item.EncryptedContent == "" {
			t.Error("the replayed reasoning carried no encrypted_content")
		}
	}
	if reasoning == 0 {
		t.Fatalf("no reasoning item reached the backend: %s", request.body(t))
	}
}

// TestSubscriptionReasoningRoundTrip proves an upstream reasoning item crosses
// the subscription mount as a sealed client block and comes back as the
// backend's own reasoning: the replayed history carries a reasoning input with
// restored encrypted content, and the backend - which verifies its signatures
// and requires each reasoning item's paired items - accepts it.
func TestSubscriptionReasoningRoundTrip(t *testing.T) {
	resetSuite(t)
	simScript(t, "codex-subscription", `{"turns":[{"respond":"text","text":"first answer","thinking":{"text":"weighing it"}}]}`)
	status, body := post(t, "/codex-sse/v1/messages", messagesRequest, nil)
	if status != http.StatusOK {
		t.Fatalf("first turn: %d %s", status, body)
	}
	requireReplayedReasoning(t, replayUpstreamRequest(t, "/codex-sse/v1/messages", "model-codex-sse", body))
}

// TestSubscriptionStreamedReasoningRoundTrip proves the streamed form of the
// same round trip: the carrier emitted across SSE thinking/signature deltas
// replays as the backend's own reasoning input.
func TestSubscriptionStreamedReasoningRoundTrip(t *testing.T) {
	resetSuite(t)
	simScript(t, "codex-subscription", `{"turns":[{"respond":"text","text":"first answer","thinking":{"text":"weighing it"}}]}`)
	status, body := post(t, "/codex-sse/v1/messages",
		`{"model":"model-codex-sse","max_tokens":64,"stream":true,"messages":[{"role":"user","content":"hello"}]}`,
		map[string]string{"Accept": "text/event-stream"})
	if status != http.StatusOK {
		t.Fatalf("first turn: %d %s", status, body)
	}
	content, err := json.Marshal(subscriptionStreamContent(t, body))
	if err != nil {
		t.Fatal(err)
	}
	second := `{"model":"model-codex-sse","max_tokens":64,"messages":[` +
		`{"role":"user","content":"hello"},` +
		`{"role":"assistant","content":` + string(content) + `},` +
		`{"role":"user","content":"again"}]}`
	if status, body := post(t, "/codex-sse/v1/messages", second, nil); status != http.StatusOK {
		t.Fatalf("replayed turn: %d %s", status, body)
	}
	requests := codexRequests(t)
	if len(requests) != 2 {
		t.Fatalf("%d upstream requests, want 2", len(requests))
	}
	if requests[1].Verdict != "accepted" {
		t.Fatalf("the backend rejected the replayed history: %s", requests[1].Rejection)
	}
	requireReplayedReasoning(t, requests[1])
}

// TestSubscriptionCompactionRoundTrip proves a server-side compaction item
// crosses the subscription mount sealed and comes back as the upstream's
// compaction input: the backend verifies the replayed encrypted content against
// the conversation, so a dropped or corrupted carrier is a rejection.
func TestSubscriptionCompactionRoundTrip(t *testing.T) {
	resetSuite(t)
	simScript(t, "codex-subscription", `{"turns":[{"respond":"text","text":"answer","compaction":"on_demand"}]}`)
	status, body := post(t, "/codex-sse/v1/messages", messagesRequest, nil)
	if status != http.StatusOK {
		t.Fatalf("first turn: %d %s", status, body)
	}
	request := replayUpstreamRequest(t, "/codex-sse/v1/messages", "model-codex-sse", body)
	var sent struct {
		Input []struct {
			Type             string `json:"type"`
			EncryptedContent string `json:"encrypted_content"`
		} `json:"input"`
	}
	if err := json.Unmarshal(request.body(t), &sent); err != nil {
		t.Fatal(err)
	}
	compaction := 0
	for _, item := range sent.Input {
		if item.Type != "compaction" {
			continue
		}
		compaction++
		if item.EncryptedContent == "" {
			t.Error("the replayed compaction carried no encrypted_content")
		}
	}
	if compaction == 0 {
		t.Fatalf("no compaction input reached the backend: %s", request.body(t))
	}
}

// TestSubscriptionNativeResponsesIngress proves the Responses-native surface of
// a subscription mount works: a Responses-shaped client (not Messages), sending
// its own session affinity identity exactly as the Codex CLI does, reaches the
// stateless backend and its streamed reply is relayed.
func TestSubscriptionNativeResponsesIngress(t *testing.T) {
	resetSuite(t)
	const session = "native-session"
	status, body := post(t, "/codex-sse/responses",
		`{"model":"model-codex-sse","stream":true,"store":false,"prompt_cache_key":"`+session+`","input":[{"role":"user","content":[{"type":"input_text","text":"hello"}]}]}`,
		map[string]string{"Session-Id": session, "Thread-Id": session, "X-Client-Request-Id": session})
	if status != http.StatusOK {
		t.Fatalf("status %d body %s", status, body)
	}
	if !strings.Contains(body, "default upstream reply") {
		t.Fatalf("the reply was not relayed: %s", body)
	}
	requests := codexRequests(t)
	if len(requests) != 1 || requests[0].Verdict != "accepted" {
		t.Fatalf("backend requests = %+v", requests)
	}
}

// TestSubscriptionInBandRateLimitsOverSSE proves a codex.rate_limits frame on
// the plain HTTP stream is consumed as transport telemetry: the client never
// sees it, and the quota it reports reaches the metrics (the in-band 33.7
// overrides the response headers' 14.5).
func TestSubscriptionInBandRateLimitsOverSSE(t *testing.T) {
	resetSuite(t)
	simScript(t, "codex-subscription", `{"turns":[{"respond":"text","text":"limits","rateLimits":true}]}`)
	status, body := post(t, "/codex-sse/v1/messages", messagesRequest, nil)
	if status != http.StatusOK || !strings.Contains(body, "limits") {
		t.Fatalf("status %d body %s", status, body)
	}
	if strings.Contains(body, "codex.rate_limits") {
		t.Fatalf("transport telemetry reached the client: %s", body)
	}
	var samples []struct {
		Labels map[string]string `json:"labels"`
		Value  string            `json:"value"`
	}
	raw := harnessctl(t, "scrape", "-url", "http://shaper:9090/metrics", "-family", "shaper_subscription_rate_limit_used_percent")
	if err := json.Unmarshal(raw, &samples); err != nil {
		t.Fatalf("scrape: %v: %s", err, raw)
	}
	primary := ""
	for _, sample := range samples {
		if sample.Labels["provider"] == "codex-sse" && sample.Labels["window"] == "primary" {
			primary = sample.Value
		}
	}
	if primary != "33.7" {
		t.Fatalf("primary used percent = %q, want the in-band 33.7 (the header said 14.5)", primary)
	}
}
