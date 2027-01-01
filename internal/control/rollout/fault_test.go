// Copyright 2027 Revington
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
	"github.com/ravindu-rev/ruralz/internal/goroutine/goroutinetest"
	"github.com/ravindu-rev/ruralz/internal/signed"
)

// breakingCompiler panics the first time that it compiles a Revision, and finds the
// same codes in every one afterwards.
type breakingCompiler struct {
	fixedCompiler
	asked atomic.Int64
}

// Codes implements Compiler.
func (c *breakingCompiler) Codes(ctx context.Context, d controlstore.Digest, content []byte) ([]string, error) {
	if c.asked.Add(1) == 1 {
		goroutinetest.Panic()
	}
	return c.fixedCompiler.Codes(ctx, d, content)
}

// TestCheckFault has what a pass checks beside itself panic: the check gave nothing, as
// one that failed for another reason, and runs again.
func TestCheckFault(t *testing.T) {
	t.Run("an external gate", func(t *testing.T) {
		asked := 0
		w, _, _ := gatedWorld(t, gated(5*time.Minute, time.Minute, "latency"), func(string, time.Time) (float64, error) {
			if asked++; asked == 1 {
				goroutinetest.Panic()
			}
			return 1, nil
		})
		logger, log := goroutinetest.NewLog()
		w.e.log = logger
		b := w.build("prod", commit("b"), "content b")
		w.until("asked", time.Minute, func() bool { return asked == 1 })
		r := w.last("eu")
		if note := w.term.notes[r.ID]; len(note.External) != 1 || note.External[0].Error != errPanicked.Error() {
			t.Errorf("the gate's value is %+v, want the error %q", note.External, errPanicked)
		}
		log.Fault(t, "rollout check panic recovered")
		w.until("complete", time.Hour, w.is("eu", b, fleet.RolloutComplete))
		if w.term.querying != 0 {
			t.Errorf("%d queries count as running", w.term.querying)
		}
	})
	t.Run("a refused Revision", func(t *testing.T) {
		w, _ := servedWorld(t, 4, nil)
		c := &breakingCompiler{fixedCompiler: fixedCompiler{[]string{"RZ-CFG-045"}}}
		w.options = func(o *Options) { o.Compiler = c }
		w.elect()
		logger, log := goroutinetest.NewLog()
		w.e.log = logger
		b := w.build("prod", commit("b"), "content b")
		w.all(b, fault{nack: "RZ-CFG-045", claims: true})
		w.until("rolled back", 5*time.Minute, w.is("eu", b, fleet.RolloutRolledBack))
		log.Fault(t, "rollout check panic recovered")
		if n := c.asked.Load(); n != 2 {
			t.Errorf("the Revision was compiled %d times, want twice", n)
		}
	})
}

// breakingKeys is a custody whose signer panics once a test broke it.
type breakingKeys struct {
	Keys
	broken atomic.Bool
}

// Signer implements Keys.
func (k *breakingKeys) Signer() (signed.Signer, error) {
	if k.broken.CompareAndSwap(true, false) {
		goroutinetest.Panic()
	}
	return k.Keys.Signer()
}

// one is a metrics store where every query returns 1.
type one struct{}

// query implements querier.
func (one) query(context.Context, string) (float64, error) { return 1, nil }

// TestLeadFault has a pass, and what runs beside the passes, panic outside of a check:
// both end, the panic goes on in Lead, and operators are told that the replica does not
// lead.
func TestLeadFault(t *testing.T) {
	gone := func(t *testing.T, w *world) {
		t.Helper()
		goroutinetest.Within(t, "an operator's request", func() {
			if _, err := w.e.Drift(t.Context()); codeOf(err) != "RZ-CP-004" {
				t.Errorf("Drift after the panic = %v, want RZ-CP-004", err)
			}
		})
	}
	t.Run("a pass", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			w, _ := servedWorld(t, 4, nil)
			c, k := &stuckCompiler{asked: make(chan struct{}, 1)}, &breakingKeys{}
			w.options = func(o *Options) { k.Keys, o.Keys, o.Compiler = o.Keys, k, c }
			w.elect()
			w.term.End()
			w.term = nil
			ended := goroutinetest.Run(t, "Lead", func() { w.e.Lead(t.Context()) })
			b := w.build("prod", commit("b"), "content b")
			w.all(b, fault{nack: "RZ-CFG-045", claims: true})
			w.run("checking the Revision", 2*time.Minute, func() bool { return len(c.asked) == 1 })
			k.broken.Store(true)
			w.run("past the check", time.Minute, c.ended.Load)
			goroutinetest.Check(t, ended())
			gone(t, w)
		})
	})
	t.Run("a job", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			w, _ := servedWorld(t, 60, gated(5*time.Minute, time.Minute, "latency"))
			w.query = one{}
			w.options = func(o *Options) { o.Clock = goroutinetest.OnUse(w.clk, goroutinetest.PanicIn("(*Term).ask.func1")) }
			w.elect()
			w.term.End()
			w.term = nil
			over := make(chan struct{})
			ended := goroutinetest.Run(t, "Lead", func() {
				defer close(over)
				w.e.Lead(t.Context())
			})
			w.build("prod", commit("b"), "content b")
			w.run("past the query", 2*time.Minute, func() bool {
				select {
				case <-over:
					return true
				default:
					return false
				}
			})
			goroutinetest.Check(t, ended())
			gone(t, w)
		})
	})
}
