// Copyright 2027 Revington
// SPDX-License-Identifier: Apache-2.0

package mqtt

import (
	"errors"
	"fmt"
	"io"
	"sync/atomic"

	"github.com/eclipse/paho.golang/packets"
	"github.com/eclipse/paho.golang/paho"

	"github.com/ravindu-rev/ruralz/internal/gateway/messaging"
	"github.com/ravindu-rev/ruralz/internal/gateway/messaging/wire"
	"github.com/ravindu-rev/ruralz/internal/gateway/mqtt/packet"
)

var (
	errNoSharing  = errors.New("the broker says that it has no shared subscriptions")
	errOnlyQoS0   = errors.New("the Maximum QoS of the broker is 0")
	errNoWildcard = errors.New("the broker says that it has no subscriptions with + or #")
	errNoRoom     = errors.New("a SUBSCRIBE is larger than the Maximum Packet Size of the broker")
)

// desk is the side of a client that consumes: it hands what the broker sends to the
// goroutine of the visit, one after the other.
type desk struct {
	line *line
	// filters are the topic filters of the source.
	filters []string

	// in gets the answers of the broker and arrivals its messages, each before the next
	// one is read, and so in their order. calls gets a message before that, as it begins
	// to come, and turns then says whether Work gets it. Until then nothing more is read.
	in       chan packets.Packet
	arrivals chan *arrival
	calls    chan call
	turns    chan bool
	// pongs counts the answers to pings, and news gets a value with each.
	pongs atomic.Uint64
	news  chan struct{}
}

func newDesk(l *line, filters []string) *desk {
	return &desk{
		line: l, filters: filters, in: make(chan packets.Packet), arrivals: make(chan *arrival),
		calls: make(chan call), turns: make(chan bool, 1), news: make(chan struct{}, 1),
	}
}

// agree implements side. A broker ends the connection of a client that asks for
// what its CONNACK says it does not have.
func (d *desk) agree(ack *paho.Connack) error {
	p := ack.Properties
	switch {
	case p == nil:
		return nil
	case !p.SharedSubAvailable:
		return messaging.Refused(messaging.ReasonNoSharing, errNoSharing)
	case p.MaximumQoS != nil && *p.MaximumQoS == 0:
		return messaging.Refused(messaging.ReasonNoSharing, errOnlyQoS0)
	}
	for _, filter := range d.filters {
		if !p.WildcardSubAvailable && packet.Wildcard(filter) {
			return messaging.Refused(messaging.ReasonNotReadable, errNoWildcard)
		}
		if size, _ := subscribe(mostIDs, filter).WriteTo(io.Discard); p.MaximumPacketSize != nil && size > int64(*p.MaximumPacketSize) {
			return messaging.Refused(messaging.ReasonNotReadable, fmt.Errorf("%w: the one of %s has %d bytes", errNoRoom, wire.Quote(filter), size))
		}
	}
	return nil
}

// await implements side.
func (d *desk) await(c call) (takes bool, err error) {
	select {
	case d.calls <- c:
	case <-d.line.wire.Done():
		return false, d.line.wire.Err()
	}
	select {
	case takes = <-d.turns:
		return takes, nil
	case <-d.line.wire.Done():
		return false, d.line.wire.Err()
	}
}

// arrive implements side.
func (d *desk) arrive(m *arrival) error { return hand(d, d.arrivals, m) }

// hear implements side.
func (d *desk) hear(p packets.Packet) error { return hand(d, d.in, p) }

// hand gives the visit what the broker sent, unless the connection ends before.
func hand[T any](d *desk, to chan<- T, what T) error {
	select {
	case to <- what:
		return nil
	case <-d.line.wire.Done():
		return d.line.wire.Err()
	}
}

// ponged implements side.
func (d *desk) ponged() {
	d.pongs.Add(1)
	select {
	case d.news <- struct{}{}:
	default:
	}
}
