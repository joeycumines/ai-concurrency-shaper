package transcode

import (
	"bytes"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
)

// ReasoningEnvelopePrefix identifies a proxy-authenticated opaque reasoning
// envelope. Native routes recognise this prefix without opening the envelope
// and remove it before forwarding upstream.
const ReasoningEnvelopePrefix = "acs_env_v1:"

// Canonical envelope artifact kinds bound into the HMAC scope.
const (
	EnvelopeKindResponsesReasoning     = "responses_reasoning"
	EnvelopeKindAnthropicThinking      = "anthropic_thinking"
	EnvelopeKindAnthropicRedacted      = "anthropic_redacted"
	EnvelopeKindGeminiThoughtSignature = "gemini_thought_signature"
)

// MaxEnvelopeBytes bounds the decoded envelope payload so an adversarial client
// cannot force unbounded allocations during replay verification.
const MaxEnvelopeBytes = 512 << 10

var (
	// ErrForeignEnvelope is returned when an envelope has a valid MAC under one
	// of the configured keys but was issued for a different provider, model, or
	// account scope. Callers drop it under a named loss rather than failing.
	ErrForeignEnvelope = errors.New("reasoning envelope belongs to a different provider, model, or account scope")

	// ErrInvalidEnvelope is returned when an envelope carrying the proxy prefix
	// is malformed or fails HMAC verification. Converted routes reject this
	// with a client-dialect 400.
	ErrInvalidEnvelope = errors.New("reasoning envelope failed authentication or is malformed")
)

// EnvelopeScope binds a sealed reasoning artifact to its issuing upstream
// identity without ever embedding raw credentials.
type EnvelopeScope struct {
	Provider      string `json:"p"`
	UpstreamModel string `json:"m"`
	AccountDigest string `json:"a"`
	Kind          string `json:"k"` // responses_reasoning | anthropic_thinking | anthropic_redacted | gemini_thought_signature
}

// AccountScopeDigest hashes a non-secret auth-source identity into a short
// binding digest. Never pass raw credentials.
func AccountScopeDigest(authSourceIdentity string) string {
	sum := sha256.Sum256([]byte(authSourceIdentity))
	return hex.EncodeToString(sum[:16])
}

type envelopePayload struct {
	Version int           `json:"v"`
	Scope   EnvelopeScope `json:"s"`
	Data    []byte        `json:"d"`
}

// EnvelopeCodec seals and verifies stateless authenticated reasoning envelopes.
// Keys[0] signs; every key in Keys verifies so operators can rotate keys
// mid-conversation without invalidating in-flight histories.
type EnvelopeCodec struct {
	keys [][]byte
}

// NewEnvelopeCodec builds a codec from one or more non-empty raw keys.
func NewEnvelopeCodec(keys ...[]byte) (*EnvelopeCodec, error) {
	if len(keys) == 0 {
		return nil, errors.New("envelope codec requires at least one key")
	}
	cp := make([][]byte, len(keys))
	for i, k := range keys {
		if len(k) == 0 {
			return nil, fmt.Errorf("envelope key %d is empty", i)
		}
		cp[i] = bytes.Clone(k)
	}
	return &EnvelopeCodec{keys: cp}, nil
}

// Seal wraps opaque upstream reasoning bytes into a versioned, HMAC-SHA256
// authenticated token carrying ReasoningEnvelopePrefix.
func (c *EnvelopeCodec) Seal(scope EnvelopeScope, opaque []byte) (string, error) {
	if c == nil || len(c.keys) == 0 {
		return "", errors.New("envelope codec is not configured")
	}
	if len(opaque) == 0 {
		return "", errors.New("refusing to seal empty reasoning artifact")
	}
	if len(opaque) > MaxEnvelopeBytes {
		return "", fmt.Errorf("reasoning artifact exceeds %d bytes", MaxEnvelopeBytes)
	}
	raw, err := json.Marshal(envelopePayload{
		Version: 1,
		Scope:   scope,
		Data:    opaque,
	})
	if err != nil {
		return "", err
	}
	mac := computeEnvelopeMAC(c.keys[0], raw)
	encodedPayload := base64.RawURLEncoding.EncodeToString(raw)
	encodedMAC := base64.RawURLEncoding.EncodeToString(mac)
	return ReasoningEnvelopePrefix + encodedPayload + "." + encodedMAC, nil
}

// Open verifies token against all configured keys and checks that its bound
// scope matches expected. Returns ErrInvalidEnvelope on tamper/corruption and
// ErrForeignEnvelope when authentic for a different upstream scope.
func (c *EnvelopeCodec) Open(token string, expected EnvelopeScope) ([]byte, error) {
	if c == nil || len(c.keys) == 0 {
		return nil, ErrInvalidEnvelope
	}
	rest, ok := strings.CutPrefix(token, ReasoningEnvelopePrefix)
	if !ok {
		return nil, ErrInvalidEnvelope
	}
	if len(rest) > MaxEnvelopeBytes*2 {
		return nil, ErrInvalidEnvelope
	}
	encodedPayload, encodedMAC, ok := strings.Cut(rest, ".")
	if !ok || encodedPayload == "" || encodedMAC == "" {
		return nil, ErrInvalidEnvelope
	}
	raw, err := base64.RawURLEncoding.DecodeString(encodedPayload)
	if err != nil || len(raw) > MaxEnvelopeBytes*2 {
		return nil, ErrInvalidEnvelope
	}
	gotMAC, err := base64.RawURLEncoding.DecodeString(encodedMAC)
	if err != nil || len(gotMAC) != sha256.Size {
		return nil, ErrInvalidEnvelope
	}
	verified := false
	for _, key := range c.keys {
		if hmac.Equal(gotMAC, computeEnvelopeMAC(key, raw)) {
			verified = true
			break
		}
	}
	if !verified {
		return nil, ErrInvalidEnvelope
	}
	var payload envelopePayload
	if err := json.Unmarshal(raw, &payload); err != nil || payload.Version != 1 || len(payload.Data) == 0 {
		return nil, ErrInvalidEnvelope
	}
	if payload.Scope != expected {
		return nil, ErrForeignEnvelope
	}
	return payload.Data, nil
}

func computeEnvelopeMAC(key, data []byte) []byte {
	h := hmac.New(sha256.New, key)
	h.Write([]byte(ReasoningEnvelopePrefix))
	h.Write(data)
	return h.Sum(nil)
}

// IsProxyOwnedSignature reports whether sig is either the proxy's synthetic
// thinking marker or a versioned reasoning envelope.
func IsProxyOwnedSignature(sig string) bool {
	return sig == SyntheticThinkingSignature || strings.HasPrefix(sig, ReasoningEnvelopePrefix)
}

// resolveEnvelopeForTarget opens a proxy-sealed reasoning envelope for the
// target upstream scope. On exact scope + MAC match it returns (opaque, true, nil).
// On a valid MAC issued for another provider/model/account/kind it records one
// named loss and returns (nil, false, nil) if policy permits (or the policy error).
// On a tampered/malformed envelope (or unconfigured key) it always returns a
// client-dialect error wrapping ErrInvalidEnvelope.
func resolveEnvelopeForTarget(
	ctx *ExchangeContext,
	token string,
	expectedKinds []string,
	policy LossPolicy,
	report *ConversionReport,
	path string,
) ([]byte, string, bool, error) {
	if ctx == nil || ctx.EnvelopeCodec == nil {
		return nil, "", false, fmt.Errorf("%s: %w (no envelope key configured)", path, ErrInvalidEnvelope)
	}
	var lastErr error
	for _, kind := range expectedKinds {
		opaque, err := ctx.openReasoning(token, kind)
		if err == nil {
			return opaque, kind, true, nil
		}
		lastErr = err
		if !errors.Is(err, ErrForeignEnvelope) {
			return nil, "", false, fmt.Errorf("%s: %w", path, err)
		}
	}
	if errors.Is(lastErr, ErrForeignEnvelope) {
		if err := report.Lose(
			policy,
			FeatureAuthenticatedThinking,
			path,
			"reasoning envelope belongs to a different provider, model, or account scope",
		); err != nil {
			return nil, "", false, err
		}
		return nil, "", false, nil
	}
	return nil, "", false, fmt.Errorf("%s: %w", path, ErrInvalidEnvelope)
}

// ScrubNativeProxyReasoning removes proxy-owned thinking/reasoning signatures
// from a native request document without opening any envelope. When the
// document contains neither SyntheticThinkingSignature nor
// ReasoningEnvelopePrefix it returns body untouched (byte-identical).
func ScrubNativeProxyReasoning(protocol NativeProtocol, body []byte) ([]byte, bool, error) {
	if !bytes.Contains(body, []byte(SyntheticThinkingSignature)) &&
		!bytes.Contains(body, []byte(ReasoningEnvelopePrefix)) {
		return body, false, nil
	}
	var doc map[string]any
	dec := json.NewDecoder(bytes.NewReader(body))
	dec.UseNumber()
	if err := dec.Decode(&doc); err != nil {
		return body, false, nil
	}
	changed := false
	switch protocol {
	case NativeMessages:
		if msgs, ok := doc["messages"].([]any); ok {
			for _, rawMsg := range msgs {
				msg, ok := rawMsg.(map[string]any)
				if !ok {
					continue
				}
				blocks, ok := msg["content"].([]any)
				if !ok {
					continue
				}
				kept := make([]any, 0, len(blocks))
				msgChanged := false
				for _, rawBlk := range blocks {
					blk, ok := rawBlk.(map[string]any)
					if ok && blk["type"] == "thinking" {
						if sig, ok := blk["signature"].(string); ok && IsProxyOwnedSignature(sig) {
							msgChanged = true
							changed = true
							continue
						}
					}
					kept = append(kept, rawBlk)
				}
				if msgChanged {
					if len(kept) == 0 {
						kept = append(kept, map[string]any{"type": "text", "text": ""})
					}
					msg["content"] = kept
				}
			}
		}

	case NativeResponses:
		if items, ok := doc["input"].([]any); ok {
			kept := make([]any, 0, len(items))
			for _, rawItem := range items {
				item, ok := rawItem.(map[string]any)
				if ok && item["type"] == "reasoning" {
					if enc, ok := item["encrypted_content"].(string); ok && IsProxyOwnedSignature(enc) {
						changed = true
						continue
					}
				}
				kept = append(kept, rawItem)
			}
			if changed {
				doc["input"] = kept
			}
		}

	case NativeGemini:
		if contents, ok := doc["contents"].([]any); ok {
			for _, rawC := range contents {
				c, ok := rawC.(map[string]any)
				if !ok {
					continue
				}
				parts, ok := c["parts"].([]any)
				if !ok {
					continue
				}
				kept := make([]any, 0, len(parts))
				contentChanged := false
				for _, rawP := range parts {
					p, ok := rawP.(map[string]any)
					if ok {
						if sig, ok := p["thoughtSignature"].(string); ok && IsProxyOwnedSignature(sig) {
							contentChanged = true
							changed = true
							// If the part carries client content (e.g. functionCall or non-thought text),
							// remove only the thoughtSignature member; remove the whole part only when
							// it is a proxy-made thought part.
							if thought, _ := p["thought"].(bool); thought && p["functionCall"] == nil {
								continue
							}
							delete(p, "thoughtSignature")
						}
					}
					kept = append(kept, rawP)
				}
				if contentChanged {
					c["parts"] = kept
				}
			}
		}
	}

	if !changed {
		return body, false, nil
	}
	out, err := json.Marshal(doc)
	if err != nil {
		return nil, false, err
	}
	return out, true, nil
}
