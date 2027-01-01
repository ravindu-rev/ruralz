// Copyright 2027 Revington
// SPDX-License-Identifier: Apache-2.0

package mqtt

import (
	"bytes"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"sync/atomic"

	"github.com/eclipse/paho.golang/packets"

	"github.com/ravindu-rev/ruralz/internal/gateway/messaging"
)

var (
	errProtocol = errors.New("the broker does not speak MQTT 5")
	errOld      = errors.New("the broker speaks an older version of MQTT than 5")
	errEndless  = errors.New("the broker sent a packet whose length has no end")
	errShort    = errors.New("the broker sent a message that ends before its content")
)

// scrap is how much of a message that is too large the client holds at a time.
const scrap = 16 << 10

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

// watch reads what a broker sends, and gives it to the library. The library makes
// room for a packet as large as its first bytes say, and takes any packet at any
// time, so a watch ends the connection when a packet is too large or out of place,
// and after the DISCONNECT of the broker.
//
// A message that is too large comes to nobody. The watch reads past it, since the
// broker does not know what the client takes (see dialer.hello).
type watch struct {
	from io.Reader
	// takes is what may come after the CONNACK, which greeted says that it came, and
	// largest the size of the largest packet.
	takes   kinds
	largest int
	greeted bool
	// past gets the Packet ID of each message of QoS 1 that is too large.
	past func(id uint16) error
	// pieces counts what was read of messages, which shows that a large one gets on.
	pieces atomic.Uint64

	// first has the fixed header of a packet, and head what the library has still to
	// read of it. rest is how much of the packet comes after it.
	first [5]byte
	head  []byte
	rest  int
	// loose says that the library has read a message of QoS 0. Whoever looks at it
	// takes it back.
	loose bool
}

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
	} else {
		n, err = w.take(p)
	}
	w.loose = w.kind() == packets.PUBLISH && w.qos() == 0 && len(w.head) == 0 && w.rest == 0
	return n, err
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
	large := size+w.rest > w.largest
	switch {
	case large && w.kind() == packets.PUBLISH:
		return w.skip()
	case large:
		return fmt.Errorf("a packet of the broker has %d bytes, more than %d", size+w.rest, w.largest)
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

// take reads on in a packet.
func (w *watch) take(p []byte) (int, error) {
	if w.rest == 0 {
		return 0, errShort
	}
	n, err := w.from.Read(p[:min(len(p), w.rest)])
	w.rest -= n
	if w.kind() == packets.PUBLISH {
		w.pieces.Add(1)
	}
	return n, err
}

// skip reads past a message that is too large: its topic, its Packet ID if it has
// one, and the rest.
func (w *watch) skip() error {
	topic, err := w.number()
	if err != nil {
		return err
	}
	if err := w.drop(int(topic)); err != nil {
		return err
	}
	if w.qos() == 0 {
		return w.drop(w.rest)
	}
	id, err := w.number()
	if err != nil {
		return err
	}
	if err := w.drop(w.rest); err != nil {
		return err
	}
	return w.past(id)
}

// number reads two bytes of a packet.
func (w *watch) number() (uint16, error) {
	var b [2]byte
	for n := 0; n < len(b); {
		got, err := w.take(b[n:])
		if err != nil {
			return 0, err
		}
		n += got
	}
	return binary.BigEndian.Uint16(b[:]), nil
}

// drop reads past n bytes of a packet.
func (w *watch) drop(n int) error {
	p := make([]byte, min(n, scrap))
	for n > 0 {
		got, err := w.take(p[:min(n, len(p))])
		if err != nil {
			return err
		}
		n -= got
	}
	return nil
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
