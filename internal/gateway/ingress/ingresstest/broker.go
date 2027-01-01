// Copyright 2027 Revington
// SPDX-License-Identifier: Apache-2.0

// Package ingresstest has a message broker and a request handler in memory for
// the tests of what lies between them, and the tests that every consumer passes.
package ingresstest

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"sync"
	"testing"
	"time"

	"github.com/ravindu-rev/ruralz/internal/gateway/ingress"
	"github.com/ravindu-rev/ruralz/internal/gateway/messaging"
	"github.com/ravindu-rev/ruralz/internal/gateway/upstream/resilience"
	"github.com/ravindu-rev/ruralz/pkg/config/v1alpha1"
)

// Kind is the protocol that a Broker works like.
type Kind uint8

// Kinds.
const (
	// Kafka has partitions, hands out one message of each at a time, in order, and
	// takes none back from a consumer that has the partition.
	Kafka Kind = iota + 1
	// JetStream takes a message back at any time.
	JetStream
	// MQTT keeps nothing for a group that no consumer is connected of, and takes a
	// message back only when the connection ends that it went out on.
	MQTT
)

// Broker is a broker in memory with the messages of one group. It hands them to
// every consumer, whatever topics that asked for. Its methods are safe for
// concurrent use.
type Broker struct {
	t    testing.TB
	kind Kind

	mu sync.Mutex
	// changed is closed at the next change.
	changed    chan struct{}
	away       error
	signIn     error
	hidden     bool
	begun      bool
	partitions []partition
	stored     int64
	entries    []*entry
	consumers  []*Consumer
	turn       int
}

// partition is a partition of Kafka: its next offset, and how many rebalances
// have moved it.
type partition struct {
	next  int64
	moves int
}

// entry is a message that the group has not confirmed.
type entry struct {
	message   *ingress.Message
	partition int
	// holder is the consumer that works on it, or has done so and cannot say so.
	holder *Consumer
}

// NewBroker returns a broker that runs. A Kafka has so many partitions; the
// others have none.
func NewBroker(t testing.TB, kind Kind, partitions int) *Broker {
	return &Broker{t: t, kind: kind, changed: make(chan struct{}), partitions: make([]partition, partitions)}
}

// change runs f under the lock, and then brings the consumers in line with what
// it did.
func (b *Broker) change(f func()) {
	b.mu.Lock()
	defer b.mu.Unlock()
	f()
	b.settle()
	close(b.changed)
	b.changed = make(chan struct{})
}

// Publish stores m, for a Kafka in the partition, and gives it a time and a
// position unless it has them.
func (b *Broker) Publish(partition int, m ingress.Message) {
	b.change(func() {
		b.stored++
		if m.Time.IsZero() && b.kind != MQTT {
			m.Time = time.Date(2027, 1, 1, 0, 0, 0, 0, time.UTC).Add(time.Duration(b.stored) * time.Second)
		}
		switch b.kind {
		case Kafka:
			p := &b.partitions[partition]
			if m.Position == "" {
				m.Position = fmt.Sprintf("%s/%d/%d", m.Topic, partition, p.next)
			}
			p.next++
		case JetStream:
			if m.Position == "" {
				m.Position = fmt.Sprintf("events/%d", b.stored)
			}
		case MQTT:
			if !slices.ContainsFunc(b.consumers, (*Consumer).takes) {
				return
			}
		}
		b.entries = append(b.entries, &entry{message: &m, partition: partition})
	})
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

// RefuseSignIn refuses every sign-in with cause, or none any more with nil.
func (b *Broker) RefuseSignIn(cause error) { b.change(func() { b.signIn = cause }) }

// Hide takes the topic or the stream away, or brings it back.
func (b *Broker) Hide(hidden bool) { b.change(func() { b.hidden = hidden }) }

// Move gives a partition of a Kafka to the next consumer of the group, which is
// the same one when there is no other. The one that has it gets Stop for its
// message first.
func (b *Broker) Move(partition int) {
	b.change(func() {
		b.partitions[partition].moves++
		for _, e := range b.entries {
			if e.partition == partition && e.holder != nil {
				e.holder.stop(e)
			}
		}
	})
}

// Unconfirmed returns the messages that the group has not confirmed, oldest
// first.
func (b *Broker) Unconfirmed() []ingress.Message {
	b.mu.Lock()
	defer b.mu.Unlock()
	out := make([]ingress.Message, 0, len(b.entries))
	for _, e := range b.entries {
		out = append(out, *e.message)
	}
	return out
}

// Consumers returns the consumers that were opened and that nobody closes,
// oldest first.
func (b *Broker) Consumers() []*Consumer {
	b.mu.Lock()
	defer b.mu.Unlock()
	return slices.DeleteFunc(slices.Clone(b.consumers), func(c *Consumer) bool { return c.closing })
}

// Consumer is a consumer of a Broker.
type Consumer struct {
	// Subscription is what it was opened with.
	Subscription ingress.Subscription

	b    *Broker
	link *messaging.Link
	// ctx is the context of Work, which cut ends, and gone is closed by the end of
	// Close.
	ctx  context.Context
	cut  context.CancelFunc
	gone chan struct{}
	// The lock of the broker guards these.
	connected, joined, closing bool
	held                       map[*entry]*delivery
}

// delivery is a message that Work has, or one that the consumer could not
// confirm since the broker was away.
type delivery struct {
	stop             chan struct{}
	stopped          bool
	paused, lost     bool
	returned, worked bool
}

// Open opens a consumer; it is an ingress.Open.
func (b *Broker) Open(s ingress.Subscription) (ingress.Consumer, error) {
	c := &Consumer{Subscription: s, b: b, link: messaging.NewLink(&s.Connection), gone: make(chan struct{}), held: map[*entry]*delivery{}}
	c.ctx, c.cut = context.WithCancel(context.Background())
	b.change(func() { b.consumers = append(b.consumers, c) })
	return c, nil
}

// Taking reports whether a consumer of the group takes messages now.
func (b *Broker) Taking() bool {
	b.mu.Lock()
	defer b.mu.Unlock()
	return slices.ContainsFunc(b.consumers, (*Consumer).takes)
}

func (c *Consumer) takes() bool { return c.connected && !c.closing && !c.pauses() }

// pauses reports whether the source stops at a message. That of a Kafka stops
// one partition alone, which waits for the message in any case.
func (c *Consumer) pauses() bool {
	if c.b.kind == Kafka {
		return false
	}
	for _, d := range c.held {
		if d.paused {
			return true
		}
	}
	return false
}

// settle does what follows from a change: who is connected, which partitions
// move, and which messages go out.
func (b *Broker) settle() {
	why := b.fault()
	for _, c := range b.consumers {
		c.connect(why)
	}
	switch b.kind {
	case Kafka:
		for p := range b.partitions {
			b.settlePartition(p)
		}
	case JetStream, MQTT:
		b.settleQueue()
	}
}

// fault returns why no consumer is connected, or nil.
func (b *Broker) fault() *messaging.Error {
	var known *messaging.Error
	switch {
	case errors.As(b.away, &known):
		return known
	case b.away != nil:
		return &messaging.Error{Kind: resilience.KindReset, Err: b.away}
	case b.signIn != nil:
		return messaging.Refused(messaging.ReasonSignIn, b.signIn)
	case b.hidden && b.kind == JetStream:
		return messaging.Refused(messaging.ReasonUnknownStream, errors.New("stream not found"))
	case b.hidden:
		return messaging.Refused(messaging.ReasonUnknownTopic, errors.New("UNKNOWN_TOPIC_OR_PARTITION"))
	}
	return nil
}

// connect brings the connection of c in line with the broker.
func (c *Consumer) connect(why *messaging.Error) {
	if why != nil {
		c.connected = false
		c.link.Down(why)
		if c.b.kind == MQTT {
			for e := range c.held {
				c.lose(e)
			}
		}
		return
	}
	if !c.b.begun {
		c.b.begun = true
		if c.Subscription.Start == v1alpha1.EventStartLatest {
			c.b.entries = nil
		}
	}
	c.connected, c.joined = true, true
	for e, d := range c.held {
		if d.returned && d.worked {
			delete(c.held, e)
			c.b.confirm(e)
		}
	}
	c.link.Up()
}

// lose takes a message from c whose connection it went out on has ended.
func (c *Consumer) lose(e *entry) {
	d := c.held[e]
	if d.lost {
		return
	}
	d.lost = true
	c.stop(e)
	e.holder = nil
}

func (c *Consumer) stop(e *entry) {
	if d := c.held[e]; d != nil && !d.stopped {
		d.stopped = true
		close(d.stop)
	}
}

func (b *Broker) confirm(e *entry) {
	b.entries = slices.DeleteFunc(b.entries, func(other *entry) bool { return other == e })
}

// settlePartition hands out the first message of a partition to the consumer
// that the partition belongs to, once the one that had it has returned it.
func (b *Broker) settlePartition(p int) {
	first := slices.IndexFunc(b.entries, func(e *entry) bool { return e.partition == p })
	group := slices.DeleteFunc(slices.Clone(b.consumers), func(c *Consumer) bool { return !c.joined || c.closing })
	if first < 0 || len(group) == 0 {
		return
	}
	e, owner := b.entries[first], group[(p+b.partitions[p].moves)%len(group)]
	switch {
	case e.holder == nil && owner.connected:
		owner.take(e)
	case e.holder != nil && e.holder != owner:
		e.holder.stop(e)
	}
}

// settleQueue hands out what waits, to one consumer after the other.
func (b *Broker) settleQueue() {
	if b.kind == MQTT && !slices.ContainsFunc(b.consumers, func(c *Consumer) bool { return c.connected && !c.closing }) {
		b.entries = slices.DeleteFunc(b.entries, func(e *entry) bool { return e.holder == nil })
		return
	}
	for _, e := range slices.Clone(b.entries) {
		if e.holder != nil {
			continue
		}
		c := b.next()
		if c == nil {
			return
		}
		c.take(e)
	}
}

// next returns the consumer whose turn it is among those with room, or nil.
func (b *Broker) next() *Consumer {
	for range b.consumers {
		c := b.consumers[b.turn%len(b.consumers)]
		b.turn++
		if c.takes() && c.working() < c.Subscription.MaxInFlight {
			return c
		}
	}
	return nil
}

// working counts the messages that Work has.
func (c *Consumer) working() (n int) {
	for _, d := range c.held {
		if !d.returned {
			n++
		}
	}
	return n
}

// take hands e to the Work of c.
func (c *Consumer) take(e *entry) {
	d := &delivery{stop: make(chan struct{})}
	e.holder, c.held[e] = c, d
	go func() {
		done := c.Subscription.Work(c.ctx, &ingress.Delivery{
			Message: e.message, Stop: d.stop,
			Pause: func(paused bool) { c.b.change(func() { d.paused = paused }) },
		})
		c.b.change(func() { c.back(e, d, done) })
	}()
}

// back is what becomes of a message that Work has returned.
func (c *Consumer) back(e *entry, d *delivery, done bool) {
	d.returned, d.worked, d.paused = true, done, false
	switch {
	case d.lost:
	case done && !c.connected:
		// It is confirmed once the broker is back, and comes again when c closes
		// before that.
		return
	case done:
		c.b.confirm(e)
	case c.b.kind != JetStream && !d.stopped:
		c.b.t.Errorf("Work gave back the message at %q before Stop", e.message.Position)
		fallthrough
	default:
		e.holder = nil
	}
	delete(c.held, e)
}

// Close implements ingress.Consumer.
func (c *Consumer) Close(ctx context.Context) {
	first := false
	c.b.change(func() {
		first = !c.closing
		c.closing = true
		for e := range c.held {
			c.stop(e)
		}
	})
	if !first {
		<-c.gone
		return
	}
	defer close(c.gone)
	c.wait(ctx)
	c.cut()
	c.link.Close()
	c.b.change(func() {
		for e := range c.held {
			e.holder = nil
		}
		c.b.consumers = slices.DeleteFunc(c.b.consumers, func(other *Consumer) bool { return other == c })
	})
}

// wait returns once Work has returned every message, the context of which ends
// with ctx.
func (c *Consumer) wait(ctx context.Context) {
	for over := ctx.Done(); ; {
		c.b.mu.Lock()
		working, changed := c.working(), c.b.changed
		c.b.mu.Unlock()
		if working == 0 {
			return
		}
		select {
		case <-changed:
		case <-over:
			over = nil
			c.cut()
		}
	}
}
