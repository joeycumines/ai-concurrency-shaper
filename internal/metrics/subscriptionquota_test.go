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
	"testing"
	"time"
)

// TestResetKeepsSubscriptionQuotaState proves Reset zeroes the report counters
// but keeps the upstream's current quota, which no later request may report
// again for a while.
func TestResetKeepsSubscriptionQuotaState(t *testing.T) {
	c := NewCollector()
	report := SubscriptionQuota{
		Plan:       "plus",
		Primary:    SubscriptionWindow{Known: true, UsedPercent: 42.5, WindowMinutes: 300},
		Credits:    SubscriptionCredits{Known: true, BalanceKnown: true, Balance: 12.5},
		ObservedAt: time.Unix(1_700_000_000, 0),
	}
	c.ObserveSubscriptionQuota(report, "header")
	c.ObserveSubscriptionQuota(report, "stream")
	if got := c.Snapshot().SubscriptionQuota; got.HeaderUpdates != 1 || got.StreamUpdates != 1 {
		t.Fatalf("updates before Reset = %+v", got)
	}
	c.Reset()
	if got := c.Snapshot().SubscriptionQuota; got != report {
		t.Fatalf("quota after Reset = %+v, want %+v", got, report)
	}
}
