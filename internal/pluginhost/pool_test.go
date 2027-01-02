// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package pluginhost

import (
	"context"
	"errors"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/ravindu-rev/ruralz/internal/config/revision"
	"github.com/ravindu-rev/ruralz/internal/errcode"
	"github.com/ravindu-rev/ruralz/internal/filter"
	"github.com/ravindu-rev/ruralz/internal/phase"
	ht "github.com/ravindu-rev/ruralz/internal/pluginhost/pluginhosttest"
	"github.com/ravindu-rev/ruralz/internal/telemetry/catalog"
	"github.com/ravindu-rev/ruralz/pkg/config/v1alpha1"
)

// TestPoolBounds pins the pool sizing of "Default limits": N from the
// share, the compute bound, the compute reserve R and the parked bound.
func TestPoolBounds(t *testing.T) {
	cases := []struct {
		name                        string
		cap, mem                    int64
		state                       bool
		procs, peak                 int
		n, compute, reserve, parked int
	}{
		{name: "a header Plugin at the defaults", cap: DefaultNodeCap, mem: DefaultMemoryBytes, procs: 8, n: 32, compute: 16},
		{name: "a state Plugin at the defaults, idle", cap: DefaultNodeCap, mem: DefaultMemoryBytes, state: true, procs: 8, n: 64, compute: 16, reserve: 2, parked: 62},
		{name: "a state Plugin at a 32-core peak of 1.5", cap: DefaultNodeCap, mem: DefaultMemoryBytes, state: true, procs: 32, peak: 1, n: 64, compute: 64, reserve: 2, parked: 62},
		{name: "a state Plugin at a peak of 12", cap: DefaultNodeCap, mem: DefaultMemoryBytes, state: true, procs: 8, peak: 12, n: 64, compute: 16, reserve: 16, parked: 48},
		{name: "a 64 MiB state Plugin", cap: DefaultNodeCap, mem: 64 << 20, state: true, procs: 8, n: 16, compute: 16, reserve: 2, parked: 14},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			n := instanceLimit(tc.cap, tc.mem, tc.state)
			b := boundsOf(n, tc.procs, tc.peak, tc.state)
			if b.n != tc.n || b.compute != tc.compute || b.reserve != tc.reserve || b.parked != tc.parked {
				t.Errorf("bounds = %+v, want n %d compute %d reserve %d parked %d", b, tc.n, tc.compute, tc.reserve, tc.parked)
			}
		})
	}
	if g := guaranteedParked(16); g != 12 {
		t.Errorf("guaranteedParked(16) = %d, want 12", g)
	}
	if instanceLimit(DefaultNodeCap, DefaultNodeCap, false) != 0 {
		t.Error("a limits.memoryBytes above the share fits an instance, want none")
	}
}

// TestOversizedMemoryRefused: a limits.memoryBytes above the pool share
// fails the Build with RZ-CFG-052.
func TestOversizedMemoryRefused(t *testing.T) {
	h := newHarness(t)
	p := headersPlugin(continueGuest())
	p.name, p.policy = "p", "pol"
	p.memBytes = 640 << 20
	_, err := h.build(h.bundleOf(p), "pol", buildOpts{})
	wantCode(t, err, CodeReservation)
}

// TestNoIdleInstance: with no idle instance within the 1 ms wait the call
// is RZ-PLG-005; after a fill the Node cap refused it is RZ-PLG-004.
func TestNoIdleInstance(t *testing.T) {
	for _, refused := range []bool{false, true} {
		t.Run(map[bool]string{false: "no instance", true: "cap refused"}[refused], func(t *testing.T) {
			h := newHarness(t)
			f := h.one(headersPlugin(continueGuest()), buildOpts{})
			p := f.pool
			// Hold every compute slot, so the call waits.
			for range cap(p.compute) {
				<-p.compute
			}
			p.mu.Lock()
			p.capRefused = refused
			p.mu.Unlock()
			done := make(chan filter.Result, 1)
			go func() { done <- handle(f, phase.OnRequestHeaders, exchange(nil)) }()
			if err := h.clk.BlockUntilDue(t.Context(), h.clk.Now().Add(poolWait)); err != nil {
				t.Fatal(err)
			}
			h.clk.Advance(poolWait)
			want := CodeNoInstance
			if refused {
				want = CodeCapRefused
			}
			if r := <-done; codeOf(r) != want {
				t.Fatalf("Handle = %+v, want %s", r, want)
			}
			for range cap(p.compute) {
				p.compute <- struct{}{}
			}
		})
	}
}

// TestFaultBreaker: faults above half of at least 200 calls in 10 s trip
// the breaker for 5 s, every call meanwhile RZ-PLG-009 without reaching
// the guest, and plugin_pool_degraded stays raised; half-open lets every
// twentieth call through and closes after a clean window.
func TestFaultBreaker(t *testing.T) {
	clk := newHarness(t).clk
	var changes []bool
	b := newFaultBreaker(clk, func(open bool) { changes = append(changes, open) })
	for i := range breakerMinCalls {
		ok, _ := b.allow()
		if !ok {
			t.Fatalf("call %d refused before the trip", i)
		}
		b.record(i%2 == 0 || i < 2, false)
	}
	if !b.open() {
		t.Fatal("breaker closed after more than half of 200 calls faulted")
	}
	if ok, _ := b.allow(); ok {
		t.Fatal("a tripped breaker let a call through")
	}
	clk.Advance(breakerOpen)
	through := 0
	for range 100 {
		if ok, probe := b.allow(); ok {
			if !probe {
				t.Fatal("a half-open call was not a probe")
			}
			through++
			b.record(false, true)
		}
	}
	if through != 100*breakerProbePercent/100 {
		t.Errorf("half-open let %d of 100 calls through, want %d", through, 100*breakerProbePercent/100)
	}
	clk.Advance(breakerWindow)
	if b.open() {
		t.Fatal("breaker still open after a clean half-open window")
	}
	if len(changes) != 2 || !changes[0] || changes[1] {
		t.Errorf("changes = %v, want [true false]", changes)
	}
}

// TestBreakerShortCircuits: a pool whose breaker is open answers
// RZ-PLG-009 and raises plugin_pool_degraded.
func TestBreakerShortCircuits(t *testing.T) {
	h := newHarness(t)
	f := h.one(headersPlugin(continueGuest()), buildOpts{})
	f.pool.breaker.mu.Lock()
	f.pool.breaker.trip(h.clk.Now())
	f.pool.breaker.mu.Unlock()
	h.e.poolHealthChanged()
	if r := handle(f, phase.OnRequestHeaders, exchange(nil)); codeOf(r) != CodeBreakerOpen {
		t.Fatalf("Handle = %+v, want %s", r, CodeBreakerOpen)
	}
	if !h.status.raised(catalog.ReasonPluginPoolDegraded) {
		t.Error("plugin_pool_degraded not raised while the breaker is open")
	}
}

// TestRecycling: an instance is replaced after recycleAfter calls.
func TestRecycling(t *testing.T) {
	h := newHarness(t)
	f := h.one(headersPlugin(continueGuest()), buildOpts{})
	waitIdle(t, f.pool)
	inst := <-f.pool.idle
	inst.calls = recycleAfter - 1
	f.pool.idle <- inst
	drainOthers(f.pool, inst)
	if r := handle(f, phase.OnRequestHeaders, exchange(nil)); r.Outcome != filter.Continue {
		t.Fatalf("Handle = %+v, want Continue", r)
	}
	if !inst.mod.IsClosed() {
		t.Error("an instance past recycleAfter calls stayed open")
	}
}

// drainOthers destroys every idle instance but keep.
func drainOthers(p *pool, keep *instance) {
	var held []*instance
	for {
		select {
		case i := <-p.idle:
			if i == keep {
				held = append(held, i)
				continue
			}
			p.destroy(context.Background(), i)
		default:
			for _, i := range held {
				p.idle <- i
			}
			return
		}
	}
}

// TestNodeCap: instances reserve their whole memory limit from the Node
// cap; a fill past it is refused and returns nothing reserved.
func TestNodeCap(t *testing.T) {
	h := newHarness(t)
	p := headersPlugin(continueGuest())
	p.capBytes = 64 << 20
	f := h.one(p, buildOpts{})
	waitIdle(t, f.pool)
	if got := h.e.Reserved(); got%DefaultMemoryBytes != 0 || got > 64<<20 {
		t.Errorf("reserved = %d, want whole 16 MiB instances within the 64 MiB cap", got)
	}
	if h.reserve(64<<20, false) {
		t.Error("a reservation past the cap was admitted")
	}
}

// TestInstanceCountsWithItsMemory: an instance is counted and gets its memory in one
// step. Otherwise a worker of the pool manager could take the instance of another one
// for a new instance that comes, although it gets no memory, and a call would wait for
// it in vain.
func TestInstanceCountsWithItsMemory(t *testing.T) {
	const tries = 3000
	// watched has step look for memory again and again, while the pool is not to count
	// more than the instances that it has.
	watched := func(t *testing.T, p *pool, step func()) {
		t.Helper()
		had, most, ended := instances(p), 0, make(chan struct{})
		go func() {
			defer close(ended)
			for range tries {
				step()
			}
		}()
		for over := false; !over; {
			select {
			case <-ended:
				over = true
			default:
			}
			most = max(most, instances(p))
		}
		if most != had {
			t.Errorf("the pool counts up to %d instances, and %d have memory", most, had)
		}
	}
	// alone returns a pool of Plugin ABI v1 without an instance, and with no room for one.
	alone := func(t *testing.T) *pool {
		h := newHarness(t)
		p := headersPlugin(continueGuest())
		p.capBytes = 128 << 20
		h.e.SetExternal(1 << 30)
		f := h.one(p, buildOpts{})
		refused(t, f.pool)
		return f.pool
	}
	t.Run("the pool manager", func(t *testing.T) {
		p := alone(t)
		watched(t, p, func() { p.fill(t.Context()) })
	})
	t.Run("an activation", func(t *testing.T) {
		p := alone(t)
		watched(t, p, func() {
			if made, err := p.warm(t.Context(), 1); made != 0 || err != nil {
				t.Errorf("warm = %d, %v, want none", made, err)
			}
		})
	})
	t.Run("a filter at its share", func(t *testing.T) {
		h := newHarness(t)
		f := h.filter(routePlugin(ht.NewFilter(newest), 8), buildOpts{})
		if !h.reserve(h.e.nodeCap*spreadShare/100-2*DefaultMemoryBytes, false) {
			t.Fatal("the other instances do not fit")
		}
		begun(t, f)
		fills(t, "the pool has the instances that it needs", f, 2)
		begun(t, f) // For this one it wants a third.
		watched(t, f.pool, func() { f.pool.fill(t.Context()) })
	})
}

// refused waits until the pool manager was refused an instance for p.
func refused(t *testing.T, p *pool) {
	t.Helper()
	eventually(t, "a full cap refuses the pool", func() bool {
		p.mu.Lock()
		defer p.mu.Unlock()
		return p.capRefused
	})
}

// TestHandoverSharesTheNodeCap: the Plugin memory the other process of a
// handover reported leaves that much less of the Node cap, and of its swap
// headroom, to new instances, while live ones stay. A call the lowered cap
// leaves without an instance is RZ-PLG-004, and once the other process holds
// less, or is gone, the pool fills before a request asks for it.
func TestHandoverSharesTheNodeCap(t *testing.T) {
	const nodeCap, headroom = 128 << 20, 128 << 20 * swapHeadroom / 100
	h := newHarness(t)
	p := headersPlugin(continueGuest())
	p.capBytes = nodeCap
	f := h.one(p, buildOpts{})
	waitIdle(t, f.pool)

	h.e.SetExternal(nodeCap - DefaultMemoryBytes)
	if got := h.e.Reserved(); got != DefaultMemoryBytes || len(f.pool.idle) != 1 {
		t.Errorf("reserved = %d with %d idle, want the live instance kept", got, len(f.pool.idle))
	}
	if h.reserve(1, false) {
		t.Error("an instance past the cap of both processes was admitted")
	}
	if h.reserve(headroom+1, true) {
		t.Error("a swap past the headroom of both processes was admitted")
	}
	if !h.reserve(headroom, true) {
		t.Error("a swap within the headroom of both processes was refused")
	}
	h.e.unreserve(headroom)

	h.e.SetExternal(nodeCap)
	drainIdle(f.pool)
	refused(t, f.pool)
	done := make(chan filter.Result, 1)
	go func() { done <- handle(f, phase.OnRequestHeaders, exchange(nil)) }()
	if err := h.clk.BlockUntilDue(t.Context(), h.clk.Now().Add(poolWait)); err != nil {
		t.Fatal(err)
	}
	h.clk.Advance(poolWait)
	if r := <-done; codeOf(r) != CodeCapRefused {
		t.Errorf("Handle under a cap the other process fills = %+v, want %s", r, CodeCapRefused)
	}

	h.e.SetExternal(nodeCap - DefaultMemoryBytes)
	waitIdle(t, f.pool)

	// Idle, the pool stays at its one instance, so what it leaves is the
	// rest of the full cap.
	h.e.SetExternal(-1) // no usage at all, as at 0
	if rest := int64(nodeCap - DefaultMemoryBytes); !h.reserve(rest, false) || h.reserve(1, false) {
		t.Error("the full cap did not come back once the other process was gone")
	} else {
		h.e.unreserve(rest)
	}
	if r := handle(f, phase.OnRequestHeaders, exchange(nil)); r.Outcome != filter.Continue {
		t.Errorf("Handle once the other process was gone = %+v, want Continue", r)
	}
}

// TestDeferredPool: a pool whose first instance a full cap refuses, as a
// swap beside a handover's old process can meet, is built with none, never a
// failure, and the pool manager makes the instance once memory frees, before
// a request asks for it.
func TestDeferredPool(t *testing.T) {
	h := newHarness(t)
	p := headersPlugin(continueGuest())
	p.capBytes = 128 << 20
	h.e.SetExternal(1 << 30)
	f := h.one(p, buildOpts{})
	if got := h.e.Reserved(); got != 0 || len(f.pool.idle) != 0 {
		t.Fatalf("reserved = %d with %d idle, want no instance within a full cap", got, len(f.pool.idle))
	}
	refused(t, f.pool)
	h.e.SetExternal(0)
	waitIdle(t, f.pool)
	if got := h.e.Reserved(); got != DefaultMemoryBytes {
		t.Errorf("reserved = %d, want one instance's %d", got, DefaultMemoryBytes)
	}
}

// instances returns how many live instances the pool holds, idle and busy.
func instances(p *pool) int {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.total
}

// hold makes instances until the pool holds n.
func hold(t *testing.T, p *pool, n int) {
	t.Helper()
	if _, err := p.warm(t.Context(), n); err != nil {
		t.Fatal(err)
	}
	if got := instances(p); got != n {
		t.Fatalf("the pool holds %d instances, want %d", got, n)
	}
}

// peaked records that busy instances of the pool, which one Policy has, served
// calls at once now.
func (h *harness) peaked(p *pool, busy int) {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.peaks.note(h.clk.Now(), 0, busy)
	for _, u := range p.uses {
		u.peaks.note(h.clk.Now(), 0, busy)
	}
}

// TestTrim: the idle instances the holder of a handover gives back for the
// new process. It gives back none while what it reserves and what its pools
// needed within the last minute fit the Node cap together. Past the cap the
// pool with the most to spare gives back first, until the two fit, and none
// goes below its peak busy count plus the idle headroom: that of the last
// minute until the holder steered, and that of now from then on.
func TestTrim(t *testing.T) {
	const nodeCap = 512 << 20 // 32 instances, at most 8 in a pool
	for _, tt := range []struct {
		name    string
		steered bool
		// held are the instances of each pool, minute its peak busy count
		// half a minute ago and now the one of this second.
		held, minute, now, want [4]int
	}{
		{
			name: "both processes fit", steered: true,
			held: [4]int{4, 4, 4, 4}, minute: [4]int{3, 3, 3, 3}, want: [4]int{4, 4, 4, 4},
		},
		{
			name: "an older burst, before the steering",
			held: [4]int{8, 8, 8, 5}, minute: [4]int{4, 2, 0, 0}, want: [4]int{8, 8, 1, 5},
		},
		{
			name: "a load of the whole cap, before the steering",
			held: [4]int{8, 8, 8, 8}, minute: [4]int{8, 8, 8, 8}, now: [4]int{4, 2, 1, 0}, want: [4]int{8, 8, 8, 8},
		},
		{
			name: "a load of the whole cap, steered", steered: true,
			held: [4]int{8, 8, 8, 8}, minute: [4]int{8, 8, 8, 8}, now: [4]int{4, 2, 1, 0}, want: [4]int{5, 3, 2, 1},
		},
		{
			name: "no more than makes both fit, steered", steered: true,
			held: [4]int{8, 8, 8, 8}, minute: [4]int{2, 2, 2, 2}, now: [4]int{0, 1, 2, 2}, want: [4]int{1, 3, 8, 8},
		},
	} {
		t.Run(tt.name, func(t *testing.T) {
			h := newHarness(t)
			var ps []pluginOpts
			for _, name := range []string{"a", "b", "c", "d"} {
				p := headersPlugin(continueGuest())
				p.name, p.policy, p.config, p.capBytes = "p", name, map[string]any{"pool": name}, nodeCap
				ps = append(ps, p)
			}
			b := h.bundleOf(ps...)
			var pools [4]*pool
			for i, p := range ps {
				pools[i] = h.mustBuild(b, p.policy, buildOpts{}).pool
				hold(t, pools[i], tt.held[i])
				h.peaked(pools[i], tt.minute[i])
			}
			h.clk.Advance(30 * time.Second)
			for i, p := range pools {
				h.peaked(p, tt.now[i])
			}

			h.e.Trim(t.Context(), tt.steered)
			var got [4]int
			sum := 0
			for i, p := range pools {
				got[i] = instances(p)
				sum += got[i]
			}
			if got != tt.want {
				t.Errorf("instances after the trim = %v, want %v", got, tt.want)
			}
			if r := h.e.Reserved(); r != int64(sum)*DefaultMemoryBytes {
				t.Errorf("reserved = %d after the trim, want the memory of %d instances", r, sum)
			}
		})
	}
}

// TestTrimPeakAge: a peak busy count keeps a pool's instances from a trim for
// a minute until the holder steered its connections away, and for two seconds
// from then on.
func TestTrimPeakAge(t *testing.T) {
	for _, tt := range []struct {
		name    string
		steered bool
		age     time.Duration
		want    int
	}{
		{name: "within the minute, before the steering", age: 59 * time.Second, want: 5},
		{name: "a minute old, before the steering", age: time.Minute, want: 1},
		{name: "a second old, steered", steered: true, age: time.Second, want: 5},
		{name: "two seconds old, steered", steered: true, age: 2 * time.Second, want: 1},
	} {
		t.Run(tt.name, func(t *testing.T) {
			h := newHarness(t)
			p := headersPlugin(continueGuest())
			p.capBytes = 512 << 20
			f := h.one(p, buildOpts{})
			hold(t, f.pool, 8)
			h.peaked(f.pool, 4)
			h.clk.Advance(tt.age)
			h.e.setCap(DefaultMemoryBytes) // Past the cap, whatever it gives back.
			h.e.Trim(t.Context(), tt.steered)
			if got := instances(f.pool); got != tt.want {
				t.Errorf("instances after the trim = %d, want %d", got, tt.want)
			}
		})
	}
}

// TestTrimKeepsBusyInstances: a trim closes no instance that serves a call,
// however long ago the call began, and leaves the idle headroom beside them,
// so the pool manager makes no closed instance again.
func TestTrimKeepsBusyInstances(t *testing.T) {
	const nodeCap = 512 << 20
	h := newHarness(t)
	p := headersPlugin(continueGuest())
	p.capBytes = nodeCap
	f := h.one(p, buildOpts{})
	hold(t, f.pool, 8)
	var busy []*instance
	for range 3 {
		inst, err := f.pool.acquire(t.Context(), f.b.use)
		if err != nil {
			t.Fatal(err)
		}
		busy = append(busy, inst)
	}
	h.clk.Advance(time.Hour)
	h.e.setCap(DefaultMemoryBytes)
	h.e.Trim(t.Context(), true)
	want := len(busy) + idleTarget(len(busy))
	if got := instances(f.pool); got != want {
		t.Errorf("instances after the trim = %d, want the %d busy ones and %d idle", got, len(busy), want-len(busy))
	}
	h.e.setCap(nodeCap)
	f.pool.fill(t.Context())
	if got := instances(f.pool); got != want {
		t.Errorf("instances once the pool manager ran = %d, want still %d", got, want)
	}
	for _, inst := range busy {
		if inst.mod.IsClosed() {
			t.Error("the trim closed an instance that served a call")
		}
		f.pool.release(t.Context(), inst)
	}
}

// TestSharedPool: Policies of equal digest, config and limits share a
// pool; another config gets its own.
func TestSharedPool(t *testing.T) {
	h := newHarness(t)
	bin := continueGuest()
	a := headersPlugin(bin)
	a.name, a.policy, a.config = "p", "a", map[string]any{"x": "1"}
	b := headersPlugin(bin)
	b.name, b.policy, b.config = "p", "b", map[string]any{"x": "1"}
	c := headersPlugin(bin)
	c.name, c.policy, c.config = "p", "c", map[string]any{"x": "2"}
	bundle := h.bundleOf(a, b, c)
	fa := h.mustBuild(bundle, "a", buildOpts{})
	fb := h.mustBuild(bundle, "b", buildOpts{})
	fc := h.mustBuild(bundle, "c", buildOpts{})
	if fa.pool != fb.pool {
		t.Error("equal configs got two pools")
	}
	if fa.pool == fc.pool {
		t.Error("different configs share a pool")
	}
	if h.src.fetches != 1 {
		t.Errorf("fetches = %d, want 1 per digest", h.src.fetches)
	}
}

// TestHotSwap: a Filter carried over keeps its pool; a replacement pool
// warms to its predecessor's peak, and the predecessor trims to its busy
// instances; closing the last Filter closes the pool and releases the
// digest's code.
func TestHotSwap(t *testing.T) {
	h := newHarness(t)
	v1 := headersPlugin(continueGuest())
	f1 := h.one(v1, buildOpts{})
	old := f1.pool
	hold(t, old, 6)
	h.peaked(old, 3)
	var busy []*instance
	for range 2 {
		inst, err := old.acquire(t.Context(), f1.b.use)
		if err != nil {
			t.Fatal(err)
		}
		busy = append(busy, inst)
	}
	v2 := headersPlugin(simple(nil, nil, func(*ht.Guest) [][]byte { return [][]byte{ht.I32Const(0), ht.Op(ht.OpNop)} }))
	f2 := h.one(v2, buildOpts{})
	if f2.pool == old {
		t.Fatal("a new digest reused the old pool")
	}
	if got := len(f2.pool.idle); got < 3+idleTarget(3) {
		t.Errorf("replacement pool warmed %d instances, want the predecessor's peak 3 plus %d", got, idleTarget(3))
	}
	if got := instances(old); got != len(busy) {
		t.Errorf("the old pool holds %d instances after the swap, want the %d busy ones", got, len(busy))
	}
	for _, inst := range busy {
		if inst.mod.IsClosed() {
			t.Error("the swap closed an instance that served a call")
		}
		old.release(t.Context(), inst)
	}
	if code := h.e.code; code != f1.pool.d.accounted+f2.pool.d.accounted {
		t.Errorf("accounted code = %d, want both digests'", code)
	}
	_ = f1.Close()
	if !old.closed {
		t.Error("the old pool stayed open after its last Filter closed")
	}
	if code := h.e.code; code != f2.pool.d.accounted {
		t.Errorf("accounted code after retire = %d, want the new digest's alone", code)
	}
}

// serve has n instances of the pool of f serve calls of its Policy at once.
func serve(t *testing.T, f *Filter, n int) {
	t.Helper()
	hold(t, f.pool, max(n, instances(f.pool)))
	var busy []*instance
	for range n {
		inst, err := f.pool.acquire(t.Context(), f.b.use)
		if err != nil {
			t.Fatal(err)
		}
		busy = append(busy, inst)
	}
	for _, inst := range busy {
		f.pool.release(t.Context(), inst)
	}
}

// TestSwapPeaks: a pool that takes the place of others warms to what the calls of its
// Policies had busy there at once within the last minute, whatever it is of the Plugin or
// of the Policy that has changed, and an older pool gives its idle instances back once
// none of its Policies has it any more.
func TestSwapPeaks(t *testing.T) {
	// version returns the Plugin of the Policy in version n of its artifact.
	version := func(policy string, n int) pluginOpts {
		p := headersPlugin(simple(nil, nil, func(*ht.Guest) [][]byte {
			code := [][]byte{ht.I32Const(0)}
			for range n {
				code = append(code, ht.Op(ht.OpNop))
			}
			return code
		}))
		p.name, p.policy, p.config = "p", policy, map[string]any{"x": "1"}
		return p
	}
	with := func(p pluginOpts, config string) pluginOpts {
		p.config = map[string]any{"x": config}
		return p
	}
	filled := func(n int) int { return n + idleTarget(n) }

	for _, tc := range []struct {
		name   string
		change func(p *pluginOpts)
	}{
		{"the artifact", func(p *pluginOpts) { p.bin = version("a", 2).bin }},
		{"config alone", func(p *pluginOpts) { *p = with(*p, "2") }},
		{"limits.memoryBytes", func(p *pluginOpts) { p.memBytes = DefaultMemoryBytes / 2 }},
		{"limits.timeout", func(p *pluginOpts) { p.timeout = 2 * DefaultTimeout }},
		{"the Plugin that the Policy names", func(p *pluginOpts) { p.name, p.bin = "other", version("a", 3).bin }},
	} {
		t.Run("a change of "+tc.name, func(t *testing.T) {
			h := newHarness(t)
			p := version("a", 1)
			old := h.one(p, buildOpts{})
			serve(t, old, 6)
			h.clk.Advance(59 * time.Second)
			tc.change(&p)
			next := h.one(p, buildOpts{})
			if next.pool == old.pool {
				t.Fatal("the changed Policy has the pool that it had")
			}
			if got, want := instances(next.pool), filled(6); got != want {
				t.Errorf("the new pool has %d instances, want %d", got, want)
			}
			if got := instances(old.pool); got != 1 {
				t.Errorf("the old pool keeps %d instances, want 1", got)
			}
		})
	}

	t.Run("a peak a minute ago", func(t *testing.T) {
		h := newHarness(t)
		serve(t, h.one(version("a", 1), buildOpts{}), 6)
		h.clk.Advance(time.Minute)
		if got := instances(h.one(with(version("a", 1), "2"), buildOpts{}).pool); got != 1 {
			t.Errorf("the new pool has %d instances, want 1", got)
		}
	})

	t.Run("a second change within the minute", func(t *testing.T) {
		h := newHarness(t)
		serve(t, h.one(version("a", 1), buildOpts{}), 6)
		second := h.one(with(version("a", 1), "2"), buildOpts{})
		h.clk.Advance(30 * time.Second)
		serve(t, second, 2)
		third := h.one(with(version("a", 1), "3"), buildOpts{})
		if got, want := instances(third.pool), filled(6); got != want {
			t.Errorf("the third pool has %d instances, want %d for the calls of the first one", got, want)
		}
		if got := instances(second.pool); got != 1 {
			t.Errorf("the second pool keeps %d instances, want 1", got)
		}
	})

	t.Run("one of two Policies leaves their pool", func(t *testing.T) {
		h := newHarness(t)
		a, b := version("a", 1), version("b", 1)
		both := h.bundleOf(a, b)
		fa, fb := h.mustBuild(both, "a", buildOpts{}), h.mustBuild(both, "b", buildOpts{})
		if fa.pool != fb.pool {
			t.Fatal("two Policies of one configuration have two pools")
		}
		serve(t, fa, 2)
		h.clk.Advance(time.Second)
		serve(t, fb, 6)
		before := instances(fa.pool)
		after := h.bundleOf(with(a, "2"), b)
		next := h.mustBuild(after, "a", buildOpts{})
		if got, want := instances(next.pool), filled(2); got != want {
			t.Errorf("the pool of the one that leaves has %d instances, want %d for its own calls", got, want)
		}
		if got := instances(fa.pool); got != before {
			t.Errorf("the pool of the one that stays has %d instances, want still %d", got, before)
		}
		if again := h.mustBuild(after, "b", buildOpts{}); again.pool != fb.pool || instances(again.pool) != before {
			t.Errorf("the one that stays has another pool, or %d instances instead of %d", instances(again.pool), before)
		}
		// The other one leaves too, for the pool of the first.
		last := h.mustBuild(h.bundleOf(with(a, "2"), with(b, "2")), "b", buildOpts{})
		if last.pool != next.pool {
			t.Fatal("two Policies of one configuration have two pools")
		}
		if got, want := instances(last.pool), filled(6); got != want {
			t.Errorf("their new pool has %d instances, want %d: they were busy in different seconds", got, want)
		}
		if got := instances(fb.pool); got != 1 {
			t.Errorf("the pool that both have left keeps %d instances, want 1", got)
		}
	})

	t.Run("two Policies at once", func(t *testing.T) {
		h := newHarness(t)
		both := h.bundleOf(version("a", 1), version("b", 1))
		fa, fb := h.mustBuild(both, "a", buildOpts{}), h.mustBuild(both, "b", buildOpts{})
		serve(t, fa, 3)
		serve(t, fb, 4)
		both = h.bundleOf(version("a", 2), version("b", 2))
		na := h.mustBuild(both, "a", buildOpts{})
		if got := instances(fa.pool); got == 1 {
			t.Error("the old pool gives its instances back while a Policy still has it")
		}
		if nb := h.mustBuild(both, "b", buildOpts{}); nb.pool != na.pool {
			t.Fatal("two Policies of one configuration have two pools")
		}
		if got, want := instances(na.pool), filled(7); got != want {
			t.Errorf("the new pool has %d instances, want %d", got, want)
		}
		if got := instances(fa.pool); got != 1 {
			t.Errorf("the old pool keeps %d instances, want 1", got)
		}
	})

	t.Run("a pool that serves another Policy", func(t *testing.T) {
		h := newHarness(t)
		a, b := version("a", 1), with(version("b", 1), "2")
		bundle := h.bundleOf(a, b)
		fa, fb := h.mustBuild(bundle, "a", buildOpts{}), h.mustBuild(bundle, "b", buildOpts{})
		serve(t, fa, 6)
		serve(t, fb, 1)
		next := h.mustBuild(h.bundleOf(with(a, "2"), b), "a", buildOpts{})
		if next.pool != fb.pool {
			t.Fatal("two Policies of one configuration have two pools")
		}
		if got, want := instances(next.pool), filled(7); got != want {
			t.Errorf("the pool has %d instances, want %d for both", got, want)
		}
		if got := instances(fa.pool); got != 1 {
			t.Errorf("the old pool keeps %d instances, want 1", got)
		}
	})

	t.Run("a change back while the old pool gives its instances back", func(t *testing.T) {
		h := newHarness(t)
		first := h.one(version("a", 1), buildOpts{})
		serve(t, first, 3)
		h.one(with(version("a", 1), "2"), buildOpts{})
		hold(t, first.pool, filled(3)) // As if that had not given them back yet.
		inst := h.e.takeIdle(first.pool)
		if inst == nil {
			t.Fatal("the old pool gives no instance back")
		}
		again := h.one(version("a", 1), buildOpts{})
		if again.pool != first.pool {
			t.Fatal("the configuration that comes back has another pool")
		}
		inst.close(t.Context())
		h.e.unreserve(first.pool.memBytes)
		h.e.trimReplaced(t.Context(), first.pool)
		if got, want := instances(again.pool), filled(3); got != want || len(again.pool.idle) != want {
			t.Errorf("the pool has %d instances, %d of them idle, want %d that are", got, len(again.pool.idle), want)
		}
	})

	t.Run("a filter of the proxy-wasm ABI before it", func(t *testing.T) {
		h := newHarness(t)
		p := routePlugin(ht.NewFilter(newest), 8)
		old := h.filter(p, buildOpts{})
		old.pool.mu.Lock()
		old.pool.peaks.note(h.clk.Now(), 3, 5) // 3 calls at once, of 5 requests
		old.pool.mu.Unlock()
		q := version(p.policy, 1)
		q.name = p.name
		if got, want := instances(h.one(q, buildOpts{}).pool), filled(3); got != want {
			t.Errorf("the pool has %d instances, want %d, one for each call", got, want)
		}
	})

	t.Run("a filter of the proxy-wasm ABI after it", func(t *testing.T) {
		h := newHarness(t)
		p := routePlugin(ht.NewFilter(newest), 8)
		q := version(p.policy, 1)
		q.name = p.name
		old := h.one(q, buildOpts{})
		serve(t, old, 3)
		kept := instances(old.pool)
		next := h.filter(p, buildOpts{})
		if got, want := len(inService(next)), filled(3); got != want {
			t.Errorf("the pool has %d instances, want %d", got, want)
		}
		if got := instances(old.pool); got != kept {
			t.Errorf("the old pool keeps %d instances before the new one serves, want %d", got, kept)
		}
		begun(t, next)
		eventually(t, "the old pool has given its idle instances back", func() bool { return instances(old.pool) == 1 })
	})
}

// TestGrowRefused: when the pool that a Policy changes to cannot make an instance for its
// calls, the Revision is refused, and the pool serves on for the Policies that have it.
func TestGrowRefused(t *testing.T) {
	rand := &failingRand{}
	h := newHarnessWith(t, func(o *Options) { o.Rand = rand })
	g := ht.NewGuest("random_bytes")
	g.Configure(ht.Check(g.Call("random_bytes", ht.I32Const(int32(ht.Scratch)), ht.I32Const(8)), 8), ht.I32Const(0))
	g.Phase("rz_on_request_headers", nil, ht.I32Const(0))
	a := headersPlugin(g.Encode(), v1alpha1.CapabilityRandomRead)
	a.name, a.policy, a.config = "p", "a", map[string]any{"x": "1"}
	b := a
	b.policy, b.config = "b", map[string]any{"x": "2"}
	bundle := h.bundleOf(a, b)
	fa, fb := h.mustBuild(bundle, "a", buildOpts{}), h.mustBuild(bundle, "b", buildOpts{})
	serve(t, fa, 6)
	waitIdle(t, fb.pool)
	had, before := instances(fa.pool), instances(fb.pool)
	a.config = b.config
	rand.fails.Store(true)
	_, err := h.build(h.bundleOf(a, b), "a", buildOpts{})
	wantCode(t, err, CodeConfigRejected)
	if got := instances(fb.pool); got != before {
		t.Errorf("the pool has %d instances after that, want still %d", got, before)
	}
	if got := instances(fa.pool); got != had {
		t.Errorf("the pool of the Policy has %d instances after that, want still %d", got, had)
	}
	if fb.pool.builtFor("a") != 0 {
		t.Error("the refused Build still holds the pool")
	}
	rand.fails.Store(false)
	if r := handle(fb, phase.OnRequestHeaders, exchange(nil)); r.Outcome != filter.Continue {
		t.Errorf("Handle after that = %+v, want Continue", r)
	}
}

// failingRand is a host random source whose reads fail as long as fails is set.
type failingRand struct{ fails atomic.Bool }

func (r *failingRand) Read(p []byte) (int, error) {
	if r.fails.Load() {
		return 0, errors.New("no random bytes")
	}
	return zeroReader{}.Read(p)
}

// gatedRand is a host random source whose reads wait at a gate once it is
// shut.
type gatedRand struct {
	shut          atomic.Bool
	reached, open chan struct{}
}

func (g *gatedRand) Read(p []byte) (int, error) {
	if g.shut.Load() {
		g.reached <- struct{}{}
		<-g.open
	}
	return zeroReader{}.Read(p)
}

// TestReleaseDuringAFill: a pool whose last Filter closes while the pool
// manager makes an instance for it leaves the digest's runtime open until
// that ended, which then closes the instance and the runtime and is no
// failure.
func TestReleaseDuringAFill(t *testing.T) {
	gate := &gatedRand{reached: make(chan struct{}), open: make(chan struct{})}
	h := newHarnessWith(t, func(o *Options) { o.Rand = gate })
	g := ht.NewGuest("random_bytes")
	g.Configure(ht.Check(g.Call("random_bytes", ht.I32Const(int32(ht.Scratch)), ht.I32Const(8)), 8), ht.I32Const(0))
	g.Phase("rz_on_request_headers", nil, ht.I32Const(0))
	f := h.one(headersPlugin(g.Encode(), v1alpha1.CapabilityRandomRead), buildOpts{})
	waitIdle(t, f.pool)
	d := f.pool.d

	gate.shut.Store(true)
	drainIdle(f.pool)
	<-gate.reached // the refill runs rz_configure
	if err := f.Close(); err != nil {
		t.Fatal(err)
	}
	if d.rt == nil {
		t.Error("the runtime closed under a fill")
	}
	if h.e.code != d.accounted {
		t.Errorf("accounted code = %d during the fill, want the digest's %d", h.e.code, d.accounted)
	}
	gate.shut.Store(false)
	close(gate.open)
	h.waitNothingLeft()
	if n := h.rec("pol").failureCount(CodeBackground); n != 0 || strings.Contains(h.logs.String(), "plugin instantiation failed") {
		t.Errorf("the fill counted %d failures:\n%s", n, h.logs.String())
	}
}

// eventually waits until ok, for what another goroutine does.
func eventually(t *testing.T, what string, ok func() bool) {
	t.Helper()
	for deadline := time.After(10 * time.Second); !ok(); {
		select {
		case <-deadline:
			t.Fatalf("waited too long until %s", what)
		case <-time.After(time.Millisecond):
		}
	}
}

// left returns the accounted code and memory the Engine holds and how many
// digests it has loaded.
func (h *harness) left() (bytes int64, digests int) {
	h.e.mu.Lock()
	defer h.e.mu.Unlock()
	return h.e.code + h.e.reserved, len(h.e.digests)
}

// waitNothingLeft waits until the Engine holds neither memory nor a digest.
func (h *harness) waitNothingLeft() {
	h.t.Helper()
	eventually(h.t, "the Engine holds nothing", func() bool {
		bytes, digests := h.left()
		return bytes == 0 && digests == 0
	})
}

// TestReleaseDuringABuild: a Build holds the runtime it found, so the last
// Filter of an older snapshot may close before the new pool holds it: the
// runtime stays open, is neither fetched nor compiled again, and closes with
// the new Filter.
func TestReleaseDuringABuild(t *testing.T) {
	var old *Filter
	measured := 0
	h := newHarnessWith(t, func(o *Options) {
		o.Measure = func() (int64, bool) {
			// Each Build that makes a pool measures before it asks for the
			// runtime and once it has it: the last is the second Build's.
			if measured++; measured == 4 {
				if err := old.Close(); err != nil {
					t.Error(err)
				}
			}
			return 0, true
		}
	})
	p := headersPlugin(continueGuest())
	old = h.one(p, buildOpts{})
	waitIdle(t, old.pool)
	d := old.pool.d
	p.config = map[string]any{"another": "pool"}
	next := h.one(p, buildOpts{})
	if measured != 4 || !old.pool.closed {
		t.Fatalf("the Builds measured %d times and the old pool closed: %v", measured, old.pool.closed)
	}
	if next.pool.d != d || h.src.fetches != 1 {
		t.Errorf("the new pool runs the loaded digest: %v, after %d fetches, want one", next.pool.d == d, h.src.fetches)
	}
	if r := handle(next, phase.OnRequestHeaders, exchange(nil)); r.Outcome != filter.Continue {
		t.Errorf("Handle on the new pool = %+v, want Continue", r)
	}
	if h.e.code != d.accounted {
		t.Errorf("accounted code = %d, want the digest's %d once", h.e.code, d.accounted)
	}
	if err := next.Close(); err != nil {
		t.Fatal(err)
	}
	h.waitNothingLeft()
}

// TestRefusedBuildLetsGo: a Build that is refused once it loaded the artifact
// keeps neither the artifact nor a runtime, while one refused beside a live
// pool leaves that pool as it is.
func TestRefusedBuildLetsGo(t *testing.T) {
	h := newHarness(t)
	excess := headersPlugin(continueGuest("request_header_set"))
	excess.name, excess.policy = "p", "pol"
	_, err := h.build(h.bundleOf(excess), excess.policy, buildOpts{})
	wantCode(t, err, CodeCapability)
	if bytes, digests := h.left(); bytes != 0 || digests != 0 {
		t.Errorf("a refused Build leaves %d bytes of %d digests", bytes, digests)
	}
	granted := excess
	granted.caps = []v1alpha1.Capability{v1alpha1.CapabilityRequestHeadersWrite}
	live := h.one(granted, buildOpts{})
	_, err = h.build(h.bundleOf(excess), excess.policy, buildOpts{previous: live})
	wantCode(t, err, CodeCapability)
	if r := handle(live, phase.OnRequestHeaders, exchange(nil)); r.Outcome != filter.Continue {
		t.Errorf("Handle on the live pool after the refusal = %+v, want Continue", r)
	}
	if err := live.Close(); err != nil {
		t.Fatal(err)
	}
	h.waitNothingLeft()
}

// TestAbandonedCompile: a compile past the cold compilation limit is given up
// after its retries as a transient failure. One may run on beside the next,
// and another keeps the compile slot until it ended. Each holds the digest
// meanwhile, whose cache it compiles into, and the next Build then loads and
// compiles the artifact anew.
func TestAbandonedCompile(t *testing.T) {
	gate := make(compileGate)
	h := newHarnessWith(t, func(o *Options) { o.compileIn = gate.compile })
	p := headersPlugin(continueGuest())
	p.name, p.policy = "p", "pol"
	b := h.bundleOf(p)
	failed := make(chan error, 1)
	go func() {
		_, err := h.build(b, p.policy, buildOpts{})
		failed <- err
	}()
	first := gate.giveUp(t, h.clk)
	close(gate.giveUp(t, h.clk).open) // It keeps the slot, so the third waits for its end.
	third := gate.giveUp(t, h.clk)
	err := <-failed
	wantCode(t, err, CodeCompile)
	if !IsTransient(err) || !errors.Is(err, errCompileDeadline) {
		t.Errorf("Build = %v, want a transient failure for the cold compilation limit", err)
	}
	h.e.mu.Lock()
	abandoned := h.e.abandoned
	h.e.mu.Unlock()
	if slots := len(h.e.compile); abandoned != 1 || slots != 1 {
		t.Errorf("%d compiles run on abandoned and %d in the slot, want one each", abandoned, slots)
	}
	if _, digests := h.left(); digests != 1 {
		t.Errorf("%d digests are held while compiles of one run, want 1", digests)
	}
	close(first.open)
	close(third.open)
	h.waitNothingLeft()

	go func() { close((<-gate).open) }()
	f := h.mustBuild(b, p.policy, buildOpts{})
	if r := handle(f, phase.OnRequestHeaders, exchange(nil)); r.Outcome != filter.Continue || h.src.fetches != 2 {
		t.Errorf("Handle after the next Build = %+v with %d fetches, want Continue with 2", r, h.src.fetches)
	}
}

// TestStopWhileAPluginCompiles: an Engine that stops while an activation
// compiles a Plugin leaves the cache open until the compile ended in it, which
// nobody waits for once the activation is canceled.
func TestStopWhileAPluginCompiles(t *testing.T) {
	gate := make(compileGate)
	h := newHarnessWith(t, func(o *Options) { o.compileIn = gate.compile })
	p := headersPlugin(continueGuest())
	p.name, p.policy = "p", "pol"
	ctx, cancel := context.WithCancel(t.Context())
	failed := make(chan error, 1)
	go func() {
		_, err := h.buildIn(ctx, h.bundleOf(p), p.policy, buildOpts{})
		failed <- err
	}()
	c := <-gate
	h.e.closeAll(t.Context())
	cancel()
	if err := <-failed; !errors.Is(err, context.Canceled) {
		t.Errorf("Build = %v, want context.Canceled", err)
	}
	close(c.open)
	<-c.ended
	h.waitNothingLeft()
}

// TestStopBeforeTheFiltersClose: an Engine that stops closes the pools of
// Filters still open, and their runtimes with them, once: the Filters may
// close after that.
func TestStopBeforeTheFiltersClose(t *testing.T) {
	h := newHarness(t)
	f := h.one(headersPlugin(continueGuest()), buildOpts{})
	waitIdle(t, f.pool)
	h.e.closeAll(t.Context())
	h.waitNothingLeft()
	if err := f.Close(); err != nil {
		t.Fatal(err)
	}
	h.e.mu.Lock()
	defer h.e.mu.Unlock()
	if refs := f.pool.d.refs; refs != 0 || h.e.code != 0 {
		t.Errorf("after the stop and the Close the digest has %d holds and the Engine %d bytes of code, want none", refs, h.e.code)
	}
}

// TestParallelBuildsShareAPool: Policies of equal digest, config and limits
// share one pool though they are built at the same time, as the Filters of a
// snapshot are.
func TestParallelBuildsShareAPool(t *testing.T) {
	for _, test := range []struct {
		name string
		// late is set where the second Build asks for the runtime once the first
		// has it. Else both ask at once, and either may compile.
		late bool
	}{
		{"both ask for the runtime at once", false},
		{"the second finds the runtime of the first", true},
	} {
		t.Run(test.name, func(t *testing.T) {
			gate, measures := make(compileGate), make(chan chan struct{})
			h := newHarnessWith(t, func(o *Options) {
				o.compileIn = gate.compile
				// A Build measures once it found no pool, before it asks for the
				// runtime, and again when it has it. Each time it waits for the test.
				o.Measure = func() (int64, bool) {
					held := make(chan struct{})
					measures <- held
					<-held
					return 0, true
				}
			})
			p := headersPlugin(continueGuest())
			p.name = "p"
			built := make(chan *Filter)
			for _, policy := range []string{"one", "two"} {
				p.policy = policy
				b := h.bundleOf(p)
				go func() {
					f, err := h.build(b, policy, buildOpts{})
					if err != nil {
						t.Error(err)
					}
					built <- f
				}()
			}
			first, second := <-measures, <-measures // Neither found a pool.
			close(first)
			waits := test.late
			if !waits {
				close(second)
			}
			var filters []*Filter
			compiles := 0
			for len(filters) < 2 {
				select {
				case c := <-gate:
					compiles++
					close(c.open)
				case held := <-measures:
					if waits {
						waits = false
						close(second)
					}
					close(held)
				case f := <-built:
					filters = append(filters, f)
				}
			}
			if test.late && compiles != 1 {
				t.Errorf("the Builds compiled %d times, want once", compiles)
			}
			one, two := filters[0], filters[1]
			if one == nil || two == nil {
				t.FailNow()
			}
			if one.pool != two.pool || len(h.e.pools) != 1 {
				t.Errorf("the Filters share a pool: %v, among %d pools, want one", one.pool == two.pool, len(h.e.pools))
			}
			for i, f := range filters {
				if r := handle(f, phase.OnRequestHeaders, exchange(nil)); r.Outcome != filter.Continue {
					t.Errorf("Handle of Filter %d = %+v, want Continue", i, r)
				}
				if err := f.Close(); err != nil {
					t.Fatal(err)
				}
			}
			h.waitNothingLeft()
		})
	}
}

// TestInstanceComesBackToAClosingPool: an instance whose call ends while its
// pool closes is destroyed, so its memory is no longer reserved.
func TestInstanceComesBackToAClosingPool(t *testing.T) {
	h := newHarness(t)
	f := h.one(headersPlugin(continueGuest()), buildOpts{})
	p := f.pool
	inst, err := p.acquire(t.Context(), f.b.use)
	if err != nil {
		t.Fatal(err)
	}
	p.compute <- struct{}{} // The release waits for a free place, past its accounting.
	released := make(chan struct{})
	go func() {
		p.release(context.Background(), inst)
		close(released)
	}()
	eventually(t, "the call is over", func() bool {
		p.mu.Lock()
		defer p.mu.Unlock()
		return p.busy == 0
	})
	if err := f.Close(); err != nil {
		t.Fatal(err)
	}
	<-p.compute
	<-released
	h.waitNothingLeft()
}

// TestUnavailableArtifact: a fetch failure fails the Build with
// RZ-CFG-028; without a source it is transient.
func TestUnavailableArtifact(t *testing.T) {
	h := newHarness(t)
	h.e.source = nil
	_, err := h.build(h.bundleOf(pluginOpts{name: "p", policy: "pol", bin: continueGuest(), phases: []v1alpha1.Phase{v1alpha1.PhaseOnRequestHeaders}}), "pol", buildOpts{})
	wantCode(t, err, CodeArtifact)
	if !IsTransient(err) {
		t.Error("an unavailable artifact is deterministic, want transient")
	}
}

// TestCompilerMissing: on a platform without wazero's compiler the Node
// reports plugin_compiler_missing from its start and refuses a Revision
// with a Plugin, as a failure of its own and not of the Revision; with the
// compiler it reports nothing.
func TestCompilerMissing(t *testing.T) {
	if newHarness(t).status.raised(catalog.ReasonPluginCompilerMissing) {
		t.Error("plugin_compiler_missing raised on a platform with the compiler")
	}
	h := newHarnessWith(t, func(o *Options) { o.compiler = func() bool { return false } })
	if !h.status.raised(catalog.ReasonPluginCompilerMissing) {
		t.Error("plugin_compiler_missing not raised without the compiler")
	}
	_, err := h.build(h.bundleOf(pluginOpts{name: "p", policy: "pol", bin: continueGuest(), phases: []v1alpha1.Phase{v1alpha1.PhaseOnRequestHeaders}}), "pol", buildOpts{})
	wantCode(t, err, CodeArtifact)
	if !IsTransient(err) {
		t.Error("a missing compiler is the Revision's fault, want transient")
	}
	if h.src.fetches != 0 {
		t.Errorf("fetches = %d, want none for a Plugin that cannot run", h.src.fetches)
	}
	// An Engine without a status, as the CLI runs it, reports nowhere.
	_ = NewEngine(Options{Clock: h.clk, compiler: func() bool { return false }})
}

// trustSource is a memSource whose trust policy can change.
type trustSource struct {
	*memSource
	refusal error
	asked   []string
}

func (s *trustSource) Trusted(_ context.Context, image string, _ revision.Digest) error {
	s.asked = append(s.asked, image)
	return s.refusal
}

// TestTrustPolicyChange: a Plugin some live snapshot already loaded must
// pass the trust policy in force at the next activation, so a publisher it
// no longer trusts is refused with RZ-CFG-033 while the live pool keeps
// serving, and a registry that does not answer the question is transient.
func TestTrustPolicyChange(t *testing.T) {
	h := newHarness(t)
	src := &trustSource{memSource: h.src}
	h.e.source = src
	o := headersPlugin(continueGuest())
	o.name, o.policy = "p", "pol"
	live := h.one(o, buildOpts{})
	if len(src.asked) != 0 {
		t.Fatalf("a first load asked about trust %v; Fetch verified it", src.asked)
	}
	bundle := h.bundleOf(o)
	again, err := h.build(bundle, o.policy, buildOpts{previous: live})
	if err != nil || len(src.asked) != 1 || !strings.Contains(src.asked[0], "@sha256:") {
		t.Fatalf("a trusted Plugin's next activation = %v, asked about %v", err, src.asked)
	}
	_ = again.Close()

	src.refusal = errcode.Wrap("RZ-CFG-033", errors.New("no valid signature"))
	_, err = h.build(bundle, o.policy, buildOpts{previous: live})
	wantCode(t, err, "RZ-CFG-033")
	if IsTransient(err) || !strings.Contains(err.Error(), "plugin ") {
		t.Errorf("Build = %v, want a deterministic refusal naming the Plugin", err)
	}
	src.refusal = errors.New("connection refused")
	_, err = h.build(bundle, o.policy, buildOpts{previous: live})
	wantCode(t, err, CodeArtifact)
	if !IsTransient(err) {
		t.Errorf("Build = %v, want a transient failure", err)
	}
	if live.pool.closed || h.src.fetches != 1 {
		t.Errorf("the live pool closed = %v, fetches = %d", live.pool.closed, h.src.fetches)
	}
}

// TestConfigRejected: rz_configure refusing the config fails activation
// deterministically with RZ-CFG-051.
func TestConfigRejected(t *testing.T) {
	h := newHarness(t)
	g := ht.NewGuest()
	g.Configure(ht.I32Const(1))
	g.Phase("rz_on_request_headers", nil, ht.I32Const(0))
	_, err := h.build(h.bundleOf(pluginOpts{name: "p", policy: "pol", bin: g.Encode(), phases: []v1alpha1.Phase{v1alpha1.PhaseOnRequestHeaders}}), "pol", buildOpts{})
	wantCode(t, err, CodeConfigRejected)
	if IsTransient(err) {
		t.Error("a config rejection is transient, want deterministic")
	}
}

// TestConfigureMayCallOnlyLogClockRandomCrypto: a Host Function outside
// rz_configure's subset makes the configure fail.
func TestConfigureMayCallOnlyLogClockRandomCrypto(t *testing.T) {
	h := newHarness(t)
	g := ht.NewGuest("request_header_get", "clock_now")
	g.Configure(
		ht.Check(g.Call("clock_now", ht.I32Const(int32(ht.Scratch))), 0),
		g.Call("request_header_get", g.Str("a"), ht.I32Const(int32(ht.Scratch)), ht.I32Const(4)), ht.Op(ht.OpDrop),
		ht.I32Const(0))
	g.Phase("rz_on_request_headers", nil, ht.I32Const(0))
	p := headersPlugin(g.Encode(), v1alpha1.CapabilityRequestHeadersRead, v1alpha1.CapabilityClockRead)
	p.name, p.policy = "p", "pol"
	_, err := h.build(h.bundleOf(p), "pol", buildOpts{})
	wantCode(t, err, CodeConfigRejected)
}

// TestInstantiateDeadline: a start function past the 100 ms instantiate
// limit is a transient configure failure.
func TestInstantiateDeadline(t *testing.T) {
	h := newHarness(t)
	g := ht.NewGuest()
	spin := g.Func(ht.Sig(nil), nil, ht.Loop(ht.BlockEmpty), ht.Br(0), ht.End())
	g.M.Start(spin)
	g.Phase("rz_on_request_headers", nil, ht.I32Const(0))
	p := pluginOpts{name: "p", policy: "pol", bin: g.Encode(), phases: []v1alpha1.Phase{v1alpha1.PhaseOnRequestHeaders}}
	done := make(chan error, 1)
	go func() {
		_, err := h.build(h.bundleOf(p), "pol", buildOpts{})
		done <- err
	}()
	// The instantiate limit's timer, due at the fake time the build began,
	// arms once the compile ends.
	if err := h.clk.BlockUntilDue(t.Context(), h.clk.Now().Add(instantiateTimeout)); err != nil {
		t.Fatal(err)
	}
	h.clk.Advance(instantiateTimeout)
	err := <-done
	wantCode(t, err, CodeConfigRejected)
	if !IsTransient(err) {
		t.Error("an instantiate timeout is deterministic, want transient")
	}
}

// TestInitializeRunsFirst: a WASI reactor's _initialize runs once after
// instantiation, before rz_abi_version and rz_configure, so a guest whose
// configure depends on its initialization activates; one that would fail
// without it proves the call.
func TestInitializeRunsFirst(t *testing.T) {
	h := newHarness(t)
	g := ht.NewGuest()
	ready := g.M.Global(ht.I32, true, 0)
	init := g.Func(ht.Sig(nil), nil, ht.I32Const(1), ht.GlobalSet(ready))
	g.M.ExportFunc("_initialize", init)
	// rz_configure refuses unless _initialize ran.
	g.Configure(ht.GlobalGet(ready), ht.I32Const(1), ht.Op(ht.OpI32Ne))
	g.Phase("rz_on_request_headers", nil, ht.I32Const(0))
	if _, err := h.build(h.bundleOf(pluginOpts{name: "p", policy: "pol", bin: g.Encode(), phases: []v1alpha1.Phase{v1alpha1.PhaseOnRequestHeaders}}), "pol", buildOpts{}); err != nil {
		t.Fatalf("a reactor whose configure needs its initialization: %v", err)
	}
}

// TestInitializeMayCallOnlyLogClockRandomCrypto: _initialize runs with
// rz_configure's subset of Host Functions, so another one fails the
// activation as rz_configure's would.
func TestInitializeMayCallOnlyLogClockRandomCrypto(t *testing.T) {
	h := newHarness(t)
	g := ht.NewGuest("request_header_get")
	init := g.Func(ht.Sig(nil), nil,
		g.Call("request_header_get", g.Str("a"), ht.I32Const(int32(ht.Scratch)), ht.I32Const(4)), ht.Op(ht.OpDrop))
	g.M.ExportFunc("_initialize", init)
	g.Phase("rz_on_request_headers", nil, ht.I32Const(0))
	p := headersPlugin(g.Encode(), v1alpha1.CapabilityRequestHeadersRead)
	p.name, p.policy = "p", "pol"
	_, err := h.build(h.bundleOf(p), "pol", buildOpts{})
	wantCode(t, err, CodeConfigRejected)
}

// TestEntryPoints: a WASI command, exporting _start, and an _initialize
// that takes or returns a value fail activation with RZ-CFG-028.
func TestEntryPoints(t *testing.T) {
	for name, export := range map[string]func(g *ht.Guest){
		"a command's _start": func(g *ht.Guest) { g.M.ExportFunc("_start", g.Func(ht.Sig(nil), nil)) },
		"an _initialize returning a value": func(g *ht.Guest) {
			g.M.ExportFunc("_initialize", g.Func(ht.Sig(nil, ht.I32), nil, ht.I32Const(0)))
		},
	} {
		g := ht.NewGuest()
		export(g)
		g.Phase("rz_on_request_headers", nil, ht.I32Const(0))
		_, err := checkArtifact(g.Encode(), headersSpec(), 256)
		if code, _ := errcode.CodeOf(err); code != CodeArtifact {
			t.Errorf("%s: checkArtifact = %v, want RZ-CFG-028", name, err)
		}
	}
}
