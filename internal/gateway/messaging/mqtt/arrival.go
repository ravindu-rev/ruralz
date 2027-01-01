// Copyright 2027 Revington
// SPDX-License-Identifier: Apache-2.0

package mqtt

import (
	"bufio"
	"errors"
	"fmt"
	"io"

	"github.com/eclipse/paho.golang/packets"

	"github.com/ravindu-rev/ruralz/internal/gateway/ingress"
	"github.com/ravindu-rev/ruralz/internal/gateway/messaging"
)

var (
	errEndless = errors.New("the broker sent a packet whose length has no end")
	errShort   = errors.New("the broker sent a message that ends before its content")
)

// arrival is a message as the client has read it, with what it needs to answer it. MQTT
// has neither a time nor a position for it.
type arrival struct {
	ingress.Message
	qos byte
	// id is its Packet ID, which one of QoS 0 does not have, and aliased says that it has
	// a Topic Alias.
	id      uint16
	aliased bool
	// oversize is the size of a packet with more than ingress.MaxMessageBytes, and zero
	// for any other one. The client has read past it and has no more of it than its
	// topic, its QoS and its Packet ID.
	oversize int64
}

// part is a part of a packet, of which left bytes have not been read.
type part struct {
	from *bufio.Reader
	left int
}

// cut takes the next n bytes off p, as a part of their own.
func (p *part) cut(n int) (*part, error) {
	if n > p.left {
		return nil, errShort
	}
	p.left -= n
	return &part{from: p.from, left: n}, nil
}

// octet reads one byte.
func (p *part) octet() (byte, error) {
	if p.left == 0 {
		return 0, errShort
	}
	p.left--
	return p.from.ReadByte()
}

// number reads two bytes.
func (p *part) number() (uint16, error) {
	high, err := p.octet()
	if err != nil {
		return 0, err
	}
	low, err := p.octet()
	return uint16(high)<<8 | uint16(low), err
}

// length reads a length of one to four bytes.
func (p *part) length() (n int, err error) {
	for i := range 4 {
		b, err := p.octet()
		if err != nil {
			return 0, err
		}
		if n |= int(b&0x7F) << (7 * i); b < 0x80 {
			return n, nil
		}
	}
	return 0, errEndless
}

// skip reads past n bytes.
func (p *part) skip(n int) error {
	if n > p.left {
		return errShort
	}
	p.left -= n
	_, err := p.from.Discard(n)
	return err
}

// text reads a text, which comes behind its length. The window holds it whole, so that
// nothing takes room beside the text itself.
func (p *part) text() (string, error) {
	n, err := p.number()
	if err != nil {
		return "", err
	}
	if int(n) > p.left {
		return "", errShort
	}
	b, err := p.from.Peek(int(n))
	if err != nil {
		return "", err
	}
	s := string(b)
	return s, p.skip(int(n))
}

// pass reads past a text.
func (p *part) pass() error {
	n, err := p.number()
	if err != nil {
		return err
	}
	return p.skip(int(n))
}

// read reads the message of which p is what its packet has after the fixed header.
func (m *arrival) read(p *part) error {
	if err := m.begin(p); err != nil {
		return err
	}
	n, err := p.length()
	if err != nil {
		return err
	}
	properties, err := p.cut(n)
	if err != nil {
		return err
	}
	for properties.left > 0 {
		if err := m.property(properties); err != nil {
			return err
		}
	}
	m.Value = make([]byte, p.left)
	p.left = 0
	_, err = io.ReadFull(p.from, m.Value)
	return err
}

// begin reads the topic and the Packet ID.
func (m *arrival) begin(p *part) (err error) {
	if m.Topic, err = p.text(); err == nil && m.qos > 0 {
		m.id, err = p.number()
	}
	return err
}

// property reads the next of the properties p. It keeps the Content Type and the first
// ingress.MaxHeaders of the user properties, wherever these stand, and makes room for
// nothing else.
//
// It looks at a property no closer than it takes to find its end. Some brokers pass on
// what no publisher may send, such as a text that is not UTF-8 or a second Content Type,
// of which the first one counts. A source that ended its connection for that would get
// the message again on the next one.
func (m *arrival) property(p *part) error {
	id, err := p.octet()
	if err != nil {
		return err
	}
	switch id {
	case packets.PropUser:
		return m.header(p)
	case packets.PropContentType:
		if m.ContentType != "" {
			return p.pass()
		}
		m.ContentType, err = p.text()
		return err
	case packets.PropResponseTopic, packets.PropCorrelationData:
		return p.pass()
	case packets.PropPayloadFormat:
		return p.skip(1)
	case packets.PropMessageExpiry:
		return p.skip(4)
	case packets.PropSubscriptionIdentifier:
		_, err = p.length()
		return err
	case packets.PropTopicAlias:
		m.aliased = true
		return p.skip(2)
	}
	return fmt.Errorf("%w: a message with the property 0x%02X", errProtocol, id)
}

// header reads a user property, and past it once the message has as many as Work gets.
func (m *arrival) header(p *part) (err error) {
	if len(m.Headers) == ingress.MaxHeaders {
		if err := p.pass(); err != nil {
			return err
		}
		return p.pass()
	}
	var h messaging.Header
	if h.Name, err = p.text(); err != nil {
		return err
	}
	if h.Value, err = p.text(); err != nil {
		return err
	}
	m.Headers = append(m.Headers, h)
	return nil
}
