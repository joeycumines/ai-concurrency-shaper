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
	"maps"
	"strings"

	"github.com/joeycumines/ai-concurrency-shaper/internal/transcode/wire"
)

// A reasoning envelope carries an upstream's opaque reasoning artifact through
// a client of another dialect, in the slot that client already replays opaque
// reasoning in, so the artifact returns to the upstream that issued it without
// any state here. The envelope encrypts and authenticates the artifact and its
// scope binding so a client transcript discloses neither.

const reasoningEnvelopeMagic = "acs-reasoning-2"

// reasoningEnvelopePrefix marks a value this proxy owns. A value carrying it
// never reaches an upstream. The whole value is base64, because the Google SDKs
// type a signature as bytes: they decode it and encode it again, in either
// alphabet. The prefix is five whole base64 groups of letters and digits, so it
// survives that.
var reasoningEnvelopePrefix = base64.StdEncoding.EncodeToString([]byte(reasoningEnvelopeMagic))

// maxReasoningArtifactBytes bounds one sealed artifact.
const maxReasoningArtifactBytes = 1 << 20

// The wire layout, before base64:
//
//	magic (15) | flags (1) | kid (8) | iv (16) | mac (32) | ciphertext
//
// The MAC covers magic, flags, kid, iv, and ciphertext, so changes to any of
// them cannot pass authentication. flags bit 0 marks an ephemeral sealing
// key; until the MAC verifies, it is only a hint for choosing an unknown-key
// loss. Every other bit is reserved and must be zero.
//
// The decrypted plaintext uses fixed binary framing (no JSON in the envelope
// header):
//
//	scopeMAC (32) | kind (1) | artifact (>= 1 byte)
const (
	reasoningEnvelopeFlagsOffset      = len(reasoningEnvelopeMagic)
	reasoningEnvelopeKeyIDOffset      = reasoningEnvelopeFlagsOffset + 1
	reasoningEnvelopeIVOffset         = reasoningEnvelopeKeyIDOffset + reasoningEnvelopeKeyIDSize
	reasoningEnvelopeMACOffset        = reasoningEnvelopeIVOffset + reasoningEnvelopeIVSize
	reasoningEnvelopeCiphertextOffset = reasoningEnvelopeMACOffset + sha256.Size

	reasoningEnvelopeKeyIDSize           = 8
	reasoningEnvelopeIVSize              = 16
	reasoningEnvelopePlaintextHeaderSize = sha256.Size + 1

	reasoningEnvelopeFlagEphemeral = 0x01
	reasoningEnvelopeFlagReserved  = 0xfe

	// minReasoningPlaintextBytes is the smallest valid plaintext: the 33-byte
	// binary header plus at least one artifact byte. Any shorter ciphertext is
	// provably truncated and must be refused with 400 before unknown-kid
	// degradation can run.
	minReasoningPlaintextBytes = reasoningEnvelopePlaintextHeaderSize + 1

	// maxSealedReasoningBytes is the exact decoded ceiling for an artifact of
	// maxReasoningArtifactBytes. maxEncodedReasoningBytes is its base64-encoded
	// ceiling, checked before any decode allocation runs.
	maxSealedReasoningBytes  = reasoningEnvelopeCiphertextOffset + reasoningEnvelopePlaintextHeaderSize + maxReasoningArtifactBytes
	maxEncodedReasoningBytes = ((maxSealedReasoningBytes + 2) / 3) * 4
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

const (
	reasoningKindWireAnthropicBlock byte = 1 + iota
	reasoningKindWireResponsesItem
	reasoningKindWireGeminiPart
	reasoningKindWireGeminiCall
	reasoningKindWireInteractionStep
)

func encodeReasoningKind(kind reasoningKind) (byte, bool) {
	switch kind {
	case reasoningAnthropicBlock:
		return reasoningKindWireAnthropicBlock, true
	case reasoningResponsesItem:
		return reasoningKindWireResponsesItem, true
	case reasoningGeminiPart:
		return reasoningKindWireGeminiPart, true
	case reasoningGeminiCall:
		return reasoningKindWireGeminiCall, true
	case reasoningInteractionStep:
		return reasoningKindWireInteractionStep, true
	default:
		return 0, false
	}
}

func decodeReasoningKind(b byte) (reasoningKind, bool) {
	switch b {
	case reasoningKindWireAnthropicBlock:
		return reasoningAnthropicBlock, true
	case reasoningKindWireResponsesItem:
		return reasoningResponsesItem, true
	case reasoningKindWireGeminiPart:
		return reasoningGeminiPart, true
	case reasoningKindWireGeminiCall:
		return reasoningGeminiCall, true
	case reasoningKindWireInteractionStep:
		return reasoningInteractionStep, true
	default:
		return "", false
	}
}

// ReasoningScope is the upstream an artifact belongs to: another one could not
// verify or decrypt it. Account identifies the credential source and may hold
// private configuration, such as a credential helper's arguments. The codec
// exposes only a keyed binding of the scope.
type ReasoningScope struct {
	Provider string
	Model    string
	Account  string

	// inboundCredential binds an envelope to the individual client whose
	// credential the target request forwards. It is deliberately unexported:
	// no log, header, or transcript may carry it.
	inboundCredential string
}

var (
	errForeignReasoning = errors.New("the reasoning cannot be replayed in this upstream scope")
	errInvalidReasoning = errors.New("the reasoning envelope is not authentic")

	// errEphemeralReasoning wraps errForeignReasoning so the loss policy still
	// treats it as a foreign artifact. The classification describes the loss
	// policy selected for an unavailable key, not an authenticated origin: the
	// active codec may be ephemeral, or an unverified flag may claim it was.
	errEphemeralReasoning = fmt.Errorf(
		"%w: the envelope's key identifier is unavailable; the active codec or unverified envelope flag selects ephemeral-key loss, so authenticity was not checked (possible causes include a restart, another replica, switching between ephemeral and explicit keys, or an altered envelope); configure a shared -transcode-envelope-key to preserve reasoning across restarts and replicas",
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

// reasoningKey holds one master key's domain-separated subkeys. The raw master
// key is not retained after derivation.
type reasoningKey struct {
	kid      [8]byte
	block    cipher.Block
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
	h.Write([]byte(reasoningEnvelopeMagic))
	h.Write([]byte{0})
	h.Write([]byte(domain))
	return h.Sum(nil)
}

func newReasoningKey(master []byte) reasoningKey {
	encKey := reasoningSubkey(master, "enc")
	block, err := aes.NewCipher(encKey)
	clear(encKey)
	if err != nil {
		// reasoningSubkey always returns sha256.Size (32) bytes, a valid AES-256 key.
		panic(err)
	}
	return reasoningKey{
		kid:      reasoningKeyID(master),
		block:    block,
		macKey:   reasoningSubkey(master, "mac"),
		scopeKey: reasoningSubkey(master, "scope"),
	}
}

// ReasoningCodec seals with its first key and verifies with every key, so a key
// can be rotated while conversations sealed under the old one continue.
type ReasoningCodec struct {
	keys []reasoningKey
	// ephemeral marks a process-scoped key that is not shared with any other
	// process. Unknown key identifiers select an observable loss so a restart
	// need not fail the turn. This cannot distinguish stale from altered input.
	ephemeral bool
	// siblingKids are the identifiers of other providers' configured keys in
	// the same process. An envelope naming one selects a foreign-scope loss.
	// The identifier alone does not authenticate the envelope or its origin.
	siblingKids map[[8]byte]struct{}
}

// Ephemeral reports whether the codec seals with a process-scoped ephemeral
// key. Restoring an artifact still requires MAC and scope verification.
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
// key. Optional siblingKeys register other providers' configured keys in the
// same process so envelopes sealed by those explicit providers classify as
// foreign_scope rather than ephemeral_key_mismatch. The key exists only in
// this process: zero disk writes, zero environment reads, and it works under a
// read-only root filesystem. A restart or another replica cannot open its
// envelopes, which degrade observably.
func NewEphemeralReasoningCodec(siblingKeys ...[]byte) (*ReasoningCodec, error) {
	key := make([]byte, 32)
	if _, err := io.ReadFull(rand.Reader, key); err != nil {
		return nil, fmt.Errorf("generate an ephemeral reasoning envelope key: %w", err)
	}
	return newReasoningCodec(true, siblingKeyIDSet(siblingKeys), [][]byte{key})
}

// NewReasoningCodecWithSiblingKeys returns a codec over keys that treats an
// envelope naming a sibling key as a foreign-scope loss rather than invalid.
// The sibling keys are only used for their identifiers; the codec holds no
// material that can authenticate or open those envelopes.
func NewReasoningCodecWithSiblingKeys(siblingKeys [][]byte, keys ...[]byte) (*ReasoningCodec, error) {
	if len(siblingKeys) == 0 {
		return NewReasoningCodec(keys...)
	}
	return newReasoningCodec(false, siblingKeyIDSet(siblingKeys), keys)
}

// WithSiblingCodecs returns a copy of c that also recognizes each sibling
// codec's key identifiers as foreign rather than invalid or ephemeral. Neither
// c nor any sibling is mutated, and c's own key identifiers are excluded from
// the sibling set.
func (c *ReasoningCodec) WithSiblingCodecs(siblings ...*ReasoningCodec) *ReasoningCodec {
	if c == nil || len(siblings) == 0 {
		return c
	}
	kids := make(map[[8]byte]struct{}, len(c.siblingKids)+len(siblings))
	maps.Copy(kids, c.siblingKids)
	for _, sibling := range siblings {
		if sibling == nil {
			continue
		}
		for i := range sibling.keys {
			kids[sibling.keys[i].kid] = struct{}{}
		}
	}
	for i := range c.keys {
		delete(kids, c.keys[i].kid)
	}
	if len(kids) == 0 {
		kids = nil
	}
	out := *c
	out.siblingKids = kids
	return &out
}

func siblingKeyIDSet(siblingKeys [][]byte) map[[8]byte]struct{} {
	if len(siblingKeys) == 0 {
		return nil
	}
	siblings := make(map[[8]byte]struct{}, len(siblingKeys))
	for _, key := range siblingKeys {
		if len(key) == 0 {
			continue
		}
		siblings[reasoningKeyID(key)] = struct{}{}
	}
	if len(siblings) == 0 {
		return nil
	}
	return siblings
}

func newReasoningCodec(ephemeral bool, siblings map[[8]byte]struct{}, keys [][]byte) (*ReasoningCodec, error) {
	if len(keys) == 0 {
		return nil, errors.New("a reasoning codec needs a key")
	}
	c := &ReasoningCodec{ephemeral: ephemeral}
	for _, key := range keys {
		if len(key) == 0 {
			return nil, errors.New("a reasoning envelope key is empty")
		}
		c.keys = append(c.keys, newReasoningKey(key))
	}
	if len(siblings) > 0 {
		kids := make(map[[8]byte]struct{}, len(siblings))
		maps.Copy(kids, siblings)
		for i := range c.keys {
			delete(kids, c.keys[i].kid)
		}
		if len(kids) > 0 {
			c.siblingKids = kids
		}
	}
	return c, nil
}

// reasoningScopeMAC binds an envelope to the provider, upstream model,
// credential source, and — when target auth forwards the client's own
// credential — that credential. The inbound value is folded in here, per
// candidate key, so a retained old key keeps opening its own envelopes across a
// rotation. Length prefixes preserve arbitrary strings and field boundaries.
func reasoningScopeMAC(key []byte, scope ReasoningScope) []byte {
	h := hmac.New(sha256.New, key)
	h.Write([]byte(reasoningEnvelopeMagic + "\x00scope\x00"))
	var size [8]byte
	for _, field := range [4]string{scope.Provider, scope.Model, scope.Account, scope.inboundCredential} {
		binary.BigEndian.PutUint64(size[:], uint64(len(field)))
		h.Write(size[:])
		h.Write([]byte(field))
	}
	return h.Sum(nil)
}

// seal returns base64(magic, flags, kid, iv, mac, ciphertext). The plaintext
// is scopeMAC (32) | kind (1) | artifact, encrypted with AES-256-CTR; the MAC
// covers the whole fixed prefix and the ciphertext.
func (c *ReasoningCodec) seal(scope ReasoningScope, kind reasoningKind, data []byte) (string, error) {
	kindByte, ok := encodeReasoningKind(kind)
	if !ok {
		return "", fmt.Errorf("unknown reasoning envelope kind %q", kind)
	}
	if len(data) == 0 || len(data) > maxReasoningArtifactBytes {
		return "", fmt.Errorf("reasoning envelope artifact size %d out of bounds", len(data))
	}
	key := &c.keys[0]
	plain := make([]byte, reasoningEnvelopePlaintextHeaderSize+len(data))
	copy(plain[:sha256.Size], reasoningScopeMAC(key.scopeKey, scope))
	plain[sha256.Size] = kindByte
	copy(plain[reasoningEnvelopePlaintextHeaderSize:], data)

	flags := byte(0)
	if c.ephemeral {
		flags = reasoningEnvelopeFlagEphemeral
	}
	raw := make([]byte, reasoningEnvelopeCiphertextOffset+len(plain))
	copy(raw[0:], reasoningEnvelopeMagic)
	raw[reasoningEnvelopeFlagsOffset] = flags
	copy(raw[reasoningEnvelopeKeyIDOffset:], key.kid[:])
	iv := raw[reasoningEnvelopeIVOffset:reasoningEnvelopeMACOffset]
	if _, err := io.ReadFull(rand.Reader, iv); err != nil {
		clear(plain)
		return "", fmt.Errorf("generate a reasoning envelope IV: %w", err)
	}
	ciphertext := raw[reasoningEnvelopeCiphertextOffset:]
	cipher.NewCTR(key.block, iv).XORKeyStream(ciphertext, plain)
	clear(plain)

	h := hmac.New(sha256.New, key.macKey)
	h.Write(raw[:reasoningEnvelopeMACOffset])
	h.Write(ciphertext)
	copy(raw[reasoningEnvelopeMACOffset:reasoningEnvelopeCiphertextOffset], h.Sum(nil))
	return base64.StdEncoding.EncodeToString(raw), nil
}

// open verifies and opens an envelope for scope. It verifies the MAC before
// decrypting, and it never decrypts an envelope whose key identifier it does
// not hold.
func (c *ReasoningCodec) open(scope ReasoningScope, token string) (reasoningKind, []byte, error) {
	if len(token) > maxEncodedReasoningBytes {
		return "", nil, errInvalidReasoning
	}
	raw, err := decodeReasoningEnvelope(token)
	if err != nil || len(raw) > maxSealedReasoningBytes ||
		len(raw) < reasoningEnvelopeCiphertextOffset+minReasoningPlaintextBytes ||
		!bytes.HasPrefix(raw, []byte(reasoningEnvelopeMagic)) {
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
		return openVerified(key, iv, ciphertext, scope)
	}
	if matchedKid {
		// The key identifier names a key we hold, but the MAC does not
		// verify. A loss hint must not override this authentication failure.
		return "", nil, errInvalidReasoning
	}

	// The key identifier names no key we hold. Check same-process sibling
	// providers before ephemeral fallback so moving a conversation between an
	// explicit-key provider and an ephemeral sibling reports foreign_scope
	// rather than ephemeral_key_mismatch. These public hints select only the
	// loss category: without a matching key, stale and altered envelopes cannot
	// be distinguished. Neither path authenticates or decrypts the artifact.
	// An explicit codec refuses an unknown key without either loss hint.
	if _, ok := c.siblingKids[kid]; ok {
		return "", nil, errForeignReasoning
	}
	if c.ephemeral || flags&reasoningEnvelopeFlagEphemeral != 0 {
		return "", nil, errEphemeralReasoning
	}
	return "", nil, errInvalidReasoning
}

// decodeReasoningEnvelope accepts the standard and URL-safe base64 alphabets,
// with or without padding, because SDKs may re-encode a signature. It rejects
// embedded line breaks, mixed alphabets, and invalid padding without
// allocating an intermediate normalized copy.
func decodeReasoningEnvelope(token string) ([]byte, error) {
	if len(token) == 0 || len(token) > maxEncodedReasoningBytes {
		return nil, errInvalidReasoning
	}
	if strings.ContainsAny(token, "\r\n") {
		return nil, errInvalidReasoning
	}
	hasStd := strings.ContainsAny(token, "+/")
	hasURL := strings.ContainsAny(token, "-_")
	if hasStd && hasURL {
		return nil, errInvalidReasoning
	}
	padded := strings.HasSuffix(token, "=")
	switch {
	case hasURL && padded:
		return base64.URLEncoding.Strict().DecodeString(token)
	case hasURL:
		return base64.RawURLEncoding.Strict().DecodeString(token)
	case padded:
		return base64.StdEncoding.Strict().DecodeString(token)
	default:
		return base64.RawStdEncoding.Strict().DecodeString(token)
	}
}

func openVerified(key *reasoningKey, iv, ciphertext []byte, scope ReasoningScope) (reasoningKind, []byte, error) {
	if len(ciphertext) < minReasoningPlaintextBytes {
		return "", nil, errInvalidReasoning
	}
	plain := make([]byte, len(ciphertext))
	cipher.NewCTR(key.block, iv).XORKeyStream(plain, ciphertext)

	scopeMAC := plain[:sha256.Size]
	kind, ok := decodeReasoningKind(plain[sha256.Size])
	if !ok {
		clear(plain)
		return "", nil, errInvalidReasoning
	}
	if !hmac.Equal(scopeMAC, reasoningScopeMAC(key.scopeKey, scope)) {
		clear(plain)
		return "", nil, errForeignReasoning
	}
	data := plain[reasoningEnvelopePlaintextHeaderSize:]
	clear(plain[:reasoningEnvelopePlaintextHeaderSize])
	return kind, data, nil
}

// isReasoningEnvelope reports whether a value is one this proxy sealed, or
// claims to be.
func isReasoningEnvelope(s string) bool {
	return strings.HasPrefix(s, reasoningEnvelopePrefix)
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
// without it. Known-key authentication failures are refused; unavailable keys
// follow the codec's loss classification without restoring any artifact.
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
