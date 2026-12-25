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

import "time"

// SubscriptionQuota is the most recent vendor-reported quota state for one
// subscription mount. A zero window or credits value means "not reported";
// ObservedAt marks the last accepted report.
type SubscriptionQuota struct {
	Plan       string
	Primary    SubscriptionWindow
	Secondary  SubscriptionWindow
	Credits    SubscriptionCredits
	ObservedAt time.Time
	// HeaderUpdates and StreamUpdates count accepted reports by source.
	HeaderUpdates int64
	StreamUpdates int64
}

// SubscriptionWindow is one rolling quota window. ResetAt is absolute.
type SubscriptionWindow struct {
	Known         bool
	UsedPercent   float64
	WindowMinutes int64
	ResetAt       time.Time
}

// SubscriptionCredits is the credit balance a plan may spill into. Known marks
// a credits report; Balance is meaningful only when BalanceKnown, because a
// report may carry the flags without a usable balance.
type SubscriptionCredits struct {
	Known        bool
	HasCredits   bool
	Unlimited    bool
	BalanceKnown bool
	Balance      float64
}

// ObserveSubscriptionQuota merges one subscription upstream quota report.
// Only fields the report actually carried overwrite the retained state, so an
// in-band event with just the primary window keeps a known secondary window.
// source is "header" or "stream".
func (c *Collector) ObserveSubscriptionQuota(report SubscriptionQuota, source string) {
	c.quotaMu.Lock()
	defer c.quotaMu.Unlock()
	if report.Plan != "" {
		c.quota.Plan = report.Plan
	}
	if report.Primary.Known {
		c.quota.Primary = report.Primary
	}
	if report.Secondary.Known {
		c.quota.Secondary = report.Secondary
	}
	if report.Credits.Known {
		c.quota.Credits = report.Credits
	}
	if !report.ObservedAt.IsZero() {
		c.quota.ObservedAt = report.ObservedAt
	}
	switch source {
	case "header":
		c.quota.HeaderUpdates++
	case "stream":
		c.quota.StreamUpdates++
	}
}
