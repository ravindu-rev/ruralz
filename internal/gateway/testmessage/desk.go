// Copyright 2027 Revington
// SPDX-License-Identifier: Apache-2.0

// Package testmessage gives the event sources of a Node their messages by hand, in the place
// of the brokers: those of the cases of ruralz test run, which come at /test/messages of the
// admin port (docs/architecture/03-data-plane.md "Messages of a test run"). Only a Node with
// the process setting RURALZ_TEST_MESSAGES has a Desk.
//
// The consumers that a Desk opens keep to the contract of package ingress. So the engine of
// the event sources, the request handler and the building of dead letters are what every Node
// runs, and nothing here decides on a message. A Desk is to its consumers what a broker is to
// those of messaging/kafka, nats and mqtt:
//
//   - It has the messages in their order, and gives each to a consumer that reads its topic
//     and has room for it.
//   - It has a message come again that Work gives back, until Work is done with it, unless no
//     event source of the active Revision reads it, the Node drains or nobody waits for its
//     answer any more.
//
// Whoever sent a message hears how far it is each time that it has to wait, and at its end what
// became of it. A dead letter goes to no broker but into that answer, and a source that pauses
// at a message is through with it: nothing stands still for the next one.
package testmessage

import (
	"context"
	"net/http"
	"slices"
	"sync"
	"time"

	"github.com/ravindu-rev/ruralz/internal/adminapi"
	"github.com/ravindu-rev/ruralz/internal/clock"
	"github.com/ravindu-rev/ruralz/internal/gateway/snapshot"
	"github.com/ravindu-rev/ruralz/pkg/config/v1alpha1"
)

// rest is how long a message does not go back to the consumer that has just given it back
// (target), which often closes next.
const rest = 250 * time.Millisecond

// Config is what a Desk has of its Node. Every field is required.
type Config struct {
	// Active returns the active snapshot, whose event sources the messages are for; nil
	// before the first one.
	Active func() *snapshot.Snapshot
	// RequestID returns the requestId of a problem document (admin.RequestID).
	RequestID func(*http.Request) string
	Clock     clock.Clock
}

// Desk has the messages of ruralz test run. It is safe for concurrent use.
type Desk struct {
	c Config

	mu sync.Mutex
	// consumers are the open ones, the newest last.
	consumers []*consumer
	// messages are those that have not come to their end, in the order in which they came,
	// and came counts all there ever were.
	messages []*message
	came     int
	// requests is how many requests have a place.
	requests int
	// drains is set once the Node drains.
	drains bool
}

// New returns a Desk without a message.
func New(c Config) *Desk { return &Desk{c: c} }

// Revised is told that another snapshot is active, and that the engine of the event sources
// knows of it. A message that waits for a source which that one does not have comes to its end.
func (d *Desk) Revised() {
	d.mu.Lock()
	defer d.mu.Unlock()
	d.settle()
}

// Drain is told that the Node drains. No other message comes, and those that are there come to
// their end: at once, or when the source that works on one is done with it or gives it back.
func (d *Desk) Drain() {
	d.mu.Lock()
	defer d.mu.Unlock()
	d.drains = true
	d.settle()
}

// put takes m. Whoever calls it calls follow next.
func (d *Desk) put(m *message) {
	d.mu.Lock()
	defer d.mu.Unlock()
	d.came++
	m.arrive(d.came, d.c.Clock.Now())
	d.messages = append(d.messages, m)
	d.settle()
}

// follow gives line what there is to say of m, each time that there is something new, and
// returns once that was what became of it. When ctx ends nobody waits for m any more, and it
// comes to its end at once.
func (d *Desk) follow(ctx context.Context, m *message, line func(o *adminapi.TestOutcome)) {
	gone := ctx.Done()
	for {
		o, rests := d.look(m)
		if o != nil {
			line(o)
			if o.Result != "" {
				return
			}
		}
		if d.wait(m, rests, gone) {
			gone = nil
			d.callOff(m)
		}
	}
}

// look returns what there is to say of m, nil for nothing new, and how long it rests.
func (d *Desk) look(m *message) (o *adminapi.TestOutcome, rests time.Duration) {
	d.mu.Lock()
	defer d.mu.Unlock()
	o, m.says = m.says, nil
	if m.at == nil && m.from != nil {
		rests = m.until.Sub(d.c.Clock.Now())
	}
	return o, rests
}

// wait returns once there may be something new of m, which goes to a consumer after rests
// where that is more than zero. It reports whether gone has closed.
func (d *Desk) wait(m *message, rests time.Duration, gone <-chan struct{}) bool {
	var due <-chan time.Time
	if rests > 0 {
		t := d.c.Clock.NewTimer(rests)
		defer t.Stop()
		due = t.C()
	}
	select {
	case <-m.news:
	case <-due:
		d.mu.Lock()
		defer d.mu.Unlock()
		d.offer()
	case <-gone:
		return true
	}
	return false
}

// callOff has m come to its end: at once, or as soon as Work returns, which is cut off.
func (d *Desk) callOff(m *message) {
	d.mu.Lock()
	defer d.mu.Unlock()
	m.gone = true
	if m.at != nil {
		m.stop()
		m.cut()
	}
	d.settle()
}

// settle ends the messages that wait in vain, and offers the others. d.mu is held, as it is
// for whatever settle calls.
func (d *Desk) settle() {
	snap := d.c.Active()
	for _, m := range slices.Clone(d.messages) {
		if m.at == nil && (m.gone || d.drains || !m.isFor(snap)) {
			d.end(m, adminapi.TestOutcome{Attempts: m.last.Attempts, Status: m.last.Status, Code: m.last.Code, Result: adminapi.TestBack})
		}
	}
	d.offer()
}

// end is the end of m, of which o says what became of it.
func (d *Desk) end(m *message, o adminapi.TestOutcome) {
	d.messages = slices.DeleteFunc(d.messages, func(other *message) bool { return other == m })
	m.say(o)
}

// offer hands each message that waits to a consumer that takes it. One that none takes now
// holds up those behind it in its lane, unless it rests. Of a lane of Kafka one message is at
// work at a time, whichever consumer has it.
func (d *Desk) offer() {
	now, held := d.c.Clock.Now(), map[lane]bool{}
	for _, m := range d.messages {
		l := m.lane()
		if m.at == nil && !held[l] {
			rests := now.Before(m.until)
			if c := d.taker(m, rests); c != nil {
				c.hand(c.working, m)
			} else if !rests {
				held[l] = true
			}
		}
		if m.at != nil && m.protocol == v1alpha1.UpstreamProtocolKafka {
			held[l] = true
		}
	}
}

// taker returns the newest consumer that takes m now, which is not the one that has given it
// back while it rests. It is nil for none.
func (d *Desk) taker(m *message, rests bool) *consumer {
	for _, c := range slices.Backward(d.consumers) {
		if c.takes(m) && (!rests || c != m.from) {
			return c
		}
	}
	return nil
}
