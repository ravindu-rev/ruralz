// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

//go:build integration && linux

package control_test

import (
	"io"
	"maps"
	"net"
	"net/http"
	"slices"
	"strconv"
	"sync"
	"testing"
	"time"

	"github.com/ravindu-rev/ruralz/internal/control/rollout"
	"github.com/ravindu-rev/ruralz/internal/telemetry/catalog"
	"github.com/ravindu-rev/ruralz/internal/testkit/promtext"
)

// TestRollouts takes one deployment through the Rollouts of
// docs/architecture/04-control-plane-and-gitops.md "Rollout plan, batches
// and gates" and "Rolling back in three steps", judged by the requests the
// Nodes serve meanwhile.
func TestRollouts(t *testing.T) {
	s := newSite(t)
	d := s.bringUp(t, "fleet", "")
	s.commit(t, map[string]string{"bundle/ruralz.yaml": s.bundle()}, "Add the Bundle")
	t.Run("a first release", func(t *testing.T) { firstRelease(t, d) })
	t.Run("in batches", func(t *testing.T) { batches(t, d) })
	t.Run("a canary others join", func(t *testing.T) { joined(t, d) })
	t.Run("rolled back in three steps", func(t *testing.T) { threeSteps(t, d) })
	t.Run("a held revert", func(t *testing.T) { heldRevert(t, d) })
}

// traffic are the requests every Node of a Cluster gets at each step of the
// clock.
type traffic struct {
	t      *testing.T
	client *http.Client
	stop   func()
	wg     sync.WaitGroup

	mu sync.Mutex
	// waiting counts the requests a Node has not answered yet, answers what
	// it answered by status, 0 for none, and last is the release that
	// answered last.
	waiting map[*node]int
	answers map[*node]map[int]int
	last    map[*node]string
}

// The rates of a load, in requests per second of the clock to each Node: a
// trickle shows whether a Node serves throughout, and at gateRate one Node
// alone gives the gate of its batch the sample it needs.
const (
	trickle  = 1
	gateRate = 10
)

// load sends every Node rate requests per second of the clock until it is
// stopped: at every step at once those of the time since the one before, and
// one at least. A Node that still owes answers gets the next ones once it
// gave them: a retry waits for the clock.
func (s *site) load(t *testing.T, rate int, nodes ...*node) *traffic {
	t.Helper()
	l := &traffic{
		t: t, client: &http.Client{Transport: &http.Transport{MaxIdleConnsPerHost: rate}, Timeout: realBound},
		waiting: map[*node]int{}, answers: map[*node]map[int]int{}, last: map[*node]string{},
	}
	for _, n := range nodes {
		l.answers[n] = map[int]int{}
	}
	before := s.clk.Now()
	stop := s.clk.during(func() {
		l.mu.Lock()
		defer l.mu.Unlock()
		now := s.clk.Now()
		step := min(maxStep, now.Sub(before))
		before = now
		for _, n := range nodes {
			if l.waiting[n] > 0 {
				continue
			}
			l.waiting[n] = max(1, int(time.Duration(rate)*step/time.Second))
			for range l.waiting[n] {
				l.wg.Go(func() { l.send(n) })
			}
		}
	})
	l.stop = sync.OnceFunc(func() {
		stop()
		s.clk.run(t, "the last answers of the Nodes", l.wg.Wait)
		l.client.CloseIdleConnections()
	})
	t.Cleanup(l.stop)
	return l
}

// send sends one request to a Node and notes its answer.
func (l *traffic) send(n *node) {
	status, release, err := l.ask(n)
	if err != nil {
		l.t.Errorf("Node %s: %v", n.name, err)
	}
	l.mu.Lock()
	defer l.mu.Unlock()
	l.waiting[n]--
	l.answers[n][status]++
	l.last[n] = release
}

// ask sends one request to a Node and reads its answer.
func (l *traffic) ask(n *node) (status int, release string, err error) {
	req, err := http.NewRequestWithContext(l.t.Context(), http.MethodGet, "http://"+net.JoinHostPort(n.host, strconv.Itoa(n.s.webPort))+"/orders", nil)
	if err != nil {
		return 0, "", err
	}
	resp, err := l.client.Do(req)
	if err != nil {
		return 0, "", err
	}
	defer func() { _ = resp.Body.Close() }()
	if _, err := io.Copy(io.Discard, resp.Body); err != nil {
		return 0, "", err
	}
	return resp.StatusCode, resp.Header.Get(releaseHeader), nil
}

// on returns how many Nodes answered last from a release.
func (l *traffic) on(release string) int {
	l.mu.Lock()
	defer l.mu.Unlock()
	n := 0
	for _, r := range l.last {
		if r == release {
			n++
		}
	}
	return n
}

// of returns how many requests a Node answered by status, 0 for none.
func (l *traffic) of(n *node) map[int]int {
	l.mu.Lock()
	defer l.mu.Unlock()
	return maps.Clone(l.answers[n])
}

// refused returns how many requests a Node did not answer with 200.
func (l *traffic) refused(n *node) int {
	bad := 0
	for status, count := range l.of(n) {
		if status != http.StatusOK {
			bad += count
		}
	}
	return bad
}

// rolloutDetail is what the suite reads of GET /api/v1/rollouts/{id}.
type rolloutDetail struct {
	rolloutView
	Gates []struct {
		Batch        int    `json:"batch"`
		Outcome      string `json:"outcome"`
		Reason       string `json:"reason"`
		Requests     uint64 `json:"requests"`
		ServerErrors uint64 `json:"serverErrors"`
	} `json:"gates"`
	WaitsFor *struct {
		Code   string `json:"code"`
		Reason string `json:"reason"`
	} `json:"waitsFor"`
}

// detail reads one Rollout.
func (d *deployment) detail(t *testing.T, id string) rolloutDetail {
	t.Helper()
	var v rolloutDetail
	d.staff.ops.call(t, http.MethodGet, "/api/v1/rollouts/"+id, nil, &v)
	return v
}

// firstRelease: Nodes that enrolled before their Cluster has a Revision wait
// for it, not ready, and it reaches all of them at once under the canary
// strategy too: they serve nothing that a canary set protects, and no request
// reaches them for its gate to count.
func firstRelease(t *testing.T, d *deployment) {
	c := d.newCluster("fresh", "{strategy: canary, canary: {percent: 25, bake: 15m}}")
	c.declare(t)
	for range 3 {
		c.newNode(t).start(t)
	}
	d.clk.until(t, "every Node to hold a stream", 0, func() bool {
		return !slices.ContainsFunc(c.nodes, func(n *node) bool { return !n.attached(0) })
	})
	for _, n := range c.nodes {
		if n.ready() {
			t.Errorf("Node %s is ready without a Revision", n.name)
		}
	}
	first := c.release(t, "r1")
	v := d.detail(t, c.reaches(t, first, "complete").ID)
	if v.Strategy != "all-at-once" || v.Nodes != 3 || v.Batches != 1 || len(v.Gates) != 0 {
		t.Errorf("the first Rollout reads %+v, want one batch of 3 Nodes without a gate", v)
	}
	d.clk.until(t, "every Node to serve the first release", 0, func() bool { return ready(c.nodes) && serve(c.nodes, "r1") })
	second := c.release(t, "r2")
	if v := c.reaches(t, second, "canary"); v.Strategy != "canary" || v.Batches < 2 {
		t.Errorf("the second Rollout reads %+v, want its canary", v)
	}
	c.stop(t)
}

// batches: under the canary strategy a Revision goes to a canary set first,
// which serves it for the bake while every other Node keeps the one before,
// then to one batch after the other, each once the 5xx ratio of the
// requests its Nodes served passed its gate; and the canary set of a
// Revision whose requests fail returns to the one before, which no other
// Node ever left.
func batches(t *testing.T, d *deployment) {
	const nodes, canaries = 5, 2
	c := d.newCluster("fleet", "{strategy: canary, canary: {percent: 25, bake: 1m}}")
	c.reaches(t, c.release(t, "r1"), "complete")
	c.start(t, nodes)
	l := d.load(t, gateRate, c.nodes...)
	defer l.stop()

	second := c.release(t, "r2")
	c.reaches(t, second, "canary")
	d.clk.until(t, "the canary set to serve the next release", 0, func() bool { return l.on("r2") == canaries })
	d.clk.holds(t, "the canary set alone to serve the next release", 45*time.Second, func() bool {
		return l.on("r2") == canaries && l.on("r1") == nodes-canaries
	})
	c.reaches(t, second, "progressing")
	between := 0
	d.clk.until(t, "every batch to serve the next release", 0, func() bool {
		n := l.on("r2")
		if n > canaries && n < nodes {
			between++
		}
		return n == nodes
	})
	if between == 0 {
		t.Error("the Nodes after the canary set took the release at once, not in batches")
	}
	done := d.detail(t, c.reaches(t, second, "complete").ID)
	if done.Nodes != nodes || done.Batches < 3 || done.Dispatched != done.Batches || len(done.Gates) != done.Batches {
		t.Errorf("the Rollout dispatched %d of %d batches over %d Nodes past %d gates", done.Dispatched, done.Batches, done.Nodes, len(done.Gates))
	}
	for _, g := range done.Gates {
		if g.Outcome != "passed" || g.Requests < rollout.MinSample || g.ServerErrors != 0 {
			t.Errorf("the gate of batch %d ended %q (%s) on %d requests with %d errors, want passed", g.Batch, g.Outcome, g.Reason, g.Requests, g.ServerErrors)
		}
	}
	for _, n := range c.nodes {
		if bad := l.refused(n); bad != 0 {
			t.Errorf("Node %s failed %d requests while its Cluster took a release: %v", n.name, bad, l.of(n))
		}
	}
	d.clk.until(t, "every Node to keep the promoted digest", 0, func() bool {
		return !slices.ContainsFunc(c.nodes, func(n *node) bool { return n.lastKnownGood() != second })
	})

	c.variables["ORDERS_ADDR"] = d.broken.Addr()
	third := c.release(t, "r3")
	failed := d.detail(t, c.reaches(t, third, "rolled-back").ID)
	if failed.Previous != second || failed.Dispatched != 1 || len(failed.Gates) != 1 || failed.Gates[0].Outcome != "failed" || failed.Gates[0].ServerErrors == 0 {
		t.Errorf("the failed Rollout reads %+v, want the canary gate failed and %s delivered again", failed, second)
	}
	d.clk.until(t, "every Node to serve the release before", 0, func() bool { return l.on("r2") == nodes })
	hit := 0
	for _, n := range c.nodes {
		if l.refused(n) > 0 {
			hit++
		}
		if got := n.lastKnownGood(); got != second {
			t.Errorf("the Last-Known-Good of Node %s is %s, want %s: the other was never promoted", n.name, got, second)
		}
	}
	if hit != canaries {
		t.Errorf("%d Nodes failed requests, want the %d of the canary set", hit, canaries)
	}
	for state, want := range map[string]float64{"complete": 2, "rolled-back": 1, "failed": 0} {
		if got := d.counter(catalog.ControlRolloutsTotal, promtext.L("cluster", c.name, "state", state)); got != want {
			t.Errorf("%s = %v in state %s, want %v", catalog.ControlRolloutsTotal, got, state, want)
		}
	}
	l.stop()
	c.stop(t)
}

// joined: which Nodes serve a canary is settled once it goes out. While it
// bakes, a Node whose stream ended is assigned what it was before, the
// canary Node as the other one, and a Node that enrolls gets what the rest
// of the Cluster keeps, until the last batch takes it in.
func joined(t *testing.T, d *deployment) {
	c := d.newCluster("late", "{strategy: canary, canary: {percent: 50, bake: 3m}}")
	first := c.release(t, "r1")
	c.reaches(t, first, "complete")
	c.start(t, 2)
	l := d.load(t, gateRate, c.nodes...)
	defer l.stop()
	second := c.release(t, "r2")
	c.reaches(t, second, "canary")
	d.clk.until(t, "the canary Node to serve the next release", 0, func() bool { return l.on("r2") == 1 })
	assigned := map[*node]string{}
	for _, n := range c.nodes {
		assigned[n] = first
		if serve([]*node{n}, "r2") {
			assigned[n] = second
		}
	}
	// One after the other: a Rollout whose Nodes all left pauses, and plans
	// again with those that are there once one returned.
	for _, n := range c.nodes {
		had := n.streams()
		n.front.hangUp()
		d.clk.until(t, "Node "+n.name+" to be back", 0, func() bool { return n.attached(had) })
	}
	assigned[c.start(t, 1)[0]] = first
	planned := func() bool {
		return !slices.ContainsFunc(c.nodes, func(n *node) bool { return d.view(t, n.id()).Status.ActiveDigest != assigned[n] })
	}
	d.clk.until(t, "every Node to run what the plan gives it", 0, planned)
	d.clk.holds(t, "every Node to run what the plan gives it", time.Minute, planned)
	if v := c.reaches(t, second, "complete"); v.Nodes != 2 || !serve(c.nodes, "r2") {
		t.Errorf("the Rollout planned with %d Nodes, want 2 and in the end every Node on its Revision", v.Nodes)
	}
	l.stop()
	c.stop(t)
}

// threeSteps: an operator finds the active Rollout of a Cluster, has it
// rolled back and sees it rolled-back, also after a pause that held it
// where it was.
func threeSteps(t *testing.T, d *deployment) {
	c := d.newCluster("steps", "{strategy: canary, canary: {percent: 50, bake: 15m}}")
	first := c.release(t, "r1")
	c.reaches(t, first, "complete")
	c.start(t, 2)
	second := c.release(t, "r2")
	c.reaches(t, second, "canary")
	d.clk.until(t, "the canary set to serve the next release", 0, func() bool { return serve(c.nodes[:1], "r2") != serve(c.nodes[1:], "r2") })

	// 1. Find the Cluster's active Rollout.
	id := ""
	for _, r := range c.rollouts(t) {
		if r.State == "canary" {
			id = r.ID
		}
	}
	d.staff.ops.call(t, http.MethodPost, "/api/v1/rollouts/"+id+"/pause", nil, nil)
	if v := d.detail(t, id); v.State != "paused" {
		t.Errorf("the Rollout an operator paused is %s", v.State)
	}
	d.staff.ops.call(t, http.MethodPost, "/api/v1/rollouts/"+id+"/resume", nil, nil)
	if v := d.detail(t, id); v.State != "canary" {
		t.Errorf("the Rollout an operator resumed is %s, want canary", v.State)
	}
	// 2. Have the previous Revision delivered again.
	d.staff.ops.call(t, http.MethodPost, "/api/v1/rollouts/"+id+"/rollback", nil, nil)
	// 3. See that the state is rolled-back.
	d.clk.until(t, "the Rollout to be rolled back", 0, func() bool { return d.detail(t, id).State == "rolled-back" })
	if !serve(c.nodes, "r1") {
		t.Error("a Node does not serve the previous Revision once the Rollout is rolled back")
	}
	if v := d.detail(t, id); v.Previous != first || v.Revert == nil || v.Revert.By != d.staff.ops.name {
		t.Errorf("the record of the rollback reads %+v, want %s delivered again for %s", v, first, d.staff.ops.name)
	}
	c.stop(t)
}

// heldRevert: a complete Rollout is reverted by a Rollout of the Revision
// it replaced; an older one is recorded and held with RZ-CP-006, delivers
// nothing, and goes on once an approver released it.
func heldRevert(t *testing.T, d *deployment) {
	c := d.newCluster("held", "")
	digests := map[string]string{}
	for _, release := range []string{"r1", "r2", "r3"} {
		digests[release] = c.release(t, release)
		c.reaches(t, digests[release], "complete")
		if release == "r1" {
			c.start(t, 1)
		}
	}
	if !serve(c.nodes, "r3") {
		t.Fatal("the Node does not serve the newest release")
	}
	revert := func(release string) *problem {
		return d.staff.ops.try(t, http.MethodPost, "/api/v1/rollouts", map[string]string{"cluster": c.name, "digest": digests[release]}, nil)
	}
	if refused := revert("r2"); refused != nil {
		t.Fatalf("a revert to the Revision the last Rollout replaced: %s", refused)
	}
	c.reaches(t, digests["r2"], "complete")
	if !serve(c.nodes, "r2") {
		t.Error("the Node does not serve the Revision its Cluster was reverted to")
	}

	refused := revert("r1")
	if refused == nil || refused.Code != "RZ-CP-006" || refused.Rollout == "" {
		t.Fatalf("a revert to an older Revision: %v, want RZ-CP-006 with its Rollout", refused)
	}
	path := "/api/v1/rollouts/" + refused.Rollout
	d.clk.holds(t, "the held revert to deliver nothing", 30*time.Second, func() bool { return serve(c.nodes, "r2") })
	if v := d.detail(t, refused.Rollout); v.State != "pending" || v.Held == nil || v.WaitsFor == nil || v.WaitsFor.Code != "RZ-CP-006" {
		t.Errorf("the held revert reads %+v, want pending for RZ-CP-006", v)
	}
	approval := map[string]string{"digest": digests["r1"]}
	if p := d.staff.ops.try(t, http.MethodPost, path+"/approve", approval, nil); p == nil {
		t.Error("the operator who asked for the revert released it")
	}
	d.staff.appr.call(t, http.MethodPost, path+"/approve", approval, nil)
	if v := c.reaches(t, digests["r1"], "complete"); v.ID != refused.Rollout || v.StartedBy != d.staff.ops.name {
		t.Errorf("the revert reads %+v, want the Rollout %s that was released", v, refused.Rollout)
	}
	d.clk.until(t, "the reverted digest to be the Last-Known-Good", 0, func() bool { return c.nodes[0].lastKnownGood() == digests["r1"] })
	if !serve(c.nodes, "r1") {
		t.Error("the Node does not serve the Revision its Cluster was reverted to")
	}
	c.stop(t)
}
