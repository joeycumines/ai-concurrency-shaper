package transcode

import (
	"errors"
	"testing"
	"time"
)

func testScope() ExchangeScope {
	return ExchangeScope{Principal: "user-a", AccountDomain: "acct", UpstreamProtocol: UpstreamMessages, TargetCompat: "claude"}
}

func testInner(t *testing.T, scope ExchangeScope, key []byte, now time.Time) EnvelopeInner {
	t.Helper()
	principal, account, target := scope.InnerTags(key)
	return EnvelopeInner{
		PrincipalTag: principal,
		AccountTag:   account,
		TargetTag:    target,
		IssuedAt:     uint64(now.Unix()),
		Records: []EnvelopeRecord{{
			Kind:        ReplayAnthropicThinking,
			AnchorBytes: []byte(`{}`),
			Fields:      []EnvelopeField{{ID: 1, EncTag: EnvelopeEncodingUTF8, Data: []byte("thought")}},
		}},
	}
}

func TestSealInnerRoundTrip(t *testing.T) {
	ring := testRing(t)
	key := ring.ScopeKey()
	now := time.Unix(1_800_000_000, 0)
	for _, padded := range []bool{false, true} {
		inner := testInner(t, testScope(), key, now)
		inner.Padded = padded
		token, err := ring.SealInner(inner, 0)
		if err != nil {
			t.Fatal(err)
		}
		opened, _, _, err := ring.OpenInner(token, 0)
		if err != nil {
			t.Fatal(err)
		}
		if opened.IssuedAt != inner.IssuedAt || len(opened.Records) != 1 ||
			string(opened.Records[0].Fields[0].Data) != "thought" || opened.Padded != padded {
			t.Fatalf("round trip = %+v", opened)
		}
	}
}

func TestCheckScope(t *testing.T) {
	ring := testRing(t)
	key := ring.ScopeKey()
	now := time.Unix(1_800_000_000, 0)
	scope := testScope()
	inner := testInner(t, scope, key, now)

	if err := inner.CheckScope(scope, key, 0, now, nil); err != nil {
		t.Fatalf("matching scope refused: %v", err)
	}

	other := scope
	other.Principal = "user-b"
	if err := inner.CheckScope(other, key, 0, now, nil); !errors.Is(err, errEnvelopePrincipalMismatch) {
		t.Fatalf("principal mismatch err = %v", err)
	}
	other = scope
	other.AccountDomain = "acct-2"
	if err := inner.CheckScope(other, key, 0, now, nil); !errors.Is(err, errEnvelopeAccountMismatch) {
		t.Fatalf("account mismatch err = %v", err)
	}
	other = scope
	other.TargetCompat = "group:x"
	if err := inner.CheckScope(other, key, 0, now, nil); !errors.Is(err, errEnvelopeTargetMismatch) {
		t.Fatalf("target mismatch err = %v", err)
	}
	if err := inner.CheckScope(scope, key, time.Minute, now.Add(2*time.Minute), nil); !errors.Is(err, errEnvelopeExpired) {
		t.Fatalf("expired err = %v", err)
	}
	if err := inner.CheckScope(scope, key, 0, now, nil); err != nil {
		t.Fatalf("future-skew boundary refused: %v", err)
	}
	future := inner
	future.IssuedAt = uint64(now.Add(6 * time.Minute).Unix())
	if err := future.CheckScope(scope, key, 0, now, nil); !errors.Is(err, errEnvelopeExpired) {
		t.Fatalf("future issue time err = %v", err)
	}

	bound := inner
	bound.PrefixBound = true
	bound.PrefixDigest = make([]byte, 32)
	bound.PrefixDigest[0] = 1
	if err := bound.CheckScope(scope, key, 0, now, bound.PrefixDigest); err != nil {
		t.Fatalf("matching prefix refused: %v", err)
	}
	otherDigest := append([]byte(nil), bound.PrefixDigest...)
	otherDigest[0] = 2
	if err := bound.CheckScope(scope, key, 0, now, otherDigest); !errors.Is(err, errEnvelopePrefixMismatch) {
		t.Fatalf("prefix mismatch err = %v", err)
	}
	if err := bound.CheckScope(scope, key, 0, now, nil); !errors.Is(err, errEnvelopePrefixMismatch) {
		t.Fatalf("missing digest err = %v", err)
	}
}

// TestDecodedEnvelopeLen proves the allocation-free decoded-length arithmetic
// for every base64 shape the classifier accepts.
func TestDecodedEnvelopeLen(t *testing.T) {
	for token, want := range map[string]int{
		"":         0,
		"QQ==":     1,
		"QUI=":     2,
		"QUFB":     3,
		"QUJDRA==": 4,
		"QUJDRA":   4,
		"QUJDREU":  5,
	} {
		if got := decodedEnvelopeLen(token); got != want {
			t.Errorf("decodedEnvelopeLen(%q) = %d, want %d", token, got, want)
		}
	}
}

func TestEnvelopeBudget(t *testing.T) {
	budget := &EnvelopeBudget{MaxBytes: 100}
	if err := budget.Inspect(60); err != nil {
		t.Fatal(err)
	}
	if err := budget.Inspect(40); err != nil {
		t.Fatalf("exactly at the budget was refused: %v", err)
	}
	if err := budget.Inspect(1); !errors.Is(err, errEnvelopeBudgetExceeded) {
		t.Fatalf("budget breach err = %v", err)
	}

	ring := testRing(t)
	token, err := ring.SealInline(make([]byte, 80), 0)
	if err != nil {
		t.Fatal(err)
	}
	outside := &EnvelopeBudget{MaxBytes: 1 << 20}
	if class, err := outside.InspectToken("ordinary prose", 0); err != nil || class != EnvelopeOutside {
		t.Fatalf("outside token: class %v err %v", class, err)
	}
	if outside.bytes != 0 {
		t.Fatal("an outside token was budgeted")
	}

	decoded := decodedEnvelopeLen(token)
	// A token under budget with no room for the fixed open overhead is over.
	tooSmall := &EnvelopeBudget{MaxBytes: decoded}
	if class, err := tooSmall.InspectToken(token, 0); !errors.Is(err, errEnvelopeBudgetExceeded) || class != EnvelopeMalformed {
		t.Fatalf("overhead-free budget: class %v err %v, want the budget breach", class, err)
	}
	exact := &EnvelopeBudget{MaxBytes: decoded + EnvelopeOpenOverheadBytes}
	if class, err := exact.InspectToken(token, 0); err != nil || class != EnvelopeCurrent {
		t.Fatalf("token: class %v err %v", class, err)
	}
	if want := decoded + EnvelopeOpenOverheadBytes; exact.bytes != want {
		t.Fatalf("charged %d byte-equivalents, want %d", exact.bytes, want)
	}
}
