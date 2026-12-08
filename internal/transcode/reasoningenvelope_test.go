package transcode

import (
	"bytes"
	"crypto/cipher"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"errors"
	"slices"
	"strconv"
	"strings"
	"testing"

	"github.com/joeycumines/ai-concurrency-shaper/internal/metrics"
)

func testEnvelopeToken(t *testing.T, codec *ReasoningCodec, scope ReasoningScope, kind reasoningKind, data []byte) (string, []byte) {
	t.Helper()
	token, err := codec.seal(scope, kind, data)
	if err != nil {
		t.Fatal(err)
	}
	raw, err := base64.StdEncoding.DecodeString(token)
	if err != nil {
		t.Fatal(err)
	}
	return token, raw
}

func mutateEnvelope(t *testing.T, token string, mutate func([]byte)) string {
	t.Helper()
	raw, err := base64.StdEncoding.DecodeString(token)
	if err != nil {
		t.Fatal(err)
	}
	mutate(raw)
	return base64.StdEncoding.EncodeToString(raw)
}

func sealRawPlaintextForTest(t *testing.T, codec *ReasoningCodec, plain []byte) string {
	t.Helper()
	key := &codec.keys[0]
	raw := make([]byte, reasoningEnvelopeCiphertextOffset+len(plain))
	copy(raw[0:], reasoningEnvelopeMagic)
	if codec.ephemeral {
		raw[reasoningEnvelopeFlagsOffset] = reasoningEnvelopeFlagEphemeral
	}
	copy(raw[reasoningEnvelopeKeyIDOffset:], key.kid[:])
	iv := raw[reasoningEnvelopeIVOffset:reasoningEnvelopeMACOffset]
	for i := range iv {
		iv[i] = byte(i + 1)
	}
	ciphertext := raw[reasoningEnvelopeCiphertextOffset:]
	cipher.NewCTR(key.block, iv).XORKeyStream(ciphertext, plain)
	h := hmac.New(sha256.New, key.macKey)
	h.Write(raw[:reasoningEnvelopeMACOffset])
	h.Write(ciphertext)
	copy(raw[reasoningEnvelopeMACOffset:reasoningEnvelopeCiphertextOffset], h.Sum(nil))
	return base64.StdEncoding.EncodeToString(raw)
}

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

func TestReasoningEnvelopeRoundTripIsEncrypted(t *testing.T) {
	scope := ReasoningScope{
		Provider:          "provider",
		Model:             "model",
		Account:           `exec:["helper","private-argument"]`,
		inboundCredential: "client-credential",
	}
	artifact := []byte(`{"type":"thinking","thinking":"private reasoning","signature":"opaque"}`)
	codec := testReasoningCodec(t, strings.Repeat("k", 32))

	for _, wantKind := range []reasoningKind{
		reasoningAnthropicBlock,
		reasoningResponsesItem,
		reasoningGeminiPart,
		reasoningGeminiCall,
		reasoningInteractionStep,
	} {
		token, raw := testEnvelopeToken(t, codec, scope, wantKind, artifact)
		if !strings.HasPrefix(token, reasoningEnvelopePrefix) {
			t.Fatalf("%s: token prefix = %.24q, want %q", wantKind, token, reasoningEnvelopePrefix)
		}
		wantLen := reasoningEnvelopeCiphertextOffset + reasoningEnvelopePlaintextHeaderSize + len(artifact)
		if len(raw) != wantLen {
			t.Fatalf("%s: raw envelope length = %d, want %d", wantKind, len(raw), wantLen)
		}
		if got := raw[reasoningEnvelopeFlagsOffset]; got != 0 {
			t.Fatalf("%s: explicit codec flags = %#x, want 0", wantKind, got)
		}
		for _, private := range []string{string(artifact), scope.Provider, scope.Model, "helper", "private-argument", scope.inboundCredential} {
			if bytes.Contains(raw, []byte(private)) {
				t.Errorf("%s: envelope discloses %q", wantKind, private)
			}
		}
		kind, data, err := codec.open(scope, token)
		if err != nil || kind != wantKind || !bytes.Equal(data, artifact) {
			t.Fatalf("%s: open = %q, %q, %v", wantKind, kind, data, err)
		}
	}

	token, _ := testEnvelopeToken(t, codec, scope, reasoningAnthropicBlock, artifact)
	for name, foreign := range map[string]ReasoningScope{
		"provider": {Provider: "other", Model: scope.Model, Account: scope.Account, inboundCredential: scope.inboundCredential},
		"model":    {Provider: scope.Provider, Model: "other", Account: scope.Account, inboundCredential: scope.inboundCredential},
		"account":  {Provider: scope.Provider, Model: scope.Model, Account: "other", inboundCredential: scope.inboundCredential},
		"inbound":  {Provider: scope.Provider, Model: scope.Model, Account: scope.Account, inboundCredential: "other-client"},
	} {
		if _, _, err := codec.open(foreign, token); !errors.Is(err, errForeignReasoning) || errors.Is(err, errEphemeralReasoning) {
			t.Errorf("%s scope accepted or misclassified: %v", name, err)
		}
	}
	if _, _, err := codec.open(ReasoningScope{Provider: scope.Provider, Model: scope.Model, Account: scope.Account}, token); !errors.Is(err, errForeignReasoning) {
		t.Errorf("empty inbound credential accepted a bound envelope: %v", err)
	}
}

func TestReasoningEnvelopeTamperingAndFramingErrorsAreInvalid(t *testing.T) {
	scope := ReasoningScope{Provider: "p", Model: "m", Account: "a"}
	codec := testReasoningCodec(t, strings.Repeat("k", 32))
	artifact := []byte("artifact")
	token, _ := testEnvelopeToken(t, codec, scope, reasoningResponsesItem, artifact)

	for name, mutate := range map[string]func([]byte){
		"reserved flag":       func(raw []byte) { raw[reasoningEnvelopeFlagsOffset] |= 0x02 },
		"ephemeral flag flip": func(raw []byte) { raw[reasoningEnvelopeFlagsOffset] ^= reasoningEnvelopeFlagEphemeral },
		"kid":                 func(raw []byte) { raw[reasoningEnvelopeKeyIDOffset] ^= 0xff },
		"iv":                  func(raw []byte) { raw[reasoningEnvelopeIVOffset] ^= 0xff },
		"mac":                 func(raw []byte) { raw[reasoningEnvelopeMACOffset] ^= 0xff },
		"ciphertext":          func(raw []byte) { raw[len(raw)-1] ^= 0xff },
		"magic":               func(raw []byte) { raw[0] ^= 0xff },
	} {
		t.Run(name, func(t *testing.T) {
			bad := mutateEnvelope(t, token, mutate)
			if _, _, err := codec.open(scope, bad); !errors.Is(err, errInvalidReasoning) {
				t.Fatalf("tampered envelope error = %v, want invalid", err)
			}
		})
	}

	raw, err := base64.StdEncoding.DecodeString(token)
	if err != nil {
		t.Fatal(err)
	}
	if _, _, err := codec.open(scope, base64.StdEncoding.EncodeToString(raw[:len(raw)-1])); !errors.Is(err, errInvalidReasoning) {
		t.Fatalf("truncated ciphertext error = %v, want invalid", err)
	}
	short := base64.StdEncoding.EncodeToString([]byte(reasoningEnvelopeMagic))
	if _, _, err := codec.open(scope, short); !errors.Is(err, errInvalidReasoning) {
		t.Fatalf("truncated header error = %v, want invalid", err)
	}
	oversize := base64.StdEncoding.EncodeToString(make([]byte, maxSealedReasoningBytes+1))
	if _, _, err := codec.open(scope, oversize); !errors.Is(err, errInvalidReasoning) {
		t.Fatalf("oversize envelope error = %v, want invalid", err)
	}
	for _, malformed := range []string{"", "!!!!", reasoningEnvelopePrefix} {
		if _, _, err := codec.open(scope, malformed); !errors.Is(err, errInvalidReasoning) {
			t.Fatalf("malformed token %q error = %v, want invalid", malformed, err)
		}
	}

	// Unrecognized magic strings (including tokens from the removed pre-encryption
	// format) must fail closed deterministically on both explicit and ephemeral codecs.
	oldMagic := base64.StdEncoding.EncodeToString(append([]byte("acs-reasoning-1"), make([]byte, 128)...))
	if isReasoningEnvelope(oldMagic) {
		t.Fatal("unrecognized magic must not match isReasoningEnvelope")
	}
	if _, _, err := codec.open(scope, oldMagic); !errors.Is(err, errInvalidReasoning) {
		t.Fatalf("explicit codec on unrecognized magic: %v, want invalid", err)
	}
	if _, _, err := mustEphemeralCodec(t).open(scope, oldMagic); !errors.Is(err, errInvalidReasoning) {
		t.Fatalf("ephemeral codec on unrecognized magic: %v, want invalid", err)
	}

	// Invalid kind bytes and empty artifacts are rejected both at seal time and
	// even inside a validly MAC'd plaintext.
	if _, err := codec.seal(scope, reasoningKind("unknown"), artifact); err == nil {
		t.Fatal("seal accepted unknown kind")
	}
	if _, err := codec.seal(scope, reasoningResponsesItem, nil); err == nil {
		t.Fatal("seal accepted empty artifact")
	}
	if _, err := codec.seal(scope, reasoningResponsesItem, make([]byte, maxReasoningArtifactBytes+1)); err == nil {
		t.Fatal("seal accepted oversize artifact")
	}
	scopeMAC := reasoningScopeMAC(codec.keys[0].scopeKey, scope)
	for _, badKind := range []byte{0, 6, 0xff} {
		plain := make([]byte, reasoningEnvelopePlaintextHeaderSize+len(artifact))
		copy(plain[:sha256.Size], scopeMAC)
		plain[sha256.Size] = badKind
		copy(plain[reasoningEnvelopePlaintextHeaderSize:], artifact)
		tok := sealRawPlaintextForTest(t, codec, plain)
		if _, _, err := codec.open(scope, tok); !errors.Is(err, errInvalidReasoning) {
			t.Fatalf("bad kind byte %d error = %v, want invalid", badKind, err)
		}
	}
	emptyArtifactPlain := make([]byte, reasoningEnvelopePlaintextHeaderSize)
	copy(emptyArtifactPlain[:sha256.Size], scopeMAC)
	emptyArtifactPlain[sha256.Size] = reasoningKindWireResponsesItem
	if _, _, err := codec.open(scope, sealRawPlaintextForTest(t, codec, emptyArtifactPlain)); !errors.Is(err, errInvalidReasoning) {
		t.Fatalf("empty artifact plaintext error = %v, want invalid", err)
	}

	// Exact maximum artifact size round-trips cleanly.
	maxArtifact := bytes.Repeat([]byte("a"), maxReasoningArtifactBytes)
	maxToken, _ := testEnvelopeToken(t, codec, scope, reasoningResponsesItem, maxArtifact)
	if kind, got, err := codec.open(scope, maxToken); err != nil || kind != reasoningResponsesItem || !bytes.Equal(got, maxArtifact) {
		t.Fatalf("max-size artifact round-trip failed: kind=%q len=%d err=%v", kind, len(got), err)
	}
}

func TestReasoningEnvelopeEphemeralDegrades(t *testing.T) {
	scope := ReasoningScope{Provider: "p", Model: "m", Account: "a"}
	ephemeral, err := NewEphemeralReasoningCodec()
	if err != nil {
		t.Fatal(err)
	}
	if !ephemeral.Ephemeral() || ephemeral.KeyCount() != 1 {
		t.Fatalf("ephemeral codec = %+v", ephemeral)
	}
	token, raw := testEnvelopeToken(t, ephemeral, scope, reasoningGeminiPart, []byte("artifact"))
	if raw[reasoningEnvelopeFlagsOffset]&reasoningEnvelopeFlagEphemeral == 0 {
		t.Fatal("ephemeral codec did not set the ephemeral flag")
	}
	if kind, data, err := ephemeral.open(scope, token); err != nil || kind != reasoningGeminiPart || string(data) != "artifact" {
		t.Fatalf("same process open = %q, %q, %v", kind, data, err)
	}

	// A restart (or a second replica) cannot open it: the loss path, not a 400.
	otherEphemeral, err := NewEphemeralReasoningCodec()
	if err != nil {
		t.Fatal(err)
	}
	if _, _, err := otherEphemeral.open(scope, token); !errors.Is(err, errEphemeralReasoning) || !errors.Is(err, errForeignReasoning) {
		t.Fatalf("second ephemeral codec error = %v", err)
	}
	// An explicit codec accepts a stale ephemeral envelope as a loss, which is
	// the zero-outage upgrade path.
	explicit := testReasoningCodec(t, strings.Repeat("k", 32))
	if _, _, err := explicit.open(scope, token); !errors.Is(err, errEphemeralReasoning) || !errors.Is(err, errForeignReasoning) {
		t.Fatalf("explicit codec on ephemeral envelope error = %v", err)
	}
}

// TestReasoningEnvelopeKnownKeyFailuresNeverBecomeLosses proves that when the
// key identifier names a key the codec holds, a failing MAC is always refused —
// even with an ephemeral codec or the incoming ephemeral flag set — and never
// falls through to an approved loss or returns any artifact.
func TestReasoningEnvelopeKnownKeyFailuresNeverBecomeLosses(t *testing.T) {
	scope := ReasoningScope{Provider: "p", Model: "m", Account: "a"}
	sibling := testReasoningCodec(t, strings.Repeat("s", 32))
	for name, codec := range map[string]*ReasoningCodec{
		"explicit":  testReasoningCodec(t, strings.Repeat("k", 32)).WithSiblingCodecs(sibling),
		"ephemeral": mustEphemeralCodec(t).WithSiblingCodecs(sibling),
	} {
		t.Run(name, func(t *testing.T) {
			token, _ := testEnvelopeToken(t, codec, scope, reasoningAnthropicBlock, []byte("private artifact"))
			for name, mutate := range map[string]func([]byte){
				"mac": func(raw []byte) { raw[reasoningEnvelopeMACOffset] ^= 1 },
				"ephemeral flag": func(raw []byte) {
					raw[reasoningEnvelopeFlagsOffset] ^= reasoningEnvelopeFlagEphemeral
				},
			} {
				t.Run(name, func(t *testing.T) {
					bad := mutateEnvelope(t, token, mutate)
					kind, data, err := codec.open(scope, bad)
					if !errors.Is(err, errInvalidReasoning) || kind != "" || data != nil {
						t.Fatalf("known-key authentication failure returned %q, %q, %v", kind, data, err)
					}
				})
			}
		})
	}
}

// TestReasoningEnvelopeUnknownKeyHintsDoNotAuthenticate proves that an unknown
// key identifier never causes decryption or restoration: the public hints
// (sibling key id, ephemeral flag, ephemeral codec) only select a loss
// category, and every such case returns no artifact.
func TestReasoningEnvelopeUnknownKeyHintsDoNotAuthenticate(t *testing.T) {
	scope := ReasoningScope{Provider: "p", Model: "m", Account: "a"}
	explicit := testReasoningCodec(t, strings.Repeat("k", 32))
	ephemeral := mustEphemeralCodec(t)
	sibling := testReasoningCodec(t, strings.Repeat("s", 32))
	unknown := testReasoningCodec(t, strings.Repeat("u", 32))
	explicitToken, _ := testEnvelopeToken(t, explicit, scope, reasoningAnthropicBlock, []byte("private artifact"))
	ephemeralToken, _ := testEnvelopeToken(t, ephemeral, scope, reasoningAnthropicBlock, []byte("private artifact"))
	siblingToken, _ := testEnvelopeToken(t, sibling, scope, reasoningAnthropicBlock, []byte("private artifact"))
	unknownToken, _ := testEnvelopeToken(t, unknown, scope, reasoningAnthropicBlock, []byte("private artifact"))

	// Unknown key identifiers cannot establish authenticity or provenance.
	// Public hints may permit discarding the value, but never return its data.
	for _, tc := range []struct {
		name  string
		codec *ReasoningCodec
		token string
		want  error
	}{
		{"unknown explicit key", explicit, unknownToken, errInvalidReasoning},
		{"unknown explicit key at ephemeral receiver", ephemeral, unknownToken, errEphemeralReasoning},
		{"ephemeral key identifier altered", ephemeral, mutateEnvelope(t, ephemeralToken, func(raw []byte) {
			raw[reasoningEnvelopeKeyIDOffset] ^= 1
		}), errEphemeralReasoning},
		{"unverified ephemeral flag", explicit, mutateEnvelope(t, explicitToken, func(raw []byte) {
			raw[reasoningEnvelopeFlagsOffset] |= reasoningEnvelopeFlagEphemeral
			copy(raw[reasoningEnvelopeKeyIDOffset:], unknown.keys[0].kid[:])
		}), errEphemeralReasoning},
		{"unverified sibling identifier", explicit.WithSiblingCodecs(sibling), mutateEnvelope(t, explicitToken, func(raw []byte) {
			copy(raw[reasoningEnvelopeKeyIDOffset:], sibling.keys[0].kid[:])
		}), errForeignReasoning},
		{"sibling hint before ephemeral fallback", ephemeral.WithSiblingCodecs(sibling), mutateEnvelope(t, siblingToken, func(raw []byte) {
			raw[reasoningEnvelopeMACOffset] ^= 1
		}), errForeignReasoning},
	} {
		t.Run(tc.name, func(t *testing.T) {
			kind, data, err := tc.codec.open(scope, tc.token)
			if !errors.Is(err, tc.want) || kind != "" || data != nil {
				t.Fatalf("unknown key returned %q, %q, %v; want no artifact and %v", kind, data, err, tc.want)
			}
			if tc.want == errForeignReasoning && errors.Is(err, errEphemeralReasoning) {
				t.Fatalf("sibling hint was misclassified as an ephemeral mismatch: %v", err)
			}
		})
	}
}

func TestReasoningEnvelopeSiblingKeyDegrades(t *testing.T) {
	scope := ReasoningScope{Provider: "p", Model: "m", Account: "a"}
	keyA, keyB := []byte(strings.Repeat("a", 32)), []byte(strings.Repeat("b", 32))
	codecA := testReasoningCodec(t, string(keyA))
	codecB, err := NewReasoningCodecWithSiblingKeys([][]byte{keyA}, keyB)
	if err != nil {
		t.Fatal(err)
	}
	token, _ := testEnvelopeToken(t, codecA, scope, reasoningInteractionStep, []byte("artifact"))
	if _, _, err := codecB.open(scope, token); !errors.Is(err, errForeignReasoning) || errors.Is(err, errEphemeralReasoning) {
		t.Fatalf("sibling envelope error = %v, want foreign", err)
	}
	// An unrelated explicit key is a cluster misconfiguration: hard invalid.
	codecC := testReasoningCodec(t, strings.Repeat("c", 32))
	if _, _, err := codecC.open(scope, token); !errors.Is(err, errInvalidReasoning) {
		t.Fatalf("stranger envelope error = %v, want invalid", err)
	}
}

func TestReasoningEnvelopeRotationAndInboundBinding(t *testing.T) {
	scopeA := ReasoningScope{Provider: "p", Model: "m", Account: "a", inboundCredential: "client-a"}
	scopeB := ReasoningScope{Provider: "p", Model: "m", Account: "a", inboundCredential: "client-b"}
	oldKey, newKey := strings.Repeat("o", 32), strings.Repeat("n", 32)
	oldCodec := testReasoningCodec(t, oldKey)
	rotated := testReasoningCodec(t, newKey, oldKey)
	oldToken, _ := testEnvelopeToken(t, oldCodec, scopeA, reasoningAnthropicBlock, []byte("artifact"))

	if _, _, err := rotated.open(scopeA, oldToken); err != nil {
		t.Fatalf("rotated keys could not open an old envelope: %v", err)
	}
	if _, _, err := rotated.open(scopeB, oldToken); !errors.Is(err, errForeignReasoning) {
		t.Fatalf("client B opened client A's envelope: %v", err)
	}
	if _, _, err := testReasoningCodec(t, newKey).open(scopeA, oldToken); !errors.Is(err, errInvalidReasoning) {
		t.Fatalf("retired key still opened: %v", err)
	}
}

func TestReasoningEnvelopeMissReasons(t *testing.T) {
	scope := ReasoningScope{Provider: "p", Model: "m", Account: "a"}
	ephemeralA := mustEphemeralCodec(t)
	token, _ := testEnvelopeToken(t, ephemeralA, scope, reasoningAnthropicBlock, []byte("artifact"))

	policy := LossPolicy{Allowed: map[Feature]struct{}{FeatureAuthenticatedThinking: {}}}
	request := func(token string) *CanonicalRequest {
		return &CanonicalRequest{Turns: []CanonicalTurn{{
			Role:  CanonicalUser,
			Parts: []CanonicalPart{CanonicalReasoning{Token: token}},
		}}}
	}
	resolve := func(codec *ReasoningCodec, token string, scope ReasoningScope) (string, error) {
		met := metrics.NewCollector()
		context := &ExchangeContext{
			IDs:               NewExchangeIDs(),
			LossPolicy:        policy,
			ReasoningCodec:    codec,
			ReasoningProvider: scope.Provider,
			ReasoningAccount:  scope.Account,
			UpstreamModel:     scope.Model,
			inboundCredential: Credential{Value: scope.inboundCredential},
			envelopeMiss:      met.IncReasoningEnvelopeMiss,
		}
		var report ConversionReport
		err := resolveReasoning(request(token), context, &report)
		snap := met.Snapshot().EnvelopeMisses
		var reasons []string
		for reason := range snap {
			reasons = append(reasons, reason)
		}
		slices.Sort(reasons)
		return strings.Join(reasons, ","), err
	}

	if got, err := resolve(nil, token, scope); err != nil || got != ReasoningEnvelopeMissKeyless {
		t.Errorf("keyless: %q, %v", got, err)
	}
	if got, err := resolve(mustEphemeralCodec(t), token, scope); err != nil || got != ReasoningEnvelopeMissEphemeralKeyMismatch {
		t.Errorf("ephemeral restart: %q, %v", got, err)
	}
	explicit := testReasoningCodec(t, strings.Repeat("k", 32))
	explicitToken, _ := testEnvelopeToken(t, explicit, scope, reasoningAnthropicBlock, []byte("artifact"))
	if got, err := resolve(explicit, explicitToken, ReasoningScope{Provider: "p", Model: "m", Account: "a", inboundCredential: "other"}); err != nil || got != ReasoningEnvelopeMissForeignScope {
		t.Errorf("inbound foreign scope: %q, %v", got, err)
	}
	if got, err := resolve(testReasoningCodec(t, strings.Repeat("x", 32)), explicitToken, scope); !errors.Is(err, errInvalidReasoning) || got != "" {
		t.Errorf("unknown explicit key must not be a miss: %q, %v", got, err)
	}

	// A strict policy refuses the turn, but the miss is still observable:
	// the counter reports misses, not only accepted losses.
	strictMet := metrics.NewCollector()
	strictContext := &ExchangeContext{
		IDs:               NewExchangeIDs(),
		LossPolicy:        LossPolicy{Allowed: map[Feature]struct{}{}},
		ReasoningCodec:    mustEphemeralCodec(t),
		ReasoningProvider: scope.Provider,
		ReasoningAccount:  scope.Account,
		UpstreamModel:     scope.Model,
		envelopeMiss:      strictMet.IncReasoningEnvelopeMiss,
	}
	var strictReport ConversionReport
	if err := resolveReasoning(request(token), strictContext, &strictReport); err == nil {
		t.Fatal("strict policy accepted an ephemeral miss")
	}
	if got := strictMet.Snapshot().EnvelopeMisses[ReasoningEnvelopeMissEphemeralKeyMismatch]; got != 1 {
		t.Fatalf("strict miss counter = %d, want 1", got)
	}

	// The miss cause must be attached to the loss record itself, so the
	// normal per-request log (which renders Cause) and the flow record carry
	// the same classification as the metric.
	causeContext := &ExchangeContext{
		IDs:               NewExchangeIDs(),
		LossPolicy:        policy,
		ReasoningCodec:    mustEphemeralCodec(t),
		ReasoningProvider: scope.Provider,
		ReasoningAccount:  scope.Account,
		UpstreamModel:     scope.Model,
	}
	var causeReport ConversionReport
	if err := resolveReasoning(request(token), causeContext, &causeReport); err != nil {
		t.Fatal(err)
	}
	if len(causeReport.Losses) != 1 || causeReport.Losses[0].Cause != ReasoningEnvelopeMissEphemeralKeyMismatch {
		t.Fatalf("loss record cause = %+v", causeReport.Losses)
	}
}

// TestDroppedEnvelopeLeavesNoDanglingResponsesItemIDs is the regression guard
// for the cross-provider dangling-id failure class: when a stale envelope's
// reasoning is dropped, the rendered request must not keep the reasoning item
// or any paired upstream item id that would make the upstream demand it back.
func TestDroppedEnvelopeLeavesNoDanglingResponsesItemIDs(t *testing.T) {
	sealer := mustEphemeralCodec(t)
	token, _ := testEnvelopeToken(t, sealer, ReasoningScope{Provider: "p", Model: "m", Account: "a"}, reasoningResponsesItem, []byte(`{"type":"reasoning","encrypted_content":"opaque"}`))

	body := []byte(`{"model":"m","input":[` +
		`{"type":"reasoning","id":"rs_stale","encrypted_content":` + strconv.Quote(token) + `,"summary":[]},` +
		`{"type":"message","id":"msg_stale","role":"assistant","content":[{"type":"output_text","text":"previous"}]},` +
		`{"type":"function_call","id":"fc_stale","call_id":"call_1","name":"f","arguments":"{}"},` +
		`{"type":"function_call_output","id":"fco_stale","call_id":"call_1","output":"ok"},` +
		`{"type":"message","role":"user","content":[{"type":"input_text","text":"next"}]}` +
		`]}`)
	result, _, err := DecodeResponsesRequest(body, allLossesPolicy())
	if err != nil {
		t.Fatal(err)
	}
	context := testExchangeContext()
	context.LossPolicy = allLossesPolicy()
	context.ReasoningCodec = mustEphemeralCodec(t) // a different process
	context.ReasoningProvider = "p"
	context.ReasoningAccount = "a"
	if err := resolveReasoning(&result.Request, context, &result.Report); err != nil {
		t.Fatal(err)
	}
	rendered, _, err := RenderResponsesRequest(result.Request, context)
	if err != nil {
		t.Fatal(err)
	}
	if !reportHasFeature(result.Report, FeatureAuthenticatedThinking) {
		t.Fatalf("reasoning drop was not recorded: %+v", result.Report.Losses)
	}
	out := string(rendered)
	for _, forbidden := range []string{"rs_stale", "msg_stale", "fc_stale", "fco_stale", reasoningEnvelopePrefix} {
		if strings.Contains(out, forbidden) {
			t.Errorf("rendered request carries %q: %s", forbidden, out)
		}
	}
	var document struct {
		Input []map[string]json.RawMessage `json:"input"`
	}
	if err := json.Unmarshal(rendered, &document); err != nil {
		t.Fatal(err)
	}
	for _, item := range document.Input {
		for _, forbidden := range []string{"id", "encrypted_content", "item_reference"} {
			if _, ok := item[forbidden]; ok {
				t.Errorf("rendered input item carries %q: %s", forbidden, out)
			}
		}
	}
	for _, want := range []string{`"call_id":"call_1"`, `"previous"`, `"next"`} {
		if !strings.Contains(out, want) {
			t.Errorf("rendered request lost %q: %s", want, out)
		}
	}
}

func TestReasoningEnvelopePrefixIsExactBase64(t *testing.T) {
	// The prefix must remain whole base64 groups of letters and digits: the
	// Google SDKs decode a signature as bytes and re-encode it in either
	// alphabet, so '+' '/' '=' or a partial group would not survive.
	const wantPrefix = "YWNzLXJlYXNvbmluZy0y"
	if reasoningEnvelopePrefix != wantPrefix {
		t.Errorf("prefix = %q, want %q", reasoningEnvelopePrefix, wantPrefix)
	}
	if len(reasoningEnvelopePrefix) != 20 {
		t.Errorf("prefix length = %d, want 20", len(reasoningEnvelopePrefix))
	}
	for _, r := range reasoningEnvelopePrefix {
		if !(r >= 'A' && r <= 'Z') && !(r >= 'a' && r <= 'z') && !(r >= '0' && r <= '9') {
			t.Errorf("prefix contains non-alphanumeric %q", r)
		}
	}
	if decoded, err := base64.StdEncoding.DecodeString(reasoningEnvelopePrefix); err != nil || string(decoded) != reasoningEnvelopeMagic {
		t.Errorf("prefix does not decode to its magic: %q, %v", decoded, err)
	}
}

func TestReasoningEnvelopeMixedEphemeralAndExplicitSiblingClassification(t *testing.T) {
	scope := ReasoningScope{Provider: "p", Model: "m", Account: "a"}
	explicitKey := []byte(strings.Repeat("e", 32))

	ephemeral, err := NewEphemeralReasoningCodec(explicitKey)
	if err != nil {
		t.Fatal(err)
	}
	explicit := testReasoningCodec(t, string(explicitKey)).WithSiblingCodecs(ephemeral)

	explicitToken, _ := testEnvelopeToken(t, explicit, scope, reasoningAnthropicBlock, []byte("artifact"))
	ephemeralToken, _ := testEnvelopeToken(t, ephemeral, scope, reasoningAnthropicBlock, []byte("artifact"))

	// Explicit -> Ephemeral within the same process is foreign_scope, never ephemeral_key_mismatch.
	if _, _, err := ephemeral.open(scope, explicitToken); !errors.Is(err, errForeignReasoning) || errors.Is(err, errEphemeralReasoning) {
		t.Fatalf("explicit -> sibling ephemeral: err = %v, want foreign_scope (not ephemeral_key_mismatch)", err)
	}
	// Ephemeral -> Explicit within the same process is foreign_scope, never ephemeral_key_mismatch.
	if _, _, err := explicit.open(scope, ephemeralToken); !errors.Is(err, errForeignReasoning) || errors.Is(err, errEphemeralReasoning) {
		t.Fatalf("ephemeral -> sibling explicit: err = %v, want foreign_scope (not ephemeral_key_mismatch)", err)
	}
	// Own-key MAC failure still fails closed as invalid (400), never degraded as sibling.
	tampered := mutateEnvelope(t, explicitToken, func(raw []byte) { raw[len(raw)-1] ^= 0xff })
	if _, _, err := explicit.open(scope, tampered); !errors.Is(err, errInvalidReasoning) {
		t.Fatalf("tampered own explicit envelope: err = %v, want invalid", err)
	}
	// Unrelated process ephemeral downgrade (explicit -> fresh ephemeral without sibling) still degrades as ephemeral_key_mismatch.
	freshEphemeral := mustEphemeralCodec(t)
	if _, _, err := freshEphemeral.open(scope, explicitToken); !errors.Is(err, errEphemeralReasoning) {
		t.Fatalf("explicit -> fresh ephemeral downgrade: err = %v, want ephemeral_key_mismatch", err)
	} else if strings.Contains(err.Error(), "sealed by another ephemeral process key") {
		t.Fatalf("explicit -> ephemeral downgrade emitted misleading detail: %v", err)
	}
}

func TestReasoningEnvelopeDecodeBoundsAndStrictBase64(t *testing.T) {
	scope := ReasoningScope{Provider: "p", Model: "m", Account: "a"}
	codec := testReasoningCodec(t, strings.Repeat("k", 32))
	ephemeral := mustEphemeralCodec(t)
	token, raw := testEnvelopeToken(t, ephemeral, scope, reasoningAnthropicBlock, []byte("artifact"))

	// All four clean base64 encodings (Std/URL x padded/unpadded) must keep opening.
	for name, encoded := range map[string]string{
		"std padded": base64.StdEncoding.EncodeToString(raw),
		"std raw":    base64.RawStdEncoding.EncodeToString(raw),
		"url padded": base64.URLEncoding.EncodeToString(raw),
		"url raw":    base64.RawURLEncoding.EncodeToString(raw),
	} {
		if kind, data, err := ephemeral.open(scope, encoded); err != nil || kind != reasoningAnthropicBlock || string(data) != "artifact" {
			t.Fatalf("%s: open = %q, %q, %v", name, kind, data, err)
		}
	}

	// Oversized token must be rejected BEFORE any decode allocation (zero allocations).
	oversized := reasoningEnvelopePrefix + strings.Repeat("A", base64.StdEncoding.EncodedLen(maxSealedReasoningBytes))
	allocs := testing.AllocsPerRun(5, func() {
		if _, _, err := codec.open(scope, oversized); !errors.Is(err, errInvalidReasoning) {
			t.Fatalf("oversized token error = %v, want invalid", err)
		}
	})
	if allocs != 0 {
		t.Fatalf("oversized token allocated %.0f times before rejection, want 0", allocs)
	}

	// Excess padding, embedded CRLF, and mixed Std/URL alphabets must be rejected 400.
	baseRaw := strings.TrimRight(token, "=")
	for name, bad := range map[string]string{
		"excess trailing padding": baseRaw + "====",
		"embedded newline":        token[:24] + "\n" + token[24:],
		"embedded cr":             token[:24] + "\r" + token[24:],
		"mixed std and url chars": reasoningEnvelopePrefix + "+_-/",
	} {
		if _, _, err := ephemeral.open(scope, bad); !errors.Is(err, errInvalidReasoning) {
			t.Fatalf("%s: error = %v, want invalid", name, err)
		}
	}

	// Truncated header-only (72 bytes, 0-byte ciphertext) and sub-header ciphertext
	// must return errInvalidReasoning (400) even when flags=0x01 or using an ephemeral codec.
	for _, truncLen := range []int{reasoningEnvelopeCiphertextOffset, reasoningEnvelopeCiphertextOffset + 10, reasoningEnvelopeCiphertextOffset + reasoningEnvelopePlaintextHeaderSize} {
		truncated := base64.StdEncoding.EncodeToString(raw[:truncLen])
		if _, _, err := codec.open(scope, truncated); !errors.Is(err, errInvalidReasoning) {
			t.Fatalf("explicit codec on %d-byte truncated ephemeral envelope: err = %v, want invalid", truncLen, err)
		}
		if _, _, err := mustEphemeralCodec(t).open(scope, truncated); !errors.Is(err, errInvalidReasoning) {
			t.Fatalf("ephemeral codec on %d-byte truncated envelope: err = %v, want invalid", truncLen, err)
		}
	}
}
