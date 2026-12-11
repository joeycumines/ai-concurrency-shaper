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
	mu          sync.Mutex
	jwksRefresh map[string]int64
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

// Reset zeroes every server-scope counter.
func (c *ServerCollector) Reset() {
	if c == nil {
		return
	}
	c.mu.Lock()
	c.jwksRefresh = nil
	c.mu.Unlock()
}

// ServerSnapshot is one point-in-time server-scope reading.
type ServerSnapshot struct {
	// JWKSRefresh counts refresh results, keyed as "scope\x00result".
	JWKSRefresh map[string]int64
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
	return out
}
