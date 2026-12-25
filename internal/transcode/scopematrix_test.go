package transcode

// Scoping reality matrix: the account and target axes decide whether an
// envelope restores, independently of any provider display label.

import (
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"
)

// TestScopeMatrixAccountAxis proves that the account axis binds the upstream
// target and the credential source: a repointed credential or upstream
// invalidates old envelopes, while two mounts sharing the key, upstream, and
// target restore each other (failover continuity).
func TestScopeMatrixAccountAxis(t *testing.T) {
	direction := messagesToResponsesDirection(t)
	codec := testReasoningCodec(t, strings.Repeat("k", 32))
	upstream := &url.URL{Scheme: "https", Host: "api.example.com"}
	reply := direction.upstream.batch(opaqueReplies(direction.upstream.protocol)[0])
	artifact := opaqueReplies(direction.upstream.protocol)[0].Blocks[0].Opaque

	sealed := sealEnvelopeTurn(t, direction, codec, upstream, staticSecretSource("key-one"), reply)
	replayPath, replayBody := replayEnvelopeTurn(t, direction, sealed)

	for name, tc := range map[string]struct {
		upstream *url.URL
		secret   SecretSource
		want     bool
	}{
		// The provider display label never enters the account axis: a
		// failover mount with the same key, upstream, and target restores.
		"same account restores":           {upstream, staticSecretSource("key-one"), true},
		"repointed credential is foreign": {upstream, staticSecretSource("key-two"), false},
		"repointed upstream is foreign":   {&url.URL{Scheme: "https", Host: "other.example.com"}, staticSecretSource("key-one"), false},
	} {
		t.Run(name, func(t *testing.T) {
			received := exchangeEnvelope(t, direction, codec, tc.upstream, tc.secret, replayPath, replayBody, reply)
			restored := strings.Contains(string(received), artifact)
			if restored != tc.want {
				t.Fatalf("artifact restored = %v, want %v; upstream received %.600s", restored, tc.want, received)
			}
		})
	}
}

// TestScopeMatrixBasePathAxis proves two base paths on one host (Vertex-style
// projects) do not share envelope continuity even with the same key.
func TestScopeMatrixBasePathAxis(t *testing.T) {
	direction := messagesToResponsesDirection(t)
	codec := testReasoningCodec(t, strings.Repeat("k", 32))
	reply := direction.upstream.batch(opaqueReplies(direction.upstream.protocol)[0])
	artifact := opaqueReplies(direction.upstream.protocol)[0].Blocks[0].Opaque
	projectA := &url.URL{Scheme: "https", Host: "api.example.com", Path: "/projects/proj-A"}
	projectB := &url.URL{Scheme: "https", Host: "api.example.com", Path: "/projects/proj-B"}

	sealed := sealEnvelopeTurn(t, direction, codec, projectA, staticSecretSource("key-one"), reply)
	replayPath, replayBody := replayEnvelopeTurn(t, direction, sealed)

	received := exchangeEnvelope(t, direction, codec, projectA, staticSecretSource("key-one"), replayPath, replayBody, reply)
	if !strings.Contains(string(received), artifact) {
		t.Fatalf("the same project did not restore its envelope: %.600s", received)
	}
	received = exchangeEnvelope(t, direction, codec, projectB, staticSecretSource("key-one"), replayPath, replayBody, reply)
	if strings.Contains(string(received), artifact) {
		t.Fatalf("a sibling project restored the envelope: %.600s", received)
	}
}

// TestContinuityScopeIsolatesTenants proves the previous_response_id store is
// keyed by principal and account: tenant B can never resolve tenant A's id,
// while a rotated credential for the same principal keeps the chain.
func TestContinuityScopeIsolatesTenants(t *testing.T) {
	store := NewContinuityStore(ContinuityConfig{Capacity: 8})
	alice := store.ScopeDigest("jwt:iss\x00alice", "account-a", nil)
	aliceRotated := store.ScopeDigest("jwt:iss\x00alice", "account-a", nil)
	bob := store.ScopeDigest("jwt:iss\x00bob", "account-a", nil)
	otherAccount := store.ScopeDigest("jwt:iss\x00alice", "account-b", nil)
	if alice != aliceRotated {
		t.Fatal("the same principal and account produced different digests")
	}
	if alice == bob || alice == otherAccount {
		t.Fatal("different principals or accounts collided")
	}
	// The digest is the store key prefix: tenant B can never resolve A's id.
	handler := &TranscodeHandler{cfg: HandlerConfig{Continuity: store, ContinuityKey: "route"}, accountDomain: "account-a"}
	aliceKey := handler.continuityMappingKey("jwt:iss\x00alice", handler.accountDomain, nil)
	bobKey := handler.continuityMappingKey("jwt:iss\x00bob", handler.accountDomain, nil)
	turns := []CanonicalTurn{{Role: CanonicalUser, Parts: []CanonicalPart{CanonicalText{Text: "secret"}}}}
	store.Record(context.Background(), nil, aliceKey, "resp_1", turns, 0, false)
	if _, _, ok, _ := store.Resolve(context.Background(), nil, bobKey, "resp_1"); ok {
		t.Fatal("tenant B resolved tenant A's response id")
	}
	if resolved, _, ok, _ := store.Resolve(context.Background(), nil, aliceKey, "resp_1"); !ok || len(resolved) != 1 {
		t.Fatal("the same principal could not resolve its own response id")
	}
}

// messagesToResponsesDirection returns a Messages client against a Responses
// upstream, the direction that carries Anthropic thinking controls.
func messagesToResponsesDirection(t *testing.T) modelDirection {
	t.Helper()
	for _, candidate := range envelopeDirections() {
		if candidate.client.protocol == ClientMessages && candidate.upstream.protocol == UpstreamResponses {
			return candidate
		}
	}
	t.Fatal("no Messages<-Responses direction")
	return modelDirection{}
}

// newEnvelopeHandler builds one handler with the given upstream and secret.
func newEnvelopeHandler(t *testing.T, direction modelDirection, codec *ReasoningCodec, upstream *url.URL, secret SecretSource, reply string, received *[]byte) *TranscodeHandler {
	t.Helper()
	mapping := direction.mapping()
	mapping.ReasoningCodec = codec
	mapping.Auth = AuthPolicy{Mode: AuthBearer, Secret: secret}
	mapping.LossPolicy = allLossesPolicy()
	return NewTranscodeHandler(
		HandlerConfig{Mapping: mapping, Upstream: upstream},
		func(r *http.Request) (*http.Response, error) {
			*received, _ = io.ReadAll(r.Body)
			return &http.Response{
				StatusCode: http.StatusOK,
				Header:     http.Header{"Content-Type": {"application/json"}},
				Body:       io.NopCloser(strings.NewReader(reply)),
			}, nil
		},
		nil,
	)
}

// sealEnvelopeTurn runs one sealing turn and returns its response.
func sealEnvelopeTurn(t *testing.T, direction modelDirection, codec *ReasoningCodec, upstream *url.URL, secret SecretSource, reply string) *httptest.ResponseRecorder {
	t.Helper()
	var received []byte
	handler := newEnvelopeHandler(t, direction, codec, upstream, secret, reply, &received)
	path, body := direction.client.request(false)
	rec := httptest.NewRecorder()
	handler.ServeHTTP(rec, httptest.NewRequest(http.MethodPost, path, strings.NewReader(body)))
	if rec.Code != http.StatusOK {
		t.Fatalf("seal turn: %d %s", rec.Code, rec.Body)
	}
	if envelopeValue.FindString(rec.Body.String()) == "" {
		t.Fatalf("seal turn returned no envelope: %s", rec.Body)
	}
	return rec
}

// replayEnvelopeTurn builds the client's replay of a sealed response.
func replayEnvelopeTurn(t *testing.T, direction modelDirection, sealed *httptest.ResponseRecorder) (string, string) {
	t.Helper()
	history := direction.history(t, sealed, false)
	return direction.continuation(history, opaqueReplies(direction.upstream.protocol)[0])
}

// exchangeEnvelope runs one replay through a handler and returns the upstream
// request bytes.
func exchangeEnvelope(t *testing.T, direction modelDirection, codec *ReasoningCodec, upstream *url.URL, secret SecretSource, path, body, reply string) []byte {
	t.Helper()
	var received []byte
	handler := newEnvelopeHandler(t, direction, codec, upstream, secret, reply, &received)
	rec := httptest.NewRecorder()
	handler.ServeHTTP(rec, httptest.NewRequest(http.MethodPost, path, strings.NewReader(body)))
	if rec.Code != http.StatusOK {
		t.Fatalf("replay: %d %s", rec.Code, rec.Body)
	}
	return received
}
