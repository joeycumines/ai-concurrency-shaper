package transcode

import (
	"bytes"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/base64"
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"strings"

	"github.com/joeycumines/ai-concurrency-shaper/internal/transcode/wire"
)

// A reasoning envelope carries an upstream's opaque reasoning artifact through
// a client of another dialect, in the slot that client already replays opaque
// reasoning in, so the artifact returns to the upstream that issued it without
// any state here. The artifact is the upstream's own ciphertext or signature,
// so the envelope authenticates it and does not encrypt it.

// reasoningEnvelopePrefix marks a value this proxy owns. A value carrying it
// never reaches an upstream. The whole value is base64, because the Google SDKs
// type a signature as bytes: they decode it and encode it again, in either
// alphabet. The prefix is whole base64 groups of letters and digits, so it
// survives that.
var reasoningEnvelopePrefix = base64.StdEncoding.EncodeToString([]byte(reasoningEnvelopeMagic))

const reasoningEnvelopeMagic = "acs-reasoning-1"

// maxReasoningArtifactBytes bounds one sealed artifact.
const maxReasoningArtifactBytes = 1 << 20

// reasoningKind says what an artifact is, and so which dialect can replay it.
type reasoningKind string

const (
	reasoningAnthropicBlock  reasoningKind = "anthropic_block"  // a thinking or redacted_thinking block
	reasoningResponsesItem   reasoningKind = "responses_item"   // a reasoning item with encrypted_content
	reasoningGeminiPart      reasoningKind = "gemini_part"      // a signed content part
	reasoningGeminiCall      reasoningKind = "gemini_call"      // the signature of one function call
	reasoningInteractionStep reasoningKind = "interaction_step" // a signed thought step
)

// ReasoningScope is the upstream an artifact belongs to: another one could not
// verify or decrypt it. Account identifies the credential source and may hold
// private configuration, such as a credential helper's arguments. The codec
// exposes only a keyed binding of the scope.
type ReasoningScope struct {
	Provider string `json:"p"`
	Model    string `json:"m"`
	Account  string `json:"a"`
}

// reasoningHeader precedes the artifact in an envelope.
type reasoningHeader struct {
	ScopeMAC []byte        `json:"h,omitempty"`
	Kind     reasoningKind `json:"k"`

	// Scope opens envelopes issued before the scope binding was made private.
	// New envelopes never emit it. Its outer MAC must verify before it is read.
	Scope *ReasoningScope `json:"s,omitempty"`
}

var (
	errForeignReasoning = errors.New("the reasoning belongs to another upstream")
	errInvalidReasoning = errors.New("the reasoning envelope is not authentic")
)

// ReasoningCodec seals with its first key and verifies with every key, so a key
// can be rotated while conversations sealed under the old one continue.
type ReasoningCodec struct{ keys [][]byte }

// NewReasoningCodec returns a codec over at least one non-empty key.
func NewReasoningCodec(keys ...[]byte) (*ReasoningCodec, error) {
	if len(keys) == 0 {
		return nil, errors.New("a reasoning codec needs a key")
	}
	c := &ReasoningCodec{}
	for _, key := range keys {
		if len(key) == 0 {
			return nil, errors.New("a reasoning envelope key is empty")
		}
		c.keys = append(c.keys, bytes.Clone(key))
	}
	return c, nil
}

func reasoningMAC(key, sealed []byte) []byte {
	h := hmac.New(sha256.New, key)
	h.Write([]byte(reasoningEnvelopeMagic))
	h.Write(sealed)
	return h.Sum(nil)
}

// reasoningScopeMAC hides private scope values without allowing offline
// guesses of credential configuration. The domain differs from the envelope
// MAC; length prefixes preserve arbitrary strings and field boundaries.
func reasoningScopeMAC(key []byte, scope ReasoningScope) []byte {
	h := hmac.New(sha256.New, key)
	h.Write([]byte(reasoningEnvelopeMagic + "\x00scope\x00"))
	var size [8]byte
	for _, field := range [...]string{scope.Provider, scope.Model, scope.Account} {
		binary.BigEndian.PutUint64(size[:], uint64(len(field)))
		h.Write(size[:])
		h.Write([]byte(field))
	}
	return h.Sum(nil)
}

// seal returns base64(magic, MAC, header, newline, artifact).
func (c *ReasoningCodec) seal(scope ReasoningScope, kind reasoningKind, data []byte) (string, error) {
	header, err := json.Marshal(reasoningHeader{ScopeMAC: reasoningScopeMAC(c.keys[0], scope), Kind: kind})
	if err != nil {
		return "", err
	}
	sealed := bytes.Join([][]byte{header, data}, []byte("\n"))
	raw := bytes.Join([][]byte{[]byte(reasoningEnvelopeMagic), reasoningMAC(c.keys[0], sealed), sealed}, nil)
	return base64.StdEncoding.EncodeToString(raw), nil
}

func (c *ReasoningCodec) open(scope ReasoningScope, token string) (reasoningKind, []byte, error) {
	token = strings.TrimRight(strings.NewReplacer("-", "+", "_", "/").Replace(token), "=")
	raw, err := base64.RawStdEncoding.Strict().DecodeString(token)
	if err != nil {
		return "", nil, errInvalidReasoning
	}
	rest, ok := bytes.CutPrefix(raw, []byte(reasoningEnvelopeMagic))
	if !ok || len(rest) < sha256.Size {
		return "", nil, errInvalidReasoning
	}
	mac, sealed := rest[:sha256.Size], rest[sha256.Size:]
	var signingKey []byte
	for _, key := range c.keys {
		if hmac.Equal(mac, reasoningMAC(key, sealed)) {
			signingKey = key
			break
		}
	}
	if signingKey == nil {
		return "", nil, errInvalidReasoning
	}
	line, data, ok := bytes.Cut(sealed, []byte("\n"))
	var header reasoningHeader
	if !ok || json.Unmarshal(line, &header) != nil {
		return "", nil, errInvalidReasoning
	}
	if header.Scope != nil {
		if header.ScopeMAC != nil {
			return "", nil, errInvalidReasoning
		}
		if *header.Scope != scope {
			return "", nil, errForeignReasoning
		}
	} else if !hmac.Equal(header.ScopeMAC, reasoningScopeMAC(signingKey, scope)) {
		return "", nil, errForeignReasoning
	}
	return header.Kind, data, nil
}

// isReasoningEnvelope reports whether a value is one this proxy sealed, or
// claims to be.
func isReasoningEnvelope(s string) bool { return strings.HasPrefix(s, reasoningEnvelopePrefix) }

// CanonicalReasoning is opaque reasoning at its place in an assistant turn. A
// decoder sets Token; resolveReasoning replaces it with the artifact, for the
// renderer of the dialect that issued it.
type CanonicalReasoning struct {
	Token string
	Kind  reasoningKind
	Data  []byte
}

func (CanonicalReasoning) isCanonicalPart() {}

// reasoningScope is the upstream of this exchange.
func (c *ExchangeContext) reasoningScope() ReasoningScope {
	return ReasoningScope{Provider: c.ReasoningProvider, Model: c.UpstreamModel, Account: c.ReasoningAccount}
}

// sealReasoning returns the envelope of an artifact this exchange's upstream
// issued. ok is false when envelopes are not configured or there is nothing to
// carry; the caller then applies its dialect's loss.
func (c *ExchangeContext) sealReasoning(kind reasoningKind, data []byte) (token string, ok bool) {
	if c == nil || c.ReasoningCodec == nil || len(data) == 0 || len(data) > maxReasoningArtifactBytes {
		return "", false
	}
	token, err := c.ReasoningCodec.seal(c.reasoningScope(), kind, data)
	return token, err == nil
}

// sealsReasoning reports whether the exchange carries opaque reasoning at all.
func (c *ExchangeContext) sealsReasoning() bool { return c != nil && c.ReasoningCodec != nil }

// reasoningItemToken returns the envelope for a Responses reasoning item. An
// item built from another dialect already holds it; an item from a Responses
// upstream is sealed whole, because the upstream takes back the item it sent.
func (c *ExchangeContext) reasoningItemToken(item *ResponsesReasoningOutputItem) (string, bool) {
	if encrypted := string(item.EncryptedContent); isReasoningEnvelope(encrypted) {
		return encrypted, true
	} else if encrypted == "" {
		return "", false
	}
	raw, err := json.Marshal(item)
	if err != nil {
		return "", false
	}
	return c.sealReasoning(reasoningResponsesItem, raw)
}

// sealedReasoningItem is a reasoning item that holds only an envelope.
func sealedReasoningItem(id, token string) *ResponsesReasoningOutputItem {
	item := &ResponsesReasoningOutputItem{
		ID: id, Type: "reasoning", Status: ResponsesItemCompleted, Summary: []ResponsesReasoningSummary{},
	}
	item.EncryptedContent = wire.NullOmitString(token)
	return item
}

// geminiSignature is the artifact of a signed Gemini part or call.
type geminiSignature struct {
	Signature string  `json:"sig"`
	Text      *string `json:"text,omitempty"`
	Thought   bool    `json:"thought,omitempty"`
	CallID    string  `json:"call,omitempty"`

	// TextInContent marks text already emitted as ordinary client content.
	// Replay consumes that copy before restoring this signed part, so its
	// signature stays on the original text without duplicating the answer.
	TextInContent bool `json:"visible,omitempty"`
}

// resolveReasoning opens the envelopes of a request for the upstream that is
// about to receive it. An artifact another upstream issued, or one a client
// replays after the key was removed, is lost by name: the conversation goes on
// without it. One that does not authenticate is refused.
func resolveReasoning(request *CanonicalRequest, context *ExchangeContext, report *ConversionReport) error {
	retained := request.RetainedTurns
	turns := make([]CanonicalTurn, 0, len(request.Turns))
	for i, turn := range request.Turns {
		parts := make([]CanonicalPart, 0, len(turn.Parts))
		signatures := map[string]string{}
		for j, part := range turn.Parts {
			reasoning, ok := part.(CanonicalReasoning)
			if !ok || reasoning.Token == "" {
				parts = append(parts, part)
				continue
			}
			path := fmt.Sprintf("turns[%d].parts[%d]", i, j)
			err := errForeignReasoning
			if context.ReasoningCodec != nil {
				reasoning.Kind, reasoning.Data, err = context.ReasoningCodec.open(context.reasoningScope(), reasoning.Token)
			}
			switch {
			case errors.Is(err, errForeignReasoning):
				if err := report.Lose(context.lossPolicy(), FeatureAuthenticatedThinking, path, err.Error()); err != nil {
					return err
				}
				continue
			case err != nil:
				return fmt.Errorf("%s: %w", path, err)
			}
			reasoning.Token = ""
			if reasoning.Kind == reasoningGeminiCall {
				var signed geminiSignature
				if err := json.Unmarshal(reasoning.Data, &signed); err != nil {
					return fmt.Errorf("%s: %w", path, errInvalidReasoning)
				}
				signatures[signed.CallID] = signed.Signature
				continue
			}
			parts = append(parts, reasoning)
		}
		for j, part := range parts {
			if call, ok := part.(CanonicalFunctionCall); ok && signatures[call.CallID] != "" {
				call.ThoughtSignature = signatures[call.CallID]
				parts[j] = call
			}
		}
		// A turn that held only reasoning this upstream does not take is not a
		// turn; one the client sent empty is its own affair.
		if len(parts) == 0 && len(turn.Parts) != 0 {
			if i < retained {
				request.RetainedTurns--
			}
			continue
		}
		turn.Parts = parts
		turns = append(turns, turn)
	}
	request.Turns = turns
	return nil
}
