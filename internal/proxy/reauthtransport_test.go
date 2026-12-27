package proxy

import (
	"context"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"testing"

	"github.com/joeycumines/ai-concurrency-shaper/internal/auth"
)

// TestSubscriptionSnapshotFailureUsesPinnedCredential proves a local
// credential-source failure (the credential file is gone) never fails the
// exchange: the request goes out with the pinned credential instead of an
// error the retry layer would retry and count against the breaker.
func TestSubscriptionSnapshotFailureUsesPinnedCredential(t *testing.T) {
	source, err := auth.NewChatGPTSource(auth.ChatGPTConfig{
		Profile:        auth.ChatGPTCodex,
		CredentialFile: filepath.Join(t.TempDir(), "auth.json"), // never created
	})
	if err != nil {
		t.Fatal(err)
	}
	pinned := auth.ChatGPTCredential{AccessToken: "pinned-token", AccountID: "acct", UserID: "user", Revision: "rev"}
	if _, err := source.Snapshot(context.Background()); err == nil {
		t.Fatal("expected the missing credential file to fail the snapshot")
	}

	req := httptest.NewRequest(http.MethodPost, "https://chatgpt.example/backend-api/codex/responses", nil)
	ctx := auth.WithSubscriptionCredential(req.Context(), source, pinned)
	req = req.WithContext(ctx)
	auth.AttachReauthentication(req, source, pinned.AccessToken, "Authorization", "Bearer ")

	sent := ""
	transport := &reauthTransport{inner: roundTripFunc(func(req *http.Request) (*http.Response, error) {
		sent = req.Header.Get("Authorization")
		return &http.Response{StatusCode: http.StatusOK, Header: http.Header{}, Body: http.NoBody}, nil
	})}
	resp, err := transport.RoundTrip(req)
	if err != nil {
		t.Fatalf("a local snapshot failure escaped as an error: %v", err)
	}
	if resp == nil || resp.StatusCode != http.StatusOK {
		t.Fatalf("response = %+v", resp)
	}
	if sent != "Bearer pinned-token" {
		t.Fatalf("Authorization = %q, want the pinned credential", sent)
	}
}
