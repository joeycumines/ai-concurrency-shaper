package transcode

import (
	"crypto/aes"
	"crypto/cipher"
	"crypto/hkdf"
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"errors"
	"fmt"
	"io"
	"math/bits"
	"strings"
)

// EnvelopeFamily is the immutable 12-byte family prefix every envelope starts
// with. It is 3-byte aligned and pure alphanumeric in base64, so every RFC
// 4648 variant - and a protobuf bytes field's decode and re-encode - preserves
// it unconditionally.
const EnvelopeFamily = "acs-envelope"

// EnvelopeVersion is the sole supported wire version.
const EnvelopeVersion byte = 0x02

// EnvelopeEncodedFamily is the exact 16-character base64 of EnvelopeFamily.
var EnvelopeEncodedFamily = base64.StdEncoding.EncodeToString([]byte(EnvelopeFamily))

// Outer flags. Padding and prefix binding live in the encrypted inner flags so
// the shared inner grammar self-describes them.
const (
	EnvelopeFlagEphemeral byte = 0x01 // an unauthenticated hint until the outer MAC passes
	EnvelopeFlagReference byte = 0x04
	EnvelopeFlagReserved  byte = 0x02 | 0x08 | 0xf0
)

// Inner flags.
const (
	InnerFlagPrefixBound byte = 0x01
	InnerFlagPadded      byte = 0x02
	InnerFlagReserved    byte = 0xfc
)

// Exact sizes of the v2 grammar.
const (
	EnvelopeKeyIDSize    = 8
	EnvelopeScopeTagSize = 16
	EnvelopeNonceSize    = 24
	EnvelopeMACSize      = 32
	EnvelopeHandleSize   = 16

	// EnvelopeInlineHeaderSize is family(12) | ver(1) | flags(1) | kid(8) |
	// nonce(24) | mac(32).
	EnvelopeInlineHeaderSize = len(EnvelopeFamily) + 2 + EnvelopeKeyIDSize + EnvelopeNonceSize + EnvelopeMACSize
	// EnvelopeReferenceSize is family(12) | ver(1) | flags(1) | kid(8) |
	// handle(16) | mac(32).
	EnvelopeReferenceSize = len(EnvelopeFamily) + 2 + EnvelopeKeyIDSize + EnvelopeHandleSize + EnvelopeMACSize
	// EnvelopeInnerHeaderSize is the minimum inner header: three 16-byte scope
	// tags, issuedAt(8), innerFlags(1) and recordCount(1).
	EnvelopeInnerHeaderSize = 3*EnvelopeScopeTagSize + 8 + 1 + 1
	// EnvelopeMinRecordSize is kind(1) | anchorLen(2) | fieldCount(1) |
	// fieldID(1) | encTag(1) | dataLen(4).
	EnvelopeMinRecordSize = 1 + 2 + 1 + 1 + 1 + 4
	// EnvelopeFramingOverhead is the fixed overhead before records: the outer
	// header plus the minimum inner header.
	EnvelopeFramingOverhead = EnvelopeInlineHeaderSize + EnvelopeInnerHeaderSize
	// EnvelopeMinInlineDecoded is the absolute minimum decoded inline envelope.
	EnvelopeMinInlineDecoded = EnvelopeFramingOverhead + EnvelopeMinRecordSize

	// EnvelopeMaxAnchorBytes and EnvelopeMaxFieldsPerRecord bound one record.
	EnvelopeMaxAnchorBytes     = 16384
	EnvelopeMaxFieldsPerRecord = 16
	// EnvelopeMaxRecordsPerEnvelope bounds one bundle.
	EnvelopeMaxRecordsPerEnvelope = 32
)

// DefaultMaxEnvelopeArtifactBytes is the default bound on one envelope's
// decoded field payloads.
const DefaultMaxEnvelopeArtifactBytes = 1 << 20

// HKDF domain-separation labels.
const (
	envelopeSaltLabel            = "acs-envelope-v2-salt"
	envelopeKidLabel             = "acs-envelope-v2-kid"
	envelopeScopeLabel           = "acs-envelope-v2-scope"
	envelopeRefMacLabel          = "acs-envelope-v2-ref-mac"
	envelopeRefStoreLabel        = "acs-envelope-v2-ref-store"
	envelopeMessageLabel         = "acs-envelope-v2-msg\x00"
	envelopeReferenceRecordLabel = "acs-envelope-v2-ref-rec\x00"
	envelopeContinuityLabel      = "acs-envelope-v2-cont\x00"
)

// envelopeKey is one master key's derived subkeys. The raw master is never
// retained after derivation.
type envelopeKey struct {
	kid         [8]byte
	prk         []byte
	scopeKey    []byte
	refMacKey   []byte
	refStoreKey []byte
}

// expandEnvelopeSubkey derives one subkey from the extracted PRK.
func expandEnvelopeSubkey(prk []byte, label string, size int) ([]byte, error) {
	out, err := hkdf.Expand(sha256.New, prk, label, size)
	if err != nil {
		return nil, fmt.Errorf("derive envelope subkey %q: %w", label, err)
	}
	return out, nil
}

// newEnvelopeKey derives every subkey of one master key, then clears the master.
func newEnvelopeKey(master []byte) (envelopeKey, error) {
	var k envelopeKey
	// Derive from an owned copy: clearing the caller's slice would corrupt
	// key material reused across codec constructions (sibling keys, multiple
	// providers). The clear is best-effort hygiene only: Go cannot guarantee
	// erasure across GC copies, stack slots, or registers.
	owned := append([]byte(nil), master...)
	prk, err := hkdf.Extract(sha256.New, owned, []byte(envelopeSaltLabel))
	clear(owned)
	if err != nil {
		return k, fmt.Errorf("extract envelope key: %w", err)
	}
	k.prk = prk
	kid, err := expandEnvelopeSubkey(prk, envelopeKidLabel, EnvelopeKeyIDSize)
	if err != nil {
		return k, err
	}
	copy(k.kid[:], kid)
	if k.scopeKey, err = expandEnvelopeSubkey(prk, envelopeScopeLabel, 32); err != nil {
		return k, err
	}
	if k.refMacKey, err = expandEnvelopeSubkey(prk, envelopeRefMacLabel, 32); err != nil {
		return k, err
	}
	if k.refStoreKey, err = expandEnvelopeSubkey(prk, envelopeRefStoreLabel, 32); err != nil {
		return k, err
	}
	return k, nil
}

// messageKeys derives the per-message encryption and MAC keys. The nonce makes
// every message's AES-CTR counter range independent of every other message's.
func (k *envelopeKey) messageKeys(version, flags byte, nonce []byte) (encKey, macKey []byte, err error) {
	info := envelopeMessageLabel + string([]byte{version, flags}) + string(k.kid[:]) + string(nonce)
	derived, err := hkdf.Expand(sha256.New, k.prk, info, 64)
	if err != nil {
		return nil, nil, fmt.Errorf("derive per-message envelope keys: %w", err)
	}
	return derived[:32], derived[32:], nil
}

// EnvelopeKeys holds every configured key. It seals with the first and
// verifies with all of them, so a rotating conversation keeps working.
type EnvelopeKeys struct {
	keys []envelopeKey
	// ephemeral marks process-scoped keys that no other process shares.
	ephemeral bool
}

// EnvelopeKeyID returns the 64-bit identifier one master key derives, for
// startup collision checks across configuration scopes.
func EnvelopeKeyID(master []byte) ([8]byte, error) {
	key, err := newEnvelopeKey(master)
	return key.kid, err
}

// NewEnvelopeKeys derives a keyring from at least one non-empty master key.
// Identical keys deduplicate; two distinct keys that collide on the truncated
// 64-bit identifier are refused, because an envelope could not name one
// unambiguously.
func NewEnvelopeKeys(masters ...[]byte) (*EnvelopeKeys, error) {
	if len(masters) == 0 {
		return nil, errors.New("an envelope keyring needs a key")
	}
	ring := &EnvelopeKeys{}
	for _, master := range masters {
		if len(master) == 0 {
			return nil, errors.New("an envelope key is empty")
		}
		key, err := newEnvelopeKey(master)
		if err != nil {
			return nil, err
		}
		duplicate := false
		for i := range ring.keys {
			if ring.keys[i].kid != key.kid {
				continue
			}
			if !hmac.Equal(ring.keys[i].prk, key.prk) {
				return nil, fmt.Errorf("two distinct envelope keys collide on the 64-bit key identifier %x", key.kid)
			}
			duplicate = true
			break
		}
		if !duplicate {
			ring.keys = append(ring.keys, key)
		}
	}
	return ring, nil
}

// NewEphemeralEnvelopeKeys derives a keyring from one fresh random key. The
// key exists only in this process: zero disk writes, zero environment reads,
// and it works under a read-only root filesystem.
func NewEphemeralEnvelopeKeys() (*EnvelopeKeys, error) {
	key := make([]byte, 32)
	if _, err := io.ReadFull(rand.Reader, key); err != nil {
		return nil, fmt.Errorf("generate an ephemeral envelope key: %w", err)
	}
	ring, err := NewEnvelopeKeys(key)
	if err != nil {
		return nil, err
	}
	ring.ephemeral = true
	return ring, nil
}

// Ephemeral reports whether the ring's keys are process-scoped.
func (r *EnvelopeKeys) Ephemeral() bool { return r != nil && r.ephemeral }

// KeyCount returns the number of distinct keys in the ring.
func (r *EnvelopeKeys) KeyCount() int {
	if r == nil {
		return 0
	}
	return len(r.keys)
}

// SealingKeyID returns the identifier the ring seals under.
func (r *EnvelopeKeys) SealingKeyID() [8]byte {
	if r == nil || len(r.keys) == 0 {
		return [8]byte{}
	}
	return r.keys[0].kid
}

// SealInline seals one inner plaintext into a padded-base64 v2 inline
// envelope. extraFlags carries the caller's outer flags (ephemeral).
func (r *EnvelopeKeys) SealInline(plaintext []byte, extraFlags byte) (string, error) {
	if r == nil || len(r.keys) == 0 {
		return "", errors.New("no envelope key to seal with")
	}
	key := &r.keys[0]
	flags := extraFlags &^ EnvelopeFlagReference
	if r.ephemeral {
		flags |= EnvelopeFlagEphemeral
	}
	if flags&EnvelopeFlagReserved != 0 {
		return "", fmt.Errorf("reserved envelope flag bits set: %#x", flags)
	}
	raw := make([]byte, EnvelopeInlineHeaderSize+len(plaintext))
	copy(raw, EnvelopeFamily)
	raw[len(EnvelopeFamily)] = EnvelopeVersion
	raw[len(EnvelopeFamily)+1] = flags
	copy(raw[len(EnvelopeFamily)+2:], key.kid[:])
	nonce := raw[len(EnvelopeFamily)+2+EnvelopeKeyIDSize : len(EnvelopeFamily)+2+EnvelopeKeyIDSize+EnvelopeNonceSize]
	if _, err := io.ReadFull(rand.Reader, nonce); err != nil {
		return "", fmt.Errorf("generate an envelope nonce: %w", err)
	}
	encKey, macKey, err := key.messageKeys(EnvelopeVersion, flags, nonce)
	if err != nil {
		return "", err
	}
	defer clear(encKey)
	defer clear(macKey)
	block, err := aes.NewCipher(encKey)
	if err != nil {
		return "", fmt.Errorf("envelope cipher: %w", err)
	}
	ciphertext := raw[EnvelopeInlineHeaderSize:]
	cipher.NewCTR(block, make([]byte, aes.BlockSize)).XORKeyStream(ciphertext, plaintext)

	mac := hmac.New(sha256.New, macKey)
	mac.Write(raw[:EnvelopeInlineHeaderSize-EnvelopeMACSize])
	mac.Write(ciphertext)
	copy(raw[EnvelopeInlineHeaderSize-EnvelopeMACSize:EnvelopeInlineHeaderSize], mac.Sum(nil))
	return base64.StdEncoding.EncodeToString(raw), nil
}

// envelopeError is one typed open failure.
type envelopeError struct {
	reason string
	msg    string
}

func (e *envelopeError) Error() string { return e.msg }

// Envelope open failure reasons (closed set, used by the metrics labels).
const (
	EnvelopeReasonMalformed          = "malformed"
	EnvelopeReasonMACMismatch        = "mac_mismatch"
	EnvelopeReasonUnknownExplicitKey = "unknown_explicit_key"
	EnvelopeReasonUnsupportedVersion = "unsupported_version"
	EnvelopeReasonInvalidKind        = "invalid_kind"
	EnvelopeReasonLimitExceeded      = "limit_exceeded"
	EnvelopeReasonExpired            = "expired"
	EnvelopeReasonPrefixMismatch     = "prefix_mismatch"
	EnvelopeReasonPrincipalMismatch  = "principal_mismatch"
	EnvelopeReasonReferenceMissing   = "reference_missing"
	EnvelopeReasonReferenceStore     = "reference_store_error"
	EnvelopeReasonAccountMismatch    = "account_mismatch"
	EnvelopeReasonTargetMismatch     = "target_mismatch"
)

var (
	errEnvelopeMalformed          = &envelopeError{reason: EnvelopeReasonMalformed, msg: "malformed envelope"}
	errEnvelopeMACMismatch        = &envelopeError{reason: EnvelopeReasonMACMismatch, msg: "envelope authentication failed"}
	errEnvelopeUnknownKey         = &envelopeError{reason: EnvelopeReasonUnknownExplicitKey, msg: "the envelope names a key this process does not hold"}
	errEnvelopeUnsupportedVersion = &envelopeError{reason: EnvelopeReasonUnsupportedVersion, msg: "unsupported envelope version"}
	errEnvelopeInvalidKind        = &envelopeError{reason: EnvelopeReasonInvalidKind, msg: "the envelope carries an unregistered record kind"}
	errEnvelopeLimitExceeded      = &envelopeError{reason: EnvelopeReasonLimitExceeded, msg: "the envelope exceeds a configured limit"}
	errEnvelopeExpired            = &envelopeError{reason: EnvelopeReasonExpired, msg: "the envelope is outside its validity window"}
	errEnvelopePrefixMismatch     = &envelopeError{reason: EnvelopeReasonPrefixMismatch, msg: "the envelope is bound to different preceding history"}
	errEnvelopePrincipalMismatch  = &envelopeError{reason: EnvelopeReasonPrincipalMismatch, msg: "the envelope belongs to a different principal"}
	errEnvelopeReferenceMissing   = &envelopeError{reason: EnvelopeReasonReferenceMissing, msg: "the reference record is not in the store"}
	errEnvelopeStore              = &envelopeError{reason: EnvelopeReasonReferenceStore, msg: "the reference store is unavailable"}
	errEnvelopeAccountMismatch    = &envelopeError{reason: EnvelopeReasonAccountMismatch, msg: "the envelope belongs to a different upstream account"}
	errEnvelopeTargetMismatch     = &envelopeError{reason: EnvelopeReasonTargetMismatch, msg: "the envelope belongs to a different target"}
)

// EnvelopeErrorReason returns the closed-set reason of a typed envelope error.
func EnvelopeErrorReason(err error) (string, bool) {
	var typed *envelopeError
	if !errors.As(err, &typed) {
		return "", false
	}
	return typed.reason, true
}

// OpenInline verifies and opens one inline envelope. The MAC is verified
// before any cipher is built or any byte decrypted, and an envelope naming a
// key this ring does not hold is never decrypted.
func (r *EnvelopeKeys) OpenInline(token string, maxEncodedBytes int) (plaintext []byte, flags byte, kid [8]byte, err error) {
	if r == nil {
		// A nil ring holds no key: the same answer as any unheld key.
		return nil, 0, kid, errEnvelopeUnknownKey
	}
	raw, class, err := classifyEnvelopeRaw(token, maxEncodedBytes)
	if err != nil {
		return nil, 0, kid, err
	}
	if class != EnvelopeCurrent {
		return nil, 0, kid, errEnvelopeMalformed
	}
	flags = raw[len(EnvelopeFamily)+1]
	copy(kid[:], raw[len(EnvelopeFamily)+2:])
	nonce := raw[len(EnvelopeFamily)+2+EnvelopeKeyIDSize : EnvelopeInlineHeaderSize-EnvelopeMACSize]
	mac := raw[EnvelopeInlineHeaderSize-EnvelopeMACSize : EnvelopeInlineHeaderSize]
	ciphertext := raw[EnvelopeInlineHeaderSize:]

	matched := false
	for i := range r.keys {
		key := &r.keys[i]
		if key.kid != kid {
			continue
		}
		matched = true
		encKey, macKey, err := key.messageKeys(EnvelopeVersion, flags, nonce)
		if err != nil {
			return nil, 0, kid, err
		}
		h := hmac.New(sha256.New, macKey)
		h.Write(raw[:EnvelopeInlineHeaderSize-EnvelopeMACSize])
		h.Write(ciphertext)
		clear(macKey)
		if !hmac.Equal(mac, h.Sum(nil)) {
			clear(encKey)
			continue
		}
		block, err := aes.NewCipher(encKey)
		clear(encKey)
		if err != nil {
			return nil, 0, kid, errEnvelopeMalformed
		}
		plaintext = make([]byte, len(ciphertext))
		cipher.NewCTR(block, make([]byte, aes.BlockSize)).XORKeyStream(plaintext, ciphertext)
		return plaintext, flags, kid, nil
	}
	if matched {
		return nil, flags, kid, errEnvelopeMACMismatch
	}
	return nil, flags, kid, errEnvelopeUnknownKey
}

// SealReference seals a 16-byte handle into the compact 70-byte reference form.
func (r *EnvelopeKeys) SealReference(handle []byte, extraFlags byte) (string, error) {
	if r == nil || len(r.keys) == 0 {
		return "", errors.New("no envelope key to seal with")
	}
	if len(handle) != EnvelopeHandleSize {
		return "", fmt.Errorf("a reference handle is %d bytes, got %d", EnvelopeHandleSize, len(handle))
	}
	key := &r.keys[0]
	flags := extraFlags | EnvelopeFlagReference
	if r.ephemeral {
		flags |= EnvelopeFlagEphemeral
	}
	if flags&EnvelopeFlagReserved != 0 {
		return "", fmt.Errorf("reserved envelope flag bits set: %#x", flags)
	}
	raw := make([]byte, EnvelopeReferenceSize)
	copy(raw, EnvelopeFamily)
	raw[len(EnvelopeFamily)] = EnvelopeVersion
	raw[len(EnvelopeFamily)+1] = flags
	copy(raw[len(EnvelopeFamily)+2:], key.kid[:])
	copy(raw[len(EnvelopeFamily)+2+EnvelopeKeyIDSize:], handle)
	mac := hmac.New(sha256.New, key.refMacKey)
	mac.Write(raw[:EnvelopeReferenceSize-EnvelopeMACSize])
	copy(raw[EnvelopeReferenceSize-EnvelopeMACSize:], mac.Sum(nil))
	return base64.StdEncoding.EncodeToString(raw), nil
}

// OpenReference verifies a reference handle's own MAC (never the store) and
// returns the handle. It never touches the reference store.
func (r *EnvelopeKeys) OpenReference(token string, maxEncodedBytes int) (handle []byte, flags byte, kid [8]byte, err error) {
	if r == nil {
		// A nil ring holds no key: the same answer as any unheld key.
		return nil, 0, kid, errEnvelopeUnknownKey
	}
	raw, class, err := classifyEnvelopeRaw(token, maxEncodedBytes)
	if err != nil {
		return nil, 0, kid, err
	}
	if class != EnvelopeReference {
		return nil, 0, kid, errEnvelopeMalformed
	}
	flags = raw[len(EnvelopeFamily)+1]
	copy(kid[:], raw[len(EnvelopeFamily)+2:])
	handle = append([]byte(nil), raw[len(EnvelopeFamily)+2+EnvelopeKeyIDSize:EnvelopeReferenceSize-EnvelopeMACSize]...)
	mac := raw[EnvelopeReferenceSize-EnvelopeMACSize:]
	matched := false
	for i := range r.keys {
		key := &r.keys[i]
		if key.kid != kid {
			continue
		}
		matched = true
		h := hmac.New(sha256.New, key.refMacKey)
		h.Write(raw[:EnvelopeReferenceSize-EnvelopeMACSize])
		if hmac.Equal(mac, h.Sum(nil)) {
			return handle, flags, kid, nil
		}
	}
	if matched {
		return nil, flags, kid, errEnvelopeMACMismatch
	}
	return nil, flags, kid, errEnvelopeUnknownKey
}

// SealReferenceRecord encrypts one inner plaintext for storage under a
// reference handle: mac(32) || ciphertext. A store compromise yields no
// plaintext and tampering fails closed. The record key binds the key id and
// the handle, and a handle is generated fresh for every sealed record (never
// reused), so the zero AES-CTR counter is never reused under one key.
func (r *EnvelopeKeys) SealReferenceRecord(kid [8]byte, handle, inner []byte) ([]byte, error) {
	key := r.findKey(kid)
	if key == nil {
		return nil, errEnvelopeUnknownKey
	}
	encKey, macKey, err := referenceRecordKeys(key, handle)
	if err != nil {
		return nil, err
	}
	defer clear(encKey)
	defer clear(macKey)
	block, err := aes.NewCipher(encKey)
	if err != nil {
		return nil, err
	}
	ciphertext := make([]byte, len(inner))
	cipher.NewCTR(block, make([]byte, aes.BlockSize)).XORKeyStream(ciphertext, inner)
	h := hmac.New(sha256.New, macKey)
	h.Write([]byte("ref-rec\x00"))
	h.Write(kid[:])
	h.Write(handle)
	h.Write(ciphertext)
	return append(h.Sum(nil), ciphertext...), nil
}

// OpenReferenceRecord verifies then decrypts one stored record.
func (r *EnvelopeKeys) OpenReferenceRecord(kid [8]byte, handle, stored []byte) ([]byte, error) {
	key := r.findKey(kid)
	if key == nil {
		return nil, errEnvelopeUnknownKey
	}
	if len(stored) < EnvelopeMACSize {
		return nil, errEnvelopeMalformed
	}
	mac, ciphertext := stored[:EnvelopeMACSize], stored[EnvelopeMACSize:]
	encKey, macKey, err := referenceRecordKeys(key, handle)
	if err != nil {
		return nil, err
	}
	defer clear(encKey)
	defer clear(macKey)
	h := hmac.New(sha256.New, macKey)
	h.Write([]byte("ref-rec\x00"))
	h.Write(kid[:])
	h.Write(handle)
	h.Write(ciphertext)
	if !hmac.Equal(mac, h.Sum(nil)) {
		return nil, errEnvelopeMACMismatch
	}
	block, err := aes.NewCipher(encKey)
	if err != nil {
		return nil, errEnvelopeMalformed
	}
	inner := make([]byte, len(ciphertext))
	cipher.NewCTR(block, make([]byte, aes.BlockSize)).XORKeyStream(inner, ciphertext)
	return inner, nil
}

// continuityRecordHeader is kid(8) | nonce(24) | mac(32).
const continuityRecordHeader = EnvelopeKeyIDSize + EnvelopeNonceSize + EnvelopeMACSize

// SealContinuity encrypts one continuity document for storage:
// kid(8) || nonce(24) || mac(32) || ciphertext. The per-message key derives
// from the continuity label, the key id, and the nonce, so a stored document
// never repeats a keystream.
func (r *EnvelopeKeys) SealContinuity(plaintext []byte) ([]byte, error) {
	if r == nil || len(r.keys) == 0 {
		return nil, errors.New("no envelope key to seal with")
	}
	key := &r.keys[0]
	stored := make([]byte, continuityRecordHeader+len(plaintext))
	copy(stored, key.kid[:])
	nonce := stored[EnvelopeKeyIDSize : EnvelopeKeyIDSize+EnvelopeNonceSize]
	if _, err := io.ReadFull(rand.Reader, nonce); err != nil {
		return nil, fmt.Errorf("generate a continuity nonce: %w", err)
	}
	derived, err := expandEnvelopeSubkey(key.prk, envelopeContinuityLabel+string(key.kid[:])+string(nonce), 64)
	if err != nil {
		return nil, err
	}
	defer clear(derived)
	encKey, macKey := derived[:32], derived[32:]
	block, err := aes.NewCipher(encKey)
	if err != nil {
		return nil, fmt.Errorf("continuity cipher: %w", err)
	}
	ciphertext := stored[continuityRecordHeader:]
	cipher.NewCTR(block, make([]byte, aes.BlockSize)).XORKeyStream(ciphertext, plaintext)
	mac := hmac.New(sha256.New, macKey)
	mac.Write(stored[:EnvelopeKeyIDSize+EnvelopeNonceSize])
	mac.Write(ciphertext)
	copy(stored[EnvelopeKeyIDSize+EnvelopeNonceSize:continuityRecordHeader], mac.Sum(nil))
	return stored, nil
}

// OpenContinuity verifies then decrypts one stored continuity document.
func (r *EnvelopeKeys) OpenContinuity(stored []byte) ([]byte, error) {
	if len(stored) < continuityRecordHeader {
		return nil, errEnvelopeMalformed
	}
	var kid [8]byte
	copy(kid[:], stored[:EnvelopeKeyIDSize])
	key := r.findKey(kid)
	if key == nil {
		return nil, errEnvelopeUnknownKey
	}
	nonce := stored[EnvelopeKeyIDSize : EnvelopeKeyIDSize+EnvelopeNonceSize]
	mac := stored[EnvelopeKeyIDSize+EnvelopeNonceSize : continuityRecordHeader]
	ciphertext := stored[continuityRecordHeader:]
	derived, err := expandEnvelopeSubkey(key.prk, envelopeContinuityLabel+string(kid[:])+string(nonce), 64)
	if err != nil {
		return nil, err
	}
	defer clear(derived)
	encKey, macKey := derived[:32], derived[32:]
	expected := hmac.New(sha256.New, macKey)
	expected.Write(stored[:EnvelopeKeyIDSize+EnvelopeNonceSize])
	expected.Write(ciphertext)
	if !hmac.Equal(mac, expected.Sum(nil)) {
		return nil, errEnvelopeMACMismatch
	}
	block, err := aes.NewCipher(encKey)
	if err != nil {
		return nil, errEnvelopeMalformed
	}
	plaintext := make([]byte, len(ciphertext))
	cipher.NewCTR(block, make([]byte, aes.BlockSize)).XORKeyStream(plaintext, ciphertext)
	return plaintext, nil
}

func referenceRecordKeys(key *envelopeKey, handle []byte) (encKey, macKey []byte, err error) {
	info := envelopeReferenceRecordLabel + string(key.kid[:]) + string(handle)
	derived, err := hkdf.Expand(sha256.New, key.prk, info, 64)
	if err != nil {
		return nil, nil, fmt.Errorf("derive reference record keys: %w", err)
	}
	return derived[:32], derived[32:], nil
}

// findKey returns the key with the identifier, if held.
func (r *EnvelopeKeys) findKey(kid [8]byte) *envelopeKey {
	if r == nil {
		return nil
	}
	for i := range r.keys {
		if r.keys[i].kid == kid {
			return &r.keys[i]
		}
	}
	return nil
}

// StoreKey returns the reference-store keying material for this ring's
// sealing key.
func (r *EnvelopeKeys) StoreKey() []byte {
	if r == nil || len(r.keys) == 0 {
		return nil
	}
	return r.keys[0].refStoreKey
}

// ScopeKey returns the scope-tag keying material for this ring's sealing key.
func (r *EnvelopeKeys) ScopeKey() []byte {
	if r == nil || len(r.keys) == 0 {
		return nil
	}
	return r.keys[0].scopeKey
}

// EnvelopeClass is the classification of one candidate token.
type EnvelopeClass int

const (
	// EnvelopeOutside is not this proxy's namespace at all.
	EnvelopeOutside EnvelopeClass = iota
	// EnvelopeCurrent is a structurally valid v2 inline envelope.
	EnvelopeCurrent
	// EnvelopeReference is a structurally valid v2 reference handle.
	EnvelopeReference
	// EnvelopeUnsupportedVersion carries the family prefix and another version.
	EnvelopeUnsupportedVersion
	// EnvelopeMalformed claims the family but breaks the grammar or a limit.
	EnvelopeMalformed
)

// String names the class for logs.
func (c EnvelopeClass) String() string {
	switch c {
	case EnvelopeOutside:
		return "outside"
	case EnvelopeCurrent:
		return "v2"
	case EnvelopeReference:
		return "reference"
	case EnvelopeUnsupportedVersion:
		return "unsupported_version"
	case EnvelopeMalformed:
		return "malformed"
	default:
		return "unknown"
	}
}

// ClassifyEnvelope decides whether a token is a proxy envelope, and which kind.
// It is keyless: recognition never needs a key. It pre-checks the encoded
// length and rejects embedded whitespace and mixed alphabets BEFORE decoding,
// because Go's Strict() still silently ignores \r and \n.
func ClassifyEnvelope(token string, maxEncodedBytes int) EnvelopeClass {
	_, class, err := classifyEnvelopeRaw(token, maxEncodedBytes)
	if err != nil {
		if class == EnvelopeUnsupportedVersion {
			return class
		}
		return EnvelopeMalformed
	}
	return class
}

// classifyEnvelopeRaw decodes a token and validates its structure, returning
// the raw bytes for the open paths.
func classifyEnvelopeRaw(token string, maxEncodedBytes int) (raw []byte, class EnvelopeClass, err error) {
	if len(token) == 0 || !strings.HasPrefix(token, EnvelopeEncodedFamily) {
		return nil, EnvelopeOutside, nil
	}
	if maxEncodedBytes > 0 && len(token) > maxEncodedBytes {
		return nil, EnvelopeMalformed, errEnvelopeLimitExceeded
	}
	if strings.ContainsAny(token, "\r\n \t\v\f") {
		return nil, EnvelopeMalformed, errEnvelopeMalformed
	}
	// The fixed family prefix itself contains '-' and ends on a whole
	// 4-character group boundary, so alphabet detection runs on the payload
	// after it: a std-encoded body carrying '+' or '/' must never be
	// mistaken for a mixed alphabet.
	rest := token[len(EnvelopeEncodedFamily):]
	if strings.ContainsAny(rest, "+/") && strings.ContainsAny(rest, "-_") {
		return nil, EnvelopeMalformed, errEnvelopeMalformed
	}
	hasURL := strings.ContainsAny(rest, "-_")
	padded := strings.HasSuffix(rest, "=")
	var variant *base64.Encoding
	switch {
	case hasURL && padded:
		variant = base64.URLEncoding
	case hasURL:
		variant = base64.RawURLEncoding
	case padded:
		variant = base64.StdEncoding
	default:
		variant = base64.RawStdEncoding
	}
	// Decode the payload after the prefix separately: the prefix's own '-'
	// is valid only in the URL alphabet, so the full token cannot be decoded
	// as one std-encoded string even when the payload is std.
	decoded, err := variant.Strict().DecodeString(rest)
	if err != nil || variant.EncodeToString(decoded) != rest {
		return nil, EnvelopeMalformed, errEnvelopeMalformed
	}
	raw = make([]byte, 0, len(EnvelopeFamily)+len(decoded))
	raw = append(raw, EnvelopeFamily...)
	raw = append(raw, decoded...)
	if len(raw) < len(EnvelopeFamily)+2 {
		return nil, EnvelopeMalformed, errEnvelopeMalformed
	}
	version := raw[len(EnvelopeFamily)]
	if version != EnvelopeVersion {
		return raw, EnvelopeUnsupportedVersion, errEnvelopeUnsupportedVersion
	}
	flags := raw[len(EnvelopeFamily)+1]
	if flags&EnvelopeFlagReserved != 0 {
		return nil, EnvelopeMalformed, errEnvelopeMalformed
	}
	if flags&EnvelopeFlagReference != 0 {
		if len(raw) != EnvelopeReferenceSize {
			return nil, EnvelopeMalformed, errEnvelopeMalformed
		}
		return raw, EnvelopeReference, nil
	}
	if len(raw) < EnvelopeMinInlineDecoded {
		return nil, EnvelopeMalformed, errEnvelopeMalformed
	}
	return raw, EnvelopeCurrent, nil
}

// padmeTargetLen returns the Padmé target length for n payload bytes plus its
// four-byte length trailer: the smallest length at the same order-of-magnitude
// bucket, so the padded size leaks only a bucket, never the exact length.
func padmeTargetLen(n int) int {
	if n <= 1 {
		return n
	}
	e := bits.Len(uint(n)) - 1
	s := bits.Len(uint(e))
	lastBits := e - s
	mask := (1 << lastBits) - 1
	return (n + mask) &^ mask
}

// appendPadme appends Padmé padding for the current buffer length: zero bytes
// and the 4-byte big-endian count of them.
func appendPadme(buf []byte) []byte {
	n := len(buf) + 4
	target := padmeTargetLen(n)
	padLen := target - n
	buf = append(buf, make([]byte, padLen)...)
	return append(buf, byte(padLen>>24), byte(padLen>>16), byte(padLen>>8), byte(padLen))
}

// stripPadme verifies and removes Padmé padding from a plaintext whose inner
// header declared it.
func stripPadme(plain []byte, headerLen int) ([]byte, error) {
	if len(plain) < headerLen+4 {
		return nil, errEnvelopeMalformed
	}
	// Compare as unsigned before narrowing: a value over MaxInt would turn
	// negative as an int on 32-bit platforms.
	padLen64 := uint64(plain[len(plain)-4])<<24 | uint64(plain[len(plain)-3])<<16 | uint64(plain[len(plain)-2])<<8 | uint64(plain[len(plain)-1])
	if padLen64+4 > uint64(len(plain)-headerLen) {
		return nil, errEnvelopeMalformed
	}
	padLen := int(padLen64)
	unpadded := len(plain) - 4 - padLen
	for _, b := range plain[unpadded : len(plain)-4] {
		if b != 0 {
			return nil, errEnvelopeMalformed
		}
	}
	if len(plain) != padmeTargetLen(unpadded+4) {
		return nil, errEnvelopeMalformed
	}
	return plain[:unpadded], nil
}

// MaxEncodedBytes derives the encoded ceiling from the configured artifact and
// bundle bounds.
func MaxEncodedBytes(maxArtifactBytes, maxRecords int) int {
	perRecordMax := 1 + 2 + EnvelopeMaxAnchorBytes + 1 + EnvelopeMaxFieldsPerRecord*(1+1+4)
	maxRecordsBytes := maxArtifactBytes + maxRecords*perRecordMax
	maxUnpadded := EnvelopeInnerHeaderSize + 32 + maxRecordsBytes
	maxPlain := padmeTargetLen(maxUnpadded + 4)
	maxDecoded := EnvelopeInlineHeaderSize + maxPlain
	return 4 * ((maxDecoded + 2) / 3)
}
