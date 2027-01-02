// Copyright 2027 Revington
// SPDX-License-Identifier: Apache-2.0

package mqtt

import (
	"bufio"
	"bytes"
	"errors"
	"fmt"
	"io"
	"sync/atomic"

	"github.com/eclipse/paho.golang/packets"

	"github.com/ravindu-rev/ruralz/internal/gateway/ingress"
	"github.com/ravindu-rev/ruralz/internal/gateway/messaging"
)

var (
	errProtocol = errors.New("the broker does not speak MQTT 5")
	errOld      = errors.New("the broker speaks an older version of MQTT than 5")
)

// windowBytes is how much the client holds of a message beside what it makes of that: as
// much as the longest text may have.
const windowBytes = 64 << 10

// kinds is a set of packets by their type.
type kinds uint16

// has reports whether t is among them.
func (k kinds) has(t byte) bool { return k&(1<<t) != 0 }

// forPublisher is what a broker sends to a client that publishes with QoS 1 at
// most, and forConsumer what it sends to one that subscribes with that.
const (
	forPublisher = kinds(1<<packets.PUBACK | 1<<packets.PINGRESP | 1<<packets.DISCONNECT)
	forConsumer  = kinds(1<<packets.PUBLISH | 1<<packets.SUBACK | 1<<packets.UNSUBACK | 1<<packets.PINGRESP | 1<<packets.DISCONNECT)
)

// call is a message that begins to come, which large says that it is larger than a
// request may be.
type call struct {
	qos   byte
	large bool
}

// taker gets the messages that a watch reads.
type taker interface {
	// await returns once the client has room for a message, of which it holds nothing
	// before, and reports whether it takes it: else nobody gets it.
	await(c call) (takes bool, err error)
	// arrive gets a message that the client has read, or read past.
	arrive(m *arrival) error
}

// watch reads what a broker sends, and gives it to the library. The library makes
// room for a packet as large as its first bytes say, and takes any packet at any
// time, so a watch ends the connection when a packet is too large or out of place,
// and after the DISCONNECT of the broker.
//
// The library never sees a message: it would read on however many come, make room for
// each of them more than once, and for a user property of five bytes many times those.
// The watch reads a message and hands it over by itself, before it reads on.
type watch struct {
	from io.Reader
	// takes is what may come after the CONNACK, which greeted says that it came.
	takes   kinds
	greeted bool
	// largest is the size of the largest packet with a message that a request may be. A
	// message may have as many as ingress.MaxMessageBytes, and is a large one then.
	largest int
	to      taker
	// pieces counts what was read of messages, which shows that a large one gets on.
	pieces atomic.Uint64

	// first has the fixed header of a packet, and head what the library has still to
	// read of it. rest is how much of the packet comes after it.
	first [5]byte
	head  []byte
	rest  int
	// window has what the client reads next of a message; nil before the first one.
	window *bufio.Reader
}

// body is the rest of a message for the window, which so reads no byte of what comes
// after it.
type body struct{ *watch }

// Read implements io.Reader.
func (b body) Read(p []byte) (int, error) { return b.take(p) }

// Read implements io.Reader for the library. It returns bytes of one packet at a
// time.
func (w *watch) Read(p []byte) (n int, err error) {
	for len(w.head) == 0 && w.rest == 0 {
		if err := w.next(); err != nil {
			return 0, err
		}
	}
	if len(w.head) > 0 {
		n = copy(p, w.head)
		w.head = w.head[n:]
		return n, nil
	}
	return w.take(p)
}

// kind returns the type of the packet.
func (w *watch) kind() byte { return w.first[0] >> 4 }

// qos returns the quality of service of a PUBLISH.
func (w *watch) qos() byte { return w.first[0] >> 1 & 3 }

// next reads the fixed header of the next packet: the type with its flags, and one
// to four bytes of the length of the rest. Of a packet that the library does not get
// it reads all.
func (w *watch) next() error {
	size := 0
	for size < 2 || w.first[size-1] >= 0x80 {
		if size == len(w.first) {
			return errEndless
		}
		if _, err := io.ReadFull(w.from, w.first[size:size+1]); err != nil {
			return err
		}
		if size++; size == 1 {
			if err := w.expected(); err != nil {
				return err
			}
		}
	}
	for i, b := range w.first[1:size] {
		w.rest |= int(b&0x7F) << (7 * i)
	}
	switch all := size + w.rest; {
	case w.kind() == packets.PUBLISH:
		return w.message(all)
	case all > largestPacket:
		return fmt.Errorf("a packet of the broker has %d bytes, more than %d", all, largestPacket)
	case !w.greeted && w.rest == 2:
		// The CONNACK of MQTT 5 has one byte more at least.
		return messaging.Refused(messaging.ReasonSignIn, errOld)
	case w.kind() == packets.DISCONNECT:
		body := make([]byte, w.rest)
		if _, err := io.ReadFull(w.from, body); err != nil {
			return err
		}
		return farewell(body)
	}
	w.greeted, w.head = true, w.first[:size]
	return nil
}

// expected returns an error for a packet that the broker may not send now.
func (w *watch) expected() error {
	t := w.kind()
	switch {
	case !w.greeted && t != packets.CONNACK:
		return fmt.Errorf("%w: its first byte is 0x%02X", errProtocol, w.first[0])
	case w.greeted && !w.takes.has(t), t != packets.PUBLISH && w.first[0]&0xF != 0, t == packets.PUBLISH && w.qos() > 1:
		return fmt.Errorf("the broker sent a packet out of place, which begins with 0x%02X", w.first[0])
	}
	return nil
}

// take reads on in a packet that has not come whole.
func (w *watch) take(p []byte) (int, error) {
	n, err := w.from.Read(p[:min(len(p), w.rest)])
	w.rest -= n
	if n > 0 && w.kind() == packets.PUBLISH {
		w.pieces.Add(1)
	}
	return n, err
}

// message hands over a message whose packet has size bytes, its fixed header
// included.
func (w *watch) message(size int) error {
	if w.window == nil {
		w.window = bufio.NewReaderSize(body{w}, windowBytes)
	}
	m, p := &arrival{qos: w.qos()}, &part{from: w.window, left: w.rest}
	if size > ingress.MaxMessageBytes {
		m.oversize = int64(size)
		if err := m.begin(p); err != nil {
			return err
		}
		if err := p.skip(p.left); err != nil {
			return err
		}
		return w.to.arrive(m)
	}
	takes, err := w.to.await(call{qos: m.qos, large: size > w.largest})
	switch {
	case err != nil:
		return err
	case !takes:
		return p.skip(p.left)
	}
	if err := m.read(p); err != nil {
		return err
	}
	return w.to.arrive(m)
}

// farewell returns why a broker ends the connection with a DISCONNECT, which
// goes without a body for reason code 0.
func farewell(body []byte) error {
	d := packets.Disconnect{Properties: &packets.Properties{}}
	if len(body) > 0 {
		if err := d.Unpack(bytes.NewBuffer(body)); err != nil {
			return fmt.Errorf("a DISCONNECT that nobody can read: %w", err)
		}
	}
	return parted(&d)
}
