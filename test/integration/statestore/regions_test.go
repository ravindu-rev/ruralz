// Copyright 2027 Revington
// SPDX-License-Identifier: Apache-2.0

//go:build integration

package statestore

import (
	"context"
	"maps"
	"net/http"
	"net/http/httptest"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/ravindu-rev/ruralz/internal/cel/celtest"
	"github.com/ravindu-rev/ruralz/internal/expr"
	"github.com/ravindu-rev/ruralz/internal/filter"
	"github.com/ravindu-rev/ruralz/internal/filter/quota"
	"github.com/ravindu-rev/ruralz/internal/gateway/exchange"
	"github.com/ravindu-rev/ruralz/internal/gateway/executor"
	"github.com/ravindu-rev/ruralz/internal/gateway/handler/handlertest"
	"github.com/ravindu-rev/ruralz/internal/gateway/snapshot"
	"github.com/ravindu-rev/ruralz/internal/phase"
	"github.com/ravindu-rev/ruralz/internal/statestore"
	"github.com/ravindu-rev/ruralz/internal/statestore/postcommit"
	"github.com/ravindu-rev/ruralz/internal/statestore/statestoretest/redisserver"
	"github.com/ravindu-rev/ruralz/internal/testkit/faultproxy"
	"github.com/ravindu-rev/ruralz/pkg/config/v1alpha1"
)

// The Quota patterns of several Regions
// (docs/architecture/11-scalability-and-distributed-state.md "Regional versus global
// quotas") in process, on a redis-server for each Region: the quota Filter of two
// Nodes, each with a State client and a denial cache of its own, decides requests that
// arrive at both at once. The windows, which the clock of the State Store ends, are
// held on the memory driver in internal/filter/quota.

// The Consumer quota of these tests and of the Node cases, and its tally.
const (
	dailyRequests   = "daily-requests"
	countedRequests = "rz:qt:" + dailyRequests
)

// cell is a Region with one Cell of two Nodes.
type cell struct {
	nodes [2]*quotaNode
}

// quotaNode is a Node whose Route has the Policy quota-partner-daily.
type quotaNode struct {
	*direct
	exec   *executor.Executor
	pool   *exchange.Pool
	route  *snapshot.Route
	window v1alpha1.Duration
}

// startCell starts a Region. Its Policy has failureMode mode.
func startCell(t *testing.T, mode v1alpha1.FailureMode) *cell {
	t.Helper()
	first := openRedis(t, redisserver.Process)
	return &cell{nodes: [2]*quotaNode{
		serveQuota(t, first, mode),
		serveQuota(t, openNode(t, first.dep, first.node), mode),
	}}
}

// serveQuota returns the Node that serves the Policy on d.
func serveQuota(t *testing.T, d *direct, mode v1alpha1.FailureMode) *quotaNode {
	t.Helper()
	denials, err := quota.NewCache(quota.DefaultCacheOptions())
	if err != nil {
		t.Fatal(err)
	}
	queue := postcommit.New(context.Background(), statestore.Deps{Clock: d.node}, postcommit.Limits{})
	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), waitTimeout)
		defer cancel()
		if err := queue.Close(ctx); err != nil {
			t.Errorf("the queue did not drain: %v", err)
		}
	})
	const name = "quota-partner-daily"
	phases := []phase.Phase{phase.OnRequestHeaders, phase.OnLog}
	flt, err := quota.Factory{Cache: denials}.Build(t.Context(), filter.BuildEnv{
		Policy: &v1alpha1.Policy{Metadata: v1alpha1.ObjectMeta{Name: name}, Spec: v1alpha1.PolicySpec{Type: quota.Type, FailureMode: &mode}},
		Config: &v1alpha1.QuotaConfig{ConsumerQuota: dailyRequests}, Scope: phase.ScopeRoute, Phases: phase.Of(phases...),
		CEL:        celtest.Compiler(t).NewBuilder(nil, expr.InputCaps{}),
		StateStore: d.Driver, Enqueuer: queue.Bind(target{d}), StateStoreTimeout: callTimeout, Clock: d.node,
	})
	if err != nil {
		t.Fatal(err)
	}
	p := handlertest.Policy(name, phase.ClassAdmission, quota.Type, flt, phases...)
	p.FailureMode, p.StateStoreTimeout = mode, callTimeout
	return &quotaNode{
		direct: d, exec: executor.New(executor.Deps{Clock: d.node}), pool: exchange.NewPool(exchange.Deps{}), window: d.budgetWindow(),
		route: &snapshot.Route{
			Name: "partner-orders", View: celtest.Route("partner-orders", nil), StateStoreMax: callTimeout,
			Chain: *handlertest.Chain([]*snapshot.Policy{p}, nil),
		},
	}
}

// partner returns the Consumer partner-acme as a Revision with that share has it.
func (n *quotaNode) partner(share int64) *expr.Consumer {
	return celtest.Consumer(expr.Consumer{Name: "partner-acme", Quotas: []string{dailyRequests}, QuotaByName: map[string]v1alpha1.Quota{
		dailyRequests: {Name: dailyRequests, Unit: v1alpha1.QuotaUnitRequests, Limit: &share, Window: &n.window},
	}})
}

// ask sends the Node a request of the Consumer, which its Upstream serves where it is
// admitted, and returns the status and the code of a refusal, 0 and "" for none.
func (n *quotaNode) ask(c *expr.Consumer) (status int, code string) {
	r := httptest.NewRequestWithContext(n.t.Context(), http.MethodGet, "/partner/v1/orders/4711", http.NoBody)
	x := n.pool.Get()
	defer n.pool.Put(x)
	x.Begin(r, &exchange.Start{Time: n.node.Now(), Listener: "web", Scheme: "http", Path: r.URL.Path, Limits: handlertest.DefaultLimits()})
	x.SetRoute(n.route, nil)
	if err := x.Exchange().SetIdentity(&filter.Identity{Method: filter.MethodAPIKey, Consumer: c}); err != nil {
		n.t.Errorf("SetIdentity: %v", err)
	}
	run := n.exec.Begin(x, &n.route.Chain, n.Driver)
	defer run.Release()
	final := filter.Final{Status: http.StatusOK, Committed: true, UpstreamReached: true}
	if a := run.Request(n.t.Context(), phase.OnRequestHeaders); a != nil {
		status, code = a.Status, a.Code
		final = filter.Final{Status: status, Code: code, Committed: true}
	}
	x.SetFinal(final, 0)
	run.Log(n.t.Context())
	return status, code
}

// wave sends each Node so many requests at once, its Revision with the share that
// shares has for it, and returns how many of all the Cell admits. It refuses the others
// with 429 RZ-RL-003.
func (c *cell) wave(shares [2]int64, each int) int {
	var admitted atomic.Int64
	var sent sync.WaitGroup
	for i, n := range c.nodes {
		partner := n.partner(shares[i])
		for range each {
			sent.Go(func() {
				switch status, code := n.ask(partner); {
				case status == 0:
					admitted.Add(1)
				case status != http.StatusTooManyRequests || code != quota.CodeExhausted:
					n.t.Errorf("a request gets %d %s, want it admitted or 429 %s", status, code, quota.CodeExhausted)
				}
			})
		}
	}
	sent.Wait()
	return int(admitted.Load())
}

// counted fails the test unless the State Store has counted want requests.
func (c *cell) counted(what string, want int64) {
	c.nodes[0].t.Helper()
	if got := tally(c.nodes[0].t, c.nodes[0].dep, tagOf("partner-acme")); !maps.Equal(got, tallies{countedRequests: want}) {
		c.nodes[0].t.Errorf("%s: the State Store has counted %v, want %d requests", what, got, want)
	}
}

// goes takes the State Store away from both Nodes, or brings it back and waits until
// each of them gets an answer, for a Rate Limit, which no Quota counts.
func (c *cell) goes(away bool) {
	for _, n := range c.nodes {
		n.t.Helper()
		var mode faultproxy.Mode = faultproxy.Pass{}
		if away {
			mode = faultproxy.Reset{}
		}
		if err := n.proxy.SetMode(mode); err != nil {
			n.t.Fatal(err)
		}
		if away {
			continue
		}
		waitFor(n.t, "the State Store to answer", func() bool {
			// A client dials again once its backoff is over, by the clock of the Node.
			n.node.Advance(time.Second)
			call := &statestore.Call{Kind: statestore.OpGCRA, Timeout: callTimeout, GCRA: statestore.GCRA{
				Policy: "probe", Digest: statestore.DigestOf("probe"), Out: make([]statestore.GCRAOutcome, 1),
				Limits: []statestore.GCRALimit{{Requests: 1000, Window: time.Second, Burst: 1000}},
			}}
			n.consume(call)
			return call.Done && call.Err == nil
		})
	}
}

// TestRegionShares holds the Regional and the Divided pattern while each Region is asked
// for more than it has: a Region admits exactly its limit, so all of them R times that,
// or exactly its share, so all of them the allowance. What its State Store has counted is
// what it has admitted, for a refused request charges nothing.
func TestRegionShares(t *testing.T) {
	const each = 40
	for _, tt := range []struct {
		name   string
		shares []int64
	}{
		{"Regional, 2 Regions", []int64{30, 30}},
		{"Regional, 3 Regions", []int64{30, 30, 30}},
		{"Divided", []int64{36, 24}},
	} {
		t.Run(tt.name, func(t *testing.T) {
			cells, admitted := make([]*cell, len(tt.shares)), make([]int, len(tt.shares))
			for i := range cells {
				cells[i] = startCell(t, v1alpha1.FailureModeClosed)
			}
			var sent sync.WaitGroup
			for i, c := range cells {
				sent.Go(func() { admitted[i] = c.wave([2]int64{tt.shares[i], tt.shares[i]}, each) })
			}
			sent.Wait()
			for i, c := range cells {
				if int64(admitted[i]) != tt.shares[i] {
					t.Errorf("Region %d admitted %d of %d requests, want its %d", i+1, admitted[i], len(c.nodes)*each, tt.shares[i])
				}
				c.counted("after the wave", tt.shares[i])
			}
		})
	}
}

// TestRegionShareChanges holds "A share that changes" on a State Store: the Nodes on
// either Revision charge one counter, so that a Cell in the middle of a Rollout admits
// the larger share and no more, and a share that is lowered below what was counted admits
// nothing.
func TestRegionShareChanges(t *testing.T) {
	c := startCell(t, v1alpha1.FailureModeClosed)
	for _, step := range []struct {
		name string
		// shares are those of the Revision of each Node, and each what it is asked for.
		shares   [2]int64
		each     int
		admitted int
		counted  int64
	}{
		{"before the change", [2]int64{24, 24}, 10, 20, 20},
		{"one Node has the raised share", [2]int64{24, 36}, 40, 16, 36},
		{"both Nodes have it", [2]int64{36, 36}, 10, 0, 36},
		{"lowered below the count", [2]int64{30, 30}, 10, 0, 36},
		{"raised above the count", [2]int64{40, 40}, 10, 4, 40},
	} {
		if got := c.wave(step.shares, step.each); got != step.admitted {
			t.Errorf("%s: %d requests admitted, want %d", step.name, got, step.admitted)
		}
		c.counted(step.name, step.counted)
	}
}

// TestRegionStateStoreAway holds "A lost State Store": while the one of a Region is away,
// the Region admits unmetered under failureMode open and nothing under closed, and the
// other Region its own share. With the State Store the count is back, and the Region
// admits what was left then; without its data the Region admits its whole share again.
func TestRegionStateStoreAway(t *testing.T) {
	const share, before, away = 10, 6, 5
	shares := [2]int64{share, share}
	for _, mode := range []v1alpha1.FailureMode{v1alpha1.FailureModeOpen, v1alpha1.FailureModeClosed} {
		for _, tt := range []struct {
			name string
			lost bool
			left int
		}{
			{"back with its data", false, share - before},
			{"back without its data", true, share},
		} {
			t.Run(string(mode)+", "+tt.name, func(t *testing.T) {
				eu, us := startCell(t, mode), startCell(t, mode)
				if got := eu.wave(shares, before/2); got != before {
					t.Fatalf("%d requests within the share admitted, want %d", got, before)
				}
				eu.goes(true)
				wantStatus, wantCode := 0, ""
				if mode == v1alpha1.FailureModeClosed {
					wantStatus, wantCode = http.StatusServiceUnavailable, statestore.ErrFailed.Code()
				}
				for range away {
					for _, n := range eu.nodes {
						if status, code := n.ask(n.partner(share)); status != wantStatus || code != wantCode {
							t.Errorf("a request without the State Store gets %d %s, want %d %s", status, code, wantStatus, wantCode)
						}
					}
				}
				eu.counted("while the State Store is away", before)
				if got := us.wave([2]int64{4, 4}, 10); got != 4 {
					t.Errorf("the other Region admitted %d, want its own 4", got)
				}
				if tt.lost {
					// A server that restarts without its dataset has no scripts either.
					for _, flush := range [][]string{{"FLUSHALL"}, {"SCRIPT", "FLUSH"}} {
						if _, err := eu.nodes[0].dep.Primary().Do(t.Context(), flush...); err != nil {
							t.Fatal(err)
						}
					}
				}
				eu.goes(false)
				if got := eu.wave(shares, share); got != tt.left {
					t.Errorf("%d requests admitted once the State Store is back, want %d", got, tt.left)
				}
				eu.counted("once the State Store is back", share)
				us.counted("in the other Region", 4)
			})
		}
	}
}
