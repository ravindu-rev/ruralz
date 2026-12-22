// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package rollout

import (
	"context"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/ravindu-rev/ruralz/internal/control/fleet"
	"github.com/ravindu-rev/ruralz/internal/controlstore"
)

// lead has a new leader run its engine's loop, with its goroutines, as a
// replica does, and returns what ends the term and waits for the loop.
func (w *world) lead() func() {
	w.t.Helper()
	w.elect()
	w.term.End()
	w.term = nil
	ctx, cancel := context.WithCancel(w.t.Context())
	done := make(chan struct{})
	go func() {
		defer close(done)
		w.e.Lead(ctx)
	}()
	return func() {
		cancel()
		<-done
	}
}

// run lets time pass under a leader's own loop until something holds, at
// most limit. It takes the bubble of synctest.Test: each step begins once
// the loop waits for its timer and the background work of its last pass
// ended or waits too, so that no goroutine a busy machine runs late misses
// the time a test gives it.
func (w *world) run(what string, limit time.Duration, holds func() bool) {
	w.t.Helper()
	end := w.now().Add(limit)
	for synctest.Wait(); !holds(); synctest.Wait() {
		if !w.now().Before(end) {
			w.t.Fatalf("after %s: not %s\n%s", limit, what, w.describe())
		}
		w.clk.Advance(w.every)
		w.servers()
		w.live.notify()
	}
}

// fixedCompiler finds the same codes in every Revision.
type fixedCompiler struct{ codes []string }

// Codes implements Compiler.
func (c fixedCompiler) Codes(context.Context, controlstore.Digest, []byte) ([]string, error) {
	return c.codes, nil
}

// Compare implements Compiler.
func (fixedCompiler) Compare(context.Context, Content, Content) (Impact, error) {
	return Impact{}, nil
}

// TestLead runs Rollouts with the engine's own loop: one that an operator
// pauses and resumes meanwhile completes, and one whose Revision Nodes
// refuse is rolled back once the background work reproduced it. The next
// leader goes on with the third.
func TestLead(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		w, a := servedWorld(t, 40, baked(10, 2*time.Minute))
		w.options = func(o *Options) { o.Compiler = fixedCompiler{[]string{"RZ-CFG-045"}} }
		end := w.lead()
		b := w.build("prod", commit("b"), "content b")
		w.run("in its canary", 2*time.Minute, w.is("eu", b, fleet.RolloutCanary))
		r := w.last("eu")
		if got, err := w.e.PauseRollout(t.Context(), r.ID, operator("omar")); err != nil || got.State != fleet.RolloutPaused {
			t.Fatalf("PauseRollout = %s, %v", got.State, err)
		}
		if got, err := w.e.ResumeRollout(t.Context(), r.ID, operator("omar")); err != nil || got.State != fleet.RolloutCanary {
			t.Fatalf("ResumeRollout = %s, %v", got.State, err)
		}
		w.run("complete", 20*time.Minute, w.is("eu", b, fleet.RolloutComplete))

		c := w.build("prod", commit("c"), "content c")
		w.all("eu", c, fault{nack: "RZ-CFG-045", claims: true})
		w.run("rolled back", 5*time.Minute, w.is("eu", c, fleet.RolloutRolledBack))

		d := w.build("prod", commit("d"), "content d")
		w.run("in its canary", 2*time.Minute, w.is("eu", d, fleet.RolloutCanary))
		end()
		end = w.lead()
		defer end()
		w.run("complete", 20*time.Minute, w.is("eu", d, fleet.RolloutComplete))
		w.run("run by every Node", time.Minute, func() bool { return w.running("eu", d) == 40 })
		if n := len(w.rollouts("eu")); n != 4 {
			t.Errorf("%d Rollouts, want those of %s and three more", n, a)
		}
	})
}

// paced is a Store that says when each pass of a loop begins.
type paced struct {
	Store
	began chan struct{}
	n     atomic.Int64
}

// Changed implements Store: the loop asks once a pass.
func (p *paced) Changed() <-chan struct{} {
	ch := p.Store.Changed()
	p.n.Add(1)
	p.began <- struct{}{}
	return ch
}

// TestLeadPacesItsPasses starts a pass when committed state or what Nodes
// report changed, when background work ended, or when time alone may change
// an answer, but never sooner than 250 ms after the last one began.
func TestLeadPacesItsPasses(t *testing.T) {
	w := newWorld(t)
	p := &paced{began: make(chan struct{}, 100)}
	w.options = func(o *Options) { p.Store, o.Store = o.Store, p }
	defer w.lead()()
	due := func(at time.Time) {
		t.Helper()
		if err := w.clk.BlockUntilDue(t.Context(), at); err != nil {
			t.Fatal(err)
		}
	}
	began := func(n int64) {
		t.Helper()
		<-p.began
		if got := p.n.Load(); got != n {
			t.Fatalf("pass %d began, want pass %d", got, n)
		}
	}
	// What a pass is due for by time alone: the next sweep.
	last := w.now()
	sweep := last.Add(sweepEvery)
	began(1)
	n := int64(1)
	for name, change := range map[string]func(){
		"a commit":      func() { w.put("other", "key", w.now()) },
		"a report":      w.live.notify,
		"an ended work": w.e.wake,
	} {
		due(last.Add(passEvery))
		change()
		w.clk.Advance(passEvery - 1)
		if got := p.n.Load(); got != n {
			t.Fatalf("%s starts pass %d within %s", name, got, passEvery)
		}
		w.clk.Advance(1)
		last = w.now()
		n++
		began(n)
	}
	due(last.Add(passEvery))
	w.clk.Advance(passEvery)
	due(sweep)
	w.clk.Set(sweep.Add(-1))
	if got := p.n.Load(); got != n {
		t.Fatalf("pass %d began without a reason", got)
	}
	w.clk.Set(sweep)
	began(n + 1)
}

// stuckCompiler never answers.
type stuckCompiler struct {
	fixedCompiler
	asked chan struct{}
	ended atomic.Bool
}

// Codes implements Compiler.
func (c *stuckCompiler) Codes(ctx context.Context, _ controlstore.Digest, _ []byte) ([]string, error) {
	c.asked <- struct{}{}
	<-ctx.Done()
	c.ended.Store(true)
	return nil, ctx.Err()
}

// TestLeadEndsWithItsTerm: the end of a term stops the background work it
// started, and Lead returns only after it. Operators are then told that
// this replica does not lead, and its next term starts anew.
func TestLeadEndsWithItsTerm(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		w, _ := servedWorld(t, 4, nil)
		c := &stuckCompiler{asked: make(chan struct{}, 1)}
		w.options = func(o *Options) { o.Compiler = c }
		end := w.lead()
		b := w.build("prod", commit("b"), "content b")
		w.all("eu", b, fault{nack: "RZ-CFG-045", claims: true})
		w.run("asked to reproduce the NACK", 2*time.Minute, func() bool { return len(c.asked) == 1 })
		<-c.asked
		end()
		if !c.ended.Load() {
			t.Error("Lead returned before the work it started ended")
		}
		if _, err := w.e.Drift(t.Context()); codeOf(err) != "RZ-CP-004" {
			t.Errorf("Drift between two terms = %v, want RZ-CP-004", err)
		}
		ctx, cancel := context.WithCancel(t.Context())
		done := make(chan struct{})
		go func() {
			defer close(done)
			w.e.Lead(ctx)
		}()
		w.run("asked again in the next term", 2*time.Minute, func() bool { return len(c.asked) == 1 })
		if _, err := w.e.Drift(t.Context()); err != nil {
			t.Errorf("Drift in the next term = %v", err)
		}
		cancel()
		<-done
	})
}
