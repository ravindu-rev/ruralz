// Copyright 2027 Revington
// SPDX-License-Identifier: Apache-2.0

package telemetry

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	sdklog "go.opentelemetry.io/otel/sdk/log"
	sdkmetric "go.opentelemetry.io/otel/sdk/metric"
	"go.opentelemetry.io/otel/sdk/metric/metricdata"

	"github.com/ravindu-rev/ruralz/internal/clock/clocktest"
	"github.com/ravindu-rev/ruralz/internal/goroutine"
	"github.com/ravindu-rev/ruralz/internal/goroutine/goroutinetest"
	"github.com/ravindu-rev/ruralz/internal/telemetry/catalog"
	"github.com/ravindu-rev/ruralz/internal/testkit/otlpsink"
)

// Tests of a panic on a goroutine of the telemetry: one of an export fails that
// export, and one of a worker goes on in Runtime.Run.

// brokenStdout is a stdout whose writes panic while broken is set.
type brokenStdout struct {
	syncBuffer
	broken atomic.Bool
}

func (b *brokenStdout) Write(p []byte) (int, error) {
	if b.broken.Load() {
		goroutinetest.Panic()
	}
	return b.syncBuffer.Write(p)
}

// run watches the workers of r as the process does and returns the channel of
// the fault that Run ends with, nil when it returned.
func run(ctx context.Context, r *Runtime) <-chan *goroutine.Fault {
	out := make(chan *goroutine.Fault, 1)
	go func() { out <- goroutinetest.Caught(func() { _ = r.Run(ctx) }) }()
	return out
}

// faultOf waits for the fault of a channel.
func faultOf(t *testing.T, faults <-chan *goroutine.Fault) *goroutine.Fault {
	t.Helper()
	select {
	case f := <-faults:
		return f
	case <-time.After(10 * time.Second):
		t.Fatal("the fault did not arrive")
		return nil
	}
}

// TestPanicOfTheStdoutWorker: it goes on in Run, and the log goes on with the
// records after it, such as the one of the fault.
func TestPanicOfTheStdoutWorker(t *testing.T) {
	out := &brokenStdout{}
	r, _ := newRuntime(t, func(o *Options) { o.Stdout = out })
	fault := run(t.Context(), r)
	out.broken.Store(true)
	r.Logger("gateway").Info("lost")
	goroutinetest.Check(t, faultOf(t, fault))
	out.broken.Store(false)
	r.Logger("gateway").Info("the Node drains")
	flushLogs(t, r)
	lines := out.lines(t)
	if len(lines) != 1 || lines[0]["msg"] != "the Node drains" {
		t.Errorf("the log holds %v, want the record after the panic", lines)
	}
	if got := dropped(t, r, "process", "stdout", "export_error"); got != 1 {
		t.Errorf("%v records lost to a failed write, want the one of the panic", got)
	}
}

// TestPanicOfAnExportWorker: a panic outside an export ends the worker and goes
// on in Run, and a Shutdown does not wait for the worker.
func TestPanicOfAnExportWorker(t *testing.T) {
	clk := goroutinetest.NewClock(clocktest.New(time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)))
	heard := make(chan *goroutine.Fault, 2)
	hear := func(f goroutine.Fault) { heard <- &f }

	t.Run("logs", func(t *testing.T) {
		clk.BreakWait()
		p := newLogProcessor(&panicLogs{}, clk, &logDrops{}, func(error) {}, hear)
		goroutinetest.Check(t, faultOf(t, heard))
		if err := p.ForceFlush(t.Context()); err != nil {
			t.Errorf("ForceFlush() = %v", err)
		}
		if err := p.Shutdown(t.Context()); err != nil {
			t.Errorf("Shutdown() = %v", err)
		}
	})
	t.Run("metrics", func(t *testing.T) {
		r, _ := newRuntime(t, nil)
		exp := &releasingExporter{Exporter: panicMetrics{}, inner: r.meter.Producer(), report: func(error) {}}
		clk.BreakWait()
		m := newMetricPusher(sdkmetric.NewManualReader(), exp, clk, time.Second, hear)
		goroutinetest.Check(t, faultOf(t, heard))
		_ = m.shutdown(t.Context())
	})
}

// panicLogs is a log exporter that panics until it is told to work.
type panicLogs struct {
	works    atomic.Bool
	exported atomic.Int64
}

func (p *panicLogs) Export(_ context.Context, recs []sdklog.Record) error {
	if !p.works.Load() {
		goroutinetest.Panic()
	}
	p.exported.Add(int64(len(recs)))
	return nil
}

func (*panicLogs) Shutdown(context.Context) error   { return nil }
func (*panicLogs) ForceFlush(context.Context) error { return nil }

// TestPanicOfALogExport: it fails the export, whose records count as lost and
// whose error holds the fault, and the worker exports the next records.
func TestPanicOfALogExport(t *testing.T) {
	clk := clocktest.New(time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC))
	exp, drops := &panicLogs{}, &logDrops{}
	reported := make(chan error, 4)
	p := newLogProcessor(exp, clk, drops, func(err error) { reported <- err }, goroutine.Fault.Raise)
	t.Cleanup(func() { _ = p.Shutdown(context.Background()) })
	for range 3 {
		_ = p.OnEmit(t.Context(), &sdklog.Record{})
	}
	if err := p.ForceFlush(t.Context()); err != nil {
		t.Fatalf("ForceFlush() = %v", err)
	}
	f, ok := errors.AsType[goroutine.Fault](<-reported)
	if !ok {
		t.Fatal("the export did not fail with the fault")
	}
	goroutinetest.Check(t, &f)
	if n := drops.exportError[streamProcess].Load(); n != 3 {
		t.Errorf("%d records count as lost, want 3", n)
	}
	exp.works.Store(true)
	_ = p.OnEmit(t.Context(), &sdklog.Record{})
	if err := p.ForceFlush(t.Context()); err != nil {
		t.Fatalf("ForceFlush() = %v", err)
	}
	if err := <-reported; err != nil {
		t.Errorf("the next export failed with %v", err)
	}
	if n := exp.exported.Load(); n != 1 {
		t.Errorf("%d records exported after the panic, want 1", n)
	}
}

// brokenError is an error whose text panics.
type brokenError struct{}

func (brokenError) Error() string {
	goroutinetest.Panic()
	return ""
}

// TestPanicOfAnErrorInTheLog: an error whose text panics costs the OTLP sink its
// record. Whoever logs it goes on, and stdout has the record, without the value of
// the panic.
func TestPanicOfAnErrorInTheLog(t *testing.T) {
	sink := startSink(t, otlpsink.Config{})
	r, out := newRuntime(t, nil)
	applyEndpoint(t, r, cleartext(sink), nil)
	if err := r.pipe.lp.ForceFlush(waitCtx(t)); err != nil {
		t.Fatalf("log flush: %v", err)
	}
	before := len(sink.Logs())
	goroutinetest.Within(t, "the log", func() {
		r.Logger("gateway").Error("the lookup failed", catalog.KeyError, brokenError{})
		r.Logger("gateway").Info("the lookup goes on")
	})
	if err := r.pipe.lp.ForceFlush(waitCtx(t)); err != nil {
		t.Fatalf("log flush: %v", err)
	}
	if got := len(sink.Logs()) - before; got != 1 {
		t.Errorf("%d records reached the collector, want the second one", got)
	}
	if got := dropped(t, r, "process", "otlp", "export_error"); got != 1 {
		t.Errorf("%v records count as lost to the OTLP sink, want 1", got)
	}
	flushLogs(t, r)
	lines := out.lines(t)
	if !slices.ContainsFunc(lines, func(line map[string]any) bool {
		return line["msg"] == "the lookup failed" && line[catalog.KeyError] == "!PANIC: a value of type string"
	}) {
		t.Errorf("stdout has %v, want the lookup that failed", lines)
	}
	goroutinetest.NoValue(t, "stdout", fmt.Sprint(lines))
}

// panicMetrics is a metric exporter that panics.
type panicMetrics struct{ sdkmetric.Exporter }

func (panicMetrics) Export(context.Context, *metricdata.ResourceMetrics) error {
	goroutinetest.Panic()
	return nil
}

func (panicMetrics) Shutdown(context.Context) error { return nil }

// TestPanicOfAMetricPush: each push that panics is a failed export, and the
// next one follows an interval later.
func TestPanicOfAMetricPush(t *testing.T) {
	clk := clocktest.New(time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC))
	r, out := newRuntime(t, nil)
	reported := make(chan error, 4)
	exp := &releasingExporter{
		Exporter: panicMetrics{}, inner: r.meter.Producer(), report: func(err error) { reported <- err },
		retry: exportRetry{clk: clk, b: defaultExportBounds()},
	}
	reader := sdkmetric.NewManualReader()
	mp := sdkmetric.NewMeterProvider(sdkmetric.WithReader(reader))
	t.Cleanup(func() { _ = mp.Shutdown(context.Background()) })
	m := newMetricPusher(reader, exp, clk, time.Second, goroutine.Fault.Raise)
	for range 2 {
		if err := clk.BlockUntilDue(waitCtx(t), clk.Now().Add(time.Second)); err != nil {
			t.Fatal(err)
		}
		clk.Advance(time.Second)
		err := <-reported
		f, ok := errors.AsType[goroutine.Fault](err)
		if !ok {
			t.Fatalf("the push failed with %v, want the fault", err)
		}
		goroutinetest.Check(t, &f)
		r.health.record(signalMetrics, err)
	}
	if err := m.shutdown(t.Context()); err == nil {
		t.Error("the final push did not fail")
	}
	flushLogs(t, r)
	lines := out.lines(t)
	if len(lines) != 1 || lines[0]["msg"] != "OTLP export failed" {
		t.Fatalf("the log holds %v, want one failed export", lines)
	}
	if stack, _ := lines[0][catalog.KeyStack].(string); !strings.Contains(stack, goroutinetest.Place) {
		t.Errorf("the record has the stack %q, want the one of the panic", stack)
	}
}
