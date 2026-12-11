package transcode

import (
	"crypto/subtle"
	"errors"
	"fmt"
	"time"
)

// errEnvelopeBudgetExceeded is the typed request-side budget breach. The
// handler maps it to HTTP 413 before the SSE commit (or a dialect SSE error
// after one), breaker-neutrally as a local request-conversion error.
var errEnvelopeBudgetExceeded = errors.New("the request carries more envelope data than configured")

// EnvelopeBudget bounds the number and decoded bytes of proxy tokens one
// request may carry. Every recognized token inspected is counted - current,
// reference, malformed, unsupported version, or unknown key - BEFORE any
// store lookup, HKDF derivation, or decryption allocation.
type EnvelopeBudget struct {
	MaxCount int
	MaxBytes int

	count int
	bytes int
}

// Inspect counts one inspected token's decoded size.
func (b *EnvelopeBudget) Inspect(decodedBytes int) error {
	if b == nil {
		return nil
	}
	b.count++
	b.bytes += decodedBytes
	if (b.MaxCount > 0 && b.count > b.MaxCount) || (b.MaxBytes > 0 && b.bytes > b.MaxBytes) {
		return fmt.Errorf("%w: %d tokens, %d decoded bytes", errEnvelopeBudgetExceeded, b.count, b.bytes)
	}
	return nil
}

// InspectToken classifies a candidate token and budgets it when it belongs to
// the proxy's namespace. It returns the classification for the caller's open
// or scrub path. The budget counts the DECODED envelope size, derived
// arithmetically from the encoded length so no decode allocation runs before
// the bound is enforced.
func (b *EnvelopeBudget) InspectToken(token string, maxEncodedBytes int) (EnvelopeClass, error) {
	class := ClassifyEnvelope(token, maxEncodedBytes)
	if class == EnvelopeOutside {
		return class, nil
	}
	if err := b.Inspect(decodedEnvelopeLen(token)); err != nil {
		return class, err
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
func (r *EnvelopeKeyring) SealInner(inner EnvelopeInner, extraFlags byte) (string, error) {
	plain, err := inner.Encode()
	if err != nil {
		return "", err
	}
	defer clear(plain)
	return r.SealInline(plain, extraFlags)
}

// OpenInner verifies, decrypts, and strictly decodes one inline envelope.
// Nothing is decoded before the MAC verifies.
func (r *EnvelopeKeyring) OpenInner(token string, maxEncodedBytes int) (EnvelopeInner, byte, [8]byte, error) {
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
