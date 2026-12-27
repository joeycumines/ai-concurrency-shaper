package transcode

import (
	"crypto/subtle"
	"errors"
	"fmt"
	"strings"
	"time"
)

// errEnvelopeBudgetExceeded is the internal signal that one request has
// exhausted its envelope work budget. resolveReasoning converts it into the
// observable authenticated_thinking loss (size_limit_exceeded) and stops
// opening further envelopes instead of failing the exchange.
var errEnvelopeBudgetExceeded = errors.New("the request carries more envelope work than configured")

// EnvelopeOpenOverheadBytes is the fixed byte-equivalent charged for each
// recognized token inspected, covering the per-open key setup (HKDF/HMAC) and,
// for a reference handle, the store round-trip. It keeps tiny or repeated
// tokens from amplifying request work without counting a large token and a
// compact handle as the same cost.
const EnvelopeOpenOverheadBytes = 512

// EnvelopeBudget bounds the reasoning-envelope work one request may trigger,
// expressed in byte-equivalents: every recognized proxy token charges its
// decoded size plus EnvelopeOpenOverheadBytes before any classification decode,
// store lookup, HKDF derivation, or decryption allocation; a reference open
// additionally charges the stored record it fetched; and prefix binding charges
// the canonical bytes it hashes. Work is charged BEFORE the bound is checked,
// and callers stop opening further envelopes once a charge exceeds MaxBytes.
type EnvelopeBudget struct {
	MaxBytes int

	bytes int
	// storeUnavailable records a reference store failure in this request.
	// Every operation on an unresponsive store waits for its full timeout, so
	// the request's later references are lost without another one.
	storeUnavailable bool
}

// StoreAvailable reports whether this request may still call the reference
// store.
func (b *EnvelopeBudget) StoreAvailable() bool { return b == nil || !b.storeUnavailable }

// StoreFailed ends this request's use of the reference store.
func (b *EnvelopeBudget) StoreFailed() {
	if b != nil {
		b.storeUnavailable = true
	}
}

// Inspect charges one unit of work, in byte-equivalents.
func (b *EnvelopeBudget) Inspect(workBytes int) error {
	if b == nil {
		return nil
	}
	b.bytes += workBytes
	if b.MaxBytes > 0 && b.bytes > b.MaxBytes {
		return fmt.Errorf("%w: %d byte-equivalents exceeds the %d-byte budget", errEnvelopeBudgetExceeded, b.bytes, b.MaxBytes)
	}
	return nil
}

// InspectToken classifies a candidate token and charges the budget when it
// belongs to the proxy's namespace: its decoded envelope size (derived
// arithmetically from the encoded length, so no decode allocation runs before
// the bound is enforced) plus the fixed per-open overhead. It returns the
// classification for the caller's open or scrub path.
//
// Structural refusals take precedence over the work budget: a token over the
// per-artifact encoded ceiling is the hard limit_exceeded error before any
// charge, and a malformed or unsupported-version token keeps its typed open
// refusal rather than being hidden as a budget drop. Only a structurally valid
// envelope is dropped when its charge exceeds the budget.
func (b *EnvelopeBudget) InspectToken(token string, maxEncodedBytes int) (EnvelopeClass, error) {
	if !strings.HasPrefix(token, EnvelopeEncodedFamily) {
		return EnvelopeOutside, nil
	}
	if maxEncodedBytes > 0 && len(token) > maxEncodedBytes {
		return EnvelopeMalformed, errEnvelopeLimitExceeded
	}
	budgetErr := b.Inspect(decodedEnvelopeLen(token) + EnvelopeOpenOverheadBytes)
	class := ClassifyEnvelope(token, maxEncodedBytes)
	if budgetErr != nil && (class == EnvelopeCurrent || class == EnvelopeReference) {
		return class, budgetErr
	}
	return class, nil
}

// decodedEnvelopeLen is the exact decoded byte length of a base64 token
// (either RFC 4648 alphabet, padded or raw), computed without allocating.
func decodedEnvelopeLen(token string) int {
	padding := 0
	for i := len(token) - 1; i >= 0 && token[i] == '='; i-- {
		padding++
	}
	encoded := len(token) - padding
	decoded := encoded / 4 * 3
	switch encoded % 4 {
	case 2:
		decoded++
	case 3:
		decoded += 2
	}
	return decoded
}

// SealInner encodes one inner plaintext (with its optional Padmé padding) and
// seals it into an inline envelope.
func (r *EnvelopeKeys) SealInner(inner EnvelopeInner, extraFlags byte) (string, error) {
	plain, err := inner.Encode()
	if err != nil {
		return "", err
	}
	defer clear(plain)
	return r.SealInline(plain, extraFlags)
}

// OpenInner verifies, decrypts, and strictly decodes one inline envelope.
// Nothing is decoded before the MAC verifies.
func (r *EnvelopeKeys) OpenInner(token string, maxEncodedBytes int) (EnvelopeInner, byte, [8]byte, error) {
	plain, flags, kid, err := r.OpenInline(token, maxEncodedBytes)
	if err != nil {
		return EnvelopeInner{}, flags, kid, err
	}
	defer clear(plain)
	inner, err := DecodeEnvelopeInner(plain)
	if err != nil {
		return EnvelopeInner{}, 0, kid, err
	}
	return inner, flags, kid, nil
}

// maxEnvelopeClockSkew bounds how far in the future an issue time may sit.
const maxEnvelopeClockSkew = 5 * time.Minute

// CheckScope verifies an opened inner plaintext against the exchange scope,
// the optional max age, and the optional prefix binding. Every refusal is a
// typed envelope error from the closed reason set.
func (in EnvelopeInner) CheckScope(scope ExchangeScope, scopeKey []byte, maxAge time.Duration, now time.Time, prefixDigest []byte) error {
	principal, account, target := scope.InnerTags(scopeKey)
	if subtle.ConstantTimeCompare(in.PrincipalTag[:], principal[:]) != 1 {
		return errEnvelopePrincipalMismatch
	}
	if subtle.ConstantTimeCompare(in.AccountTag[:], account[:]) != 1 {
		return errEnvelopeAccountMismatch
	}
	if subtle.ConstantTimeCompare(in.TargetTag[:], target[:]) != 1 {
		return errEnvelopeTargetMismatch
	}
	issuedAt := time.Unix(int64(in.IssuedAt), 0)
	if issuedAt.After(now.Add(maxEnvelopeClockSkew)) {
		return errEnvelopeExpired
	}
	if maxAge > 0 && now.Sub(issuedAt) > maxAge {
		return errEnvelopeExpired
	}
	if in.PrefixBound {
		if len(prefixDigest) != 32 || subtle.ConstantTimeCompare(in.PrefixDigest, prefixDigest) != 1 {
			return errEnvelopePrefixMismatch
		}
	}
	return nil
}

// Envelope mode names.
const (
	EnvelopeModeInline    = "inline"
	EnvelopeModeReference = "reference"
	EnvelopeModeHybrid    = "hybrid"
)
