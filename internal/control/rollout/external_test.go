// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package rollout

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/ravindu-rev/ruralz/internal/control/fleet"
	"github.com/ravindu-rev/ruralz/internal/controlstore"
	"github.com/ravindu-rev/ruralz/pkg/config/v1alpha1"
)

// metricsFake is the metrics store: it answers each query with what the
// test's function gives for the time since the query was first asked in the
// Rollout looked at.
type metricsFake struct {
	w      *world
	answer func(promql string, at time.Time) (float64, error)
	// asked are the times each query ran at.
	asked map[string][]time.Time
}

// query implements querier.
func (m *metricsFake) query(_ context.Context, promql string) (float64, error) {
	m.asked[promql] = append(m.asked[promql], m.w.now())
	return m.answer(promql, m.w.now())
}

// gated returns canary Rollout settings with external gates, each with a
// maximum of 1.
func gated(bake, every time.Duration, names ...string) *v1alpha1.ClusterRollout {
	s := baked(10, bake)
	for _, n := range names {
		one := 1.0
		s.Gates = append(s.Gates, v1alpha1.RolloutGate{
			Name: n, Prometheus: v1alpha1.PrometheusQuery{Query: "query_" + n}, Threshold: v1alpha1.GateThreshold{Max: &one}, Interval: v1alpha1.Duration(every),
		})
	}
	return s
}

// gatedWorld starts a world whose Cluster rolls out behind external gates
// that a metrics store answers.
func gatedWorld(t *testing.T, spec *v1alpha1.ClusterRollout, answer func(string, time.Time) (float64, error)) (*world, *metricsFake, controlstore.Digest) {
	t.Helper()
	w, a := servedWorld(t, 60, spec)
	m := &metricsFake{w: w, answer: answer, asked: map[string][]time.Time{}}
	w.query = m
	w.e.query = m
	return w, m, a
}

// TestExternalGatesHold asks each external gate when the window of every
// batch opens, at its interval and once the window ended, and goes on only
// while every value holds.
func TestExternalGatesHold(t *testing.T) {
	w, m, _ := gatedWorld(t, gated(5*time.Minute, time.Minute, "latency", "saturation"), func(string, time.Time) (float64, error) { return 1, nil })
	b := w.build("prod", commit("b"), "content b")
	w.until("in the canary's window", time.Minute, func() bool { return w.last("eu").Digest == b && !w.last("eu").WindowAt.IsZero() })
	opened := w.last("eu").WindowAt
	w.until("past the canary", 10*time.Minute, func() bool { return w.last("eu").Dispatched == 2 })
	if n := w.now().Sub(opened); n > 5*time.Minute+2*w.every {
		t.Errorf("the canary took %s, want its bake of 5 minutes", n)
	}
	for _, q := range []string{"query_latency", "query_saturation"} {
		var at []time.Duration
		for _, x := range m.asked[q] {
			at = append(at, x.Sub(opened))
		}
		if want := []time.Duration{0, time.Minute, 2 * time.Minute, 3 * time.Minute, 4 * time.Minute, 5 * time.Minute}; !slices.Equal(at, want) {
			t.Errorf("%s ran at %v of the canary's window, want %v", q, at, want)
		}
	}
	w.until("complete", 10*time.Minute, w.is("eu", b, fleet.RolloutComplete))
	r := w.last("eu")
	if len(r.Gates) != 4 {
		t.Fatalf("%d gates are kept, want one for each batch", len(r.Gates))
	}
	for i, g := range r.Gates {
		if g.Outcome != fleet.GatePassed || len(g.External) != 2 {
			t.Fatalf("gate %d is %+v", i, g)
		}
		for j, name := range []string{"latency", "saturation"} {
			if v := g.External[j]; v.Name != name || v.Value != "1" || !v.Holds || v.Error != "" || v.At.IsZero() {
				t.Errorf("gate %d keeps the value %+v", i, v)
			}
		}
	}
	// A batch's window of 45 s has its first and its last query.
	if n := len(m.asked["query_latency"]); n != 6+3*2 {
		t.Errorf("the query ran %d times, want 6 for the canary and 2 for each of 3 batches", n)
	}
}

// TestExternalGatesBreak reverts the Rollout for one value of any external
// gate that does not hold, in whichever window it is read.
func TestExternalGatesBreak(t *testing.T) {
	least := func() *v1alpha1.ClusterRollout {
		s := gated(5*time.Minute, time.Minute, "requests")
		half := 0.5
		s.Gates[0].Threshold = v1alpha1.GateThreshold{Min: &half}
		return s
	}
	tests := map[string]struct {
		spec *v1alpha1.ClusterRollout
		// batch is the one whose window reads the value, once after the
		// given time in it.
		batch  int
		after  time.Duration
		value  float64
		well   float64
		reason string
	}{
		"in the canary":       {spec: gated(5*time.Minute, time.Minute, "latency", "saturation"), after: 2 * time.Minute, value: 1.25, well: 1, reason: "the canary gate failed: the value 1.25 of external gate latency does not hold"},
		"as the canary ends":  {spec: gated(5*time.Minute, time.Minute, "latency"), after: 5 * time.Minute, value: 2, reason: "the canary gate failed: the value 2 of external gate latency does not hold"},
		"in the second batch": {spec: gated(time.Minute, 20*time.Second, "latency"), batch: 1, after: 20 * time.Second, value: 7, reason: "the gate of batch 2 failed: the value 7 of external gate latency does not hold"},
		"below a minimum":     {spec: least(), after: time.Minute, value: 0.499, well: 0.5, reason: "the canary gate failed: the value 0.499 of external gate requests does not hold"},
	}
	for name, test := range tests {
		t.Run(name, func(t *testing.T) {
			var w *world
			w, m, a := gatedWorld(t, test.spec, nil)
			m.answer = func(promql string, at time.Time) (float64, error) {
				r := w.last("eu")
				if promql == "query_"+test.spec.Gates[0].Name && r.Dispatched == test.batch+1 && at.Sub(r.WindowAt) == test.after {
					return test.value, nil
				}
				return test.well, nil
			}
			b := w.build("prod", commit("b"), "content b")
			w.until("ended", time.Hour, func() bool { return w.last("eu").Digest == b && w.last("eu").State.Terminal() })
			r := w.last("eu")
			if r.State != fleet.RolloutRolledBack || r.Reason != test.reason || r.Dispatched != test.batch+1 {
				t.Errorf("the Rollout is %s at batch %d for %q, want rolled-back at %d for %q", r.State, r.Dispatched, r.Reason, test.batch+1, test.reason)
			}
			g := r.Gates[len(r.Gates)-1]
			if g.Outcome != fleet.GateFailed || g.Batch != test.batch || g.External[0].Holds || g.External[0].Value != format(test.value) {
				t.Errorf("the gate's result is %+v", g)
			}
			if w.running("eu", a) != 60 {
				t.Errorf("%d of 60 Nodes run the previous Revision", w.running("eu", a))
			}
		})
	}
}

// TestExternalGateWithoutValue holds the window open past its end while an
// external gate returns no value, then pauses the Rollout: a store that is
// not there tells nothing against the Revision, so nothing is reverted.
func TestExternalGateWithoutValue(t *testing.T) {
	const why = "query the metrics store: connection refused"
	down := errors.New(why)
	t.Run("never", func(t *testing.T) {
		w, _, _ := gatedWorld(t, gated(5*time.Minute, time.Minute, "latency"), func(string, time.Time) (float64, error) { return 0, down })
		b := w.build("prod", commit("b"), "content b")
		w.until("in the window", time.Minute, func() bool { return w.last("eu").Digest == b && !w.last("eu").WindowAt.IsZero() })
		opened := w.last("eu").WindowAt
		w.pass(5*time.Minute + 30*time.Second)
		if n := (*w.e.notes.Load())[w.last("eu").ID]; n.Waiting != "external gate latency has no value yet" || len(n.External) != 1 || n.External[0].Error != why {
			t.Errorf("past its end the gate waits for %+v", n)
		}
		w.until("paused", time.Hour, w.is("eu", b, fleet.RolloutPaused))
		if took := w.now().Sub(opened); took < 10*time.Minute || took > 10*time.Minute+2*w.every {
			t.Errorf("the Rollout paused after %s, want the window of 5 minutes and 5 more", took)
		}
		r := w.last("eu")
		if g := r.Gates[len(r.Gates)-1]; g.Outcome != fleet.GateNoValue || g.External[0].Error != why || g.External[0].Holds || r.Reason != "external gate latency has no value: "+why || r.Revert != nil {
			t.Errorf("the Rollout paused for %q with the gate %+v", r.Reason, g)
		}
		if n := w.running("eu", b); n != 6 {
			t.Errorf("%d Nodes run the Revision, want the 6 of the canary", n)
		}
		// An operator goes on without the gate's say on this batch only.
		if _, err := w.e.ResumeRollout(t.Context(), r.ID, operator("omar")); err != nil {
			t.Fatal(err)
		}
		w.until("paused again", time.Hour, func() bool { return w.last("eu").State == fleet.RolloutPaused })
		r = w.last("eu")
		if r.Dispatched != 2 || r.Gates[len(r.Gates)-2].Outcome != fleet.GateWaived {
			t.Errorf("after the resumption the Rollout paused at batch %d with the gates %+v", r.Dispatched, r.Gates)
		}
	})
	t.Run("long intervals", func(t *testing.T) {
		w, _, _ := gatedWorld(t, gated(time.Minute, 4*time.Minute, "latency"), func(string, time.Time) (float64, error) { return 0, down })
		b := w.build("prod", commit("b"), "content b")
		w.until("in the window", time.Minute, func() bool { return w.last("eu").Digest == b && !w.last("eu").WindowAt.IsZero() })
		opened := w.last("eu").WindowAt
		w.until("paused", time.Hour, w.is("eu", b, fleet.RolloutPaused))
		if took := w.now().Sub(opened); took < 13*time.Minute || took > 13*time.Minute+2*w.every {
			t.Errorf("the Rollout paused after %s, want the window of a minute and three intervals", took)
		}
	})
	t.Run("late", func(t *testing.T) {
		var w *world
		var opened time.Time
		w, m, _ := gatedWorld(t, gated(5*time.Minute, time.Minute, "latency"), nil)
		m.answer = func(_ string, at time.Time) (float64, error) {
			if at.Before(opened.Add(8 * time.Minute)) {
				return 0, down
			}
			return 0.5, nil
		}
		b := w.build("prod", commit("b"), "content b")
		w.until("in the window", time.Minute, func() bool { return w.last("eu").Digest == b && !w.last("eu").WindowAt.IsZero() })
		opened = w.last("eu").WindowAt
		w.until("past the canary", time.Hour, func() bool { return w.last("eu").Dispatched == 2 })
		if took := w.now().Sub(opened); took < 8*time.Minute || took > 9*time.Minute {
			t.Errorf("the canary took %s, want until the store answered after 8 minutes", took)
		}
		w.until("complete", time.Hour, w.is("eu", b, fleet.RolloutComplete))
	})
	t.Run("only between values", func(t *testing.T) {
		w, m, _ := gatedWorld(t, gated(5*time.Minute, time.Minute, "latency"), nil)
		m.answer = func(string, time.Time) (float64, error) {
			if n := len(m.asked["query_latency"]); n == 2 || n == 3 {
				return 0, down
			}
			return 0.5, nil
		}
		b := w.build("prod", commit("b"), "content b")
		w.until("complete", 20*time.Minute, w.is("eu", b, fleet.RolloutComplete))
	})
	t.Run("no store", func(t *testing.T) {
		w, _ := servedWorld(t, 60, gated(time.Minute, time.Minute, "latency"))
		b := w.build("prod", commit("b"), "content b")
		w.until("paused", time.Hour, w.is("eu", b, fleet.RolloutPaused))
		if r := w.last("eu"); r.Reason != "external gate latency has no value: metrics.prometheus.url is not set" {
			t.Errorf("the Rollout paused for %q", r.Reason)
		}
	})
}

// TestExternalGatesAcrossLeaders asks the store again on a new leader, which
// keeps the window and forgets no value that did not hold: that one failed
// the gate with the pass that read it.
func TestExternalGatesAcrossLeaders(t *testing.T) {
	w, m, _ := gatedWorld(t, gated(10*time.Minute, time.Minute, "latency"), func(string, time.Time) (float64, error) { return 1, nil })
	b := w.build("prod", commit("b"), "content b")
	w.until("in the window", time.Minute, func() bool { return w.last("eu").Digest == b && !w.last("eu").WindowAt.IsZero() })
	opened := w.last("eu").WindowAt
	w.pass(4*time.Minute + 30*time.Second)
	w.elect()
	from := w.now()
	w.until("past the canary", time.Hour, func() bool { return w.last("eu").Dispatched == 2 })
	if took := w.now().Sub(opened); took < 10*time.Minute || took > 10*time.Minute+2*w.every {
		t.Errorf("the canary took %s over two leaders, want its bake of 10 minutes", took)
	}
	i := slices.IndexFunc(m.asked["query_latency"], func(at time.Time) bool { return at.After(from) })
	if i < 0 || m.asked["query_latency"][i].Sub(from) > w.every {
		t.Error("the new leader did not ask at once")
	}

	// The value the old leader read last breaks the gate for good.
	m.answer = func(string, time.Time) (float64, error) { return 9, nil }
	w.until("in the second window", time.Minute, func() bool { return !w.last("eu").WindowAt.IsZero() && w.last("eu").Dispatched == 2 })
	w.until("failed", time.Minute, func() bool { return w.last("eu").Revert != nil })
	m.answer = func(string, time.Time) (float64, error) { return 1, nil }
	w.elect()
	w.until("rolled back", 10*time.Minute, w.is("eu", b, fleet.RolloutRolledBack))
}

// TestExternalGatesNeedACanary runs no query for an all-at-once Rollout,
// which has no gate window.
func TestExternalGatesNeedACanary(t *testing.T) {
	spec := gated(time.Minute, time.Minute, "latency")
	all := v1alpha1.RolloutStrategyAllAtOnce
	spec.Strategy = &all
	w, m, _ := gatedWorld(t, spec, func(string, time.Time) (float64, error) { return 9, nil })
	b := w.build("prod", commit("b"), "content b")
	w.until("complete", time.Minute, w.is("eu", b, fleet.RolloutComplete))
	if len(m.asked) != 0 {
		t.Errorf("an all-at-once Rollout asked %v", m.asked)
	}
}

// TestQueriesAreBounded runs at most maxQueries queries at once, and the
// others once some of those ended.
func TestQueriesAreBounded(t *testing.T) {
	names := make([]string, 2*maxQueries+3)
	for i := range names {
		names[i] = fmt.Sprintf("g%02d", i)
	}
	w, m, _ := gatedWorld(t, gated(10*time.Minute, time.Minute, names...), func(string, time.Time) (float64, error) { return 1, nil })
	var running []func(context.Context)
	woken := 0
	w.term.jobs.spawn = func(work func(context.Context)) { running = append(running, work) }
	w.term.jobs.wake = func() { woken++ }
	b := w.build("prod", commit("b"), "content b")
	w.until("in the window", time.Minute, func() bool { return w.last("eu").Digest == b && !w.last("eu").WindowAt.IsZero() })
	w.pass(30 * time.Second)
	if len(running) != maxQueries {
		t.Fatalf("%d queries run at once, want %d", len(running), maxQueries)
	}
	for _, work := range running {
		work(t.Context())
	}
	running = nil
	if woken != maxQueries {
		t.Errorf("%d ended queries woke the leader %d times", maxQueries, woken)
	}
	w.tick()
	if len(running) != maxQueries {
		t.Errorf("%d more queries run, want %d", len(running), maxQueries)
	}
	for n := 0; n < 10 && len(m.asked) < len(names); n++ {
		for _, work := range running {
			work(t.Context())
		}
		running = nil
		w.tick()
	}
	if len(m.asked) != len(names) {
		t.Errorf("%d of %d gates were asked", len(m.asked), len(names))
	}
}

// TestBaselines compares a canary with the Nodes on the previous Revision,
// and with the Cluster's last 15 minutes where those served too little
// since: a Revision no worse than what was there before passes, however bad
// both are.
func TestBaselines(t *testing.T) {
	for name, test := range map[string]struct {
		// before is how the previous Revision fares, and restarted whether
		// its Nodes' counters are young.
		before, after uint64
		restarted     bool
		want          fleet.RolloutState
		from          fleet.BaselineSource
	}{
		"no worse":         {before: 100, after: 100, want: fleet.RolloutComplete, from: fleet.BaselinePrevious},
		"one point worse":  {before: 100, after: 110, want: fleet.RolloutComplete, from: fleet.BaselinePrevious},
		"two points worse": {before: 100, after: 120, want: fleet.RolloutRolledBack, from: fleet.BaselinePrevious},
		"no worse, recent": {before: 100, after: 100, restarted: true, want: fleet.RolloutComplete, from: fleet.BaselineRecent},
		"worse, recent":    {before: 100, after: 200, restarted: true, want: fleet.RolloutRolledBack, from: fleet.BaselineRecent},
	} {
		t.Run(name, func(t *testing.T) {
			w, a := servedWorld(t, 40, baked(10, 5*time.Minute))
			w.all("eu", a, fault{errors: test.before})
			if test.restarted {
				for _, n := range w.of("eu") {
					n.rps = 1
				}
			}
			w.pass(5 * time.Minute)
			if test.restarted {
				for _, n := range w.of("eu") {
					n.status.Counters = nil
				}
			}
			b := w.build("prod", commit("b"), "content b")
			w.all("eu", b, fault{errors: test.after})
			w.until("ended", time.Hour, func() bool { return w.last("eu").Digest == b && w.last("eu").State.Terminal() })
			r := w.last("eu")
			if r.State != test.want || r.Baseline.From != test.from {
				t.Errorf("the Rollout is %s against %+v: %s", r.State, r.Baseline, r.Reason)
			}
			if test.want == fleet.RolloutRolledBack && !strings.Contains(r.Reason, "5xx ratio") {
				t.Errorf("the Rollout ended for %q", r.Reason)
			}
		})
	}
}
