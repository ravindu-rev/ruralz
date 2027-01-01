// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package stream_test

import (
	"math/rand/v2"
	"slices"
	"sync"
	"testing"
	"testing/synctest"
	"time"

	"github.com/ravindu-rev/ruralz/internal/clock"
	"github.com/ravindu-rev/ruralz/internal/gateway/stream"
	"github.com/ravindu-rev/ruralz/internal/goroutine/goroutinetest"
)

// Tests for what tells long-lived streams to go away
// (docs/architecture/03-data-plane.md "Why no in-flight request is dropped";
// docs/operations/02-zero-downtime-upgrades-and-hot-reload.md "Drain timeline
// defaults"). They run in a synctest bubble, whose clock clock.Real reads.

// member is a stream that remembers what it was told and when.
type member struct {
	stream.Entry
	mu   sync.Mutex
	told []stream.Reason
	at   time.Time
}

func (m *member) GoAway(r stream.Reason) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.told, m.at = append(m.told, r), time.Now()
}

// times returns how often m was told.
func (m *member) times() int {
	m.mu.Lock()
	defer m.mu.Unlock()
	return len(m.told)
}

// wants fails unless m was told exactly want.
func (m *member) wants(t *testing.T, name string, want ...stream.Reason) {
	t.Helper()
	synctest.Wait()
	m.mu.Lock()
	defer m.mu.Unlock()
	if !slices.Equal(m.told, want) {
		t.Errorf("%s was told %v, want %v", name, m.told, want)
	}
}

func registry() *stream.Registry { return stream.NewRegistry(clock.Real(), rand.NewPCG(1, 2)) }

// TestRegistryRetire: when a snapshot becomes closing, its streams are told
// at once, those that join it later too, whatever they are, and nobody else.
func TestRegistryRetire(t *testing.T) {
	r := registry()
	var old, active stream.Group
	var ends, stays, other, left, late member
	r.Enter(&ends.Entry, &old, &ends, false)
	r.Enter(&stays.Entry, &old, &stays, true)
	r.Enter(&other.Entry, &active, &other, false)
	r.Enter(&left.Entry, &old, &left, false)
	r.Leave(&left.Entry)
	r.Retire(&old)
	r.Retire(&old)
	r.Enter(&late.Entry, &old, &late, true)
	r.Leave(&ends.Entry)
	r.Leave(&left.Entry)
	for _, tt := range []struct {
		name string
		m    *member
		want []stream.Reason
	}{
		{"a stream of the snapshot", &ends, []stream.Reason{stream.Retired}},
		{"a stream that ends by itself", &stays, []stream.Reason{stream.Retired}},
		{"a stream that joins later", &late, []stream.Reason{stream.Retired}},
		{"a stream of another snapshot", &other, nil},
		{"a stream that was over", &left, nil},
	} {
		if !slices.Equal(tt.m.told, tt.want) {
			t.Errorf("%s was told %v, want %v", tt.name, tt.m.told, tt.want)
		}
	}
	// A stream may enter again once it left.
	r.Enter(&left.Entry, &active, &left, false)
	r.Retire(&active)
	if len(left.told) != 1 || len(other.told) != 1 {
		t.Errorf("told %v and %v", left.told, other.told)
	}
}

// TestRegistryDrain: a Drain tells every stream once, evenly over its jitter
// window, but for those that end by themselves; one that opens meanwhile is
// told within what is left of the window, and one that opens later at once.
func TestRegistryDrain(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		const (
			n      = 4000
			window = 10 * time.Second
		)
		r := registry()
		var g stream.Group
		streams := make([]member, n)
		for i := range streams {
			r.Enter(&streams[i].Entry, &g, &streams[i], false)
		}
		var stays, left member
		r.Enter(&stays.Entry, &g, &stays, true)
		r.Enter(&left.Entry, &g, &left, false)
		start := time.Now()
		r.Drain(window)
		r.Drain(time.Nanosecond)
		r.Leave(&left.Entry)
		time.Sleep(window / 2)
		var mid, midStays member
		r.Enter(&mid.Entry, &g, &mid, false)
		r.Enter(&midStays.Entry, &g, &midStays, true)
		time.Sleep(window)
		var late, lateStays member
		r.Enter(&late.Entry, &g, &late, false)
		r.Enter(&lateStays.Entry, &g, &lateStays, true)

		tenths := [10]int{}
		for i := range streams {
			streams[i].wants(t, "a stream", stream.Draining)
			after := streams[i].at.Sub(start)
			if after < 0 || after > window+window/64 {
				t.Fatalf("a stream was told %v after the start", after)
			}
			tenths[min(int(after*10/window), 9)]++
		}
		for i, k := range tenths {
			if k < n/10-n/50 || k > n/10+n/50 {
				t.Errorf("%d of %d streams were told in tenth %d of the window: %v", k, n, i, tenths)
			}
		}
		mid.wants(t, "a stream that opens in the window", stream.Draining)
		if after := mid.at.Sub(start); after < window/2 || after > window+window/64 {
			t.Errorf("a stream that opens in the window was told %v after the start", after)
		}
		late.wants(t, "a stream that opens after the window", stream.Draining)
		left.wants(t, "a stream that was over")
		for _, m := range []*member{&stays, &midStays, &lateStays} {
			m.wants(t, "a stream that ends by itself")
		}
		// Its snapshot may still close under a Drain.
		r.Retire(&g)
		stays.wants(t, "a stream that ends by itself", stream.Retired)
		late.wants(t, "a stream that was told before", stream.Draining)
	})
}

// TestRegistryDrainOfFew: a stream is told when its time comes, whoever else
// is open: one that enters with an earlier time does not wait for the others.
func TestRegistryDrainOfFew(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		r := registry()
		r.Drain(10 * time.Second)
		streams := make([]member, 50)
		for i := range streams {
			r.Enter(&streams[i].Entry, nil, &streams[i], false)
		}
		time.Sleep(5 * time.Second)
		told := 0
		for i := range streams {
			told += streams[i].times()
		}
		if told < 15 || told > 35 {
			t.Errorf("%d of 50 streams were told in half the window", told)
		}
		time.Sleep(6 * time.Second)
		for i := range streams {
			streams[i].wants(t, "a stream", stream.Draining)
		}
	})
}

// broken is a stream that panics when it is told to go away.
type broken struct{ stream.Entry }

func (*broken) GoAway(stream.Reason) { goroutinetest.Panic() }

// TestRegistryFault: a stream that panics when it is told to go away, by a snapshot
// that becomes closing or within the jitter window of a Drain, keeps no other from
// hearing of it. The panic is logged, and the Registry goes on.
func TestRegistryFault(t *testing.T) {
	for name, end := range map[string]func(*stream.Registry, *stream.Group){
		"a closing snapshot": func(r *stream.Registry, g *stream.Group) { r.Retire(g) },
		"a Drain":            func(r *stream.Registry, _ *stream.Group) { r.Drain(10 * time.Second) },
	} {
		t.Run(name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				r := registry()
				log, records := goroutinetest.NewLog()
				r.SetLogger(log)
				var g stream.Group
				var b broken
				var before, behind member
				r.Enter(&before.Entry, &g, &before, false)
				r.Enter(&b.Entry, &g, &b, false)
				r.Enter(&behind.Entry, &g, &behind, false)
				end(r, &g)
				time.Sleep(11 * time.Second)
				synctest.Wait()
				if before.times() != 1 || behind.times() != 1 {
					t.Errorf("the others were told %d and %d times, want once each", before.times(), behind.times())
				}
				records.Fault(t, "stream goodbye panic recovered")
				r.Leave(&b.Entry)
				r.Leave(&before.Entry)
			})
		})
	}
}

// TestRegistryRetry: the hint is a random time from 1 to 10 s in whole
// milliseconds.
func TestRegistryRetry(t *testing.T) {
	r := stream.NewRegistry(clock.Real(), nil)
	low, high := time.Hour, time.Duration(0)
	for range 10_000 {
		d := r.Retry()
		if d < time.Second || d > 10*time.Second || d%time.Millisecond != 0 {
			t.Fatalf("Retry = %v", d)
		}
		low, high = min(low, d), max(high, d)
	}
	if low > 1100*time.Millisecond || high < 9900*time.Millisecond {
		t.Errorf("hints from %v to %v", low, high)
	}
}

// TestRegistryConcurrency: streams come and go while snapshots close and the
// Node drains, and none is told after it left.
func TestRegistryConcurrency(t *testing.T) {
	r := registry()
	groups := make([]stream.Group, 4)
	var wg sync.WaitGroup
	for i := range 8 {
		wg.Go(func() {
			for k := range 500 {
				m := new(member)
				r.Enter(&m.Entry, &groups[(i+k)%len(groups)], m, k%2 == 0)
				r.Leave(&m.Entry)
				before := m.times()
				if _ = r.Retry(); before > 1 {
					t.Errorf("a stream was told %d times", before)
				}
				if m.times() != before {
					t.Error("a stream was told after it left")
				}
			}
		})
	}
	for i := range groups {
		r.Retire(&groups[i])
	}
	r.Drain(time.Millisecond)
	wg.Wait()
}
