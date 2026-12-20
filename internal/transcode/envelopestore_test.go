package transcode

// Reference transport: the bounded in-process store and the codec's
// reference/hybrid/single-use behaviour, including the authorize-then-delete
// order that protects another tenant's entry.

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"
)

// referenceCodec builds a codec in the given mode over store.
func referenceCodec(t *testing.T, store ReasoningReferenceStore, mode string) *ReasoningCodec {
	t.Helper()
	codec := testEnvelopeCodec(t, strings.Repeat("k", 32))
	codec.Mode = mode
	codec.Store = store
	codec.StoreTTL = time.Hour
	codec.SpillBytes = 256
	return codec
}

// TestMemoryReferenceStore proves the in-process store's bounds, TTL,
// compare-and-delete, and zeroization.
func TestMemoryReferenceStore(t *testing.T) {
	store := NewMemoryReferenceStore(MemoryReferenceConfig{Capacity: 2, MaxBytes: 1 << 20, TTL: time.Hour})
	ctx := context.Background()
	if err := store.Put(ctx, "a", []byte("alpha"), 0); err != nil {
		t.Fatal(err)
	}
	if got, ok, err := store.Get(ctx, "a"); err != nil || !ok || string(got) != "alpha" {
		t.Fatalf("get = %q, %v, %v", got, ok, err)
	}
	// A wrong expected value neither deletes nor reports success.
	if deleted, err := store.CompareAndDelete(ctx, "a", []byte("other")); err != nil || deleted {
		t.Fatalf("compare-and-delete with a wrong value = %v, %v", deleted, err)
	}
	if _, ok, _ := store.Get(ctx, "a"); !ok {
		t.Fatal("a failed compare-and-delete removed the entry")
	}
	// Get hands out an independent copy: a caller mutating it cannot corrupt
	// the store, and a concurrent delete cannot zeroize data under a reader.
	observed, _, _ := store.Get(ctx, "a")
	observed[0] = 'z'
	if got, _, _ := store.Get(ctx, "a"); string(got) != "alpha" {
		t.Fatalf("the store changed through a returned value: %q", got)
	}
	// The successful delete zeroizes the store's own buffer.
	internal := store.entries["a"].data
	if deleted, err := store.CompareAndDelete(ctx, "a", []byte("alpha")); err != nil || !deleted {
		t.Fatalf("compare-and-delete = %v, %v", deleted, err)
	}
	for _, b := range internal {
		if b != 0 {
			t.Fatalf("deleted entry was not zeroized: %x", internal)
		}
	}
	if _, ok, _ := store.Get(ctx, "a"); ok {
		t.Fatal("the entry survived its delete")
	}

	// Capacity evicts oldest-first.
	_ = store.Put(ctx, "b", []byte("b"), 0)
	_ = store.Put(ctx, "c", []byte("c"), 0)
	_ = store.Put(ctx, "d", []byte("d"), 0)
	if _, ok, _ := store.Get(ctx, "b"); ok {
		t.Fatal("the oldest entry was not evicted")
	}
	if stats := store.Stats(); stats.Entries != 2 || stats.Evictions != 1 {
		t.Fatalf("stats = %+v, want 2 entries after 1 eviction", stats)
	}

	// TTL expiry is a clean miss.
	expiring := NewMemoryReferenceStore(MemoryReferenceConfig{TTL: time.Millisecond})
	_ = expiring.Put(ctx, "e", []byte("e"), time.Millisecond)
	time.Sleep(5 * time.Millisecond)
	if _, ok, err := expiring.Get(ctx, "e"); ok || err != nil {
		t.Fatalf("expired get = %v, %v", ok, err)
	}

	// Close drops everything.
	_ = store.Close()
	if stats := store.Stats(); stats.Entries != 0 {
		t.Fatalf("stats after close = %+v", stats)
	}
}

// TestEnvelopeReferenceRoundTrip proves reference mode seals a 96-char handle,
// stores no plaintext, and restores the artifact bit-exactly.
func TestEnvelopeReferenceTransportRoundTrip(t *testing.T) {
	scope := testEnvelopeScope()
	store := NewMemoryReferenceStore(MemoryReferenceConfig{})
	codec := referenceCodec(t, store, EnvelopeModeReference)
	token, _ := sealArtifact(t, codec, scope, reasoningAnthropicBlock, familyArtifact(reasoningAnthropicBlock))
	if len(token) != 96 || !strings.HasPrefix(token, EnvelopeEncodedFamily) {
		t.Fatalf("reference token = %q (%d bytes), want a 96-char handle", token, len(token))
	}
	if class := ClassifyEnvelope(token, 0); class != EnvelopeReference {
		t.Fatalf("class = %s, want reference", class)
	}
	stats := store.Stats()
	if stats.Entries != 1 || stats.Bytes == 0 {
		t.Fatalf("store stats = %+v, want one record", stats)
	}
	// The stored record is ciphertext: the artifact never appears in it.
	for _, key := range []string{"kept", "opaque"} {
		if strings.Contains(string(codec.Store.(*MemoryReferenceStore).mustEntry(t, 0)), key) {
			t.Fatalf("the store holds plaintext %q", key)
		}
	}
	family, data, err := openArtifact(t, codec, scope, token)
	if err != nil {
		t.Fatal(err)
	}
	if family != reasoningAnthropicBlock || !strings.Contains(string(data), "kept") {
		t.Fatalf("restored = %q %q", family, data)
	}
}

// TestEnvelopeHybridSpill proves the hybrid threshold: small artifacts stay
// inline, large ones become references.
func TestEnvelopeHybridSpill(t *testing.T) {
	scope := testEnvelopeScope()
	store := NewMemoryReferenceStore(MemoryReferenceConfig{})
	codec := referenceCodec(t, store, EnvelopeModeHybrid)
	small, _ := sealArtifact(t, codec, scope, reasoningAnthropicBlock, familyArtifact(reasoningAnthropicBlock))
	if ClassifyEnvelope(small, 0) != EnvelopeCurrent {
		t.Fatalf("small artifact was not sealed inline: %s", ClassifyEnvelope(small, 0))
	}
	codec.SpillBytes = 32
	large, _ := sealArtifact(t, codec, scope, reasoningAnthropicBlock, familyArtifact(reasoningAnthropicBlock))
	if ClassifyEnvelope(large, 0) != EnvelopeReference {
		t.Fatalf("large artifact was not spilled to a reference: %s", ClassifyEnvelope(large, 0))
	}
	if _, _, err := openArtifact(t, codec, scope, large); err != nil {
		t.Fatalf("spilled artifact did not restore: %v", err)
	}
}

// TestEnvelopeReferenceSingleUse proves single-use deletes only after an
// authorized open: a foreign scope cannot destroy the entry.
func TestEnvelopeReferenceSingleUse(t *testing.T) {
	scope := testEnvelopeScope()
	store := NewMemoryReferenceStore(MemoryReferenceConfig{})
	codec := referenceCodec(t, store, EnvelopeModeReference)
	codec.SingleUse = true
	token, _ := sealArtifact(t, codec, scope, reasoningAnthropicBlock, familyArtifact(reasoningAnthropicBlock))

	foreign := scope
	foreign.Principal = "user-b"
	if _, _, err := openArtifact(t, codec, foreign, token); !errors.Is(err, errEnvelopePrincipalMismatch) {
		t.Fatalf("foreign open err = %v, want principal mismatch", err)
	}
	if stats := store.Stats(); stats.Entries != 1 {
		t.Fatalf("a foreign open consumed the entry: %+v", stats)
	}
	if _, _, err := openArtifact(t, codec, scope, token); err != nil {
		t.Fatalf("authorized open: %v", err)
	}
	if _, _, err := openArtifact(t, codec, scope, token); !errors.Is(err, errEnvelopeReferenceMissing) {
		t.Fatalf("second open err = %v, want reference_missing", err)
	}
}

// failingReferenceStore fails every operation.
type failingReferenceStore struct{}

func (failingReferenceStore) Put(context.Context, string, []byte, time.Duration) error {
	return errors.New("connection refused")
}
func (failingReferenceStore) Get(context.Context, string) ([]byte, bool, error) {
	return nil, false, errors.New("connection refused")
}
func (failingReferenceStore) CompareAndDelete(context.Context, string, []byte) (bool, error) {
	return false, errors.New("connection refused")
}
func (failingReferenceStore) Stats() ReferenceStoreStats { return ReferenceStoreStats{} }
func (failingReferenceStore) Close() error               { return nil }

// TestEnvelopeReferenceStoreErrors proves a store failure is its own loss
// reason, on seal (never a silent inline fallback) and on open.
func TestEnvelopeReferenceStoreErrors(t *testing.T) {
	scope := testEnvelopeScope()
	codec := referenceCodec(t, failingReferenceStore{}, EnvelopeModeReference)
	observer := &captureEnvelopeObserver{}
	context := &ExchangeContext{ReasoningCodec: codec, ReasoningExchangeScope: scope, envelopeObserver: observer}
	if token, ok := context.sealReasoning(reasoningAnthropicBlock, familyArtifact(reasoningAnthropicBlock)); ok || token != "" {
		t.Fatalf("seal with a failing store = %q, %v; want a loss", token, ok)
	}
	reasons := observer.missReasons()
	if len(reasons) != 1 || reasons[0] != EnvelopeReasonReferenceStore {
		t.Fatalf("seal miss reasons = %v, want [%s]", reasons, EnvelopeReasonReferenceStore)
	}

	// A working store seals; then the failing store cannot open it.
	memory := NewMemoryReferenceStore(MemoryReferenceConfig{})
	working := referenceCodec(t, memory, EnvelopeModeReference)
	token, _ := sealArtifact(t, working, scope, reasoningAnthropicBlock, familyArtifact(reasoningAnthropicBlock))
	broken := referenceCodec(t, failingReferenceStore{}, EnvelopeModeReference)
	if _, _, err := openArtifact(t, broken, scope, token); !errors.Is(err, errEnvelopeStore) {
		t.Fatalf("open with a failing store err = %v, want the store error", err)
	}
}

// TestEnvelopeReferenceTamperAndMissing proves a tampered stored value fails
// closed and an absent one is a clean miss.
func TestEnvelopeReferenceTamperAndMissing(t *testing.T) {
	scope := testEnvelopeScope()
	store := NewMemoryReferenceStore(MemoryReferenceConfig{})
	codec := referenceCodec(t, store, EnvelopeModeReference)
	token, _ := sealArtifact(t, codec, scope, reasoningAnthropicBlock, familyArtifact(reasoningAnthropicBlock))

	stored := store.mustEntry(t, 0)
	stored[len(stored)-1] ^= 1
	store.overwrite(t, stored)
	if _, _, err := openArtifact(t, codec, scope, token); !errors.Is(err, errEnvelopeMACMismatch) {
		t.Fatalf("tampered open err = %v, want mac mismatch", err)
	}

	_ = store.Close()
	if _, _, err := openArtifact(t, codec, scope, token); !errors.Is(err, errEnvelopeReferenceMissing) {
		t.Fatalf("missing open err = %v, want reference_missing", err)
	}
}

// mustEntry returns the only stored value (tests use a single-record store).
func (s *MemoryReferenceStore) mustEntry(t *testing.T, _ int) []byte {
	t.Helper()
	for _, entry := range s.entries {
		return entry.data
	}
	t.Fatal("the store holds no entry")
	return nil
}

// overwrite replaces the only stored value.
func (s *MemoryReferenceStore) overwrite(t *testing.T, value []byte) {
	t.Helper()
	for key := range s.entries {
		s.entries[key].data = append([]byte(nil), value...)
		return
	}
	t.Fatal("the store holds no entry")
}

func TestMemoryReferenceStoreReplacementRefreshesEvictionOrder(t *testing.T) {
	store := NewMemoryReferenceStore(MemoryReferenceConfig{Capacity: 2, MaxBytes: 8})
	ctx := context.Background()
	for _, key := range []string{"a", "b", "a"} {
		if err := store.Put(ctx, key, []byte(key), 0); err != nil {
			t.Fatal(err)
		}
	}
	if err := store.Put(ctx, "a", []byte("oversized"), 0); err == nil {
		t.Fatal("oversized replacement accepted")
	}
	if err := store.Put(ctx, "c", []byte("c"), 0); err != nil {
		t.Fatal(err)
	}
	if value, ok, err := store.Get(ctx, "a"); err != nil || !ok || string(value) != "a" {
		t.Fatalf("replacement lost: %q, %v, %v", value, ok, err)
	}
	if _, ok, err := store.Get(ctx, "b"); err != nil || ok {
		t.Fatalf("oldest retained: %v, %v", ok, err)
	}
}
