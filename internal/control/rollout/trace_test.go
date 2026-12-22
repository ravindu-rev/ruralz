// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package rollout

import (
	"context"
	"fmt"
	"testing"
	"time"

	"github.com/ravindu-rev/ruralz/internal/control/fleet"
	"github.com/ravindu-rev/ruralz/internal/telemetry/tracing"
	"github.com/ravindu-rev/ruralz/internal/ulid"
)

// spans keeps the recorded batches.
type spans struct{ all []tracing.RolloutBatch }

// RecordBatch implements Tracer.
func (s *spans) RecordBatch(_ context.Context, b tracing.RolloutBatch) { s.all = append(s.all, b) }

// traced returns a Cluster of 40 Nodes on a first Revision whose Rollouts
// are canaries from now on, and what is recorded of their batches.
func traced(t *testing.T) (*world, *spans) {
	t.Helper()
	w, _ := servedWorld(t, 40, baked(10, 2*time.Minute))
	s := &spans{}
	w.options = func(o *Options) { o.Tracer = s }
	w.elect()
	return w, s
}

// want checks what was recorded of a Rollout's batches: that they share the
// Rollout's trace, follow each other without a gap from its start on, and
// ended so.
func (s *spans) want(t *testing.T, r fleet.Rollout, end time.Time, outcomes ...string) {
	t.Helper()
	id, err := ulid.Parse(r.ID)
	if err != nil {
		t.Fatal(err)
	}
	if len(s.all) != len(outcomes) {
		t.Fatalf("%d batches are recorded, want %d: %+v", len(s.all), len(outcomes), s.all)
	}
	start := r.StartedAt
	for i, b := range s.all {
		if b.Trace != id || b.Rollout != r.ID || b.Cluster != "eu" || b.Environment != "prod" || b.Revision != "rev-"+r.Digest.String()[7:19] {
			t.Errorf("batch %d is recorded as %+v, want it of rollout %s", i, b, r.ID)
		}
		if b.Batch != i || b.Outcome != outcomes[i] || b.Failed != (outcomes[i] == batchFailed) {
			t.Errorf("batch %d is recorded as batch %d, %s, failed %v, want %s", i, b.Batch, b.Outcome, b.Failed, outcomes[i])
		}
		if !b.Start.Equal(start) || !b.End.After(b.Start) {
			t.Errorf("batch %d runs from %s to %s, want from %s on", i, b.Start, b.End, start)
		}
		start = b.End
	}
	if !start.Equal(end) {
		t.Errorf("the last batch ends at %s, want %s", start, end)
	}
}

// TestBatchSpans records each batch once it ended, over all its time: one
// that an operator paused and resumed, and one that another leader
// dispatched, as any other.
func TestBatchSpans(t *testing.T) {
	w, s := traced(t)
	b := w.build("prod", commit("b"), "content b")
	w.until("in its canary", time.Minute, w.is("eu", b, fleet.RolloutCanary))
	id := w.last("eu").ID
	if _, err := w.e.PauseRollout(t.Context(), id, operator("omar")); err != nil {
		t.Fatal(err)
	}
	w.pass(time.Minute)
	if _, err := w.e.ResumeRollout(t.Context(), id, operator("omar")); err != nil {
		t.Fatal(err)
	}
	if len(s.all) != 0 {
		t.Fatalf("a batch that runs is recorded: %+v", s.all)
	}
	w.until("in its second batch", 10*time.Minute, func() bool { return w.last("eu").Dispatched == 2 })
	w.elect()
	w.until("complete", 10*time.Minute, w.is("eu", b, fleet.RolloutComplete))
	w.pass(time.Minute)
	r := w.last("eu")
	s.want(t, r, r.UpdatedAt, batchPassed, batchPassed, batchPassed, batchPassed)
	if n := []int{s.all[0].Nodes, s.all[1].Nodes, s.all[2].Nodes, s.all[3].Nodes}; fmt.Sprint(n) != "[4 9 9 18]" {
		t.Errorf("the batches hold %v Nodes", n)
	}
}

// TestSpansOfRevertedBatches ends the last batch of a reverted Rollout when
// the revert was decided, once, with the code that failed it, or as rolled
// back by an operator.
func TestSpansOfRevertedBatches(t *testing.T) {
	t.Run("refused", func(t *testing.T) {
		w, s := traced(t)
		b := w.build("prod", commit("b"), "content b")
		w.compiler.codes[b] = []string{"RZ-CFG-045"}
		w.all("eu", b, fault{nack: "RZ-CFG-045", claims: true})
		w.until("rolled back", 5*time.Minute, w.is("eu", b, fleet.RolloutRolledBack))
		r := w.last("eu")
		s.want(t, r, r.Revert.At, batchFailed)
		if s.all[0].Code != "RZ-CFG-045" {
			t.Errorf("the batch failed with the code %q", s.all[0].Code)
		}
	})
	t.Run("by an operator", func(t *testing.T) {
		w, s := traced(t)
		b := w.build("prod", commit("b"), "content b")
		w.until("in its second batch", 10*time.Minute, func() bool { return w.last("eu").Dispatched == 2 })
		w.pass(10 * time.Second)
		if _, err := w.e.RollbackRollout(t.Context(), w.last("eu").ID, operator("omar")); err != nil {
			t.Fatal(err)
		}
		w.until("rolled back", 5*time.Minute, w.is("eu", b, fleet.RolloutRolledBack))
		r := w.last("eu")
		s.want(t, r, r.Revert.At, batchPassed, batchRolledBack)
	})
	t.Run("with nothing to return to", func(t *testing.T) {
		w := newWorld(t)
		s := &spans{}
		w.options = func(o *Options) { o.Tracer = s }
		w.environment("prod", nil)
		w.cluster("eu", "prod", nil)
		w.join("eu", 3)
		a := w.build("prod", commit("a"), "content a")
		w.compiler.codes[a] = []string{"RZ-CFG-045"}
		w.all("eu", a, fault{nack: "RZ-CFG-045", claims: true})
		w.until("rolled back", 5*time.Minute, w.is("eu", a, fleet.RolloutRolledBack))
		r := w.last("eu")
		s.want(t, r, r.Revert.At, batchFailed)
	})
}

// TestEndedBatches covers what no change of a Rollout ends twice or too
// early.
func TestEndedBatches(t *testing.T) {
	at := time.Date(2026, 12, 1, 10, 0, 0, 0, time.UTC)
	running := fleet.Rollout{State: fleet.RolloutProgressing, Dispatched: 2, Batches: 4, BatchAt: at}
	with := func(r fleet.Rollout, change func(*fleet.Rollout)) fleet.Rollout {
		change(&r)
		return r
	}
	decided := with(running, func(r *fleet.Rollout) { r.Revert = &fleet.Revert{At: at.Add(time.Minute)} })
	assigned := with(running, func(r *fleet.Rollout) { r.Revert = &fleet.Revert{At: at.Add(time.Minute), Seq: 7} })
	for _, test := range []struct {
		name       string
		before, to fleet.Rollout
		want       string
	}{
		{"the first dispatch", fleet.Rollout{State: fleet.RolloutPending}, with(running, func(r *fleet.Rollout) { r.Dispatched = 1 }), ""},
		{"a gate window that opened", running, with(running, func(r *fleet.Rollout) { r.WindowAt = at }), ""},
		{"a pause", running, with(running, func(r *fleet.Rollout) { r.State = fleet.RolloutPaused }), ""},
		{"a revert that is decided only", running, decided, ""},
		{"a revert that is dropped again", decided, with(running, func(r *fleet.Rollout) { r.State = fleet.RolloutPaused }), ""},
		{"a revert that is assigned", decided, assigned, batchFailed},
		{"a revert that is signed again", assigned, with(running, func(r *fleet.Rollout) { r.Revert = &fleet.Revert{At: at.Add(time.Minute), Seq: 9} }), ""},
		{"the end of a revert", assigned, with(assigned, func(r *fleet.Rollout) { r.State = fleet.RolloutRolledBack }), ""},
		{"the next dispatch", running, with(running, func(r *fleet.Rollout) { r.Dispatched, r.BatchAt = 3, at.Add(time.Minute) }), batchPassed},
		{"the completion", running, with(running, func(r *fleet.Rollout) { r.State, r.UpdatedAt = fleet.RolloutComplete, at.Add(time.Minute) }), batchPassed},
	} {
		b, end, outcome, ok := ended(test.before, test.to)
		if ok != (test.want != "") || outcome != test.want || (ok && (b != 1 || !end.Equal(at.Add(time.Minute)))) {
			t.Errorf("%s ends batch %d at %s: %q, %v, want %q", test.name, b, end, outcome, ok, test.want)
		}
	}
}

// TestSpansOfARotation records a reverted batch once though a new online key
// signs its revert again.
func TestSpansOfARotation(t *testing.T) {
	w, s := traced(t)
	b := w.build("prod", commit("b"), "content b")
	w.until("on its canary Nodes", time.Minute, func() bool { return w.last("eu").Digest == b && !w.last("eu").WindowAt.IsZero() })
	w.all("eu", w.last("eu").Previous, fault{silent: true})
	if _, err := w.e.RollbackRollout(t.Context(), w.last("eu").ID, operator("omar")); err != nil {
		t.Fatal(err)
	}
	w.until("reverting", time.Minute, func() bool { return w.last("eu").Revert.Seq != 0 })
	seq := w.last("eu").Revert.Seq
	held, _ := w.onlineKeys()
	w.anchor(false, held[0], w.nextKey())
	w.until("signed again", 2*time.Minute, func() bool { return w.last("eu").Revert.Seq > seq })
	w.until("ended", 10*time.Minute, func() bool { return w.last("eu").State.Terminal() })
	r := w.last("eu")
	s.want(t, r, r.Revert.At, batchRolledBack)
}
