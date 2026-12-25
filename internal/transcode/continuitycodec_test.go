package transcode

// The continuity codec must round-trip every CanonicalPart type, and the
// continuity record must be authenticated ciphertext.

import (
	"context"
	"encoding/json"
	"reflect"
	"testing"
	"time"
)

// continuitySampleTurns is one turn carrying every part type.
func continuitySampleTurns() []CanonicalTurn {
	return []CanonicalTurn{
		{Role: CanonicalSystem, Parts: []CanonicalPart{CanonicalText{Text: "system prompt"}}},
		{Role: CanonicalUser, Parts: []CanonicalPart{
			CanonicalText{Text: "hi"},
			CanonicalImage{MediaType: "image/png", URL: "https://example.test/x.png", Detail: "high"},
			CanonicalDocument{MediaType: "application/pdf", Base64: "JVBERi0=", Filename: "doc.pdf"},
			CanonicalDocument{MediaType: "text/plain", FileID: "file-1"},
		}},
		{Role: CanonicalAssistant, Parts: []CanonicalPart{
			CanonicalThinkingPart{Text: "shown", Signature: SyntheticThinkingSignature},
			CanonicalRefusal{Text: "no"},
			CanonicalFunctionCall{
				ItemID: "fc_1", CallID: "call_1", Name: "lookup", Namespace: "ns",
				Arguments: json.RawMessage(`{"a":1}`), ThoughtSignature: "sig",
			},
			CanonicalFunctionResult{CallID: "call_1", IsError: true, Parts: []CanonicalPart{
				CanonicalText{Text: "result"},
				CanonicalImage{MediaType: "image/png", Base64: "iVBORw0KGgo="},
			}},
			CanonicalReasoning{Kind: reasoningAnthropicBlock, Data: []byte(`{"type":"thinking"}`)},
			// The replay form the continuity store records: an opaque token.
			CanonicalReasoning{Token: "YWNzLWVudmVsb3Bl"},
		}},
		{Role: CanonicalDeveloper, Parts: []CanonicalPart{CanonicalText{Text: ""}}},
		{Role: CanonicalAssistant, Phase: Optional[string]{Value: "commentary", Set: true}, Parts: []CanonicalPart{CanonicalText{Text: "phase"}}},
		{Role: CanonicalAssistant, Phase: Optional[string]{Set: true}, Parts: []CanonicalPart{CanonicalText{Text: "empty phase"}}},
	}
}

// TestContinuityCodecRoundTripsEveryPart proves the tagged union is lossless.
func TestContinuityCodecRoundTripsEveryPart(t *testing.T) {
	want := continuitySampleTurns()
	encoded, err := EncodeContinuityTurns(want, 2)
	if err != nil {
		t.Fatal(err)
	}
	got, depth, err := DecodeContinuityTurns(encoded)
	if err != nil {
		t.Fatal(err)
	}
	if depth != 2 {
		t.Fatalf("depth = %d, want 2", depth)
	}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("round trip changed the chain:\n got %#v\nwant %#v", got, want)
	}
}

// TestContinuityCodecRefusesUnknownShape proves a foreign document is refused.
func TestContinuityCodecRefusesUnknownShape(t *testing.T) {
	for name, document := range map[string]string{
		"unknown version": `{"version":2,"turns":[]}`,
		"unknown type":    `{"version":1,"turns":[{"role":"user","parts":[{"type":"bogus"}]}]}`,
		"not json":        `nope`,
	} {
		if _, _, err := DecodeContinuityTurns([]byte(document)); err == nil {
			t.Errorf("%s accepted: %s", name, document)
		}
	}
}

// TestContinuityRecordSeal proves the continuity record is authenticated
// ciphertext: it never stores the plaintext, it opens back, and tampering or a
// foreign key fails closed.
func TestContinuityRecordSeal(t *testing.T) {
	ring, err := NewEnvelopeKeys([]byte("0123456789abcdef0123456789abcdef"))
	if err != nil {
		t.Fatal(err)
	}
	plaintext := []byte(`{"version":1,"turns":[]}`)
	stored, err := ring.SealContinuity(plaintext)
	if err != nil {
		t.Fatal(err)
	}
	if len(stored) <= continuityRecordHeader || string(stored) == string(plaintext) {
		t.Fatalf("stored record = %x, want ciphertext", stored)
	}
	opened, err := ring.OpenContinuity(stored)
	if err != nil {
		t.Fatal(err)
	}
	if string(opened) != string(plaintext) {
		t.Fatalf("opened = %q, want %q", opened, plaintext)
	}
	tampered := append([]byte(nil), stored...)
	tampered[len(tampered)-1] ^= 1
	if _, err := ring.OpenContinuity(tampered); err == nil {
		t.Fatal("a tampered record opened")
	}
	foreign, err := NewEnvelopeKeys([]byte("fedcba9876543210fedcba9876543210"))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := foreign.OpenContinuity(stored); err == nil {
		t.Fatal("a foreign keyring opened the record")
	}
	// Two seals of one document differ: the nonce is fresh.
	again, err := ring.SealContinuity(plaintext)
	if err != nil {
		t.Fatal(err)
	}
	if string(again) == string(stored) {
		t.Fatal("two seals are identical: the nonce is not fresh")
	}
}

// TestContinuityRedisBackendAcrossReplicas proves the shared-store continuity
// path: one replica's recorded chain resolves on another, scope digests still
// isolate tenants, and the stored record is ciphertext.
func TestContinuityRedisBackendAcrossReplicas(t *testing.T) {
	shared := NewMemoryReferenceStore(MemoryReferenceConfig{})
	codec := testEnvelopeCodec(t, "0123456789abcdef0123456789abcdef")
	ring := codec.EnvelopeKeys()
	newReplica := func() *ContinuityStore {
		replica := NewContinuityStore(ContinuityConfig{})
		replica.EnableRedis(shared, time.Hour)
		return replica
	}
	replicaA, replicaB := newReplica(), newReplica()
	// The shared backend must derive the same scope digest on every replica.
	handlerA := &TranscodeHandler{cfg: HandlerConfig{Continuity: replicaA, ContinuityKey: "route"}, accountDomain: "account"}
	handlerB := &TranscodeHandler{cfg: HandlerConfig{Continuity: replicaB, ContinuityKey: "route"}, accountDomain: "account"}
	keyA := handlerA.continuityMappingKey("jwt:iss\x00alice", handlerA.accountDomain, ring)
	keyB := handlerB.continuityMappingKey("jwt:iss\x00alice", handlerB.accountDomain, ring)
	if keyA != keyB {
		t.Fatalf("replicas derived different mapping keys: %q vs %q", keyA, keyB)
	}
	turns := []CanonicalTurn{{Role: CanonicalUser, Parts: []CanonicalPart{CanonicalText{Text: "secret-history"}}}}
	replicaA.Record(context.Background(), ring, keyA, "resp_1", turns, 0, false)

	resolved, _, ok, _ := replicaB.Resolve(context.Background(), ring, keyB, "resp_1")
	if !ok || len(resolved) != 1 {
		t.Fatalf("replica B resolved %d turns, %v; want the recorded chain", len(resolved), ok)
	}
	foreignKey := handlerB.continuityMappingKey("jwt:iss\x00bob", handlerB.accountDomain, ring)
	if _, _, ok, _ := replicaB.Resolve(context.Background(), ring, foreignKey, "resp_1"); ok {
		t.Fatal("another principal resolved the chain")
	}
	// Rotation may occur after request decode but before response retention.
	// The in-flight exchange retains its original ring for both derivation
	// and sealing, and a replica with that ring can still open the chain.
	next := testEnvelopeCodec(t, "fedcba9876543210fedcba9876543210").EnvelopeKeys()
	nextKey := handlerA.continuityMappingKey("jwt:iss\x00alice", handlerA.accountDomain, next)
	replicaA.Record(context.Background(), ring, keyA, "resp_inflight", turns, 0, false)
	if _, _, ok, _ := replicaB.Resolve(context.Background(), ring, keyB, "resp_inflight"); !ok {
		t.Fatal("an in-flight exchange lost continuity across rotation")
	}
	if _, _, ok, _ := replicaB.Resolve(context.Background(), next, nextKey, "resp_inflight"); ok {
		t.Fatal("a different sealing namespace opened the previous chain")
	}
	for _, entry := range shared.entries {
		if string(entry.data) == "" || containsBytes(entry.data, []byte("secret-history")) {
			t.Fatalf("the shared store holds plaintext: %q", entry.data)
		}
	}
}

// containsBytes reports whether haystack contains needle.
func containsBytes(haystack, needle []byte) bool {
	for i := 0; i+len(needle) <= len(haystack); i++ {
		if string(haystack[i:i+len(needle)]) == string(needle) {
			return true
		}
	}
	return false
}
