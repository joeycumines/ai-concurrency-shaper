//go:build unix

package config

import (
	"bytes"
	"encoding/base64"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"

	"github.com/joeycumines/ai-concurrency-shaper/internal/transcode"
)

func TestReasoningEnvelopeKeepsExecCredentialArgumentsPrivate(t *testing.T) {
	const secret = "upstream-only-credential"
	source, _ := execAuthSource(t, `printf '%s\n' "$4"`)
	var argv []string
	if err := json.Unmarshal([]byte(strings.TrimPrefix(source, "exec:")), &argv); err != nil {
		t.Fatal(err)
	}
	command, err := json.Marshal(append(argv, secret))
	if err != nil {
		t.Fatal(err)
	}
	t.Setenv("TEST_ENVELOPE_KEY", strings.Repeat("k", 32))
	cfg, err := Parse([]string{
		"-upstream", "https://upstream.example",
		"-auth-source", "exec:" + string(command),
		"-auth-mode", "bearer", "-auth-source-ttl", "1h",
		"-transcode-responses-messages", "-transcode-envelope-key", "env:TEST_ENVELOPE_KEY",
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := cfg.ResolveAndValidate(); err != nil {
		t.Fatal(err)
	}
	h := transcode.NewTranscodeHandler(transcode.HandlerConfig{
		Mapping:  cfg.Providers[0].TranscodeMappings()[0].Mapping,
		Upstream: &url.URL{Scheme: "https", Host: "upstream.example"},
	}, func(r *http.Request) (*http.Response, error) {
		if r.Header.Get("X-Api-Key") != secret {
			t.Fatal("the exec credential did not authenticate the upstream request")
		}
		return &http.Response{
			StatusCode: http.StatusOK, Header: http.Header{"Content-Type": {"application/json"}},
			Body: io.NopCloser(strings.NewReader(`{"id":"msg_1","type":"message","role":"assistant","model":"m","content":[{"type":"thinking","thinking":"kept","signature":"opaque"},{"type":"text","text":"answer"}],"stop_reason":"end_turn","stop_sequence":null,"usage":{"input_tokens":1,"output_tokens":2}}`)),
		}, nil
	}, nil)
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest(http.MethodPost, "/v1/responses", strings.NewReader(`{"model":"m","input":"hi","max_output_tokens":64}`)))
	if rec.Code != http.StatusOK {
		t.Fatalf("status %d: %s", rec.Code, rec.Body)
	}
	var response struct {
		Output []struct {
			EncryptedContent string `json:"encrypted_content"`
		} `json:"output"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &response); err != nil {
		t.Fatal(err)
	}
	envelopes := 0
	for _, item := range response.Output {
		if item.EncryptedContent == "" {
			continue
		}
		envelopes++
		raw, err := base64.StdEncoding.DecodeString(item.EncryptedContent)
		if err != nil {
			t.Fatal(err)
		}
		if bytes.Contains(raw, []byte(secret)) || bytes.Contains(raw, []byte(argv[0])) {
			t.Fatal("the client can read private credential-helper arguments from the reasoning envelope")
		}
	}
	if envelopes != 1 {
		t.Fatalf("reasoning envelopes = %d, want 1", envelopes)
	}
}
