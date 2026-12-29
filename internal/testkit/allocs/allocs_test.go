// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package allocs

import (
	"errors"
	"math"
	"os"
	"os/exec"
	"runtime"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

// TestBytesIsExact checks the measure: a known number of small
// allocations is counted in full, one or many, also those in a span that
// has not left its P's cache.
func TestBytesIsExact(t *testing.T) {
	for _, n := range []uint64{1, 100, 10000} {
		keep := make([][]byte, n)
		got := Bytes(func() {
			for i := range keep {
				keep[i] = make([]byte, 64)
			}
		})
		runtime.KeepAlive(keep)
		if want := 64 * n; got != want {
			t.Errorf("Bytes(%d allocations of 64 bytes) = %d, want %d", n, got, want)
		}
	}
}

// TestBytesCountsOnlyF checks that the measure adds nothing of its own: a
// function that allocates nothing measures 0 and a tiny allocation measures
// its size class, each time.
func TestBytesCountsOnlyF(t *testing.T) {
	var keep []byte
	for range 100 {
		if got := Bytes(func() {}); got != 0 {
			t.Fatalf("Bytes(nothing) = %d, want 0", got)
		}
		if got := Bytes(func() { keep = make([]byte, 48) }); got != 48 {
			t.Fatalf("Bytes(one 48-byte allocation) = %d, want 48", got)
		}
	}
	runtime.KeepAlive(keep)
}

// TestBytesWhileCollecting checks that a collection adds nothing to what f
// allocates, one that began before f, for the 16 MiB allocated right before,
// or one that f brings about, whatever GOMAXPROCS is outside.
func TestBytesWhileCollecting(t *testing.T) {
	defer runtime.GOMAXPROCS(runtime.GOMAXPROCS(4 * runtime.NumCPU()))
	var keep []byte
	for range 10 {
		large := strings.Repeat("1", 16<<20)
		if got := Bytes(func() { keep = make([]byte, 48) }); got != 48 {
			t.Fatalf("Bytes(one 48-byte allocation after 16 MiB) = %d, want 48", got)
		}
		runtime.KeepAlive(large)
		const each = 1 << 20
		if got := Bytes(func() {
			for range 64 {
				keep = make([]byte, each)
			}
		}); got != 64*each {
			t.Fatalf("Bytes(64 MiB in pieces) = %d, want %d", got, 64*each)
		}
	}
	runtime.KeepAlive(keep)
}

// TestWaitingIsNotCounted checks that no measure has the record in it that a goroutine
// waits with, where the runtime has none left and allocates one. The same happens to
// whoever reads runtime.MemStats while a collection runs.
func TestWaitingIsNotCounted(t *testing.T) {
	defer runtime.GOMAXPROCS(runtime.GOMAXPROCS(1))
	for _, m := range measures() {
		ask, answer := make(chan struct{}), make(chan struct{})
		var asked sync.WaitGroup
		asked.Go(func() {
			<-ask
			answer <- struct{}{}
		})
		f := func() any {
			ask <- struct{}{}
			return <-answer
		}
		withoutRecords(func() {
			if got := m.of(f); got != 0 {
				t.Errorf("%s(a wait) = %d, want 0", m.name, got)
			}
		})
		asked.Wait()
	}
}

// measure is one of the ways to measure a function.
type measure struct {
	name string
	of   func(f func() any) int64
}

// measures returns all of them.
func measures() []measure {
	return []measure{
		{"Bytes", func(f func() any) int64 { return int64(Bytes(func() { f() })) }}, //nolint:gosec // G115: far below 2^63.
		{"Held", Held},
		{"Heap", func(f func() any) int64 {
			h := Watch()
			f()
			h.Compare(0)
			runtime.KeepAlive(f)
			return h.Over
		}},
	}
}

// TestTimersAreNotCounted checks that no measure has the list in it that the runtime
// allocates for its timers when the old one is full, however many there are. The
// scavenger sets one after a collection.
func TestTimersAreNotCounted(t *testing.T) {
	defer runtime.GOMAXPROCS(runtime.GOMAXPROCS(1))
	set := func() *time.Timer { return time.AfterFunc(math.MaxInt64, func() {}) }
	own := set()
	var others []*time.Timer
	for i, m := range measures() {
		// A list that is full doubles, so each of these ranges has one that is.
		for len(others) < 40<<i {
			own.Stop()
			// The runtime takes a timer that has stopped from the end of the list
			// when it adds another one.
			others = append(others, set())
			if got := m.of(func() any { own.Reset(math.MaxInt64); return nil }); got != 0 {
				t.Errorf("%s(a timer) = %d beside %d others, want 0", m.name, got, len(others))
			}
		}
	}
	for _, timer := range append(others, own) {
		timer.Stop()
	}
}

// TestGoroutinesAreNotCounted checks that no measure has the descriptors in it that the
// runtime allocates for goroutines where none is left of one that has ended.
func TestGoroutinesAreNotCounted(t *testing.T) {
	defer runtime.GOMAXPROCS(runtime.GOMAXPROCS(1))
	const few = 4
	for _, m := range measures() {
		end := make(chan struct{})
		var ended sync.WaitGroup
		work := func() {
			defer ended.Done()
			<-end
		}
		f := func() any {
			ended.Add(few)
			for range few {
				go work()
			}
			// They are all there before the first one ends.
			for range few {
				end <- struct{}{}
			}
			ended.Wait()
			return end
		}
		withoutRecords(func() {
			if got := m.of(f); got != 0 {
				t.Errorf("%s(%d goroutines) = %d, want 0", m.name, few, got)
			}
		})
	}
}

// TestMeasureInAMeasure checks that one measure around another counts nothing that the
// inner one does itself, whichever goroutine the scheduler lets go on first, and where
// one that began before has not ended yet.
func TestMeasureInAMeasure(t *testing.T) {
	defer runtime.GOMAXPROCS(runtime.GOMAXPROCS(1))
	end := make(chan struct{})
	var ended sync.WaitGroup
	late := func() {
		defer ended.Done()
		<-end
	}
	f := func() any {
		ended.Add(1)
		go late()
		Bytes(func() {})
		end <- struct{}{}
		ended.Wait()
		return end
	}
	for range 100 {
		withoutRecords(func() {
			if got := Held(f); got != 0 {
				t.Errorf("Held(a measure) = %d, want 0", got)
			}
		})
	}
}

// withoutRecords calls f while the runtime has no record left for a goroutine that waits,
// and no descriptor of one that has ended. A collection leaves the records in the list of
// a P, 128 at most, and many goroutines that wait at the same time take them all. They
// take the descriptors too, and there are enough of them once one starts for which the
// runtime allocates a new one.
func withoutRecords(f func()) {
	const waiters, descriptor = 1000, 400
	runtime.GC()
	var waiting, started atomic.Int64
	var all sync.WaitGroup
	end := make(chan struct{})
	start := func() {
		started.Add(1)
		all.Go(func() {
			waiting.Add(1)
			<-end
		})
	}
	for range waiters {
		start()
	}
	for took := uint64(0); took < descriptor; {
		var before, after runtime.MemStats
		runtime.ReadMemStats(&before)
		start()
		runtime.ReadMemStats(&after)
		took = after.TotalAlloc - before.TotalAlloc
	}
	for waiting.Load() < started.Load() {
		runtime.Gosched()
	}
	f()
	close(end)
	all.Wait()
}

// TestBytesBeforeAnyCollection checks that the mark worker of a process's first
// collection does not count as f's, in a process of its own that has had none.
func TestBytesBeforeAnyCollection(t *testing.T) {
	if os.Getenv("ALLOCS_FIRST") != "" {
		var m runtime.MemStats
		runtime.ReadMemStats(&m)
		if got := Bytes(runtime.GC); m.NumGC != 0 || got != 0 {
			t.Errorf("after %d collections, Bytes(a collection) = %d, want 0", m.NumGC, got)
		}
		return
	}
	self, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	cmd := exec.CommandContext(t.Context(), self, "-test.run=^"+t.Name()+"$") //nolint:gosec // G204: the test's own binary.
	cmd.Env = append(os.Environ(), "ALLOCS_FIRST=1", "GOGC=off")
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Errorf("%v\n%s", err, out)
	}
}

// TestHeld checks that what f returns is counted and nothing beside it: not what f
// allocated and dropped, not what it left in a pool, and not the threads that a
// collection has the runtime start for other Ps.
func TestHeld(t *testing.T) {
	// More than a slice may take on the stack.
	const large = 128 << 10
	defer runtime.GOMAXPROCS(runtime.GOMAXPROCS(4 * runtime.NumCPU()))
	var dropped []byte
	pool := sync.Pool{New: func() any { b := make([]byte, 4096); return &b }}
	for _, tc := range []struct {
		name string
		f    func() any
		want int64
	}{
		{"nothing", func() any { return nil }, 0},
		{"what it returns", func() any { return make([]byte, large) }, large + 24}, // and the slice in the interface
		{"what it dropped", func() any { dropped = make([]byte, large); dropped = nil; return nil }, 0},
		{"what a pool has", func() any { pool.Put(pool.Get()); return nil }, 0},
	} {
		for range 50 {
			if got := Held(tc.f); got != tc.want {
				t.Errorf("%s: Held = %d, want %d", tc.name, got, tc.want)
				break
			}
		}
	}
	runtime.KeepAlive(dropped)
	kept := make([]byte, large)
	if got := Held(func() any { kept = nil; return nil }); got != -large {
		t.Errorf("Held of a function that lets go of %d bytes = %d", large, got)
	}
	runtime.KeepAlive(kept)
}

// TestLeastMeasuresAtLeastOnce checks Least for n below 2.
func TestLeastMeasuresAtLeastOnce(t *testing.T) {
	calls := 0
	_ = Least(0, func() { calls++ })
	if calls != 1 {
		t.Errorf("Least(0) ran f %d times, want 1", calls)
	}
}

// TestLedger checks that a Ledger refuses what goes past its limit, takes
// nothing for that, and records the most that was reserved.
func TestLedger(t *testing.T) {
	full := errors.New("full")
	l := &Ledger{Limit: 100, Refusal: full}
	for _, step := range []struct {
		reserve, release int64
		err              error
		reserved, peak   int64
	}{
		{reserve: 60, reserved: 60, peak: 60},
		{reserve: 41, err: full, reserved: 60, peak: 60},
		{reserve: 40, reserved: 100, peak: 100},
		{release: 70, reserved: 30, peak: 100},
		{reserve: 1, reserved: 31, peak: 100},
	} {
		if step.release > 0 {
			l.Release(step.release)
		} else if err := l.Reserve(step.reserve); !errors.Is(err, step.err) {
			t.Errorf("Reserve(%d) = %v, want %v", step.reserve, err, step.err)
		}
		if l.Reserved != step.reserved || l.Peak != step.peak {
			t.Errorf("after %+v: reserved %d, peak %d", step, l.Reserved, l.Peak)
		}
	}
	if l.Calls != 4 {
		t.Errorf("Calls = %d, want 4", l.Calls)
	}
	if err := new(Ledger).Reserve(1 << 60); err != nil {
		t.Errorf("Reserve without a limit = %v", err)
	}
	l = &Ledger{After: 2, Refusal: full}
	for i, want := range []error{nil, nil, full, full} {
		if err := l.Reserve(1); !errors.Is(err, want) {
			t.Errorf("Reserve %d of a Ledger that serves two = %v, want %v", i+1, err, want)
		}
	}
	if l.Reserved != 2 {
		t.Errorf("reserved %d after two calls that were served, want 2", l.Reserved)
	}
}

// TestGauge checks that a Gauge records what is reserved, the most of it, and
// memory that was taken before it was reserved.
func TestGauge(t *testing.T) {
	const size = 1 << 20
	defer runtime.GOMAXPROCS(runtime.GOMAXPROCS(1))
	g := &Gauge[int]{}
	g.Heap = Watch()
	g.Add(0, size)
	taken := make([]byte, 2*size)
	g.Add(0, size)
	runtime.KeepAlive(taken)
	g.Add(1, -size)
	if g.Reserved != size || g.Peak != 2*size {
		t.Errorf("reserved %d with a peak of %d, want %d and %d", g.Reserved, g.Peak, size, 2*size)
	}
	if over := g.Heap.Over; over != size {
		t.Errorf("the heap was %d bytes above what was reserved, want %d", over, size)
	}
	if g.Set(3 * size); g.Reserved != 3*size || g.Peak != 3*size {
		t.Errorf("after Set: reserved %d with a peak of %d", g.Reserved, g.Peak)
	}
}

// TestHeap checks that a Heap finds memory that was taken before it was
// reserved, and none where it was reserved first.
func TestHeap(t *testing.T) {
	const size = 1 << 20
	defer runtime.GOMAXPROCS(runtime.GOMAXPROCS(1))
	for _, tc := range []struct {
		name     string
		first    int64
		wantOver int64
	}{
		{"reserved before", size, 0},
		{"reserved after", 0, size},
	} {
		l := &Ledger{}
		l.Heap = Watch()
		if err := l.Reserve(tc.first); err != nil {
			t.Fatal(err)
		}
		taken := make([]byte, size)
		_ = l.Reserve(size)
		runtime.KeepAlive(taken)
		if over := l.Heap.Over; over != tc.wantOver {
			t.Errorf("%s: the heap was %d bytes above what was reserved, want %d", tc.name, over, tc.wantOver)
		}
	}
}

// TestHeapOfOthers checks that a Heap does not count what another goroutine holds for a
// moment, as one of an earlier test does that ends meanwhile.
func TestHeapOfOthers(t *testing.T) {
	// More than a slice may take on the stack.
	const size = 128 << 10
	defer runtime.GOMAXPROCS(runtime.GOMAXPROCS(1))
	h := Watch()
	var others sync.WaitGroup
	took := make(chan struct{})
	others.Go(func() {
		held := make([]byte, size)
		close(took)
		time.Sleep(time.Millisecond)
		runtime.KeepAlive(held)
	})
	<-took
	h.Compare(0)
	others.Wait()
	// The goroutine and what the test starts it with are there still.
	if h.Over >= size/2 {
		t.Errorf("the heap was %d bytes above what was reserved, those of another goroutine", h.Over)
	}
}

// TestMeasure checks that a test finds what a budget passes over, since little is
// reserved for it or nothing: a Heap measures wherever it is asked to, and so does a
// Gauge, which counts from where it began to watch.
func TestMeasure(t *testing.T) {
	// More than a slice may take on the stack.
	const more = 128 << 10
	const size = 64 * more
	defer runtime.GOMAXPROCS(runtime.GOMAXPROCS(1))
	l, g := &Ledger{}, &Gauge[int]{}
	g.Add(0, more)
	l.Heap = Watch()
	if err := l.Reserve(size); err != nil {
		t.Fatal(err)
	}
	taken := make([]byte, size)
	_ = l.Reserve(more)
	beside := make([]byte, 2*more)
	if _ = l.Reserve(more); l.Heap.Over != 0 {
		t.Errorf("the heap was %d bytes above what was reserved, where no budget looks", l.Heap.Over)
	}
	if l.Heap.Measure(l.Reserved - more); l.Heap.Over != more {
		t.Errorf("the heap is %d bytes above what is reserved, want %d", l.Heap.Over, more)
	}
	runtime.KeepAlive(taken)
	runtime.KeepAlive(beside)
	g.Watch()
	g.Add(0, more)
	beside = make([]byte, 2*more)
	if g.Measure(); g.Heap.Over != more {
		t.Errorf("the heap is %d bytes above what a Gauge has seen since, want %d", g.Heap.Over, more)
	}
	runtime.KeepAlive(beside)
}
