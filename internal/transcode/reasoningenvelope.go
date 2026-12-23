package transcode

import (
	"context"
	"crypto/rand"
	"errors"
	"fmt"
	"maps"
	"slices"
	"time"
)

// Reasoning-envelope miss reasons reported to the optional miss observer.
const (
	ReasoningEnvelopeMissKeyless              = "keyless"
	ReasoningEnvelopeMissEphemeralKeyMismatch = "ephemeral_key_mismatch"
	ReasoningEnvelopeMissForeignScope         = "foreign_scope"
	ReasoningEnvelopeMissSizeLimit            = "size_limit_exceeded"
	ReasoningEnvelopeMissThinkingRunGapPruned = "thinking_run_gap_pruned"
)

// Envelope operation and outcome labels for the metrics families.
const (
	EnvelopeOpSeal = "seal"
	EnvelopeOpOpen = "open"

	EnvelopeOutcomeOK     = "ok"
	EnvelopeOutcomeMiss   = "miss"
	EnvelopeOutcomeReject = "reject"
)

// EnvelopeEvent is one observed reasoning-envelope operation. Reason is the
// miss or rejection reason (empty on success) and Bytes is the encoded
// envelope size, or the decoded artifact size for a seal miss.
type EnvelopeEvent struct {
	Op      string
	Outcome string
	Reason  string
	Bytes   int
}

// EnvelopeObserver receives envelope events for metrics. Implementations must
// be safe for concurrent use.
type EnvelopeObserver interface {
	ObserveEnvelope(EnvelopeEvent)
}

var (
	errForeignReasoning = errors.New("the reasoning cannot be replayed in this upstream scope")
	errInvalidReasoning = errors.New("the reasoning envelope is not authentic")

	// errEphemeralReasoning wraps errForeignReasoning so the loss policy still
	// treats it as a foreign artifact. The classification describes the loss
	// policy selected for an unavailable key, not an authenticated origin.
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

	// errSiblingReasoning marks an envelope naming a key another provider in
	// the same process holds: a foreign scope, never an invalid envelope.
	errSiblingReasoning = fmt.Errorf(
		"%w: the envelope names a key another provider in this process holds",
		errForeignReasoning,
	)
)

// ReasoningCodec is one provider's resolved envelope configuration over one
// keyring snapshot: the shared v2 format settings plus the sibling identifiers
// that only influence loss classification.
type ReasoningCodec struct {
	keyring EnvelopeKeys

	// siblingKids are other providers' configured key identifiers in the same
	// process. An envelope naming one is a foreign-scope loss, not an
	// unknown-key one. The identifier alone authenticates nothing.
	siblingKids map[[8]byte]struct{}

	// Mode is inline, reference, or hybrid.
	Mode string
	// Pad enables authenticated Padme padding.
	Pad bool
	// MaxAge bounds how old an envelope may be (0 = unlimited).
	MaxAge time.Duration
	// BindPrefix binds a sealed envelope to the preceding visible history.
	BindPrefix bool
	// MaxRequestBytes bounds the envelope work one request may trigger, in
	// byte-equivalents (decoded tokens, fetched store records, per-open
	// overhead, and prefix-digest bytes).
	MaxRequestBytes int
	// MaxArtifactBytes bounds the decoded payload of one sealed artifact.
	MaxArtifactBytes int

	// Store, when set, backs reference and hybrid transport. StoreTTL bounds
	// every stored record; SpillBytes is the hybrid threshold on the encoded
	// inline size; SingleUse deletes a record after its first authorized open.
	Store      ReasoningReferenceStore
	StoreTTL   time.Duration
	SpillBytes int
	SingleUse  bool
}

// NewEphemeralReasoningCodec returns a codec over one fresh 256-bit random key.
// The key exists only in this process: a restart or another replica cannot open
// its envelopes, which degrade observably.
func NewEphemeralReasoningCodec(siblingKeys ...[]byte) (*ReasoningCodec, error) {
	ring, err := NewEphemeralEnvelopeKeys()
	if err != nil {
		return nil, err
	}
	return newReasoningCodecFromRing(ring, siblingKeys), nil
}

// NewReasoningCodecWithSiblingKeys returns a codec over keys that treats an
// envelope naming a sibling key as a foreign-scope loss rather than invalid.
func NewReasoningCodecWithSiblingKeys(siblingKeys [][]byte, keys ...[]byte) (*ReasoningCodec, error) {
	return newReasoningCodec(siblingKeys, keys...)
}

func newReasoningCodec(siblingKeys [][]byte, keys ...[]byte) (*ReasoningCodec, error) {
	ring, err := NewEnvelopeKeys(keys...)
	if err != nil {
		return nil, err
	}
	return newReasoningCodecFromRing(ring, siblingKeys), nil
}

func newReasoningCodecFromRing(ring *EnvelopeKeys, siblingKeys [][]byte) *ReasoningCodec {
	codec := &ReasoningCodec{
		keyring:          *ring,
		Mode:             EnvelopeModeInline,
		MaxRequestBytes:  8 << 20,
		MaxArtifactBytes: 1 << 20,
	}
	if len(siblingKeys) > 0 {
		kids := make(map[[8]byte]struct{}, len(siblingKeys))
		for _, master := range siblingKeys {
			if len(master) == 0 {
				continue
			}
			sibling, err := NewEnvelopeKeys(append([]byte(nil), master...))
			if err != nil {
				continue
			}
			kids[sibling.SealingKeyID()] = struct{}{}
		}
		for i := range codec.keyring.keys {
			delete(kids, codec.keyring.keys[i].kid)
		}
		if len(kids) > 0 {
			codec.siblingKids = kids
		}
	}
	return codec
}

// WithSiblingCodecs returns a copy of c that also recognizes each sibling
// codec's key identifiers as foreign. Neither c nor any sibling is mutated.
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
		for i := range sibling.keyring.keys {
			kids[sibling.keyring.keys[i].kid] = struct{}{}
		}
	}
	for i := range c.keyring.keys {
		delete(kids, c.keyring.keys[i].kid)
	}
	out := *c
	out.siblingKids = kids
	return &out
}

// EnvelopeKeys returns the codec's keyring, or nil for a nil codec.
func (c *ReasoningCodec) EnvelopeKeys() *EnvelopeKeys {
	if c == nil {
		return nil
	}
	return &c.keyring
}

// Ephemeral reports whether the codec seals with process-scoped keys.
func (c *ReasoningCodec) Ephemeral() bool { return c != nil && c.keyring.Ephemeral() }

// KeyCount returns the number of keys in the codec.
func (c *ReasoningCodec) KeyCount() int {
	if c == nil {
		return 0
	}
	return c.keyring.KeyCount()
}

// SealingKeyID returns the identifier the codec seals under.
func (c *ReasoningCodec) SealingKeyID() [8]byte {
	if c == nil {
		return [8]byte{}
	}
	return c.keyring.SealingKeyID()
}

// maxEncodedEnvelopeBytes is the encoded ceiling for this configuration.
func (c *ReasoningCodec) maxEncodedEnvelopeBytes() int {
	artifact := c.MaxArtifactBytes
	if artifact <= 0 {
		artifact = 1 << 20
	}
	return MaxEncodedBytes(artifact, EnvelopeMaxRecordsPerEnvelope)
}

// sealUnits builds the shared inner plaintext for scope and seals it.
func (c *ReasoningCodec) sealUnits(scope ExchangeScope, prefixDigest []byte, units []ReplayUnit) (string, int, error) {
	if c == nil {
		return "", 0, errors.New("no reasoning codec")
	}
	if len(units) == 0 {
		return "", 0, errors.New("nothing to seal")
	}
	maxArtifact := c.MaxArtifactBytes
	if maxArtifact <= 0 {
		maxArtifact = DefaultMaxEnvelopeArtifactBytes
	}
	records := make([]EnvelopeRecord, 0, len(units))
	decoded := 0
	for _, unit := range units {
		record, err := unit.record()
		if err != nil {
			return "", decoded, err
		}
		for _, field := range record.Fields {
			decoded += len(field.Data)
		}
		records = append(records, record)
	}
	if decoded > maxArtifact {
		return "", decoded, fmt.Errorf("%w: %d decoded bytes exceed the %d byte bound", errEnvelopeArtifactTooLarge, decoded, maxArtifact)
	}
	principal, account, target := scope.InnerTags(c.keyring.ScopeKey())
	inner := EnvelopeInner{
		PrincipalTag: principal,
		AccountTag:   account,
		TargetTag:    target,
		IssuedAt:     uint64(time.Now().Unix()),
		PrefixBound:  c.BindPrefix,
		PrefixDigest: prefixDigest,
		Padded:       c.Pad,
		Records:      records,
	}
	plain, err := inner.Encode()
	if err != nil {
		return "", decoded, err
	}
	defer clear(plain)
	inline, err := c.keyring.SealInline(plain, 0)
	if err != nil {
		return "", decoded, err
	}
	if !c.wantsReference(len(inline)) {
		return inline, decoded, nil
	}
	return c.sealReference(plain, decoded)
}

// wantsReference reports whether the encoded inline size selects the reference
// transport for this codec.
func (c *ReasoningCodec) wantsReference(inlineBytes int) bool {
	switch c.Mode {
	case EnvelopeModeReference:
		return true
	case EnvelopeModeHybrid:
		spill := c.SpillBytes
		if spill <= 0 {
			spill = DefaultEnvelopeSpillBytes
		}
		return inlineBytes > spill
	default:
		return false
	}
}

// DefaultEnvelopeSpillBytes is the hybrid threshold when none is configured.
const DefaultEnvelopeSpillBytes = 8192

// sealReference stores one inner plaintext and returns its reference handle.
// A store failure never falls back to inline: that would defeat the
// operator's size/retention choice.
func (c *ReasoningCodec) sealReference(plain []byte, decoded int) (string, int, error) {
	if c.Store == nil {
		return "", decoded, fmt.Errorf("%w: no reference store is configured", errEnvelopeStore)
	}
	kid := c.keyring.SealingKeyID()
	handle := make([]byte, EnvelopeHandleSize)
	if _, err := rand.Read(handle); err != nil {
		return "", decoded, fmt.Errorf("generate a reference handle: %w", err)
	}
	token, err := c.keyring.SealReference(handle, 0)
	if err != nil {
		return "", decoded, err
	}
	record, err := c.keyring.SealReferenceRecord(kid, handle, plain)
	if err != nil {
		return "", decoded, err
	}
	storeKey := ReferenceStoreKey(c.keyring.StoreKey(), kid, handle)
	if err := c.Store.Put(context.Background(), storeKey, record, c.StoreTTL); err != nil {
		return "", decoded, fmt.Errorf("%w: %v", errEnvelopeStore, err)
	}
	return token, decoded, nil
}

// openReferenceRecord resolves and opens one reference handle for scope. The
// single-use delete runs only after every scope check passed, so an
// unauthorized or foreign-scope request can never destroy the owner's entry.
func (c *ReasoningCodec) openReferenceRecord(scope ExchangeScope, prefixDigest []byte, token string, maxEncoded int, budget *EnvelopeBudget) (EnvelopeInner, error) {
	if c.Store == nil {
		return EnvelopeInner{}, errEnvelopeStore
	}
	handle, flags, kid, err := c.keyring.OpenReference(token, maxEncoded)
	if err != nil {
		return EnvelopeInner{}, c.classifyOpenError(err, kid, flags)
	}
	key := c.keyring.findKey(kid)
	if key == nil {
		return EnvelopeInner{}, errInvalidReasoning
	}
	storeKey := ReferenceStoreKey(key.refStoreKey, kid, handle)
	stored, ok, err := c.Store.Get(context.Background(), storeKey)
	if err != nil {
		return EnvelopeInner{}, fmt.Errorf("%w: %v", errEnvelopeStore, err)
	}
	if !ok {
		return EnvelopeInner{}, errEnvelopeReferenceMissing
	}
	if maxEncoded > 0 && len(stored) > maxEncoded {
		return EnvelopeInner{}, errEnvelopeLimitExceeded
	}
	// The stored record, not the compact handle, is the work this token
	// triggers: charge its bytes so a repeated handle cannot amplify one
	// request past the work budget.
	if err := budget.Inspect(len(stored)); err != nil {
		return EnvelopeInner{}, err
	}
	plain, err := c.keyring.OpenReferenceRecord(kid, handle, stored)
	if err != nil {
		return EnvelopeInner{}, c.classifyOpenError(err, kid, 0)
	}
	defer clear(plain)
	inner, err := DecodeEnvelopeInner(plain)
	if err != nil {
		return EnvelopeInner{}, err
	}
	if err := inner.CheckScope(scope, key.scopeKey, c.MaxAge, time.Now(), prefixDigest); err != nil {
		return EnvelopeInner{}, err
	}
	if c.SingleUse {
		deleted, err := c.Store.CompareAndDelete(context.Background(), storeKey, stored)
		if err != nil {
			return EnvelopeInner{}, fmt.Errorf("%w: %v", errEnvelopeStore, err)
		}
		if !deleted {
			// Another authorized request consumed it first.
			return EnvelopeInner{}, errEnvelopeReferenceMissing
		}
	}
	return inner, nil
}

// openUnits verifies, decrypts, and strictly decodes one envelope for scope.
func (c *ReasoningCodec) openUnits(scope ExchangeScope, prefixDigest []byte, token string, budget *EnvelopeBudget) ([]ReplayUnit, error) {
	if c == nil {
		return nil, errKeylessReasoning
	}
	maxEncoded := c.maxEncodedEnvelopeBytes()
	var class EnvelopeClass
	if budget != nil {
		var err error
		class, err = budget.InspectToken(token, maxEncoded)
		if err != nil {
			return nil, err
		}
	} else {
		class = ClassifyEnvelope(token, maxEncoded)
	}
	var inner EnvelopeInner
	if class == EnvelopeReference {
		var err error
		inner, err = c.openReferenceRecord(scope, prefixDigest, token, maxEncoded, budget)
		if err != nil {
			return nil, err
		}
	} else {
		var flags byte
		var kid [8]byte
		var err error
		inner, flags, kid, err = c.keyring.OpenInner(token, maxEncoded)
		if err != nil {
			return nil, c.classifyOpenError(err, kid, flags)
		}
		// Scope tags are checked with the key that authenticated the envelope,
		// so a retained key keeps opening its own envelopes across a rotation.
		key := c.keyring.findKey(kid)
		if key == nil {
			return nil, errInvalidReasoning
		}
		if err := inner.CheckScope(scope, key.scopeKey, c.MaxAge, time.Now(), prefixDigest); err != nil {
			return nil, err
		}
	}
	units := make([]ReplayUnit, 0, len(inner.Records))
	for _, record := range inner.Records {
		unit, err := replayUnitFromRecord(record)
		if err != nil {
			return nil, err
		}
		units = append(units, unit)
	}
	return units, nil
}

// classifyOpenError maps a codec open failure onto the loss classification the
// exchange reports. An unknown key selects the hint-based category; a held key
// that fails authentication is never downgraded to a loss hint.
func (c *ReasoningCodec) classifyOpenError(err error, kid [8]byte, flags byte) error {
	reason, ok := EnvelopeErrorReason(err)
	if !ok {
		return err
	}
	switch reason {
	case EnvelopeReasonUnknownExplicitKey:
		// Hints select only the loss category, in this order: a sibling
		// provider's key is a foreign scope, then a process-scoped or
		// ephemeral-flagged envelope is an ephemeral mismatch, and otherwise
		// an unknown key is refused.
		if _, sibling := c.siblingKids[kid]; sibling {
			return errSiblingReasoning
		}
		if c.Ephemeral() || flags&EnvelopeFlagEphemeral != 0 {
			return errEphemeralReasoning
		}
		return errInvalidReasoning
	case EnvelopeReasonMACMismatch, EnvelopeReasonMalformed:
		// Keep the underlying reason inspectable for metrics while the
		// refusal stays the same errInvalidReasoning.
		return fmt.Errorf("%w: %w", errInvalidReasoning, err)
	default:
		return err
	}
}

// replayUnitFromRecord converts one decoded record to its replay unit.
func replayUnitFromRecord(record EnvelopeRecord) (ReplayUnit, error) {
	anchor, err := DecodeReplayAnchor(record.AnchorBytes)
	if err != nil {
		return ReplayUnit{}, errEnvelopeMalformed
	}
	unit := ReplayUnit{Kind: record.Kind, Anchor: anchor, Fields: ReplayFields{}, EncTags: map[uint8]byte{}}
	for _, field := range record.Fields {
		unit.Fields[field.ID] = field.Data
		unit.EncTags[field.ID] = field.EncTag
	}
	return unit, nil
}

// record renders the unit as one wire record.
func (u ReplayUnit) record() (EnvelopeRecord, error) {
	anchor, err := u.Anchor.Encode()
	if err != nil {
		return EnvelopeRecord{}, err
	}
	ids := make([]uint8, 0, len(u.Fields))
	for id := range u.Fields {
		ids = append(ids, id)
	}
	slices.Sort(ids)
	fields := make([]EnvelopeField, 0, len(ids))
	for _, id := range ids {
		tag := u.EncTags[id]
		fields = append(fields, EnvelopeField{ID: id, EncTag: tag, Data: u.Fields[id]})
	}
	return EnvelopeRecord{Kind: u.Kind, AnchorBytes: anchor, Fields: fields}, nil
}

// turnCarriesEnvelope reports whether any part of the turn is a proxy token.
func turnCarriesEnvelope(turn CanonicalTurn) bool {
	for _, part := range turn.Parts {
		if reasoning, ok := part.(CanonicalReasoning); ok && reasoning.Token != "" {
			return true
		}
	}
	return false
}

// reasoningScope is the exchange's 3-axis scope.
func (c *ExchangeContext) reasoningScope() ExchangeScope {
	if c == nil {
		return ExchangeScope{}
	}
	return c.ReasoningExchangeScope
}

// sealReasoningUnits seals a bundle of replay units for this exchange's scope.
func (c *ExchangeContext) sealReasoningUnits(prefixDigest []byte, units ...ReplayUnit) (token string, ok bool) {
	if c == nil || c.ReasoningCodec == nil || len(units) == 0 {
		return "", false
	}
	if c.deferGeminiCarriers {
		return c.deferGeminiUnits(units)
	}
	if prefixDigest == nil {
		prefixDigest = c.sealPrefixDigest
	}
	token, decoded, err := c.ReasoningCodec.sealUnits(c.reasoningScope(), prefixDigest, units)
	if err != nil {
		event := EnvelopeEvent{Op: EnvelopeOpSeal, Outcome: EnvelopeOutcomeReject, Reason: EnvelopeReasonMalformed, Bytes: decoded}
		switch {
		case errors.Is(err, errEnvelopeArtifactTooLarge):
			event = EnvelopeEvent{Op: EnvelopeOpSeal, Outcome: EnvelopeOutcomeMiss, Reason: ReasoningEnvelopeMissSizeLimit, Bytes: decoded}
		case errors.Is(err, errEnvelopeStore):
			event = EnvelopeEvent{Op: EnvelopeOpSeal, Outcome: EnvelopeOutcomeMiss, Reason: EnvelopeReasonReferenceStore, Bytes: decoded}
		}
		c.observeEnvelope(event)
		return "", false
	}
	c.observeEnvelope(EnvelopeEvent{Op: EnvelopeOpSeal, Outcome: EnvelopeOutcomeOK, Bytes: len(token)})
	return token, true
}

// sealsReasoning reports whether the exchange carries opaque reasoning at all.
func (c *ExchangeContext) sealsReasoning() bool { return c != nil && c.ReasoningCodec != nil }

// reasoningEnvelopeMissReason classifies a dropped envelope for logs and the
// miss counter.
func reasoningEnvelopeMissReason(err error) string {
	switch {
	case errors.Is(err, errKeylessReasoning):
		return ReasoningEnvelopeMissKeyless
	case errors.Is(err, errSiblingReasoning):
		return "sibling_key_hint"
	case errors.Is(err, errEphemeralReasoning):
		return ReasoningEnvelopeMissEphemeralKeyMismatch
	default:
		if reason, ok := EnvelopeErrorReason(err); ok {
			return reason
		}
		return ReasoningEnvelopeMissForeignScope
	}
}

// observeEnvelope reports one envelope operation to the exchange observer.
func (c *ExchangeContext) observeEnvelope(event EnvelopeEvent) {
	if c == nil || c.envelopeObserver == nil {
		return
	}
	c.envelopeObserver.ObserveEnvelope(event)
}

// envelopeRejectionReason names a non-resolvable open failure for metrics.
func envelopeRejectionReason(err error) string {
	if reason, ok := EnvelopeErrorReason(err); ok {
		return reason
	}
	return EnvelopeReasonMalformed
}

// resolvableReasoningError reports whether an open failure is a policy-gated
// loss rather than an exchange failure.
func resolvableReasoningError(err error) bool {
	if errors.Is(err, errForeignReasoning) || errors.Is(err, errKeylessReasoning) {
		return true
	}
	_, ok := EnvelopeErrorReason(err)
	return ok && !errors.Is(err, errEnvelopeMACMismatch) && !errors.Is(err, errEnvelopeMalformed) &&
		!errors.Is(err, errEnvelopeInvalidKind) && !errors.Is(err, errEnvelopeLimitExceeded)
}

// resolveReasoning opens the envelopes of a request for the upstream that is
// about to receive it. An artifact another upstream issued, or one a client
// replays after the key was removed, is lost by name: the conversation goes on
// without it. Known-key authentication failures are refused; unavailable keys
// follow the codec's loss classification without restoring any artifact.
func resolveReasoning(request *CanonicalRequest, context *ExchangeContext, report *ConversionReport) error {
	retained := request.RetainedTurns
	// A sealed artifact is bound to the history that will precede it on replay:
	// the request's own turns, digested before resolution mutates them.
	if context != nil && context.ReasoningCodec != nil && context.ReasoningCodec.BindPrefix {
		digest, _, err := ComputePrefixDigest(request, len(request.Turns))
		if err != nil {
			return err
		}
		context.sealPrefixDigest = digest
	}
	turns := make([]CanonicalTurn, 0, len(request.Turns))
	// Anthropic thinking-run bookkeeping for the cascade policy: the policy
	// repairs linkage gaps when the visible history is unchanged.
	cascade := ""
	if context != nil {
		cascade = context.AnthropicThinkingCascade
	}
	cascadeRuns := make([]thinkingRun, 0, len(request.Turns))
	var budget EnvelopeBudget
	if context != nil && context.ReasoningCodec != nil {
		budget.MaxBytes = context.ReasoningCodec.MaxRequestBytes
	}
	budgetExhausted := false
	for i, turn := range request.Turns {
		// The per-turn digest is O(history); compute it only when this turn
		// actually carries an envelope to open, and charge its hashed bytes to
		// the same work budget so a long history cannot amplify a request.
		var prefixDigest []byte
		if context != nil && context.ReasoningCodec != nil && context.ReasoningCodec.BindPrefix && !budgetExhausted && turnCarriesEnvelope(turn) {
			digest, work, err := ComputePrefixDigest(request, i)
			if err != nil {
				return err
			}
			prefixDigest = digest
			if err := budget.Inspect(work); err != nil {
				budgetExhausted = true
			}
		}
		parts := make([]CanonicalPart, 0, len(turn.Parts))
		run := thinkingRun{outputIndex: -1}
		signatures := map[GeminiSignatureKey]string{}
		blockStore := false
		for j, part := range turn.Parts {
			reasoning, ok := part.(CanonicalReasoning)
			if !ok || reasoning.Token == "" {
				parts = append(parts, part)
				continue
			}
			path := fmt.Sprintf("turns[%d].parts[%d]", i, j)
			// A Messages upstream carries only Anthropic thinking artifacts,
			// so every envelope part is a thinking-run carrier.
			run.carrier = true
			if budgetExhausted {
				run.dropped = true
				blockStore = true
				if err := recordEnvelopeBudgetLoss(context, report, path, reasoning.Token); err != nil {
					return err
				}
				continue
			}
			var units []ReplayUnit
			var err error
			if context.ReasoningCodec != nil {
				units, err = context.ReasoningCodec.openUnits(context.reasoningScope(), prefixDigest, reasoning.Token, &budget)
			} else {
				err = errKeylessReasoning
			}
			if errors.Is(err, errEnvelopeBudgetExceeded) {
				// Over budget: stop opening envelopes and record the same
				// observable loss as an oversized artifact; the exchange stays
				// servable at the same bounded work.
				budgetExhausted = true
				run.dropped = true
				blockStore = true
				if err := recordEnvelopeBudgetLoss(context, report, path, reasoning.Token); err != nil {
					return err
				}
				continue
			}
			switch {
			case resolvableReasoningError(err):
				run.dropped = true
				reason := reasoningEnvelopeMissReason(err)
				switch reason {
				case ReasoningEnvelopeMissKeyless, ReasoningEnvelopeMissEphemeralKeyMismatch, "sibling_key_hint", EnvelopeReasonReferenceMissing, EnvelopeReasonReferenceStore:
				default:
					blockStore = true
				}
				context.observeEnvelope(EnvelopeEvent{Op: EnvelopeOpOpen, Outcome: EnvelopeOutcomeMiss, Reason: reason, Bytes: len(reasoning.Token)})
				feature := FeatureAuthenticatedThinking
				switch {
				case errors.Is(err, errEnvelopePrincipalMismatch):
					feature = FeatureReasoningPrincipalMismatch
				case errors.Is(err, errEnvelopeUnsupportedVersion):
					feature = FeatureUnsupportedEnvelopeVersion
				}
				if err := report.loseWithCause(context.lossPolicy(), feature, path, err.Error(), reason); err != nil {
					return err
				}
				continue
			case err != nil:
				context.observeEnvelope(EnvelopeEvent{Op: EnvelopeOpOpen, Outcome: EnvelopeOutcomeReject, Reason: envelopeRejectionReason(err), Bytes: len(reasoning.Token)})
				return fmt.Errorf("%s: %w", path, err)
			}
			context.observeEnvelope(EnvelopeEvent{Op: EnvelopeOpOpen, Outcome: EnvelopeOutcomeOK, Bytes: len(reasoning.Token)})
			restored, callSignatures, err := restoreReasoningUnits(units)
			if err != nil {
				return fmt.Errorf("%s: %w", path, err)
			}
			for key, sig := range callSignatures {
				mergeGeminiSignature(signatures, key, sig)
			}
			for _, restoredPart := range restored {
				// Only a thinking artifact makes this turn a retained run.
				if restoredReasoning, ok := restoredPart.(CanonicalReasoning); ok && restoredReasoning.Kind == reasoningAnthropicBlock {
					run.retained = true
				}
			}
			parts = append(parts, restored...)
		}
		var err error
		parts, err = restoreGeminiCarrierPositions(parts, context.lossPolicy(), report, fmt.Sprintf("turns[%d].parts", i))
		if err != nil {
			return err
		}
		for j, part := range parts {
			call, ok := part.(CanonicalFunctionCall)
			if !ok {
				continue
			}
			key := GeminiSignatureKey{CallID: call.CallID, Namespace: call.Namespace, Function: call.Name, ArgsSHA256: canonicalArgsSHA256(call.Arguments)}
			call.BlockSignatureStore = blockStore
			if signature, exists := signatures[key]; exists {
				if signature != "" {
					call.ThoughtSignature = signature
					delete(signatures, key)
				} else {
					call.BlockSignatureStore = true
				}
			}
			parts[j] = call
		}
		if len(signatures) > 0 {
			// The full identity is the primary match. A re-rendered call may
			// differ in namespace or arguments, so a signature whose call id
			// names exactly one replayed call still belongs to it; two
			// candidates are ambiguous and are never applied.
			byCall := make(map[string][]GeminiSignatureKey, len(signatures))
			for key := range signatures {
				byCall[key.CallID] = append(byCall[key.CallID], key)
			}
			for j, part := range parts {
				call, ok := part.(CanonicalFunctionCall)
				if !ok || call.ThoughtSignature != "" {
					continue
				}
				keys := byCall[call.CallID]
				if len(keys) != 1 || signatures[keys[0]] == "" {
					continue
				}
				call.ThoughtSignature = signatures[keys[0]]
				delete(signatures, keys[0])
				byCall[call.CallID] = nil
				parts[j] = call
			}
		}
		if len(signatures) > 0 {
			for j, part := range parts {
				if call, ok := part.(CanonicalFunctionCall); ok && call.ThoughtSignature == "" {
					call.BlockSignatureStore = true
					parts[j] = call
				}
			}
			if err := report.loseWithCause(context.lossPolicy(), FeatureAuthenticatedThinking, fmt.Sprintf("turns[%d].parts", i),
				"a signed function call is ambiguous or no longer matches its replayed identity", "anchor_mismatch"); err != nil {
				return err
			}
		}
		// A turn that held only reasoning this upstream does not take is not a
		// turn; one the client sent empty is its own affair.
		if len(parts) == 0 && len(turn.Parts) != 0 {
			if i < retained {
				request.RetainedTurns--
			}
			cascadeRuns = append(cascadeRuns, run)
			continue
		}
		turn.Parts = parts
		turns = append(turns, turn)
		run.outputIndex = len(turns) - 1
		cascadeRuns = append(cascadeRuns, run)
	}
	if cascade != "" && cascade != "none" {
		pruned, err := applyThinkingCascade(context, request, turns, cascadeRuns, report, retained)
		if err != nil {
			return err
		}
		turns = pruned
	}
	request.Turns = turns
	return nil
}

// recordEnvelopeBudgetLoss records one envelope dropped because the request
// exhausted its work budget, using the observable size-limit loss.
func recordEnvelopeBudgetLoss(context *ExchangeContext, report *ConversionReport, path, token string) error {
	context.observeEnvelope(EnvelopeEvent{
		Op:      EnvelopeOpOpen,
		Outcome: EnvelopeOutcomeMiss,
		Reason:  ReasoningEnvelopeMissSizeLimit,
		Bytes:   len(token),
	})
	return report.loseWithCause(context.lossPolicy(), FeatureAuthenticatedThinking, path,
		"the request exceeded the configured envelope work budget", ReasoningEnvelopeMissSizeLimit)
}

// thinkingRun is one input turn's Anthropic thinking bookkeeping.
type thinkingRun struct {
	outputIndex int
	carrier     bool
	dropped     bool
	retained    bool
}

// applyThinkingCascade repairs thinking linkage gaps: Anthropic requires a
// replayed thinking run to be contiguous, so a drop followed by a later
// retained block is pruned according to the configured policy.
func applyThinkingCascade(
	context *ExchangeContext,
	request *CanonicalRequest,
	turns []CanonicalTurn,
	runs []thinkingRun,
	report *ConversionReport,
	retained int,
) ([]CanonicalTurn, error) {
	dropTurns := make(map[int]bool)
	switch context.AnthropicThinkingCascade {
	case "drop-all":
		for i, run := range runs {
			if run.carrier && run.outputIndex >= 0 {
				dropTurns[i] = true
			}
		}
	default: // prune-prefix
		lastRetained := -1
		for i, run := range runs {
			if run.retained && run.outputIndex >= 0 {
				lastRetained = i
			}
		}
		// A dropped thinking carrier is a gap pruning can repair: the upstream
		// requires one unbroken run, and pruning an older RETAINED run would
		// change the prefix the newer signature binds, turning a working replay
		// into a refusal.
		cut := -1
		for i, run := range runs {
			if run.dropped && i < lastRetained {
				cut = i
			}
		}
		if cut >= 0 {
			for i, run := range runs {
				if i <= cut && run.carrier && run.outputIndex >= 0 {
					dropTurns[i] = true
				}
			}
		}
		// An assistant turn without a thinking carrier between thinking runs
		// breaks the same unbroken-run rule. Keeping a later run cannot work -
		// the rule refuses it, and pruning the gap would change the prefix its
		// signature binds - so every carrier after the first such turn is
		// dropped and earlier runs keep their intact prefix.
		lastCarrier := -1
		for i, run := range runs {
			if run.carrier && run.outputIndex >= 0 {
				lastCarrier = i
			}
		}
		gap := -1
		for i := 0; i < lastCarrier; i++ {
			run := runs[i]
			if run.outputIndex < 0 || run.carrier {
				continue
			}
			// Only an ASSISTANT turn without thinking breaks the run; a user
			// turn (a tool result, a follow-up) between runs is normal.
			if turns[run.outputIndex].Role != CanonicalAssistant {
				continue
			}
			gap = i
			break
		}
		if gap >= 0 {
			for i, run := range runs {
				if i > gap && run.carrier && run.outputIndex >= 0 {
					dropTurns[i] = true
				}
			}
		}
	}
	if len(dropTurns) == 0 {
		return turns, nil
	}
	out := make([]CanonicalTurn, 0, len(turns))
	for i, run := range runs {
		if run.outputIndex < 0 {
			continue
		}
		turn := turns[run.outputIndex]
		if dropTurns[i] {
			kept := turn.Parts[:0]
			for _, part := range turn.Parts {
				// Only Anthropic thinking blocks belong to the run: a restored
				// compaction carrier or message-phase record is not thinking.
				if reasoning, ok := part.(CanonicalReasoning); ok && reasoning.Kind == reasoningAnthropicBlock {
					if err := report.loseWithCause(
						context.lossPolicy(),
						FeatureAuthenticatedThinking,
						fmt.Sprintf("turns[%d]", i),
						"the thinking run has a gap; the older thinking blocks are pruned so the upstream sees one contiguous run",
						ReasoningEnvelopeMissThinkingRunGapPruned,
					); err != nil {
						return nil, err
					}
					context.observeEnvelope(EnvelopeEvent{Op: EnvelopeOpOpen, Outcome: EnvelopeOutcomeMiss, Reason: ReasoningEnvelopeMissThinkingRunGapPruned})
					continue
				}
				kept = append(kept, part)
			}
			turn.Parts = kept
			// An assistant message emptied by pruning is omitted entirely.
			if len(kept) == 0 {
				if i < retained {
					request.RetainedTurns--
				}
				continue
			}
		}
		out = append(out, turn)
	}
	return out, nil
}

// errEnvelopeArtifactTooLarge marks a response-side artifact above
// MaxArtifactBytes: the envelope is not sealed and the dialect reports the
// loss instead.
var errEnvelopeArtifactTooLarge = errors.New("the reasoning artifact exceeds the envelope size limit")
