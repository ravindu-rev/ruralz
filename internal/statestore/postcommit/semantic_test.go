// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package postcommit

import (
	"context"
	"errors"
	"slices"
	"strconv"
	"sync"
	"testing"
	"time"

	"github.com/ravindu-rev/ruralz/internal/statestore"
)

// observer is a SemanticObserver that keeps what it is told, by the store's
// completion.
type observer struct {
	mu   sync.Mutex
	told map[string][]string
	// boom makes the next report panic.
	boom bool
}

func (o *observer) SemanticStored(s *statestore.SemanticStore, err *statestore.Error) {
	o.mu.Lock()
	defer o.mu.Unlock()
	if o.told == nil {
		o.told = map[string][]string{}
	}
	what := s.Outcome.String()
	if err != nil {
		what = err.Code()
	}
	id := string(s.Entry.Completion)
	o.told[id] = append(o.told[id], what)
	if o.boom {
		o.boom = false
		panic("observer bug")
	}
}

// of returns what o was told of the store named id.
func (o *observer) of(id string) []string {
	o.mu.Lock()
	defer o.mu.Unlock()
	return slices.Clone(o.told[id])
}

// semantic returns a Semantic Cache store named id that o observes.
func semantic(id string, o statestore.SemanticObserver) *statestore.Write {
	return &statestore.Write{Kind: statestore.OpSemanticSet, Timeout: time.Second, Semantic: &statestore.SemanticStore{
		Entry: statestore.SemanticEntry{Completion: []byte(id)}, Observer: o,
	}}
}

// TestStuckVectorStoresHoldNoSharedWriter checks that Semantic Cache stores
// whose State Store does not answer take no writer from the other classes,
// however many are queued: settlements, invalidations, stores and Plugin
// writes are all written while the semantic writer waits.
func TestStuckVectorStoresHoldNoSharedWriter(t *testing.T) {
	q, _, _ := startedQueue(t, small(2000, 64, DefaultWriters))
	vectors, counters := newTarget(), newTarget()
	vectors.block, vectors.entered = make(chan struct{}), make(chan struct{}, 2000)
	v, c := q.Bind(vectors), q.Bind(counters)
	fill(t, v, semanticC, 64*(DefaultWriters+1), func(i int) *statestore.Write { return semantic(strconv.Itoa(i), nil) })
	<-vectors.entered
	fill(t, c, settleC, 100, func(i int) *statestore.Write { return refund("r" + strconv.Itoa(i)) })
	fill(t, c, invC, 100, func(int) *statestore.Write { return invalidation(1) })
	fill(t, c, storeC, 100, func(i int) *statestore.Write { return store("s"+strconv.Itoa(i), 1) })
	fill(t, c, pluginC, 100, func(i int) *statestore.Write { return refund("p" + strconv.Itoa(i)) })
	waitFor(t, "every other write beside the stuck stores", func() bool { return counters.count.Load() == 400 })
	if got := len(vectors.entered); got != 0 {
		t.Errorf("%d more batches of stores began while one was stuck; one writer has the class", got)
	}
	close(vectors.block)
	waitFor(t, "every store", func() bool { return q.pending.Load() == 0 })
}

// TestVectorStoresWaitForNoOtherClass checks the other side: writers that are
// all held in settlements leave the Semantic Cache its own.
func TestVectorStoresWaitForNoOtherClass(t *testing.T) {
	q, _, _ := startedQueue(t, small(100, 1, 2))
	counters, vectors := newTarget(), newTarget()
	counters.block, counters.entered = make(chan struct{}), make(chan struct{}, 100)
	fill(t, q.Bind(counters), settleC, 5, func(i int) *statestore.Write { return refund(strconv.Itoa(i)) })
	<-counters.entered
	<-counters.entered
	fill(t, q.Bind(vectors), semanticC, 20, func(i int) *statestore.Write { return semantic(strconv.Itoa(i), nil) })
	waitFor(t, "the stores beside stuck settlements", func() bool { return vectors.count.Load() == 20 })
	close(counters.block)
	waitFor(t, "every write", func() bool { return q.pending.Load() == 0 })
}

// TestVectorStoreBatches checks that a batch of the semantic class holds at
// most 8 stores, oldest first, and that the class takes no turn of the
// shared writers.
func TestVectorStoreBatches(t *testing.T) {
	q, _, _, _ := testQueue(t, small(100, 64, 1))
	tg := newTarget()
	fill(t, q.Bind(tg), semanticC, 20, func(i int) *statestore.Write { return semantic(strconv.Itoa(i), nil) })
	if n, cl := q.next(make([]item, 64)); n != 0 {
		t.Fatalf("a shared writer took %d writes of class %d", n, cl)
	}
	q.start(t.Context())
	waitFor(t, "every store", func() bool { return q.pending.Load() == 0 })
	next := 0
	var sizes []int
	for _, b := range tg.batchList() {
		sizes = append(sizes, len(b))
		for _, id := range b {
			if id != strconv.Itoa(next) {
				t.Fatalf("store %s was written in the place of %d", id, next)
			}
			next++
		}
	}
	if !slices.Equal(sizes, []int{8, 8, 4}) {
		t.Errorf("batches of %v stores, want 8, 8 and 4", sizes)
	}
	if err := q.Close(t.Context()); err != nil {
		t.Errorf("Close = %v", err)
	}
}

// TestObserverLearnsOutcomes checks that the Observer of a Semantic Cache
// store is told once what became of it: the outcome the State Store gave,
// the failure of a call, or that the call was not attempted, which alone
// counts as a dropped write.
func TestObserverLearnsOutcomes(t *testing.T) {
	tests := []struct {
		name    string
		answer  func(w *statestore.Write)
		want    string
		dropped uint64
	}{
		{"stored", func(w *statestore.Write) { w.Applied, w.Semantic.Outcome = true, statestore.SemanticStored }, "stored", 0},
		{"at a cap", func(w *statestore.Write) { w.Semantic.Outcome = statestore.SemanticPrincipalBytes }, "principal bytes", 0},
		{"timed out", func(w *statestore.Write) { w.Err = statestore.ErrTimeout }, "RZ-STS-001", 0},
		{"refused by the server", func(w *statestore.Write) { w.Err = statestore.ErrFailed }, "RZ-STS-002", 0},
		{"breaker open", func(w *statestore.Write) { w.Err = statestore.ErrBreakerOpen }, "RZ-STS-003", 1},
		{"not attempted", func(w *statestore.Write) { w.Err = statestore.ErrNotAttempted }, "RZ-STS-004", 1},
		{"no vector search", func(w *statestore.Write) { w.Err = statestore.ErrUnsupported }, "RZ-STS-005", 1},
		{"a panicking driver", func(*statestore.Write) { panic("driver bug") }, "RZ-STS-002", 0},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			q, m, _ := startedQueue(t, small(8, 8, 1))
			tg, o := newTarget(), &observer{}
			tg.answer = tt.answer
			b := q.Bind(tg)
			if !b.Enqueue(semanticC, semantic("a", o)) || !b.Enqueue(semanticC, semantic("unobserved", nil)) {
				t.Fatal("Enqueue refused")
			}
			waitFor(t, "both stores", func() bool { return q.pending.Load() == 0 })
			if got := o.of("a"); !slices.Equal(got, []string{tt.want}) {
				t.Errorf("the observer was told %q, want %q once", got, tt.want)
			}
			if got := m.drops(statestore.OpSemanticSet); got != 2*tt.dropped {
				t.Errorf("semantic_set drops = %d, want %d", got, 2*tt.dropped)
			}
			if tg.refs.Load() != 0 {
				t.Errorf("references left: %d", tg.refs.Load())
			}
		})
	}
}

// TestObserverOfDroppedStores checks the stores that never reach the State
// Store: one that Enqueue refuses is the caller's to count and is reported to
// no Observer, and each that Close leaves unwritten is reported before Close
// returns.
func TestObserverOfDroppedStores(t *testing.T) {
	l := small(8, 8, 1)
	l.Classes[semanticC-1].Items = 2
	q, m, _, _ := testQueue(t, l)
	b, o := q.Bind(newTarget()), &observer{}
	fill(t, b, semanticC, 2, func(i int) *statestore.Write { return semantic(strconv.Itoa(i), o) })
	if b.Enqueue(semanticC, semantic("full", o)) {
		t.Fatal("a full class took a store")
	}
	if !b.Enqueue(storeC, store("s", 1)) {
		t.Fatal("the full class refused a store of the Response Cache")
	}
	ended, cancel := context.WithCancel(t.Context())
	cancel()
	if err := q.Close(ended); !errors.Is(err, context.Canceled) {
		t.Fatalf("Close = %v, want context.Canceled", err)
	}
	for _, id := range []string{"0", "1"} {
		if got := o.of(id); !slices.Equal(got, []string{"RZ-STS-004"}) {
			t.Errorf("store %s: the observer was told %q, want RZ-STS-004 once", id, got)
		}
	}
	if got := o.of("full"); got != nil {
		t.Errorf("the refused store was reported as %q", got)
	}
	if got := m.drops(statestore.OpSemanticSet); got != 3 {
		t.Errorf("semantic_set drops = %d, want 3", got)
	}
}

// TestPanickingObserver checks that a panic of an Observer is logged and
// costs the queue nothing: later stores are written and reported, and no
// reference stays.
func TestPanickingObserver(t *testing.T) {
	q, _, logs := startedQueue(t, small(8, 1, 1))
	tg, o := newTarget(), &observer{boom: true}
	tg.answer = func(w *statestore.Write) { w.Applied, w.Semantic.Outcome = true, statestore.SemanticStored }
	b := q.Bind(tg)
	fill(t, b, semanticC, 3, func(i int) *statestore.Write { return semantic(strconv.Itoa(i), o) })
	waitFor(t, "every store", func() bool { return q.pending.Load() == 0 })
	for i := range 3 {
		if got := o.of(strconv.Itoa(i)); !slices.Equal(got, []string{"stored"}) {
			t.Errorf("store %d was reported as %q, want stored once", i, got)
		}
	}
	if !logs.has("post-commit observer panicked") {
		t.Error("the panic was not logged")
	}
	if tg.refs.Load() != 0 {
		t.Errorf("references left: %d", tg.refs.Load())
	}
}
