package transcode

import (
	"context"
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"net/http"
	"sync"
	"time"
)

// ContinuityStore is the opt-in bounded per-conversation store behind the
// statefulness decision: OFF by default, enabled only by an explicit flag,
// and its miss path always degrades to the existing observable
// previous_response_id loss — never a hard failure, never fabricated
// history. It is keyed ONLY by response ids the proxy itself emitted under
// the same provider mapping (mapping key + response id); an unknown,
// evicted, or foreign id is a miss, not an error.
//
// Memory is bounded by capacity (max retained chains) and TTL (max chain
// age); eviction is observable through the per-request log lines the caller
// emits (the store reports what it evicted). All methods are safe for
// concurrent use by interleaved exchanges.
type ContinuityStore struct {
	mu       sync.Mutex
	chains   map[string]*continuityChain
	order    []string
	capacity int
	ttl      time.Duration
	now      func() time.Time
	// scopeKey is process-local random material: the principal/account
	// digest it derives cannot be reproduced by another process or tenant.
	scopeKey [32]byte
	// remote, when set, is the shared Redis backend: chains live there
	// (sealed) instead of in this process, so replicas resolve each other's
	// response ids.
	remote *continuityRemote
}

// continuityRemote is the Redis-backed chain store.
type continuityRemote struct {
	store ReasoningReferenceStore
	ttl   time.Duration
}

// EnableRedis switches the store to the shared Redis backend. Chains are
// sealed with the provider's keyring, so a store compromise yields no
// plaintext. It must be called before the store serves requests.
func (s *ContinuityStore) EnableRedis(store ReasoningReferenceStore, ttl time.Duration) {
	if s == nil || store == nil {
		return
	}
	if ttl <= 0 {
		ttl = s.ttl
	}
	s.mu.Lock()
	s.remote = &continuityRemote{store: store, ttl: ttl}
	s.mu.Unlock()
}

// ContinuityRedisPrefix namespaces continuity records in a shared database.
const ContinuityRedisPrefix = "acs:v2:cont:"

// continuityStoreKey addresses one chain in the shared store. Both the scope
// digest and this key derive from the current sealing key's store key, so a
// keyring rotation starts a new continuity namespace: chains recorded under a
// retired key remain until their TTL but are no longer resolved. Keep the
// sealing key stable while a chain must survive.
func (r *continuityRemote) storeKey(ring *EnvelopeKeys, mappingKey, responseID string) (string, error) {
	if ring == nil {
		return "", errEnvelopeUnknownKey
	}
	mac := hmac.New(sha256.New, ring.StoreKey())
	mac.Write([]byte("cont\x00"))
	mac.Write(lenPrefixed(mappingKey))
	mac.Write(lenPrefixed(responseID))
	return ContinuityRedisPrefix + hex.EncodeToString(mac.Sum(nil)), nil
}

// continuityChain is one retained conversation: the canonical turns that
// produced the recorded response id, plus the id chain for cycle detection.
type continuityChain struct {
	// turns holds the full reconstructed conversation through the recorded
	// response: the resolved prior turns followed by the request's own
	// turns and the assistant turns the response rendered.
	turns []CanonicalTurn
	// depth is the number of store resolutions that built this chain.
	depth int
	// updated is the last write time, for TTL expiry.
	updated time.Time
}

// ContinuityConfig bounds the store. Zero values select the documented
// defaults; negative values are rejected at flag validation, never here.
type ContinuityConfig struct {
	Capacity int
	TTL      time.Duration
}

// DefaultContinuityCapacity bounds the retained chains when the operator
// enables the store without an explicit capacity.
const DefaultContinuityCapacity = 1024

// DefaultContinuityTTL bounds chain age when the operator enables the store
// without an explicit TTL.
const DefaultContinuityTTL = 30 * time.Minute

// MaxContinuityDepth bounds chain resolution: a longer chain is truncated at
// resolution with the truncation recorded, never followed unboundedly.
const MaxContinuityDepth = 32

// NewContinuityStore returns an empty store with the given bounds. A
// non-positive capacity selects DefaultContinuityCapacity; a non-positive
// TTL selects DefaultContinuityTTL.
func NewContinuityStore(config ContinuityConfig) *ContinuityStore {
	capacity := config.Capacity
	if capacity <= 0 {
		capacity = DefaultContinuityCapacity
	}
	ttl := config.TTL
	if ttl <= 0 {
		ttl = DefaultContinuityTTL
	}
	store := &ContinuityStore{
		chains:   make(map[string]*continuityChain),
		capacity: capacity,
		ttl:      ttl,
		now:      time.Now,
	}
	if _, err := rand.Read(store.scopeKey[:]); err != nil {
		panic(fmt.Sprintf("continuity store: generate scope key: %v", err))
	}
	return store
}

// ScopeDigest binds response ids to the caller and the upstream account. A
// rotating credential for the same verified principal keeps its chains, while
// another tenant can never resolve them. Target compatibility is deliberately
// excluded: a model switch keeps the chain, and each envelope inside still
// enforces its own target tag.
func (s *ContinuityStore) ScopeDigest(principal, account string, ring *EnvelopeKeys) string {
	if s == nil {
		return ""
	}
	// The shared Redis backend must derive the same digest on every replica,
	// so it keys from the shared envelope store key instead of the
	// process-local one.
	s.mu.Lock()
	remote := s.remote
	s.mu.Unlock()
	if remote != nil {
		if ring != nil {
			mac := hmac.New(sha256.New, ring.StoreKey())
			mac.Write([]byte("cont-scope\x00"))
			mac.Write(lenPrefixed(principal))
			mac.Write(lenPrefixed(account))
			return hex.EncodeToString(mac.Sum(nil))
		}
	}
	h := hmac.New(sha256.New, s.scopeKey[:])
	h.Write(lenPrefixed(principal))
	h.Write(lenPrefixed(account))
	return hex.EncodeToString(h.Sum(nil))
}

// continuityKey scopes a response id to the provider mapping that emitted
// it: the same id shape under a different mapping is a different chain (a
// foreign id is a miss, never a blend).
func continuityKey(mappingKey, responseID string) string {
	return mappingKey + "\x00" + responseID
}

// Record stores the canonical conversation that produced responseID under
// the emitting mapping. It is a thin wrapper over RecordEvicted discarding
// the eviction count, so the copy/store/evict sequence lives in exactly one
// place. Turns are copied by slice header only: canonical parts are immutable
// after decode, and the store never mutates them. Recording an empty turn
// list is a no-op. When storeFalse is set (the client sent store:false)
// nothing is retained.
func (s *ContinuityStore) Record(ctx context.Context, ring *EnvelopeKeys, mappingKey, responseID string, turns []CanonicalTurn, depth int, storeFalse bool) error {
	_, err := s.RecordEvicted(ctx, ring, mappingKey, responseID, turns, depth, storeFalse)
	return err
}

// RecordEvicted stores like Record and reports how many chains eviction
// dropped, so the handler can log the bound working on the exchange that
// triggered it. A nil store reports zero.
//
// The conversation belongs to a reply the client already has, so a shared-store
// write outlives the client's connection: it ignores ctx cancellation and is
// bounded by the store's own operation timeout. An error means the chain was
// not retained.
func (s *ContinuityStore) RecordEvicted(ctx context.Context, ring *EnvelopeKeys, mappingKey, responseID string, turns []CanonicalTurn, depth int, storeFalse bool) (int, error) {
	if s == nil || responseID == "" || len(turns) == 0 || storeFalse {
		return 0, nil
	}
	s.mu.Lock()
	if s.remote != nil {
		remote := s.remote
		s.mu.Unlock()
		return 0, remote.record(context.WithoutCancel(ctx), ring, mappingKey, responseID, turns, depth)
	}
	defer s.mu.Unlock()
	key := continuityKey(mappingKey, responseID)
	if _, ok := s.chains[key]; !ok {
		s.order = append(s.order, key)
	}
	copied := make([]CanonicalTurn, len(turns))
	copy(copied, turns)
	s.chains[key] = &continuityChain{turns: copied, depth: depth, updated: s.now()}
	return s.evictLocked(), nil
}

// Resolve returns the retained turns for responseID under the same mapping,
// newest-to-oldest cycle-safe and depth-bounded. The second return is the
// recorded depth. ok is false for an unknown, expired, or foreign id — the
// caller must degrade to the existing observable loss, never fail. A shared
// store that could not answer, or whose record does not open, is also a miss,
// and err says why; a clean miss has no error.
func (s *ContinuityStore) Resolve(ctx context.Context, ring *EnvelopeKeys, mappingKey, responseID string) (turns []CanonicalTurn, depth int, ok bool, err error) {
	if s == nil || responseID == "" {
		return nil, 0, false, nil
	}
	s.mu.Lock()
	if s.remote != nil {
		remote := s.remote
		s.mu.Unlock()
		return remote.resolve(ctx, ring, mappingKey, responseID)
	}
	defer s.mu.Unlock()
	key := continuityKey(mappingKey, responseID)
	chain, found := s.chains[key]
	if !found {
		return nil, 0, false, nil
	}
	if s.ttl > 0 && s.now().Sub(chain.updated) > s.ttl {
		s.removeLocked(key)
		return nil, 0, false, nil
	}
	copied := make([]CanonicalTurn, len(chain.turns))
	copy(copied, chain.turns)
	return copied, chain.depth, true, nil
}

// evictLocked enforces capacity (oldest-first) and TTL expiry. Callers hold
// s.mu. It returns the number of chains dropped, so the caller can surface
// eviction through the per-request log.
func (s *ContinuityStore) evictLocked() int {
	dropped := 0
	now := s.now()
	// TTL first: drop every expired chain.
	for key, chain := range s.chains {
		if s.ttl > 0 && now.Sub(chain.updated) > s.ttl {
			s.removeLocked(key)
			dropped++
		}
	}
	// Capacity: drop oldest-inserted chains first.
	for len(s.chains) > s.capacity {
		oldest := s.order[0]
		s.order = s.order[1:]
		delete(s.chains, oldest)
		dropped++
	}
	return dropped
}

// removeLocked deletes one chain and its order entry. Callers hold s.mu.
func (s *ContinuityStore) removeLocked(key string) {
	delete(s.chains, key)
	for i, k := range s.order {
		if k == key {
			s.order = append(s.order[:i], s.order[i+1:]...)
			break
		}
	}
}

// Capacity returns the configured chain bound, for startup logging.
func (s *ContinuityStore) Capacity() int {
	if s == nil {
		return 0
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.capacity
}

// TTL returns the configured chain-age bound, for startup logging.
func (s *ContinuityStore) TTL() time.Duration {
	if s == nil {
		return 0
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.ttl
}

// Len returns the retained chain count, for tests and observability.
func (s *ContinuityStore) Len() int {
	if s == nil {
		return 0
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	return len(s.chains)
}

// record seals and stores one chain.
func (r *continuityRemote) record(ctx context.Context, ring *EnvelopeKeys, mappingKey, responseID string, turns []CanonicalTurn, depth int) error {
	key, err := r.storeKey(ring, mappingKey, responseID)
	if err != nil {
		return err
	}
	if ring == nil {
		return errEnvelopeUnknownKey
	}
	document, err := EncodeContinuityTurns(turns, depth)
	if err != nil {
		return err
	}
	stored, err := ring.SealContinuity(document)
	if err != nil {
		return err
	}
	return r.store.Put(ctx, key, stored, r.ttl)
}

// resolve loads and opens one chain. A clean miss has no error.
func (r *continuityRemote) resolve(ctx context.Context, ring *EnvelopeKeys, mappingKey, responseID string) ([]CanonicalTurn, int, bool, error) {
	key, err := r.storeKey(ring, mappingKey, responseID)
	if err != nil {
		return nil, 0, false, err
	}
	stored, ok, err := r.store.Get(ctx, key)
	if err != nil || !ok {
		return nil, 0, false, err
	}
	document, err := ring.OpenContinuity(stored)
	if err != nil {
		return nil, 0, false, err
	}
	turns, depth, err := DecodeContinuityTurns(document)
	if err != nil {
		return nil, 0, false, err
	}
	return turns, depth, true, nil
}

// resolveContinuityChain resolves a previous_response_id against the store,
// following one link only: the recorded chain already holds the FULL
// reconstructed conversation through that response (Record stores the
// assembled turns), so depth cannot cycle and resolution is O(1). The
// returned depth is the recorded depth + 1, capped at MaxContinuityDepth;
// ok is false when the id is unknown, expired, or foreign, and when the store
// failed, which err reports.
func resolveContinuityChain(ctx context.Context, ring *EnvelopeKeys, store *ContinuityStore, mappingKey, responseID string) ([]CanonicalTurn, int, bool, error) {
	turns, depth, ok, err := store.Resolve(ctx, ring, mappingKey, responseID)
	if !ok {
		return nil, 0, false, err
	}
	if depth+1 > MaxContinuityDepth {
		trimmed := make([]CanonicalTurn, len(turns))
		copy(trimmed, turns)
		return trimmed, MaxContinuityDepth, true, nil
	}
	return turns, depth + 1, true, nil
}

// continuityNote records the resolution outcome: a hit Note naming the
// resolved depth, so the reconstructed history is observable on every
// exchange that receives it.
func continuityNote(report *ConversionReport, depth int, responseID string) error {
	return report.Note(
		FeaturePreviousResponseID,
		"request.previous_response_id",
		fmt.Sprintf(
			"previous_response_id %q resolved against the continuity store (depth %d); the reconstructed turns precede the request input",
			responseID,
			depth,
		),
	)
}

// responseItemsToTurns rebuilds the assistant turns a delivered reply
// continues. Messages retain their boundaries; calls and opaque reasoning
// join the preceding assistant turn. Synthetic plaintext thinking and
// non-object tool arguments cannot be replayed and are omitted. Reasoning
// artifacts are retained only as authenticated envelopes, so the next request
// must verify their provider, model and credential scope before using them.
func responseItemsToTurns(response CanonicalResponse, context *ExchangeContext) ([]CanonicalTurn, int) {
	var turns []CanonicalTurn
	omitted := 0
	for _, item := range response.Items {
		switch value := item.(type) {
		case *CanonicalMessageItem:
			// Thinking parts are provider plaintext reasoning synthesized
			// under the marker signature: replayed history must not carry
			// them back upstream (the request path scrubs marker blocks,
			// but only for Messages-sourced thinking). Model-generated
			// thinking is ephemeral reasoning, not conversation content:
			// drop it here so the retained chain renders on every target.
			// A message left with no portable parts is skipped.
			var parts []CanonicalPart
			for _, part := range value.Parts {
				if _, ok := part.(CanonicalThinkingPart); ok {
					continue
				}
				parts = append(parts, part)
			}
			if len(parts) == 0 {
				continue
			}
			if len(turns) > 0 && endsInReasoning(turns) {
				turns[len(turns)-1].Parts = append(turns[len(turns)-1].Parts, parts...)
				// The folded message's phase survives on the merged turn.
				if value.Phase.Set && !turns[len(turns)-1].Phase.Set {
					turns[len(turns)-1].Phase = value.Phase
				}
				continue
			}
			turns = append(turns, CanonicalTurn{Role: CanonicalAssistant, Parts: parts, Phase: value.Phase})
		case *CanonicalFunctionCallItem:
			// Retained history is re-validated by the REQUEST-side renderer,
			// which requires object-shaped arguments. The response path
			// deliberately preserves invalid model output byte-exact, so a
			// call whose arguments did not decode as a JSON object - and an
			// empty argument string, which ParseToolArguments normalizes to
			// "{}" but whose Raw is still "" - cannot be replayed verbatim.
			// Carrying Raw minted a part the renderer rejects, which failed
			// the FOLLOW-UP request over content the client never sent. Carry
			// the normalized object instead, and omit the calls that have
			// none so the omission is reported rather than fatal.
			if !value.Arguments.IsObject {
				omitted++
				continue
			}
			part := CanonicalFunctionCall{
				CallID:    value.CallID,
				Name:      value.Name,
				Namespace: value.Namespace,
				Arguments: value.Arguments.Object,
			}
			turns = appendAssistantPart(turns, part)
		case *CanonicalFunctionResultItem:
			continue
		case *CanonicalReasoningItem:
			item, err := decodeReasoningItem(value)
			if err != nil {
				continue
			}
			if token, ok := context.reasoningItemToken(item, value.PairedItemIDs); ok {
				turns = appendAssistantPart(turns, CanonicalReasoning{Token: token})
			}
		case *CanonicalCompactionItem:
			// The shared compaction state is retained as a sealed carrier, so a
			// follow-up through another replica can replay it.
			raw, err := json.Marshal(map[string]any{
				"id": value.ID, "type": "compaction", "encrypted_content": value.EncryptedContent,
			})
			if err != nil {
				continue
			}
			if token, ok := context.sealReasoning(reasoningResponsesCompaction, raw); ok {
				turns = appendAssistantPart(turns, CanonicalReasoning{Token: token})
			}
		default:
			continue
		}
	}
	return turns, omitted
}

// recordContinuityFromEnvelope retains the canonical conversation that
// produced the emitted Responses id, keyed by the client-visible id: the
// Responses envelope id minted inside RenderResponsesResponse (context.IDs),
// read back from the converted bytes. response.ID is the upstream chat id
// and must never key the store — the client only ever sends back the
// emitted resp_ id. A converted body whose envelope id cannot be read back
// retains nothing (fail-closed, never a wrong key). When eviction drops
// chains, the per-request log surfaces the count so the operator sees the
// bound working on the exchange that triggered it.
func (h *TranscodeHandler) recordContinuityFromEnvelope(r *http.Request, context *ExchangeContext, response CanonicalResponse, converted []byte) {
	store := h.cfg.Continuity
	if store == nil || context == nil || len(converted) == 0 {
		return
	}
	var envelope struct {
		ID string `json:"id"`
	}
	if err := json.Unmarshal(converted, &envelope); err != nil || envelope.ID == "" {
		return
	}
	turns := make([]CanonicalTurn, 0, len(context.RequestTurns)+2)
	turns = append(turns, context.RequestTurns...)
	responseTurns, omitted := responseItemsToTurns(response, context)
	if omitted > 0 {
		h.logRequestError(r, fmt.Errorf(
			"[%s] continuity retained history omitted %d tool call(s) whose arguments are not a JSON object; a follow-up previous_response_id replays without them",
			ProvenanceLocalResponseConversionError, omitted,
		))
	}
	turns = append(turns, responseTurns...)
	if len(turns) == 0 {
		return
	}
	preference := context.storagePreference()
	storeFalse := preference != nil && !*preference
	h.recordContinuity(r, context, envelope.ID, turns, context.RequestDepth, storeFalse)
}

// recordContinuity retains one conversation and logs what the store reports:
// the chains it evicted, or why it kept nothing.
func (h *TranscodeHandler) recordContinuity(r *http.Request, context *ExchangeContext, responseID string, turns []CanonicalTurn, depth int, storeFalse bool) {
	dropped, err := h.cfg.Continuity.RecordEvicted(r.Context(), context.ReasoningCodec.EnvelopeKeys(), context.continuityMappingKey, responseID, turns, depth, storeFalse)
	if err != nil {
		h.logRequestError(r, fmt.Errorf("[%s] continuity store kept no history for this response; a follow-up previous_response_id replays without it: %s",
			ProvenanceLocalResponseConversionError, h.boundErrorMessage(err.Error())))
	}
	if dropped > 0 {
		h.logRequestError(r, fmt.Errorf("[local_response_conversion_error] continuity store evicted %d chain(s) at capacity/TTL bound", dropped))
	}
}
