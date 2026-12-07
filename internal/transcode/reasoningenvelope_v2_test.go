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

func TestReasoningEnvelopeV2RoundTripIsEncrypted(t *testing.T) {
	scope := ReasoningScope{
		Provider:          "provider",
		Model:             "model",
		Account:           `exec:["helper","private-argument"]`,
		inboundCredential: "client-credential",
	}
	artifact := []byte(`{"type":"thinking","thinking":"private reasoning","signature":"opaque"}`)
	codec := testReasoningCodec(t, strings.Repeat("k", 32))
	token, raw := testEnvelopeToken(t, codec, scope, reasoningAnthropicBlock, artifact)

	if !strings.HasPrefix(token, reasoningEnvelopePrefixV2) {
		t.Fatalf("token prefix = %.24q, want the v2 prefix", token)
	}
	if strings.HasPrefix(token, reasoningEnvelopePrefixV1) {
		t.Fatal("new envelopes must not use the v1 prefix")
	}
	if len(raw) <= reasoningEnvelopeCiphertextOffset {
		t.Fatalf("raw envelope length = %d, want ciphertext beyond %d", len(raw), reasoningEnvelopeCiphertextOffset)
	}
	if got := raw[reasoningEnvelopeFlagsOffset]; got != 0 {
		t.Fatalf("explicit codec flags = %#x, want 0", got)
	}
	for _, private := range []string{string(artifact), scope.Provider, scope.Model, "helper", "private-argument", scope.inboundCredential} {
		if bytes.Contains(raw, []byte(private)) {
			t.Errorf("v2 envelope discloses %q", private)
		}
	}

	kind, data, err := codec.open(scope, token)
	if err != nil || kind != reasoningAnthropicBlock || !bytes.Equal(data, artifact) {
		t.Fatalf("open = %q, %q, %v", kind, data, err)
	}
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

func TestReasoningEnvelopeV2TamperingIsInvalid(t *testing.T) {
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

	short := base64.StdEncoding.EncodeToString([]byte(reasoningEnvelopeMagicV2))
	if _, _, err := codec.open(scope, short); !errors.Is(err, errInvalidReasoning) {
		t.Fatalf("truncated header error = %v, want invalid", err)
	}
	oversize := base64.StdEncoding.EncodeToString(make([]byte, maxSealedReasoningBytes+1))
	if _, _, err := codec.open(scope, oversize); !errors.Is(err, errInvalidReasoning) {
		t.Fatalf("oversize envelope error = %v, want invalid", err)
	}
	for _, malformed := range []string{"", "!!!!", "YWNzLXJlYXNvbmluZy0y"} {
		if _, _, err := codec.open(scope, malformed); !errors.Is(err, errInvalidReasoning) {
			t.Fatalf("malformed token %q error = %v, want invalid", malformed, err)
		}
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
	// A v1 envelope is not identifiable by key: under an ephemeral codec it is
	// a stale miss, not a hard 400.
	v1Token := sealV1ForTest(t, []byte(strings.Repeat("o", 32)), scope, reasoningAnthropicBlock, []byte("old"))
	if _, _, err := ephemeral.open(scope, v1Token); !errors.Is(err, errEphemeralReasoning) {
		t.Fatalf("ephemeral codec on v1 error = %v", err)
	}
	if _, _, err := explicit.open(scope, v1Token); !errors.Is(err, errInvalidReasoning) {
		t.Fatalf("explicit codec on unknown v1 error = %v", err)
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

// sealV1ForTest issues a v1 envelope with the frozen v1 format, so a test can
// exercise the backward-read path independently of the current seal.
func sealV1ForTest(t *testing.T, key []byte, scope ReasoningScope, kind reasoningKind, data []byte) string {
	t.Helper()
	header, err := json.Marshal(reasoningHeader{ScopeMAC: reasoningScopeMACV1(key, scope), Kind: kind})
	if err != nil {
		t.Fatal(err)
	}
	sealed := bytes.Join([][]byte{header, data}, []byte("\n"))
	raw := bytes.Join([][]byte{[]byte(reasoningEnvelopeMagicV1), reasoningMACV1(key, sealed), sealed}, nil)
	return base64.StdEncoding.EncodeToString(raw)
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
	for _, forbidden := range []string{"rs_stale", "msg_stale", "fc_stale", "fco_stale", reasoningEnvelopePrefixV2} {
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

func TestReasoningEnvelopePrefixesAreExactBase64(t *testing.T) {
	// The prefix must remain whole base64 groups of letters and digits: the
	// Google SDKs decode a signature as bytes and re-encode it in either
	// alphabet, so '+' '/' '=' or a partial group would not survive.
	for name, tc := range map[string]struct{ got, want, magic string }{
		"v1": {reasoningEnvelopePrefixV1, "YWNzLXJlYXNvbmluZy0x", "acs-reasoning-1"},
		"v2": {reasoningEnvelopePrefixV2, "YWNzLXJlYXNvbmluZy0y", "acs-reasoning-2"},
	} {
		if tc.got != tc.want {
			t.Errorf("%s prefix = %q, want %q", name, tc.got, tc.want)
		}
		if len(tc.got) != 20 {
			t.Errorf("%s prefix length = %d, want 20", name, len(tc.got))
		}
		for _, r := range tc.got {
			if !(r >= 'A' && r <= 'Z') && !(r >= 'a' && r <= 'z') && !(r >= '0' && r <= '9') {
				t.Errorf("%s prefix contains non-alphanumeric %q", name, r)
			}
		}
		if decoded, err := base64.StdEncoding.DecodeString(tc.got); err != nil || string(decoded) != tc.magic {
			t.Errorf("%s prefix does not decode to its magic: %q, %v", name, decoded, err)
		}
	}
}
