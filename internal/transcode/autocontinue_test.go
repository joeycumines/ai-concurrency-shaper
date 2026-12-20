package transcode

// Auto-continuation: one client exchange follows the upstream's hops inside
// one admitted slot and renders the merged reply once.

import (
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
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
				`data: {"usageMetadata":{"promptTokenCount":5,"candidatesTokenCount":7,"totalTokenCount":12}}` + "\n\n"
			if hop > 1 {
				chunk = `data: ` + geminiHopReply("hop-two", "") + "\n\n"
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
	if !strings.Contains(body, "hop-one") || !strings.Contains(body, "hop-two") {
		t.Fatalf("the merged stream is missing a hop's text: %s", body)
	}
	if !strings.Contains(body, `"output_tokens":9`) || strings.Count(body, "event: message_stop") != 1 {
		t.Fatalf("the trailing usage and final hop must form one terminal: %s", body)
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
