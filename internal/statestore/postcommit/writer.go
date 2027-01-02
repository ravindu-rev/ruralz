// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package postcommit

import (
	"context"

	"github.com/ravindu-rev/ruralz/internal/goroutine"
	"github.com/ravindu-rev/ruralz/internal/goroutine/faultlog"
	"github.com/ravindu-rev/ruralz/internal/statestore"
)

// classAt returns the class whose turn t is: settlement first and
// invalidations second in every round of three, then stores in four
// rounds of five and Plugin writes in the fifth.
func classAt(t uint64) statestore.WriteClass {
	switch i := t % Turns; {
	case i%3 == 0:
		return statestore.ClassSettle
	case i%3 == 1:
		return statestore.ClassInvalidate
	case i == Turns-1:
		return statestore.ClassPlugin
	default:
		return statestore.ClassStore
	}
}

// next takes the next turn and pops one batch from its class, or from
// the first non-empty class after it; 0 means every class is empty.
func (q *Queue) next(dst []item) (int, statestore.WriteClass) {
	t := q.turn.Add(1) - 1
	for i := range uint64(Turns) {
		cl := classAt(t + i)
		if n := q.classes[cl-1].pop(dst, q.depth()); n > 0 {
			return n, cl
		}
	}
	return 0, 0
}

// nextSemantic pops one batch of the semantic class, whose writer takes no
// turn.
func (q *Queue) nextSemantic(dst []item) (int, statestore.WriteClass) {
	return q.classes[statestore.ClassSemantic-1].pop(dst, q.depth()), statestore.ClassSemantic
}

// run is one writer: it writes the batches of up to batch writes that next
// finds until ctx ends, waiting on wake when next finds none.
func (q *Queue) run(ctx context.Context, batch int, wake <-chan struct{}, next func(dst []item) (int, statestore.WriteClass)) {
	items := make([]item, batch)
	writes := make([]*statestore.Write, batch)
	defer q.abandon(ctx, items)
	for ctx.Err() == nil {
		n, cl := next(items)
		if n == 0 {
			select {
			case <-ctx.Done():
			case <-wake:
			}
			continue
		}
		if q.Len() > 0 {
			// More work: wake another writer before this one is busy.
			q.signal(cl)
		}
		q.write(ctx, cl, items[:n], writes)
	}
}

// abandon drops the writes that are left in items, those of a writer that a
// panic ends, so a flush does not wait for them.
func (q *Queue) abandon(ctx context.Context, items []item) {
	for i := range items {
		if it := items[i]; it.b != nil {
			items[i] = item{}
			q.drop(ctx, it)
		}
	}
}

// write sends one batch of class cl, one Store.Write per Target in the
// order the Targets first appear, then settles every write and takes it out of
// items.
func (q *Queue) write(ctx context.Context, cl statestore.WriteClass, items []item, writes []*statestore.Write) {
	var taken uint64 // bit i: items[i] was sent; len(items) <= 64
	for i := range items {
		if taken&(1<<i) != 0 {
			continue
		}
		b := items[i].b
		group := writes[:0]
		for j := i; j < len(items); j++ {
			if taken&(1<<j) == 0 && items[j].b == b {
				taken |= 1 << j
				group = append(group, items[j].w)
			}
		}
		q.send(ctx, b.t, group)
		clear(group)
		for j := i; j < len(items); j++ {
			if items[j].b == b {
				q.settle(ctx, cl, items[j])
				items[j] = item{}
			}
		}
	}
}

// send calls t.Write; a panic fails every write the target left without
// an outcome, and is logged by its type alone: its value may hold a client's
// data.
func (q *Queue) send(ctx context.Context, t Target, batch []*statestore.Write) {
	for _, w := range batch {
		w.Err, w.Applied = nil, false
	}
	defer goroutine.Catch(func(f goroutine.Fault) {
		for _, w := range batch {
			if w.Err == nil && !w.Applied {
				w.Err = statestore.ErrFailed
			}
		}
		q.log.ErrorContext(ctx, "post-commit write panicked", faultlog.Attrs(f)...)
	})
	t.Write(ctx, batch)
}

// settle ends one written item: an invalidation that failed (RZ-STS-001,
// RZ-STS-002) is queued again once, and dropped when it fails again or
// cannot be queued; a write the store skipped (breaker open, not
// attempted, unsupported) is dropped at once; every other outcome is
// final. A dropped write is counted.
func (q *Queue) settle(ctx context.Context, cl statestore.WriteClass, it item) {
	if err := it.w.Err; err != nil {
		switch err.Failure() {
		case statestore.FailTimeout, statestore.FailError:
			if cl == statestore.ClassInvalidate {
				if !it.retry {
					it.retry = true
					if q.classes[cl-1].push(it, &q.closed, q.depth()) {
						q.signal(cl)
						return
					}
				}
				q.dropped(it.w.Kind.WriteLabel())
			}
		default:
			q.dropped(it.w.Kind.WriteLabel())
		}
	}
	q.observe(ctx, it.w)
	it.b.t.Release()
	q.done(1)
}

// observe tells the Observer of a Semantic Cache store what became of it. A
// panic of the Observer is logged, and the writer goes on.
func (q *Queue) observe(ctx context.Context, w *statestore.Write) {
	if w.Semantic == nil || w.Semantic.Observer == nil {
		return
	}
	defer goroutine.Catch(func(f goroutine.Fault) {
		q.log.ErrorContext(ctx, "post-commit observer panicked", faultlog.Attrs(f)...)
	})
	w.Semantic.Observer.SemanticStored(w.Semantic, w.Err)
}
