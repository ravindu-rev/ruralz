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
)

// Reader is what a protocol does for a Consumer, which calls it on one
// goroutine. T is what it keeps of a message that Work has.
type Reader[T any] interface {
	// Session opens a connection, says with Consumer.Up that the source takes
	// messages, gives them to Consumer.Take, and stays. It returns why the
	// connection ended or why the broker refuses what the source needs, and nil
	// once the source closes, Work has returned every message, and the broker has
	// heard all that it has to. When ctx ends nothing of that matters any more:
	// the session ends its connection at once.
	Session(ctx context.Context, c *Consumer[T]) error
	// Owes reports between two sessions whether a source that closes needs
	// another one, since the broker has still to hear of a message.
	Owes(c *Consumer[T]) bool
}

// Consumer is an ingress.Consumer that calls the sessions of a Reader one after
// the other, and lets Work do the messages that they bring. A message that Work
// has outlives the session which brought it.
type Consumer[T any] struct {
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
	closing  bool
	// idle is closed once the source closes and Work has nothing any more.
	idle chan struct{}
}

// Consume returns a Consumer that calls r until it is closed. It pauses between
// two sessions at the pace that Again says, as messaging.Tries says with the
// time since the session first took messages.
func Consume[T any](s *ingress.Subscription, r Reader[T]) *Consumer[T] {
	working, cut := context.WithCancel(context.Background()) //nolint:gosec // G118: Close calls it.
	ctx, stop := context.WithCancel(context.Background())    //nolint:gosec // G118: Close calls it.
	work := s.Work
	c := &Consumer[T]{
		link: messaging.NewLink(&s.Connection), clk: s.Clock, rand: s.Rand,
		work: func(d *ingress.Delivery) bool { return work(working, d) }, cut: cut,
		stop: stop, ended: make(chan struct{}), changed: make(chan struct{}, 1),
		working: map[*Job[T]]struct{}{}, idle: make(chan struct{}),
	}
	go func() {
		defer close(c.ended)
		c.keep(ctx, r)
		c.beside.Wait()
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

func (c *Consumer[T]) keep(ctx context.Context, r Reader[T]) {
	defer c.link.Close()
	var tries messaging.Tries
	for {
		c.since = time.Time{}
		err := try(func() error { return r.Session(ctx, c) })
		if ctx.Err() != nil || c.over(r) {
			return
		}
		held := time.Duration(0)
		if !c.since.IsZero() {
			held = c.clk.Since(c.since)
		}
		why := messaging.Ended(ctx, err, !c.since.IsZero())
		c.link.Down(why)
		if !c.rest(ctx, r, tries.Next(Again(why), held, Draw(c.rand))) {
			return
		}
	}
}

// over reports whether the source closes and nothing is left to do.
func (c *Consumer[T]) over(r Reader[T]) bool {
	c.mu.Lock()
	left := !c.closing || len(c.working) > 0
	c.mu.Unlock()
	if left {
		return false
	}
	owes := false
	_ = try(func() error { owes = r.Owes(c); return nil })
	return !owes
}

// rest waits between two sessions and reports whether another one begins.
func (c *Consumer[T]) rest(ctx context.Context, r Reader[T], pause time.Duration) bool {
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

// Down says why the source takes no messages though its connection lasts.
func (c *Consumer[T]) Down(why *messaging.Error) { c.link.Down(why) }

// Go runs f beside the sessions, which alone call Go. f ends with the context of
// its session, and the consumer waits for it when it closes. A panic in f goes to
// fail.
func (c *Consumer[T]) Go(f func(), fail func(cause error)) {
	c.beside.Go(func() { Guard(f, fail) })
}

// Sight is what a session has to know of Work.
type Sight[T any] struct {
	// Returned are the messages that Work has returned since the last Look.
	Returned []*Job[T]
	// Working is how many messages Work has.
	Working int
	// Paused says that the source stops at a message, and Closing that it closes.
	Paused, Closing bool
}

// Changed gets a value when Look has something new.
func (c *Consumer[T]) Changed() <-chan struct{} { return c.changed }

// Look returns what Work does now.
func (c *Consumer[T]) Look() Sight[T] {
	c.mu.Lock()
	defer c.mu.Unlock()
	s := Sight[T]{Returned: c.returned, Working: len(c.working), Paused: c.paused > 0, Closing: c.closing}
	c.returned = nil
	return s
}

// Closing reports whether the source closes.
func (c *Consumer[T]) Closing() bool {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.closing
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

// Take gives m to Work, on a goroutine of its own. It returns nil when the
// source closes, and then Work does not get m.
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

func (c *Consumer[T]) run(j *Job[T], m *ingress.Message) {
	done := false
	err := try(func() error {
		done = c.work(&ingress.Delivery{Message: m, Stop: j.stop, Pause: func(paused bool) { c.pause(j, paused) }})
		return nil
	})
	defer c.wake()
	c.mu.Lock()
	defer c.mu.Unlock()
	c.hold(j, false)
	j.Done, j.Err, j.back = done && err == nil, err, true
	delete(c.working, j)
	c.returned = append(c.returned, j)
	c.quiet()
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
	c.wake()
}

// quiet closes idle when Work has nothing any more and gets nothing more, under
// mu.
func (c *Consumer[T]) quiet() {
	if c.closing && len(c.working) == 0 {
		close(c.idle)
	}
}

// Close implements ingress.Consumer.
func (c *Consumer[T]) Close(ctx context.Context) {
	c.mu.Lock()
	if !c.closing {
		c.closing = true
		for j := range c.working {
			j.end()
		}
		c.quiet()
	}
	c.mu.Unlock()
	c.wake()
	select {
	case <-c.idle:
	case <-ctx.Done():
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
