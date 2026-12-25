package transcode

import (
	"errors"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"
)

// TestOutcomeUpstreamErrorFact pins the explicit upstream-side failure fact:
// it is independent of the breaker classification (a 422 is not a breaker
// failure but is an upstream error), excludes local failures and circuit
// rejections, and survives a provenance rewrite on client abort or downstream
// write failure.
func TestOutcomeUpstreamErrorFact(t *testing.T) {
	tests := []struct {
		name    string
		outcome Outcome
		want    bool
	}{
		{"upstream 422", Outcome{UpstreamAttempted: true, UpstreamStatus: Optional[int]{Value: 422, Set: true}, Provenance: ProvenanceUpstreamHTTP}, true},
		{"upstream 500", Outcome{UpstreamAttempted: true, UpstreamStatus: Optional[int]{Value: 500, Set: true}, Provenance: ProvenanceUpstreamHTTP, UpstreamFailure: true}, true},
		{"success 200", Outcome{UpstreamAttempted: true, UpstreamStatus: Optional[int]{Value: 200, Set: true}, Provenance: ProvenanceUpstreamHTTP, DownstreamComplete: true}, false},
		{"local failure 502", Outcome{UpstreamStatus: Optional[int]{Value: 502, Set: true}, Provenance: ProvenanceLocalRequestConversionError, LocalFailure: true}, false},
		{"circuit reject", Outcome{UpstreamStatus: Optional[int]{Value: 503, Set: true}, Provenance: ProvenanceLocalRequestConversionError, LocalFailure: true, CircuitRejected: true}, false},
		{"in-band 200", Outcome{UpstreamAttempted: true, UpstreamStatus: Optional[int]{Value: 200, Set: true}, Provenance: ProvenanceUpstreamBodyError, UpstreamFailure: true}, true},
		{"client abort after 429", Outcome{UpstreamAttempted: true, UpstreamStatus: Optional[int]{Value: 429, Set: true}, Provenance: ProvenanceClientAbort, ClientAborted: true, UpstreamFailure: true}, true},
		{"client abort after 200", Outcome{UpstreamAttempted: true, UpstreamStatus: Optional[int]{Value: 200, Set: true}, Provenance: ProvenanceClientAbort, ClientAborted: true}, false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := tt.outcome.UpstreamError(); got != tt.want {
				t.Fatalf("UpstreamError() = %v, want %v for %+v", got, tt.want, tt.outcome)
			}
			// The flowlog record carries the same explicit fact, so a
			// consumer never has to infer it from the breaker field.
			if got := flowOutcomeOf(tt.outcome, false).UpstreamError; got != tt.want {
				t.Fatalf("flowlog upstream_error = %v, want %v", got, tt.want)
			}
		})
	}
}

// directionFor returns the validated direction between two protocols.
func directionFor(t *testing.T, client ClientProtocol, upstream UpstreamProtocol) modelDirection {
	t.Helper()
	for _, d := range modelDirections() {
		if d.client.protocol == client && d.upstream.protocol == upstream {
			return d
		}
	}
	t.Fatalf("no direction %s<-%s", client, upstream)
	return modelDirection{}
}

// serveDirection runs one request through the production handler with the
// given round trip and returns the recorded outcome and the response.
func serveDirection(t *testing.T, d modelDirection, stream bool, roundTrip func(*http.Request) (*http.Response, error)) (Outcome, *httptest.ResponseRecorder) {
	t.Helper()
	var outcome Outcome
	h := NewTranscodeHandler(
		HandlerConfig{
			Mapping:  d.mapping(),
			Upstream: &url.URL{Scheme: "https", Host: "upstream.example"},
			BodyLimits: BodyLimits{
				AcceptedRequestBytes:    1 << 20,
				SuccessfulResponseBytes: 1 << 20,
				ErrorMessageBytes:       64,
			},
		},
		roundTrip,
		func(o Outcome) { outcome = o },
	)
	path, body := d.client.request(stream)
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest(http.MethodPost, path, strings.NewReader(body)))
	return outcome, rec
}

func upstreamJSON(status int, body string) *http.Response {
	return &http.Response{
		StatusCode: status,
		Header:     http.Header{"Content-Type": {"application/json"}},
		Body:       &chunkReader{body, 1 << 20},
	}
}

func upstreamSSE(body string) *http.Response {
	return &http.Response{
		StatusCode: http.StatusOK,
		Header:     http.Header{"Content-Type": {"text/event-stream"}},
		Body:       &chunkReader{body, 1 << 20},
	}
}

// failureLines returns the operator log lines that report a failure
// provenance (upstream or local), so a test counts reasons, not noise.
func failureLines(logged string) []string {
	var out []string
	for line := range strings.SplitSeq(logged, "\n") {
		if strings.Contains(line, "transcode: ") &&
			(strings.Contains(line, "[upstream_") || strings.Contains(line, "[local_") || strings.Contains(line, "[downstream_") || strings.Contains(line, "[client_")) {
			out = append(out, line)
		}
	}
	return out
}

// TestUpstreamFailureVisibility proves the operator-visible failure line: one
// bounded, sanitized line per failed exchange for an upstream HTTP error and an
// in-band stream error, none for a clean 2xx, exactly the pre-existing line for
// a local conversion error and for a transport error, and no forged second line
// from injected newlines.
func TestUpstreamFailureVisibility(t *testing.T) {
	d := directionFor(t, ClientMessages, UpstreamChatCompletions)

	t.Run("upstream http 422", func(t *testing.T) {
		logged := captureLog(t)
		outcome, _ := serveDirection(t, d, false, func(*http.Request) (*http.Response, error) {
			return upstreamJSON(http.StatusUnprocessableEntity, `{"error":{"message":"input rejected by content safety screening","type":"invalid_request_error"}}`), nil
		})
		if !outcome.UpstreamError() {
			t.Fatalf("outcome does not report an upstream error: %+v", outcome)
		}
		lines := failureLines(logged.String())
		if len(lines) != 1 {
			t.Fatalf("failure lines = %d, want 1: %q", len(lines), logged.String())
		}
		for _, want := range []string{"[upstream_http]", "422", "input rejected by content safety screening"} {
			if !strings.Contains(lines[0], want) {
				t.Fatalf("line %q lacks %q", lines[0], want)
			}
		}
	})

	t.Run("upstream http 500", func(t *testing.T) {
		logged := captureLog(t)
		_, _ = serveDirection(t, d, false, func(*http.Request) (*http.Response, error) {
			return upstreamJSON(http.StatusInternalServerError, `{"error":{"message":"boom"}}`), nil
		})
		lines := failureLines(logged.String())
		if len(lines) != 1 || !strings.Contains(lines[0], "500") || !strings.Contains(lines[0], "boom") {
			t.Fatalf("failure lines = %q, want one 500 with boom", lines)
		}
	})

	t.Run("in-band stream error", func(t *testing.T) {
		logged := captureLog(t)
		outcome, _ := serveDirection(t, d, true, func(*http.Request) (*http.Response, error) {
			return upstreamSSE("data: {\"error\":{\"message\":\"in-band boom\"}}\n\n"), nil
		})
		if !outcome.UpstreamError() {
			t.Fatalf("outcome does not report an upstream error: %+v", outcome)
		}
		lines := failureLines(logged.String())
		if len(lines) != 1 || !strings.Contains(lines[0], "[upstream_body_error]") || !strings.Contains(lines[0], "in-band boom") {
			t.Fatalf("failure lines = %q, want one in-band error with its reason", lines)
		}
	})

	t.Run("success logs nothing", func(t *testing.T) {
		logged := captureLog(t)
		outcome, rec := serveDirection(t, d, false, func(*http.Request) (*http.Response, error) {
			return upstreamJSON(http.StatusOK, `{"id":"chatcmpl-1","object":"chat.completion","created":1,"model":"m","choices":[{"index":0,"message":{"role":"assistant","content":"hi"},"finish_reason":"stop"}]}`), nil
		})
		if rec.Code != http.StatusOK || outcome.UpstreamError() {
			t.Fatalf("status = %d, outcome = %+v", rec.Code, outcome)
		}
		if lines := failureLines(logged.String()); len(lines) != 0 {
			t.Fatalf("a clean exchange logged failures: %q", lines)
		}
	})

	t.Run("local conversion error keeps its own line", func(t *testing.T) {
		logged := captureLog(t)
		var outcome Outcome
		h := NewTranscodeHandler(
			HandlerConfig{Mapping: d.mapping(), Upstream: &url.URL{Scheme: "https", Host: "upstream.example"}},
			func(*http.Request) (*http.Response, error) {
				t.Fatal("round trip must not be called for a client error")
				return nil, nil
			},
			func(o Outcome) { outcome = o },
		)
		rec := httptest.NewRecorder()
		// max_tokens is required: a local request-conversion refusal.
		h.ServeHTTP(rec, httptest.NewRequest(http.MethodPost, d.client.path, strings.NewReader(`{"model":"m","messages":[{"role":"user","content":"hi"}]}`)))
		if rec.Code != http.StatusBadRequest || !outcome.LocalFailure {
			t.Fatalf("status = %d, outcome = %+v", rec.Code, outcome)
		}
		lines := failureLines(logged.String())
		if len(lines) != 1 || !strings.Contains(lines[0], "[local_request_conversion_error]") {
			t.Fatalf("failure lines = %q, want exactly the existing local line", lines)
		}
	})

	t.Run("transport error logs once at its site", func(t *testing.T) {
		logged := captureLog(t)
		_, _ = serveDirection(t, d, false, func(*http.Request) (*http.Response, error) {
			return nil, errors.New("dial tcp 10.0.0.1:443: connection refused")
		})
		// The site line carries no provenance bracket; the outcome funnel must
		// not add a second one.
		if lines := failureLines(logged.String()); len(lines) != 0 {
			t.Fatalf("transport error was logged twice: %q", lines)
		}
		var transport []string
		for line := range strings.SplitSeq(logged.String(), "\n") {
			if strings.Contains(line, "transcode: ") && strings.Contains(line, "dial tcp") {
				transport = append(transport, line)
			}
		}
		if len(transport) != 1 {
			t.Fatalf("transport lines = %d, want exactly 1: %q", len(transport), logged.String())
		}
	})

	t.Run("corrupt upstream body logs once", func(t *testing.T) {
		logged := captureLog(t)
		outcome, _ := serveDirection(t, d, false, func(*http.Request) (*http.Response, error) {
			return upstreamJSON(http.StatusOK, `{"not":"chat"}`), nil
		})
		if !outcome.UpstreamError() {
			t.Fatalf("outcome does not report an upstream error: %+v", outcome)
		}
		// The outcome funnel is the ONLY line: the conversion site must not
		// log the same upstream body failure a second time.
		lines := failureLines(logged.String())
		if len(lines) != 1 || !strings.Contains(lines[0], "[upstream_body_error]") {
			t.Fatalf("failure lines = %q, want exactly one upstream_body_error line", lines)
		}
	})

	t.Run("newline injection stays one escaped line", func(t *testing.T) {
		logged := captureLog(t)
		_, _ = serveDirection(t, d, false, func(*http.Request) (*http.Response, error) {
			return upstreamJSON(http.StatusBadGateway, `{"error":{"message":"line1\nline2"}}`), nil
		})
		lines := failureLines(logged.String())
		if len(lines) != 1 {
			t.Fatalf("failure lines = %d, want 1: %q", len(lines), logged.String())
		}
		if strings.Contains(lines[0], "line1\nline2") || !strings.Contains(lines[0], `line1\nline2`) {
			t.Fatalf("injected newline was not escaped: %q", lines[0])
		}
	})

	t.Run("over-bound detail is truncated", func(t *testing.T) {
		logged := captureLog(t)
		long := strings.Repeat("a", 200)
		_, _ = serveDirection(t, d, false, func(*http.Request) (*http.Response, error) {
			return upstreamJSON(http.StatusBadGateway, `{"error":{"message":"`+long+`"}}`), nil
		})
		lines := failureLines(logged.String())
		if len(lines) != 1 {
			t.Fatalf("failure lines = %d, want 1: %q", len(lines), logged.String())
		}
		if strings.Count(lines[0], "a") > 64+8 {
			t.Fatalf("detail was not bounded by ErrorMessageBytes: %q", lines[0])
		}
	})

	t.Run("no detail renders no dangling separator", func(t *testing.T) {
		logged := captureLog(t)
		_, _ = serveDirection(t, d, false, func(*http.Request) (*http.Response, error) {
			return upstreamJSON(http.StatusInternalServerError, `{}`), nil
		})
		lines := failureLines(logged.String())
		if len(lines) != 1 {
			t.Fatalf("failure lines = %d, want 1: %q", len(lines), logged.String())
		}
		if strings.HasSuffix(lines[0], ": ") || strings.HasSuffix(lines[0], ":") {
			t.Fatalf("dangling separator: %q", lines[0])
		}
	})
}
