// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package redis

import (
	"context"
	"math"
	"strconv"
	"strings"
	"time"

	"github.com/redis/rueidis"

	"github.com/ravindu-rev/ruralz/internal/statestore"
	"github.com/ravindu-rev/ruralz/internal/statestore/breaker"
	"github.com/ravindu-rev/ruralz/internal/statestore/keys"
	"github.com/ravindu-rev/ruralz/internal/telemetry/catalog"
	"github.com/ravindu-rev/ruralz/internal/telemetry/emit"
)

// epoch2026 is 2026-01-01T00:00:00Z in Unix seconds, the GCRA time base:
// microseconds since it stay exact in a float64.
const epoch2026 = 1767225600

// stackLimits is how many limits' TATs a GCRA outcome keeps on the stack;
// more limits allocate.
const stackLimits = 16

// maxCount caps float counts converted to int64.
const maxCount = 1 << 62

// instant is one server TIME reading in the units the library uses.
type instant struct {
	// us is GCRA time: microseconds since the 2026 epoch.
	us float64
	// ms is Unix milliseconds: Quota windows.
	ms int64
}

// instantOf reads TIME's seconds and microseconds as the library does.
func instantOf(sec, usec int64) instant {
	return instant{us: float64((sec-epoch2026)*1_000_000 + usec), ms: sec*1000 + usec/1000}
}

// gcraParams returns one limit's emission interval T and tolerance τ in
// microseconds, as the Node sends them: T = window_us / requests,
// τ = burst × window_us / requests. ok is false for a limit the library
// refuses.
func gcraParams(l statestore.GCRALimit) (t, tau float64, ok bool) {
	wus := float64(l.Window.Microseconds())
	if l.Requests <= 0 || l.Burst < 0 || wus <= 0 {
		return 0, 0, false
	}
	req := float64(l.Requests)
	return wus / req, float64(l.Burst) * wus / req, true
}

// gcraSlack returns how far TAT may lead now for cost units of a limit
// to conform, τ - (cost - 1) × T, rounded as the library rounds it: the
// explicit conversion keeps the product from fusing into the subtraction.
func gcraSlack(t, tau float64, cost int64) float64 { return tau - float64(float64(cost-1)*t) }

// gcraAdvance returns the TAT after an allow charging cost units,
// TAT + cost × T, rounded as the library rounds it.
func gcraAdvance(tat, t float64, cost int64) float64 { return tat + float64(float64(cost)*t) }

// toInt64 converts a non-negative float count, saturating.
func toInt64(f float64) int64 {
	if f >= maxCount {
		return maxCount
	}
	return int64(f)
}

// micros converts a whole number of microseconds to a Duration.
func micros(us float64) time.Duration { return time.Duration(toInt64(us)) * time.Microsecond }

// quotaCost returns the cost a Quota call sends: its Cost, at most
// Limit + 1. Every cost above Limit is denied whatever the count, so the
// cap changes no decision and keeps the library's numbers exact.
func quotaCost(q *statestore.Quota) int64 {
	cost, _ := statestore.Cost(q.Cost)
	if q.Limit < math.MaxInt64 && cost > q.Limit+1 {
		cost = q.Limit + 1
	}
	return cost
}

// validQuota reports whether the library would take q: a cost and a
// limit of at least 0, and a window of at least 1 ms unless it counts a
// calendar month.
func validQuota(q *statestore.Quota) bool {
	_, ok := statestore.Cost(q.Cost)
	return ok && q.Limit >= 0 && (q.Month || q.Window.Milliseconds() > 0)
}

// formatFloat writes f so a strtod reads it back exactly.
func formatFloat(f float64) string { return strconv.FormatFloat(f, 'g', -1, 64) }

// Consume runs, as one EVALSHA, the longest prefix of calls whose keys
// share a hash slot, in order, stopping at the first deny: every call of
// the group is Done up to and including the deny, calls after it stay
// !Done, and a failure fails every call of the group. The round trip's
// timeout is the smallest of the group, clamped by the per-request
// deadline.
func (d *Driver) Consume(ctx context.Context, rb *statestore.RequestBudget, calls []*statestore.Call) int {
	if len(calls) == 0 {
		return 0
	}
	first := calls[0]
	slot := keys.SlotOf(first)
	n := 1
	if slot >= 0 {
		for n < len(calls) && keys.SlotOf(calls[n]) == slot {
			n++
		}
	}
	group := calls[:n]
	rt, batch := statestore.TripSingle, -1
	if n > 1 {
		rt, batch = statestore.TripScriptMulti, 0
	}
	timeout := first.Timeout
	for _, c := range group {
		c.Done, c.Err, c.Elapsed, c.Batch, c.Trip = false, nil, 0, batch, rt
		timeout = min(timeout, c.Timeout)
		if c.Kind == statestore.OpBudget {
			c.Budget.Reset()
		}
	}
	stripe := stripeOf(rb)
	if slot < 0 {
		// Not a consumptive call: an error reply.
		first.Err = statestore.ErrFailed
		d.count(stripe, first.Kind.Label(), statestore.ResultError)
		return n
	}
	d.consume(ctx, rb, group, uint16(slot), timeout, rt.Label(first.Kind), stripe) //nolint:gosec // G115: a slot below 16384
	return n
}

// consume runs one consumptive group.
func (d *Driver) consume(ctx context.Context, rb *statestore.RequestBudget, group []*statestore.Call, slot uint16, timeout time.Duration, label int, stripe emit.Stripe) {
	skip := func(err *statestore.Error) {
		for _, c := range group {
			c.Err = err
			d.count(stripe, c.Kind.Label(), err.Result())
		}
	}
	sh := d.shardOfSlot(slot)
	if sh.noScripts.Load() {
		skip(statestore.ErrUnsupported)
		return
	}
	t, ok := d.callTimeout(ctx, rb, timeout)
	if !ok {
		skip(statestore.ErrNotAttempted)
		return
	}
	if d.closed.Load() {
		skip(statestore.ErrFailed)
		return
	}
	tr := d.getTrip()
	node := time.UnixMilli(d.clk.Now().UnixMilli()).UTC()
	if !d.encodeConsume(tr, group, node.UnixMilli()) {
		d.putTrip(tr)
		for _, c := range group {
			c.Err = statestore.ErrFailed
		}
		d.count(stripe, label, statestore.ResultError)
		return
	}
	if sh.brk.State() == breaker.Open {
		d.putTrip(tr)
		skip(statestore.ErrBreakerOpen)
		return
	}
	shs := [1]*shard{sh}
	tr.setShards(shs[:])
	if err := d.admit(tr); err != nil {
		d.putTrip(tr)
		skip(err)
		return
	}
	zone := d.tripZone(tr)
	if !d.launch(ctx, tr) {
		d.putTrip(tr)
		skip(statestore.ErrFailed)
		return
	}
	// From here the server may hold the group's reservations.
	offer(group, node)
	begin(rb, tr.start)
	out, elapsed := tr.wait(ctx, t)
	spend(rb, elapsed)
	if out != replied {
		for _, c := range group {
			c.Err, c.Elapsed = statestore.ErrTimeout, elapsed
		}
		d.finishConsume(stripe, label, zone, group, statestore.ResultTimeout, elapsed)
		return
	}
	res := statestore.ResultOK
	m, _, err := tr.result(0)
	switch {
	case err != nil:
		if _, answered := rueidis.IsRedisErr(err); answered {
			// The library writes no reservation before an error reply.
			offer(group, time.Time{})
		}
		d.logSkew(ctx, group, err)
		e := tr.failure(ctx, 0, err)
		for _, c := range group {
			c.Done, c.Err = false, e
		}
		res = statestore.ResultError
	case !d.parseConsume(m, group):
		tr.fail(0)
		for _, c := range group {
			c.Done, c.Err = false, statestore.ErrFailed
		}
		res = statestore.ResultError
	}
	for _, c := range group {
		c.Elapsed = elapsed
	}
	tr.settle(true)
	d.putTrip(tr)
	d.finishConsume(stripe, label, zone, group, res, elapsed)
}

// offer records on the group's budgets the Node clock reading their
// candidate windows came from, or, zero, that the server reserved nothing.
func offer(group []*statestore.Call, node time.Time) {
	for _, c := range group {
		if c.Kind == statestore.OpBudget {
			c.Budget.Offered = node
		}
	}
}

// finishConsume records one attempted consumptive round trip.
func (d *Driver) finishConsume(stripe emit.Stripe, label, zone int, group []*statestore.Call, res statestore.Result, elapsed time.Duration) {
	d.count(stripe, label, res)
	d.observe(stripe, label, zone, elapsed)
	for _, c := range group {
		d.countOps(stripe, c.Kind.Label(), 1)
	}
}

// encodeConsume writes the group's EVALSHA. KEYS are, per call, every
// limit's TAT key; a Quota's two window keys (the window of the Node clock
// reading nodeMs and its nearer neighbor, statestore.QuotaCandidates); a
// Budget's reservation record, then each limit's two window keys; or a
// Plugin key. ARGV is c, the call count, then per call g, the cost, the
// limit count and each limit's T and τ; q, the limit, the cost (quotaCost)
// and each candidate's start and end; b, the limit count and, per limit,
// the limit, the amount and each candidate's start and end; or p, the
// increment and its TTL. False is a call the library would refuse.
func (d *Driver) encodeConsume(tr *trip, group []*statestore.Call, nodeMs int64) bool {
	nkeys := 0
	for _, c := range group {
		switch c.Kind {
		case statestore.OpGCRA:
			g := &c.GCRA
			if _, ok := statestore.Cost(g.Cost); !ok || len(g.Out) < len(g.Limits) {
				return false
			}
			for _, l := range g.Limits {
				if _, _, ok := gcraParams(l); !ok {
					return false
				}
			}
			nkeys += len(g.Limits)
		case statestore.OpQuota:
			if !validQuota(&c.Quota) {
				return false
			}
			nkeys += 2
		case statestore.OpPluginIncr:
			if c.Plugin.TTL < time.Millisecond {
				return false
			}
			nkeys++
		case statestore.OpBudget:
			if !c.Budget.Valid() {
				return false
			}
			nkeys += 1 + 2*len(c.Budget.Limits)
		default:
			return false
		}
	}
	tr.cmd(0, "EVALSHA", d.sha, strconv.Itoa(nkeys))
	var buf [512]byte
	for _, c := range group {
		switch c.Kind {
		case statestore.OpGCRA:
			g := &c.GCRA
			for _, l := range g.Limits {
				tr.key(string(keys.AppendRateLimit(buf[:0], g.Policy, l, g.Digest)))
			}
		case statestore.OpPluginIncr:
			tr.key(c.Plugin.Key)
		case statestore.OpBudget:
			b := &c.Budget
			tr.key(string(keys.AppendReservation(buf[:0], b.ID, b.Digest)))
			for i := range b.Limits {
				tr.counterKeys(b.Limits[i].BudgetCounter, nodeMs, b.Digest)
			}
		default: // statestore.OpQuota: the check above takes no other kind
			q := &c.Quota
			a, b := statestore.QuotaCandidates(nodeMs, q.Window, q.Month)
			tr.key(string(keys.AppendQuotaCounter(buf[:0], q.Name, q.Window, q.Month, time.UnixMilli(a.Start), q.Digest)))
			tr.key(string(keys.AppendQuotaCounter(buf[:0], q.Name, q.Window, q.Month, time.UnixMilli(b.Start), q.Digest)))
		}
	}
	tr.arg(opConsume)
	tr.arg(strconv.Itoa(len(group)))
	for _, c := range group {
		switch c.Kind {
		case statestore.OpPluginIncr:
			tr.arg(kindPlugin)
			tr.arg(strconv.FormatInt(c.Plugin.Delta, 10))
			tr.arg(strconv.FormatInt(c.Plugin.TTL.Milliseconds(), 10))
		case statestore.OpGCRA:
			g := &c.GCRA
			cost, _ := statestore.Cost(g.Cost)
			tr.arg(kindGCRA)
			tr.arg(strconv.FormatInt(cost, 10))
			tr.arg(strconv.Itoa(len(g.Limits)))
			for _, l := range g.Limits {
				t, tau, _ := gcraParams(l)
				tr.arg(formatFloat(t))
				tr.arg(formatFloat(tau))
			}
		case statestore.OpBudget:
			b := &c.Budget
			tr.arg(kindBudget)
			tr.arg(strconv.Itoa(len(b.Limits)))
			for i := range b.Limits {
				l := &b.Limits[i]
				limit, amount := l.Asked()
				tr.arg(strconv.FormatInt(limit, 10))
				tr.arg(strconv.FormatInt(amount, 10))
				tr.candidateArgs(statestore.QuotaCandidates(nodeMs, l.Window, l.Month))
			}
		default: // statestore.OpQuota
			q := &c.Quota
			tr.arg(kindQuota)
			tr.arg(strconv.FormatInt(q.Limit, 10))
			tr.arg(strconv.FormatInt(quotaCost(q), 10))
			tr.candidateArgs(statestore.QuotaCandidates(nodeMs, q.Window, q.Month))
		}
	}
	return true
}

// counterKeys adds the keys of a Token Budget counter's two candidate
// windows for the Node clock reading nodeMs.
func (tr *trip) counterKeys(c statestore.BudgetCounter, nodeMs int64, digest statestore.Digest) {
	var buf [512]byte
	a, b := statestore.QuotaCandidates(nodeMs, c.Window, c.Month)
	tr.key(string(keys.AppendBudgetCounter(buf[:0], c, time.UnixMilli(a.Start), digest)))
	tr.key(string(keys.AppendBudgetCounter(buf[:0], c, time.UnixMilli(b.Start), digest)))
}

// candidateArgs adds the starts and ends of two candidate windows.
func (tr *trip) candidateArgs(a, b statestore.QuotaWindow) {
	tr.arg(strconv.FormatInt(a.Start, 10))
	tr.arg(strconv.FormatInt(a.End, 10))
	tr.arg(strconv.FormatInt(b.Start, 10))
	tr.arg(strconv.FormatInt(b.End, 10))
}

// parseConsume reads the library's reply: TIME's seconds and microseconds,
// then one entry per call it ran, the last a deny unless every call ran.
// It fills the calls' outcomes and marks them Done; a reply whose last
// entry is a deny reserved for none of the group's budgets, any other for
// all of them. False is an unparsable reply, which leaves every call to
// the caller to fail.
func (d *Driver) parseConsume(m rueidis.RedisMessage, group []*statestore.Call) bool {
	arr, err := m.ToArray()
	if err != nil || len(arr) < 3 || len(arr)-2 > len(group) {
		return false
	}
	sec, err := arr[0].AsInt64()
	if err != nil {
		return false
	}
	usec, err := arr[1].AsInt64()
	if err != nil || usec < 0 || usec >= 1_000_000 {
		return false
	}
	now := instantOf(sec, usec)
	ran := arr[2:]
	reserved := true
	for i := range ran {
		sub, err := ran[i].ToArray()
		if err != nil || len(sub) == 0 {
			return false
		}
		flag, err := sub[0].AsInt64()
		if err != nil || (flag != 0 && flag != 1) {
			return false
		}
		allowed, last := flag == 1, i == len(ran)-1
		if (!allowed && !last) || (allowed && last && len(ran) < len(group)) {
			// A deny ends the script; only a deny ends it early.
			return false
		}
		reserved = allowed
		c := group[i]
		ok := false
		switch c.Kind {
		case statestore.OpGCRA:
			ok = gcraOutcome(&c.GCRA, sub[1:], now, allowed)
		case statestore.OpPluginIncr:
			ok = pluginOutcome(&c.Plugin, sub[1:], allowed)
		case statestore.OpBudget:
			ok = budgetOutcome(&c.Budget, sub[1:], now, allowed)
		default:
			ok = quotaOutcome(&c.Quota, sub[1:], now, allowed)
		}
		if !ok {
			return false
		}
	}
	for i := range ran {
		c := group[i]
		c.Done = true
		if c.Kind == statestore.OpBudget && reserved {
			c.Budget.Confirm()
		}
	}
	if !reserved {
		offer(group, time.Time{})
	}
	return true
}

// gcraOutcome fills g from the TATs the library read (each max(stored
// TAT, now)) with the memory driver's arithmetic and g.Cost: the denying
// limit has the largest raw retry-after, the lowest index on ties;
// remaining and reset follow each limit's TAT after the decision.
func gcraOutcome(g *statestore.GCRA, tatMsgs []rueidis.RedisMessage, now instant, allowed bool) bool {
	if len(tatMsgs) != len(g.Limits) {
		return false
	}
	var buf [stackLimits]float64
	tats := buf[:0]
	for i := range tatMsgs {
		s, err := tatMsgs[i].ToString()
		if err != nil {
			return false
		}
		tat, err := strconv.ParseFloat(s, 64)
		if err != nil || math.IsNaN(tat) || math.IsInf(tat, 0) || tat < now.us {
			return false
		}
		tats = append(tats, tat)
	}
	cost, _ := statestore.Cost(g.Cost)
	denied, retry := -1, 0.0
	for i, l := range g.Limits {
		t, tau, _ := gcraParams(l)
		if slack := gcraSlack(t, tau, cost); tats[i]-now.us > slack {
			if r := tats[i] - slack - now.us; denied < 0 || r > retry {
				denied, retry = i, r
			}
		}
	}
	if allowed != (denied < 0) {
		return false
	}
	for i, l := range g.Limits {
		t, tau, _ := gcraParams(l)
		tat := tats[i]
		x, conforms := tat, tat-now.us <= tau
		if allowed {
			x = gcraAdvance(tat, t, cost)
		}
		var remaining int64
		if conforms {
			remaining = toInt64(max(0, math.Floor((tau-(x-now.us))/t)+1))
		}
		g.Out[i] = statestore.GCRAOutcome{Remaining: remaining, ResetAfter: micros(math.Ceil(x - now.us))}
	}
	g.Allowed = allowed
	g.Denied, g.RetryAfter = -1, 0
	if !allowed {
		g.Denied, g.RetryAfter = denied, micros(math.Ceil(retry))
	}
	g.ServerNow = time.UnixMicro(epoch2026*1_000_000 + int64(now.us)).UTC()
	return true
}

// quotaOutcome fills q from the count and window start the library
// returned: the window must be the one the server's clock holds.
func quotaOutcome(q *statestore.Quota, msgs []rueidis.RedisMessage, now instant, allowed bool) bool {
	if len(msgs) != 2 || !validQuota(q) {
		return false
	}
	used, err := msgs[0].AsInt64()
	if err != nil {
		return false
	}
	ws, err := msgs[1].AsInt64()
	win := statestore.QuotaWindowOf(now.ms, q.Window, q.Month)
	if err != nil || ws != win.Start {
		return false
	}
	// An admission counts cost to limit units; a denial found a count to
	// which the cost would not fit.
	cost, _ := statestore.Cost(q.Cost)
	if (allowed && (used < cost || used > q.Limit)) || (!allowed && (used < 0 || used <= q.Limit-cost)) {
		return false
	}
	q.WindowStart, q.WindowEnd = time.UnixMilli(win.Start).UTC(), time.UnixMilli(win.End).UTC()
	q.ServerNow = time.UnixMilli(now.ms).UTC()
	q.Allowed, q.Used, q.RetryAfter = allowed, used, 0
	if !allowed {
		q.RetryAfter = time.Duration(win.End-now.ms) * time.Millisecond
	}
	return true
}

// budgetOutcome fills b from the count and window start the library
// returned for each counter: the windows must be the ones the server's
// clock holds, and the counts must give the library's decision.
func budgetOutcome(b *statestore.Budget, msgs []rueidis.RedisMessage, now instant, allowed bool) bool {
	if len(msgs) != 2*len(b.Limits) {
		return false
	}
	for i := range b.Limits {
		l := &b.Limits[i]
		used, err := msgs[2*i].AsInt64()
		if err != nil || used < 0 {
			return false
		}
		ws, err := msgs[2*i+1].AsInt64()
		win := statestore.QuotaWindowOf(now.ms, l.Window, l.Month)
		if err != nil || ws != win.Start {
			return false
		}
		l.Used = used
		l.WindowStart, l.WindowEnd = time.UnixMilli(win.Start).UTC(), time.UnixMilli(win.End).UTC()
	}
	return b.Decide(time.UnixMilli(now.ms).UTC()) == allowed
}

// logSkew logs, at most once per interval, a Quota or Token Budget call
// the library refused because the Node clock is more than half a window
// off.
func (d *Driver) logSkew(ctx context.Context, group []*statestore.Call, err error) {
	re, ok := rueidis.IsRedisErr(err)
	if !ok {
		return
	}
	at, found := strings.CutPrefix(re.Error(), skewPrefix)
	if !found {
		return
	}
	c, ok := skewed(group, at)
	if !ok || !d.skewLog.allow(d.clk.Now()) {
		return
	}
	d.log.WarnContext(ctx, "state store clock skew beyond half a quota window; call failed",
		append([]any{catalog.KeyCode, statestore.ErrFailed.Code()}, c.LogAttrs()...)...)
}

// skewed returns the counter a skew error reply names: at is a call's
// 1-based index and, for a budget, a space and its limit's.
func skewed(group []*statestore.Call, at string) (statestore.BudgetCounter, bool) {
	call, limit, _ := strings.Cut(strings.TrimSpace(at), " ")
	i, err := strconv.Atoi(call)
	if err != nil || i < 1 || i > len(group) {
		return statestore.BudgetCounter{}, false
	}
	switch c := group[i-1]; c.Kind {
	case statestore.OpQuota:
		return statestore.BudgetCounter{Quota: c.Quota.Name, Window: c.Quota.Window, Month: c.Quota.Month}, true
	case statestore.OpBudget:
		j, err := strconv.Atoi(limit)
		if err != nil || j < 1 || j > len(c.Budget.Limits) {
			return statestore.BudgetCounter{}, false
		}
		return c.Budget.Limits[j-1].BudgetCounter, true
	default:
		return statestore.BudgetCounter{}, false
	}
}

// pluginOutcome reads a Plugin increment's new value: the key's exact
// decimal text after INCRBY. An increment always applies.
func pluginOutcome(ps *statestore.PluginState, msgs []rueidis.RedisMessage, allowed bool) bool {
	if !allowed || len(msgs) != 1 {
		return false
	}
	s, err := msgs[0].ToString()
	if err != nil {
		return false
	}
	n, err := strconv.ParseInt(s, 10, 64)
	if err != nil {
		return false
	}
	ps.N = n
	return true
}
