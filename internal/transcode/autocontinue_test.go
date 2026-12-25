package transcode

// Auto-continuation: one client exchange follows the upstream's hops inside
// one admitted slot and renders the merged reply once.

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"sync/atomic"
	"testing"
)

// geminiHopReply is one hop's Gemini reply; the token is empty on the last hop.
func geminiHopReply(text, token string) string {
	continuation := ""
	finish := "STOP"
	if token != "" {
		continuation = `,"continuationToken":"` + token + `"`
		finish = "CONTINUATION"
	}
	return `{"candidates":[{"content":{"parts":[{"text":"` + text + `"}]},"finishReason":"` + finish + `","index":0` + continuation + `}],` +
		`"usageMetadata":{"promptTokenCount":5,"candidatesTokenCount":2,"totalTokenCount":7},"modelVersion":"gemini-2.5-flash"}`
}

// TestAutoContinueMergesHops proves a continuation hop is fetched with the
// token, merged into one client response, and counted.
func TestAutoContinueMergesHops(t *testing.T) {
	mapping := Mapping{
		ClientRoute:      RouteKey{Method: http.MethodPost, Path: "/v1/messages"},
		ClientProtocol:   ClientMessages,
		UpstreamProtocol: UpstreamGemini,
		UpstreamPath:     "/v1beta",
		ModelMap:         ModelMap{AllowIdentity: true},
		LossPolicy:       allLossesPolicy(),
		Auth:             AuthPolicy{Mode: AuthNone},
		AutoContinue:     true,
		MaxContinuations: 4,
	}
	var hopRequests []string
	hop := 0
	var observed []string
	handler := NewTranscodeHandler(
		HandlerConfig{
			Mapping:  mapping,
			Upstream: &url.URL{Scheme: "https", Host: "upstream.example"},
			ContinuationObserver: func(dialect, outcome string) {
				observed = append(observed, dialect+"/"+outcome)
			},
		},
		func(r *http.Request) (*http.Response, error) {
			raw, _ := io.ReadAll(r.Body)
			hopRequests = append(hopRequests, string(raw))
			hop++
			reply := geminiHopReply("hop-one ", "next-token")
			if hop > 1 {
				reply = geminiHopReply("hop-two", "")
			}
			return &http.Response{
				StatusCode: http.StatusOK,
				Header:     http.Header{"Content-Type": {"application/json"}},
				Body:       io.NopCloser(strings.NewReader(reply)),
			}, nil
		},
		nil,
	)
	rec := httptest.NewRecorder()
	handler.ServeHTTP(rec, httptest.NewRequest(http.MethodPost, "/v1/messages",
		strings.NewReader(`{"model":"m","max_tokens":16,"messages":[{"role":"user","content":"hi"}]}`)))
	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d: %s", rec.Code, rec.Body)
	}
	if hop != 2 {
		t.Fatalf("hops = %d, want 2", hop)
	}
	if !strings.Contains(hopRequests[1], "next-token") {
		t.Fatalf("the second hop did not carry the continuation token: %s", hopRequests[1])
	}
	body := rec.Body.String()
	if !strings.Contains(body, "hop-one") || !strings.Contains(body, "hop-two") {
		t.Fatalf("the merged reply is missing a hop's text: %s", body)
	}
	if len(observed) != 1 || observed[0] != "gemini/completed" {
		t.Fatalf("hop observations = %v, want one completed gemini hop", observed)
	}
}

// TestAutoContinueHopLimit proves the bound stops the loop with the hop-limit
// outcome and still renders what was collected.
func TestAutoContinueHopLimit(t *testing.T) {
	mapping := Mapping{
		ClientRoute:      RouteKey{Method: http.MethodPost, Path: "/v1/messages"},
		ClientProtocol:   ClientMessages,
		UpstreamProtocol: UpstreamGemini,
		UpstreamPath:     "/v1beta",
		ModelMap:         ModelMap{AllowIdentity: true},
		LossPolicy:       allLossesPolicy(),
		Auth:             AuthPolicy{Mode: AuthNone},
		AutoContinue:     true,
		MaxContinuations: 1,
	}
	var observed []string
	handler := NewTranscodeHandler(
		HandlerConfig{
			Mapping:  mapping,
			Upstream: &url.URL{Scheme: "https", Host: "upstream.example"},
			ContinuationObserver: func(dialect, outcome string) {
				observed = append(observed, outcome)
			},
		},
		func(*http.Request) (*http.Response, error) {
			return &http.Response{
				StatusCode: http.StatusOK,
				Header:     http.Header{"Content-Type": {"application/json"}},
				Body:       io.NopCloser(strings.NewReader(geminiHopReply("again ", "always-more"))),
			}, nil
		},
		nil,
	)
	rec := httptest.NewRecorder()
	handler.ServeHTTP(rec, httptest.NewRequest(http.MethodPost, "/v1/messages",
		strings.NewReader(`{"model":"m","max_tokens":16,"messages":[{"role":"user","content":"hi"}]}`)))
	// A Messages client cannot carry the still-open continuation, so the hop
	// limit surfaces as the dialect refusal naming the token.
	if rec.Code != http.StatusBadGateway || !strings.Contains(rec.Body.String(), "continuation token") {
		t.Fatalf("status = %d: %s", rec.Code, rec.Body)
	}
	if len(observed) != 2 || observed[0] != "completed" || observed[1] != "hop_limit" {
		t.Fatalf("hop observations = %v, want completed then hop_limit", observed)
	}
}

// TestAutoContinueStreamMergesHops proves the stream path switches bodies at
// the hop boundary: the converter sees one continuous stream and the client
// receives both hops' text.
func TestAutoContinueStreamMergesHops(t *testing.T) {
	mapping := Mapping{
		ClientRoute:      RouteKey{Method: http.MethodPost, Path: "/v1/messages"},
		ClientProtocol:   ClientMessages,
		UpstreamProtocol: UpstreamGemini,
		UpstreamPath:     "/v1beta",
		ModelMap:         ModelMap{AllowIdentity: true},
		LossPolicy:       allLossesPolicy(),
		Auth:             AuthPolicy{Mode: AuthNone},
		AutoContinue:     true,
		MaxContinuations: 4,
		// The thinking-only hop is only carried for a client that renders
		// provider reasoning.
		ChatCapabilities: ChatCapabilities{ProviderReasoningThinking: true},
	}
	hop := 0
	var bodies []string
	handler := NewTranscodeHandler(
		HandlerConfig{Mapping: mapping, Upstream: &url.URL{Scheme: "https", Host: "upstream.example"}},
		func(r *http.Request) (*http.Response, error) {
			raw, _ := io.ReadAll(r.Body)
			bodies = append(bodies, string(raw))
			hop++
			chunk := `data: ` + strings.Replace(geminiHopReply("hop-one ", "next-token"), "CONTINUATION", "TOO_MANY_TOOL_CALLS", 1) + "\n\n" +
				`data: {"usageMetadata":{"promptTokenCount":5,"candidatesTokenCount":7,"totalTokenCount":12,"thoughtsTokenCount":3}}` + "\n\n"
			if hop > 1 {
				// A thinking-only hop: it carries no visible text, and its
				// thought tokens are summed with the first hop's.
				chunk = `data: ` + strings.Replace(
					strings.Replace(geminiHopReply("", ""), `{"text":""}`, `{"text":"hop-two-thought","thought":true}`, 1),
					`"totalTokenCount":7`, `"totalTokenCount":7,"thoughtsTokenCount":4`, 1,
				) + "\n\n"
			}
			return &http.Response{
				StatusCode: http.StatusOK,
				Header:     http.Header{"Content-Type": {"text/event-stream"}},
				Body:       io.NopCloser(strings.NewReader(chunk)),
			}, nil
		},
		nil,
	)
	request := httptest.NewRequest(http.MethodPost, "/v1/messages",
		strings.NewReader(`{"model":"m","max_tokens":16,"stream":true,"messages":[{"role":"user","content":"hi"}]}`))
	request.Header.Set("Accept", "text/event-stream")
	rec := httptest.NewRecorder()
	handler.ServeHTTP(rec, request)
	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d: %s", rec.Code, rec.Body)
	}
	if hop != 2 {
		t.Fatalf("hops = %d, want 2", hop)
	}
	if !strings.Contains(bodies[1], "next-token") {
		t.Fatalf("the second hop did not carry the token: %s", bodies[1])
	}
	body := rec.Body.String()
	if !strings.Contains(body, "hop-one") || !strings.Contains(body, "hop-two-thought") {
		t.Fatalf("the merged stream is missing a hop's content: %s", body)
	}
	// The prompt usage is the FIRST hop's; the generated usage is the sum of
	// every hop's candidates and thoughts (7+2 candidates, 3+4 thoughts).
	if !strings.Contains(body, `"input_tokens":5`) {
		t.Fatalf("prompt usage is not the first hop's: %s", body)
	}
	if !strings.Contains(body, `"output_tokens":16`) || !strings.Contains(body, `"thinking_tokens":7`) {
		t.Fatalf("generated usage is not the summed candidates plus thoughts: %s", body)
	}
	if strings.Count(body, "event: message_stop") != 1 {
		t.Fatalf("the merged stream must end in exactly one terminal: %s", body)
	}
	// Content block indices stay monotonic across the hop boundary.
	last := -1
	for line := range strings.SplitSeq(body, "\n") {
		if !strings.Contains(line, `"type":"content_block_start"`) {
			continue
		}
		var event struct {
			Index int `json:"index"`
		}
		if err := json.Unmarshal([]byte(strings.TrimPrefix(line, "data: ")), &event); err != nil {
			t.Fatalf("bad content_block_start %q: %v", line, err)
		}
		if event.Index <= last {
			t.Fatalf("content block index %d is not after %d: %s", event.Index, last, body)
		}
		last = event.Index
	}
}

// A continuation token from a truncated stream cannot authorize another hop.
func TestAutoContinueTruncatedHopDoesNotContinue(t *testing.T) {
	mapping := Mapping{
		ClientRoute:    RouteKey{Method: http.MethodPost, Path: "/v1/messages"},
		ClientProtocol: ClientMessages, UpstreamProtocol: UpstreamGemini,
		UpstreamPath: "/v1beta", ModelMap: ModelMap{AllowIdentity: true},
		LossPolicy: allLossesPolicy(), Auth: AuthPolicy{Mode: AuthNone}, AutoContinue: true,
	}
	hops := 0
	handler := NewTranscodeHandler(HandlerConfig{Mapping: mapping, Upstream: &url.URL{Scheme: "https", Host: "upstream.example"}}, func(*http.Request) (*http.Response, error) {
		hops++
		return &http.Response{StatusCode: http.StatusOK, Header: http.Header{"Content-Type": {"text/event-stream"}}, Body: io.NopCloser(strings.NewReader("data: {\"candidates\":[{\"content\":{\"parts\":[{\"text\":\"partial\"}]},\"continuationToken\":\"next-token\"}]}\n\n"))}, nil
	}, nil)
	rec := httptest.NewRecorder()
	handler.ServeHTTP(rec, httptest.NewRequest(http.MethodPost, "/v1/messages", strings.NewReader(`{"model":"m","max_tokens":16,"stream":true,"messages":[{"role":"user","content":"hi"}]}`)))
	if hops != 1 || !strings.Contains(rec.Body.String(), "event: error") || strings.Contains(rec.Body.String(), "event: message_stop") {
		t.Fatalf("hops=%d body=%s", hops, rec.Body)
	}
}

func TestAutoContinueInteractions(t *testing.T) {
	for _, streaming := range []bool{false, true} {
		t.Run(map[bool]string{false: "batch", true: "stream"}[streaming], func(t *testing.T) {
			mapping := Mapping{
				ClientRoute:    RouteKey{Method: http.MethodPost, Path: "/v1/messages"},
				ClientProtocol: ClientMessages, UpstreamProtocol: UpstreamInteractions,
				UpstreamPath: "/v1beta/interactions", ModelMap: ModelMap{AllowIdentity: true},
				LossPolicy: allLossesPolicy(), Auth: AuthPolicy{Mode: AuthNone}, AutoContinue: true,
			}
			var requests []string
			var observations []string
			handler := NewTranscodeHandler(HandlerConfig{Mapping: mapping, Upstream: &url.URL{Scheme: "https", Host: "upstream.example"}, ContinuationObserver: func(dialect, outcome string) { observations = append(observations, dialect+"/"+outcome) }}, func(r *http.Request) (*http.Response, error) {
				raw, err := io.ReadAll(r.Body)
				if err != nil {
					return nil, err
				}
				requests = append(requests, string(raw))
				id, terminal, text := "first", `"status":"requires_continuation","continuation_token":"next-hop"`, "one "
				if len(requests) > 1 {
					id, terminal, text = "second", `"status":"completed"`, "two"
				}
				resource := `{"id":"` + id + `","model":"m",` + terminal + `,"steps":[{"type":"model_output","content":[{"type":"text","text":"` + text + `"}]}],"usage":{"total_input_tokens":8,"total_output_tokens":2,"total_tokens":10}}`
				kind := "application/json"
				body := resource
				if streaming {
					kind = "text/event-stream"
					body = "event: interaction.created\ndata: {\"event_type\":\"interaction.created\",\"interaction\":{\"id\":\"" + id + "\",\"status\":\"in_progress\"}}\n\n" +
						"event: interaction.completed\ndata: {\"event_type\":\"interaction.completed\",\"interaction\":" + resource + "}\n\n"
				}
				return &http.Response{StatusCode: http.StatusOK, Header: http.Header{"Content-Type": {kind}}, Body: io.NopCloser(strings.NewReader(body))}, nil
			}, nil)
			stream := "false"
			if streaming {
				stream = "true"
			}
			rec := httptest.NewRecorder()
			handler.ServeHTTP(rec, httptest.NewRequest(http.MethodPost, "/v1/messages", strings.NewReader(`{"model":"m","max_tokens":16,"stream":`+stream+`,"messages":[{"role":"user","content":"hi"}]}`)))
			if rec.Code != http.StatusOK || len(requests) != 2 || !strings.Contains(requests[1], `"continuation_token":"next-hop"`) || !strings.Contains(rec.Body.String(), "one ") || !strings.Contains(rec.Body.String(), "two") {
				t.Fatalf("status=%d requests=%v body=%s", rec.Code, requests, rec.Body)
			}
			if streaming && strings.Count(rec.Body.String(), "event: message_stop") != 1 {
				t.Fatalf("expected one terminal: %s", rec.Body)
			}
			if len(observations) != 1 || observations[0] != "interactions/completed" {
				t.Fatalf("observations=%v", observations)
			}
		})
	}
}

// failingSecretSource serves a fresh credential for its first three
// resolutions (the construction freeze, the initial request, and the first
// hop), then fails like a credential backend that went down mid-exchange.
type failingSecretSource struct{ calls atomic.Int32 }

func (s *failingSecretSource) Secret(context.Context) (string, error) {
	n := s.calls.Add(1)
	if n > 3 {
		return "", errors.New("credential backend unavailable")
	}
	return fmt.Sprintf("key-%d", n), nil
}

func (s *failingSecretSource) Invalidate(string) {}

func (s *failingSecretSource) Reacquire(ctx context.Context, _ string) (string, error) {
	return s.Secret(ctx)
}

// TestAutoContinueLocalHopFailureIsNotUpstream proves a hop that fails while
// re-rendering or re-authenticating is a local failure: it never reaches the
// upstream and never feeds the circuit breaker as an upstream failure.
func TestAutoContinueLocalHopFailureIsNotUpstream(t *testing.T) {
	for _, streaming := range []bool{false, true} {
		t.Run(map[bool]string{false: "batch", true: "stream"}[streaming], func(t *testing.T) {
			source := &failingSecretSource{}
			mapping := Mapping{
				ClientRoute:    RouteKey{Method: http.MethodPost, Path: "/v1/messages"},
				ClientProtocol: ClientMessages, UpstreamProtocol: UpstreamInteractions,
				UpstreamPath: "/v1beta/interactions", ModelMap: ModelMap{AllowIdentity: true},
				LossPolicy: allLossesPolicy(), Auth: AuthPolicy{Mode: AuthBearer, Secret: source}, AutoContinue: true,
			}
			requests := 0
			var observations []string
			handler := NewTranscodeHandler(HandlerConfig{Mapping: mapping, Upstream: &url.URL{Scheme: "https", Host: "upstream.example"}, ContinuationObserver: func(dialect, outcome string) {
				observations = append(observations, outcome)
			}}, func(r *http.Request) (*http.Response, error) {
				requests++
				resource := `{"id":"first","model":"m","status":"requires_continuation","continuation_token":"next-hop","steps":[{"type":"model_output","content":[{"type":"text","text":"one "}]}],"usage":{"total_input_tokens":8,"total_output_tokens":2,"total_tokens":10}}`
				kind := "application/json"
				body := resource
				if streaming {
					kind = "text/event-stream"
					body = "event: interaction.created\ndata: {\"event_type\":\"interaction.created\",\"interaction\":{\"id\":\"first\",\"status\":\"in_progress\"}}\n\n" +
						"event: interaction.completed\ndata: {\"event_type\":\"interaction.completed\",\"interaction\":" + resource + "}\n\n"
				}
				return &http.Response{StatusCode: http.StatusOK, Header: http.Header{"Content-Type": {kind}}, Body: io.NopCloser(strings.NewReader(body))}, nil
			}, nil)
			stream := "false"
			if streaming {
				stream = "true"
			}
			req := httptest.NewRequest(http.MethodPost, "/v1/messages", strings.NewReader(`{"model":"m","max_tokens":16,"stream":`+stream+`,"messages":[{"role":"user","content":"hi"}]}`))
			ctx, sink := WithOutcomeSink(req.Context())
			handler.ServeHTTP(httptest.NewRecorder(), req.WithContext(ctx))
			outcome, ok := sink.Load()
			if !ok {
				t.Fatal("no outcome recorded")
			}
			if outcome.UpstreamFailure {
				t.Fatalf("a local hop failure was classified as an upstream failure: %+v", outcome)
			}
			if requests != 2 {
				t.Fatalf("upstream requests = %d, want the initial request and one hop", requests)
			}
			if len(observations) != 2 || observations[0] != "completed" || observations[1] != "local_error" {
				t.Fatalf("continuation observations = %v", observations)
			}
		})
	}
}

// rotatingSecretSource hands out a new credential on every resolution. It is
// a full DynamicSecretSource, exactly like an exec: source, so the policy keeps
// the live source instead of freezing the first value.
type rotatingSecretSource struct {
	calls atomic.Int32
	last  atomic.Value
}

func (s *rotatingSecretSource) Secret(context.Context) (string, error) {
	value := fmt.Sprintf("key-%d", s.calls.Add(1))
	s.last.Store(value)
	return value, nil
}

func (s *rotatingSecretSource) Invalidate(string) {}

func (s *rotatingSecretSource) Reacquire(context.Context, string) (string, error) {
	if value, ok := s.last.Load().(string); ok {
		return value, nil
	}
	return s.Secret(context.Background())
}

// TestAutoContinueReauthenticatesEveryHop proves a continuation hop resolves
// the target credential again instead of reusing the first hop's value: with a
// rotating source each hop sends a fresh credential.
func TestAutoContinueReauthenticatesEveryHop(t *testing.T) {
	source := &rotatingSecretSource{}
	mapping := Mapping{
		ClientRoute:      RouteKey{Method: http.MethodPost, Path: "/v1/messages"},
		ClientProtocol:   ClientMessages,
		UpstreamProtocol: UpstreamGemini,
		UpstreamPath:     "/v1beta",
		ModelMap:         ModelMap{AllowIdentity: true},
		LossPolicy:       allLossesPolicy(),
		Auth:             AuthPolicy{Mode: AuthBearer, Secret: source},
		AutoContinue:     true,
		MaxContinuations: 4,
	}
	var sent []string
	hop := 0
	handler := NewTranscodeHandler(
		HandlerConfig{Mapping: mapping, Upstream: &url.URL{Scheme: "https", Host: "upstream.example"}},
		func(r *http.Request) (*http.Response, error) {
			sent = append(sent, r.Header.Get("Authorization"))
			hop++
			body := `data: ` + geminiHopReply("hop-one ", "next-token") + "\n\n"
			if hop > 1 {
				body = `data: ` + geminiHopReply("hop-two", "") + "\n\n"
			}
			return &http.Response{
				StatusCode: http.StatusOK,
				Header:     http.Header{"Content-Type": {"text/event-stream"}},
				Body:       io.NopCloser(strings.NewReader(body)),
			}, nil
		},
		nil,
	)
	request := httptest.NewRequest(http.MethodPost, "/v1/messages",
		strings.NewReader(`{"model":"m","max_tokens":16,"stream":true,"messages":[{"role":"user","content":"hi"}]}`))
	request.Header.Set("Accept", "text/event-stream")
	before := source.calls.Load()
	rec := httptest.NewRecorder()
	handler.ServeHTTP(rec, request)
	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d: %s", rec.Code, rec.Body)
	}
	// The startup freeze resolves once eagerly; the exchange itself must add
	// exactly one resolution per hop.
	if got := source.calls.Load() - before; got != 2 {
		t.Fatalf("credential resolved %d times during the exchange (sent %v), want once per hop", got, sent)
	}
	if len(sent) != 2 || sent[0] == sent[1] {
		t.Fatalf("hop credentials = %v, want a fresh one per hop", sent)
	}
}
