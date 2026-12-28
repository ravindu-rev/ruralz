// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package drain

import (
	"context"
	"testing"
	"time"

	"github.com/ravindu-rev/ruralz/internal/gateway/setting"
)

// until waits until the Drain recorded event, "<what>@<offset>".
func (r *rig) until(t *testing.T, event string) {
	t.Helper()
	deadline := time.After(10 * time.Second)
	for !r.ev.has(event) {
		select {
		case <-deadline:
			t.Fatalf("no event %s among %q", event, r.ev.all())
		case <-time.After(time.Millisecond):
		}
	}
}

// ending waits until the deadline phase of a Drain, whose deadline is at
// offset deadline, waits for its work: the timers of EndWindow and of
// EndBound, one for the work and one for the steps, are armed.
func (r *rig) ending(t *testing.T, deadline time.Duration) {
	t.Helper()
	ctx, stop := context.WithTimeout(t.Context(), 10*time.Second)
	defer stop()
	if err := r.clk.BlockUntilDue(ctx, r.at(deadline+EndWindow)); err != nil {
		t.Fatalf("no timer at the end of the window; events %q", r.ev.all())
	}
	if err := r.clk.BlockUntilAllDue(ctx, r.at(deadline+EndBound), 2); err != nil {
		t.Fatalf("no two timers at the bound; events %q", r.ev.all())
	}
}

// flushing has the Drain's only step be a flush that takes all its time, and
// records when that is over.
func flushing(r *rig, c *Config) {
	c.Steps = []Step{{Name: "telemetry", Run: func(ctx context.Context) error {
		r.ev.add("step:telemetry")
		<-ctx.Done()
		r.ev.add("flushed")
		return nil
	}}}
}

// slowed has the parts of a Drain, the admin server's shutdown included, end
// as s says.
func slowed(s slow) func(*rig, *Config) {
	return func(r *rig, c *Config) {
		r.lis.slow = s
		c.Retirer = &fakeRetirer{ev: r.ev, slow: s}
		c.Stops = []Step{{Name: "admin", Run: func(ctx context.Context) error {
			r.ev.add("step:admin")
			return s.wait(ctx, "admin")
		}}}
	}
}

// lingers is a slow in which part ends with its context alone, as a wait does
// for a request that never ends.
func lingers(part string) slow {
	return func(ctx context.Context, p string) error {
		if p != part {
			return nil
		}
		<-ctx.Done()
		return ctx.Err()
	}
}

// TestEndingIsBounded checks what a Drain does with work that is slow to end
// ("Drain timeline defaults"): the connections left close 1.5 s after the
// deadline, and the steps, which are the last State Store writes and
// telemetry, begin once everything has ended, 2 s after the deadline at the
// latest whatever has not, so 3 s at least are theirs.
func TestEndingIsBounded(t *testing.T) {
	const deadline = 25 * sec
	type move struct {
		to    time.Duration
		event string
	}
	for _, tt := range []struct {
		name string
		// part is the slow one, which takes its time as slow says; without one it
		// does not even end with its context.
		part string
		slow func(r *rig) slow
		// moves are the times the clock goes to, and what comes then.
		moves []move
		// closed is when the listeners close their connections, "" for not before
		// the steps.
		closed string
	}{
		{
			name: "a request that ends by itself", part: "retirer",
			slow: func(r *rig) slow {
				return func(_ context.Context, part string) error {
					if part == "retirer" {
						<-r.clk.NewTimer(sec).C()
					}
					return nil
				}
			},
			moves: []move{{26 * sec, "step:telemetry@26s"}}, closed: "26s",
		},
		{
			name: "a request that ends with its connection", part: "retirer",
			slow: func(r *rig) slow {
				return func(ctx context.Context, part string) error {
					if part == "retirer" && !r.ev.has("close@") {
						<-ctx.Done()
						return ctx.Err()
					}
					return nil
				}
			},
			moves: []move{{26500 * time.Millisecond, "step:telemetry@26.5s"}}, closed: "26.5s",
		},
		{
			name: "a request that never ends", part: "retirer", slow: func(*rig) slow { return lingers("retirer") },
			moves:  []move{{26500 * time.Millisecond, "retirer@26.5s"}, {27 * sec, "step:telemetry@27s"}},
			closed: "26.5s",
		},
		{
			name: "a request that its callback waits for", part: "endall", slow: func(*rig) slow { return lingers("endall") },
			moves: []move{{26500 * time.Millisecond, "step:telemetry@26.5s"}}, closed: "26.5s",
		},
		{
			name: "a connection that never ends", part: "shutdown", slow: func(*rig) slow { return lingers("shutdown") },
			moves: []move{{26500 * time.Millisecond, "step:telemetry@26.5s"}}, closed: "26.5s",
		},
		{
			name: "an admin request that never ends", part: "step:admin", slow: func(*rig) slow { return lingers("admin") },
			moves: []move{{27 * sec, "step:telemetry@27s"}}, closed: "25s",
		},
		{name: "accepting that does not stop", part: "stop", moves: []move{{27 * sec, "step:telemetry@27s"}}},
		{name: "callbacks that do not return", part: "endall", moves: []move{{27 * sec, "step:telemetry@27s"}}},
		{name: "snapshots that are never freed", part: "retirer", moves: []move{{27 * sec, "step:telemetry@27s"}}},
		{name: "listeners that do not shut down", part: "shutdown", moves: []move{{27 * sec, "step:telemetry@27s"}}},
		{name: "listeners that do not close", part: "close", moves: []move{{27 * sec, "step:telemetry@27s"}}, closed: "25s"},
		{name: "an admin server that does not stop", part: "admin", moves: []move{{27 * sec, "step:telemetry@27s"}}, closed: "25s"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			stuck := make(chan struct{})
			defer close(stuck)
			begun := tt.part
			r := newRig(t, func(r *rig, c *Config) {
				s := slow(func(_ context.Context, part string) error {
					// The Drain stops accepting twice: at 5 s and at its deadline.
					if part == tt.part && !r.clk.Now().Before(r.at(deadline)) {
						<-stuck
					}
					return nil
				})
				if tt.slow != nil {
					s = tt.slow(r)
				} else if tt.part == "admin" {
					begun = "step:admin"
				}
				slowed(s)(r, c)
				flushing(r, c)
			})
			r.run(t.Context())
			r.d.Signal()
			r.stepWaves(t, 5*sec, Waves)
			r.step(t, deadline)
			r.until(t, begun+"@25s")
			r.ending(t, deadline)
			for _, m := range tt.moves {
				r.clk.Set(r.at(m.to))
				r.until(t, m.event)
			}
			if tt.closed == "" && r.ev.has("close@") || tt.closed != "" && !r.ev.has("close@"+tt.closed) {
				t.Errorf("events %q, want the listeners closed at %q", r.ev.all(), tt.closed)
			}
			r.clk.Set(r.at(ExitBound))
			r.until(t, "flushed@30s")
			if code := r.finished(t); code != setting.ExitOK {
				t.Errorf("exit code = %d, want %d", code, setting.ExitOK)
			}
			late := 0
			if tt.moves[len(tt.moves)-1].to == deadline+EndBound {
				late = 1
			}
			if n := r.logs.count("WARN drain goes on without the work that still ends"); n != late {
				t.Errorf("%d records of a Drain that goes on without its work, want %d", n, late)
			}
		})
	}
}

// TestEndingBoundOfEveryDrain checks that the bound of the work counts from
// the deadline of every kind of Drain, which is the jump after a second stop
// signal and the start of a Drain that skips its windows.
func TestEndingBoundOfEveryDrain(t *testing.T) {
	for _, tt := range []struct {
		name     string
		mod      func(*rig, *Config)
		start    func(t *testing.T, r *rig)
		deadline time.Duration
	}{
		{name: "stop signal", deadline: 25 * sec, start: func(t *testing.T, r *rig) {
			t.Helper()
			r.d.Signal()
			r.stepWaves(t, 5*sec, Waves)
			r.step(t, 25*sec)
		}},
		{name: "handover", deadline: 20 * sec, start: func(t *testing.T, r *rig) {
			t.Helper()
			r.d.Handover()
			r.stepWaves(t, 0, Waves)
			r.step(t, 20*sec)
		}},
		{name: "second stop signal", deadline: 2 * sec, start: func(t *testing.T, r *rig) {
			t.Helper()
			r.d.Signal()
			r.step(t, 2*sec)
			r.d.Signal()
		}},
		{name: "never ready", deadline: 0, start: func(t *testing.T, r *rig) {
			t.Helper()
			r.d.Signal()
		}, mod: func(r *rig, _ *Config) { r.ready.answered, r.lis.bound = false, false }},
	} {
		t.Run(tt.name, func(t *testing.T) {
			r := newRig(t, func(r *rig, c *Config) {
				slowed(lingers("retirer"))(r, c)
				flushing(r, c)
				if tt.mod != nil {
					tt.mod(r, c)
				}
			})
			r.run(t.Context())
			tt.start(t, r)
			at := func(what string, d time.Duration) string { return what + "@" + (tt.deadline + d).String() }
			r.until(t, at("retirer", 0))
			r.ending(t, tt.deadline)
			r.clk.Set(r.at(tt.deadline + EndWindow))
			r.until(t, at("close", EndWindow))
			r.until(t, at("retirer", EndWindow))
			r.clk.Set(r.at(tt.deadline + EndBound))
			r.until(t, at("step:telemetry", EndBound))
			r.clk.Set(r.at(tt.deadline + FlushBound))
			r.until(t, at("flushed", FlushBound))
			r.finished(t)
		})
	}
}

// TestDrainWaitsForWhatStillEnds checks work that is still ending when the
// steps are over: Run returns once it has ended, and at the exit bound
// whatever has not.
func TestDrainWaitsForWhatStillEnds(t *testing.T) {
	for _, ends := range []bool{true, false} {
		name := "it ends"
		if !ends {
			name = "it does not end"
		}
		t.Run(name, func(t *testing.T) {
			stuck := make(chan struct{})
			r := newRig(t, slowed(func(_ context.Context, part string) error {
				if part == "endall" {
					<-stuck
				}
				return nil
			}))
			r.run(t.Context())
			r.d.Signal()
			r.d.Signal()
			r.until(t, "endall@0s")
			r.ending(t, 0)
			r.clk.Set(r.at(EndBound))
			r.until(t, "step:telemetry@2s")
			select {
			case <-r.code:
				t.Fatal("Run returned while its work still ends")
			case <-time.After(20 * time.Millisecond):
			}
			if ends {
				close(stuck)
			} else {
				defer close(stuck)
				r.clk.Set(r.at(FlushBound))
			}
			if code := r.finished(t); code != setting.ExitOK {
				t.Errorf("exit code = %d, want %d", code, setting.ExitOK)
			}
			if got := r.ev.has("close@2s"); got != ends {
				t.Errorf("events %q; the listeners closed = %t, want %t", r.ev.all(), got, ends)
			}
		})
	}
}

// TestContextEndBoundsTheEnding checks a Drain whose Run context ends before
// the deadline: its work has EndBound from then, not from the deadline that
// was planned.
func TestContextEndBoundsTheEnding(t *testing.T) {
	stuck := make(chan struct{})
	defer close(stuck)
	r := newRig(t, slowed(func(_ context.Context, part string) error {
		if part == "endall" {
			<-stuck
		}
		return nil
	}))
	ctx, cancel := context.WithCancel(t.Context())
	r.run(ctx)
	r.d.Signal()
	r.step(t, 3*sec)
	r.waitArmed(t)
	cancel()
	r.until(t, "endall@3s")
	due, stop := context.WithTimeout(t.Context(), 10*time.Second)
	defer stop()
	if err := r.clk.BlockUntilDue(due, r.at(3*sec+EndBound)); err != nil {
		t.Fatalf("no timer 2 s after the context ended; events %q", r.ev.all())
	}
	r.clk.Set(r.at(3*sec + EndBound))
	r.until(t, "step:telemetry@5s")
	r.finished(t)
}
