// Copyright 2027 Revington
// SPDX-License-Identifier: Apache-2.0

package testmessage

import (
	"context"
	"fmt"
	"slices"
	"sync"

	"github.com/ravindu-rev/ruralz/internal/adminapi"
	"github.com/ravindu-rev/ruralz/internal/gateway/ingress"
	"github.com/ravindu-rev/ruralz/internal/gateway/messaging"
	"github.com/ravindu-rev/ruralz/internal/goroutine"
	"github.com/ravindu-rev/ruralz/pkg/config/v1alpha1"
)

// envelope is what a message may have beside the largest value and the largest header section
// of a request before it counts as a large one, as for JetStream.
const envelope = 4 << 10

// consumer is an ingress.Consumer whose messages a Desk has.
type consumer struct {
	desk     *Desk
	sub      ingress.Subscription
	protocol v1alpha1.UpstreamProtocol
	// working is the context of Work until Close, which ends it by cut.
	working context.Context
	cut     context.CancelFunc
	// works has a goroutine for each message that Work has.
	works goroutine.Group

	// The mu of the Desk guards these: the messages that Work has, and whether the consumer
	// closes.
	has     []*message
	closing bool
}

// Open returns what opens the consumers of protocol, which take the messages that d has for
// their event source. They connect to nothing, so each is ready at once and stays so.
func (d *Desk) Open(protocol v1alpha1.UpstreamProtocol) ingress.Open {
	return func(s ingress.Subscription) (ingress.Consumer, error) {
		if protocol != v1alpha1.UpstreamProtocolKafka && s.MaxInFlight < 1 {
			return nil, fmt.Errorf("maxInFlight is %d", s.MaxInFlight)
		}
		c := &consumer{desk: d, sub: s, protocol: protocol}
		c.working, c.cut = context.WithCancel(context.Background())
		if s.OnState != nil {
			s.OnState(messaging.State{Connected: true})
		}
		d.mu.Lock()
		defer d.mu.Unlock()
		d.consumers = append(d.consumers, c)
		d.offer()
		return c, nil
	}
}

// Close implements ingress.Consumer. What Work gives back goes to the next consumer of the
// source.
func (c *consumer) Close(ctx context.Context) {
	d := c.desk
	d.mu.Lock()
	c.closing = true
	for _, m := range c.has {
		m.stop()
	}
	d.mu.Unlock()
	defer c.cut()
	defer context.AfterFunc(ctx, c.cut)()
	defer func() {
		d.mu.Lock()
		defer d.mu.Unlock()
		d.consumers = slices.DeleteFunc(d.consumers, func(other *consumer) bool { return other == c })
	}()
	c.works.Wait()
}

// Lag implements ingress.Consumer: what waits are the messages of test cases, and no broker
// counts them.
func (c *consumer) Lag() (messages int64, known bool) { return 0, false }

// Partitions implements ingress.Consumer: a Desk has none.
func (c *consumer) Partitions() []ingress.Partition { return nil }

// takes reports whether m is for c and c has room for it, by what ingress.Subscription says of
// that. The mu of the Desk is held, as it is for hand.
func (c *consumer) takes(m *message) bool {
	switch {
	case c.closing || c.protocol != m.protocol || c.sub.Source != m.source || !reads(c.protocol, c.sub.Topics, m.Topic):
		return false
	case c.protocol == v1alpha1.UpstreamProtocolKafka:
		// Desk.offer counts those of each topic.
		return true
	}
	return len(c.has) < c.sub.MaxInFlight && (!c.isLarge(m) || !slices.ContainsFunc(c.has, c.isLarge))
}

// isLarge reports whether m is larger than a request may be.
func (c *consumer) isLarge(m *message) bool {
	return sizeOf(m.Message) > max(c.sub.MaxValueBytes, 0)+max(c.sub.MaxHeaderBytes, 0)+envelope
}

// hand has Work do m until ctx ends. A panic there is the end of that work and not of the
// consumer.
func (c *consumer) hand(ctx context.Context, m *message) {
	ctx, cut := context.WithCancel(ctx)
	stop := make(chan struct{})
	m.at, m.cut, m.stop = c, cut, sync.OnceFunc(func() { close(stop) })
	m.ends, m.letter = nil, nil
	c.has = append(c.has, m)
	c.works.Go(func() {
		defer cut()
		done := false
		defer func() { c.returned(m, done) }()
		_ = c.sub.Try(func() error {
			done = c.sub.Work(ctx, &ingress.Delivery{
				Message: m.Message, Stop: stop, Pause: func(bool) {},
				Tell: func(p ingress.Progress) { c.desk.tell(m, &p) },
				Take: func(t *ingress.Taken) { c.desk.take(m, t) },
			})
			return nil
		})
	})
}

// returned takes m back from Work, which is or is not done with it. A message that the source
// has paused at has come to its end as well.
func (c *consumer) returned(m *message, done bool) {
	d := c.desk
	d.mu.Lock()
	defer d.mu.Unlock()
	c.has = slices.DeleteFunc(c.has, func(other *message) bool { return other == m })
	m.at, m.stop, m.cut = nil, nil, nil
	switch {
	case m.ends != nil && (done || m.ends.Result == adminapi.TestPause):
		d.end(m, *m.ends)
	case done:
		d.end(m, adminapi.TestOutcome{Result: adminapi.TestDone})
	default:
		m.from, m.until = c, d.c.Clock.Now().Add(rest)
		m.look()
	}
	d.settle()
}
