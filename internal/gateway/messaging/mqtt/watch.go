// Copyright 2027 Revington
// SPDX-License-Identifier: Apache-2.0

package mqtt

import (
	"bytes"
	"errors"
	"fmt"

	"github.com/eclipse/paho.golang/packets"

	"github.com/ravindu-rev/ruralz/internal/gateway/messaging"
)

var (
	errProtocol = errors.New("the broker does not speak MQTT 5")
	errOld      = errors.New("the broker speaks an older version of MQTT than 5")
)

// kinds is a set of packets by their type.
type kinds uint16

func kindsOf(types ...byte) kinds {
	var k kinds
	for _, t := range types {
		k |= 1 << t
	}
	return k
}

// has reports whether t is among them.
func (k kinds) has(t byte) bool { return k&(1<<t) != 0 }

// forPublisher is what a broker sends to a client that publishes with QoS 1 at
// most.
const forPublisher = kinds(1<<packets.PUBACK | 1<<packets.PINGRESP | 1<<packets.DISCONNECT)

// watch follows what a broker sends before the library reads it. The library
// makes room for a packet as large as its first bytes say, and takes any packet
// at any time, so a watch ends the connection when a packet is too large or out
// of place, and after the DISCONNECT of the broker.
type watch struct {
	// takes is what may come after the CONNACK, which greeted says that it came.
	takes   kinds
	greeted bool

	// head is the fixed header of a packet as far as it came. inside says that it
	// is complete, and rest is how much of the packet is still to come.
	head   []byte
	inside bool
	rest   int
	// body has the rest of a DISCONNECT.
	body []byte
}

// see takes the next bytes of the broker.
func (w *watch) see(p []byte) error {
	for len(p) > 0 {
		if !w.inside {
			w.head = append(w.head, p[0])
			p = p[1:]
			if err := w.begin(); err != nil {
				return err
			}
		} else {
			n := min(w.rest, len(p))
			if w.kind() == packets.DISCONNECT {
				w.body = append(w.body, p[:n]...)
			}
			w.rest -= n
			p = p[n:]
		}
		if !w.inside || w.rest > 0 {
			continue
		}
		if w.kind() == packets.DISCONNECT {
			return farewell(w.body)
		}
		w.head, w.inside = w.head[:0], false
	}
	return nil
}

func (w *watch) kind() byte { return w.head[0] >> 4 }

// begin reads the fixed header as far as it came: the type with its flags, and
// one to four bytes of the length of the rest.
func (w *watch) begin() error {
	if len(w.head) == 1 {
		t := w.kind()
		switch {
		case !w.greeted && t != packets.CONNACK:
			return fmt.Errorf("%w: its first byte is 0x%02X", errProtocol, w.head[0])
		case w.greeted && !w.takes.has(t), t != packets.PUBLISH && w.head[0]&0xF != 0:
			return fmt.Errorf("the broker sent a packet out of place, which begins with 0x%02X", w.head[0])
		}
		return nil
	}
	if w.head[len(w.head)-1] >= 0x80 {
		if len(w.head) == 5 {
			return errors.New("the broker sent a packet whose length has no end")
		}
		return nil
	}
	for i, b := range w.head[1:] {
		w.rest |= int(b&0x7F) << (7 * i)
	}
	if size := len(w.head) + w.rest; size > largestPacket {
		return fmt.Errorf("a packet of the broker has %d bytes, more than %d", size, largestPacket)
	}
	if !w.greeted && w.rest == 2 {
		// The CONNACK of MQTT 5 has one byte more at least.
		return messaging.Refused(messaging.ReasonSignIn, errOld)
	}
	w.greeted, w.inside = true, true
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
