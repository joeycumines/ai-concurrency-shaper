package transcode

import (
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"sync"
	"time"
)

// ReasoningReferenceStore stores sealed reference records by opaque key. Every
// value is already authenticated ciphertext: a store compromise yields no
// plaintext, and tampering fails closed when the record is opened.
type ReasoningReferenceStore interface {
	// Put stores value under key for ttl (a non-positive ttl selects the
	// store's configured default).
	Put(ctx context.Context, key string, value []byte, ttl time.Duration) error
	// Get returns the stored value and whether it exists. A missing or
	// expired entry is (nil, false, nil), never an error.
	Get(ctx context.Context, key string) ([]byte, bool, error)
	// CompareAndDelete deletes key only when its value equals expected,
	// atomically with respect to other store operations. It is the
	// authorize-then-delete primitive of single-use references.
	CompareAndDelete(ctx context.Context, key string, expected []byte) (bool, error)
	// Stats reports the store's bounded state for the metrics gauges.
	Stats() ReferenceStoreStats
	// Close releases the store and zeroizes whatever plaintext-equivalent
	// buffers it owns.
	Close() error
}

// ReferenceStoreStats is one store's bounded-state reading.
type ReferenceStoreStats struct {
	Entries   int
	Bytes     int64
	Evictions int64
	// IdleConns and OpenConns are meaningful for a pooled network store.
	IdleConns int
	OpenConns int
}

// The reference-store key namespace keeps shared Redis databases clean.
const EnvelopeReferenceKeyPrefix = "acs:v2:ref:"

// ReferenceStoreKey derives one store key from the handle's key id and handle.
func ReferenceStoreKey(storeKey []byte, kid [8]byte, handle []byte) string {
	mac := hmac.New(sha256.New, storeKey)
	mac.Write([]byte("key\x00"))
	mac.Write(kid[:])
	mac.Write(handle)
	return EnvelopeReferenceKeyPrefix + hex.EncodeToString(mac.Sum(nil))
}

// MemoryReferenceStore is the in-process reference store: bounded by entry
// count, total bytes, and TTL, evicting oldest-first and zeroizing every buffer
// it releases.
type MemoryReferenceStore struct {
	mu        sync.Mutex
	entries   map[string]*memoryReferenceEntry
	order     []string
	capacity  int
	maxBytes  int64
	ttl       time.Duration
	bytes     int64
	evictions int64
	now       func() time.Time
}

// memoryReferenceEntry is one retained record.
type memoryReferenceEntry struct {
	data    []byte
	expires time.Time
}

// MemoryReferenceConfig bounds the in-process store. Non-positive values
// select the documented defaults.
type MemoryReferenceConfig struct {
	Capacity int
	MaxBytes int64
	TTL      time.Duration
}

// Default reference-store bounds.
const (
	DefaultReferenceStoreCapacity = 4096
	DefaultReferenceStoreMaxBytes = 64 << 20
	DefaultReferenceStoreTTL      = 2 * time.Hour
)

// NewMemoryReferenceStore returns an empty bounded store.
func NewMemoryReferenceStore(config MemoryReferenceConfig) *MemoryReferenceStore {
	capacity, maxBytes, ttl := config.Capacity, config.MaxBytes, config.TTL
	if capacity <= 0 {
		capacity = DefaultReferenceStoreCapacity
	}
	if maxBytes <= 0 {
		maxBytes = DefaultReferenceStoreMaxBytes
	}
	if ttl <= 0 {
		ttl = DefaultReferenceStoreTTL
	}
	return &MemoryReferenceStore{
		entries:  make(map[string]*memoryReferenceEntry),
		capacity: capacity,
		maxBytes: maxBytes,
		ttl:      ttl,
		now:      time.Now,
	}
}

// Put stores one record, evicting until it fits.
func (s *MemoryReferenceStore) Put(_ context.Context, key string, value []byte, ttl time.Duration) error {
	if s == nil {
		return nil
	}
	if ttl <= 0 {
		ttl = s.ttl
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	s.expireLocked()
	if existing, ok := s.entries[key]; ok {
		s.bytes -= int64(len(existing.data))
		clear(existing.data)
		delete(s.entries, key)
	}
	if int64(len(value)) > s.maxBytes {
		// It can never fit: refuse before evicting anything for it.
		return errEnvelopeLimitExceeded
	}
	for len(s.entries) >= s.capacity || (len(s.entries) > 0 && s.bytes+int64(len(value)) > s.maxBytes) {
		s.evictOldestLocked()
	}
	copied := append([]byte(nil), value...)
	s.entries[key] = &memoryReferenceEntry{data: copied, expires: s.now().Add(ttl)}
	s.order = append(s.order, key)
	s.bytes += int64(len(copied))
	s.compactOrderLocked()
	return nil
}

// Get returns one record, or a clean miss.
func (s *MemoryReferenceStore) Get(_ context.Context, key string) ([]byte, bool, error) {
	if s == nil {
		return nil, false, nil
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	entry, ok := s.entries[key]
	if !ok {
		return nil, false, nil
	}
	if s.now().After(entry.expires) {
		s.deleteLocked(key)
		return nil, false, nil
	}
	// Callers hold the value outside the lock while they verify and decrypt
	// it, so they must never observe this store's buffer being zeroized by a
	// concurrent delete or eviction.
	return append([]byte(nil), entry.data...), true, nil
}

// CompareAndDelete deletes key only when its value equals expected.
func (s *MemoryReferenceStore) CompareAndDelete(_ context.Context, key string, expected []byte) (bool, error) {
	if s == nil {
		return false, nil
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	entry, ok := s.entries[key]
	if !ok {
		return false, nil
	}
	if s.now().After(entry.expires) {
		s.deleteLocked(key)
		return false, nil
	}
	if !hmac.Equal(entry.data, expected) {
		return false, nil
	}
	s.deleteLocked(key)
	return true, nil
}

// Stats reports the retained entries and bytes.
func (s *MemoryReferenceStore) Stats() ReferenceStoreStats {
	if s == nil {
		return ReferenceStoreStats{}
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	s.expireLocked()
	return ReferenceStoreStats{Entries: len(s.entries), Bytes: s.bytes, Evictions: s.evictions}
}

// Close drops every record.
func (s *MemoryReferenceStore) Close() error {
	if s == nil {
		return nil
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	for key := range s.entries {
		s.deleteLocked(key)
	}
	s.order = nil
	return nil
}

// compactOrderLocked drops order tombstones once they dominate, so the
// insertion order stays proportional to the retained entries.
func (s *MemoryReferenceStore) compactOrderLocked() {
	if len(s.order) <= 2*len(s.entries)+64 {
		return
	}
	live := make([]string, 0, len(s.entries))
	for _, key := range s.order {
		if _, ok := s.entries[key]; ok {
			live = append(live, key)
		}
	}
	s.order = live
}

// deleteLocked releases one entry and zeroizes its buffer.
func (s *MemoryReferenceStore) deleteLocked(key string) {
	entry, ok := s.entries[key]
	if !ok {
		return
	}
	clear(entry.data)
	s.bytes -= int64(len(entry.data))
	delete(s.entries, key)
}

// expireLocked drops every expired entry.
func (s *MemoryReferenceStore) expireLocked() {
	now := s.now()
	for key, entry := range s.entries {
		if now.After(entry.expires) {
			s.deleteLocked(key)
		}
	}
}

// evictOldestLocked drops the oldest live entry.
func (s *MemoryReferenceStore) evictOldestLocked() {
	for len(s.order) > 0 {
		key := s.order[0]
		s.order = s.order[1:]
		if _, ok := s.entries[key]; ok {
			s.deleteLocked(key)
			s.evictions++
			return
		}
	}
}
