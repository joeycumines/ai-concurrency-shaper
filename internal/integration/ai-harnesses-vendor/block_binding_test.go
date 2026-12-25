package integration

import (
	"io"
	"net/http"
	"strings"
	"testing"
	"time"
)

// postRaw sends one JSON request to the shaper and returns its status and body.
func postRaw(t *testing.T, path, body string) (int, string) {
	t.Helper()
	req, err := http.NewRequest(http.MethodPost, shaperURL+path, strings.NewReader(body))
	if err != nil {
		t.Fatal(err)
	}
	req.Header.Set("Content-Type", "application/json")
	resp, err := (&http.Client{Timeout: 120 * time.Second}).Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	data, err := io.ReadAll(resp.Body)
	if err != nil {
		t.Fatal(err)
	}
	return resp.StatusCode, string(data)
}

// TestNativeMessagesBlockBindingReachesTheStrictBackend proves a natively
// served Messages exchange that uses thinking.block_binding works end to end:
// authentication strips the client's Anthropic-Beta header, the operator's
// configured thinking-binding beta is merged back on the wire, and the strict
// backend - which refuses a block_binding without its beta - accepts it.
func TestNativeMessagesBlockBindingReachesTheStrictBackend(t *testing.T) {
	simReset(t)
	status, body := postRaw(t, "/claude-code-messages/v1/messages",
		`{"model":"model-claude-code-messages","max_tokens":128,`+
			`"thinking":{"type":"enabled","budget_tokens":64,"block_binding":{"prefix_mismatch_behavior":"error"}},`+
			`"messages":[{"role":"user","content":"hello"}]}`)
	if status != http.StatusOK {
		t.Fatalf("status %d body %s", status, body)
	}
	requests := simRequests(t, "anthropic-fable-strict")
	if len(requests) != 1 {
		t.Fatalf("%d upstream requests, want 1: %+v", len(requests), requests)
	}
	request := requests[0]
	if request.Verdict != "accepted" {
		t.Fatalf("the strict backend rejected the request: %s", request.Rejection)
	}
	if beta := request.Headers["Anthropic-Beta"]; !strings.Contains(beta, "thinking-binding-controls-2026-08-01") {
		t.Fatalf("Anthropic-Beta = %q, want the merged thinking-binding beta", beta)
	}
	if raw := string(request.body(t)); !strings.Contains(raw, `"block_binding":{"prefix_mismatch_behavior":"error"}`) {
		t.Fatalf("the client's block_binding was not forwarded: %s", raw)
	}
}
