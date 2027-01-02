// Copyright 2027 Revington
// SPDX-License-Identifier: Apache-2.0

package quota

import (
	"context"
	"fmt"
	"maps"
	"net/http"
	"slices"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/ravindu-rev/ruralz/internal/cel/celtest"
	"github.com/ravindu-rev/ruralz/internal/clock/clocktest"
	"github.com/ravindu-rev/ruralz/internal/expr"
	"github.com/ravindu-rev/ruralz/internal/filter"
	"github.com/ravindu-rev/ruralz/internal/statestore"
	"github.com/ravindu-rev/ruralz/pkg/config/v1alpha1"
)

// region is one Region with a single Cell: a State Store of its own, whose
// clock decides its windows, and two Nodes, each with a denial cache of its
// own. The tests over several of them hold what
// docs/architecture/11-scalability-and-distributed-state.md "Regional versus
// global quotas" promises of each pattern, in counts that are exact.
type region struct {
	// server is the clock of the State Store, clk that of the Nodes.
	server, clk *clocktest.Fake
	nodes       [2]*fixture
	// filters and counts are the quota Policy of each Node as its Revision
	// has it, and the decisions that it counted.
	filters [2]*Filter
	counts  [2]*metrics
	// turn takes the requests to the Nodes one after the other.
	turn int
}

// newRegion returns a Region at testStart that serves the quota Policy of
// the Consumer quota daily with failureMode open.
func newRegion(tb testing.TB) *region {
	tb.Helper()
	r := &region{server: clocktest.New(testStart()), clk: clocktest.New(testStart())}
	mem := newStore(tb, r.clk, r.server)
	for i := range r.nodes {
		r.nodes[i] = newNode(tb, r.clk, mem)
		r.revision(tb, i, v1alpha1.FailureModeOpen, config("daily"))
	}
	return r
}

// revision has Node i serve a Revision whose quota Policy has mode and cfg.
// The denials that the Node holds outlive its Revisions.
func (r *region) revision(tb testing.TB, i int, mode v1alpha1.FailureMode, cfg *v1alpha1.QuotaConfig) {
	tb.Helper()
	r.filters[i], r.counts[i] = r.nodes[i].buildMode(tb, "quota-daily", mode, cfg)
}

// pass lets d go by on every clock of the Region.
func (r *region) pass(d time.Duration) {
	r.server.Advance(d)
	r.clk.Advance(d)
}

// ask sends Node i one request of Consumer c, which an Upstream serves when
// it is admitted.
func (r *region) ask(tb testing.TB, i int, c *expr.Consumer) outcome {
	tb.Helper()
	return r.nodes[i].request(tb, r.filters[i], vars(c, "GET", ""), served())
}

// admitted reports whether o passed the Quota, and fails unless it did or was
// refused with 429 RZ-RL-003.
func admitted(tb testing.TB, o outcome) bool {
	tb.Helper()
	if o.r.Outcome == filter.Continue {
		return true
	}
	if o.status() != http.StatusTooManyRequests || o.code() != CodeExhausted {
		tb.Fatalf("outcome %+v, want an admission or 429 %s", o.r, CodeExhausted)
	}
	return false
}

// admit sends n requests of Consumer c to the Nodes in turn and returns how
// many of them the Quota admitted.
func (r *region) admit(tb testing.TB, c *expr.Consumer, n int) int {
	tb.Helper()
	passed := 0
	for range n {
		if admitted(tb, r.ask(tb, r.turn%len(r.nodes), c)) {
			passed++
		}
		r.turn++
	}
	return passed
}

// fail has every call of the Region's Nodes fail with err, or none for nil.
func (r *region) fail(err *statestore.Error) {
	for _, n := range r.nodes {
		n.store.failWith(err)
	}
}

// decided returns the decisions that the Nodes of the Region counted under
// the Revision they have.
func (r *region) decided() map[string]uint64 {
	all := map[string]uint64{}
	for _, m := range r.counts {
		for result, n := range m.decided() {
			all[result] += n
		}
	}
	return all
}

// daily returns the Consumer acme with limit requests in each hour.
func daily(limit int64) *expr.Consumer { return consumer("acme", windowQuota("daily", limit, hour)) }

// TestRegionalQuota holds the Regional pattern: each of R Regions counts for
// itself, so each admits exactly its limit and all of them R times that. What
// a lost Region had left goes to nobody: every survivor admits its own limit,
// whoever comes.
func TestRegionalQuota(t *testing.T) {
	const limit, before = 5, 2
	acme := daily(limit)
	for _, count := range []int{2, 3} {
		for _, lost := range []int{0, 1} {
			t.Run(fmt.Sprintf("%d Regions, %d lost", count, lost), func(t *testing.T) {
				regions, got := make([]*region, count), make([]int, count)
				want := slices.Repeat([]int{limit}, count)
				for i := range regions {
					regions[i] = newRegion(t)
					got[i] = regions[i].admit(t, acme, before)
				}
				alive := regions[:count-lost]
				if lost > 0 {
					want[count-1] = before
				}
				for range count * limit {
					for i, r := range alive {
						got[i] += r.admit(t, acme, 1)
					}
				}
				if !slices.Equal(got, want) {
					t.Errorf("admitted %v, want %v", got, want)
				}
			})
		}
	}
}

// TestDividedQuota holds the Divided pattern: each Region has its own share of
// a global allowance, 6 and 4 of 10, and admits exactly that. Shares never
// borrow: what one Region does not use, because its clients go elsewhere or
// because it is lost, stays there, so the sum never passes the allowance.
func TestDividedQuota(t *testing.T) {
	eu, us := daily(6), daily(4)
	// before are the requests that each Region got before the US Region was
	// lost, with lost, and after those that follow.
	for _, tc := range []struct {
		name          string
		before, after [2]int
		want          [2]int
	}{
		{"as the shares are", [2]int{6, 4}, [2]int{}, [2]int{6, 4}},
		{"more than either share", [2]int{20, 20}, [2]int{}, [2]int{6, 4}},
		{"all at the larger share", [2]int{20, 0}, [2]int{}, [2]int{6, 0}},
		{"all at the smaller share", [2]int{0, 20}, [2]int{}, [2]int{0, 4}},
		{"one share used up, the other not", [2]int{2, 20}, [2]int{0, 20}, [2]int{2, 4}},
		{"one Region lost with units left", [2]int{2, 1}, [2]int{20, 0}, [2]int{6, 1}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			regions := [2]*region{newRegion(t), newRegion(t)}
			var got [2]int
			for _, sent := range [][2]int{tc.before, tc.after} {
				for n := range max(sent[0], sent[1]) {
					for i, c := range []*expr.Consumer{eu, us} {
						if n < sent[i] {
							got[i] += regions[i].admit(t, c, 1)
						}
					}
				}
			}
			if got != tc.want {
				t.Errorf("admitted %v, want %v", got, tc.want)
			}
		})
	}

	t.Run("no request takes units of both", func(t *testing.T) {
		// Of requests of 5 units each, one fits the larger share. The unit that
		// is left there and the 4 of the other one never make up a second.
		for share, want := range map[int64]int{6: 1, 4: 0} {
			r := newRegion(t)
			for i := range r.nodes {
				r.revision(t, i, v1alpha1.FailureModeOpen, config("daily", "5"))
			}
			if got := r.admit(t, daily(share), 5); got != want {
				t.Errorf("the share of %d admitted %d requests of 5 units, want %d", share, got, want)
			}
		}
	})

	t.Run("each Region tells its own share", func(t *testing.T) {
		for share, c := range map[int64]*expr.Consumer{6: eu, 4: us} {
			wantField(t, fmt.Sprintf("share of %d", share), newRegion(t).ask(t, 0, c),
				filter.RateLimitField{Name: "quota-daily", Q: share, W: 3600, R: share - 1, T: 3600, Known: true})
		}
	})
}

// TestSharesInParallel holds both bounds for requests that arrive together:
// while every Node of two Regions decides many at once, each Region admits its
// share to the unit.
func TestSharesInParallel(t *testing.T) {
	const clients, each = 4, 10
	shares := []int{13, 7}
	regions := []*region{newRegion(t), newRegion(t)}
	passed := make([]atomic.Int64, len(regions))
	refused := make([]atomic.Int64, len(regions))
	var wg sync.WaitGroup
	for i, r := range regions {
		acme := daily(int64(shares[i]))
		for n := range r.nodes {
			for range clients {
				wg.Go(func() {
					for range each {
						switch o := r.ask(t, n, acme); {
						case o.r.Outcome == filter.Continue:
							passed[i].Add(1)
						case o.status() == http.StatusTooManyRequests && o.code() == CodeExhausted:
							refused[i].Add(1)
						}
					}
				})
			}
		}
	}
	wg.Wait()
	for i, share := range shares {
		sent := len(regions[i].nodes) * clients * each
		if got, no := passed[i].Load(), refused[i].Load(); got != int64(share) || no != int64(sent-share) {
			t.Errorf("Region %d: %d admitted and %d refused, want %d and %d", i, got, no, share, sent-share)
		}
	}
}

// TestRegionWindows holds "One window in two Regions": a window has the same
// start everywhere, and the clock of its State Store alone tells a Region when
// it is in the next one. So while two of those clocks differ, one Region counts
// in the new window and the other still in the old one, each at most its limit
// in either, and a Consumer may spend all of one window and then all of the
// next. A Node whose own clock is off changes none of that.
func TestRegionWindows(t *testing.T) {
	const limit = 5
	november := time.Date(2026, 11, 1, 0, 0, 0, 0, time.UTC)
	for _, tc := range []struct {
		name  string
		quota v1alpha1.Quota
		end   time.Time
		// node is how far the clock of the Nodes of the second Region is off.
		node time.Duration
	}{
		{"window", windowQuota("daily", limit, hour), testStart().Add(hour), 0},
		{"calendar month", monthQuota("daily", limit), november, 0},
		{"window, Nodes behind", windowQuota("daily", limit, hour), testStart().Add(hour), -20 * time.Second},
		{"window, Nodes ahead", windowQuota("daily", limit, hour), testStart().Add(hour), 20 * time.Second},
	} {
		t.Run(tc.name, func(t *testing.T) {
			acme := consumer("acme", tc.quota)
			eu, us := newRegion(t), newRegion(t)
			// Two seconds before the end, where the second State Store is a
			// second ahead of the first one.
			eu.server.Set(tc.end.Add(-2 * time.Second))
			eu.clk.Set(eu.server.Now())
			us.server.Set(tc.end.Add(-time.Second))
			us.clk.Set(us.server.Now().Add(tc.node))
			for _, step := range []struct {
				what   string
				wait   time.Duration
				eu, us int
			}{
				{"both in the old window", 0, limit, limit},
				{"the second Region in the new one", time.Second, 0, limit},
				{"the last instant of the old one in the first", 999 * time.Millisecond, 0, 0},
				{"both in the new one", time.Millisecond, limit, 0},
				{"later in that window", 10 * time.Minute, 0, 0},
			} {
				eu.pass(step.wait)
				us.pass(step.wait)
				if a, b := eu.admit(t, acme, 2*limit), us.admit(t, acme, 2*limit); a != step.eu || b != step.us {
					t.Errorf("%s: admitted %d and %d, want %d and %d", step.what, a, b, step.eu, step.us)
				}
			}
		})
	}
}

// TestDenialsStayOnTheirNode holds that a denial is known to the Node that got
// it and to no other: the second Node of the Cell asks the State Store itself,
// and the Nodes of another Region admit their own share. With the end of the
// window every Node asks again.
func TestDenialsStayOnTheirNode(t *testing.T) {
	eu, us := newRegion(t), newRegion(t)
	acme := daily(1)
	trips := func(r *region) [2]int {
		return [2]int{r.nodes[0].store.roundTrips(), r.nodes[1].store.roundTrips()}
	}
	if !admitted(t, eu.ask(t, 0, acme)) {
		t.Fatal("the first request was refused")
	}
	for range 3 {
		wantDenied(t, "first Node", eu.ask(t, 0, acme), 0, 3600, 36)
	}
	if got := trips(eu); got != [2]int{2, 0} {
		t.Errorf("round trips %v after one admission and three denials of one Node, want [2 0]", got)
	}
	for range 3 {
		wantDenied(t, "second Node", eu.ask(t, 1, acme), 0, 3600, 36)
	}
	if got := trips(eu); got != [2]int{2, 1} {
		t.Errorf("round trips %v after three denials of the other Node, want [2 1]", got)
	}
	if got := us.admit(t, acme, 4); got != 1 {
		t.Errorf("the other Region admitted %d, want its own 1", got)
	}
	eu.pass(hour)
	if got, want := eu.admit(t, acme, 4), 1; got != want {
		t.Errorf("the next window admitted %d, want %d", got, want)
	}
}

// TestLostStateStore holds "A lost State Store": a Region whose State Store is
// away applies failureMode to each request and tells no other Region, which
// goes on with its own share. Once the State Store is back with its data, the
// Region goes on where it stopped, without what it admitted unmetered; one that
// lost its data starts the open window again, one extra share.
func TestLostStateStore(t *testing.T) {
	const before, away = 2, 5
	for mode, result := range map[v1alpha1.FailureMode]string{v1alpha1.FailureModeOpen: "fail_open", v1alpha1.FailureModeClosed: "fail_closed"} {
		for _, tc := range []struct {
			name string
			kept bool
			back int
		}{
			{"back with its data", true, 6 - before},
			{"back without its data", false, 6},
		} {
			t.Run(string(mode)+", "+tc.name, func(t *testing.T) {
				eu, us := newRegion(t), newRegion(t)
				for i := range eu.nodes {
					eu.revision(t, i, mode, config("daily"))
				}
				if got := eu.admit(t, daily(6), before); got != before {
					t.Fatalf("admitted %d of %d within the share", got, before)
				}
				eu.fail(statestore.ErrFailed)
				for i := range away {
					if o := eu.ask(t, i%2, daily(6)); o.r.Outcome != filter.CannotDecide || o.code() != statestore.ErrFailed.Code() {
						t.Errorf("with the State Store away: %+v, want undecided %s", o.r, statestore.ErrFailed.Code())
					}
				}
				if got := us.admit(t, daily(4), 10); got != 4 {
					t.Errorf("the other Region admitted %d, want its own 4", got)
				}
				if !tc.kept {
					mem := newStore(t, eu.clk, eu.server)
					for _, n := range eu.nodes {
						n.store.Store = mem
					}
				}
				eu.fail(nil)
				if got := eu.admit(t, daily(6), 20); got != tc.back {
					t.Errorf("admitted %d once the State Store was back, want %d", got, tc.back)
				}
				back := uint64(tc.back) //nolint:gosec // G115: a handful.
				want := map[string]uint64{"allow": before + back, result: away, "deny": 20 - back}
				if got := eu.decided(); !maps.Equal(got, want) {
					t.Errorf("decisions %v, want %v", got, want)
				}
				eu.pass(hour)
				if got := eu.admit(t, daily(6), 20); got != 6 {
					t.Errorf("the next window admitted %d, want the share of 6", got)
				}
			})
		}
	}
}

// TestChangedShare holds "A share that changes": a Revision that changes the
// limit within a window keeps what was counted, so a raised share admits the
// difference at once, whatever denial a Node holds, and one lowered below the
// count admits nothing until the window ends. The next window has the new share
// in full. A quota with another window or another name is another counter, which
// starts at zero.
func TestChangedShare(t *testing.T) {
	long := windowQuota("daily", 6, 2*hour)
	for _, tc := range []struct {
		name  string
		share int64
		sent  int
		// quota is what the new Revision has, and now and next what it admits
		// in the open window and in the following one.
		quota     v1alpha1.Quota
		now, next int
	}{
		{"raised, used up", 4, 9, windowQuota("daily", 6, hour), 2, 6},
		{"raised, units left", 4, 1, windowQuota("daily", 6, hour), 5, 6},
		{"lowered, above the count", 6, 2, windowQuota("daily", 4, hour), 2, 4},
		{"lowered to the count", 6, 4, windowQuota("daily", 4, hour), 0, 4},
		{"lowered below the count", 6, 5, windowQuota("daily", 4, hour), 0, 4},
		{"lowered to zero", 6, 1, windowQuota("daily", 0, hour), 0, 0},
		{"raised from zero", 0, 3, windowQuota("daily", 4, hour), 4, 4},
		{"the same", 6, 4, windowQuota("daily", 6, hour), 2, 6},
		{"another window", 6, 9, long, 6, 0},
		{"a calendar month", 6, 9, monthQuota("daily", 6), 6, 0},
		{"another name", 6, 9, windowQuota("requests", 6, hour), 6, 6},
	} {
		t.Run(tc.name, func(t *testing.T) {
			r := newRegion(t)
			if got, want := r.admit(t, daily(tc.share), tc.sent), min(tc.sent, int(tc.share)); got != want {
				t.Fatalf("the first Revision admitted %d, want %d", got, want)
			}
			for i := range r.nodes {
				r.revision(t, i, v1alpha1.FailureModeOpen, config(tc.quota.Name))
			}
			acme := consumer("acme", tc.quota)
			if got := r.admit(t, acme, 10); got != tc.now {
				t.Errorf("the new Revision admitted %d in the open window, want %d", got, tc.now)
			}
			r.pass(hour)
			if got := r.admit(t, acme, 10); got != tc.next {
				t.Errorf("the new Revision admitted %d an hour later, want %d", got, tc.next)
			}
		})
	}

	t.Run("a denial tells no units below the count", func(t *testing.T) {
		r := newRegion(t)
		r.admit(t, daily(6), 5)
		o := r.ask(t, 0, daily(4))
		wantDenied(t, "after the share was lowered", o, 0, 3600, 36)
		if fs := o.fields(); fs[0].Q != 4 {
			t.Errorf("the denial names a limit of %d, want the new share of 4", fs[0].Q)
		}
	})
}

// TestShareDuringRollout holds that the Nodes on either Revision charge one
// counter while a Rollout changes a share: in whatever order the requests
// arrive, the Cell admits at most the larger share, and a Node with the smaller
// one nothing once the count has reached that.
func TestShareDuringRollout(t *testing.T) {
	smaller, larger := daily(4), daily(6)
	for _, tc := range []struct {
		name string
		// order are the shares that the Nodes of the requests have, in the
		// order of arrival, and want which of them pass.
		order []int64
		want  []bool
	}{
		{"the smaller share first", []int64{4, 4, 4, 4, 4, 6, 6, 6}, []bool{true, true, true, true, false, true, true, false}},
		{"the larger share first", []int64{6, 6, 6, 6, 6, 6, 6, 4}, []bool{true, true, true, true, true, true, false, false}},
		{"in turn", []int64{4, 6, 4, 6, 4, 6, 4, 6, 6}, []bool{true, true, true, true, false, true, false, true, false}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			r := newRegion(t)
			for i, share := range tc.order {
				node, acme := 0, smaller
				if share == 6 {
					node, acme = 1, larger
				}
				if got := admitted(t, r.ask(t, node, acme)); got != tc.want[i] {
					t.Errorf("request %d, at the Node with the share of %d: admitted %v, want %v", i+1, share, got, tc.want[i])
				}
			}
		})
	}
}

// TestMovedShare holds how a part of a share moves from one Region to another:
// lowered there first, then raised here. The open window then passes the
// allowance of 10 by what the lowered Region had admitted beyond its new share
// and no more, and the next one holds it. The other way around the part counts
// twice, however little the first Region had used.
func TestMovedShare(t *testing.T) {
	type step struct {
		// eu and us are the shares from here on, and requests what each Region
		// gets then.
		eu, us   int64
		requests [2]int
	}
	for _, tc := range []struct {
		name  string
		steps []step
		want  [2]int
	}{
		{
			"lowered first, used within its new share",
			[]step{{6, 4, [2]int{3, 9}}, {4, 4, [2]int{9, 9}}, {4, 6, [2]int{9, 9}}},
			[2]int{4, 6},
		},
		{
			"lowered first, used beyond its new share",
			[]step{{6, 4, [2]int{5, 9}}, {4, 4, [2]int{9, 9}}, {4, 6, [2]int{9, 9}}},
			[2]int{5, 6},
		},
		{
			"raised first",
			[]step{{6, 4, [2]int{3, 9}}, {6, 6, [2]int{9, 9}}, {4, 6, [2]int{9, 9}}},
			[2]int{6, 6},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			eu, us := newRegion(t), newRegion(t)
			var got [2]int
			for _, s := range tc.steps {
				got[0] += eu.admit(t, daily(s.eu), s.requests[0])
				got[1] += us.admit(t, daily(s.us), s.requests[1])
			}
			if got != tc.want {
				t.Errorf("the open window admitted %v, want %v", got, tc.want)
			}
			eu.pass(hour)
			us.pass(hour)
			if got := [2]int{eu.admit(t, daily(4), 9), us.admit(t, daily(6), 9)}; got != [2]int{4, 6} {
				t.Errorf("the next window admitted %v, want the allowance of 10 as [4 6]", got)
			}
		})
	}
}

// TestTiersAcrossRegions holds the patterns for Consumers of several Tiers at
// once: each Consumer has shares of its own, no Consumer and no Region spends
// those of another, and one without the quota is refused everywhere. With
// config.key on the Tier, the Consumers of a Tier share one counter in each
// Region.
func TestTiersAcrossRegions(t *testing.T) {
	tiered := func(name, tier string, limit int64) *expr.Consumer {
		c := *consumer(name, windowQuota("daily", limit, hour))
		c.Tier, c.Prepared = tier, nil
		return celtest.Consumer(c)
	}
	// Each row is a Consumer with its share in either Region.
	type row struct {
		name, tier string
		eu, us     int64
	}
	rows := []row{{"acme", "gold", 6, 4}, {"globex", "gold", 6, 4}, {"initech", "silver", 3, 2}, {"umbrella", "bronze", 1, 0}}
	byTier := "consumer.tier"
	for _, tc := range []struct {
		name string
		key  *string
		// want are the admissions of each row, in either Region.
		want [][2]int
	}{
		{"a counter for each Consumer", nil, [][2]int{{6, 4}, {6, 4}, {3, 2}, {1, 0}}},
		// The two gold Consumers take turns until their Tier has used it up.
		{"a counter for each Tier", &byTier, [][2]int{{3, 2}, {3, 2}, {3, 2}, {1, 0}}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			regions := [2]*region{newRegion(t), newRegion(t)}
			cfg := config("daily")
			cfg.Key = tc.key
			for _, r := range regions {
				for i := range r.nodes {
					r.revision(t, i, v1alpha1.FailureModeOpen, cfg)
				}
			}
			got := make([][2]int, len(rows))
			for range 8 {
				for n, row := range rows {
					for i, share := range []int64{row.eu, row.us} {
						got[n][i] += regions[i].admit(t, tiered(row.name, row.tier, share), 1)
					}
				}
			}
			if !slices.Equal(got, tc.want) {
				t.Errorf("admitted %v, want %v", got, tc.want)
			}
			for i, r := range regions {
				if o := r.ask(t, i, consumer("guest")); o.status() != http.StatusForbidden || o.code() != CodeNoQuota {
					t.Errorf("Region %d, a Consumer without the quota: %+v, want 403 %s", i, o.r, CodeNoQuota)
				}
			}
		})
	}
}

// TestRefundStaysInRegion holds that a request that no Upstream was reached for
// gives its unit back to the Region that had charged it, and to no other.
func TestRefundStaysInRegion(t *testing.T) {
	eu, us := newRegion(t), newRegion(t)
	eu.admit(t, daily(2), 1)
	us.admit(t, daily(1), 1)
	node := eu.nodes[0]
	if o := node.request(t, eu.filters[0], vars(daily(2), "GET", ""), filter.Final{Code: "RZ-UP-001"}); o.r.Outcome != filter.Continue {
		t.Fatalf("the last unit of the share: %+v, want an admission", o.r)
	}
	if len(node.queue.writes) != 1 {
		t.Fatalf("%d refunds, want one", len(node.queue.writes))
	}
	node.mem.Write(context.Background(), node.queue.writes)
	if w := node.queue.writes[0]; w.Err != nil || !w.Applied {
		t.Fatalf("the refund: applied %v, error %v", w.Applied, w.Err)
	}
	if got := [2]int{eu.admit(t, daily(2), 5), us.admit(t, daily(1), 5)}; got != [2]int{1, 0} {
		t.Errorf("admitted %v after the refund, want [1 0]", got)
	}
}
