// Copyright 2027 Revington
// SPDX-License-Identifier: Apache-2.0

package postcommit

import (
	"slices"
	"sync/atomic"
	"testing"

	"github.com/ravindu-rev/ruralz/internal/clock/clocktest"
	"github.com/ravindu-rev/ruralz/internal/goroutine"
	"github.com/ravindu-rev/ruralz/internal/goroutine/goroutinetest"
	"github.com/ravindu-rev/ruralz/internal/statestore"
	"github.com/ravindu-rev/ruralz/internal/telemetry/emit"
)

// panicGauge panics the first time that it goes down.
type panicGauge struct {
	gauge
	done atomic.Bool
}

func (g *panicGauge) Add(s emit.Stripe, d int64) {
	if d < 0 && g.done.CompareAndSwap(false, true) {
		goroutinetest.Panic()
	}
	g.gauge.Add(s, d)
}

// TestPanicOfAWriter: a panic outside a write ends the writer and reaches the
// owner of the queue. The writes that it held are dropped, so neither their
// State Store nor the flush of Close waits for them, and the other writers go
// on.
func TestPanicOfAWriter(t *testing.T) {
	heard := make(chan goroutine.Fault, 2)
	m := &metrics{}
	handles := m.handles()
	handles.QueueItems = &panicGauge{}
	q := New(t.Context(), statestore.Deps{
		Clock: clocktest.New(epoch()), Metrics: handles, Fault: func(f goroutine.Fault) { heard <- f },
	}, small(8, 8, 2))
	tg := newTarget()
	b := q.Bind(tg)
	lost := refund("lost")
	if !b.Enqueue(settleC, lost) {
		t.Fatal("Enqueue refused")
	}
	fault := <-heard
	goroutinetest.Check(t, &fault)
	if lost.Err == nil || lost.Err.Failure() != statestore.FailNotAttempted || m.drops(statestore.OpRefund) != 1 {
		t.Errorf("the write of the writer ended with %v and %d drops, want one that was not attempted", lost.Err, m.drops(statestore.OpRefund))
	}
	if n := tg.refs.Load(); n != 0 {
		t.Errorf("%d references to the State Store are left", n)
	}
	if !b.Enqueue(settleC, refund("later")) {
		t.Fatal("Enqueue refused after the panic")
	}
	if err := q.Close(t.Context()); err != nil {
		t.Errorf("Close() = %v", err)
	}
	if got := tg.written(); !slices.Equal(got, []string{"later"}) {
		t.Errorf("%q were written, want the later write", got)
	}
	select {
	case f := <-heard:
		t.Errorf("the owner heard of a second fault %v", f)
	default:
	}
}
