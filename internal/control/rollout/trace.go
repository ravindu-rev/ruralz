// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package rollout

import (
	"context"
	"time"

	"github.com/ravindu-rev/ruralz/internal/config/revision"
	"github.com/ravindu-rev/ruralz/internal/control/fleet"
	"github.com/ravindu-rev/ruralz/internal/telemetry/tracing"
	"github.com/ravindu-rev/ruralz/internal/ulid"
)

// Tracer records the spans of batches, as the telemetry runtime's tracer
// does while traces are exported.
type Tracer interface {
	RecordBatch(ctx context.Context, b tracing.RolloutBatch)
}

// Outcomes of a batch, the values of ruralz.outcome on its span.
const (
	// batchPassed: the next batch was dispatched, or the Rollout completed.
	batchPassed = "passed"
	// batchFailed: the Rollout failed while the batch ran.
	batchFailed = "failed"
	// batchRolledBack: an operator rolled the Rollout back while it ran.
	batchRolledBack = "rolled-back"
)

// trace records the span of the batch that ended as a Rollout changed, if
// one did.
func (t *Term) trace(ctx context.Context, before, r fleet.Rollout) {
	b, end, outcome, ok := ended(before, r)
	if !ok || t.e.o.Tracer == nil {
		return
	}
	s, err := t.batch(ctx, before, b)
	if err != nil {
		t.failed(ctx, "the spans of rollout "+r.ID, err)
		return
	}
	s.End, s.Outcome = end, outcome
	if outcome == batchFailed {
		s.Failed, s.Code = true, r.Code
	}
	t.e.o.Tracer.RecordBatch(ctx, s)
}

// batch describes batch b of a Rollout, the last one dispatched.
func (t *Term) batch(ctx context.Context, r fleet.Rollout, b int) (tracing.RolloutBatch, error) {
	id, err := ulid.Parse(r.ID)
	if err != nil {
		return tracing.RolloutBatch{}, err
	}
	rev, err := revision.Parse(r.Digest.String())
	if err != nil {
		return tracing.RolloutBatch{}, err
	}
	plan, err := t.plan(ctx, r.Plan)
	if err != nil {
		return tracing.RolloutBatch{}, err
	}
	start, end := span(plan, b)
	return tracing.RolloutBatch{
		Trace: id, Start: r.BatchAt, Cluster: r.Cluster, Environment: r.Environment, Rollout: r.ID,
		Revision: rev.Short(), Batch: b, Nodes: end - start,
	}, nil
}

// ended returns the batch, zero the first, that ended as a Rollout changed
// from before to r, when, and its outcome: at the dispatch of the next one,
// when the Rollout completes, or when it was decided to revert it, which
// holds from the assignment of the previous Revision on. The batch of a
// paused Rollout goes on.
func ended(before, r fleet.Rollout) (batch int, at time.Time, outcome string, ok bool) {
	if before.Dispatched == 0 || before.State.Terminal() || (before.Revert != nil && before.Revert.Seq != 0) {
		return 0, time.Time{}, "", false
	}
	batch = before.Dispatched - 1
	switch {
	case r.Dispatched > before.Dispatched:
		return batch, r.BatchAt, batchPassed, true
	case r.State == fleet.RolloutComplete:
		return batch, r.UpdatedAt, batchPassed, true
	case r.Revert == nil || (r.Revert.Seq == 0 && !r.State.Terminal()):
		return 0, time.Time{}, "", false
	case r.Revert.By != "":
		return batch, r.Revert.At, batchRolledBack, true
	default:
		return batch, r.Revert.At, batchFailed, true
	}
}
