// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package statestore

import (
	"time"

	"github.com/ravindu-rev/ruralz/internal/telemetry/catalog"
)

const (
	// MaxBudgetLimits is the most counters one Budget reserves against, the
	// entries of an ai.token-budget Policy's config.limits
	// (docs/architecture/02-configuration-model.md "Registered from feature
	// documents").
	MaxBudgetLimits = 8
	// MaxBudgetCount is the most a Token Budget counter holds, 2^53-1
	// tokens or millionths of a currency unit: the largest integer the
	// State Store's scripts count exactly. A settlement past it stays at it.
	MaxBudgetCount = 1<<53 - 1
	// ReservationTTL is the longest the State Store keeps the record of a
	// reservation for its settlement
	// (docs/architecture/06-ai-llm-gateway.md "Shared and currency
	// budgets", Counters).
	ReservationTTL = 24 * time.Hour
)

// ReservationID names one reservation of a Token Budget: 128 random bits
// the caller draws for each Budget call. Its settlement names it too, so
// the State Store settles a reservation once, however often the settlement
// arrives, and never touches the charge of another request. The zero ID
// means none.
type ReservationID [16]byte

// IsZero reports the zero ReservationID.
func (id ReservationID) IsZero() bool { return id == ReservationID{} }

// BudgetCounter names one counter of a Token Budget: that of a Consumer
// quota (config.consumerQuota), or that of one entry of an ai.token-budget
// Policy's config.limits (docs/architecture/06-ai-llm-gateway.md "Shared
// and currency budgets", Counters).
type BudgetCounter struct {
	// Quota is the Consumer quota's name, empty for an entry of
	// config.limits.
	Quota string
	// Policy and Unit name the counter of an entry of config.limits: the
	// Policy's name, and tokens or the entry's currency code. Both are
	// empty with Quota.
	Policy, Unit string
	// Window is the length of the epoch-aligned window.
	Window time.Duration
	// Month counts the UTC calendar month instead of Window, which is then
	// ignored.
	Month bool
}

// valid reports whether c names one counter over a window of at least 1 ms
// or a calendar month.
func (c BudgetCounter) valid() bool {
	named := c.Quota != "" && c.Policy == "" && c.Unit == "" ||
		c.Quota == "" && c.Policy != "" && c.Unit != ""
	return named && (c.Month || c.Window.Milliseconds() > 0)
}

// same reports whether c and o are one counter: a calendar month ignores
// Window.
func (c BudgetCounter) same(o BudgetCounter) bool {
	if c.Month {
		c.Window = 0
	}
	if o.Month {
		o.Window = 0
	}
	return c == o
}

// LogAttrs returns the counter as the key-value pairs of a log record: the
// Consumer quota's name, or the Policy and the unit, then the window, month
// for a calendar month.
func (c BudgetCounter) LogAttrs() []any {
	window := c.Window.String()
	if c.Month {
		window = "month"
	}
	if c.Quota != "" {
		return []any{"quota", c.Quota, "window", window}
	}
	return []any{catalog.KeyPolicy, c.Policy, "unit", c.Unit, "window", window}
}

// BudgetLimit is one counter of a Budget: the budget of its window, what
// the call reserves of it, and what the State Store found.
type BudgetLimit struct {
	BudgetCounter

	// Limit is the window's budget and Amount is R, both in the counter's
	// unit: tokens, or millionths of the currency unit. A Limit above
	// MaxBudgetCount counts as MaxBudgetCount. The remaining budget always
	// covers an Amount of 0, even when a settlement took the window past
	// its limit; a negative Limit or Amount is an error reply (RZ-STS-002).
	Limit, Amount int64

	// WindowStart and WindowEnd bound the window the server's clock picked
	// from the Node's two candidates (QuotaCandidates).
	WindowStart, WindowEnd time.Time
	// Used is the window's count as the decision found it, plus Amount once
	// reserved.
	Used int64
}

// Asked returns the limit and the amount a driver decides with: the limit
// at most MaxBudgetCount and the amount at most one above it. No limit
// covers such an amount, so the caps change no decision and keep the
// library's numbers exact.
func (l *BudgetLimit) Asked() (limit, amount int64) {
	limit = min(l.Limit, MaxBudgetCount)
	return limit, min(l.Amount, limit+1)
}

// Budget is one ai.token-budget Policy's call: it reserves R against every
// limit, or against none when the remaining budget of one of them does not
// cover it (docs/architecture/06-ai-llm-gateway.md "Token Budget",
// Admission). The server's clock picks each window from the Node's two
// candidates. The Budgets one Consume runs as one script reserve together
// or not at all: each decides in order, a counter two of them name counts
// both, and nothing is reserved until all of them allowed.
type Budget struct {
	// ID names the reservation; a zero ID, or one a reservation not yet
	// settled holds, is an error reply (RZ-STS-002).
	ID ReservationID
	// Digest is the SHA-256 of the value the counters belong to,
	// consumer.name or the value of config.key: the hash tag of every
	// counter.
	Digest Digest
	// Limits are the counters, 1 to MaxBudgetLimits distinct ones.
	Limits []BudgetLimit

	// Allowed reports that every limit covers its amount.
	Allowed bool
	// Reserved reports that the State Store reserved: false on an allowed
	// Budget whose script a later one denied.
	Reserved bool
	// Denied is the limit that denied, -1 when allowed. When several do, it
	// is the one whose window closes last, the first of those that close
	// together, since no earlier retry could pass.
	Denied int
	// RetryAfter is the time to the close of the denying limit's window, 0
	// when allowed.
	RetryAfter time.Duration
	ServerNow  time.Time
	// Offered is the Node clock reading the candidate windows came from,
	// set while the State Store holds the reservation or, after a lost
	// reply (RZ-STS-001), may hold it; zero when it reserved nothing.
	Offered time.Time
}

// Valid reports whether a driver can decide b: it has an ID, and 1 to
// MaxBudgetLimits distinct counters whose limits and amounts are at least
// 0. A driver answers any other Budget with RZ-STS-002.
func (b *Budget) Valid() bool {
	if b.ID.IsZero() || len(b.Limits) == 0 || len(b.Limits) > MaxBudgetLimits {
		return false
	}
	for i := range b.Limits {
		l := &b.Limits[i]
		if !l.valid() || l.Limit < 0 || l.Amount < 0 {
			return false
		}
		for j := range i {
			if l.same(b.Limits[j].BudgetCounter) {
				return false
			}
		}
	}
	return true
}

// Reset clears the outcome. A driver resets every Budget it takes before
// anything can fail, so a failed call never shows an earlier answer.
func (b *Budget) Reset() {
	b.Allowed, b.Reserved, b.Denied, b.RetryAfter = false, false, -1, 0
	b.ServerNow, b.Offered = time.Time{}, time.Time{}
	for i := range b.Limits {
		l := &b.Limits[i]
		l.WindowStart, l.WindowEnd, l.Used = time.Time{}, time.Time{}, 0
	}
}

// Decide answers the call from the window and the count the driver found
// for each limit, at the server time now, and reports Allowed. It reserves
// nothing.
func (b *Budget) Decide(now time.Time) bool {
	b.Denied, b.RetryAfter, b.ServerNow = -1, 0, now
	var end time.Time
	for i := range b.Limits {
		l := &b.Limits[i]
		if limit, amount := l.Asked(); amount == 0 || l.Used <= limit-amount {
			continue
		}
		if b.Denied < 0 || l.WindowEnd.After(end) {
			b.Denied, end = i, l.WindowEnd
		}
	}
	b.Allowed = b.Denied < 0
	if !b.Allowed {
		b.RetryAfter = end.Sub(now)
	}
	return b.Allowed
}

// Confirm records that the State Store reserved the amounts of an allowed
// Budget.
func (b *Budget) Confirm() {
	b.Reserved = true
	for i := range b.Limits {
		l := &b.Limits[i]
		l.Used += l.Amount
	}
}

// Settle returns the settlement that moves the charge of the reservation
// from each limit's Amount to charge(i), what the request used in the unit
// of Limits[i], or nil when the State Store reserved nothing. After a lost
// reply it returns one too, which changes nothing when the script never
// ran. The settlement keeps no reference to b.
func (b *Budget) Settle(charge func(limit int) int64) *Settlement {
	if b.Offered.IsZero() {
		return nil
	}
	s := &Settlement{ID: b.ID, Digest: b.Digest, Offered: b.Offered, Charges: make([]BudgetCharge, len(b.Limits))}
	for i := range b.Limits {
		s.Charges[i] = BudgetCharge{BudgetCounter: b.Limits[i].BudgetCounter, Amount: min(charge(i), MaxBudgetCount)}
	}
	return s
}

// Release returns the settlement that charges the request nothing, or nil
// when the State Store reserved nothing.
func (b *Budget) Release() *Settlement { return b.Settle(func(int) int64 { return 0 }) }

// BudgetCharge is what one counter of a reservation is charged in the end,
// in the counter's unit.
type BudgetCharge struct {
	BudgetCounter
	Amount int64
}

// Settlement moves the charge of one reservation to what its request used,
// in the windows that reserved it and possibly past their limits
// (docs/architecture/06-ai-llm-gateway.md "Settlement"). It applies once:
// a second one, one for a reservation the State Store never made, and one
// after the reservation's record expired change nothing. A counter that
// expired is left alone. Budget.Settle and Budget.Release build it.
type Settlement struct {
	ID     ReservationID
	Digest Digest
	// Offered is the Budget's: it names the two candidate windows of each
	// counter, of which the reservation's record holds the one charged.
	Offered time.Time
	// Charges are the Budget's limits in their order.
	Charges []BudgetCharge
}

// Valid reports whether a driver can settle s: it names a reservation and
// 1 to MaxBudgetLimits distinct counters, each charged 0 to MaxBudgetCount.
// A driver answers any other Settlement, and a nil one, with RZ-STS-002.
func (s *Settlement) Valid() bool {
	if s == nil || s.ID.IsZero() || s.Offered.IsZero() || len(s.Charges) == 0 || len(s.Charges) > MaxBudgetLimits {
		return false
	}
	for i := range s.Charges {
		c := &s.Charges[i]
		if !c.valid() || c.Amount < 0 || c.Amount > MaxBudgetCount {
			return false
		}
		for j := range i {
			if c.same(s.Charges[j].BudgetCounter) {
				return false
			}
		}
	}
	return true
}
