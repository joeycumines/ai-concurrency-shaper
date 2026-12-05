package transcode

import (
	"io"
	"net/http"
	"strings"
	"testing"
)

// An NVIDIA endpoint answered {"message":"Invalid request",...} and the client
// was shown that JSON as the text of its own error message.
func TestUpstreamErrorWithoutAnEnvelope(t *testing.T) {
	for body, want := range map[string]string{
		`{"message":"Invalid request","type":"Bad Request","code":400}`: "Invalid request",
		`{"detail":"Not Found"}`: "Not Found",
		`{"detail":[{"loc":["body","messages",0],"msg":"field required","type":"missing"}]}`: "body.messages.0: field required",
		`{"detail":[{"msg":"bad"}]}`:                 "bad",
		`{"error":"model not loaded"}`:               "model not loaded",
		`{"status":429,"title":"Too Many Requests"}`: "Too Many Requests",
		`{"code":7}`:  `{"code":7}`,
		`plain  text`: "plain text",
		`{"error":{"message":"enveloped","type":"t"},"message":"outer"}`: "enveloped",
	} {
		for _, upstream := range []UpstreamProtocol{UpstreamChatCompletions, UpstreamResponses} {
			got, err := ReadCanonicalUpstreamError(&http.Response{
				StatusCode: http.StatusBadRequest, Header: http.Header{}, Body: io.NopCloser(strings.NewReader(body)),
			}, upstream, 0)
			if err != nil || got.Message != want || got.Status != http.StatusBadRequest {
				t.Errorf("%s: %q %v, want %q", body, got.Message, err, want)
			}
		}
	}
}
