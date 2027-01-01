// Copyright 2027 Revington
// SPDX-License-Identifier: Apache-2.0

package eventsource

import (
	"errors"
	"fmt"
	"runtime/debug"
	"slices"
	"sync/atomic"
	"time"

	"github.com/ravindu-rev/ruralz/internal/gateway/body"
	"github.com/ravindu-rev/ruralz/internal/gateway/ingress"
	"github.com/ravindu-rev/ruralz/internal/gateway/messaging"
	"github.com/ravindu-rev/ruralz/internal/gateway/snapshot"
	"github.com/ravindu-rev/ruralz/internal/telemetry/emit"
	"github.com/ravindu-rev/ruralz/pkg/config/v1alpha1"
)

// reads is what a consumer reads. A Revision whose source reads anything else has no
// Routes for the messages of the consumer, or wants them from another place in the topic.
type reads struct {
	protocol      v1alpha1.UpstreamProtocol
	topics        []string
	group, stream string
	start         v1alpha1.EventStart
	maxFetchBytes int64
}

// readsOf returns what a consumer of src reads.
func readsOf(src *snapshot.EventSource) reads {
	return reads{
		protocol: src.Protocol, topics: src.Topics, group: src.Group, stream: src.Stream, start: src.Start, maxFetchBytes: src.MaxFetchBytes,
	}
}

// of reports whether r is what src reads.
func (r *reads) of(src *snapshot.EventSource) bool {
	return r.protocol == src.Protocol && r.group == src.Group && r.stream == src.Stream && r.start == src.Start &&
		r.maxFetchBytes == src.MaxFetchBytes && slices.Equal(r.topics, src.Topics)
}

// asks is how much a consumer of JetStream or MQTT asks for at a time; zero for Kafka.
type asks struct {
	messages                int
	valueBytes, headerBytes int64
}

// asksOf returns how much src asks for under snap.
func asksOf(snap *snapshot.Snapshot, src *snapshot.EventSource) asks {
	if src.Protocol == v1alpha1.UpstreamProtocolKafka {
		return asks{}
	}
	l := &snap.Gateway.Limits
	return asks{messages: src.MaxInFlight, valueBytes: l.MaxRequestBodyBytes, headerBytes: l.MaxRequestHeaderBytes}
}

// consumer is one client that reads for a source, with what it has of the Node.
type consumer struct {
	s      *source
	reads  reads
	asks   asks
	stripe emit.Stripe

	// lease is its way to the brokers, and memory what a client of Kafka fetches into.
	lease  snapshot.BrokerLease
	memory body.Account
	client ingress.Consumer

	// state is what the client said of its connection last.
	state atomic.Pointer[messaging.State]
	// leaves is closed when the consumer begins to close. gone is set once it has closed
	// and given back what it had, and with first no other consumer of the source starts
	// before that.
	leaves chan struct{}
	first  bool
	gone   atomic.Bool
}

// errNoRoom is why a source of Kafka does not start without room for what it fetches.
var errNoRoom = errors.New("limits.maxBufferedBytes has no room for maxFetchBytes")

// open starts a consumer of src, which is the source s in the pinned snapshot snap. The
// client connects in the background.
func (s *source) open(snap *snapshot.Snapshot, src *snapshot.EventSource, asks asks) (c *consumer, err error) {
	opened := &consumer{s: s, reads: readsOf(src), asks: asks, stripe: s.e.c.Snapshots.ConnStripe(), leaves: make(chan struct{})}
	defer func() {
		if v := recover(); v != nil {
			s.log.fault(v, debug.Stack())
			c, err = nil, errFault
		}
		if err != nil {
			opened.giveBack()
		}
	}()
	open := s.e.c.Consumers[src.Protocol]
	if open == nil {
		return nil, fmt.Errorf("the Node has no consumer for the protocol %s", src.Protocol)
	}
	opened.memory.Bind(s.e.c.Budget, body.Gate, opened.stripe)
	if opened.memory.Reserve(src.MaxFetchBytes) != nil {
		return nil, errNoRoom
	}
	if opened.lease, err = src.Brokers.Lease(func() { s.look(true) }); err != nil {
		return nil, err
	}
	sub := ingress.Subscription{
		Connection: opened.lease.Connection(), Topics: src.Topics, Group: src.Group, Stream: src.Stream, Start: src.Start,
		MaxInFlight: src.MaxInFlight, MaxFetchBytes: src.MaxFetchBytes,
		MaxValueBytes: snap.Gateway.Limits.MaxRequestBodyBytes, MaxHeaderBytes: snap.Gateway.Limits.MaxRequestHeaderBytes,
		Work: opened.work, Dropped: opened.dropped, Logger: s.log.log,
	}
	sub.OnState = opened.onState
	if opened.client, err = open(sub); err != nil {
		return nil, err
	}
	return opened, nil
}

// onState implements messaging.Connection.OnState.
func (c *consumer) onState(st messaging.State) {
	c.state.Store(&st)
	c.s.look(false)
}

// dropped implements ingress.Subscription.Dropped. Nobody gets the message, so that is its
// end.
func (c *consumer) dropped(topic string, size int64) {
	defer c.recovered()
	c.s.metrics.Load().Messages[emit.IngressDropped].Add(c.stripe, 1)
	c.s.log.dropped(topic, size)
}

// takes reports whether c takes messages.
func (c *consumer) takes() bool {
	st := c.state.Load()
	return st != nil && st.Connected
}

// why returns why c takes no messages; nil while it does, and before its first try to
// connect has ended.
func (c *consumer) why() error {
	if st := c.state.Load(); st != nil && st.Err != nil {
		return st.Err
	}
	return nil
}

// suits reports whether c may go on as it is for src, which asks for asks at a time. c may
// be nil. When it may, its lease belongs to the snapshot of src from then on.
func (c *consumer) suits(src *snapshot.EventSource, asks asks) bool {
	return c != nil && c.reads.of(src) && c.asks == asks && src.Brokers.Keep(c.lease)
}

// fits reports whether snap has the source as c reads it, so that its messages have their
// place there. It is the Fits of their arrivals.
func (c *consumer) fits(snap *snapshot.Snapshot) bool {
	src := snap.EventSources[c.s.name]
	return src != nil && c.reads.of(src)
}

// close closes the client, whose messages that are at work have until then, and gives back
// what c had, also when the client has a fault.
func (c *consumer) close(then time.Time) {
	defer c.recovered()
	defer func() {
		c.gone.Store(true)
		c.s.look(false)
	}()
	defer c.giveBack()
	defer c.recovered()
	close(c.leaves)
	c.s.e.close(c, then)
}

// recovered is deferred, and ends a panic of the function that defers it.
func (c *consumer) recovered() {
	if v := recover(); v != nil {
		c.s.log.fault(v, debug.Stack())
	}
}

// giveBack gives back what c has of the Node.
func (c *consumer) giveBack() {
	c.memory.ReleaseAll()
	if c.lease != nil {
		c.lease.Release()
	}
}
