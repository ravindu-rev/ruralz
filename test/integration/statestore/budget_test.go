// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

//go:build integration

package statestore

import (
	"context"
	"encoding/binary"
	"fmt"
	"math/rand/v2"
	"net/url"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/ravindu-rev/ruralz/internal/ai"
	"github.com/ravindu-rev/ruralz/internal/clock"
	"github.com/ravindu-rev/ruralz/internal/clock/clocktest"
	"github.com/ravindu-rev/ruralz/internal/statestore"
	"github.com/ravindu-rev/ruralz/internal/statestore/keys"
	"github.com/ravindu-rev/ruralz/internal/statestore/memory"
	"github.com/ravindu-rev/ruralz/internal/statestore/postcommit"
	"github.com/ravindu-rev/ruralz/internal/statestore/redis"
	"github.com/ravindu-rev/ruralz/internal/statestore/statestoretest/redisserver"
	"github.com/ravindu-rev/ruralz/internal/statestore/statestoretest/respproxy"
	"github.com/ravindu-rev/ruralz/internal/testkit/faultproxy"
)

// The Token Budget operations (docs/architecture/06-ai-llm-gateway.md
// "Token Budget") on the memory driver and on the redis driver against
// every kind, called in process as the Filters of a Node call them: the two
// drivers answer alike, the overshoot bound holds for streams that run side
// by side and settle through the post-commit queue, and a reservation whose
// reply was lost goes back whole.

// callTimeout is the stateStoreTimeout of a direct call.
const callTimeout = 50 * time.Millisecond

// direct is a State Store whose driver a test calls itself. Its Node clock
// moves only when the test moves it, so a call ends with its reply, however
// long a loaded machine takes for it.
type direct struct {
	statestore.Driver
	t    *testing.T
	node *clocktest.Fake
	// dep is the deployment, nil for the memory driver, and proxy the
	// counting proxy in front of a standalone one.
	dep   *redisserver.Deployment
	proxy *respproxy.Proxy
}

// openRedis opens the redis driver on a new deployment of kind k, its Node
// clock at the server's TIME.
func openRedis(t *testing.T, k redisserver.Kind) *direct {
	t.Helper()
	dep := redisserver.Start(t, k, redisserver.Options{})
	return openNode(t, dep, clocktest.New(serverTime(t, dep.Nodes()[0]).Truncate(time.Second)))
}

// openNode opens the redis driver of one Node, whose clock is node, on dep.
func openNode(t *testing.T, dep *redisserver.Deployment, node *clocktest.Fake) *direct {
	t.Helper()
	d := &direct{t: t, dep: dep, node: node}
	storeURL := dep.URL()
	if dep.Topology() == statestore.TopologyStandalone {
		d.proxy, storeURL = proxied(t, dep)
	}
	d.use(redis.Open(context.Background(), statestore.Config{Driver: statestore.DriverRedis, Topology: dep.Topology(), URL: storeURL}, statestore.Deps{Clock: d.node}))
	return d
}

// serverTime returns the TIME of the deployment's servers.
func (d *direct) serverTime() time.Time {
	d.t.Helper()
	return serverTime(d.t, d.dep.Nodes()[0])
}

// serverTime returns the TIME of srv.
func serverTime(t *testing.T, srv *redisserver.Server) time.Time {
	t.Helper()
	now, err := srv.Do(t.Context(), "TIME")
	if err != nil || len(now.Elems) != 2 {
		t.Fatalf("TIME = %v, %v", now, err)
	}
	// Redis and Valkey answer strings, Dragonfly integers.
	var parts [2]int64
	for i, e := range now.Elems {
		if parts[i], err = strconv.ParseInt(strings.Trim(e.String(), `"`), 10, 64); err != nil {
			t.Fatalf("TIME = %v: %v", now, err)
		}
	}
	return time.Unix(parts[0], parts[1]*int64(time.Microsecond)).UTC()
}

// proxied puts a counting proxy in front of a standalone deployment and
// returns it with the State Store URL through it.
func proxied(t *testing.T, dep *redisserver.Deployment) (*respproxy.Proxy, string) {
	t.Helper()
	p, err := respproxy.Start(t.Context(), respproxy.Config{Fault: faultproxy.Config{Upstream: dep.Primary().Addr()}})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = p.Close() })
	u, err := url.Parse(dep.URL())
	if err != nil {
		t.Fatal(err)
	}
	u.Host = p.Addr()
	return p, u.String()
}

// openMemory opens the memory driver on the Node clock node. A nil server
// is the Node clock too.
func openMemory(t *testing.T, node *clocktest.Fake, server clock.Clock) *direct {
	t.Helper()
	d := &direct{t: t, node: node}
	opts := memory.DefaultOptions()
	opts.ServerClock = server
	d.use(memory.New(context.Background(), statestore.Config{Driver: statestore.DriverMemory}, statestore.Deps{Clock: node}, opts))
	return d
}

// use takes the opened driver, which closes with the test.
func (d *direct) use(drv statestore.Driver, err error) {
	d.t.Helper()
	if err != nil {
		d.t.Fatal(err)
	}
	d.Driver = drv
	d.t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), waitTimeout)
		defer cancel()
		if err := drv.Close(ctx); err != nil {
			d.t.Errorf("close the driver: %v", err)
		}
	})
}

// consume runs the calls of one request, whose keys share a hash tag. It is
// safe on any goroutine.
func (d *direct) consume(calls ...*statestore.Call) {
	d.t.Helper()
	ctx, cancel := context.WithTimeout(d.t.Context(), requestTimeout)
	defer cancel()
	rb := statestore.NewRequestBudget(callTimeout, 0)
	if n := d.Consume(ctx, &rb, calls); n != len(calls) {
		d.t.Errorf("one script took %d of %d calls", n, len(calls))
	}
}

// settle writes settlements as the post-commit queue of a Node does and
// returns the writes once all of them ended.
func (d *direct) settle(settlements ...*statestore.Settlement) []*statestore.Write {
	d.t.Helper()
	q := postcommit.New(context.Background(), statestore.Deps{Clock: d.node}, postcommit.Limits{})
	b := q.Bind(target{d})
	writes := make([]*statestore.Write, len(settlements))
	for i, st := range settlements {
		writes[i] = &statestore.Write{Kind: statestore.OpSettle, Timeout: callTimeout, Settle: st}
		if !b.Enqueue(statestore.ClassSettle, writes[i]) {
			d.t.Errorf("the queue dropped settlement %d", i)
		}
	}
	ctx, cancel := context.WithTimeout(context.Background(), waitTimeout)
	defer cancel()
	if err := q.Close(ctx); err != nil {
		d.t.Fatalf("the queue did not drain: %v", err)
	}
	return writes
}

// target is a direct State Store as the target of a post-commit queue,
// which the test keeps open while writes are queued.
type target struct{ *direct }

// Hold implements postcommit.Target.
func (target) Hold() bool { return true }

// Release implements postcommit.Target.
func (target) Release() {}

// stored returns the keys the deployment holds under prefix, with their
// values.
func (d *direct) stored(prefix string) map[string]string {
	d.t.Helper()
	return stored(d.t, d.dep, prefix)
}

// stored returns the keys that the servers of dep hold under prefix, with their
// values.
func stored(t *testing.T, dep *redisserver.Deployment, prefix string) map[string]string {
	t.Helper()
	out := map[string]string{}
	for _, srv := range dep.Nodes() {
		// One connection for all of them, since each takes a port for a minute.
		c, err := srv.Dial(t.Context())
		if err != nil {
			t.Fatal(err)
		}
		found, err := c.Do(t.Context(), "KEYS", prefix+"*")
		if err != nil {
			t.Fatalf("KEYS on %s: %v", srv.Name(), err)
		}
		for _, k := range found.Elems {
			v, err := c.Do(t.Context(), "GET", k.Str)
			if err != nil {
				t.Fatalf("GET %s on %s: %v", k.Str, srv.Name(), err)
			}
			out[k.Str] = v.Str
		}
		_ = c.Close()
	}
	return out
}

// scripts returns how many EVALSHA the deployment has run: the counting
// proxy's count, or the servers' own where no proxy fronts them.
func (d *direct) scripts() int64 {
	d.t.Helper()
	if d.proxy != nil {
		return d.proxy.Snapshot().Count("EVALSHA")
	}
	var n int64
	for _, srv := range d.dep.Nodes() {
		info, err := srv.Info(d.t.Context(), "commandstats")
		if err != nil {
			d.t.Fatalf("INFO commandstats on %s: %v", srv.Name(), err)
		}
		n += statField(info["cmdstat_evalsha"], "calls")
	}
	return n
}

// reservation returns the ID of reservation n of a test.
func reservation(n uint64) (id statestore.ReservationID) {
	binary.BigEndian.PutUint64(id[8:], n)
	return id
}

// budgetCall returns a call that reserves limits for reservation n on d.
func budgetCall(n uint64, d statestore.Digest, limits ...statestore.BudgetLimit) *statestore.Call {
	return &statestore.Call{Kind: statestore.OpBudget, Timeout: callTimeout, Budget: statestore.Budget{ID: reservation(n), Digest: d, Limits: limits}}
}

// TestBudgetDriversAgree runs one random history of scripts and settlements
// on the redis driver against every kind and on the memory driver, whose
// servers' clock follows the time of each reply. The two give the same
// answer to every operation: Rate Limits, Quotas and Token Budgets of one
// script, reservations taken twice, settlements of nothing, of more than
// was reserved, repeated ones and one no reservation waits for. In the end
// every counter holds the same number, none of them negative, and no
// reservation is left.
func TestBudgetDriversAgree(t *testing.T) {
	for _, k := range allKinds() {
		t.Run(string(k), func(t *testing.T) {
			h := newTwins(t, k)
			for range 400 {
				h.step()
			}
			h.end()
		})
	}
}

// twins is a history on two drivers.
type twins struct {
	t *testing.T
	r *rand.Rand
	// real is the redis driver and twin the memory one, on one Node clock;
	// now is the TIME of the twin's servers.
	real, twin *direct
	now        *replyClock
	n          uint64
	// made are the budgets that reserved and open those not settled yet.
	made, open []*statestore.Budget
	// charged are the counters the history charged, by their key.
	charged map[string]chargedCounter
	saw     map[string]bool
}

// chargedCounter is one window of a counter and whose it is.
type chargedCounter struct {
	counter statestore.BudgetCounter
	start   time.Time
	digest  statestore.Digest
}

// replyClock is the clock of the twin's servers: the time of the last
// reply. Its timers are the Node clock's.
type replyClock struct {
	clock.Clock
	micros atomic.Int64
}

// Now implements clock.Clock.
func (c *replyClock) Now() time.Time { return time.UnixMicro(c.micros.Load()).UTC() }

// set moves the clock to t.
func (c *replyClock) set(t time.Time) { c.micros.Store(t.UnixMicro()) }

func newTwins(t *testing.T, k redisserver.Kind) *twins {
	t.Helper()
	h := &twins{
		t: t, r: rand.New(rand.NewPCG(3, 9)), //nolint:gosec // G404: reproducible test inputs, not secrets
		real: openRedis(t, k), charged: map[string]chargedCounter{}, saw: map[string]bool{},
	}
	h.now = &replyClock{Clock: h.real.node}
	h.now.set(h.real.node.Now())
	h.twin = openMemory(t, h.real.node, h.now)
	return h
}

// step runs one script or one settlement on both drivers.
func (h *twins) step() {
	h.t.Helper()
	switch n := h.r.IntN(12); {
	case n < 5 && len(h.made) > 0:
		h.settle(h.made[h.r.IntN(len(h.made))])
	case n == 5 && len(h.open) > 0:
		// An ID that a reservation holds is an error, before the script
		// writes anything.
		b := h.open[h.r.IntN(len(h.open))]
		again := h.budget(b.Digest)
		again.Budget.ID = b.ID
		h.script(again)
		if again.Err != statestore.ErrFailed {
			h.t.Fatalf("a second reservation under one ID: Err %v, want RZ-STS-002", again.Err)
		}
	default:
		d := statestore.DigestOf("consumer-" + strconv.Itoa(h.r.IntN(3)))
		var calls []*statestore.Call
		for range 1 + h.r.IntN(3) {
			switch h.r.IntN(6) {
			case 0:
				calls = append(calls, &statestore.Call{Kind: statestore.OpGCRA, Timeout: callTimeout, GCRA: statestore.GCRA{
					Policy: "rl", Digest: d, Limits: []statestore.GCRALimit{{Requests: 40, Window: time.Second, Burst: 20}}, Out: make([]statestore.GCRAOutcome, 1),
				}})
			case 1:
				calls = append(calls, &statestore.Call{Kind: statestore.OpQuota, Timeout: callTimeout, Quota: statestore.Quota{
					Name: "plan", Window: time.Hour, Limit: 900, Cost: 1 + h.r.Int64N(9), Digest: d,
				}})
			default:
				calls = append(calls, h.budget(d))
			}
		}
		h.script(calls...)
	}
}

// budget returns a call on one to three counters of d: a Consumer quota,
// which Quota calls charge too, and entries of config.limits.
func (h *twins) budget(d statestore.Digest) *statestore.Call {
	counters := []statestore.BudgetCounter{
		{Quota: "plan", Window: time.Hour},
		{Policy: "tb", Unit: "tokens", Window: 24 * time.Hour},
		{Policy: "tb", Unit: "tokens", Month: true},
		{Policy: "tb", Unit: "USD", Month: true},
	}
	var limits []statestore.BudgetLimit
	for _, i := range h.r.Perm(len(counters))[:1+h.r.IntN(3)] {
		limits = append(limits, statestore.BudgetLimit{BudgetCounter: counters[i], Limit: 1000 - h.r.Int64N(200), Amount: h.r.Int64N(250)})
	}
	h.n++
	return budgetCall(h.n, d, limits...)
}

// script runs calls as one script on both drivers and compares the answers.
func (h *twins) script(calls ...*statestore.Call) {
	h.t.Helper()
	copies := make([]*statestore.Call, len(calls))
	for i, c := range calls {
		cp := *c
		cp.GCRA.Out = slices.Clone(c.GCRA.Out)
		cp.Budget.Limits = slices.Clone(c.Budget.Limits)
		copies[i] = &cp
	}
	h.real.consume(calls...)
	for _, c := range calls {
		switch {
		case !c.Done || c.Err != nil:
		case c.Kind == statestore.OpGCRA:
			h.now.set(c.GCRA.ServerNow)
		case c.Kind == statestore.OpQuota && h.now.Now().Before(c.Quota.ServerNow):
			h.now.set(c.Quota.ServerNow)
		case c.Kind == statestore.OpBudget && h.now.Now().Before(c.Budget.ServerNow):
			h.now.set(c.Budget.ServerNow)
		}
	}
	h.twin.consume(copies...)
	for i, c := range calls {
		if got, want := answer(c), answer(copies[i]); got != want {
			h.t.Fatalf("call %d of a script of %d:\nredis  %s\nmemory %s", i, len(calls), got, want)
		}
		h.note(c)
	}
}

// answer renders what a driver answered a call.
func answer(c *statestore.Call) string {
	return fmt.Sprintf("done %v, err %v, gcra %+v, quota %+v, budget %+v", c.Done, c.Err, c.GCRA, c.Quota, c.Budget)
}

// note records what c charged and which cases the history came across.
func (h *twins) note(c *statestore.Call) {
	switch {
	case c.Err != nil || !c.Done:
	case c.Kind == statestore.OpQuota:
		q := &c.Quota
		h.charge(statestore.BudgetCounter{Quota: q.Name, Window: q.Window}, q.WindowStart, q.Digest)
	case c.Kind == statestore.OpBudget:
		b := &c.Budget
		if !b.Allowed {
			h.saw["a denial"] = true
			return
		}
		if !b.Reserved {
			h.saw["a budget that a later denial left out"] = true
			return
		}
		h.made, h.open = append(h.made, b), append(h.open, b)
		for i := range b.Limits {
			h.charge(b.Limits[i].BudgetCounter, b.Limits[i].WindowStart, b.Digest)
		}
	}
}

// charge records one charged window.
func (h *twins) charge(c statestore.BudgetCounter, start time.Time, d statestore.Digest) {
	h.charged[string(keys.AppendBudgetCounter(nil, c, start, d))] = chargedCounter{c, start, d}
}

// settle settles b at random charges on both drivers, for the first time or
// again.
func (h *twins) settle(b *statestore.Budget) {
	h.t.Helper()
	st := b.Settle(func(int) int64 { return h.r.Int64N(400) })
	waits := slices.Contains(h.open, b)
	if !waits {
		h.saw["a second settlement"] = true
	}
	h.settled(st, waits)
	h.open = slices.DeleteFunc(h.open, func(o *statestore.Budget) bool { return o == b })
}

// settled runs st on both drivers, which both apply it or both do not.
func (h *twins) settled(st *statestore.Settlement, applies bool) {
	h.t.Helper()
	for what, d := range map[string]*direct{"redis": h.real, "memory": h.twin} {
		w := &statestore.Write{Kind: statestore.OpSettle, Timeout: callTimeout, Settle: st}
		ctx, cancel := context.WithTimeout(h.t.Context(), requestTimeout)
		d.Write(ctx, []*statestore.Write{w})
		cancel()
		if w.Err != nil || w.Applied != applies {
			h.t.Fatalf("%s: settlement of %x: Applied %v, Err %v, want %v", what, st.ID, w.Applied, w.Err, applies)
		}
	}
}

// end settles what is open and compares what the two drivers hold.
func (h *twins) end() {
	h.t.Helper()
	unknown := h.made[0].Release()
	unknown.ID = reservation(1 << 40)
	h.settled(unknown, false)
	for len(h.open) > 0 {
		h.settle(h.open[0])
	}
	if left := h.real.stored(keys.PrefixReservation); len(left) != 0 {
		h.t.Errorf("reservations left once all were settled: %v", left)
	}
	held := h.real.stored(keys.PrefixBudget)
	for k, v := range h.real.stored(keys.PrefixQuota) {
		held[k] = v
	}
	for k, c := range h.charged {
		got, err := strconv.ParseInt(held[k], 10, 64)
		if want := h.used(c); err != nil || got < 0 || got != want {
			h.t.Errorf("the server holds %q under %s, want the memory driver's %d", held[k], k, want)
		}
		delete(held, k)
	}
	if len(held) != 0 {
		h.t.Errorf("counters no call charged: %v", held)
	}
	for _, what := range []string{"a denial", "a budget that a later denial left out", "a second settlement"} {
		if !h.saw[what] {
			h.t.Errorf("the history came across no case of %s", what)
		}
	}
}

// used returns the twin's count of c, read in c's own window.
func (h *twins) used(c chargedCounter) int64 {
	h.t.Helper()
	h.now.set(c.start)
	h.n++
	probe := budgetCall(h.n, c.digest, statestore.BudgetLimit{BudgetCounter: c.counter})
	if h.twin.consume(probe); !probe.Budget.Reserved || !probe.Budget.Limits[0].WindowStart.Equal(c.start) {
		h.t.Fatalf("a reservation of nothing: Err %v %+v, want the window of %v", probe.Err, probe.Budget, c.start)
	}
	return probe.Budget.Limits[0].Used
}

// The scenario of SM-10 (docs/vision/01-vision-and-positioning.md "Success
// metrics"), with a second budget in currency beside the one in tokens.
const (
	streamBudget = 1_000_000 // B, in tokens
	streamCount  = 200
	streamInput  = 2_000 // E, the estimate of a prompt
	streamOutput = 4_096 // C
	// streamCounted is what the provider counts for a prompt, 2% more than
	// the estimate.
	streamCounted = 2_040
	// Millionths of a USD per token.
	streamInputPrice, streamOutputPrice = 3, 15
	// streamSpend is the budget in currency, 20 USD, which never binds.
	streamSpend = 20_000_000
)

// TestBudgetStreams runs the scenario of SM-10 on the memory driver and
// against every kind with streams that run side by side: 200 ask at once,
// each for a Consumer quota in tokens and an entry of config.limits in USD,
// which share a hash tag, and end only after all of them asked; every 20th
// reports no usage and every 50th loses its settlement. Waves of them follow
// until the budget admits none.
//
// A budget admits exactly the streams it covers, however they race; each
// request is one script and so is each settlement; the counters hold what the
// streams were charged, and pass the budget by at most the estimate errors of
// the last wave and 1% of it (hypothesis).
func TestBudgetStreams(t *testing.T) {
	t.Run("memory", func(t *testing.T) { runStreams(t, openMemory(t, clocktest.New(epoch()), nil)) })
	for _, k := range allKinds() {
		t.Run(string(k), func(t *testing.T) { runStreams(t, openRedis(t, k)) })
	}
}

// stream is one admitted stream: its two budgets and what it is charged.
type stream struct {
	calls   [2]*statestore.Call
	charges [2]int64
	// lost reports a settlement that never arrives.
	lost bool
}

// runStreams runs the waves of TestBudgetStreams on d.
func runStreams(t *testing.T, d *direct) {
	// A window that stays open for the whole run.
	window, err := time.ParseDuration(quotaWindow(d.node.Now()))
	if err != nil {
		t.Fatal(err)
	}
	limits := func(tokens, spend int64) [2]statestore.BudgetLimit {
		return [2]statestore.BudgetLimit{
			{BudgetCounter: statestore.BudgetCounter{Quota: "tokens", Window: window}, Limit: streamBudget, Amount: tokens},
			{BudgetCounter: statestore.BudgetCounter{Policy: "spend", Unit: "USD", Window: window}, Limit: streamSpend, Amount: spend},
		}
	}
	digest := statestore.DigestOf("acme")
	reserve := [2]int64{streamInput + streamOutput, streamInput*streamInputPrice + streamOutput*streamOutputPrice}
	var ids, ended atomic.Uint64
	ask := func(amounts [2]int64) (calls [2]*statestore.Call) {
		for i, l := range limits(amounts[0], amounts[1]) {
			calls[i] = budgetCall(ids.Add(1), digest, l)
		}
		d.consume(calls[0], calls[1])
		return calls
	}

	var used [2]int64
	lost, last := 0, 0
	for wave := 0; ; wave++ {
		// Short streams first, so that several waves fit.
		output := int64(streamOutput)
		if wave < 2 {
			output = 512 << (2 * wave)
		}
		before := int64(0)
		if d.dep != nil {
			before = d.scripts()
		}
		var mu sync.Mutex
		var admitted []*stream
		var asked, done sync.WaitGroup
		asked.Add(streamCount)
		for range streamCount {
			done.Go(func() {
				s := &stream{calls: ask(reserve)}
				asked.Done()
				asked.Wait()
				if !s.calls[0].Budget.Reserved || !s.calls[1].Budget.Reserved {
					return
				}
				n := ended.Add(1)
				s.lost = n%50 == 0
				outcome, counted := ai.OutcomeReported, [2]int64{streamCounted + output, streamCounted*streamInputPrice + output*streamOutputPrice}
				if n%20 == 0 {
					outcome, counted = ai.OutcomeUsageLost, [2]int64{}
				}
				for i := range s.charges {
					if s.charges[i] = outcome.Charge(reserve[i], counted[i]); s.lost {
						s.charges[i] = reserve[i]
					}
				}
				mu.Lock()
				defer mu.Unlock()
				admitted = append(admitted, s)
			})
		}
		done.Wait()

		if want := int((streamBudget - used[0]) / reserve[0]); len(admitted) != min(want, streamCount) {
			t.Fatalf("wave %d: %d streams admitted with %d tokens used, want %d", wave, len(admitted), used[0], want)
		}
		if wave == 0 && len(admitted) != 164 {
			t.Fatalf("%d of %d streams admitted at once, want 164", len(admitted), streamCount)
		}
		var settlements []*statestore.Settlement
		for _, s := range admitted {
			for i, c := range s.calls {
				used[i] += s.charges[i]
				if s.lost {
					lost++
					continue
				}
				settlements = append(settlements, c.Budget.Settle(func(int) int64 { return s.charges[i] }))
			}
		}
		for _, w := range d.settle(settlements...) {
			if w.Err != nil || !w.Applied {
				t.Fatalf("wave %d: a settlement failed: Applied %v, Err %v", wave, w.Applied, w.Err)
			}
		}
		if d.dep != nil {
			if got, want := d.scripts()-before, int64(streamCount+len(settlements)); got != want {
				t.Errorf("wave %d: %d scripts for %d requests of two budgets and %d settlements, want %d", wave, got, streamCount, len(settlements), want)
			}
		}
		if len(admitted) == 0 {
			break
		}
		last = len(admitted)
	}

	// A reservation of nothing reads the counters.
	probe := ask([2]int64{})
	for i, c := range probe {
		if got := c.Budget.Limits[0].Used; !c.Budget.Reserved || got != used[i] {
			t.Errorf("counter %d holds %d, want what the streams were charged, %d", i, got, used[i])
		}
	}
	over := used[0] - streamBudget
	if most := int64(last * (streamCounted - streamInput)); over > most || over > streamBudget/100 {
		t.Errorf("the budget was passed by %d tokens, want at most the %d that the estimates of the last %d streams missed, and 1%% of it", over, most, last)
	}
	if d.dep == nil {
		return
	}
	// What is left are the reservations whose settlement was lost, and the
	// two of the probe.
	if got := len(d.stored(keys.PrefixReservation)); got != lost+2 {
		t.Errorf("%d reservations left, want the %d whose settlement was lost and 2", got, lost)
	}
}

// TestBudgetLostReply checks, on the standalone kinds, a reservation whose
// reply the counting proxy holds past stateStoreTimeout: the request gets
// RZ-STS-001 while the server holds R, the settlement that gives it back,
// queued while the reply still waits, takes it off the counter, and a second
// one changes nothing.
func TestBudgetLostReply(t *testing.T) {
	for _, k := range allKinds() {
		if topologyName(k) != "standalone" {
			continue
		}
		t.Run(string(k), func(t *testing.T) {
			d := openRedis(t, k)
			window, err := time.ParseDuration(quotaWindow(d.node.Now()))
			if err != nil {
				t.Fatal(err)
			}
			digest := statestore.DigestOf("acme")
			limit := statestore.BudgetLimit{BudgetCounter: statestore.BudgetCounter{Policy: "tb", Unit: "tokens", Window: window}, Limit: 1000, Amount: 100}
			kept := budgetCall(1, digest, limit)
			if d.consume(kept); !kept.Budget.Reserved {
				t.Fatalf("the first reservation: Err %v %+v", kept.Err, kept.Budget)
			}
			counter := string(keys.AppendBudgetCounter(nil, limit.BudgetCounter, kept.Budget.Limits[0].WindowStart, digest))
			holds := func(what, used string, reservations int) {
				t.Helper()
				if got, left := d.stored(keys.PrefixBudget)[counter], len(d.stored(keys.PrefixReservation)); got != used || left != reservations {
					t.Fatalf("%s: the server counts %q and holds %d reservations, want %q and %d", what, got, left, used, reservations)
				}
			}
			holds("the first reservation", "100", 1)

			if err := d.proxy.SetReplyDelays(respproxy.ReplyDelay{Command: "EVALSHA", Delay: slowReply}); err != nil {
				t.Fatal(err)
			}
			limit.Amount = 300
			late := budgetCall(2, digest, limit)
			deadline := d.node.Now().Add(callTimeout)
			answered := make(chan struct{})
			go func() {
				defer close(answered)
				d.consume(late)
			}()
			waitFor(t, "the script to run", func() bool { return len(d.stored(keys.PrefixReservation)) == 2 })
			ctx, cancel := context.WithTimeout(t.Context(), waitTimeout)
			defer cancel()
			if err := d.node.BlockUntilDue(ctx, deadline); err != nil {
				t.Fatal(err)
			}
			d.node.Advance(callTimeout)
			<-answered
			if late.Err != statestore.ErrTimeout || late.Done || late.Budget.Reserved {
				t.Fatalf("the late reply: Done %v, Err %v, %+v, want RZ-STS-001", late.Done, late.Err, late.Budget)
			}
			holds("after the timeout", "400", 2)

			lift := time.AfterFunc(replyHold/10, func() { _ = d.proxy.SetReplyDelays() })
			defer lift.Stop()
			for i, w := range d.settle(late.Budget.Release()) {
				if w.Err != nil || !w.Applied {
					t.Fatalf("release %d: Applied %v, Err %v", i, w.Applied, w.Err)
				}
			}
			holds("after the release", "100", 1)
			if w := d.settle(late.Budget.Release())[0]; w.Err != nil || w.Applied {
				t.Errorf("the second release: Applied %v, Err %v, want one that changes nothing", w.Applied, w.Err)
			}
			holds("after the second release", "100", 1)
		})
	}
}
