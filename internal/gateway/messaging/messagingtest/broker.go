// Copyright 2027 Revington
// SPDX-License-Identifier: Apache-2.0

// Package messagingtest is a message broker in memory for the tests of the
// Upstream layer, and the tests that every client of a broker passes.
package messagingtest

import (
	"context"
	"errors"
	"slices"
	"sync"

	"github.com/ravindu-rev/ruralz/internal/gateway/messaging"
	"github.com/ravindu-rev/ruralz/internal/gateway/upstream/resilience"
	"github.com/ravindu-rev/ruralz/internal/goroutine"
	"github.com/ravindu-rev/ruralz/internal/goroutine/goroutinetest"
	"github.com/ravindu-rev/ruralz/pkg/config/v1alpha1"
)

// Broker is a broker in memory. It takes every message until it is told
// otherwise. Its methods are safe for concurrent use.
type Broker struct {
	mu       sync.Mutex
	changed  chan struct{}
	away     error
	mute     bool
	keep     bool
	signIn   error
	answer   func(m *messaging.Message) error
	received []messaging.Message
	clients  []*Client
}

// NewBroker returns a broker that runs.
func NewBroker() *Broker { return &Broker{changed: make(chan struct{})} }

// change runs f under the lock and wakes whoever waits for a change.
func (b *Broker) change(f func()) {
	b.mu.Lock()
	f()
	close(b.changed)
	b.changed = make(chan struct{})
	clients := slices.Clone(b.clients)
	b.mu.Unlock()
	for _, c := range clients {
		c.settle()
	}
}

// Stop ends every connection with cause and takes none until Start. A nil cause
// is a refused connection.
func (b *Broker) Stop(cause error) {
	if cause == nil {
		cause = &messaging.Error{Kind: resilience.KindConnect, Err: errors.New("connection refused")}
	}
	b.change(func() { b.away = cause })
}

// Start takes connections again.
func (b *Broker) Start() { b.change(func() { b.away = nil }) }

// Mute makes the broker confirm nothing. What it got meanwhile it confirms once
// it is not mute any more.
func (b *Broker) Mute(mute bool) { b.change(func() { b.mute = mute }) }

// Keep makes the clients hold on to a message whose context has ended, as
// Kafka's client does with a record that may be written.
func (b *Broker) Keep(keep bool) { b.change(func() { b.keep = keep }) }

// RefuseSignIn refuses every sign-in from now on with cause, or none any more
// with nil.
func (b *Broker) RefuseSignIn(cause error) { b.change(func() { b.signIn = cause }) }

// Answer makes f say what becomes of each message: nil confirms it, and an
// *messaging.Error is the answer.
func (b *Broker) Answer(f func(m *messaging.Message) error) { b.change(func() { b.answer = f }) }

// Received returns the messages that arrived so far, in order, the refused ones
// too.
func (b *Broker) Received() []messaging.Message {
	b.mu.Lock()
	defer b.mu.Unlock()
	return slices.Clone(b.received)
}

// Clients returns the clients that were opened and not closed, oldest first.
func (b *Broker) Clients() []*Client {
	b.mu.Lock()
	defer b.mu.Unlock()
	return slices.DeleteFunc(slices.Clone(b.clients), func(c *Client) bool { return c.closing })
}

// Client is a client of a Broker.
type Client struct {
	// Producer is what it was opened with.
	Producer messaging.Producer

	b    *Broker
	link *messaging.Link
	// The broker's lock guards these.
	closing  bool
	underway sync.WaitGroup
	// gone is closed when Close gives up.
	gone chan struct{}
}

// Open opens a client; it is a messaging.Open.
func (b *Broker) Open(p messaging.Producer) (messaging.Publisher, error) {
	c := &Client{Producer: p, b: b, link: messaging.NewLink(&p.Connection), gone: make(chan struct{})}
	b.mu.Lock()
	b.clients = append(b.clients, c)
	b.mu.Unlock()
	c.settle()
	return c, nil
}

// settle brings the state of the client in line with the broker. It is what the
// goroutine that holds the connections does in other clients, so a panic in it goes
// where theirs goes (messaging.Link.Fail).
func (c *Client) settle() {
	defer goroutine.Catch(c.link.Fail)
	c.b.mu.Lock()
	why := c.b.away
	if why == nil && c.b.signIn != nil {
		why = messaging.Refused(messaging.ReasonSignIn, c.b.signIn)
	}
	c.b.mu.Unlock()
	if why == nil {
		c.link.Up()
		return
	}
	var known *messaging.Error
	if !errors.As(why, &known) {
		known = &messaging.Error{Kind: resilience.KindReset, Err: why}
	}
	c.link.Down(known)
}

// Publish implements messaging.Publisher.
func (c *Client) Publish(ctx context.Context, m *messaging.Message, release func()) (messaging.Receipt, error) {
	c.b.mu.Lock()
	if c.closing {
		c.b.mu.Unlock()
		release()
		return messaging.Receipt{}, &messaging.Error{Kind: resilience.KindConnect, Err: messaging.ErrClosed}
	}
	c.underway.Add(1)
	c.b.mu.Unlock()
	done := func() { release(); c.underway.Done() }

	if err := c.link.Wait(ctx, c.Producer.ConnectTimeout); err != nil {
		done()
		return messaging.Receipt{}, err
	}
	c.b.mu.Lock()
	n := len(c.b.received)
	c.b.received = append(c.b.received, *m)
	answer := c.b.answer
	c.b.mu.Unlock()
	if c.Producer.Acks == v1alpha1.MessagingAcksNone {
		done()
		return messaging.Receipt{}, nil
	}
	err := c.confirmed(ctx)
	if err != nil && c.held(ctx) {
		go func() {
			_ = c.confirmed(context.WithoutCancel(ctx))
			done()
		}()
		return messaging.Receipt{}, err
	}
	defer done()
	if err == nil && answer != nil {
		err = answer(m)
	}
	if err != nil {
		return messaging.Receipt{}, err
	}
	return messaging.Receipt{Stored: true, Offset: int64(n)}, nil
}

// held reports whether the client holds on to a message whose context ended.
func (c *Client) held(ctx context.Context) bool {
	c.b.mu.Lock()
	defer c.b.mu.Unlock()
	return c.b.keep && ctx.Err() != nil
}

// confirmed returns nil once the broker confirms, and why it does not.
func (c *Client) confirmed(ctx context.Context) error {
	for {
		c.b.mu.Lock()
		away, mute, changed := c.b.away, c.b.mute, c.b.changed
		c.b.mu.Unlock()
		switch {
		case away != nil:
			return &messaging.Error{Kind: resilience.KindReset, Err: away}
		case !mute:
			return nil
		}
		select {
		case <-changed:
		case <-ctx.Done():
			return context.Cause(ctx)
		case <-c.gone:
			return &messaging.Error{Kind: resilience.KindReset, Err: messaging.ErrClosed}
		}
	}
}

// Close implements messaging.Publisher.
func (c *Client) Close(ctx context.Context) {
	c.b.mu.Lock()
	first := !c.closing
	c.closing = true
	c.b.mu.Unlock()
	if !first {
		return
	}
	ended := make(chan struct{})
	go func() { c.underway.Wait(); close(ended) }()
	select {
	case <-ended:
	case <-ctx.Done():
		close(c.gone)
		c.link.Close()
		<-ended
	}
	c.link.Close()
}

// Say gives the client a state of its own, whatever the broker does.
func (c *Client) Say(s messaging.State) {
	if s.Connected {
		c.link.Up()
		return
	}
	c.link.Down(s.Err)
}

// Panic has the client recover from goroutinetest.Panic, which costs it its connection.
func (c *Client) Panic() {
	why := c.Producer.Try(func() error { goroutinetest.Panic(); return nil })
	c.link.Down(&messaging.Error{Kind: resilience.KindReset, Err: why})
}
