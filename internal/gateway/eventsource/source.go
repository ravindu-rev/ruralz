// Copyright 2027 Revington
// SPDX-License-Identifier: Apache-2.0

package eventsource

import (
	"errors"
	"slices"
	"sync"
	"sync/atomic"
	"time"

	"github.com/ravindu-rev/ruralz/internal/gateway/messaging"
	"github.com/ravindu-rev/ruralz/internal/gateway/snapshot"
	"github.com/ravindu-rev/ruralz/internal/goroutine"
	"github.com/ravindu-rev/ruralz/internal/telemetry/catalog"
	"github.com/ravindu-rev/ruralz/internal/telemetry/emit"
	"github.com/ravindu-rev/ruralz/pkg/config/v1alpha1"
)

// maxLeaving is how many consumers of a source on their way out keep another one from
// starting (target). So a source has at most three at a time, however fast one Revision
// follows the other: the one that counts, and two that are to take its place or that end.
const maxLeaving = 2

// source is an event source of the active Revision, or one that is not in it any more and
// still has a consumer on its way out.
type source struct {
	e      *Engine
	name   string
	stripe emit.Stripe
	// looks has a token once there is something new to look at, and fresh is set when that
	// may end what kept a consumer from starting.
	looks chan struct{}
	fresh atomic.Bool
	// metrics are the handles of the newest Revision that has the source.
	metrics atomic.Pointer[emit.EventSourceMetrics]
	log     *lines
	stops   stops
	notes   notes
	// unreserved is set while a message goes on without room in the buffer budget.
	unreserved atomic.Bool
	// shown is what the last look at the source has left, for everybody else.
	shown atomic.Pointer[shown]

	// The goroutine of the source alone uses the rest.

	// face is what the newest Revision that has the source says of it.
	face face
	// cur is the consumer that counts: the source runs while it takes messages. next is
	// to take its place, and is there only beside it.
	cur, next *consumer
	// leaving are the consumers on their way out.
	leaving []*consumer
	// cause is why the last try to start a consumer failed, after tries of them; the next
	// one is due at again.
	cause error
	tries int
	again time.Time
	// down is what event_source_down says of the source.
	down bool
	// reads is whether the source takes messages, as it does or does not since then, and why
	// what keeps it from that, nil where nobody knows.
	reads bool
	since time.Time
	why   error
}

// newSource returns the source src of e, which run keeps.
func newSource(e *Engine, src *snapshot.EventSource) *source {
	s := &source{
		e: e, name: src.Name, stripe: e.c.Snapshots.ConnStripe(), looks: make(chan struct{}, 1), face: faceOf(src), since: e.c.Clock.Now(),
	}
	s.metrics.Store(emit.NoopEventSource())
	s.log = newLines(e.c.Clock, e.c.Log, src.Name, e.work.Fail)
	s.show()
	return s
}

// look has the goroutine of s look at the source again. With fresh it does not wait for
// the next try to start a consumer, since the last one may have failed for something that
// is over.
func (s *source) look(fresh bool) {
	if fresh {
		s.fresh.Store(true)
	}
	select {
	case s.looks <- struct{}{}:
	default:
	}
}

// run keeps the consumers of s in line with the active Revision until nothing is left of
// the source. A fault that is not one of a look at the source ends it, and the Node drains
// (Engine.Run).
func (s *source) run() {
	defer s.log.end()
	defer goroutine.Catch(func(f goroutine.Fault) {
		s.e.work.Fail(f)
		s.quit()
	})
	for !s.settled() || !s.e.forget(s) {
		s.wait()
	}
}

// quit ends the consumers of a source that nobody looks after any more, and returns once
// they are gone. Their messages have the time that they would have in a Hot Reload or a Drain.
func (s *source) quit() {
	s.leave(&s.next, true)
	s.leave(&s.cur, true)
	s.turn(false, nil)
	s.show()
	for s.letGo(); len(s.leaving) > 0; s.letGo() {
		<-s.looks
	}
	s.setDown(false)
	s.e.remove(s)
}

// wait returns once there is something new to look at, or the next try to start a consumer
// is due.
func (s *source) wait() {
	var due <-chan time.Time
	if !s.again.IsZero() {
		t := s.e.c.Clock.NewTimerAt(s.again)
		defer t.Stop()
		due = t.C()
	}
	select {
	case <-s.looks:
	case <-due:
		s.again = time.Time{}
	}
}

// settled is settle with a fault of it recovered, which ends this look at the source and
// not the source: it has failed as a try to start a consumer does, and the next one follows.
func (s *source) settled() (over bool) {
	defer s.show()
	defer goroutine.Catch(func(f goroutine.Fault) {
		s.log.fault(f)
		s.failed(errFault)
	})
	return s.settle()
}

// errFault is why a consumer does not start after a panic.
var errFault = errors.New("the Node has a fault")

// settle brings the consumers of s in line with the active Revision, by the bullet "Hot
// Reload" of docs/architecture/07-multi-protocol.md "Limits of an event source". It
// reports whether the source is not in the Revision and has nothing left.
func (s *source) settle() (over bool) {
	s.letGo()
	if s.fresh.Swap(false) {
		s.again, s.tries = time.Time{}, 0
	}
	snap, unpin := s.pin()
	defer unpin()
	if snap == nil || snap.EventSources[s.name] == nil {
		s.leave(&s.next, true)
		s.leave(&s.cur, true)
		s.cause, s.again = nil, time.Time{}
		s.setDown(false)
		s.turn(false, nil)
		return len(s.leaving) == 0
	}
	src := snap.EventSources[s.name]
	s.face = faceOf(src)
	s.metrics.Store(src.Metrics)
	if s.cur != nil && !s.cur.reads.of(src) {
		// The Revision has no place for the messages of these, and a group that two
		// consumers are in must not read two things.
		s.leave(&s.next, true)
		s.leave(&s.cur, true)
	}
	asks := asksOf(snap, src)
	switch {
	case s.cur.suits(src, asks):
		s.leave(&s.next, false)
		s.cause, s.again, s.tries = nil, time.Time{}, 0
	case s.next.suits(src, asks):
	default:
		s.leave(&s.next, false)
		s.start(snap, src, asks)
	}
	if s.next != nil && (s.cur == nil || s.next.takes() || !s.cur.takes()) {
		if s.cur != nil && s.next.takes() {
			s.log.renewed()
		}
		s.leave(&s.cur, false)
		s.cur, s.next = s.next, nil
	}
	s.report()
	return false
}

// pin returns the active snapshot until unpin; nil when there is none, and during a
// Drain, where no source has a place.
func (s *source) pin() (snap *snapshot.Snapshot, unpin func()) {
	if s.e.isDraining() {
		return nil, func() {}
	}
	rec := &snapshot.PinnedRequest{Cancel: func() {}}
	if snap = s.e.c.Snapshots.Pin(s.stripe, rec); snap == nil {
		return nil, func() {}
	}
	return snap, func() { s.e.c.Snapshots.Unpin(snap, s.stripe, rec) }
}

// start starts a consumer as next, unless one has to be gone before or the next try is
// not due yet. Where the buffer budget has no room for a second consumer of Kafka beside
// the one that it is to replace, that one goes first.
func (s *source) start(snap *snapshot.Snapshot, src *snapshot.EventSource, asks asks) {
	if len(s.leaving) >= maxLeaving || slices.ContainsFunc(s.leaving, func(c *consumer) bool { return c.first }) ||
		s.e.c.Clock.Now().Before(s.again) {
		return
	}
	c, err := s.open(snap, src, asks)
	switch {
	case err == nil:
		s.next, s.cause, s.again, s.tries = c, nil, time.Time{}, 0
	case errors.Is(err, errNoRoom) && len(s.leaving) > 0:
		// The memory of those on their way out comes back soon.
	case errors.Is(err, errNoRoom) && s.cur != nil:
		s.leave(&s.cur, true)
	default:
		s.failed(err)
	}
}

// failed is told that a consumer did not start for err, and puts off the next try.
func (s *source) failed(err error) {
	pace := messaging.SignInAgain()
	if errors.Is(err, errNoRoom) {
		pace = messaging.Reconnect()
	}
	s.tries++
	s.cause, s.again = err, s.e.c.Clock.Now().Add(s.e.pause(pace, s.tries))
}

// leave ends the consumer at, if there is one. Its messages that are at work have the grace
// period, and during a Drain the time of that. With first no other consumer starts before
// it is gone.
func (s *source) leave(at **consumer, first bool) {
	c := *at
	if c == nil {
		return
	}
	var then time.Time
	if !s.e.isDraining() {
		then = s.e.c.Clock.Now().Add(s.e.c.Grace)
	}
	*at, c.first = nil, first
	s.leaving = append(s.leaving, c)
	s.e.work.Go(func() { c.close(then) })
}

// letGo forgets the consumers on their way out that are gone.
func (s *source) letGo() {
	s.leaving = slices.DeleteFunc(s.leaving, func(c *consumer) bool { return c.gone.Load() })
}

// report says whether the source takes messages, and why not: by the consumer that
// counts, and where there is none by what keeps one from starting. Of a source that has
// neither, such as one whose first try to connect is under way, what was true before
// stays. What goes wrong with a second consumer is for the log alone.
func (s *source) report() {
	why := s.cause
	if s.cur != nil {
		why = s.cur.why()
		beside := s.cause
		if s.next != nil {
			beside = s.next.why()
		}
		s.log.beside(beside)
	}
	switch {
	case s.cur != nil && s.cur.takes():
		s.setDown(false)
		s.log.takes()
		s.turn(true, nil)
	case why != nil:
		s.setDown(true)
		s.log.stops(why)
		s.turn(false, why)
	case s.down:
		s.turn(false, s.why)
	case s.cur == nil:
		s.turn(false, errClosing)
	default:
		s.turn(false, nil)
	}
}

// errClosing is why a source takes no messages between two consumers of it. That is no
// outage, so neither the log nor event_source_down tells it.
var errClosing = errors.New("what the source read with its old settings has not ended yet")

// turn keeps whether the source takes messages, since when, and why it does not.
func (s *source) turn(reads bool, why error) {
	if s.reads != reads {
		s.reads, s.since = reads, s.e.c.Clock.Now()
	}
	s.why = why
}

// setDown raises event_source_down for the source, or clears it.
func (s *source) setDown(down bool) {
	if s.down != down {
		s.down = down
		s.e.c.Status.SetDegraded(catalog.ReasonEventSourceDown, s.name, down)
	}
}

// stops counts the messages that a source of JetStream or MQTT is paused at. Each of them
// stops all of it, so the gauge has it once however many there are.
type stops struct {
	mu    sync.Mutex
	n     int
	gauge emit.Gauge
}

// pause counts a message of protocol that the source is paused at, in
// ruralz_ingress_paused_partitions, until resume. Of Kafka each stops its partition.
func (s *source) pause(protocol v1alpha1.UpstreamProtocol) (resume func()) {
	gauge := s.metrics.Load().Paused
	if protocol == v1alpha1.UpstreamProtocolKafka {
		gauge.Add(s.stripe, 1)
		return func() { gauge.Add(s.stripe, -1) }
	}
	s.stops.mu.Lock()
	defer s.stops.mu.Unlock()
	if s.stops.n++; s.stops.n == 1 {
		s.stops.gauge = gauge
		gauge.Add(s.stripe, 1)
	}
	return func() {
		s.stops.mu.Lock()
		defer s.stops.mu.Unlock()
		if s.stops.n--; s.stops.n == 0 {
			s.stops.gauge.Add(s.stripe, -1)
		}
	}
}
