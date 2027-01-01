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

// oversize stands for a message of QoS 1 that is too large for the client, which
// knows no more of it than the Packet ID.
type oversize struct{ packets.Publish }

// desk is the side of a client that consumes: it hands what the broker sends to the
// goroutine of the visit, one after the other.
type desk struct {
	line *line
	// filters are the topic filters of the source.
	filters []string

	// in gets the messages of QoS 1 and the answers of the broker in their order, and
	// loosely the messages of QoS 0. taken gets a value once the last of those is
	// handed over.
	in      chan packets.Packet
	loosely chan *paho.Publish
	taken   chan struct{}
	// pongs counts the answers to pings, and news gets a value with each.
	pongs atomic.Uint64
	news  chan struct{}
}

func newDesk(l *line, filters []string) *desk {
	return &desk{
		line: l, filters: filters, in: make(chan packets.Packet), loosely: make(chan *paho.Publish),
		taken: make(chan struct{}, 1), news: make(chan struct{}, 1),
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

// hear implements side.
func (d *desk) hear(p packets.Packet) error {
	select {
	case d.in <- p:
	case <-d.line.wire.Done():
	}
	return nil
}

// loose implements side.
func (d *desk) loose(m *paho.Publish) {
	select {
	case d.loosely <- m:
	case <-d.line.wire.Done():
	}
	d.taken <- struct{}{} // The library reads no other message before passed has it.
}

// passed implements side.
func (d *desk) passed() {
	select {
	case <-d.taken:
	case <-d.line.wire.Done():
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
