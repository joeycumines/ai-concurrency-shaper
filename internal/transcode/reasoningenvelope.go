package transcode

import (
	"bytes"
	"crypto/aes"
	"crypto/cipher"
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"strings"

	"github.com/joeycumines/ai-concurrency-shaper/internal/transcode/wire"
)

// A reasoning envelope carries an upstream's opaque reasoning artifact through
// a client of another dialect, in the slot that client already replays opaque
// reasoning in, so the artifact returns to the upstream that issued it without
// any state here. The artifact is the upstream's own ciphertext or signature,
// so the envelope authenticates it. The current format also encrypts it, so a
// client transcript does not disclose the artifact or the scope it belongs to.

const (
	reasoningEnvelopeMagicV1 = "acs-reasoning-1"
	reasoningEnvelopeMagicV2 = "acs-reasoning-2"
)

// reasoningEnvelopePrefixV1 and reasoningEnvelopePrefixV2 mark a value this
// proxy owns. A value carrying either never reaches an upstream. The whole
// value is base64, because the Google SDKs type a signature as bytes: they
// decode it and encode it again, in either alphabet. The prefixes are whole
// base64 groups of letters and digits, so they survive that.
var (
	reasoningEnvelopePrefixV1 = base64.StdEncoding.EncodeToString([]byte(reasoningEnvelopeMagicV1))
	reasoningEnvelopePrefixV2 = base64.StdEncoding.EncodeToString([]byte(reasoningEnvelopeMagicV2))
)

// maxReasoningArtifactBytes bounds one sealed artifact.
const maxReasoningArtifactBytes = 1 << 20

// The v2 wire layout, before base64:
//
//	magic (15) | flags (1) | kid (8) | iv (16) | mac (32) | ciphertext
//
// The MAC covers magic, flags, kid, iv and ciphertext, so none of them can be
// altered without detection. flags bit 0 says the sealing process used an
// ephemeral key; every other bit is reserved and must be zero.
const (
	reasoningEnvelopeFlagsOffset      = len(reasoningEnvelopeMagicV2)
	reasoningEnvelopeKeyIDOffset      = reasoningEnvelopeFlagsOffset + 1
	reasoningEnvelopeIVOffset         = reasoningEnvelopeKeyIDOffset + reasoningEnvelopeKeyIDSize
	reasoningEnvelopeMACOffset        = reasoningEnvelopeIVOffset + reasoningEnvelopeIVSize
	reasoningEnvelopeCiphertextOffset = reasoningEnvelopeMACOffset + sha256.Size

	reasoningEnvelopeKeyIDSize = 8
	reasoningEnvelopeIVSize    = 16

	reasoningEnvelopeFlagEphemeral = 0x01
	reasoningEnvelopeFlagReserved  = 0xfe

	// maxSealedReasoningBytes bounds the decoded envelope, including its
	// header and framing, so an oversized client value is rejected before it
	// is decrypted.
	maxSealedReasoningBytes = maxReasoningArtifactBytes + (1 << 16)
)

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

	// inboundCredential binds an envelope to the individual client whose
	// credential the target request forwards. It is deliberately unexported
	// and excluded from JSON: no log, header, or transcript may carry it.
	inboundCredential string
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

	// errEphemeralReasoning wraps errForeignReasoning so the loss policy still
	// treats it as a foreign artifact, while logging and metrics can name the
	// operational cause: the envelope was sealed by another ephemeral process
	// key, such as before a restart or on another replica.
	errEphemeralReasoning = fmt.Errorf(
		"%w: the envelope was sealed by another ephemeral process key (for example before a restart or by another replica); configure a shared -transcode-envelope-key to preserve reasoning across restarts and replicas",
		errForeignReasoning,
	)

	// errKeylessReasoning is the diagnostic form of the disabled codec's
	// foreign-scope decision.
	errKeylessReasoning = fmt.Errorf(
		"%w: reasoning envelopes are disabled (-transcode-envelope-key none)",
		errForeignReasoning,
	)
)

// Reasoning-envelope miss reasons reported to the optional miss observer.
const (
	ReasoningEnvelopeMissKeyless              = "keyless"
	ReasoningEnvelopeMissEphemeralKeyMismatch = "ephemeral_key_mismatch"
	ReasoningEnvelopeMissForeignScope         = "foreign_scope"
)

// reasoningKey is one master key's v2 subkeys, plus the raw key v1 envelopes
// were sealed with. The v1 bytes are kept exactly as issued.
type reasoningKey struct {
	master   []byte
	kid      [8]byte
	encKey   []byte
	macKey   []byte
	scopeKey []byte
}

// reasoningKeyID returns the 8-byte identifier a master key seals under.
func reasoningKeyID(master []byte) (kid [8]byte) {
	copy(kid[:], reasoningSubkey(master, "kid"))
	return kid
}

// reasoningSubkey derives one domain-separated subkey from a master key.
func reasoningSubkey(master []byte, domain string) []byte {
	h := hmac.New(sha256.New, master)
	h.Write([]byte(reasoningEnvelopeMagicV2))
	h.Write([]byte{0})
	h.Write([]byte(domain))
	return h.Sum(nil)
}

func newReasoningKey(master []byte) reasoningKey {
	return reasoningKey{
		master:   bytes.Clone(master),
		kid:      reasoningKeyID(master),
		encKey:   reasoningSubkey(master, "enc"),
		macKey:   reasoningSubkey(master, "mac"),
		scopeKey: reasoningSubkey(master, "scope"),
	}
}

// ReasoningCodec seals with its first key and verifies with every key, so a key
// can be rotated while conversations sealed under the old one continue.
type ReasoningCodec struct {
	keys []reasoningKey
	// ephemeral marks a process-scoped key that is not shared with any other
	// process. An envelope this process cannot identify under an ephemeral
	// codec is stale, not hostile, so it degrades instead of refusing.
	ephemeral bool
	// siblingKids are the identifiers of other providers' configured keys in
	// the same process. A non-ephemeral envelope from such a key belongs to a
	// different provider, not to a misconfigured cluster, so it degrades.
	siblingKids map[[8]byte]struct{}
}

// Ephemeral reports whether the codec seals with a process-scoped ephemeral
// key. It is used for startup observability, never to weaken verification.
func (c *ReasoningCodec) Ephemeral() bool { return c != nil && c.ephemeral }

// KeyCount returns the number of keys in the codec.
func (c *ReasoningCodec) KeyCount() int {
	if c == nil {
		return 0
	}
	return len(c.keys)
}

// NewReasoningCodec returns a codec over at least one non-empty key. The
// constructor does not impose a minimum length (tests and programmatic callers
// use short labels); configuration enforces the 256-bit floor for operators.
func NewReasoningCodec(keys ...[]byte) (*ReasoningCodec, error) {
	return newReasoningCodec(false, nil, keys)
}

// NewEphemeralReasoningCodec returns a codec over one fresh 256-bit random
// key. The key exists only in this process: zero disk writes, zero environment
// reads, and it works under a read-only root filesystem. A restart or another
// replica cannot open its envelopes, which degrade observably.
func NewEphemeralReasoningCodec() (*ReasoningCodec, error) {
	key := make([]byte, 32)
	if _, err := io.ReadFull(rand.Reader, key); err != nil {
		return nil, fmt.Errorf("generate an ephemeral reasoning envelope key: %w", err)
	}
	return newReasoningCodec(true, nil, [][]byte{key})
}

// NewReasoningCodecWithSiblingKeys returns a codec over keys that treats an
// envelope sealed by a sibling key as foreign rather than invalid. The sibling
// keys are only used for their identifiers; the codec holds no material that
// can open them.
func NewReasoningCodecWithSiblingKeys(siblingKeys [][]byte, keys ...[]byte) (*ReasoningCodec, error) {
	if len(siblingKeys) == 0 {
		return NewReasoningCodec(keys...)
	}
	siblings := make(map[[8]byte]struct{}, len(siblingKeys))
	for _, key := range siblingKeys {
		if len(key) == 0 {
			continue
		}
		siblings[reasoningKeyID(key)] = struct{}{}
	}
	return newReasoningCodec(false, siblings, keys)
}

func newReasoningCodec(ephemeral bool, siblings map[[8]byte]struct{}, keys [][]byte) (*ReasoningCodec, error) {
	if len(keys) == 0 {
		return nil, errors.New("a reasoning codec needs a key")
	}
	c := &ReasoningCodec{ephemeral: ephemeral, siblingKids: siblings}
	for _, key := range keys {
		if len(key) == 0 {
			return nil, errors.New("a reasoning envelope key is empty")
		}
		c.keys = append(c.keys, newReasoningKey(key))
	}
	return c, nil
}

// reasoningMACV1 is the v1 envelope MAC: the raw master key over the magic and
// the sealed bytes. It is kept byte-identical so issued envelopes still open.
func reasoningMACV1(key, sealed []byte) []byte {
	h := hmac.New(sha256.New, key)
	h.Write([]byte(reasoningEnvelopeMagicV1))
	h.Write(sealed)
	return h.Sum(nil)
}

// reasoningScopeMACV1 is the v1 private scope binding over three fields. Its
// bytes are frozen with the v1 format.
func reasoningScopeMACV1(key []byte, scope ReasoningScope) []byte {
	return reasoningScopeMAC(key, reasoningEnvelopeMagicV1, scope.Provider, scope.Model, scope.Account)
}

// reasoningScopeMACV2 binds the v2 envelope to the provider, upstream model,
// credential source and, when the target request authenticates with the
// client's own credential, that credential. The inbound value is folded in
// here, per candidate key, so a retained old key keeps opening its own
// envelopes across a rotation.
func reasoningScopeMACV2(key []byte, scope ReasoningScope) []byte {
	return reasoningScopeMAC(key, reasoningEnvelopeMagicV2, scope.Provider, scope.Model, scope.Account, scope.inboundCredential)
}

// reasoningScopeMAC hides private scope values without allowing offline
// guesses of credential configuration. The domain differs from the envelope
// MAC; length prefixes preserve arbitrary strings and field boundaries.
func reasoningScopeMAC(key []byte, magic string, fields ...string) []byte {
	h := hmac.New(sha256.New, key)
	h.Write([]byte(magic + "\x00scope\x00"))
	var size [8]byte
	for _, field := range fields {
		binary.BigEndian.PutUint64(size[:], uint64(len(field)))
		h.Write(size[:])
		h.Write([]byte(field))
	}
	return h.Sum(nil)
}

// sameReasoningScopeV1 compares the scope fields a v1 envelope recorded. A v1
// envelope never bound an inbound credential, so that field is not part of the
// comparison.
func sameReasoningScopeV1(recorded ReasoningScope, scope ReasoningScope) bool {
	return recorded.Provider == scope.Provider &&
		recorded.Model == scope.Model &&
		recorded.Account == scope.Account
}

// seal returns base64(magic, flags, kid, iv, mac, ciphertext). The plaintext
// is header, newline, artifact, encrypted with AES-256-CTR; the MAC covers the
// whole fixed prefix and the ciphertext.
func (c *ReasoningCodec) seal(scope ReasoningScope, kind reasoningKind, data []byte) (string, error) {
	key := &c.keys[0]
	header, err := json.Marshal(reasoningHeader{ScopeMAC: reasoningScopeMACV2(key.scopeKey, scope), Kind: kind})
	if err != nil {
		return "", err
	}
	plain := bytes.Join([][]byte{header, data}, []byte("\n"))

	flags := byte(0)
	if c.ephemeral {
		flags = reasoningEnvelopeFlagEphemeral
	}
	iv := make([]byte, reasoningEnvelopeIVSize)
	if _, err := io.ReadFull(rand.Reader, iv); err != nil {
		return "", fmt.Errorf("generate a reasoning envelope IV: %w", err)
	}
	block, err := aes.NewCipher(key.encKey)
	if err != nil {
		return "", err
	}
	ciphertext := make([]byte, len(plain))
	cipher.NewCTR(block, iv).XORKeyStream(ciphertext, plain)

	raw := make([]byte, reasoningEnvelopeCiphertextOffset, reasoningEnvelopeCiphertextOffset+len(ciphertext))
	copy(raw[0:], reasoningEnvelopeMagicV2)
	raw[reasoningEnvelopeFlagsOffset] = flags
	copy(raw[reasoningEnvelopeKeyIDOffset:], key.kid[:])
	copy(raw[reasoningEnvelopeIVOffset:], iv)
	h := hmac.New(sha256.New, key.macKey)
	h.Write(raw[:reasoningEnvelopeMACOffset])
	h.Write(ciphertext)
	copy(raw[reasoningEnvelopeMACOffset:], h.Sum(nil))
	raw = append(raw, ciphertext...)
	return base64.StdEncoding.EncodeToString(raw), nil
}

// open verifies and opens a v1 or v2 envelope for scope. It verifies the MAC
// before it decrypts or parses any JSON, and it never decrypts an envelope
// whose key identifier it does not hold.
func (c *ReasoningCodec) open(scope ReasoningScope, token string) (reasoningKind, []byte, error) {
	raw, err := decodeReasoningEnvelope(token)
	if err != nil || len(raw) > maxSealedReasoningBytes {
		return "", nil, errInvalidReasoning
	}
	switch {
	case bytes.HasPrefix(raw, []byte(reasoningEnvelopeMagicV2)):
		return c.openV2(scope, raw)
	case bytes.HasPrefix(raw, []byte(reasoningEnvelopeMagicV1)):
		return c.openV1(scope, raw)
	default:
		return "", nil, errInvalidReasoning
	}
}

// decodeReasoningEnvelope accepts the standard and URL-safe base64 alphabets,
// with or without padding, because SDKs may re-encode a signature.
func decodeReasoningEnvelope(token string) ([]byte, error) {
	token = strings.TrimRight(strings.NewReplacer("-", "+", "_", "/").Replace(token), "=")
	return base64.RawStdEncoding.Strict().DecodeString(token)
}

func (c *ReasoningCodec) openV2(scope ReasoningScope, raw []byte) (reasoningKind, []byte, error) {
	if len(raw) < reasoningEnvelopeCiphertextOffset {
		return "", nil, errInvalidReasoning
	}
	flags := raw[reasoningEnvelopeFlagsOffset]
	if flags&reasoningEnvelopeFlagReserved != 0 {
		return "", nil, errInvalidReasoning
	}
	var kid [8]byte
	copy(kid[:], raw[reasoningEnvelopeKeyIDOffset:])
	iv := raw[reasoningEnvelopeIVOffset:reasoningEnvelopeMACOffset]
	mac := raw[reasoningEnvelopeMACOffset:reasoningEnvelopeCiphertextOffset]
	ciphertext := raw[reasoningEnvelopeCiphertextOffset:]

	matchedKid := false
	for i := range c.keys {
		key := &c.keys[i]
		if key.kid != kid {
			continue
		}
		matchedKid = true
		h := hmac.New(sha256.New, key.macKey)
		h.Write(raw[:reasoningEnvelopeMACOffset])
		h.Write(ciphertext)
		if !hmac.Equal(mac, h.Sum(nil)) {
			continue
		}
		return openVerifiedV2(key, iv, ciphertext, scope)
	}
	if matchedKid {
		// The key identifier names a key we hold, but the MAC does not
		// verify: this envelope was altered.
		return "", nil, errInvalidReasoning
	}

	// The key identifier names no key we hold. An ephemeral envelope (either
	// sealed by an ephemeral codec, or opened by one) is stale rather than
	// hostile, so it degrades. A sibling provider's key is likewise a
	// legitimate artifact that belongs elsewhere. Any other unknown key names
	// a cluster misconfiguration, which must fail loudly.
	if c.ephemeral || flags&reasoningEnvelopeFlagEphemeral != 0 {
		return "", nil, errEphemeralReasoning
	}
	if _, ok := c.siblingKids[kid]; ok {
		return "", nil, errForeignReasoning
	}
	return "", nil, errInvalidReasoning
}

func openVerifiedV2(key *reasoningKey, iv, ciphertext []byte, scope ReasoningScope) (reasoningKind, []byte, error) {
	block, err := aes.NewCipher(key.encKey)
	if err != nil {
		return "", nil, errInvalidReasoning
	}
	plain := make([]byte, len(ciphertext))
	cipher.NewCTR(block, iv).XORKeyStream(plain, ciphertext)

	line, data, ok := bytes.Cut(plain, []byte("\n"))
	if !ok {
		return "", nil, errInvalidReasoning
	}
	var header reasoningHeader
	if json.Unmarshal(line, &header) != nil {
		return "", nil, errInvalidReasoning
	}
	if header.Scope != nil || len(header.ScopeMAC) != sha256.Size || header.Kind == "" {
		return "", nil, errInvalidReasoning
	}
	if !hmac.Equal(header.ScopeMAC, reasoningScopeMACV2(key.scopeKey, scope)) {
		return "", nil, errForeignReasoning
	}
	return header.Kind, data, nil
}

func (c *ReasoningCodec) openV1(scope ReasoningScope, raw []byte) (reasoningKind, []byte, error) {
	rest := raw[len(reasoningEnvelopeMagicV1):]
	if len(rest) < sha256.Size {
		return "", nil, errInvalidReasoning
	}
	mac, sealed := rest[:sha256.Size], rest[sha256.Size:]
	var signingKey *reasoningKey
	for i := range c.keys {
		if hmac.Equal(mac, reasoningMACV1(c.keys[i].master, sealed)) {
			signingKey = &c.keys[i]
			break
		}
	}
	if signingKey == nil {
		if c.ephemeral {
			return "", nil, errEphemeralReasoning
		}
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
		if !sameReasoningScopeV1(*header.Scope, scope) {
			return "", nil, errForeignReasoning
		}
	} else if !hmac.Equal(header.ScopeMAC, reasoningScopeMACV1(signingKey.master, scope)) {
		return "", nil, errForeignReasoning
	}
	return header.Kind, data, nil
}

// isReasoningEnvelope reports whether a value is one this proxy sealed, or
// claims to be.
func isReasoningEnvelope(s string) bool {
	return strings.HasPrefix(s, reasoningEnvelopePrefixV1) || strings.HasPrefix(s, reasoningEnvelopePrefixV2)
}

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
	return ReasoningScope{
		Provider:          c.ReasoningProvider,
		Model:             c.UpstreamModel,
		Account:           c.ReasoningAccount,
		inboundCredential: c.inboundCredential.Value,
	}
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

// reasoningEnvelopeMissReason classifies a dropped envelope for logs and the
// miss counter.
func reasoningEnvelopeMissReason(err error) string {
	switch {
	case errors.Is(err, errKeylessReasoning):
		return ReasoningEnvelopeMissKeyless
	case errors.Is(err, errEphemeralReasoning):
		return ReasoningEnvelopeMissEphemeralKeyMismatch
	default:
		return ReasoningEnvelopeMissForeignScope
	}
}

// noteReasoningEnvelopeMiss reports the operational cause of a dropped
// envelope to the exchange observer, if any.
func (c *ExchangeContext) noteReasoningEnvelopeMiss(reason string) {
	if c == nil || c.envelopeMiss == nil {
		return
	}
	c.envelopeMiss(reason)
}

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
			err := errKeylessReasoning
			if context.ReasoningCodec != nil {
				reasoning.Kind, reasoning.Data, err = context.ReasoningCodec.open(context.reasoningScope(), reasoning.Token)
			}
			switch {
			case errors.Is(err, errForeignReasoning):
				reason := reasoningEnvelopeMissReason(err)
				context.noteReasoningEnvelopeMiss(reason)
				if err := report.loseWithCause(context.lossPolicy(), FeatureAuthenticatedThinking, path, err.Error(), reason); err != nil {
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
