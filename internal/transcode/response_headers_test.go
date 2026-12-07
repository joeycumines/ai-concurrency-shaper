package transcode

import "testing"

func TestAllowedResponseHeaders(t *testing.T) {
	for _, h := range []string{
		"x-should-retry",
		"Retry-After",
		"anthropic-ratelimit-unified-5h-status",
		"anthropic-ratelimit-requests-remaining",
		"x-request-id",
	} {
		if !isAllowedResponseHeader(h) {
			t.Errorf("expected response header %q to be forwarded", h)
		}
	}
	for _, blocked := range []string{"Set-Cookie", "Authorization", "X-Internal-Secret"} {
		if isAllowedResponseHeader(blocked) {
			t.Errorf("expected response header %q to be stripped", blocked)
		}
	}
}
