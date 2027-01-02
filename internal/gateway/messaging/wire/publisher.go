// Copyright 2027 Revington
// SPDX-License-Identifier: Apache-2.0

package wire

import (
	"context"
	"errors"
	"sync"
	"sync/atomic"
	"time"

	"github.com/ravindu-rev/ruralz/internal/clock"
	"github.com/ravindu-rev/ruralz/internal/gateway/messaging"
	"github.com/ravindu-rev/ruralz/internal/gateway/upstream/resilience"
	"github.com/ravindu-rev/ruralz/internal/goroutine"
)

// Session is a connection on which the client is signed in.
type Session interface {
	// Publish sends m over the connection and returns once it is confirmed, an
	// *messaging.Error, the cause of ctx, which is messaging.Unsent for a message
	// that did not go out, or ErrUnsent. What reads m after it has returned holds it
	// with hold.
	Publish(ctx context.Context, m *messaging.Message, hold *Hold) error
	// Why returns why the connection has ended, and nil before.
	Why() *messaging.Error
	// Cut ends the connection at once because of cause.
	Cut(cause error)
}

// Hold counts who still reads a message, and releases it after the last one.
type Hold struct {
	readers atomic.Int32
	release func()
}

// NewHold returns a Hold with one reader, which calls Done.
func NewHold(release func()) *Hold {
	h := &Hold{release: release}
	h.readers.Store(1)
	return h
}

// Add counts one reader more, which calls Done too.
func (h *Hold) Add() { h.readers.Add(1) }

// Done ends one reader.
func (h *Hold) Done() {
	if h.readers.Add(-1) == 0 {
		h.release()
	}
}

// Publisher is a messaging.Publisher that sends each message over the session
// that it has. A message that finds none waits for one, and is not kept when
// none comes.
type Publisher struct {
	set      *messaging.Connection
	link     *messaging.Link
	clk      clock.Clock
	patience time.Duration
	// stop ends the sessions, and ended is closed when the last one and all that
	// Go runs are over.
	stop   context.CancelFunc
	ended  chan struct{}
	beside sync.WaitGroup

	mu      sync.Mutex
	current Session
	// underway is how many messages were taken and not released. idle is closed
	// when none is and none will be.
	underway int
	closing  bool
	idle     chan struct{}
}

// Start returns a Publisher that calls session, one call at a time, until it is
// closed (messaging.Link.Keep). A session opens a connection, gives it to Use
// with up, and stays until the connection has ended or ctx, which closes it. It
// returns why it ended.
func Start(c *messaging.Connection, session func(ctx context.Context, p *Publisher, up func()) error) *Publisher {
	ctx, stop := context.WithCancel(context.Background())
	p := &Publisher{
		set: c, link: messaging.NewLink(c), clk: c.Clock, patience: c.ConnectTimeout,
		stop: stop, ended: make(chan struct{}), idle: make(chan struct{}),
	}
	go func() {
		defer close(p.ended)
		defer p.beside.Wait()
		p.link.Keep(ctx, func(ctx context.Context, up func()) error {
			err := c.Try(func() error { return session(ctx, p, up) })
			if err != nil {
				p.quit(err)
			}
			return err
		})
	}()
	return p
}

// Go runs f beside the sessions, which alone call Go. f ends with the context of
// its session, and the publisher waits for it when it closes. A panic in f ends
// the session, which tells of it.
func (p *Publisher) Go(f func()) {
	p.beside.Go(func() {
		defer goroutine.Catch(func(f goroutine.Fault) { p.quit(p.set.Panicked(f)) })
		f()
	})
}

// quit ends the connection that a session still has after a panic.
func (p *Publisher) quit(cause error) {
	p.mu.Lock()
	s := p.current
	p.mu.Unlock()
	if s != nil {
		s.Cut(cause)
		p.Drop(s)
	}
}

// Use gives the messages from now on to s, and tells with up that the client is
// connected.
func (p *Publisher) Use(s Session, up func()) {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.current = s
	up()
}

// Drop gives no message to s any more, whose connection has ended, and tells
// that the client is not connected. It does nothing for another session than the
// current one.
func (p *Publisher) Drop(s Session) {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.current == s {
		p.current = nil
		p.link.Down(s.Why())
	}
}

// Publish implements messaging.Publisher.
func (p *Publisher) Publish(ctx context.Context, m *messaging.Message, release func()) (messaging.Receipt, error) {
	if !p.take() {
		release()
		return messaging.Receipt{}, &messaging.Error{Kind: resilience.KindConnect, Err: messaging.ErrClosed}
	}
	hold := NewHold(func() {
		defer p.leave()
		release()
	})
	defer hold.Done()
	until := p.clk.Now().Add(p.patience)
	for {
		s, err := p.session(ctx, until)
		if err != nil {
			return messaging.Receipt{}, err
		}
		err = s.Publish(ctx, m, hold)
		if !errors.Is(err, ErrUnsent) {
			return messaging.Receipt{}, err
		}
		if s.Why() != nil {
			p.Drop(s)
		}
	}
}

// session waits for the current session until the given time.
func (p *Publisher) session(ctx context.Context, until time.Time) (Session, error) {
	for {
		if err := p.link.Wait(ctx, until.Sub(p.clk.Now())); err != nil {
			return nil, unsent(err)
		}
		p.mu.Lock()
		s := p.current
		p.mu.Unlock()
		if s != nil {
			return s, nil
		}
	}
}

// unsent returns the error for a message that found no connection: one that
// broke before the message came has not taken it along.
func unsent(err error) error {
	var why *messaging.Error
	if errors.As(err, &why) && why.Kind == resilience.KindReset {
		return &messaging.Error{Kind: resilience.KindConnect, Err: why.Err}
	}
	return err
}

// take counts a message, unless the client is closing.
func (p *Publisher) take() bool {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.closing {
		return false
	}
	p.underway++
	return true
}

func (p *Publisher) leave() {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.underway--
	p.rest()
}

// rest closes idle when nothing is under way any more, under mu.
func (p *Publisher) rest() {
	if p.closing && p.underway == 0 {
		close(p.idle)
	}
}

// Close implements messaging.Publisher.
func (p *Publisher) Close(ctx context.Context) {
	p.mu.Lock()
	if !p.closing {
		p.closing = true
		p.rest()
	}
	p.mu.Unlock()
	p.await(ctx, p.idle)
	p.stop()
	p.await(ctx, p.ended)
	<-p.idle
}

// await returns once c is closed. When ctx ends first, it breaks the connection,
// so that what c waits for ends.
func (p *Publisher) await(ctx context.Context, c <-chan struct{}) {
	select {
	case <-c:
		return
	default:
	}
	select {
	case <-c:
		return
	case <-ctx.Done():
	}
	// From here on nobody waits for a connection, and the end of this one is no
	// news.
	p.link.Close()
	p.mu.Lock()
	s := p.current
	p.mu.Unlock()
	if s != nil {
		s.Cut(messaging.ErrClosed)
	}
	p.stop()
	<-c
}
