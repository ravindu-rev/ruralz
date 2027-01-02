// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package drain

import (
	"context"
	"errors"
	"log/slog"
	"slices"
	"testing"
	"time"

	"github.com/ravindu-rev/ruralz/internal/gateway/setting"
	"github.com/ravindu-rev/ruralz/internal/goroutine/goroutinetest"
)

const sec = time.Second

// TestNewRequiresParts checks that New refuses a Config without
// readiness, listeners or retirer, with a stop or a step lacking a name
// or a function, or with steps whose bounds leave no time before the exit,
// and accepts the required parts alone.
func TestNewRequiresParts(t *testing.T) {
	r := newRig(t)
	ok := Config{Readiness: r.ready, Listeners: r.lis, Retirer: &fakeRetirer{ev: r.ev}}
	if _, err := New(ok); err != nil {
		t.Fatalf("New with the required parts only: %v", err)
	}
	noop := func(context.Context) error { return nil }
	steps := func(bounds ...time.Duration) Config {
		cfg := ok
		for _, b := range bounds {
			cfg.Steps = append(cfg.Steps, Step{Name: "flush", Run: noop, Bound: b})
		}
		return cfg
	}
	if _, err := New(steps(StoreBound, 0, sec-1)); err != nil {
		t.Errorf("New with steps that leave time before the exit: %v", err)
	}
	for name, cfg := range map[string]Config{
		"no readiness":          {Listeners: ok.Listeners, Retirer: ok.Retirer},
		"no listeners":          {Readiness: ok.Readiness, Retirer: ok.Retirer},
		"no retirer":            {Readiness: ok.Readiness, Listeners: ok.Listeners},
		"unnamed stop":          {Readiness: ok.Readiness, Listeners: ok.Listeners, Retirer: ok.Retirer, Stops: []Step{{Run: noop}}},
		"stop without function": {Readiness: ok.Readiness, Listeners: ok.Listeners, Retirer: ok.Retirer, Stops: []Step{{Name: "admin"}}},
		"unnamed step":          {Readiness: ok.Readiness, Listeners: ok.Listeners, Retirer: ok.Retirer, Steps: []Step{{Run: noop}}},
		"step without function": {Readiness: ok.Readiness, Listeners: ok.Listeners, Retirer: ok.Retirer, Steps: []Step{{Name: "flush"}}},
		"a bound too long":      steps(3 * sec),
		"bounds too long":       steps(StoreBound, sec),
		"a negative bound":      steps(-sec),
	} {
		if _, err := New(cfg); !errors.Is(err, ErrConfig) {
			t.Errorf("%s: New = %v, want ErrConfig", name, err)
		}
	}
}

// TestSignalDrainTimeline checks the stop-signal timeline of "Drain
// timeline defaults": at 0 s readiness fails, STOPPING=1 is sent, the
// source stops and the lock is released; stop-accepting at 5 s, and right
// after it the long-lived streams are told to go away; shard i at
// its draw within the i-th eighth of 5 to 15 s; at 25 s the deadline ends
// the remaining work with the drain reason, closes the retirer and the
// listeners and runs the steps in order; exit 0. The deadline's record
// reports the connections left and the requests ended.
func TestSignalDrainTimeline(t *testing.T) {
	r := newRig(t, func(_ *rig, c *Config) { c.Connections = func() int64 { return 2 } })
	r.run(t.Context())
	r.d.Signal()
	r.stepWaves(t, 5*sec, Waves)
	r.step(t, 25*sec)
	if code := r.finished(t); code != setting.ExitOK {
		t.Errorf("exit code = %d, want %d", code, setting.ExitOK)
	}
	want := eventsAt(0, "readiness", "stopping", "source", "lock")
	want = append(want, wavesEvents(5*sec, Waves)...)
	want = append(want, deadlineEvents(25*sec)...)
	r.wantEvents(t, want)
	if n := r.logs.count("INFO drain started", "reason=signal"); n != 1 {
		t.Errorf("%d drain start records with reason signal, want 1", n)
	}
	if n := r.logs.count("drain deadline reached", "connections=2", "ended=3"); n != 1 {
		t.Errorf("%d deadline records with the connections left and the requests ended, want 1", n)
	}
}

// TestNothingBeforeItsTime checks that each timeline step waits for its
// time: nothing stops accepting before 5 s, and no shard shuts down
// before its draw.
func TestNothingBeforeItsTime(t *testing.T) {
	r := newRig(t)
	r.run(t.Context())
	r.d.Signal()
	r.step(t, 5*sec-time.Nanosecond)
	r.waitArmed(t)
	if r.ev.has("stop@") {
		t.Fatal("stopped accepting before the accept window ended")
	}
	r.step(t, 5*sec)
	r.step(t, waveAt(5*sec, 0)-time.Nanosecond)
	r.waitArmed(t)
	if r.ev.has("shard0@") {
		t.Fatal("shard 0 shut down before its draw")
	}
	r.d.Signal() // end the test's Drain
	r.finished(t)
}

// TestSecondSignalJumpsToDeadline checks that a second stop signal during
// the accept window runs the deadline phase at once, every shard shut down
// then, and that the steps' context ends 5 s after the jump.
func TestSecondSignalJumpsToDeadline(t *testing.T) {
	ended := make(chan time.Time, 1)
	r := newRig(t, func(r *rig, c *Config) {
		c.Steps = append(c.Steps, Step{Name: "flush", Run: func(ctx context.Context) error {
			r.ev.add("step:flush")
			<-ctx.Done()
			ended <- r.clk.Now()
			return ctx.Err()
		}})
	})
	r.run(t.Context())
	r.d.Signal()
	r.step(t, 2*sec)
	r.d.Signal()
	waitFor(t, "the flush step", func() bool { return r.ev.has("step:flush@") })
	r.clk.Set(r.at(7*sec - time.Nanosecond))
	select {
	case at := <-ended:
		t.Fatalf("the steps' context ended at %v, before 5 s after the jump", at.Sub(r.ev.start))
	default:
	}
	r.clk.Set(r.at(7 * sec))
	if at := recv(t, "the flush step's context to end", ended); !at.Equal(r.at(7 * sec)) {
		t.Errorf("the steps' context ended at %v, want 7s", at.Sub(r.ev.start))
	}
	if code := r.finished(t); code != setting.ExitOK {
		t.Errorf("exit code = %d, want %d", code, setting.ExitOK)
	}
	want := eventsAt(0, "readiness", "stopping", "source", "lock")
	want = append(want, deadlineEvents(2*sec)...)
	want = append(want, "step:flush@2s")
	r.wantEvents(t, want)
	if n := r.logs.count("drain jumped to its deadline"); n != 1 {
		t.Errorf("%d jump records, want 1", n)
	}
}

// TestSecondSignalDuringWaves checks a jump in the jitter window: the
// waves already due shut their shards down at their times, the rest at the
// jump.
func TestSecondSignalDuringWaves(t *testing.T) {
	r := newRig(t)
	r.run(t.Context())
	r.d.Signal()
	r.stepWaves(t, 5*sec, 3)
	r.waitArmed(t)
	r.clk.Set(r.at(9 * sec))
	r.d.Signal()
	r.finished(t)
	want := eventsAt(0, "readiness", "stopping", "source", "lock")
	want = append(want, wavesEvents(5*sec, 3)...)
	want = append(want, deadlineEvents(9*sec)...)
	r.wantEvents(t, want)
}

// TestLaterSignalsDoNothing checks that stop signals after the second, and
// any after the Drain, change nothing.
func TestLaterSignalsDoNothing(t *testing.T) {
	r := newRig(t)
	r.run(t.Context())
	r.d.Signal()
	r.d.Signal()
	r.d.Signal()
	r.d.Signal()
	r.finished(t)
	r.d.Signal()
	want := eventsAt(0, "readiness", "stopping", "source", "lock")
	want = append(want, deadlineEvents(0)...)
	r.wantEvents(t, want)
}

// TestFlushBoundEndsSteps checks the exit bound of a stop-signal Drain:
// the steps' context ends 30 s after the signal, 5 s after the deadline.
func TestFlushBoundEndsSteps(t *testing.T) {
	ended := make(chan time.Time, 1)
	r := newRig(t, func(r *rig, c *Config) {
		c.Steps = []Step{{Name: "telemetry", Run: func(ctx context.Context) error {
			r.ev.add("step:telemetry")
			<-ctx.Done()
			ended <- r.clk.Now()
			return nil
		}}}
	})
	r.run(t.Context())
	r.d.Signal()
	r.stepWaves(t, 5*sec, Waves)
	r.step(t, 25*sec)
	waitFor(t, "the telemetry step", func() bool { return r.ev.has("step:telemetry@") })
	r.clk.Set(r.at(ExitBound))
	if at := recv(t, "the step's context to end", ended); !at.Equal(r.at(30 * sec)) {
		t.Errorf("the steps' context ended at %v, want 30s", at.Sub(r.ev.start))
	}
	r.finished(t)
}

// TestHandoverDrainTimeline checks a handover's Drain from the linger's
// end: the Notifier is muted before anything, so no STOPPING=1 or STATUS=
// is sent; readiness fails, the source stops and the lock is released; no
// accept window, the long-lived streams told to go away at once, the waves
// across the first 10 s and the deadline at 20 s; exit 0.
func TestHandoverDrainTimeline(t *testing.T) {
	r := newRig(t)
	r.run(t.Context())
	r.d.Handover()
	r.stepWaves(t, 0, Waves)
	r.step(t, 20*sec)
	if code := r.finished(t); code != setting.ExitOK {
		t.Errorf("exit code = %d, want %d", code, setting.ExitOK)
	}
	want := eventsAt(0, "mute", "readiness", "source", "lock")
	want = append(want, wavesEvents(0, Waves)...)
	want = append(want, deadlineEvents(20*sec)...)
	r.wantEvents(t, want)
}

// TestHandoverExitBound checks that a handover's steps end 25 s after its
// start.
func TestHandoverExitBound(t *testing.T) {
	ended := make(chan time.Time, 1)
	r := newRig(t, func(r *rig, c *Config) {
		c.Steps = []Step{{Name: "telemetry", Run: func(ctx context.Context) error {
			r.ev.add("step:telemetry")
			<-ctx.Done()
			ended <- r.clk.Now()
			return nil
		}}}
	})
	r.run(t.Context())
	r.d.Handover()
	r.stepWaves(t, 0, Waves)
	r.step(t, 20*sec)
	waitFor(t, "the telemetry step", func() bool { return r.ev.has("step:telemetry@") })
	r.clk.Set(r.at(HandoverExitBound))
	if at := recv(t, "the step's context to end", ended); !at.Equal(r.at(25 * sec)) {
		t.Errorf("the steps' context ended at %v, want 25s", at.Sub(r.ev.start))
	}
	r.finished(t)
}

// TestHandoverCountsFirstSignal checks that a stop signal during a
// handover's Drain counts as its first, and the second jumps.
func TestHandoverCountsFirstSignal(t *testing.T) {
	r := newRig(t)
	r.run(t.Context())
	r.d.Handover()
	r.stepWaves(t, 0, 2)
	r.d.Signal()
	r.waitArmed(t)
	if r.ev.has("endall") {
		t.Fatal("the first stop signal of a handover's Drain jumped to the deadline")
	}
	r.d.Signal()
	r.finished(t)
	want := eventsAt(0, "mute", "readiness", "source", "lock")
	want = append(want, wavesEvents(0, 2)...)
	want = append(want, deadlineEvents(waveAt(0, 1))...)
	r.wantEvents(t, want)
}

// TestHoldDefersSignalToHandover checks a stop signal while a handover
// steers: nothing starts; the handover's Drain then starts at the
// linger's end without STOPPING=1, counting the signal as its first, so
// the next one jumps.
func TestHoldDefersSignalToHandover(t *testing.T) {
	r := newRig(t)
	r.run(t.Context())
	if !r.d.Hold() {
		t.Fatal("Hold before any Drain = false")
	}
	r.d.Signal()
	r.clk.Set(r.at(3 * sec))
	select {
	case <-r.d.Started():
		t.Fatal("a stop signal during the Hold started a Drain")
	default:
	}
	if got := r.ev.all(); len(got) != 0 {
		t.Fatalf("events during the Hold: %q", got)
	}
	r.d.Handover()
	recv(t, "the Drain to start", r.d.Started())
	r.waitArmed(t)
	r.d.Signal()
	r.finished(t)
	want := eventsAt(3*sec, "mute", "readiness", "source", "lock")
	want = append(want, wavesEvents(3*sec, 0)...)
	want = append(want, deadlineEvents(3*sec)...)
	r.wantEvents(t, want)
}

// TestHoldWithTwoSignalsJumpsAtHandover checks that two stop signals
// during the Hold make the handover's Drain jump to its deadline at once.
func TestHoldWithTwoSignalsJumpsAtHandover(t *testing.T) {
	r := newRig(t)
	r.run(t.Context())
	r.d.Hold()
	r.d.Signal()
	r.d.Signal()
	r.d.Handover()
	r.finished(t)
	want := eventsAt(0, "mute", "readiness", "source", "lock")
	want = append(want, deadlineEvents(0)...)
	r.wantEvents(t, want)
}

// TestHoldRefusedOnceDraining checks that Hold fails once a Drain started,
// and that Handover then changes nothing.
func TestHoldRefusedOnceDraining(t *testing.T) {
	r := newRig(t)
	r.run(t.Context())
	r.d.Signal()
	if r.d.Hold() {
		t.Error("Hold during a Drain = true, want false so the holder refuses with draining")
	}
	r.d.Handover()
	r.d.Signal()
	r.finished(t)
	if slices.Contains(r.ev.all(), "mute@0s") {
		t.Error("Handover during a stop-signal Drain muted the Notifier")
	}
}

// TestResumeStartsDeferredDrain checks a handover lost during the linger:
// Resume starts the stop-signal Drain a signal asked for during the Hold,
// with STOPPING=1, timed from the Resume.
func TestResumeStartsDeferredDrain(t *testing.T) {
	r := newRig(t)
	r.run(t.Context())
	r.d.Hold()
	r.d.Signal()
	r.clk.Set(r.at(2 * sec))
	r.d.Resume()
	r.step(t, 7*sec)
	r.waitArmed(t)
	r.d.Signal()
	r.finished(t)
	want := eventsAt(2*sec, "readiness", "stopping", "source", "lock")
	want = append(want, wavesEvents(7*sec, 0)...)
	want = append(want, deadlineEvents(7*sec)...)
	r.wantEvents(t, want)
}

// TestResumeWithoutSignalKeepsServing checks that a Resume without a
// deferred signal starts nothing, and a later signal drains as usual.
func TestResumeWithoutSignalKeepsServing(t *testing.T) {
	r := newRig(t)
	r.run(t.Context())
	r.d.Hold()
	r.d.Resume()
	r.d.Resume()
	select {
	case <-r.d.Started():
		t.Fatal("Resume without a signal started a Drain")
	default:
	}
	r.d.Signal()
	r.d.Signal()
	r.finished(t)
	if !slices.Contains(r.ev.all(), "stopping@0s") {
		t.Errorf("events %q, want a stop-signal Drain", r.ev.all())
	}
}

// TestResumeStartsDeferredFailure checks that a failure during the Hold
// starts the failure Drain at the Resume, exiting 1.
func TestResumeStartsDeferredFailure(t *testing.T) {
	r := newRig(t)
	r.run(t.Context())
	r.d.Hold()
	r.d.Fail(errors.New("retirer stopped"))
	select {
	case <-r.d.Started():
		t.Fatal("a failure during the Hold started a Drain")
	default:
	}
	r.d.Resume()
	r.waitArmed(t)
	r.d.Signal()
	r.d.Signal()
	if code := r.finished(t); code != setting.ExitRuntime {
		t.Errorf("exit code = %d, want %d", code, setting.ExitRuntime)
	}
	if got := r.ev.all(); !slices.Contains(got, "status@0s") || slices.Contains(got, "stopping@0s") {
		t.Errorf("events %q, want a failure Drain: STATUS=, no STOPPING=1", got)
	}
}

// TestFailureDrainExitsOne checks the supervisor's Drain: the stop-signal
// timeline with STATUS=draining instead of STOPPING=1, the error logged,
// exit 1.
func TestFailureDrainExitsOne(t *testing.T) {
	r := newRig(t)
	r.run(t.Context())
	r.d.Fail(errors.New("admin server stopped"))
	r.stepWaves(t, 5*sec, Waves)
	r.step(t, 25*sec)
	if code := r.finished(t); code != setting.ExitRuntime {
		t.Errorf("exit code = %d, want %d", code, setting.ExitRuntime)
	}
	want := eventsAt(0, "readiness", "status", "source", "lock")
	want = append(want, wavesEvents(5*sec, Waves)...)
	want = append(want, deadlineEvents(25*sec)...)
	r.wantEvents(t, want)
	if n := r.logs.count("WARN drain started", "reason=failure", "error=admin server stopped"); n != 1 {
		t.Errorf("%d failure start records, want 1", n)
	}
}

// TestFailDuringDrainExitsOne checks that a failure during a stop-signal
// Drain keeps its timeline and makes the exit code 1; a stop signal after
// a failure Drain started counts as its first.
func TestFailDuringDrainExitsOne(t *testing.T) {
	r := newRig(t)
	r.run(t.Context())
	r.d.Signal()
	r.stepWaves(t, 5*sec, 2)
	r.d.Fail(errors.New("retirer stopped"))
	r.waitArmed(t)
	if r.ev.has("endall") {
		t.Fatal("a failure during a Drain jumped to the deadline")
	}
	r.d.Signal()
	if code := r.finished(t); code != setting.ExitRuntime {
		t.Errorf("exit code = %d, want %d", code, setting.ExitRuntime)
	}

	f := newRig(t)
	f.run(t.Context())
	f.d.Fail(errors.New("retirer stopped"))
	f.waitArmed(t)
	f.d.Signal()
	f.waitArmed(t)
	if f.ev.has("endall") {
		t.Fatal("the first stop signal of a failure Drain jumped to the deadline")
	}
	f.d.Signal()
	f.finished(t)
}

// TestNeverReadyGoesToDeadline checks a Node that never answered /readyz
// with 200 and has no client listener bound: no accept window and no
// waves, the deadline phase at once, the steps ending 5 s later.
func TestNeverReadyGoesToDeadline(t *testing.T) {
	ended := make(chan time.Time, 1)
	r := newRig(t, func(r *rig, c *Config) {
		r.ready.answered, r.lis.bound = false, false
		c.Steps = []Step{{Name: "telemetry", Run: func(ctx context.Context) error {
			r.ev.add("step:telemetry")
			<-ctx.Done()
			ended <- r.clk.Now()
			return nil
		}}}
	})
	r.run(t.Context())
	r.d.Signal()
	waitFor(t, "the telemetry step", func() bool { return r.ev.has("step:telemetry@") })
	r.clk.Set(r.at(FlushBound))
	if at := recv(t, "the step's context to end", ended); !at.Equal(r.at(5 * sec)) {
		t.Errorf("the steps' context ended at %v, want 5s", at.Sub(r.ev.start))
	}
	r.finished(t)
	r.wantEvents(t, append(eventsAt(0, "readiness", "stopping", "source", "lock"), deadlineEvents(0)...))
	if n := r.logs.count("drain goes to its deadline"); n != 1 {
		t.Errorf("%d skip records, want 1", n)
	}
}

// TestSeenReadyOrBoundKeepsTimeline checks that the skip needs both
// conditions: a Node seen ready, or one with a listener bound, keeps the
// accept window; a handover's Drain never skips its waves.
func TestSeenReadyOrBoundKeepsTimeline(t *testing.T) {
	for _, tt := range []struct {
		name            string
		answered, bound bool
		handover        bool
		firstStop       string
	}{
		{name: "seen ready, nothing bound", answered: true, firstStop: "stop@5s"},
		{name: "never ready, bound", bound: true, firstStop: "stop@5s"},
		{name: "handover, never ready, nothing bound", handover: true, firstStop: "stop@0s"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			r := newRig(t, func(r *rig, _ *Config) { r.ready.answered, r.lis.bound = tt.answered, tt.bound })
			r.run(t.Context())
			if tt.handover {
				r.d.Handover()
			} else {
				r.d.Signal()
				r.step(t, 5*sec)
			}
			r.waitArmed(t)
			if got := r.ev.all(); !slices.Contains(got, tt.firstStop) || slices.Contains(got, "endall@0s") {
				t.Errorf("events %q, want %s and no deadline yet", got, tt.firstStop)
			}
			r.d.Signal()
			r.d.Signal()
			r.finished(t)
		})
	}
}

// TestRunReturnsWhenContextEndsFirst checks that Run returns ExitRuntime
// without draining when its context ends before any trigger.
func TestRunReturnsWhenContextEndsFirst(t *testing.T) {
	r := newRig(t)
	ctx, cancel := context.WithCancel(t.Context())
	r.run(ctx)
	cancel()
	if code := r.finished(t); code != setting.ExitRuntime {
		t.Errorf("exit code = %d, want %d", code, setting.ExitRuntime)
	}
	if got := r.ev.all(); len(got) != 0 {
		t.Errorf("events %q, want none", got)
	}
}

// TestRunContextEndingCutsWaits checks that Run's context ending during a
// Drain ends every wait at once and runs the deadline phase in its order,
// requests that never end included, with a context that ends with it.
func TestRunContextEndingCutsWaits(t *testing.T) {
	stepErr := make(chan error, 1)
	r := newRig(t, func(r *rig, c *Config) {
		slowed(lingers("retirer"))(r, c)
		c.Steps = []Step{{Name: "telemetry", Run: func(ctx context.Context) error {
			r.ev.add("step:telemetry")
			<-ctx.Done()
			stepErr <- ctx.Err()
			return nil
		}}}
	})
	ctx, cancel := context.WithCancel(t.Context())
	r.run(ctx)
	r.d.Signal()
	r.waitArmed(t)
	cancel()
	if err := recv(t, "the step", stepErr); !errors.Is(err, context.Canceled) {
		t.Errorf("step context error = %v, want context.Canceled", err)
	}
	r.finished(t)
	want := eventsAt(0, "readiness", "stopping", "source", "lock", "stop", "shard0", "shard1", "shard2", "shard3", "shard4", "shard5", "shard6", "shard7",
		"endall", "retirer", "shutdown", "close", "retirer", "step:admin", "step:telemetry")
	r.wantEvents(t, want)
}

// TestSignalBeforeRun checks that a Drain triggered before Run starts is
// timed from its trigger.
func TestSignalBeforeRun(t *testing.T) {
	r := newRig(t)
	r.d.Signal()
	r.clk.Set(r.at(2 * sec))
	r.run(t.Context())
	r.step(t, 5*sec)
	r.waitArmed(t)
	if !r.ev.has("stop@5s") {
		t.Errorf("events %q, want stop-accepting at 5s from the signal", r.ev.all())
	}
	r.d.Signal()
	r.finished(t)
}

// TestRunTwiceReturnsSameCode checks that a second Run returns the first
// one's code without draining again.
func TestRunTwiceReturnsSameCode(t *testing.T) {
	r := newRig(t)
	r.run(t.Context())
	r.d.Fail(errors.New("boom"))
	r.d.Signal()
	r.d.Signal()
	first := r.finished(t)
	n := len(r.ev.all())
	if second := r.d.Run(t.Context()); second != first || len(r.ev.all()) != n {
		t.Errorf("second Run = %d with %d new events, want %d and none", second, len(r.ev.all())-n, first)
	}
}

// TestStartedClosesAtStart checks Started.
func TestStartedClosesAtStart(t *testing.T) {
	r := newRig(t)
	select {
	case <-r.d.Started():
		t.Fatal("Started closed before a trigger")
	default:
	}
	r.run(t.Context())
	r.d.Signal()
	recv(t, "Started", r.d.Started())
	r.d.Signal()
	r.finished(t)
}

// panicked checks that one record tells of a panic in step, with the type of its value
// and with place in its stack, and that no record has the value, which may hold a part of
// a request or a secret.
func (r *rig) panicked(t *testing.T, step, place, value string) {
	t.Helper()
	if n := r.logs.count("ERROR drain step panicked", "step="+step, "panic_type=string", place); n != 1 {
		t.Errorf("%d records of a panic in the step %s with the stack of its place, want 1", n, step)
	}
	if n := r.logs.count(value); n != 0 {
		t.Errorf("%d records have the value of the panic in the step %s", n, step)
	}
}

// TestPartFailuresDoNotStopTheDrain checks that a part's error is logged
// and the Drain goes on with exit 0, and that a panicking step is logged,
// the next steps still run and the exit code is 1.
func TestPartFailuresDoNotStopTheDrain(t *testing.T) {
	r := newRig(t, func(r *rig, c *Config) {
		r.lock.err = errors.New("holder.json: read-only file system")
		c.Stops = []Step{
			{Name: "admin", Run: func(context.Context) error { panic("admin shutdown broke") }},
			{Name: "components", Run: func(context.Context) error { r.ev.add("step:components"); return nil }},
		}
		c.Steps = []Step{
			{Name: "state store", Run: func(context.Context) error { panic("the flush broke") }},
			{Name: "telemetry", Run: func(context.Context) error { r.ev.add("step:telemetry"); return nil }},
		}
	})
	r.run(t.Context())
	r.d.Signal()
	r.d.Signal()
	if code := r.finished(t); code != setting.ExitRuntime {
		t.Errorf("exit code = %d, want %d after a panicking step", code, setting.ExitRuntime)
	}
	for _, next := range []string{"step:components@", "step:telemetry@"} {
		if !r.ev.has(next) {
			t.Errorf("%s after a panicking one did not run", next)
		}
	}
	if n := r.logs.count("WARN drain step failed", "step=lock", "read-only file system"); n != 1 {
		t.Errorf("%d lock failure records, want 1", n)
	}
	for step, value := range map[string]string{"admin": "admin shutdown broke", "state store": "the flush broke"} {
		r.panicked(t, step, "drain.TestPartFailuresDoNotStopTheDrain.", value)
	}

	ok := newRig(t, func(r *rig, _ *Config) { r.lock.err = errors.New("busy") })
	ok.run(t.Context())
	ok.d.Signal()
	ok.d.Signal()
	if code := ok.finished(t); code != setting.ExitOK {
		t.Errorf("exit code = %d after a logged part error, want %d", code, setting.ExitOK)
	}
}

// TestLateDrainKeepsTheJitterWindow checks a Drain whose process stalls through
// the end of the accept window: the long-lived streams get what is left of the
// jitter window, so all of them are told by its planned end, ahead of the
// deadline, and at once when nothing is left.
func TestLateDrainKeepsTheJitterWindow(t *testing.T) {
	for _, tc := range []struct {
		name string
		at   time.Duration
		want string
	}{
		{"inside the window", 12 * sec, "goaway 3s@12s"},
		{"past the window", 16 * sec, "goaway 0s@16s"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			r := newRig(t)
			r.run(t.Context())
			r.d.Signal()
			r.waitArmed(t)
			r.clk.Jump(tc.at)
			r.waitArmed(t)
			if !r.ev.has(tc.want) {
				t.Errorf("events %q, want %s", r.ev.all(), tc.want)
			}
			r.d.Signal() // end the test's Drain
			r.finished(t)
		})
	}
}

// TestGoAwayPanicDoesNotStopTheDrain checks that a panic while the
// long-lived streams are told to go away is logged, every wave and the
// deadline still follow, and the exit code is 1.
func TestGoAwayPanicDoesNotStopTheDrain(t *testing.T) {
	r := newRig(t, func(_ *rig, c *Config) { c.GoAway = func(time.Duration) { goroutinetest.Panic() } })
	r.run(t.Context())
	r.d.Handover()
	r.stepWaves(t, 0, Waves)
	r.step(t, 20*sec)
	if code := r.finished(t); code != setting.ExitRuntime {
		t.Errorf("exit code = %d, want %d after a panicking hook", code, setting.ExitRuntime)
	}
	r.panicked(t, "going away", goroutinetest.Place, goroutinetest.Value)
	if !r.ev.has("shard7@") || !r.ev.has("endall@20s") {
		t.Errorf("events %q, want every wave and the deadline", r.ev.all())
	}
}

// brokenSource is a rand.Source that panics.
type brokenSource struct{}

func (brokenSource) Uint64() uint64 { goroutinetest.Panic(); return 0 }

// TestPanicBetweenTheStepsEndsTheDrain has the Drain panic while it plans: Run
// returns, and so the Node goes on to its end, with exit code 1 and a record that
// has the stack of the panic.
func TestPanicBetweenTheStepsEndsTheDrain(t *testing.T) {
	r := newRig(t, func(_ *rig, c *Config) { c.Rand = brokenSource{} })
	r.run(t.Context())
	r.d.Signal()
	if code := r.finished(t); code != setting.ExitRuntime {
		t.Errorf("exit code = %d, want %d after a panic of the Drain", code, setting.ExitRuntime)
	}
	r.panicked(t, "drain", goroutinetest.Place, goroutinetest.Value)
	if code := r.d.Run(t.Context()); code != setting.ExitRuntime {
		t.Errorf("a later Run = %d, want the code of the first, %d", code, setting.ExitRuntime)
	}
}

// brokenLog panics at the record with the message at.
type brokenLog struct {
	*captureHandler
	at string
}

func (h brokenLog) Handle(ctx context.Context, r slog.Record) error {
	if r.Message == h.at {
		goroutinetest.Panic()
	}
	return h.captureHandler.Handle(ctx, r)
}

// TestPanicAtTheDeadlineDoesNotStopTheDrain has the goroutine panic that ends the
// work at the deadline, between two of its actions: the steps with the last writes
// follow, and the exit code is 1.
func TestPanicAtTheDeadlineDoesNotStopTheDrain(t *testing.T) {
	r := newRig(t, func(r *rig, c *Config) { c.Logger = slog.New(brokenLog{r.logs, "drain deadline reached"}) })
	r.run(t.Context())
	r.d.Signal()
	r.d.Signal()
	if code := r.finished(t); code != setting.ExitRuntime {
		t.Errorf("exit code = %d, want %d after a panic at the deadline", code, setting.ExitRuntime)
	}
	r.panicked(t, "end the work", goroutinetest.Place, goroutinetest.Value)
	if !r.ev.has("step:telemetry@") {
		t.Errorf("events %q, want the telemetry step after the panic", r.ev.all())
	}
}

// TestEventSourcesDrain checks that the event sources hear of the Drain as it starts, with
// its deadline, and that what is left of their messages ends where the deadline phase
// begins, before anything else: in time, after a jump, in a Drain that goes straight there,
// and where the context of Run ends.
func TestEventSourcesDrain(t *testing.T) {
	for _, tc := range []struct {
		name  string
		drain func(t *testing.T, r *rig, cancel func())
		until string
		// before is what the Drain does before it tells them.
		before []string
		end    time.Duration
	}{
		{"a stop signal", func(t *testing.T, r *rig, _ func()) {
			r.d.Signal()
			r.stepWaves(t, 5*sec, Waves)
			r.step(t, 25*sec)
		}, "25s", []string{"readiness"}, 25 * sec},
		{"a handover", func(t *testing.T, r *rig, _ func()) {
			r.d.Handover()
			r.stepWaves(t, 0, Waves)
			r.step(t, 20*sec)
		}, "20s", []string{"mute", "readiness"}, 20 * sec},
		{"a failure", func(t *testing.T, r *rig, _ func()) {
			r.d.Fail(errors.New("no"))
			r.stepWaves(t, 5*sec, Waves)
			r.step(t, 25*sec)
		}, "25s", []string{"readiness"}, 25 * sec},
		{"a jump", func(t *testing.T, r *rig, _ func()) {
			r.d.Signal()
			r.step(t, 2*sec)
			r.d.Signal()
		}, "25s", []string{"readiness"}, 2 * sec},
		{"a Node that never was ready", func(_ *testing.T, r *rig, _ func()) {
			r.ready.answered, r.lis.bound = false, false
			r.d.Signal()
		}, "0s", []string{"readiness"}, 0},
		{"the end of Run's context", func(t *testing.T, r *rig, cancel func()) {
			r.d.Signal()
			r.step(t, 3*sec)
			cancel()
		}, "25s", []string{"readiness"}, 3 * sec},
	} {
		t.Run(tc.name, func(t *testing.T) {
			r := newRig(t, func(r *rig, c *Config) { c.Sources = &fakeSources{ev: r.ev} })
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			r.run(ctx)
			tc.drain(t, r, cancel)
			r.finished(t)
			got := r.ev.all()
			if start := eventsAt(0, append(tc.before, "sources until "+tc.until)...); !slices.Equal(got[:len(start)], start) {
				t.Errorf("the Drain starts with %q, want %q", got, start)
			}
			end := slices.Index(got, eventsAt(tc.end, "sources end")[0])
			if end < 0 || got[end+1] != eventsAt(tc.end, "stop")[0] || slices.ContainsFunc(got[:end], func(s string) bool { return s == eventsAt(tc.end, "endall")[0] }) {
				t.Errorf("events %q, want the end of the messages where the deadline phase begins", got)
			}
		})
	}
}

// TestEventSourcesPanicDoesNotStopTheDrain checks that a fault in the event sources leaves
// the rest of the Drain as it is, and shows in the exit code.
func TestEventSourcesPanicDoesNotStopTheDrain(t *testing.T) {
	r := newRig(t, func(_ *rig, c *Config) { c.Sources = (*fakeSources)(nil) })
	r.run(t.Context())
	r.d.Signal()
	r.d.Signal()
	if code := r.finished(t); code != setting.ExitRuntime {
		t.Errorf("exit code = %d, want %d", code, setting.ExitRuntime)
	}
	want := eventsAt(0, "readiness", "stopping", "source", "lock")
	r.wantEvents(t, append(want, deadlineEvents(0)...))
	if n := r.logs.count("ERROR drain step panicked", "step=event sources"); n != 2 {
		t.Errorf("%d panic records, want 2", n)
	}
}

// TestOptionalPartsMayBeMissing checks a Drainer without Notifier, lock,
// source, long-lived streams, parts to stop or steps, as in a process that
// holds no lock.
func TestOptionalPartsMayBeMissing(t *testing.T) {
	r := newRig(t, func(_ *rig, c *Config) {
		c.Notifier, c.Lock, c.StopSource, c.GoAway, c.Stops, c.Steps = nil, nil, nil, nil, nil, nil
	})
	r.run(t.Context())
	r.d.Handover()
	r.waitArmed(t)
	r.d.Signal()
	r.d.Signal()
	if code := r.finished(t); code != setting.ExitOK {
		t.Errorf("exit code = %d, want %d", code, setting.ExitOK)
	}
	want := eventsAt(0, "readiness")
	want = append(want, eventsAt(0, "stop")...)
	want = append(want, deadlineEvents(0)[:len(deadlineEvents(0))-2]...)
	r.wantEvents(t, want)
}
