package main

import (
	"crypto/hmac"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/base64"
	"encoding/binary"
	"encoding/json"
)

// The signature model: every opaque artifact the simulator issues is
// base64(StdEncoding) of profileID(1) || HMAC-SHA-256(simKey, profile name ||
// canonical binding input). Artifacts a vendor validates on replay (Anthropic
// thinking/compaction signatures, Responses encrypted reasoning and compaction,
// Gemini function-call signatures, Interactions step signatures, chat reasoning
// details) are recomputed and compared on replay, so dropped, reordered,
// mutated, cross-profile, or cross-conversation artifacts are detected exactly
// the way the vendor detects them. Artifacts a vendor does not validate on
// replay (for example Gemini thought/text part signatures) are issued for wire
// fidelity only.

// issueSignature renders one opaque artifact for a profile.
func (s *simulator) issueSignature(profile *profileState, binding []byte) string {
	mac := hmac.New(sha256.New, s.simKey[:])
	mac.Write([]byte(profile.name))
	mac.Write([]byte{0})
	mac.Write(binding)
	raw := make([]byte, 0, 33)
	raw = append(raw, profile.id)
	raw = append(raw, mac.Sum(nil)...)
	return base64.StdEncoding.EncodeToString(raw)
}

// verifySignature reports whether sig is exactly what this profile issued for
// the given binding input.
func (s *simulator) verifySignature(profile *profileState, sig string, binding []byte) bool {
	raw, err := base64.StdEncoding.DecodeString(sig)
	if err != nil || len(raw) != 33 || raw[0] != profile.id {
		return false
	}
	expected := s.issueSignature(profile, binding)
	return subtle.ConstantTimeCompare([]byte(expected), []byte(sig)) == 1
}

// binding assembles a length-prefixed binding input from its parts.
func binding(parts ...[]byte) []byte {
	out := make([]byte, 0, 32)
	for _, part := range parts {
		var length [4]byte
		binary.BigEndian.PutUint32(length[:], uint32(len(part)))
		out = append(out, length[:]...)
		out = append(out, part...)
	}
	return out
}

// canonicalJSON re-encodes a decoded JSON value canonically: object keys are
// sorted (encoding/json marshals maps in key order), array order is preserved,
// and json.Number keeps exact numeric tokens. cache_control members are
// removed at every depth because rolling cache breakpoints move between turns.
func canonicalJSON(v any) []byte {
	out, err := json.Marshal(stripCacheControl(v))
	if err != nil {
		return nil
	}
	return out
}

func stripCacheControl(v any) any {
	switch value := v.(type) {
	case map[string]any:
		for key, member := range value {
			if key == "cache_control" {
				delete(value, key)
				continue
			}
			value[key] = stripCacheControl(member)
		}
		return value
	case []any:
		for i := range value {
			value[i] = stripCacheControl(value[i])
		}
		return value
	default:
		return v
	}
}

// digestOf hashes one raw JSON document's canonical form.
func digestOf(raw json.RawMessage) [32]byte {
	var v any
	dec := json.NewDecoder(bytesReader(raw))
	dec.UseNumber()
	if err := dec.Decode(&v); err != nil {
		return sha256.Sum256(raw)
	}
	return sha256.Sum256(canonicalJSON(v))
}
