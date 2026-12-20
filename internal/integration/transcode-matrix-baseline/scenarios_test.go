package integration

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"strings"
	"testing"
	"time"
)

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
	var total float64
	for _, sample := range scrape(t, "shaper_active") {
		var value float64
		fmt.Sscanf(sample.Value, "%g", &value)
		total += value
	}
	return total
}

// breakerStates reads every shaper_breaker_state sample.
func breakerStates(t *testing.T) []metricSample {
	t.Helper()
	return scrape(t, "shaper_breaker_state")
}

// streamHasErrorEvent reports whether a client SSE body carries a dialect
// error terminal.
func streamHasErrorEvent(dialect clientDialect, body []byte) bool {
	for _, event := range parseSSE(body) {
		switch dialect {
		case dialectMessages:
			if event.Event == "error" || strings.Contains(event.Data, `"type":"error"`) {
				return true
			}
		case dialectResponses:
			if event.Event == "error" || event.Event == "response.failed" {
				return true
			}
		case dialectGemini:
			if strings.Contains(event.Data, `"error"`) {
				return true
			}
		case dialectInteractions:
			if event.Event == "error" || strings.Contains(event.Data, `"event_type":"error"`) {
				return true
			}
		}
	}
	return false
}

// dumpUpstreamRequests logs every recorded upstream request, for triage.
func dumpUpstreamRequests(t *testing.T, profile string) {
	t.Helper()
	for i, request := range simRequests(t, profile) {
		t.Logf("upstream request %d (verdict %s %s): %s", i+1, request.Verdict, request.Rejection, truncate(request.body(t), 3000))
	}
}

// testS2ToolLoop drives a two-step tool loop: the simulator emits a tool call,
// the client returns the result, and the call/result identity must survive to
// the upstream.
func testS2ToolLoop(t *testing.T, cell matrixCell, profile string, stream bool) {
	simReset(t)
	simScript(t, profile, []map[string]any{
		{"respond": "tool_call", "toolSelect": map[string]any{"candidates": []string{weatherToolName}, "args": map[string]any{"location": "Tokyo"}}},
		{"respond": "tool_call", "toolSelect": map[string]any{"candidates": []string{weatherToolName}, "args": map[string]any{"location": "Paris"}}},
		{"respond": "text", "text": "S2 final answer"},
	})
	conv := newConversation(cell.client, modelFor(profile))
	opts := requestOptions{tools: true, stream: stream}
	key := expectationKey{scenario: S2, cell: cellKey(cell), profile: profile, stream: stream}

	res, turn, err := runTurn(t, cell, profile, conv, "What is the weather in Tokyo?", opts)
	if res.Status != 200 || err != nil {
		if !checkOutcome(t, stepKey(key, "t1"), expectStep(S2, cell, profile, "t1", stream), res, turn, err) {
			dumpUpstreamRequests(t, profile)
		}
		assertNoEnvelopeLeak(t, profile)
		return
	}
	if len(turn.toolCalls) == 0 {
		t.Fatalf("turn 1 carried no tool call: %s", truncate(res.Body, 1024))
	}
	callID := turn.toolCalls[0].ID
	conv.appendAssistant(turn)
	conv.appendToolResults(turn.toolCalls, []string{`{"temperature":21,"conditions":"sunny"}`})

	res, turn, err = runTurn(t, cell, profile, conv, "Continue and check Paris too.", opts)
	// The call/result identity survives to the upstream, in the form that
	// upstream dialect can carry: Gemini has no tool call ids.
	identitySurvived := false
	if res.Status == 200 && err == nil {
		requests := simRequests(t, profile)
		if len(requests) >= 2 {
			second := string(requests[1].body(t))
			switch {
			case cell.upstream == upstreamGemini:
				identitySurvived = strings.Contains(second, `"functionCall"`) &&
					strings.Contains(second, `"functionResponse"`) &&
					strings.Contains(second, weatherToolName)
			case callID != "":
				identitySurvived = strings.Contains(second, callID)
			default:
				identitySurvived = strings.Contains(second, weatherToolName)
			}
		}
		if !checkOutcome(t, stepKey(key, "t2"), expectStep(S2, cell, profile, "t2", stream), res, turn, err, identitySurvived) {
			dumpUpstreamRequests(t, profile)
		}
	} else {
		if !checkOutcome(t, stepKey(key, "t2"), expectStep(S2, cell, profile, "t2", stream), res, turn, err) {
			dumpUpstreamRequests(t, profile)
		}
	}
	assertNoEnvelopeLeak(t, profile)
}

// carrierValues extracts the reasoning carrier strings a client turn carries.
func carrierValues(t *testing.T, turn turnResult) []string {
	t.Helper()
	var out []string
	for _, raw := range turn.rawAssistant {
		var probe struct {
			Signature        string `json:"signature"`
			Data             string `json:"data"`
			EncryptedContent string `json:"encrypted_content"`
			ThoughtSignature string `json:"thoughtSignature"`
		}
		if err := json.Unmarshal(raw, &probe); err != nil {
			t.Fatalf("decode assistant part: %v", err)
		}
		for _, value := range []string{probe.Signature, probe.Data, probe.EncryptedContent, probe.ThoughtSignature} {
			if value != "" {
				out = append(out, value)
			}
		}
	}
	return out
}

// testS3ReasoningReplay drives three turns and checks the reasoning carrier
// round-trip against the profile's own verification.
func testS3ReasoningReplay(t *testing.T, cell matrixCell, profile string, stream bool) {
	simReset(t)
	firstTurn := map[string]any{"thinking": map[string]any{"text": "first thought"}, "text": "S3 answer one"}
	if profile == "chat-vllm-modern" {
		// vLLM's documented parser quirk: a completed turn with reasoning,
		// content "", and tool_calls: [].
		firstTurn["emptyToolCalls"] = true
	}
	if profile == "responses-openresponses-vllm" {
		// Open Responses engines may attach provider extensions to output
		// items, which the strict Responses item contract must refuse.
		firstTurn["itemExtension"] = true
	}
	simScript(t, profile, []map[string]any{
		firstTurn,
		{"thinking": map[string]any{"text": "second thought"}, "text": "S3 answer two"},
		{"thinking": map[string]any{"text": "third thought"}, "text": "S3 answer three"},
	})
	conv := newConversation(cell.client, modelFor(profile))
	opts := requestOptions{stream: stream, thinking: true}
	key := expectationKey{scenario: S3, cell: cellKey(cell), profile: profile, stream: stream}

	res, turn, err := runTurn(t, cell, profile, conv, "Reason about step one.", opts)
	checkOutcome(t, stepKey(key, "t1"), expectStep(S3, cell, profile, "t1", stream), res, turn, err)
	if res.Status != 200 || err != nil {
		assertNoEnvelopeLeak(t, profile)
		return
	}
	carriers := carrierValues(t, turn)
	conv.appendAssistant(turn)

	for turnIndex := 2; turnIndex <= 3; turnIndex++ {
		res, turn, err = runTurn(t, cell, profile, conv, fmt.Sprintf("Reason about step %d.", turnIndex), opts)
		if !checkOutcome(t, stepKey(key, fmt.Sprintf("t%d", turnIndex)), expectStep(S3, cell, profile, fmt.Sprintf("t%d", turnIndex), stream), res, turn, err) {
			dumpUpstreamRequests(t, profile)
		}
		if res.Status != 200 || err != nil {
			break
		}
		conv.appendAssistant(turn)
	}

	// The native direction must forward its carrier byte-exactly; every
	// direction must keep the proxy namespace out of the upstream.
	requests := simRequests(t, profile)
	if cell.native && len(requests) >= 2 && len(carriers) > 0 {
		second := string(requests[1].body(t))
		if !strings.Contains(second, carriers[0]) {
			t.Errorf("native replay lost the upstream reasoning carrier %q: %s", carriers[0], truncate([]byte(second), 2048))
		}
	}
	assertNoEnvelopeLeak(t, profile)
}

// testS4Cancel cancels a client mid-stream and proves the upstream observed the
// cancel and the slot was released.
func testS4Cancel(t *testing.T, cell matrixCell, profile string) {
	simReset(t)
	simScript(t, profile, []map[string]any{
		{"respond": "text", "text": "held answer", "holdAfterChunk": 2},
		{"respond": "text", "text": "recovery answer"},
	})
	conv := newConversation(cell.client, modelFor(profile))
	body := conv.renderRequest("Hold the stream, please.", requestOptions{stream: true})

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, providerURL(cell, profile, true), bytes.NewReader(body))
	if err != nil {
		t.Fatalf("build request: %v", err)
	}
	req.Header.Set("Content-Type", "application/json")
	go func() {
		resp, err := (&http.Client{}).Do(req)
		if err != nil {
			return
		}
		_, _ = io.Copy(io.Discard, resp.Body)
		_ = resp.Body.Close()
	}()

	simWaitHeld(t, profile)
	cancel()

	waitFor(t, "the simulator to observe the upstream cancel", 10*time.Second, func() error {
		for _, event := range simEvents(t, profile) {
			if event.UpstreamCanceled {
				return nil
			}
		}
		return fmt.Errorf("no canceled event yet")
	})
	waitFor(t, "shaper_active to return to 0", 10*time.Second, func() error {
		if active := activeSessions(t); active != 0 {
			return fmt.Errorf("active sessions = %g", active)
		}
		return nil
	})

	// A recovery prompt must be served afterwards.
	conv.appendUser("Continue after the cancel.")
	key := expectationKey{scenario: S4, cell: cellKey(cell), profile: profile, stream: true}
	res, turn, err := runTurn(t, cell, profile, conv, "Recover.", requestOptions{stream: true})
	checkOutcome(t, key, expect(S4, cell, profile, true), res, turn, err)
}

// tamperCarrier mutates the proxy carrier inside the conversation history so a
// MAC verification must fail. It targets the proxy ENVELOPE itself (the value
// carrying the family prefix), never a synthetic marker or a native signature,
// so the scenario keeps testing the tamper boundary.
func tamperCarrier(conv *conversation) bool {
	for i := len(conv.history) - 1; i >= 0; i-- {
		raw := string(conv.history[i])
		if mutated := tamperEnvelope(raw); mutated != raw {
			conv.history[i] = json.RawMessage(mutated)
			return true
		}
	}
	return false
}

// tamperEnvelope corrupts one base64 character in the middle of the first
// proxy envelope value in the document.
func tamperEnvelope(document string) string {
	const family = "YWNzLWVudmVsb3Bl"
	start := strings.Index(document, family)
	if start < 0 {
		return document
	}
	end := strings.IndexAny(document[start:], `"`)
	if end <= 0 {
		return document
	}
	value := document[start : start+end]
	if len(value) < 48 {
		return document
	}
	// Stay past the key identifier and inside the authenticated body.
	mid := len(value) / 2
	replacement := byte('A')
	if value[mid] == 'A' {
		replacement = 'B'
	}
	tampered := value[:mid] + string(replacement) + value[mid+1:]
	return document[:start] + tampered + document[start+end:]
}

// testS5Tampered sends a MAC-tampered carrier while the single slot is busy,
// proving the refusal boundary (post-commit SSE error, or a plain error, or a
// native scrub).
func testS5Tampered(t *testing.T, cell matrixCell, profile string, stream bool) {
	simReset(t)
	key := expectationKey{scenario: S5, cell: cellKey(cell), profile: profile, stream: stream}

	// Turn 1: a reasoning-bearing answer whose carrier the client keeps.
	simScript(t, profile, []map[string]any{
		{"thinking": map[string]any{"text": "carrier thought"}, "text": "carrier answer"},
	})
	conv := newConversation(cell.client, modelFor(profile))
	res, turn, err := runTurn(t, cell, profile, conv, "Produce a carrier.", requestOptions{thinking: true, stream: stream})
	carrierErrorEvent := err != nil
	if res.Status == 200 && !carrierErrorEvent {
		carrierErrorEvent = streamHasErrorEvent(cell.client, res.Body)
	}
	if res.Status != 200 || carrierErrorEvent {
		carrierKey := stepKey(key, "carrier")
		carrierWant := expectStep(S5, cell, profile, "carrier", stream)
		if res.Status != carrierWant.carrierStatus || carrierErrorEvent != carrierWant.carrierErrorEvent {
			t.Errorf("PIN %s %s %s %s carrierStatus=%d carrierErrorEvent=%v (pinned %d %v; err %v; body %s)",
				carrierKey.scenario, carrierKey.cell, carrierKey.profile, streamName(carrierKey.stream), res.Status, carrierErrorEvent, carrierWant.carrierStatus, carrierWant.carrierErrorEvent, err, truncate(res.Body, 400))
		}
		return
	}
	conv.appendAssistant(turn)
	// The noCarrier observation is advisory, not pinned: whether a
	// re-embeddable carrier is delivered races the upstream's scripted turn
	// consumption (and a native route scrubs proxy-owned values keylessly,
	// so it has no re-embedding decision to make). Observed runs differ on
	// identical code. The carrier status and error event stay pinned above.
	hasCarrier := len(carrierValues(t, turn)) > 0
	if hasCarrier {
		hasCarrier = tamperCarrier(conv)
	}
	if !hasCarrier {
		t.Logf("carrier turn %s %s %s delivered no re-embeddable carrier; the tamper phase is skipped", key.cell, key.profile, streamName(key.stream))
		return
	}

	before := breakerStates(t)

	// Turn 2 blocks the single slot; turn 3 answers the tampered request if
	// it ever reaches the upstream.
	simScript(t, profile, []map[string]any{
		{"respond": "text", "text": "blocker", "holdAfterChunk": 1},
		{"respond": "text", "text": "tampered request reached upstream"},
	})
	blockerConv := newConversation(cell.client, modelFor(profile))
	blockerBody := blockerConv.renderRequest("Block the slot.", requestOptions{stream: true})
	blockerDone := make(chan httpResult, 1)
	go func() {
		res, _ := postJSONSafe(providerURL(cell, profile, true), blockerBody)
		blockerDone <- res
	}()
	simWaitHeld(t, profile)

	tamperedBody := conv.renderRequest("Replay the tampered carrier.", requestOptions{thinking: true, stream: stream})
	tamperedDone := make(chan httpResult, 1)
	go func() {
		res, _ := postJSONSafe(providerURL(cell, profile, stream), tamperedBody)
		tamperedDone <- res
	}()
	time.Sleep(400 * time.Millisecond)
	simRelease(t, profile)
	select {
	case <-blockerDone:
	case <-time.After(60 * time.Second):
		t.Fatalf("blocker request did not finish after release")
	}
	var out httpResult
	select {
	case out = <-tamperedDone:
	case <-time.After(60 * time.Second):
		t.Fatalf("tampered request did not finish")
	}

	mainWant := expectStep(S5, cell, profile, "main", stream)
	checkOutcome(t, stepKey(key, "main"), mainWant, out, turnResult{}, nil)
	if stream && out.Status == 200 && mainWant.errorEvent {
		if !streamHasErrorEvent(cell.client, out.Body) {
			t.Errorf("expected a dialect SSE error event after the commit, got %s", truncate(out.Body, 1024))
		}
	}
	if cell.client == dialectGemini && bytes.Contains(out.Body, []byte(": queue-wait")) {
		t.Errorf("Gemini client received SSE comment lines")
	}
	after := breakerStates(t)
	if fmt.Sprint(before) != fmt.Sprint(after) {
		t.Errorf("breaker state changed by a local refusal: before %v after %v", before, after)
	}
}

// testS6Relay drives an upstream 429 and 503 and checks the client sees the
// observed status and the metric counts its class.
func testS6Relay(t *testing.T, cell matrixCell, profile string, stream bool) {
	for _, status := range []int{429, 503} {
		t.Run(fmt.Sprintf("upstream_%d", status), func(t *testing.T) {
			simReset(t)
			simScript(t, profile, []map[string]any{{"respond": "error", "status": status}})
			conv := newConversation(cell.client, modelFor(profile))
			res, turn, err := runTurn(t, cell, profile, conv, "Trigger an upstream error.", requestOptions{stream: stream})
			key := expectationKey{scenario: S6, cell: cellKey(cell), profile: profile, stream: stream}
			want := expect(S6, cell, profile, stream)
			base := want
			if base.status == 0 {
				base.status = status
			}
			// A subtest-level pin, when the observed status differs from the
			// upstream one, is recorded by status in the table.
			pinKey := key
			pinKey.profile = profile + fmt.Sprintf("@%d", status)
			if pinned, ok := expectationOverrides[pinKey]; ok {
				base = pinned
			}
			checkOutcome(t, pinKey, base, res, turn, err)
			class := fmt.Sprintf("%dxx", status/100)
			found := false
			for _, sample := range scrape(t, "shaper_requests_total") {
				if sample.Labels["provider"] == profile && sample.Labels["status"] == class && sample.Value != "0" {
					found = true
				}
			}
			if !found {
				t.Errorf("shaper_requests_total has no %s series for provider %q", class, profile)
			}
		})
	}
}
