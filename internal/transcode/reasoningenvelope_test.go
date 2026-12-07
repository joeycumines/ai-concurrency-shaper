package transcode

import (
	"bytes"
	"encoding/base64"
	"errors"
	"strings"
	"testing"
)

func TestReasoningEnvelopeKeepsCredentialScopePrivate(t *testing.T) {
	scope := ReasoningScope{
		Provider: "private-provider",
		Model:    "private-model",
		Account:  `exec:["credential-helper","upstream-only-secret"]`,
	}
	artifact := []byte(`{"type":"thinking","thinking":"kept","signature":"opaque"}`)
	codec := testReasoningCodec(t, "key")
	token, err := codec.seal(scope, reasoningAnthropicBlock, artifact)
	if err != nil {
		t.Fatal(err)
	}
	raw, err := base64.StdEncoding.DecodeString(token)
	if err != nil {
		t.Fatal(err)
	}
	for _, private := range []string{scope.Provider, scope.Model, "credential-helper", "upstream-only-secret"} {
		if bytes.Contains(raw, []byte(private)) {
			t.Errorf("reasoning envelope discloses private scope value %q", private)
		}
	}
	kind, data, err := codec.open(scope, token)
	if err != nil || kind != reasoningAnthropicBlock || !bytes.Equal(data, artifact) {
		t.Fatalf("opened artifact = %q, %q, %v", kind, data, err)
	}
	for _, foreign := range []ReasoningScope{
		{Provider: "other-provider", Model: scope.Model, Account: scope.Account},
		{Provider: scope.Provider, Model: "other-model", Account: scope.Account},
		{Provider: scope.Provider, Model: scope.Model, Account: "other-account"},
	} {
		if _, _, err := codec.open(foreign, token); !errors.Is(err, errForeignReasoning) {
			t.Errorf("foreign scope accepted: %v", err)
		}
	}
}

func TestReasoningEnvelopeScopeSurvivesKeyRotation(t *testing.T) {
	scope := ReasoningScope{Provider: "provider", Model: "model", Account: "account"}
	oldCodec := testReasoningCodec(t, "old key")
	rotated := testReasoningCodec(t, "new key", "old key")
	newCodec := testReasoningCodec(t, "new key")
	oldToken, err := oldCodec.seal(scope, reasoningGeminiPart, []byte("artifact"))
	if err != nil {
		t.Fatal(err)
	}
	newToken, err := rotated.seal(scope, reasoningGeminiPart, []byte("artifact"))
	if err != nil {
		t.Fatal(err)
	}
	for name, tc := range map[string]struct {
		codec *ReasoningCodec
		token string
		want  error
	}{
		"retained key opens old token": {rotated, oldToken, nil},
		"first key seals new token":    {newCodec, newToken, nil},
		"retired key cannot open":      {newCodec, oldToken, errInvalidReasoning},
		"old key cannot open new":      {oldCodec, newToken, errInvalidReasoning},
	} {
		t.Run(name, func(t *testing.T) {
			kind, data, err := tc.codec.open(scope, tc.token)
			if !errors.Is(err, tc.want) {
				t.Fatalf("open error = %v, want %v", err, tc.want)
			}
			if err == nil && (kind != reasoningGeminiPart || string(data) != "artifact") {
				t.Fatalf("artifact changed: %q, %q", kind, data)
			}
		})
	}
}

func TestReasoningEnvelopeOpensPreviouslyIssuedPlaintextScopes(t *testing.T) {
	// A token issued by the original scope-bearing format under "old key".
	// Keeping the bytes fixed makes this a compatibility test independent of
	// whatever format the current seal implementation emits.
	const token = "YWNzLXJlYXNvbmluZy0xwbY+B7Ex5Q2Eh/9p5HzIr/4gBvBZyxmPG0KIc6gR78l7InMiOnsicCI6InByb3ZpZGVyIiwibSI6Im1vZGVsIiwiYSI6ImV4ZWM6W1wiaGVscGVyXCIsXCJjcmVkZW50aWFsXCJdIn0sImsiOiJhbnRocm9waWNfYmxvY2sifQp7InR5cGUiOiJ0aGlua2luZyIsInRoaW5raW5nIjoia2VwdCIsInNpZ25hdHVyZSI6Im9wYXF1ZSJ9"
	scope := ReasoningScope{Provider: "provider", Model: "model", Account: `exec:["helper","credential"]`}
	codec := testReasoningCodec(t, "new key", "old key")
	kind, data, err := codec.open(scope, token)
	if err != nil || kind != reasoningAnthropicBlock || string(data) != `{"type":"thinking","thinking":"kept","signature":"opaque"}` {
		t.Fatalf("previously issued token rejected or altered: %q, %q, %v", kind, data, err)
	}
	scope.Account = "another account"
	if _, _, err := codec.open(scope, token); !errors.Is(err, errForeignReasoning) {
		t.Fatalf("previously issued token accepted by another account: %v", err)
	}
	if _, _, err := testReasoningCodec(t, "new key").open(scope, token); !errors.Is(err, errInvalidReasoning) {
		t.Fatalf("previously issued token accepted without its key: %v", err)
	}
}

func TestReasoningEnvelopeOpensFrozenPrivateScopeToken(t *testing.T) {
	// The immediately preceding build issued this exact private-scope v1
	// token under key strings.Repeat("p", 32). Keeping the bytes fixed proves
	// the v1 scope-MAC bytes and framing did not change when v2 was added.
	const token = "YWNzLXJlYXNvbmluZy0xHfJRKZ2wSC0R17UOpBNkbP18Et9Ubtsc0RSlKw7h97h7ImgiOiJZS2dKa1FvZjJ3RVVzQkF4aU93UU5qdG9ES25CdFk2WS81NWV3Ym5vU1BFPSIsImsiOiJhbnRocm9waWNfYmxvY2sifQp7InR5cGUiOiJ0aGlua2luZyIsInRoaW5raW5nIjoia2VwdCIsInNpZ25hdHVyZSI6Im9wYXF1ZSJ9"
	scope := ReasoningScope{Provider: "provider", Model: "model", Account: "account"}
	codec := testReasoningCodec(t, strings.Repeat("p", 32))
	kind, data, err := codec.open(scope, token)
	if err != nil || kind != reasoningAnthropicBlock || string(data) != `{"type":"thinking","thinking":"kept","signature":"opaque"}` {
		t.Fatalf("frozen private-scope token = %q, %q, %v", kind, data, err)
	}
	foreign := scope
	foreign.Account = "other"
	if _, _, err := codec.open(foreign, token); !errors.Is(err, errForeignReasoning) {
		t.Fatalf("frozen private-scope token accepted by another scope: %v", err)
	}
	if _, _, err := testReasoningCodec(t, strings.Repeat("q", 32)).open(scope, token); !errors.Is(err, errInvalidReasoning) {
		t.Fatalf("frozen private-scope token accepted under another key: %v", err)
	}
}
