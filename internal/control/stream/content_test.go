// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package stream

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"strings"
	"sync"
	"testing"

	"github.com/ravindu-rev/ruralz/internal/clock/clocktest"
	"github.com/ravindu-rev/ruralz/internal/config/canonical"
	"github.com/ravindu-rev/ruralz/internal/config/delta"
	"github.com/ravindu-rev/ruralz/internal/control/fleet"
	"github.com/ravindu-rev/ruralz/internal/controlstore"
	"github.com/ravindu-rev/ruralz/internal/controlstream"
)

// shelf is a content store whose reads the test counts, fails and holds.
type shelf struct {
	mu      sync.Mutex
	objects map[controlstore.Digest]controlstore.Object
	reads   map[controlstore.Digest]int
	// hold blocks every read until it is closed, nil for none.
	hold chan struct{}
}

// Content reads an object.
func (s *shelf) Content(ctx context.Context, d controlstore.Digest) (controlstore.Object, error) {
	s.mu.Lock()
	s.reads[d]++
	hold := s.hold
	s.mu.Unlock()
	if hold != nil {
		select {
		case <-hold:
		case <-ctx.Done():
			return controlstore.Object{}, ctx.Err()
		}
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	o, ok := s.objects[d]
	if !ok {
		return controlstore.Object{}, controlstore.ErrNotFound
	}
	return o, nil
}

// put stores an object.
func (s *shelf) put(o controlstore.Object) controlstore.Digest {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.objects[o.Digest()] = o
	return o.Digest()
}

// count returns how often an object was read.
func (s *shelf) count(d controlstore.Digest) int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.reads[d]
}

// woken is a waker a test waits for.
type woken chan struct{}

func (w woken) wake() {
	select {
	case w <- struct{}{}:
	default:
	}
}

// loaded is a contents under test with its workers.
type loaded struct {
	*contents
	t     *testing.T
	clk   *clocktest.Fake
	shelf *shelf
}

func newLoaded(t *testing.T) *loaded {
	t.Helper()
	l := &loaded{t: t, clk: clocktest.New(testStart()), shelf: &shelf{objects: map[controlstore.Digest]controlstore.Object{}, reads: map[controlstore.Digest]int{}}}
	l.contents = newContents(l.shelf, l.clk, slog.New(slog.DiscardHandler))
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() {
		defer close(done)
		l.run(ctx)
	}()
	t.Cleanup(func() {
		cancel()
		<-done
	})
	return l
}

// revisionOf returns a Revision object of resources.
func revisionOf(resources ...string) controlstore.Object {
	return controlstore.Object{
		Kind: controlstore.KindRevision, Format: canonical.Format,
		Data: []byte(`{"format":"` + canonical.Format + `","resources":[` + strings.Join(resources, ",") + `]}`),
	}
}

// held waits until a Revision's content is there, and holds it.
func (l *loaded) held(d controlstore.Digest) ([]byte, error) {
	l.t.Helper()
	w := make(woken, 1)
	for {
		data, err := l.hold(d, w)
		if !errors.Is(err, errLoading) {
			return data, err
		}
		<-w
	}
}

// changed waits until a change is there.
func (l *loaded) changed(base, target controlstore.Digest) change {
	l.t.Helper()
	w := make(woken, 1)
	for {
		if ch, ok := l.change(base, target, w); ok {
			return ch
		}
		<-w
	}
}

// TestContentIsReadOnce: every stream that asks for a Revision while it is
// read waits for that one read, is woken once and shares its bytes.
func TestContentIsReadOnce(t *testing.T) {
	const streams = 50
	l := newLoaded(t)
	hold := make(chan struct{})
	l.shelf.hold = hold
	d := l.shelf.put(revisionOf(upstream("orders", "v1", 1000)))
	wakers := make([]woken, streams)
	for i := range wakers {
		wakers[i] = make(woken, 1)
		if _, err := l.size(d, wakers[i]); !errors.Is(err, errLoading) {
			t.Fatalf("stream %d: %v, want it to wait", i, err)
		}
	}
	close(hold)
	var first []byte
	for i, w := range wakers {
		<-w
		data, err := l.hold(d, w)
		if err != nil {
			t.Fatalf("stream %d: %v", i, err)
		}
		if first == nil {
			first = data
		}
		if &data[0] != &first[0] {
			t.Fatal("a stream has bytes of its own")
		}
		if n, err := l.size(d, w); err != nil || n != len(data) {
			t.Errorf("the size is %d, %v, want %d", n, err, len(data))
		}
	}
	if got := l.shelf.count(d); got != 1 {
		t.Errorf("the content was read %d times", got)
	}
	for range streams {
		l.release(d)
	}
	if _, err := l.held(d); err != nil || l.shelf.count(d) != 1 {
		t.Errorf("idle content was read again: %v", err)
	}
}

// TestContentIsReadAgain: content that could not be read is an error for
// whoever asks within five seconds, and read again after.
func TestContentIsReadAgain(t *testing.T) {
	l := newLoaded(t)
	o := revisionOf(upstream("orders", "v1", 10))
	d := o.Digest()
	for range 3 {
		if _, err := l.held(d); !errors.Is(err, controlstore.ErrNotFound) {
			t.Fatalf("content that is not there: %v", err)
		}
	}
	if got := l.shelf.count(d); got != 1 {
		t.Errorf("read %d times within five seconds", got)
	}
	l.shelf.put(o)
	l.clk.Advance(contentRetry)
	if data, err := l.held(d); err != nil || len(data) != len(o.Data) {
		t.Errorf("once it is there: %d bytes, %v", len(data), err)
	}
	plan := l.shelf.put(controlstore.Object{Kind: controlstore.KindDiff, Format: "x", Data: []byte("{}")})
	if _, err := l.held(plan); err == nil || !strings.Contains(err.Error(), "not a Revision") {
		t.Errorf("content that is no Revision: %v", err)
	}
}

// TestIdleContentIsBounded: of the content no stream sends the least
// recently used goes past 64 MiB, and never content a stream holds.
func TestIdleContentIsBounded(t *testing.T) {
	const size = 20 << 20
	l := newLoaded(t)
	digests := make([]controlstore.Digest, 5)
	for i := range digests {
		digests[i] = l.shelf.put(controlstore.Object{Kind: controlstore.KindRevision, Format: canonical.Format, Data: append(make([]byte, size), byte(i))})
	}
	if _, err := l.held(digests[0]); err != nil {
		t.Fatal(err)
	}
	for _, d := range digests[1:] {
		if _, err := l.held(d); err != nil {
			t.Fatal(err)
		}
		l.release(d)
	}
	// The first is held, the second is the oldest of the idle ones.
	l.mu.Lock()
	idle, kept := 0, map[controlstore.Digest]bool{}
	for d, e := range l.revisions {
		kept[d] = true
		if e.refs == 0 {
			idle += len(e.val)
		}
	}
	l.mu.Unlock()
	if idle > maxIdleContent || !kept[digests[0]] || kept[digests[1]] || !kept[digests[4]] {
		t.Errorf("%d bytes are idle, kept %v", idle, kept)
	}
	// What was forgotten is read again, its size is not.
	if n, err := l.size(digests[1], make(woken, 1)); err != nil || n != size+1 {
		t.Errorf("the size of forgotten content: %d, %v", n, err)
	}
	if _, err := l.held(digests[1]); err != nil || l.shelf.count(digests[1]) != 2 {
		t.Errorf("forgotten content was read %d times: %v", l.shelf.count(digests[1]), err)
	}
}

// TestChange: the change between two Revisions is computed once for every
// stream, is large past 1 MiB, and is large, so a Snapshot carries it, when
// a Revision cannot be read.
func TestChange(t *testing.T) {
	l := newLoaded(t)
	one := revisionOf(upstream("orders", "v1", 10), upstream("users", "v1", 10))
	two := revisionOf(upstream("orders", "v2", 10))
	big := revisionOf(upstream("orders", "v1", controlstream.MaxChunkBytes), upstream("users", "v1", 10))
	base, target, large := l.shelf.put(one), l.shelf.put(two), l.shelf.put(big)
	ch := l.changed(base, target)
	if ch.large || len(ch.ops) != 2 || ch.size <= 0 {
		t.Fatalf("the change = %+v", ch)
	}
	ops := make([]delta.Op, len(ch.ops))
	for i, op := range ch.ops {
		ops[i] = delta.Op{Kind: op.GetKind(), Name: op.GetName(), Replace: op.GetReplace()}
	}
	if got, err := delta.Apply(one.Data, ops); err != nil || string(got) != string(two.Data) {
		t.Errorf("the change leads to %s, %v", got, err)
	}
	for range 5 {
		l.changed(base, target)
	}
	if a, b := l.shelf.count(base), l.shelf.count(target); a != 1 || b != 1 {
		t.Errorf("the Revisions were read %d and %d times", a, b)
	}
	if ch := l.changed(base, large); !ch.large || len(ch.ops) != 0 || ch.size <= controlstream.MaxChunkBytes {
		t.Errorf("a change over 1 MiB = %v of %d bytes with %d ops", ch.large, ch.size, len(ch.ops))
	}
	if ch := l.changed(revisionOf(upstream("orders", "v0", 1)).Digest(), target); !ch.large {
		t.Error("a change from a Revision that is not there has ops")
	}
}

// TestChangesAreBounded: the changes remembered are the last ones used.
func TestChangesAreBounded(t *testing.T) {
	l := newLoaded(t)
	target := l.shelf.put(revisionOf(upstream("orders", "v2", 10)))
	bases := make([]controlstore.Digest, maxDeltas+10)
	for i := range bases {
		bases[i] = l.shelf.put(revisionOf(upstream("orders", fmt.Sprintf("a%d", i), 10)))
		l.changed(bases[i], target)
		l.changed(bases[0], target)
	}
	l.mu.Lock()
	n, first := len(l.changes), l.changes[pair{base: bases[0], target: target}]
	l.mu.Unlock()
	if n > maxDeltas+1 || first == nil {
		t.Errorf("%d changes are remembered, the one in use %v", n, first != nil)
	}
	if got := l.shelf.count(bases[0]); got != 1 {
		t.Errorf("the change in use was computed %d times", got)
	}
}

// TestPlans: a Rollout's plan is read once for every stream, forgotten once
// no Cluster names it, and one that does not read is asked for again.
func TestPlans(t *testing.T) {
	l := newLoaded(t)
	node := newNodeID(t)
	object := must(fleet.Plan{Rollout: "r1", Nodes: []string{node}, Batches: []fleet.Batch{{End: 1, Digest: controlstore.Sum([]byte("x"))}}}.Object())(t)
	d := l.shelf.put(object)
	read := func(d controlstore.Digest) *fleet.PlanIndex {
		l.plan(d, make(woken, 1))
		waitFor(t, "the plan to be read", func() bool {
			l.mu.Lock()
			defer l.mu.Unlock()
			return l.plans[d].ready
		})
		ix, _ := l.plan(d, make(woken, 1))
		return ix
	}
	first := read(d)
	if first == nil || read(d) != first || l.shelf.count(d) != 1 {
		t.Fatalf("the plan was read %d times", l.shelf.count(d))
	}
	l.keepPlans(map[controlstore.Digest]bool{d: true})
	if read(d) != first {
		t.Error("a plan in use was forgotten")
	}
	l.keepPlans(nil)
	if read(d) == first || l.shelf.count(d) != 2 {
		t.Error("a plan no Cluster names is kept")
	}
	garbled := l.shelf.put(controlstore.Object{Kind: object.Kind, Format: object.Format, Data: []byte("{")})
	if one, again := read(garbled), read(garbled); one != nil || again != nil || l.shelf.count(garbled) != 1 {
		t.Errorf("a plan that does not parse was read %d times within five seconds", l.shelf.count(garbled))
	}
	l.clk.Advance(contentRetry)
	if read(garbled) != nil || l.shelf.count(garbled) != 2 {
		t.Errorf("a plan that does not parse was read %d times after five seconds, want 2", l.shelf.count(garbled))
	}
}
