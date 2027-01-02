// Copyright 2027 Revington
// SPDX-License-Identifier: Apache-2.0

package tracing

import (
	"context"
	"errors"
	"sync/atomic"
	"testing"
	"time"

	sdktrace "go.opentelemetry.io/otel/sdk/trace"

	"github.com/ravindu-rev/ruralz/internal/clock/clocktest"
	"github.com/ravindu-rev/ruralz/internal/goroutine"
	"github.com/ravindu-rev/ruralz/internal/goroutine/goroutinetest"
)

// panicExporter panics until it is told to work.
type panicExporter struct {
	*recordExporter
	works atomic.Bool
}

func (e *panicExporter) ExportSpans(ctx context.Context, spans []sdktrace.ReadOnlySpan) error {
	if !e.works.Load() {
		goroutinetest.Panic()
	}
	return e.recordExporter.ExportSpans(ctx, spans)
}

// TestPanicOfAnExport: it fails the export, whose spans count as lost and whose
// error holds the fault, and the worker exports the next spans.
func TestPanicOfAnExport(t *testing.T) {
	f := newProcFixture(t, ProcessorOptions{})
	exp := &panicExporter{recordExporter: f.exp}
	f.p.SetExporter(exp)
	f.end(ended(3, "lost"))
	f.flush(t)
	f.mu.Lock()
	errs := f.errs
	f.mu.Unlock()
	if len(errs) != 1 {
		t.Fatalf("%d exports, want 1", len(errs))
	}
	fault, ok := errors.AsType[goroutine.Fault](errs[0])
	if !ok {
		t.Fatalf("the export failed with %v, want the fault", errs[0])
	}
	goroutinetest.Check(t, &fault)
	if n := f.c.export.n.Load(); n != 3 {
		t.Errorf("%d spans count as lost, want 3", n)
	}
	exp.works.Store(true)
	f.end(ended(1, "next"))
	f.flush(t)
	if n := <-f.exp.exported; n != 1 {
		t.Errorf("%d spans exported after the panic, want 1", n)
	}
}

// TestPanicOfTheWorker: a panic outside an export reaches the owner of the
// processor, and neither a flush nor a Shutdown waits for the worker that is
// gone.
func TestPanicOfTheWorker(t *testing.T) {
	clk := goroutinetest.NewClock(clocktest.New(time.Unix(1_700_000_000, 0)))
	clk.BreakWait()
	heard := make(chan goroutine.Fault, 1)
	p := NewProcessor(ProcessorOptions{Clock: clk, Fault: func(f goroutine.Fault) { heard <- f }})
	fault := <-heard
	goroutinetest.Check(t, &fault)
	if err := p.ForceFlush(t.Context()); !errors.Is(err, ErrClosed) {
		t.Errorf("ForceFlush() = %v, want ErrClosed", err)
	}
	if err := p.Shutdown(t.Context()); err != nil {
		t.Errorf("Shutdown() = %v", err)
	}
}
