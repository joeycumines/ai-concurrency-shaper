// Copyright (C) 2026 Joseph Cumines
//
// This program is free software: you can redistribute it and/or modify
// it under the terms of the GNU General Public License as published by
// the Free Software Foundation, either version 3 of the License, or
// (at your option) any later version.
//
// This program is distributed in the hope that it will be useful,
// but WITHOUT ANY WARRANTY; without even the implied warranty of
// MERCHANTABILITY or FITNESS FOR A PARTICULAR PURPOSE.  See the
// GNU General Public License for more details.
//
// You should have received a copy of the GNU General Public License
// along with this program.  If not, see <https://www.gnu.org/licenses/>.

package transcode

import (
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"sync"
	"time"
)

// GeminiSignatureStore is the bounded per-provider store of thought
// signatures a Gemini upstream attached to function calls. Gemini 3 requires
// the signature to be sent back with the call in later turns, so without
// retention a multi-turn tool conversation breaks; the store is what keeps it
// working. Memory is bounded by capacity (max retained signatures), total
// bytes, per-entry bytes, and TTL; eviction drops the oldest entry first. All
// methods are safe for concurrent use by interleaved exchanges, and a nil
// store behaves as an empty store (programmatic callers never need to
// special-case it).
type GeminiSignatureStore struct {
	mu      sync.Mutex
	entries map[GeminiSignatureKey]*geminiSignatureEntry
	order   []GeminiSignatureKey
	bytes   int64

	capacity      int
	maxTotalBytes int64
	maxEntryBytes int
	ttl           time.Duration
	now           func() time.Time

	// scopeKey is process-local random material: the exchange scope digest it
	// derives protects an isolated cache-key disclosure, not a full process
	// memory dump.
	scopeKey [32]byte
	// observe, when set, receives one event per store operation for metrics.
	observe func(op, outcome string)
}

// GeminiSignatureKey identifies one retained signature: the exchange scope
// digest plus the call's identity and canonical arguments. Identical calls in
// different namespaces or with different arguments never share an entry.
type GeminiSignatureKey struct {
	Scope      string
	CallID     string
	Namespace  string
	Function   string
	ArgsSHA256 string
}

// geminiSignatureEntry is one retained signature.
type geminiSignatureEntry struct {
	signature string
	issued    time.Time
	bytes     int
	// writes counts the writes of signature, and conflicts those of any other
	// signature for the same key, so withdraw undoes exactly one write. While
	// conflicts is not zero the entry is ambiguous: Get reports a miss rather
	// than guessing which history is the caller's.
	writes, conflicts int
}

// GeminiSignatureConfig bounds the store. Zero values select the documented
// defaults; negative values are rejected at flag validation, never here.
type GeminiSignatureConfig struct {
	Capacity      int
	TTL           time.Duration
	MaxTotalBytes int64
	MaxEntryBytes int
	// MaxAge is the envelope max-age: when positive, the effective TTL is
	// min(TTL, MaxAge) so a signature never outlives the envelope bound.
	MaxAge time.Duration
}

// Default Gemini signature-store bounds.
const (
	DefaultGeminiSignatureCapacity      = 4096
	DefaultGeminiSignatureTTL           = time.Hour
	DefaultGeminiSignatureMaxTotalBytes = 64 << 20
	DefaultGeminiSignatureMaxEntryBytes = 256 << 10
)

// NewGeminiSignatureStore returns an empty store with the given bounds.
func NewGeminiSignatureStore(config GeminiSignatureConfig) *GeminiSignatureStore {
	capacity := config.Capacity
	if capacity <= 0 {
		capacity = DefaultGeminiSignatureCapacity
	}
	ttl := config.TTL
	if ttl <= 0 {
		ttl = DefaultGeminiSignatureTTL
	}
	if config.MaxAge > 0 && config.MaxAge < ttl {
		ttl = config.MaxAge
	}
	maxTotal := config.MaxTotalBytes
	if maxTotal <= 0 {
		maxTotal = DefaultGeminiSignatureMaxTotalBytes
	}
	maxEntry := config.MaxEntryBytes
	if maxEntry <= 0 {
		maxEntry = DefaultGeminiSignatureMaxEntryBytes
	}
	store := &GeminiSignatureStore{
		entries:       make(map[GeminiSignatureKey]*geminiSignatureEntry),
		capacity:      capacity,
		maxTotalBytes: maxTotal,
		maxEntryBytes: maxEntry,
		ttl:           ttl,
		now:           time.Now,
	}
	if _, err := rand.Read(store.scopeKey[:]); err != nil {
		panic("gemini signature store: generate scope key: " + err.Error())
	}
	return store
}

// ExchangeScope derives the opaque cache scope for one exchange: an HMAC over
// the provider base scope and the 3-axis exchange scope, length-prefixed so
// field boundaries cannot collide.
func (s *GeminiSignatureStore) ExchangeScope(base string, scope ExchangeScope) string {
	key := [32]byte{}
	if s != nil {
		key = s.scopeKey
	}
	mac := hmac.New(sha256.New, key[:])
	mac.Write([]byte("gemini-sig-scope\x00"))
	for _, field := range []string{base, scope.Principal, scope.AccountDomain, string(scope.UpstreamProtocol), scope.TargetCompat} {
		mac.Write(lenPrefixed(field))
	}
	return hex.EncodeToString(mac.Sum(nil))
}

// Key builds the identity of one function call's signature.
func (s *GeminiSignatureStore) Key(scope, callID, namespace, function string, arguments json.RawMessage) GeminiSignatureKey {
	return GeminiSignatureKey{
		Scope:      scope,
		CallID:     callID,
		Namespace:  namespace,
		Function:   function,
		ArgsSHA256: canonicalArgsSHA256(arguments),
	}
}

// canonicalArgsSHA256 hashes the canonical JSON of the call arguments: exact
// number tokens, sorted object keys, array order, and omitted-vs-null
// distinctions are preserved. Uncanonicalizable arguments fall back to the raw
// bytes, which still separates distinct calls.
func canonicalArgsSHA256(arguments json.RawMessage) string {
	canonical, err := CanonicalJSON(arguments)
	if err != nil {
		canonical = arguments
	}
	sum := sha256.Sum256(canonical)
	return hex.EncodeToString(sum[:])
}

// SetObserver installs the operation observer (the first one wins, so a
// shared store reports to one provider collector).
func (s *GeminiSignatureStore) SetObserver(observe func(op, outcome string)) {
	if s == nil {
		return
	}
	s.mu.Lock()
	if s.observe == nil {
		s.observe = observe
	}
	s.mu.Unlock()
}

// report publishes one operation outcome.
func (s *GeminiSignatureStore) report(op, outcome string) {
	s.mu.Lock()
	observe := s.observe
	s.mu.Unlock()
	if observe != nil {
		observe(op, outcome)
	}
}

// Put stores signature for key. An empty signature, or one longer than the
// entry bound, is not stored. A second, distinct signature for the same key
// marks it ambiguous so a later Get reports a safe miss.
func (s *GeminiSignatureStore) Put(key GeminiSignatureKey, signature string) {
	if s == nil || key.CallID == "" || signature == "" || len(signature) > s.maxEntryBytes {
		if s != nil && key.CallID != "" && len(signature) > s.maxEntryBytes {
			s.report("put", "oversized")
		}
		return
	}
	outcome := "ok"
	evicted := false
	// Registered before the unlock, so it runs after it.
	defer func() {
		s.report("put", outcome)
		if evicted {
			s.report("evict", "evicted")
		}
	}()
	s.mu.Lock()
	defer s.mu.Unlock()
	now := s.now()
	if existing, ok := s.entries[key]; ok {
		if now.Sub(existing.issued) <= s.ttl {
			if existing.signature != signature {
				existing.conflicts++
				outcome = "ambiguous"
			} else {
				existing.writes++
			}
			return
		}
		s.removeLocked(key)
	}
	entry := &geminiSignatureEntry{signature: signature, issued: now, bytes: len(signature), writes: 1}
	s.entries[key] = entry
	s.order = append(s.order, key)
	s.bytes += int64(entry.bytes)
	evicted = s.evictLocked()
}

// withdraw undoes one earlier Put of signature for key. An entry another
// exchange also wrote stays; one that is already gone is left alone.
func (s *GeminiSignatureStore) withdraw(key GeminiSignatureKey, signature string) {
	if key.CallID == "" || signature == "" || len(signature) > s.maxEntryBytes {
		return // Put refused it
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	entry, ok := s.entries[key]
	if !ok {
		return
	}
	if entry.signature == signature {
		entry.writes--
	} else if entry.conflicts > 0 {
		entry.conflicts--
	}
	if entry.writes <= 0 && entry.conflicts == 0 {
		s.removeLocked(key)
	}
}

// Get returns the retained signature for key. ok is false for an unknown,
// expired, ambiguous, or foreign entry — a miss, never an error.
func (s *GeminiSignatureStore) Get(key GeminiSignatureKey) (string, bool) {
	if s == nil || key.CallID == "" {
		return "", false
	}
	outcome := "miss"
	expired := false
	defer func() {
		s.report("get", outcome)
		if expired {
			s.report("evict", "evicted")
		}
	}()
	s.mu.Lock()
	defer s.mu.Unlock()
	entry, found := s.entries[key]
	if !found {
		return "", false
	}
	if s.ttl > 0 && s.now().Sub(entry.issued) > s.ttl {
		s.removeLocked(key)
		expired = true
		return "", false
	}
	if entry.conflicts > 0 {
		outcome = "ambiguous"
		return "", false
	}
	outcome = "hit"
	return entry.signature, true
}

// BoundMaxAge clamps the effective TTL to an envelope max-age. It is applied
// once at configuration time, before the store serves requests.
func (s *GeminiSignatureStore) BoundMaxAge(maxAge time.Duration) {
	if s == nil || maxAge <= 0 {
		return
	}
	s.mu.Lock()
	if maxAge < s.ttl {
		s.ttl = maxAge
	}
	s.mu.Unlock()
}

// evictLocked enforces TTL, capacity, and the byte bound (oldest-first) and
// reports whether anything was removed. Callers hold s.mu.
func (s *GeminiSignatureStore) evictLocked() bool {
	evicted := false
	now := s.now()
	for key, entry := range s.entries {
		if s.ttl > 0 && now.Sub(entry.issued) > s.ttl {
			s.removeLocked(key)
			evicted = true
		}
	}
	for len(s.entries) > s.capacity || (s.bytes > s.maxTotalBytes && len(s.entries) > 0) {
		oldest := s.order[0]
		s.order = s.order[1:]
		if _, ok := s.entries[oldest]; ok {
			s.removeLocked(oldest)
			evicted = true
		}
	}
	return evicted
}

// removeLocked deletes one entry and its order entry. Callers hold s.mu.
func (s *GeminiSignatureStore) removeLocked(key GeminiSignatureKey) {
	entry, ok := s.entries[key]
	if !ok {
		return
	}
	s.bytes -= int64(entry.bytes)
	delete(s.entries, key)
	for i, k := range s.order {
		if k == key {
			s.order = append(s.order[:i], s.order[i+1:]...)
			break
		}
	}
}

// Capacity returns the configured signature bound, for startup logging.
func (s *GeminiSignatureStore) Capacity() int {
	if s == nil {
		return 0
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.capacity
}

// TTL returns the effective signature-age bound, for startup logging.
func (s *GeminiSignatureStore) TTL() time.Duration {
	if s == nil {
		return 0
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.ttl
}

// MaxTotalBytes returns the configured byte bound, for startup logging.
func (s *GeminiSignatureStore) MaxTotalBytes() int64 {
	if s == nil {
		return 0
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.maxTotalBytes
}

// Len returns the retained signature count, for tests and observability.
func (s *GeminiSignatureStore) Len() int {
	if s == nil {
		return 0
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	return len(s.entries)
}
