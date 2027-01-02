// Copyright 2027 Revington
// SPDX-License-Identifier: Apache-2.0

package control

import (
	"context"
	"io"
	"log/slog"
	"net"
	"net/http"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/ravindu-rev/ruralz/internal/clock"
	"github.com/ravindu-rev/ruralz/internal/goroutine"
	"github.com/ravindu-rev/ruralz/internal/goroutine/goroutinetest"
	"github.com/ravindu-rev/ruralz/internal/sdnotify"
)

// partPanicked is the message of the record that tells of a part's panic.
const partPanicked = "a part of the replica panicked"

// sweepClock is a replica's clock that a test breaks for the sweep of expired
// credentials alone, which is one of the goroutines that a leader's work waits
// for: its next run then panics.
type sweepClock struct {
	clock.Clock
	broken atomic.Bool
}

// NewTimer implements clock.Clock.
func (c *sweepClock) NewTimer(d time.Duration) clock.Timer {
	t := c.Clock.NewTimer(d)
	if d == sweepInterval {
		return sweepTimer{t, c}
	}
	return t
}

// sweepTimer is the timer of the sweep.
type sweepTimer struct {
	clock.Timer
	c *sweepClock
}

// ResetAt implements clock.Timer.
func (t sweepTimer) ResetAt(at time.Time) bool {
	if t.c.broken.Load() {
		goroutinetest.Panic()
	}
	return t.Timer.ResetAt(at)
}

// TestLeaderFault: a goroutine of the leader's work that panics stops the replica
// in the order of any stop, and with the exit code of a failure: the call that
// 8091 serves meanwhile gets its answer, another voter leads, and the log tells of
// the panic once, with the stack of the goroutine that it came from and without its
// value, which may hold a part of a request or a secret.
func TestLeaderFault(t *testing.T) {
	h := newGroup(t)
	sweep := &sweepClock{Clock: h.clk}
	entered, answer := make(chan struct{}), make(chan struct{})
	h.tweak = func(o *Options) {
		o.Clock = sweep
		o.Stream = func(next http.Handler) http.Handler {
			return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.URL.Path != "/held" {
					next.ServeHTTP(w, r)
					return
				}
				close(entered)
				<-answer
				w.WriteHeader(http.StatusTeapot)
			})
		}
	}
	n := h.firstServe("")
	h.tweak = nil
	others := []*node{h.joined(t, n, ""), h.joined(t, n, "")}

	type result struct {
		status int
		err    error
	}
	got := make(chan result, 1)
	c := n.caller(t, PortStream, "h2")
	go func() {
		status, err := c.get("/held")
		got <- result{status, err}
	}()
	<-entered
	r := n.r
	sweep.broken.Store(true)
	h.clk.Advance(sweepInterval)
	waitFor(t, "the replica to stop", r.draining.Load)
	close(answer)
	if a := <-got; a.err != nil || a.status != http.StatusTeapot {
		t.Errorf("the call under way ended with %d, %v, want its answer", a.status, a.err)
	}
	select {
	case code := <-n.exit:
		if code != ExitFailure {
			t.Errorf("exit = %d, want %d", code, ExitFailure)
		}
	case <-time.After(waitBound):
		t.Fatal("the replica did not stop")
	}
	n.r = nil
	waitFor(t, "another leader", func() bool { return slices.ContainsFunc(others, (*node).leads) })
	log := n.out.String()
	for _, want := range []string{partPanicked, "replica failed"} {
		if count := strings.Count(log, want); count != 1 {
			t.Errorf("%d records say %q, want 1", count, want)
		}
	}
	for line := range strings.Lines(log) {
		if !strings.Contains(line, partPanicked) {
			continue
		}
		for _, want := range []string{`"level":"ERROR"`, `"part":"leader work"`, `"panic_type":"string"`, goroutinetest.Place, "(*replica).periodic"} {
			if !strings.Contains(line, want) {
				t.Errorf("the record of the panic is\n%s\nwithout %s", line, want)
			}
		}
	}
	goroutinetest.NoValue(t, "the log", log)
}

// loose returns a replica that is nothing but these services, and its log.
func loose(t *testing.T, services ...service) (*replica, *goroutinetest.Log) {
	t.Helper()
	log, records := goroutinetest.NewLog()
	r := &replica{log: log, services: services, retirement: newRetirement(), failed: make(chan error, 1), panicked: make(chan struct{})}
	r.ctx, r.cancel = context.WithCancel(t.Context())
	t.Cleanup(r.cancel)
	var err error
	if r.notifier, err = sdnotify.New(sdnotify.Options{}); err != nil {
		t.Fatal(err)
	}
	return r, records
}

// until returns a half of a service that runs until its context ends, and then
// calls ended.
func until(ended func()) func(context.Context) {
	return func(ctx context.Context) {
		<-ctx.Done()
		ended()
	}
}

// TestPartFault: a part that panics fails the replica with the fault, which the log
// tells of once, and the other parts go on until the replica stops them.
func TestPartFault(t *testing.T) {
	var ended atomic.Bool
	r, records := loose(t,
		service{name: "whole", run: until(func() { ended.Store(true) })},
		service{name: "faulty", run: func(ctx context.Context) {
			// One of its own goroutines panics.
			work, _ := goroutine.NewGroup(ctx)
			defer work.Wait()
			work.Go(goroutinetest.Panic)
		}},
	)
	r.startServices()
	var err error
	goroutinetest.Within(t, "the failure of the replica", func() { err = <-r.failed })
	if !strings.HasPrefix(err.Error(), "faulty: ") {
		t.Errorf("the replica fails with %v, want the fault of the part", err)
	}
	goroutinetest.CheckError(t, err)
	if ended.Load() {
		t.Error("another part ended before the replica stopped it")
	}
	r.cancel()
	goroutinetest.Within(t, "the end of the parts", func() { r.awaitParts(t.Context()) })
	if !ended.Load() || !r.faulted() {
		t.Errorf("the other part ended: %t, the replica knows of the panic: %t; want both", ended.Load(), r.faulted())
	}
	records.Fault(t, partPanicked, "part=faulty")
}

// TestTermFault: the half of a service that panics while the replica leads ends
// those of the other services, and the panic goes on in the leader's work. So it
// does when the services of a retired deployment leave what they have outside of it.
func TestTermFault(t *testing.T) {
	for _, tt := range []struct {
		name    string
		retired bool
	}{{"lead", false}, {"leave", true}} {
		t.Run(tt.name, func(t *testing.T) {
			var ended atomic.Bool
			other, panics := until(func() { ended.Store(true) }), func(context.Context) { goroutinetest.Panic() }
			r, _ := loose(t, service{name: "whole", lead: other, leave: other}, service{name: "faulty", lead: panics, leave: panics})
			if tt.retired {
				close(r.retirement.committed)
			}
			fault := goroutinetest.Run(t, "the term", func() { r.leadUntilRetired(r.ctx) })()
			goroutinetest.Check(t, fault)
			if !ended.Load() {
				t.Error("the half of another service still runs")
			}
		})
	}
}

// closer is a listener that only closes.
type closer struct {
	net.Listener
	close func()
}

// Close implements net.Listener.
func (c closer) Close() error {
	c.close()
	return nil
}

// TestStopFault: a step of a stop that panics keeps none of those after it from
// running, and the stop then ends as a failure, though it was asked for.
func TestStopFault(t *testing.T) {
	var mu sync.Mutex
	var steps []string
	step := func(name string) func() {
		return func() {
			mu.Lock()
			defer mu.Unlock()
			steps = append(steps, name)
		}
	}
	r, records := loose(t,
		service{name: "faulty", drain: goroutinetest.Panic},
		service{name: "whole", drain: step("drain"), run: until(step("part"))},
	)
	r.lns = map[int]net.Listener{PortStream: closer{close: goroutinetest.Panic}, PortAdmin: closer{close: step("listener")}}
	r.startServices()
	// It has no Control Store either, which the transfer of the leadership uses.
	code := -1
	goroutinetest.Within(t, "the stop", func() { code = r.stop(t.Context(), nil, ExitOK) })
	if code != ExitFailure {
		t.Errorf("exit = %d, want %d", code, ExitFailure)
	}
	slices.Sort(steps)
	if want := []string{"drain", "listener", "part"}; !slices.Equal(steps, want) {
		t.Errorf("the other steps of the stop are %q, want %q", steps, want)
	}
	told := records.Records(partPanicked)
	if len(told) != 3 {
		t.Fatalf("%d records tell of a panic, want 3:\n%s", len(told), records)
	}
	for i, part := range []string{"part=faulty", `part="Control Store"`, `part="HTTP servers"`} {
		if !strings.Contains(told[i], part) {
			t.Errorf("record %d of a panic is\n%s\nwithout %s", i, told[i], part)
		}
	}
	goroutinetest.NoValue(t, "the log", records.String())
}

// TestPartsAfterAFault: a replica waits for its parts for as long as they take,
// until one of them panics: another that waits for what the panic left behind then
// keeps the replica for stopBound only.
func TestPartsAfterAFault(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		r, records := loose(t)
		left := make(chan struct{})
		broken := make(chan struct{})
		r.run("stuck", func() { <-left })
		r.run("faulty", func() {
			<-broken
			goroutinetest.Panic()
		})
		waited := make(chan time.Duration, 1)
		start := time.Now()
		go func() {
			r.awaitParts(t.Context())
			waited <- time.Since(start)
		}()
		time.Sleep(time.Hour)
		close(broken)
		if got, want := <-waited, time.Hour+stopBound; got != want {
			t.Errorf("the replica waited %v for its parts, want %v", got, want)
		}
		if told := records.Records("parts of the replica did not end in time"); len(told) != 1 {
			t.Errorf("%d records tell of a part that did not end, want 1:\n%s", len(told), records)
		}
		close(left)
		r.wg.Wait()
	})
}

// TestNotificationFault: a notification of the service manager that panics fails the
// replica, and whoever sent it goes on.
func TestNotificationFault(t *testing.T) {
	r, records := loose(t)
	r.deliver(t.Context(), "STATUS=", func(context.Context) error {
		goroutinetest.Panic()
		return nil
	})
	if !r.faulted() || len(r.failed) != 1 {
		t.Errorf("the replica knows of the panic: %t, and has %d failures; want it to fail once", r.faulted(), len(r.failed))
	}
	records.Fault(t, partPanicked, `part="service manager"`)
}

// TestRunFault: a panic of the start goes to the standard error output with its
// stack, and the process ends with the exit code of a failure, not with that of a
// refusal, which is Go's own for a panic.
func TestRunFault(t *testing.T) {
	var stderr strings.Builder
	code := RunWith(t.Context(), nil, io.Discard, &stderr, Options{Getenv: func(string) string {
		goroutinetest.Panic()
		return ""
	}})
	if code != ExitFailure {
		t.Errorf("exit = %d, want %d", code, ExitFailure)
	}
	for _, want := range []string{"ruralz-control: panicked with a value of type string\n", goroutinetest.Place} {
		if !strings.Contains(stderr.String(), want) {
			t.Errorf("the standard error output is\n%s\nwithout %q", stderr.String(), want)
		}
	}
	goroutinetest.NoValue(t, "the standard error output", stderr.String())
}

// TestCallFault: a call whose handler panics ends alone, without an answer, and is
// logged at error with its stack; the replica goes on.
func TestCallFault(t *testing.T) {
	h := newHarness(t)
	h.tweak = func(o *Options) {
		o.Stream = func(next http.Handler) http.Handler {
			return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.URL.Path == "/faulted" {
					goroutinetest.Panic()
				}
				next.ServeHTTP(w, r)
			})
		}
	}
	n := h.firstServe("")
	c := n.caller(t, PortStream, "h2")
	if status, err := c.get("/faulted"); err == nil {
		t.Errorf("a call whose handler panicked is answered %d", status)
	}
	if status, err := c.get("/v2/"); err != nil || status != http.StatusUnauthorized {
		t.Errorf("the next call on the connection = %d, %v, want %d", status, err, http.StatusUnauthorized)
	}
	if n.r.faulted() || n.r.draining.Load() {
		t.Error("the panic of one call stops the replica")
	}
	const recovered = "request handling panic recovered"
	log := n.out.String()
	if count := strings.Count(log, recovered); count != 1 {
		t.Errorf("%d records tell of the panic, want 1:\n%s", count, log)
	}
	for line := range strings.Lines(log) {
		if !strings.Contains(line, recovered) {
			continue
		}
		for _, want := range []string{`"level":"ERROR"`, `"component":"` + componentStream + `"`, `"panic_type":"string"`, goroutinetest.Place} {
			if !strings.Contains(line, want) {
				t.Errorf("the record of the panic is\n%s\nwithout %s", line, want)
			}
		}
		goroutinetest.NoValue(t, "the record", line)
	}
}

// brokenLog is a log that panics at every record.
type brokenLog struct{ slog.Handler }

// Enabled implements slog.Handler.
func (brokenLog) Enabled(context.Context, slog.Level) bool { return true }

// Handle implements slog.Handler.
func (brokenLog) Handle(context.Context, slog.Record) error { panic("the log does not work either") }

// TestFaultWithoutALog: a part that panics fails the replica also when the log
// cannot tell of it.
func TestFaultWithoutALog(t *testing.T) {
	r, _ := loose(t)
	r.log = slog.New(brokenLog{slog.DiscardHandler})
	if goroutinetest.Caught(func() { r.guarded("faulty", goroutinetest.Panic) }) == nil {
		t.Error("nobody learns of the panic of the log")
	}
	if !r.faulted() || len(r.failed) != 1 {
		t.Errorf("the replica knows of the panic: %t, and has %d failures; want it to fail once", r.faulted(), len(r.failed))
	}
}
