package transcode

import (
	"sync/atomic"
)

// EnvelopeKeyringSnapshot is one immutable, fleet-wide envelope key state: the
// codec of every provider. A reload builds a whole new snapshot and swaps it in
// once, so every provider flips together and no request ever sees a
// half-updated key graph.
type EnvelopeKeyringSnapshot struct {
	// Codecs maps an effective provider name to its codec. A provider with
	// envelopes disabled maps to nil.
	Codecs map[string]*ReasoningCodec
	// Generation counts published snapshots, starting at 1.
	Generation uint64
}

// EnvelopeKeyring is the process-wide, atomically swapped key state.
type EnvelopeKeyring struct {
	current atomic.Pointer[EnvelopeKeyringSnapshot]
}

// NewEnvelopeKeyring returns an empty keyring.
func NewEnvelopeKeyring() *EnvelopeKeyring { return &EnvelopeKeyring{} }

// Load returns the current snapshot, or nil before the first store.
func (k *EnvelopeKeyring) Load() *EnvelopeKeyringSnapshot {
	if k == nil {
		return nil
	}
	return k.current.Load()
}

// Store publishes a snapshot atomically.
func (k *EnvelopeKeyring) Store(snapshot *EnvelopeKeyringSnapshot) {
	if k == nil {
		return
	}
	k.current.Store(snapshot)
}

// Codec returns the provider's pinned codec from the current snapshot, or nil.
func (k *EnvelopeKeyring) Codec(provider string) *ReasoningCodec {
	snapshot := k.Load()
	if snapshot == nil {
		return nil
	}
	return snapshot.Codecs[provider]
}

// WithSiblingKeys returns a copy of c that recognizes exactly the identifiers
// of siblingKeys as foreign, so an ephemeral codec that outlives a reload
// follows the reloaded keys of its sibling providers. c is not mutated.
func (c *ReasoningCodec) WithSiblingKeys(siblingKeys ...[]byte) *ReasoningCodec {
	if c == nil {
		return nil
	}
	out := *c
	out.siblingKids = newReasoningCodecFromRing(&c.keyring, siblingKeys).siblingKids
	return &out
}
