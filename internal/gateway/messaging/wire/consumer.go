// Copyright 2027 Revington
// SPDX-License-Identifier: Apache-2.0

package wire

import (
	"context"
	"math/rand/v2"
	"sync"
	"time"

	"github.com/ravindu-rev/ruralz/internal/clock"
	"github.com/ravindu-rev/ruralz/internal/gateway/ingress"
	"github.com/ravindu-rev/ruralz/internal/gateway/messaging"
	"github.com/ravindu-rev/ruralz/internal/gateway/upstream/resilience"
	"github.com/ravindu-rev/ruralz/internal/goroutine"
)

// Reader is what a protocol does for a Consumer, which calls it on one
// goroutine. T is what it keeps of a message that Work has.
type Reader[T any] interface {
	// Session opens a connection, says with Consumer.Up that the source takes
	// messages, gives them to Consumer.Take, and stays. It returns why the
	// connection ended or why the broker refuses what the source needs, and nil
	// once the source closes, Work has returned every message, and the broker has
	// heard all that it has to, and has nothing more for a session that Drains.
	// When ctx ends nothing of that matters any more: the session ends its
	// connection at once.
	Session(ctx context.Context, c *Consumer[T]) error
	// Owes reports between two sessions whether a source that closes needs
	// another one, since the broker has still to hear of a message, or of one that
	// Work has.
	Owes(c *Consumer[T]) bool
}

// Consumer is an ingress.Consumer that calls the sessions of a Reader one after
// the other, and lets Work do the messages that they bring. A message that Work
// has outlives the session which brought it.
type Consumer[T any] struct {
	set  *messaging.Connection
	link *messaging.Link
	clk  clock.Clock
	rand rand.Source
	// work is Work with its context, which cut ends.
	work func(d *ingress.Delivery) bool
	cut  context.CancelFunc
	// stop ends the sessions, and ended is closed when the last one and all that
	// Go runs are over.
	stop   context.CancelFunc
	ended  chan struct{}
	beside sync.WaitGroup
	// changed wakes the goroutine of the sessions when Look has something new.
	changed chan struct{}
	// since is when the session first took messages. It belongs to the goroutine
	// of the sessions.
	since time.Time

	mu       sync.Mutex
	working  map[*Job[T]]struct{}
	returned []*Job[T]
	paused   int
	// waits is how many messages wait at the broker, which said so at said, zero for
	// nobody knows.
	waits int64
	said  time.Time
	// drains is what the session said last, leaving says that the source closes,
	// and closing that Work gets nothing more.
	drains, leaving, closing bool
	// idle is closed once Work gets nothing more and has nothing any more.
	idle chan struct{}
	once sync.Once
}

// Consume returns a Consumer that calls r until it is closed. It pauses between
// two sessions at the pace that Again says, as messaging.Tries says with the
// time since the session first took messages.
func Consume[T any](s *ingress.Subscription, r Reader[T]) *Consumer[T] {
	working, cut := context.WithCancel(context.Background()) //nolint:gosec // G118: Close calls it.
	ctx, stop := context.WithCancel(context.Background())    //nolint:gosec // G118: Close calls it.
	work := s.Work
	c := &Consumer[T]{
		set: &s.Connection, link: messaging.NewLink(&s.Connection), clk: s.Clock, rand: s.Rand,
		work: func(d *ingress.Delivery) bool { return work(working, d) }, cut: cut,
		stop: stop, ended: make(chan struct{}), changed: make(chan struct{}, 1),
		working: map[*Job[T]]struct{}{}, idle: make(chan struct{}),
	}
	go func() {
		defer close(c.ended)
		defer c.beside.Wait()
		c.keep(ctx, r)
	}()
	return c
}

// Again is the pace at which a client that consumes tries again after why.
func Again(why *messaging.Error) messaging.Pace {
	if why.Kind == resilience.KindRefused {
		return messaging.SignInAgain()
	}
	return messaging.Reconnect()
}

// keep calls the sessions until the source is closed. A panic in one ends that session
// alone. After one between two sessions the source connects no more, so that goes to
// messaging.Link.Fail.
func (c *Consumer[T]) keep(ctx context.Context, r Reader[T]) {
	defer goroutine.Catch(c.link.Fail)
	defer c.link.Close()
	var tries messaging.Tries
	for {
		c.since = time.Time{}
		err := c.set.Try(func() error { return r.Session(ctx, c) })
		missed := c.parted()
		if ctx.Err() != nil {
			return
		}
		over := c.over(r)
		if over && (err == nil || !missed) {
			return
		}
		held := time.Duration(0)
		if !c.since.IsZero() {
			held = c.clk.Since(c.since)
		}
		why := messaging.Ended(ctx, err, !c.since.IsZero())
		c.link.Down(why)
		if over || !c.wait(ctx, r, tries.Next(Again(why), held, Draw(c.rand))) {
			return
		}
	}
}

// parted takes the end of a session, after which there is nothing to work off. It
// reports whether the source misses the session: not one that closes, once Work has
// nothing and gets nothing.
func (c *Consumer[T]) parted() (missed bool) {
	c.mu.Lock()
	defer c.mu.Unlock()
	missed = !c.closing || len(c.working) > 0
	c.drains, c.said = false, time.Time{}
	c.settle()
	return missed
}

// over reports whether the source closes and needs no other session. After a panic in
// Owes nobody knows, and a source that closes does not wait for that.
func (c *Consumer[T]) over(r Reader[T]) bool {
	if !c.Leaving() {
		return false
	}
	owes := false
	_ = c.set.Try(func() error { owes = r.Owes(c); return nil })
	return !owes
}

// wait waits between two sessions and reports whether another one begins.
func (c *Consumer[T]) wait(ctx context.Context, r Reader[T], pause time.Duration) bool {
	t := c.clk.NewTimer(pause)
	defer t.Stop()
	for {
		select {
		case <-ctx.Done():
			return false
		case <-c.changed:
			if c.over(r) {
				return false
			}
		case <-t.C():
			return true
		}
	}
}

// Up says that the source takes messages, or takes none only because it is
// paused.
func (c *Consumer[T]) Up() {
	if c.since.IsZero() {
		c.since = c.clk.Now()
	}
	c.link.Up()
}

// Down says why the source takes no messages though its connection lasts. Nobody knows
// then how many wait.
func (c *Consumer[T]) Down(why *messaging.Error) {
	c.Waits(0, time.Time{})
	c.link.Down(why)
}

// Waits says how many messages wait at the broker that no Node of the source is done
// with, and when the broker said so. That is what Lag returns until Down, or the end of
// the session. The zero time is that nobody knows it.
func (c *Consumer[T]) Waits(messages int64, said time.Time) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.waits, c.said = messages, said
}

// Lag implements ingress.Consumer.
func (c *Consumer[T]) Lag() (messages int64, known bool) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.leaving || c.said.IsZero() || c.clk.Since(c.said) > ingress.LagAge {
		return 0, false
	}
	return c.waits, true
}

// Partitions implements ingress.Consumer. No broker of these protocols has any.
func (*Consumer[T]) Partitions() []ingress.Partition { return nil }

// Go runs f beside the sessions, which alone call Go. f ends with the context of
// its session, and the consumer waits for it when it closes. A panic in f goes to
// fail.
func (c *Consumer[T]) Go(f func(), fail func(cause error)) {
	c.beside.Go(func() {
		defer goroutine.Catch(func(f goroutine.Fault) { fail(c.set.Panicked(f)) })
		f()
	})
}

// Sight is what a session has to know of Work.
type Sight[T any] struct {
	// Returned are the messages that Work has returned since the last Look.
	Returned []*Job[T]
	// Working is how many messages Work has.
	Working int
	// Paused says that the source stops at a message. Leaving says that it closes,
	// and Closing that Work gets nothing more, which is the same unless the session
	// Drains.
	Paused, Leaving, Closing bool
}

// Changed gets a value when Look has something new.
func (c *Consumer[T]) Changed() <-chan struct{} { return c.changed }

// Look returns what Work does now.
func (c *Consumer[T]) Look() Sight[T] {
	c.mu.Lock()
	defer c.mu.Unlock()
	s := Sight[T]{
		Returned: c.returned, Working: len(c.working),
		Paused: c.paused > 0, Leaving: c.leaving, Closing: c.closing,
	}
	c.returned = nil
	return s
}

// Leaving reports whether the source closes.
func (c *Consumer[T]) Leaving() bool {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.leaving
}

// Drains says whether a source that closes first works off what the broker of this
// session has for it, since that gives it to nobody else. Work then gets every
// message that comes and goes on with those that it has, until the session returns
// nil, or cannot go on. Else, and between two sessions, Close wants each message
// back at once.
func (c *Consumer[T]) Drains(on bool) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.drains = on
	c.settle()
}

// settle follows a change, under mu. Of a source that closes Work gets nothing more,
// and each message that it has is wanted back, once there is nothing to work off, or
// the source is paused, which would last.
func (c *Consumer[T]) settle() {
	if c.leaving && !c.closing && (!c.drains || c.paused > 0) {
		c.closing = true
		for j := range c.working {
			j.end()
		}
	}
	if c.closing && len(c.working) == 0 {
		c.once.Do(func() { close(c.idle) })
	}
	c.wake()
}

func (c *Consumer[T]) wake() {
	select {
	case c.changed <- struct{}{}:
	default:
	}
}

// Job is a message that Work has or has returned.
type Job[T any] struct {
	// Of is what the session keeps of the message.
	Of T
	// Done is what Work returned, and Err a panic in it, which counts as not
	// done. They are set once Look returns the job.
	Done bool
	Err  error

	stop chan struct{}
	// mu is the lock of the consumer, which guards these.
	mu                    *sync.Mutex
	stopped, paused, back bool
}

// Stop closes Delivery.Stop: another Node may have the message. It is safe for
// concurrent use.
func (j *Job[T]) Stop() {
	j.mu.Lock()
	defer j.mu.Unlock()
	j.end()
}

// end is Stop under the lock.
func (j *Job[T]) end() {
	if !j.stopped {
		j.stopped = true
		close(j.stop)
	}
}

// Take gives m to Work, on a goroutine of its own. It returns nil once Work gets
// nothing more of a source that closes.
func (c *Consumer[T]) Take(m *ingress.Message, of T) *Job[T] {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.closing {
		return nil
	}
	j := &Job[T]{Of: of, stop: make(chan struct{}), mu: &c.mu}
	c.working[j] = struct{}{}
	go c.run(j, m)
	return j
}

// run has Work do j, which a panic in Work leaves not done.
func (c *Consumer[T]) run(j *Job[T], m *ingress.Message) {
	defer goroutine.Catch(c.link.Fail)
	done := false
	err := c.set.Try(func() error {
		done = c.work(&ingress.Delivery{Message: m, Stop: j.stop, Pause: func(paused bool) { c.pause(j, paused) }})
		return nil
	})
	c.mu.Lock()
	defer c.mu.Unlock()
	c.hold(j, false)
	j.Done, j.Err, j.back = done && err == nil, err, true
	delete(c.working, j)
	c.returned = append(c.returned, j)
	if c.leaving && !j.Done && !j.stopped {
		c.drains = false // Work gives a message back, and would give back the next ones too.
	}
	c.settle()
}

// pause is Delivery.Pause.
func (c *Consumer[T]) pause(j *Job[T], paused bool) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if !j.back {
		c.hold(j, paused)
	}
}

// hold counts the messages at which the source stops, under mu.
func (c *Consumer[T]) hold(j *Job[T], paused bool) {
	if j.paused == paused {
		return
	}
	j.paused = paused
	if paused {
		c.paused++
	} else {
		c.paused--
	}
	c.settle()
}

// Close implements ingress.Consumer.
func (c *Consumer[T]) Close(ctx context.Context) {
	c.mu.Lock()
	c.leaving = true
	c.settle()
	c.mu.Unlock()
	select {
	case <-c.idle:
	case <-ctx.Done():
		c.Drains(false)
	}
	late := c.clk.NewTimer(ingress.LeaveTime)
	defer late.Stop()
	c.cut()
	<-c.idle
	select {
	case <-c.ended:
		return
	case <-late.C():
	}
	// From here on the end of the connection is no news.
	c.link.Close()
	c.stop()
	<-c.ended
}
