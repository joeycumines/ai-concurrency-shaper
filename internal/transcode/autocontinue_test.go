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
	if token != "" {
		continuation = `,"continuationToken":"` + token + `"`
	}
	return `{"candidates":[{"content":{"parts":[{"text":"` + text + `"}]},"finishReason":"STOP","index":0` + continuation + `}],` +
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
			chunk := `data: ` + geminiHopReply("hop-one ", "next-token") + "\n\n"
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
}
