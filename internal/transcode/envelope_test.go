package transcode

import (
	"bytes"
	"encoding/json"
	"errors"
	"strings"
	"testing"
)

func TestEnvelopeSealOpenRotateForeignAndTamper(t *testing.T) {
	key1 := []byte("envelope-key-one-32-bytes-minimum")
	key2 := []byte("envelope-key-two-32-bytes-minimum")
	codec1, err := NewEnvelopeCodec(key1)
	if err != nil {
		t.Fatal(err)
	}
	scope := EnvelopeScope{
		Provider:      "openai",
		UpstreamModel: "gpt-6-luna",
		AccountDigest: AccountScopeDigest("env:OPENAI_API_KEY"),
		Kind:          "responses_reasoning",
	}
	original := []byte("opaque-encrypted-reasoning-bytes-turn-1")
	token, err := codec1.Seal(scope, original)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.HasPrefix(token, ReasoningEnvelopePrefix) || !IsProxyOwnedSignature(token) {
		t.Fatalf("missing prefix: %q", token)
	}

	// Simulate proxy restart + key rotation: new codec signs with key2, verifies key2 & key1.
	codecRotated, err := NewEnvelopeCodec(key2, key1)
	if err != nil {
		t.Fatal(err)
	}
	opened, err := codecRotated.Open(token, scope)
	if err != nil {
		t.Fatalf("Open after restart+rotation: %v", err)
	}
	if !bytes.Equal(opened, original) {
		t.Fatalf("opened = %q, want %q", opened, original)
	}

	// Foreign provider / model / account is authentic but rejected as ErrForeignEnvelope.
	foreignScope := scope
	foreignScope.Provider = "anthropic"
	if _, err := codecRotated.Open(token, foreignScope); !errors.Is(err, ErrForeignEnvelope) {
		t.Fatalf("foreign scope err = %v, want ErrForeignEnvelope", err)
	}

	// One-byte tamper fails authentication.
	tampered := []byte(token)
	tampered[len(tampered)-1] ^= 0x01
	if _, err := codecRotated.Open(string(tampered), scope); !errors.Is(err, ErrInvalidEnvelope) {
		t.Fatalf("tampered err = %v, want ErrInvalidEnvelope", err)
	}
}

func TestScrubNativeProxyReasoning(t *testing.T) {
	// Clean document stays byte-identical (fast path).
	clean := []byte(`{"model":"claude-sonnet-4-5","max_tokens":32,"messages":[{"role":"user","content":"hi"}]}`)
	out, scrubbed, err := ScrubNativeProxyReasoning(NativeMessages, clean)
	if err != nil || scrubbed || !bytes.Equal(out, clean) {
		t.Fatalf("clean document modified: scrubbed=%v err=%v", scrubbed, err)
	}

	// Native Messages strips both synthetic marker and envelope prefix without opening.
	msgWithProxy := []byte(`{"model":"m","max_tokens":32,"messages":[{"role":"assistant","content":[` +
		`{"type":"thinking","thinking":"synth","signature":"` + SyntheticThinkingSignature + `"},` +
		`{"type":"thinking","thinking":"","signature":"` + ReasoningEnvelopePrefix + `opaque.mac"},` +
		`{"type":"thinking","thinking":"real","signature":"real_anthropic_sig"},` +
		`{"type":"text","text":"answer"}]}]}`)
	out, scrubbed, err = ScrubNativeProxyReasoning(NativeMessages, msgWithProxy)
	if err != nil || !scrubbed {
		t.Fatalf("expected scrub on messages: scrubbed=%v err=%v", scrubbed, err)
	}
	if strings.Contains(string(out), SyntheticThinkingSignature) || strings.Contains(string(out), ReasoningEnvelopePrefix) {
		t.Fatalf("proxy signature survived native scrub: %s", out)
	}
	if !strings.Contains(string(out), "real_anthropic_sig") || !strings.Contains(string(out), `"answer"`) {
		t.Fatalf("real signature or text lost: %s", out)
	}

	// Native Responses strips proxy-owned reasoning items.
	respWithProxy := []byte(`{"model":"m","input":[{"type":"reasoning","encrypted_content":"` + ReasoningEnvelopePrefix + `abc.def"},{"type":"message","role":"user","content":"hi"}]}`)
	out, scrubbed, err = ScrubNativeProxyReasoning(NativeResponses, respWithProxy)
	if err != nil || !scrubbed || strings.Contains(string(out), ReasoningEnvelopePrefix) {
		t.Fatalf("responses scrub failed: scrubbed=%v err=%v out=%s", scrubbed, err, out)
	}

	// Native Gemini keeps functionCall intact while removing only the proxy thoughtSignature.
	gemWithProxy := []byte(`{"contents":[{"role":"model","parts":[` +
		`{"thought":true,"text":"proxy","thoughtSignature":"` + ReasoningEnvelopePrefix + `a.b"},` +
		`{"functionCall":{"name":"read","args":{"p":"a"}},"thoughtSignature":"` + ReasoningEnvelopePrefix + `c.d"}]}]}`)
	out, scrubbed, err = ScrubNativeProxyReasoning(NativeGemini, gemWithProxy)
	if err != nil || !scrubbed || strings.Contains(string(out), ReasoningEnvelopePrefix) {
		t.Fatalf("gemini scrub failed: scrubbed=%v err=%v out=%s", scrubbed, err, out)
	}
	var gemDoc struct {
		Contents []struct {
			Parts []map[string]any `json:"parts"`
		} `json:"contents"`
	}
	if err := json.Unmarshal(out, &gemDoc); err != nil {
		t.Fatal(err)
	}
	if len(gemDoc.Contents[0].Parts) != 1 || gemDoc.Contents[0].Parts[0]["functionCall"] == nil {
		t.Fatalf("expected functionCall preserved without thoughtSignature, got %s", out)
	}
}
