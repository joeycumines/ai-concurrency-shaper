package transcode

import (
	"bytes"
	"encoding/base64"
	"encoding/json"
	"errors"
	"slices"
	"strconv"
	"strings"
	"testing"

	"github.com/joeycumines/ai-concurrency-shaper/internal/metrics"
)

// metricsEnvelopeObserver adapts a metrics collector to EnvelopeObserver.
type metricsEnvelopeObserver struct{ collector *metrics.Collector }

func (o metricsEnvelopeObserver) ObserveEnvelope(event EnvelopeEvent) {
	o.collector.ObserveEnvelope(event.Op, event.Outcome, event.Reason, event.Bytes)
}

// observeEnvelopes returns a collector-backed observer, or nil.
func observeEnvelopes(met *metrics.Collector) EnvelopeObserver {
	if met == nil {
		return nil
	}
	return metricsEnvelopeObserver{met}
}

// testEnvelopeScope is one exchange scope for the codec tests.
func testEnvelopeScope() ExchangeScope {
	return ExchangeScope{Principal: "user-a", AccountDomain: "account-a", UpstreamProtocol: UpstreamMessages, TargetCompat: "model-a"}
}

// testEnvelopeCodec builds a codec over the given masters.
func testEnvelopeCodec(t *testing.T, masters ...string) *ReasoningCodec {
	t.Helper()
	keys := make([][]byte, len(masters))
	for i, master := range masters {
		keys[i] = []byte(master)
	}
	codec, err := NewReasoningCodecWithSiblingKeys(nil, keys...)
	if err != nil {
		t.Fatal(err)
	}
	return codec
}

// familyArtifact is a valid artifact of each family.
func familyArtifact(family reasoningFamily) []byte {
	switch family {
	case reasoningAnthropicBlock:
		return []byte(`{"type":"thinking","thinking":"kept","signature":"opaque"}`)
	case reasoningResponsesItem:
		return []byte(`{"type":"reasoning","encrypted_content":"opaque"}`)
	case reasoningGeminiPart:
		return []byte(`{"sig":"opaque","text":"visible"}`)
	case reasoningGeminiCall:
		return []byte(`{"sig":"opaque","call":"call-1"}`)
	case reasoningInteractionStep:
		return []byte(`{"type":"thought","signature":"opaque"}`)
	default:
		return nil
	}
}

// sealArtifact seals one family artifact and returns the token and raw bytes.
func sealArtifact(t *testing.T, codec *ReasoningCodec, scope ExchangeScope, family reasoningFamily, artifact []byte) (string, []byte) {
	t.Helper()
	token, ok := (&ExchangeContext{ReasoningCodec: codec, ReasoningExchangeScope: scope}).sealReasoning(family, artifact)
	if !ok {
		t.Fatalf("seal %s failed", family)
	}
	raw, err := base64.StdEncoding.DecodeString(token)
	if err != nil {
		t.Fatal(err)
	}
	return token, raw
}

// openArtifact opens a token and returns its family and restored artifact
// (for the call family, the packed signature).
func openArtifact(t *testing.T, codec *ReasoningCodec, scope ExchangeScope, token string) (reasoningFamily, []byte, error) {
	t.Helper()
	units, err := codec.openUnits(scope, nil, token, nil)
	if err != nil {
		return "", nil, err
	}
	parts, calls, err := restoreReasoningUnits(units)
	if err != nil {
		return "", nil, err
	}
	if len(calls) > 0 {
		for _, signature := range calls {
			return reasoningGeminiCall, []byte(signature), nil
		}
	}
	if len(parts) != 1 {
		t.Fatalf("restored %d parts", len(parts))
	}
	reasoning, ok := parts[0].(CanonicalReasoning)
	if !ok {
		t.Fatalf("restored part %T", parts[0])
	}
	return reasoning.Kind, reasoning.Data, nil
}

// mutateEnvelope rewrites one decoded token.
func mutateEnvelope(t *testing.T, token string, mutate func([]byte)) string {
	t.Helper()
	raw, err := base64.StdEncoding.DecodeString(token)
	if err != nil {
		t.Fatal(err)
	}
	mutate(raw)
	return base64.StdEncoding.EncodeToString(raw)
}

func TestReasoningEnvelopeKeepsScopePrivate(t *testing.T) {
	scope := ExchangeScope{Principal: "private-principal", AccountDomain: `exec:["credential-helper","upstream-only-secret"]`, UpstreamProtocol: UpstreamMessages, TargetCompat: "private-model"}
	codec := testEnvelopeCodec(t, "key")
	token, raw := sealArtifact(t, codec, scope, reasoningAnthropicBlock, familyArtifact(reasoningAnthropicBlock))
	for _, private := range []string{scope.Principal, scope.AccountDomain, scope.TargetCompat, "credential-helper", "upstream-only-secret"} {
		if bytes.Contains(raw, []byte(private)) {
			t.Errorf("envelope discloses private scope value %q", private)
		}
	}
	family, data, err := openArtifact(t, codec, scope, token)
	if err != nil || family != reasoningAnthropicBlock || !bytes.Contains(data, []byte("kept")) {
		t.Fatalf("opened = %q %q %v", family, data, err)
	}
	for name, foreign := range map[string]ExchangeScope{
		"principal": {Principal: "other", AccountDomain: scope.AccountDomain, UpstreamProtocol: scope.UpstreamProtocol, TargetCompat: scope.TargetCompat},
		"account":   {Principal: scope.Principal, AccountDomain: "other", UpstreamProtocol: scope.UpstreamProtocol, TargetCompat: scope.TargetCompat},
		"target":    {Principal: scope.Principal, AccountDomain: scope.AccountDomain, UpstreamProtocol: scope.UpstreamProtocol, TargetCompat: "other"},
	} {
		if _, _, err := openArtifact(t, codec, foreign, token); !errors.Is(err, errEnvelopePrincipalMismatch) && !errors.Is(err, errEnvelopeAccountMismatch) && !errors.Is(err, errEnvelopeTargetMismatch) {
			t.Errorf("%s scope accepted: %v", name, err)
		}
	}
}

func TestReasoningEnvelopeScopeSurvivesKeyRotation(t *testing.T) {
	scope := testEnvelopeScope()
	oldCodec := testEnvelopeCodec(t, "old key")
	rotated := testEnvelopeCodec(t, "new key", "old key")
	newCodec := testEnvelopeCodec(t, "new key")
	oldToken, _ := sealArtifact(t, oldCodec, scope, reasoningGeminiPart, familyArtifact(reasoningGeminiPart))
	newToken, _ := sealArtifact(t, rotated, scope, reasoningGeminiPart, familyArtifact(reasoningGeminiPart))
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
			_, _, err := openArtifact(t, tc.codec, scope, tc.token)
			if !errors.Is(err, tc.want) {
				t.Fatalf("open error = %v, want %v", err, tc.want)
			}
		})
	}
}

func TestReasoningEnvelopeRoundTripIsEncrypted(t *testing.T) {
	scope := testEnvelopeScope()
	codec := testEnvelopeCodec(t, strings.Repeat("k", 32))
	for _, family := range []reasoningFamily{
		reasoningAnthropicBlock, reasoningResponsesItem, reasoningGeminiPart, reasoningGeminiCall, reasoningInteractionStep,
	} {
		artifact := familyArtifact(family)
		token, raw := sealArtifact(t, codec, scope, family, artifact)
		if !strings.HasPrefix(token, EnvelopeEncodedFamily) {
			t.Fatalf("%s: token prefix = %.20q, want %q", family, token, EnvelopeEncodedFamily)
		}
		for _, private := range []string{"opaque", "visible", "call-1", scope.Principal, scope.AccountDomain, scope.TargetCompat} {
			if bytes.Contains(raw, []byte(private)) {
				t.Errorf("%s: envelope discloses %q", family, private)
			}
		}
		gotFamily, gotData, err := openArtifact(t, codec, scope, token)
		if err != nil || gotFamily != family {
			t.Fatalf("%s: open = %q, %v", family, gotFamily, err)
		}
		if family != reasoningGeminiCall {
			if equal, err := equalJSONDocuments(gotData, artifact); err != nil || !equal {
				t.Fatalf("%s: restored artifact changed: %s (%v)", family, gotData, err)
			}
		} else if string(gotData) != "opaque" {
			t.Fatalf("call signature = %q", gotData)
		}
	}
}

func TestReasoningEnvelopeTamperingAndFramingErrorsAreInvalid(t *testing.T) {
	scope := testEnvelopeScope()
	codec := testEnvelopeCodec(t, strings.Repeat("k", 32))
	token, raw := sealArtifact(t, codec, scope, reasoningResponsesItem, familyArtifact(reasoningResponsesItem))

	for name, mutate := range map[string]func([]byte){
		"reserved flag":       func(raw []byte) { raw[len(EnvelopeFamily)+1] |= 0x02 },
		"ephemeral flag flip": func(raw []byte) { raw[len(EnvelopeFamily)+1] ^= EnvelopeFlagEphemeral },
		"kid":                 func(raw []byte) { raw[len(EnvelopeFamily)+2] ^= 0xff },
		"nonce":               func(raw []byte) { raw[len(EnvelopeFamily)+2+EnvelopeKeyIDSize] ^= 0xff },
		"mac":                 func(raw []byte) { raw[EnvelopeInlineHeaderSize-1] ^= 0xff },
		"ciphertext":          func(raw []byte) { raw[len(raw)-1] ^= 0xff },
		"family":              func(raw []byte) { raw[0] ^= 0xff },
		"version":             func(raw []byte) { raw[len(EnvelopeFamily)] = 0x03 },
	} {
		t.Run(name, func(t *testing.T) {
			bad := mutateEnvelope(t, token, mutate)
			if _, _, err := openArtifact(t, codec, scope, bad); err == nil {
				t.Fatal("tampered envelope accepted")
			}
		})
	}

	truncated := base64.StdEncoding.EncodeToString(raw[:len(raw)-1])
	if _, _, err := openArtifact(t, codec, scope, truncated); err == nil {
		t.Fatal("truncated ciphertext accepted")
	}
	for _, malformed := range []string{"", "!!!!", EnvelopeEncodedFamily, base64.StdEncoding.EncodeToString([]byte(EnvelopeFamily))} {
		if _, _, err := openArtifact(t, codec, scope, malformed); err == nil {
			t.Fatalf("malformed token %q accepted", malformed)
		}
	}
}

func TestReasoningEnvelopeEphemeralDegrades(t *testing.T) {
	scope := testEnvelopeScope()
	ephemeral := mustEphemeralCodec(t)
	if !ephemeral.Ephemeral() || ephemeral.KeyCount() != 1 {
		t.Fatalf("ephemeral codec = %+v", ephemeral)
	}
	token, raw := sealArtifact(t, ephemeral, scope, reasoningGeminiPart, familyArtifact(reasoningGeminiPart))
	if raw[len(EnvelopeFamily)+1]&EnvelopeFlagEphemeral == 0 {
		t.Fatal("ephemeral codec did not set the ephemeral flag")
	}
	if family, _, err := openArtifact(t, ephemeral, scope, token); err != nil || family != reasoningGeminiPart {
		t.Fatalf("same process open = %q %v", family, err)
	}

	otherEphemeral := mustEphemeralCodec(t)
	if _, _, err := openArtifact(t, otherEphemeral, scope, token); !errors.Is(err, errEphemeralReasoning) || !errors.Is(err, errForeignReasoning) {
		t.Fatalf("second ephemeral codec error = %v", err)
	}
	explicit := testEnvelopeCodec(t, strings.Repeat("k", 32))
	if _, _, err := openArtifact(t, explicit, scope, token); !errors.Is(err, errEphemeralReasoning) || !errors.Is(err, errForeignReasoning) {
		t.Fatalf("explicit codec on ephemeral envelope error = %v", err)
	}
}

func TestReasoningEnvelopeKnownKeyFailuresNeverBecomeLosses(t *testing.T) {
	scope := testEnvelopeScope()
	sibling := testEnvelopeCodec(t, strings.Repeat("s", 32))
	for name, codec := range map[string]*ReasoningCodec{
		"explicit":  testEnvelopeCodec(t, strings.Repeat("k", 32)).WithSiblingCodecs(sibling),
		"ephemeral": mustEphemeralCodec(t).WithSiblingCodecs(sibling),
	} {
		t.Run(name, func(t *testing.T) {
			token, _ := sealArtifact(t, codec, scope, reasoningAnthropicBlock, familyArtifact(reasoningAnthropicBlock))
			for name, mutate := range map[string]func([]byte){
				"mac":            func(raw []byte) { raw[EnvelopeInlineHeaderSize-1] ^= 1 },
				"ephemeral flag": func(raw []byte) { raw[len(EnvelopeFamily)+1] ^= EnvelopeFlagEphemeral },
			} {
				t.Run(name, func(t *testing.T) {
					_, _, err := openArtifact(t, codec, scope, mutateEnvelope(t, token, mutate))
					if !errors.Is(err, errInvalidReasoning) {
						t.Fatalf("known-key authentication failure = %v, want invalid", err)
					}
				})
			}
		})
	}
}

func TestReasoningEnvelopeUnknownKeyHintsDoNotAuthenticate(t *testing.T) {
	scope := testEnvelopeScope()
	explicit := testEnvelopeCodec(t, strings.Repeat("k", 32))
	ephemeral := mustEphemeralCodec(t)
	sibling := testEnvelopeCodec(t, strings.Repeat("s", 32))
	unknown := testEnvelopeCodec(t, strings.Repeat("u", 32))
	explicitToken, _ := sealArtifact(t, explicit, scope, reasoningAnthropicBlock, familyArtifact(reasoningAnthropicBlock))
	ephemeralToken, _ := sealArtifact(t, ephemeral, scope, reasoningAnthropicBlock, familyArtifact(reasoningAnthropicBlock))
	unknownToken, _ := sealArtifact(t, unknown, scope, reasoningAnthropicBlock, familyArtifact(reasoningAnthropicBlock))

	for _, tc := range []struct {
		name  string
		codec *ReasoningCodec
		token string
		want  error
	}{
		{"unknown explicit key", explicit, unknownToken, errInvalidReasoning},
		{"unknown explicit key at ephemeral receiver", ephemeral, unknownToken, errEphemeralReasoning},
		{"ephemeral key identifier altered", ephemeral, mutateEnvelope(t, ephemeralToken, func(raw []byte) {
			raw[len(EnvelopeFamily)+2] ^= 1
		}), errEphemeralReasoning},
		{"unverified sibling identifier", explicit.WithSiblingCodecs(sibling), mutateEnvelope(t, explicitToken, func(raw []byte) {
			siblingKid := sibling.SealingKeyID()
			copy(raw[len(EnvelopeFamily)+2:], siblingKid[:])
		}), errForeignReasoning},
	} {
		t.Run(tc.name, func(t *testing.T) {
			family, data, err := openArtifact(t, tc.codec, scope, tc.token)
			if !errors.Is(err, tc.want) || family != "" || data != nil {
				t.Fatalf("unknown key returned %q, %q, %v; want no artifact and %v", family, data, err, tc.want)
			}
			if tc.want == errForeignReasoning && errors.Is(err, errEphemeralReasoning) {
				t.Fatalf("sibling hint was misclassified as an ephemeral mismatch: %v", err)
			}
		})
	}
}

func TestReasoningEnvelopeSiblingKeyDegrades(t *testing.T) {
	scope := testEnvelopeScope()
	keyA, keyB := []byte(strings.Repeat("a", 32)), []byte(strings.Repeat("b", 32))
	codecA, err := NewReasoningCodecWithSiblingKeys(nil, keyA)
	if err != nil {
		t.Fatal(err)
	}
	codecB, err := NewReasoningCodecWithSiblingKeys([][]byte{append([]byte(nil), keyA...)}, keyB)
	if err != nil {
		t.Fatal(err)
	}
	token, _ := sealArtifact(t, codecA, scope, reasoningInteractionStep, familyArtifact(reasoningInteractionStep))
	if _, _, err := openArtifact(t, codecB, scope, token); !errors.Is(err, errForeignReasoning) || errors.Is(err, errEphemeralReasoning) {
		t.Fatalf("sibling envelope error = %v, want foreign", err)
	}
	// An unrelated explicit key is a cluster misconfiguration: hard invalid.
	codecC := testEnvelopeCodec(t, strings.Repeat("c", 32))
	if _, _, err := openArtifact(t, codecC, scope, token); !errors.Is(err, errInvalidReasoning) {
		t.Fatalf("stranger envelope error = %v, want invalid", err)
	}
}

func TestReasoningEnvelopeMissReasons(t *testing.T) {
	scope := testEnvelopeScope()
	ephemeralA := mustEphemeralCodec(t)
	token, _ := sealArtifact(t, ephemeralA, scope, reasoningAnthropicBlock, familyArtifact(reasoningAnthropicBlock))

	policy := LossPolicy{Allowed: map[Feature]struct{}{FeatureAuthenticatedThinking: {}, FeatureReasoningPrincipalMismatch: {}}}
	request := func(token string) *CanonicalRequest {
		return &CanonicalRequest{Turns: []CanonicalTurn{{
			Role:  CanonicalUser,
			Parts: []CanonicalPart{CanonicalReasoning{Token: token}},
		}}}
	}
	resolve := func(codec *ReasoningCodec, token string, scope ExchangeScope) (string, error) {
		met := metrics.NewCollector()
		context := &ExchangeContext{
			IDs:                    NewExchangeIDs(),
			LossPolicy:             policy,
			ReasoningCodec:         codec,
			ReasoningExchangeScope: scope,
			envelopeObserver:       observeEnvelopes(met),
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
	explicit := testEnvelopeCodec(t, strings.Repeat("k", 32))
	explicitToken, _ := sealArtifact(t, explicit, scope, reasoningAnthropicBlock, familyArtifact(reasoningAnthropicBlock))
	foreign := scope
	foreign.Principal = "other"
	if got, err := resolve(explicit, explicitToken, foreign); err != nil || got != EnvelopeReasonPrincipalMismatch {
		t.Errorf("principal foreign scope: %q, %v", got, err)
	}

	// A strict policy refuses the turn, but the miss is still observable.
	strictMet := metrics.NewCollector()
	strictContext := &ExchangeContext{
		IDs:                    NewExchangeIDs(),
		LossPolicy:             LossPolicy{Allowed: map[Feature]struct{}{}},
		ReasoningCodec:         mustEphemeralCodec(t),
		ReasoningExchangeScope: scope,
		envelopeObserver:       observeEnvelopes(strictMet),
	}
	var strictReport ConversionReport
	if err := resolveReasoning(request(token), strictContext, &strictReport); err == nil {
		t.Fatal("strict policy accepted an ephemeral miss")
	}
	if got := strictMet.Snapshot().EnvelopeMisses[ReasoningEnvelopeMissEphemeralKeyMismatch]; got != 1 {
		t.Fatalf("strict miss counter = %d, want 1", got)
	}

	// The miss cause is attached to the loss record itself.
	causeContext := &ExchangeContext{
		IDs:                    NewExchangeIDs(),
		LossPolicy:             policy,
		ReasoningCodec:         mustEphemeralCodec(t),
		ReasoningExchangeScope: scope,
	}
	var causeReport ConversionReport
	if err := resolveReasoning(request(token), causeContext, &causeReport); err != nil {
		t.Fatal(err)
	}
	if len(causeReport.Losses) != 1 || causeReport.Losses[0].Cause != ReasoningEnvelopeMissEphemeralKeyMismatch {
		t.Fatalf("loss record cause = %+v", causeReport.Losses)
	}
}

func TestReasoningEnvelopePrefixIsExactBase64(t *testing.T) {
	// The family prefix must remain whole base64 groups of letters and digits:
	// the Google SDKs decode a signature as bytes and re-encode it in either
	// alphabet, so '+' '/' '=' or a partial group would not survive.
	const wantPrefix = "YWNzLWVudmVsb3Bl"
	if EnvelopeEncodedFamily != wantPrefix {
		t.Errorf("prefix = %q, want %q", EnvelopeEncodedFamily, wantPrefix)
	}
	for _, r := range EnvelopeEncodedFamily {
		if !(r >= 'A' && r <= 'Z') && !(r >= 'a' && r <= 'z') && !(r >= '0' && r <= '9') {
			t.Errorf("prefix contains non-alphanumeric %q", r)
		}
	}
	if decoded, err := base64.StdEncoding.DecodeString(EnvelopeEncodedFamily); err != nil || string(decoded) != EnvelopeFamily {
		t.Errorf("prefix does not decode to its family: %q, %v", decoded, err)
	}
	for _, variant := range []*base64.Encoding{base64.RawStdEncoding, base64.URLEncoding, base64.RawURLEncoding} {
		if decoded, err := variant.DecodeString(EnvelopeEncodedFamily); err != nil || string(decoded) != EnvelopeFamily {
			t.Errorf("variant %v does not preserve the family: %q, %v", variant, decoded, err)
		}
	}
}

func TestReasoningEnvelopeMixedEphemeralAndExplicitSiblingClassification(t *testing.T) {
	scope := testEnvelopeScope()
	explicitKey := []byte(strings.Repeat("e", 32))
	ephemeral, err := NewEphemeralReasoningCodec(append([]byte(nil), explicitKey...))
	if err != nil {
		t.Fatal(err)
	}
	explicitCodec, err := NewReasoningCodecWithSiblingKeys(nil, append([]byte(nil), explicitKey...))
	if err != nil {
		t.Fatal(err)
	}
	explicit := explicitCodec.WithSiblingCodecs(ephemeral)
	explicitToken, _ := sealArtifact(t, explicit, scope, reasoningAnthropicBlock, familyArtifact(reasoningAnthropicBlock))
	ephemeralToken, _ := sealArtifact(t, ephemeral, scope, reasoningAnthropicBlock, familyArtifact(reasoningAnthropicBlock))

	if _, _, err := openArtifact(t, ephemeral, scope, explicitToken); !errors.Is(err, errForeignReasoning) || errors.Is(err, errEphemeralReasoning) {
		t.Fatalf("explicit -> sibling ephemeral: err = %v, want foreign_scope", err)
	}
	if _, _, err := openArtifact(t, explicit, scope, ephemeralToken); !errors.Is(err, errForeignReasoning) || errors.Is(err, errEphemeralReasoning) {
		t.Fatalf("ephemeral -> sibling explicit: err = %v, want foreign_scope", err)
	}
	tampered := mutateEnvelope(t, explicitToken, func(raw []byte) { raw[len(raw)-1] ^= 0xff })
	if _, _, err := openArtifact(t, explicit, scope, tampered); !errors.Is(err, errInvalidReasoning) {
		t.Fatalf("tampered own explicit envelope: err = %v, want invalid", err)
	}
	freshEphemeral := mustEphemeralCodec(t)
	if _, _, err := openArtifact(t, freshEphemeral, scope, explicitToken); !errors.Is(err, errEphemeralReasoning) {
		t.Fatalf("explicit -> fresh ephemeral downgrade: err = %v, want ephemeral_key_mismatch", err)
	}
}

func TestReasoningEnvelopeDecodeBoundsAndStrictBase64(t *testing.T) {
	scope := testEnvelopeScope()
	codec := testEnvelopeCodec(t, strings.Repeat("k", 32))
	ephemeral := mustEphemeralCodec(t)
	token, raw := sealArtifact(t, ephemeral, scope, reasoningAnthropicBlock, familyArtifact(reasoningAnthropicBlock))

	for name, encoded := range map[string]string{
		"std padded": base64.StdEncoding.EncodeToString(raw),
		"std raw":    base64.RawStdEncoding.EncodeToString(raw),
		"url padded": base64.URLEncoding.EncodeToString(raw),
		"url raw":    base64.RawURLEncoding.EncodeToString(raw),
	} {
		if family, _, err := openArtifact(t, ephemeral, scope, encoded); err != nil || family != reasoningAnthropicBlock {
			t.Fatalf("%s: open = %q, %v", name, family, err)
		}
	}

	// Oversized tokens are rejected by the pre-decode size bound. The token
	// must be valid base64 so only the size check can reject it, and the error
	// must be the limit error, not a later grammar failure.
	oversized := EnvelopeEncodedFamily + strings.Repeat("A", MaxEncodedBytes(1<<20, EnvelopeMaxRecordsPerEnvelope))
	if _, _, err := openArtifact(t, codec, scope, oversized); !errors.Is(err, errEnvelopeLimitExceeded) {
		t.Fatalf("oversized token error = %v, want the limit error", err)
	}

	baseRaw := strings.TrimRight(token, "=")
	for name, bad := range map[string]string{
		"excess trailing padding": baseRaw + "====",
		"embedded newline":        token[:24] + "\n" + token[24:],
		"embedded cr":             token[:24] + "\r" + token[24:],
		"mixed std and url chars": EnvelopeEncodedFamily + "+_-/",
	} {
		if _, _, err := openArtifact(t, ephemeral, scope, bad); err == nil {
			t.Fatalf("%s: accepted", name)
		}
	}

	for _, truncLen := range []int{EnvelopeInlineHeaderSize, EnvelopeInlineHeaderSize + 10, EnvelopeInlineHeaderSize + EnvelopeInnerHeaderSize} {
		truncated := base64.StdEncoding.EncodeToString(raw[:truncLen])
		if _, _, err := openArtifact(t, codexOnTruncated(t), scope, truncated); err == nil {
			t.Fatalf("%d-byte truncated envelope accepted", truncLen)
		}
	}
}

// codexOnTruncated returns an explicit codec for truncated-token checks.
func codexOnTruncated(t *testing.T) *ReasoningCodec {
	t.Helper()
	return testEnvelopeCodec(t, strings.Repeat("k", 32))
}

// captureEnvelopeObserver records envelope events for assertions.
type captureEnvelopeObserver struct{ events []EnvelopeEvent }

func (c *captureEnvelopeObserver) ObserveEnvelope(event EnvelopeEvent) {
	c.events = append(c.events, event)
}

// missReasons names the observed miss reasons in order.
func (c *captureEnvelopeObserver) missReasons() []string {
	var out []string
	for _, event := range c.events {
		if event.Outcome == EnvelopeOutcomeMiss {
			out = append(out, event.Reason)
		}
	}
	return out
}

// TestReasoningEnvelopePrefixBindingRoundTrip proves prefix binding seals (the
// digest of the history preceding the replayed position) and opens against the
// same history, while altered preceding history loses as prefix_mismatch.
func TestReasoningEnvelopePrefixBindingRoundTrip(t *testing.T) {
	newCodec := func() *ReasoningCodec {
		codec := testEnvelopeCodec(t, strings.Repeat("k", 32))
		codec.BindPrefix = true
		return codec
	}
	scope := testEnvelopeScope()
	user := func(text string) CanonicalTurn {
		return CanonicalTurn{Role: CanonicalUser, Parts: []CanonicalPart{CanonicalText{Text: text}}}
	}

	// Seal from an exchange whose request is the history [user hi].
	sealContext := &ExchangeContext{IDs: NewExchangeIDs(), LossPolicy: allLossesPolicy(), ReasoningCodec: newCodec(), ReasoningExchangeScope: scope}
	if err := resolveReasoning(&CanonicalRequest{Turns: []CanonicalTurn{user("hi")}}, sealContext, &ConversionReport{}); err != nil {
		t.Fatal(err)
	}
	token, ok := sealContext.sealReasoning(reasoningAnthropicBlock, familyArtifact(reasoningAnthropicBlock))
	if !ok {
		t.Fatal("bind-prefix seal failed")
	}

	replay := func(first string) (*CanonicalRequest, *captureEnvelopeObserver, error) {
		observer := &captureEnvelopeObserver{}
		context := &ExchangeContext{
			IDs: NewExchangeIDs(), LossPolicy: allLossesPolicy(),
			ReasoningCodec: newCodec(), ReasoningExchangeScope: scope, envelopeObserver: observer,
		}
		request := &CanonicalRequest{Turns: []CanonicalTurn{
			user(first),
			{Role: CanonicalAssistant, Parts: []CanonicalPart{CanonicalReasoning{Token: token}}},
		}}
		return request, observer, resolveReasoning(request, context, &ConversionReport{})
	}

	request, observer, err := replay("hi")
	if err != nil {
		t.Fatal(err)
	}
	if reasons := observer.missReasons(); len(reasons) != 0 {
		t.Fatalf("same history missed: %v", reasons)
	}
	for _, part := range request.Turns[1].Parts {
		if reasoning, ok := part.(CanonicalReasoning); ok && reasoning.Token == token {
			t.Fatal("the token was not restored")
		}
	}

	_, observer, err = replay("changed")
	if err != nil {
		t.Fatal(err)
	}
	if reasons := observer.missReasons(); len(reasons) != 1 || reasons[0] != EnvelopeReasonPrefixMismatch {
		t.Fatalf("altered history miss reasons = %v, want [%s]", reasons, EnvelopeReasonPrefixMismatch)
	}
}

// TestThinkingRunGapCascade proves the Anthropic thinking-run repair: a gap
// between retained runs prunes the older prefix (prune-prefix), may drop every
// thinking block (drop-all), or is left alone (none).
func TestThinkingRunGapCascade(t *testing.T) {
	scope := testEnvelopeScope()
	codec := testEnvelopeCodec(t, strings.Repeat("k", 32))
	valid, _ := sealArtifact(t, codec, scope, reasoningAnthropicBlock, familyArtifact(reasoningAnthropicBlock))
	foreign := scope
	foreign.Principal = "user-b"
	gapped, _ := sealArtifact(t, codec, foreign, reasoningAnthropicBlock, familyArtifact(reasoningAnthropicBlock))

	assistant := func(token string) CanonicalTurn {
		return CanonicalTurn{Role: CanonicalAssistant, Parts: []CanonicalPart{CanonicalReasoning{Token: token}}}
	}
	user := func(text string) CanonicalTurn {
		return CanonicalTurn{Role: CanonicalUser, Parts: []CanonicalPart{CanonicalText{Text: text}}}
	}
	thinking := func(turn CanonicalTurn) int {
		count := 0
		for _, part := range turn.Parts {
			if _, ok := part.(CanonicalReasoning); ok {
				count++
			}
		}
		return count
	}

	for _, tc := range []struct {
		name    string
		cascade string
		total   int
		pruned  bool
	}{
		{"prune-prefix", "prune-prefix", 1, true},
		{"drop-all", "drop-all", 0, true},
		{"none", "none", 2, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			request := &CanonicalRequest{Turns: []CanonicalTurn{
				user("one"), assistant(valid),
				user("two"), assistant(gapped),
				user("three"), assistant(valid),
				user("four"),
			}}
			context := &ExchangeContext{
				IDs:                      NewExchangeIDs(),
				LossPolicy:               allLossesPolicy(),
				ReasoningCodec:           codec,
				ReasoningExchangeScope:   scope,
				AnthropicThinkingCascade: tc.cascade,
			}
			var report ConversionReport
			if err := resolveReasoning(request, context, &report); err != nil {
				t.Fatal(err)
			}
			total := 0
			for _, turn := range request.Turns {
				total += thinking(turn)
			}
			if total != tc.total {
				t.Errorf("retained thinking blocks = %d, want %d", total, tc.total)
			}
			pruned := false
			for _, loss := range report.Losses {
				pruned = pruned || loss.Cause == ReasoningEnvelopeMissThinkingRunGapPruned
			}
			if pruned != tc.pruned {
				t.Errorf("gap-pruned loss recorded = %v, want %v: %+v", pruned, tc.pruned, report.Losses)
			}
		})
	}
}

// TestThinkingDropKeepsMessageStructure proves that an assistant message
// emptied by a reasoning drop is omitted, leaving adjacent user messages
// unmerged (the API combines consecutive same-role turns itself).
func TestThinkingDropKeepsMessageStructure(t *testing.T) {
	scope := testEnvelopeScope()
	codec := testEnvelopeCodec(t, strings.Repeat("k", 32))
	foreign := scope
	foreign.Principal = "user-b"
	gapped, _ := sealArtifact(t, codec, foreign, reasoningAnthropicBlock, familyArtifact(reasoningAnthropicBlock))

	request := CanonicalRequest{Turns: []CanonicalTurn{
		{Role: CanonicalUser, Parts: []CanonicalPart{CanonicalText{Text: "first"}}},
		{Role: CanonicalAssistant, Parts: []CanonicalPart{CanonicalReasoning{Token: gapped}}},
		{Role: CanonicalUser, Parts: []CanonicalPart{CanonicalText{Text: "second"}}},
	}}
	limit := 64
	request.MaxOutputTokens = &limit
	context := &ExchangeContext{
		IDs:                    NewExchangeIDs(),
		LossPolicy:             allLossesPolicy(),
		ReasoningCodec:         codec,
		ReasoningExchangeScope: scope,
		ModelMaxOutputTokens:   &limit,
	}
	var report ConversionReport
	if err := resolveReasoning(&request, context, &report); err != nil {
		t.Fatal(err)
	}
	if len(request.Turns) != 2 {
		t.Fatalf("turns = %d, want the emptied assistant turn omitted", len(request.Turns))
	}
	if first, ok := request.Turns[0].Parts[0].(CanonicalText); !ok || first.Text != "first" {
		t.Fatalf("turn 0 = %+v", request.Turns[0])
	}
	if second, ok := request.Turns[1].Parts[0].(CanonicalText); !ok || second.Text != "second" {
		t.Fatalf("turn 1 = %+v", request.Turns[1])
	}
}

// TestToolLoopThinkingLossForwardsConfig proves a dropped tool-loop thinking
// block is recorded as a loss while the request's thinking configuration is
// forwarded unchanged: the upstream owns its own rules.
func TestToolLoopThinkingLossForwardsConfig(t *testing.T) {
	scope := testEnvelopeScope()
	codec := testEnvelopeCodec(t, strings.Repeat("k", 32))
	foreign := scope
	foreign.Principal = "user-b"
	gapped, _ := sealArtifact(t, codec, foreign, reasoningAnthropicBlock, familyArtifact(reasoningAnthropicBlock))

	budget := 1024
	request := CanonicalRequest{
		ClientModel: "claude-x",
		Thinking:    &CanonicalThinking{Type: "enabled", BudgetTokens: &budget},
		Turns: []CanonicalTurn{
			{Role: CanonicalUser, Parts: []CanonicalPart{CanonicalText{Text: "hi"}}},
			{Role: CanonicalAssistant, Parts: []CanonicalPart{
				CanonicalReasoning{Token: gapped},
				CanonicalFunctionCall{CallID: "call_1", Name: "lookup", Arguments: json.RawMessage(`{}`)},
			}},
			{Role: CanonicalUser, Parts: []CanonicalPart{CanonicalFunctionResult{CallID: "call_1", Parts: []CanonicalPart{CanonicalText{Text: "ok"}}}}},
			{Role: CanonicalAssistant, Parts: []CanonicalPart{CanonicalText{Text: "done"}}},
		},
	}
	context := &ExchangeContext{
		IDs:                    NewExchangeIDs(),
		LossPolicy:             allLossesPolicy(),
		ReasoningCodec:         codec,
		ReasoningExchangeScope: scope,
	}
	var report ConversionReport
	if err := resolveReasoning(&request, context, &report); err != nil {
		t.Fatal(err)
	}
	lost := false
	for _, loss := range report.Losses {
		// A principal mismatch uses its granular key; any other cause uses
		// authenticated_thinking. Either is a recorded loss.
		lost = lost || loss.Feature == FeatureAuthenticatedThinking || loss.Feature == FeatureReasoningPrincipalMismatch
	}
	if !lost {
		t.Fatalf("the dropped thinking block was not recorded: %+v", report.Losses)
	}
	outputLimit := 64
	request.MaxOutputTokens = &outputLimit
	rendered, _, err := RenderMessagesRequest(request, context)
	if err != nil {
		t.Fatalf("render: %v", err)
	}
	if !strings.Contains(string(rendered), `"thinking":{"type":"enabled","budget_tokens":1024}`) {
		t.Fatalf("the thinking configuration was rewritten: %s", rendered)
	}
}

// TestGeminiInlineSignedPartRoundTrip proves a signed inline part keeps its
// payload and media type through the envelope, anchored by its hash.
func TestGeminiInlineSignedPartRoundTrip(t *testing.T) {
	codec := testEnvelopeCodec(t, strings.Repeat("k", 32))
	scope := testEnvelopeScope()
	signed := geminiSignature{
		Signature: "opaque", InlineData: "iVBORw0KGgo=", InlineMimeType: "image/png",
	}
	raw, err := json.Marshal(signed)
	if err != nil {
		t.Fatal(err)
	}
	token, _ := sealArtifact(t, codec, scope, reasoningGeminiPart, raw)
	family, data, err := openArtifact(t, codec, scope, token)
	if err != nil {
		t.Fatal(err)
	}
	if family != reasoningGeminiPart {
		t.Fatalf("family = %q", family)
	}
	var restored geminiSignature
	if err := json.Unmarshal(data, &restored); err != nil {
		t.Fatal(err)
	}
	if restored.InlineData != signed.InlineData || restored.InlineMimeType != signed.InlineMimeType {
		t.Fatalf("restored = %+v, want the inline payload", restored)
	}
}

// TestResolveReasoningBlocksSignatureStoreWhenEnvelopeUndecodable proves the
// signature-store fallback is blocked for an envelope miss that is NOT a
// documented degradation (here a prefix mismatch): the call is marked so the
// renderer never consults the store, while the same envelope restores once the
// history matches again.
func TestResolveReasoningBlocksSignatureStoreWhenEnvelopeUndecodable(t *testing.T) {
	codec := testReasoningCodec(t, "key")
	codec.BindPrefix = true
	scope := ExchangeScope{}
	newRequest := func() *CanonicalRequest {
		return &CanonicalRequest{Turns: []CanonicalTurn{
			{Role: CanonicalUser, Parts: []CanonicalPart{CanonicalText{Text: "hello"}}},
			{Role: CanonicalUser, Parts: []CanonicalPart{
				CanonicalReasoning{},
				CanonicalFunctionCall{CallID: "c1", Name: "f", Arguments: json.RawMessage(`{"a":1}`)},
			}},
		}}
	}
	request := newRequest()
	digest, _, err := ComputePrefixDigest(request, 1)
	if err != nil {
		t.Fatal(err)
	}
	token, ok := (&ExchangeContext{
		ReasoningCodec:         codec,
		ReasoningExchangeScope: scope,
		sealPrefixDigest:       digest,
	}).sealReasoning(reasoningGeminiCall, []byte(`{"sig":"stored-signature","call":"c1","function":"f","args_sha256":`+
		strconv.Quote(canonicalArgsSHA256(json.RawMessage(`{"a":1}`)))+`}`))
	if !ok {
		t.Fatal("seal failed")
	}
	request.Turns[1].Parts[0] = CanonicalReasoning{Token: token}
	context := &ExchangeContext{
		ReasoningCodec:         codec,
		ReasoningExchangeScope: scope,
		LossPolicy:             allLossesPolicy(),
	}
	findCall := func(req *CanonicalRequest) CanonicalFunctionCall {
		for _, part := range req.Turns[1].Parts {
			if call, ok := part.(CanonicalFunctionCall); ok {
				return call
			}
		}
		t.Fatal("no function call after restore")
		return CanonicalFunctionCall{}
	}

	// A changed visible history no longer matches the sealed prefix.
	request.Turns[0].Parts[0] = CanonicalText{Text: "hello, changed"}
	report := &ConversionReport{}
	if err := resolveReasoning(request, context, report); err != nil {
		t.Fatalf("resolve: %v", err)
	}
	if call := findCall(request); !call.BlockSignatureStore {
		t.Fatalf("a prefix-mismatched envelope must block the signature-store fallback (losses %+v)", report.Losses)
	}

	// With the original history the envelope opens and its signature is
	// restored, so the store is not blocked.
	bound := newRequest()
	bound.Turns[1].Parts[0] = CanonicalReasoning{Token: token}
	report = &ConversionReport{}
	if err := resolveReasoning(bound, context, report); err != nil {
		t.Fatalf("resolve bound: %v", err)
	}
	if call := findCall(bound); call.BlockSignatureStore || call.ThoughtSignature == "" {
		t.Fatalf("matching envelope: store blocked=%v signature=%q, want the restored signature", call.BlockSignatureStore, call.ThoughtSignature)
	}
}
