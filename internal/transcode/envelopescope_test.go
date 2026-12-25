package transcode

import (
	"bytes"
	"encoding/json"
	"github.com/joeycumines/ai-concurrency-shaper/internal/auth"
	"testing"
)

func TestLenPrefixed(t *testing.T) {
	if bytes.Equal(lenPrefixed("ab"), lenPrefixed("a")) {
		t.Fatal("different strings share an encoding")
	}
	// Concatenation is unambiguous: ("a","bc") never equals ("ab","c").
	left := append(lenPrefixed("a"), lenPrefixed("bc")...)
	right := append(lenPrefixed("ab"), lenPrefixed("c")...)
	if bytes.Equal(left, right) {
		t.Fatal("field boundary is ambiguous")
	}
}

func TestExchangeScopeInnerTags(t *testing.T) {
	key := []byte("0123456789abcdef0123456789abcdef")
	base := ExchangeScope{Principal: "user-a", AccountDomain: "acct", UpstreamProtocol: UpstreamMessages, TargetCompat: "claude"}

	p1, a1, t1 := base.InnerTags(key)
	p2, a2, t2 := base.InnerTags(key)
	if p1 != p2 || a1 != a2 || t1 != t2 {
		t.Fatal("tags are not deterministic")
	}

	otherPrincipal := base
	otherPrincipal.Principal = "user-b"
	p3, a3, t3 := otherPrincipal.InnerTags(key)
	if p3 == p1 {
		t.Error("a different principal shares its tag")
	}
	if a3 != a1 || t3 != t1 {
		t.Error("the principal axis changed the account or target tag")
	}

	otherTarget := base
	otherTarget.TargetCompat = "group:a"
	p4, a4, t4 := otherTarget.InnerTags(key)
	if t4 == t1 || p4 != p1 || a4 != a1 {
		t.Error("the target axis is not independent")
	}

	otherAccount := base
	otherAccount.AccountDomain = "acct-2"
	_, a5, _ := otherAccount.InnerTags(key)
	if a5 == a1 {
		t.Error("a different account shares its tag")
	}
}

// prefixRequest builds a small request with one system turn, one tool, and a
// user turn followed by an assistant turn.
func prefixRequest() *CanonicalRequest {
	return &CanonicalRequest{
		Tools: []CanonicalTool{{Name: "lookup", Description: "d", JSONSchema: json.RawMessage(`{"type":"object"}`)}},
		Turns: []CanonicalTurn{
			{Role: CanonicalSystem, Parts: []CanonicalPart{CanonicalText{Text: "be helpful"}}},
			{Role: CanonicalUser, Parts: []CanonicalPart{CanonicalText{Text: "first question"}}},
			{Role: CanonicalAssistant, Parts: []CanonicalPart{CanonicalText{Text: "first answer"}}},
			{Role: CanonicalUser, Parts: []CanonicalPart{CanonicalText{Text: "second question"}}},
		},
	}
}

func TestComputePrefixDigest(t *testing.T) {
	digest := func(t *testing.T, request *CanonicalRequest, k int) []byte {
		t.Helper()
		out, _, err := ComputePrefixDigest(request, k)
		if err != nil {
			t.Fatal(err)
		}
		return out
	}

	base := prefixRequest()
	if !bytes.Equal(digest(t, base, 3), digest(t, prefixRequest(), 3)) {
		t.Fatal("identical history produced different digests")
	}

	t.Run("a change before turn k flips it", func(t *testing.T) {
		changed := prefixRequest()
		changed.Turns[1].Parts[0] = CanonicalText{Text: "edited first question"}
		if bytes.Equal(digest(t, base, 3), digest(t, changed, 3)) {
			t.Fatal("altered preceding history kept the digest")
		}
	})

	t.Run("a change at or after turn k does not", func(t *testing.T) {
		changed := prefixRequest()
		changed.Turns[3].Parts[0] = CanonicalText{Text: "different second question"}
		if !bytes.Equal(digest(t, base, 3), digest(t, changed, 3)) {
			t.Fatal("history after turn k affected the digest")
		}
		// A mid-conversation system turn after k is history after k too.
		midSystem := prefixRequest()
		midSystem.Turns = append(midSystem.Turns[:3],
			append([]CanonicalTurn{{Role: CanonicalSystem, Parts: []CanonicalPart{CanonicalText{Text: "mid"}}}}, midSystem.Turns[3:]...)...)
		if !bytes.Equal(digest(t, base, 3), digest(t, midSystem, 3)) {
			t.Fatal("a system turn after turn k affected the digest")
		}
	})

	t.Run("a tool change flips it", func(t *testing.T) {
		changed := prefixRequest()
		changed.Tools[0].Description = "different"
		if bytes.Equal(digest(t, base, 3), digest(t, changed, 3)) {
			t.Fatal("a tool change kept the digest")
		}
	})

	t.Run("proxy reasoning carriers and synthetic thinking do not matter", func(t *testing.T) {
		changed := prefixRequest()
		changed.Turns[2].Parts = append(changed.Turns[2].Parts,
			CanonicalReasoning{Token: "YWNzLWVudmVsb3Bl"},
			CanonicalThinkingPart{Text: "synthetic", Signature: SyntheticThinkingSignature},
		)
		if !bytes.Equal(digest(t, base, 3), digest(t, changed, 3)) {
			t.Fatal("a reasoning carrier affected the digest")
		}
	})

	t.Run("a transient response item id does not matter but a call id does", func(t *testing.T) {
		withCall := prefixRequest()
		withCall.Turns[2].Parts = []CanonicalPart{CanonicalFunctionCall{
			ItemID: "rs_transient", CallID: "call-1", Name: "lookup",
			Arguments: json.RawMessage(`{"q":"x"}`),
		}}
		renamedItem := prefixRequest()
		renamedItem.Turns[2].Parts = []CanonicalPart{CanonicalFunctionCall{
			ItemID: "rs_other", CallID: "call-1", Name: "lookup",
			Arguments: json.RawMessage(`{"q":"x"}`),
		}}
		renamedCall := prefixRequest()
		renamedCall.Turns[2].Parts = []CanonicalPart{CanonicalFunctionCall{
			ItemID: "rs_transient", CallID: "call-2", Name: "lookup",
			Arguments: json.RawMessage(`{"q":"x"}`),
		}}
		if !bytes.Equal(digest(t, withCall, 3), digest(t, renamedItem, 3)) {
			t.Fatal("a transient item id affected the digest")
		}
		if bytes.Equal(digest(t, withCall, 3), digest(t, renamedCall, 3)) {
			t.Fatal("a semantic call id did not affect the digest")
		}
	})

	t.Run("out of range turn is refused", func(t *testing.T) {
		if _, _, err := ComputePrefixDigest(base, 5); err == nil {
			t.Fatal("out-of-range turn accepted")
		}
	})

	t.Run("hashed work grows with the prefix", func(t *testing.T) {
		_, early, err := ComputePrefixDigest(base, 1)
		if err != nil {
			t.Fatal(err)
		}
		_, later, err := ComputePrefixDigest(base, 4)
		if err != nil {
			t.Fatal(err)
		}
		if early <= 0 || later <= early {
			t.Fatalf("prefix work = %d then %d, want a positive increasing count", early, later)
		}
	})
}

// TestSubscriptionAccountDomainStability proves the subscription account
// domain is stable across an access-token refresh (the revision is deliberately
// omitted) and separates different accounts, users, mounts and bases.
func TestSubscriptionAccountDomainStability(t *testing.T) {
	base := auth.ChatGPTCredential{AccountID: "acct-1", UserID: "user-1", Revision: "rev-1"}
	refreshed := base
	refreshed.Revision = "rev-2"
	refreshed.AccessToken = "rotated"
	if got, want := subscriptionAccountDomain("https://api.example", "mount-a", refreshed), subscriptionAccountDomain("https://api.example", "mount-a", base); got != want {
		t.Fatalf("domain changed across a refresh: %q vs %q", got, want)
	}
	for name, other := range map[string]struct {
		base, mount string
		cred        auth.ChatGPTCredential
	}{
		"another account": {base: "https://api.example", mount: "mount-a", cred: auth.ChatGPTCredential{AccountID: "acct-2", UserID: "user-1"}},
		"another user":    {base: "https://api.example", mount: "mount-a", cred: auth.ChatGPTCredential{AccountID: "acct-1", UserID: "user-2"}},
		"another mount":   {base: "https://api.example", mount: "mount-b", cred: base},
		"another base":    {base: "https://other.example", mount: "mount-a", cred: base},
	} {
		if got, want := subscriptionAccountDomain(other.base, other.mount, other.cred), subscriptionAccountDomain("https://api.example", "mount-a", base); got == want {
			t.Errorf("%s shares the account domain", name)
		}
	}
}
