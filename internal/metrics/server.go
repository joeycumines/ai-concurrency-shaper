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

package metrics

import (
	"maps"
	"sync"
)

// ServerCollector holds server-scope counters shared by every provider: the
// state that belongs to the process rather than to one route. It is exported
// next to the provider collectors and reset with them.
type ServerCollector struct {
	mu            sync.Mutex
	jwksRefresh   map[string]int64
	keyringReload map[string]int64
	storeOps      map[string]int64
	// storeReadings are registered reference stores, read at scrape time.
	storeReadings []ReferenceStoreReading
}

// ReferenceStoreStatsFunc reports one reference store's bounded state.
type ReferenceStoreStatsFunc func() (entries int, bytes int64, evictions int64, idleConns, openConns int)

// ReferenceStoreReading is one registered reference store.
type ReferenceStoreReading struct {
	Scope   string
	Backend string
	Stats   ReferenceStoreStatsFunc
}

// RegisterReferenceStore adds one store to the scrape-time gauge set.
func (c *ServerCollector) RegisterReferenceStore(scope, backend string, stats ReferenceStoreStatsFunc) {
	if c == nil || scope == "" || backend == "" || stats == nil {
		return
	}
	c.mu.Lock()
	c.storeReadings = append(c.storeReadings, ReferenceStoreReading{Scope: scope, Backend: backend, Stats: stats})
	c.mu.Unlock()
}

// IncReferenceStoreOperation records one store operation outcome.
func (c *ServerCollector) IncReferenceStoreOperation(scope, backend, op, outcome string) {
	if c == nil || scope == "" || backend == "" || op == "" || outcome == "" {
		return
	}
	c.mu.Lock()
	if c.storeOps == nil {
		c.storeOps = make(map[string]int64)
	}
	c.storeOps[scope+"\x00"+backend+"\x00"+op+"\x00"+outcome]++
	c.mu.Unlock()
}

// NewServerCollector returns an empty server collector.
func NewServerCollector() *ServerCollector {
	return &ServerCollector{}
}

// IncJWKSRefresh records one JWKS refresh outcome for the named scope.
func (c *ServerCollector) IncJWKSRefresh(scope, result string) {
	if c == nil || scope == "" || result == "" {
		return
	}
	c.mu.Lock()
	if c.jwksRefresh == nil {
		c.jwksRefresh = make(map[string]int64)
	}
	c.jwksRefresh[scope+"\x00"+result]++
	c.mu.Unlock()
}

// IncEnvelopeKeyringReload records one keyring reload outcome.
func (c *ServerCollector) IncEnvelopeKeyringReload(result string) {
	if c == nil || result == "" {
		return
	}
	c.mu.Lock()
	if c.keyringReload == nil {
		c.keyringReload = make(map[string]int64)
	}
	c.keyringReload[result]++
	c.mu.Unlock()
}

// Reset zeroes the counters this collector owns. The reference-store readings,
// including the eviction totals, come from the live stores and keep their
// values.
func (c *ServerCollector) Reset() {
	if c == nil {
		return
	}
	c.mu.Lock()
	c.jwksRefresh = nil
	c.keyringReload = nil
	c.storeOps = nil
	c.mu.Unlock()
}

// ServerSnapshot is one point-in-time server-scope reading.
type ServerSnapshot struct {
	// JWKSRefresh counts refresh results, keyed as "scope\x00result".
	JWKSRefresh map[string]int64
	// KeyringReload counts keyring reload outcomes.
	KeyringReload map[string]int64
	// StoreOps counts reference-store operations, keyed as
	// "scope\x00backend\x00op\x00outcome".
	StoreOps map[string]int64
	// ReferenceStores carries each registered store's current reading.
	ReferenceStores []ReferenceStoreSnapshot
}

// ReferenceStoreSnapshot is one reference store's scrape-time reading.
type ReferenceStoreSnapshot struct {
	Scope     string
	Backend   string
	Entries   int
	Bytes     int64
	Evictions int64
	IdleConns int
	OpenConns int
}

// Snapshot copies the current server-scope counters.
func (c *ServerCollector) Snapshot() ServerSnapshot {
	if c == nil {
		return ServerSnapshot{}
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	var out ServerSnapshot
	if len(c.jwksRefresh) > 0 {
		out.JWKSRefresh = make(map[string]int64, len(c.jwksRefresh))
		maps.Copy(out.JWKSRefresh, c.jwksRefresh)
	}
	if len(c.keyringReload) > 0 {
		out.KeyringReload = make(map[string]int64, len(c.keyringReload))
		maps.Copy(out.KeyringReload, c.keyringReload)
	}
	if len(c.storeOps) > 0 {
		out.StoreOps = make(map[string]int64, len(c.storeOps))
		maps.Copy(out.StoreOps, c.storeOps)
	}
	for _, reading := range c.storeReadings {
		entries, bytes, evictions, idle, open := reading.Stats()
		out.ReferenceStores = append(out.ReferenceStores, ReferenceStoreSnapshot{
			Scope: reading.Scope, Backend: reading.Backend, Entries: entries,
			Bytes: bytes, Evictions: evictions, IdleConns: idle, OpenConns: open,
		})
	}
	return out
}
