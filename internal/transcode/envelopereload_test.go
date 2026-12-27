package transcode

// Fleet-wide keyring reload: the handler pins one snapshot per request.

import (
	"testing"
)

// TestPinReasoningCodecPrefersKeyring proves the mapping's keyring snapshot is
// the source of the pinned codec, with the programmatic codec as fallback.
func TestPinReasoningCodecPrefersKeyring(t *testing.T) {
	fromRing := testEnvelopeCodec(t, "0123456789abcdef0123456789abcdef")
	fallback := testEnvelopeCodec(t, "fedcba9876543210fedcba9876543210")
	keyring := NewEnvelopeKeyring()
	keyring.Store(&EnvelopeKeyringSnapshot{
		Codecs:     map[string]*ReasoningCodec{"provider": fromRing},
		Generation: 1,
	})
	handler := &TranscodeHandler{cfg: HandlerConfig{Mapping: Mapping{
		ReasoningKeyring:     keyring,
		ReasoningProviderKey: "provider",
		ReasoningCodec:       fallback,
	}}}
	if pinned := handler.pinReasoningCodec(); pinned != fromRing {
		t.Fatalf("pinned codec = %p, want the keyring's %p", pinned, fromRing)
	}

	// A provider missing from the snapshot falls back to the mapping codec.
	missing := &TranscodeHandler{cfg: HandlerConfig{Mapping: Mapping{
		ReasoningKeyring: keyring, ReasoningProviderKey: "other", ReasoningCodec: fallback,
	}}}
	if pinned := missing.pinReasoningCodec(); pinned != fallback {
		t.Fatalf("fallback codec = %p, want %p", pinned, fallback)
	}

	// A reload swaps the whole snapshot atomically.
	reloaded := testEnvelopeCodec(t, "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa")
	keyring.Store(&EnvelopeKeyringSnapshot{
		Codecs:     map[string]*ReasoningCodec{"provider": reloaded},
		Generation: 2,
	})
	if pinned := handler.pinReasoningCodec(); pinned != reloaded {
		t.Fatalf("pinned codec after reload = %p, want %p", pinned, reloaded)
	}
}
