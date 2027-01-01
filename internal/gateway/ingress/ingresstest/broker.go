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
	"strings"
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
	// MQTT chooses the consumer that gets a message as it comes, whether that has room
	// or not, and keeps nothing for a group without a subscription. It takes a message
	// back only when the connection ends that it went out on. Then another consumer
	// gets that, and all that waited there, unless the broker Loses it.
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
	loses      bool
	begun      bool
	partitions []partition
	stored     int64
	entries    []*entry
	consumers  []*Consumer
	turn       int
}

// beside is how much a broker counts of a message beside its value and its headers.
const beside = 64 << 10

// partition is a partition of Kafka: its next offset, how many rebalances have moved
// it, and why its consumer cannot read on, since when.
type partition struct {
	next    int64
	moves   int
	blocked *messaging.Error
	since   time.Time
}

// entry is a message that the group has not confirmed.
type entry struct {
	message *ingress.Message
	// partition and offset are where a Kafka has it.
	partition int
	offset    int64
	// chosen is the consumer that an MQTT has it for, and holder the one that works on
	// it, or has done so and cannot say so.
	chosen, holder *Consumer
}

// arrives returns the message as a consumer hands it over: with its first headers, which
// of a JetStream are those with the first names.
func (e *entry) arrives(from Kind) *ingress.Message {
	m := *e.message
	if from == JetStream {
		m.Headers = slices.SortedStableFunc(slices.Values(m.Headers), func(a, b messaging.Header) int { return strings.Compare(a.Name, b.Name) })
	}
	m.Headers = m.Headers[:min(len(m.Headers), ingress.MaxHeaders)]
	return &m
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
		e := &entry{message: &m, partition: partition}
		if m.Time.IsZero() && b.kind != MQTT {
			m.Time = time.Date(2027, 1, 1, 0, 0, 0, 0, time.UTC).Add(time.Duration(b.stored) * time.Second)
		}
		switch b.kind {
		case Kafka:
			p := &b.partitions[partition]
			if m.Position == "" {
				m.Position = fmt.Sprintf("%s/%d/%d", m.Topic, partition, p.next)
			}
			e.offset = p.next
			p.next++
		case JetStream:
			if m.Position == "" {
				m.Position = fmt.Sprintf("events/%d", b.stored)
			}
		case MQTT:
		}
		b.entries = append(b.entries, e)
	})
}

// Block has whatever consumer has the partition of a Kafka stand still in front of its
// next message, for why since then; nil lets it go on. A message that Work has is not
// concerned.
func (b *Broker) Block(partition int, why *messaging.Error, since time.Time) {
	b.change(func() { b.partitions[partition].blocked, b.partitions[partition].since = why, since })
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

// Lose makes an MQTT lose what it has for a consumer whose connection ends, as
// Mosquitto does, rather than give it to another one.
func (b *Broker) Lose(loses bool) { b.change(func() { b.loses = loses }) }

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
	// The lock of the broker guards these. late says that the context of Close has
	// ended, returns that Work gave a message of this connection of an MQTT back, and
	// over that Work gets nothing more.
	connected, joined, closing, late, returns, over bool
	held                                            map[*entry]*delivery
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

// takes reports whether the group has c: whether an MQTT chooses it for a message.
func (c *Consumer) takes() bool { return c.connected && !c.closing && !c.returns && !c.pauses() }

// room reports whether Work has room for e, which the broker has for c: also when c
// closes, but not beside another message that is larger than a request takes, if e is
// one too.
func (c *Consumer) room(e *entry) bool {
	if !c.connected || c.over || c.returns || c.pauses() || c.working() >= c.Subscription.MaxInFlight {
		return false
	}
	for other, d := range c.held {
		if !d.returned && c.large(other) && c.large(e) {
			return false
		}
	}
	return true
}

// large reports whether e is larger than a request takes.
func (c *Consumer) large(e *entry) bool {
	return e.size() > c.Subscription.MaxValueBytes+c.Subscription.MaxHeaderBytes+beside
}

// size returns about how large the broker takes e for.
func (e *entry) size() int64 {
	size := len(e.message.Topic) + len(e.message.Key) + len(e.message.Value)
	for _, h := range e.message.Headers {
		size += len(h.Name) + len(h.Value)
	}
	return int64(size)
}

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
		c.finish()
	}
	switch b.kind {
	case Kafka:
		for p := range b.partitions {
			b.settlePartition(p)
		}
	case JetStream:
		b.settleQueue()
	case MQTT:
		b.settleGroup()
	}
}

// finish wants each message back where Work gets nothing more: of a consumer that
// closes, which one of MQTT does only once the context of Close has ended, the
// connection is gone, or the source is paused; and of an MQTT when Work gave a message
// back.
func (c *Consumer) finish() {
	if c.closing && (c.b.kind != MQTT || !c.connected || c.late || c.returns || c.pauses()) {
		c.over = true
	}
	if c.over || c.returns {
		for e := range c.held {
			c.stop(e)
		}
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
			c.leave()
		}
		return
	}
	if c.b.kind == MQTT && c.closing && !c.connected {
		return // It has nothing to say on another connection.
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

// leave is the end of a connection to an MQTT, which takes back what c had and what
// waited for it there.
func (c *Consumer) leave() {
	for e, d := range c.held {
		d.lost = true
		c.stop(e)
	}
	c.returns = false
	c.b.entries = slices.DeleteFunc(c.b.entries, func(e *entry) bool {
		mine := e.chosen == c
		if mine {
			e.chosen, e.holder = nil, nil
		}
		return mine && c.b.loses
	})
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

// first returns the oldest message of a partition, or nil.
func (b *Broker) first(p int) *entry {
	if i := slices.IndexFunc(b.entries, func(e *entry) bool { return e.partition == p }); i >= 0 {
		return b.entries[i]
	}
	return nil
}

// owner returns the consumer that a partition belongs to, or nil.
func (b *Broker) owner(p int) *Consumer {
	group := slices.DeleteFunc(slices.Clone(b.consumers), func(c *Consumer) bool { return !c.joined || c.closing })
	if len(group) == 0 {
		return nil
	}
	return group[(p+b.partitions[p].moves)%len(group)]
}

// settlePartition hands out the first message of a partition to the consumer
// that the partition belongs to, once the one that had it has returned it.
func (b *Broker) settlePartition(p int) {
	e, owner := b.first(p), b.owner(p)
	if e == nil || owner == nil {
		return
	}
	switch {
	case e.holder == nil && owner.connected && b.partitions[p].blocked == nil:
		owner.take(e)
	case e.holder != nil && e.holder != owner:
		e.holder.stop(e)
	}
}

// settleQueue hands out what waits, to one consumer after the other.
func (b *Broker) settleQueue() {
	for _, e := range slices.Clone(b.entries) {
		if e.holder != nil {
			continue
		}
		c := b.next(func(c *Consumer) bool { return c.room(e) })
		if c == nil {
			return
		}
		c.take(e)
	}
}

// settleGroup gives each message to one consumer after the other, and hands out what
// these have room for, in its order. What nobody takes is lost, and what no consumer
// reads too, which that one says.
func (b *Broker) settleGroup() {
	var again []*Consumer
	for _, c := range b.consumers {
		if c.returns && !c.closing && c.working() == 0 {
			// Only the end of the connection gives a message back.
			again = append(again, c)
			c.connected = false
			c.leave()
			c.link.Down(&messaging.Error{Kind: resilience.KindReset, Err: errors.New("a message goes back")})
		}
	}
	b.entries = slices.DeleteFunc(b.entries, func(e *entry) bool {
		if e.chosen == nil {
			e.chosen = b.next((*Consumer).takes)
		}
		return e.chosen == nil
	})
	for _, c := range again {
		c.connect(nil)
	}
	waits := map[*Consumer]bool{}
	for _, e := range slices.Clone(b.entries) {
		switch c := e.chosen; {
		case e.holder != nil || waits[c]:
		case e.size() > ingress.MaxMessageBytes:
			b.confirm(e)
			if c.Subscription.Dropped != nil {
				c.Subscription.Dropped(e.message.Topic, e.size())
			}
		case c.room(e):
			c.take(e)
		default:
			waits[c] = true
		}
	}
}

// next returns the consumer whose turn it is among those that ok holds for, or nil.
func (b *Broker) next(ok func(c *Consumer) bool) *Consumer {
	for range b.consumers {
		c := b.consumers[b.turn%len(b.consumers)]
		b.turn++
		if ok(c) {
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
			Message: e.arrives(c.b.kind), Stop: d.stop,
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
	case c.b.kind == MQTT:
		// It stays with the connection.
		c.returns = c.returns || !d.stopped
	case c.b.kind == Kafka && !d.stopped:
		c.b.t.Errorf("Work gave back the message at %q before Stop", e.message.Position)
		fallthrough
	default:
		e.holder = nil
	}
	delete(c.held, e)
}

// Lag implements ingress.Consumer. The number is that of the broker, so it is never old.
func (c *Consumer) Lag() (messages int64, known bool) {
	c.b.mu.Lock()
	defer c.b.mu.Unlock()
	if c.b.kind == MQTT || !c.connected || c.closing {
		return 0, false
	}
	for _, e := range c.b.entries {
		if c.b.kind == JetStream || c.b.owner(e.partition) == c {
			messages++
		}
	}
	return messages, true
}

// Partitions implements ingress.Consumer. Nobody knows where a log ends whose broker is
// away.
func (c *Consumer) Partitions() (all []ingress.Partition) {
	c.b.mu.Lock()
	defer c.b.mu.Unlock()
	for i := range c.b.partitions {
		p := &c.b.partitions[i]
		if c.b.owner(i) != c {
			continue
		}
		x := ingress.Partition{Topic: c.Subscription.Topics[0], Number: int32(i), Next: p.next, End: p.next, Offset: -1}
		if e := c.b.first(i); e != nil {
			x.Next = e.offset
		}
		if !c.connected {
			x.End = -1
		}
		if p.blocked != nil {
			x.Stopped, x.Since, x.Offset = p.blocked, p.since, x.Next
		}
		all = append(all, x)
	}
	return all
}

// Close implements ingress.Consumer.
func (c *Consumer) Close(ctx context.Context) {
	first := false
	c.b.change(func() { first, c.closing = !c.closing, true })
	if !first {
		<-c.gone
		return
	}
	defer close(c.gone)
	c.wait(ctx)
	c.cut()
	c.link.Close()
	c.b.change(func() {
		c.leave()
		for e := range c.held {
			e.holder = nil
		}
		c.b.consumers = slices.DeleteFunc(c.b.consumers, func(other *Consumer) bool { return other == c })
	})
}

// wait returns once Work has returned every message and gets no other one. The
// context of Work ends with ctx.
func (c *Consumer) wait(ctx context.Context) {
	for over := ctx.Done(); ; {
		c.b.mu.Lock()
		through, changed := c.working() == 0 && (c.over || !c.waits()), c.b.changed
		c.b.mu.Unlock()
		if through {
			return
		}
		select {
		case <-changed:
		case <-over:
			over = nil
			c.b.change(func() { c.late = true })
			c.cut()
		}
	}
}

// waits reports whether the broker has a message for c that Work has not got.
func (c *Consumer) waits() bool {
	return slices.ContainsFunc(c.b.entries, func(e *entry) bool { return e.chosen == c && e.holder == nil })
}
