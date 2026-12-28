// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

// Package allocs measures the heap bytes a function allocates, exactly
// enough for tests that bound a function's allocations in bytes, such as
// a clip of a 16 MiB value that may allocate a few hundred. Held measures in
// the same way what stays in use, and a Ledger records what code reserves for
// the memory that it takes.
//
// It reads runtime.MemStats, which counts the objects in the spans that a P has
// cached, as the samples of runtime/metrics do not. The function runs at
// GOMAXPROCS 1, as testing.AllocsPerRun has it: a collection wakes the other
// Ps, and the runtime allocates up to 10 KiB for the threads that it starts
// for them and for mark workers that wait for each other. Two more things that the
// runtime does for a collection may take memory, and each measurement first sees to
// it that they find what they need. Whoever waits for its end, as a reader of
// runtime.MemStats does, takes a record of 112 bytes from the list of its P, like
// any goroutine that waits, and the scavenger that gives memory back afterwards
// sets a timer, which takes 16 bytes in another list. The runtime allocates a record
// where the one list is empty, and a longer list where the other one is full.
package allocs

import (
	"math"
	"reflect"
	"runtime"
	"slices"
	"sync"
	"time"
)

// spare is how many records and places for timers stock leaves for a measure. The
// runtime needs few of them at a time.
const spare = 8

// Bytes returns the bytes allocated while f runs, counted exactly. The caller's
// tests run one at a time, so f is then all that allocates in between. It forces
// no collection, so a test may measure thousands of calls: at GOMAXPROCS 1, which
// such a test sets once for all of them, each takes some 25 µs.
func Bytes(f func()) uint64 {
	defer runtime.GOMAXPROCS(runtime.GOMAXPROCS(1))
	stock(spare)
	var before, after runtime.MemStats
	runtime.ReadMemStats(&before)
	if before.NumGC == 0 {
		// The first collection of a process allocates its mark worker.
		runtime.GC()
		runtime.ReadMemStats(&before)
	}
	f()
	runtime.ReadMemStats(&after)
	return after.TotalAlloc - before.TotalAlloc
}

// Held returns the bytes of the heap that are in use through what f returns,
// below 0 where f let go of more than that, as InUse counts them. f may call Bytes.
func Held(f func() any) int64 {
	defer runtime.GOMAXPROCS(runtime.GOMAXPROCS(1))
	stock(2 * spare)
	before := InUse()
	v := f()
	after := InUse()
	runtime.KeepAlive(v)
	runtime.KeepAlive(f)
	return after - before
}

// stock leaves n records of goroutines that wait in the list of the P that it runs on,
// at GOMAXPROCS 1 the only one, and room for n more timers in its list of those.
//
// It has n timers at the same time, for which the list becomes long enough and stays so.
// The runtime takes the ones that have stopped out of it when the next one is added,
// and that one when it goes off. For the records it waits in n places at the same time,
// which takes one for each, and leaves them all there when it goes on.
func stock(n int) {
	timers := make([]*time.Timer, n)
	for i := range timers {
		timers[i] = time.AfterFunc(math.MaxInt64, func() {})
	}
	for _, t := range timers {
		t.Stop()
	}
	turn := make(chan struct{})
	places := slices.Repeat([]reflect.SelectCase{{Dir: reflect.SelectRecv, Chan: reflect.ValueOf(turn)}}, n)
	var next sync.WaitGroup
	next.Add(1)
	time.AfterFunc(0, func() {
		defer next.Done()
		for {
			select {
			case turn <- struct{}{}: // Only once someone waits for it there.
				return
			default:
				runtime.Gosched()
			}
		}
	})
	reflect.Select(places)
	next.Wait()
}

// Least returns the smallest of n measurements of f by Bytes, at least one: for
// an f whose own allocations differ from run to run.
func Least(n int, f func()) uint64 {
	low := Bytes(f)
	for range n - 1 {
		low = min(low, Bytes(f))
	}
	return low
}
