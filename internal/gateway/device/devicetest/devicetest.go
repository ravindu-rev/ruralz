// Copyright 2027 Revington
// SPDX-License-Identifier: Apache-2.0

// Package devicetest has a device for the tests of what serves devices. It speaks
// MQTT 3.1.1 or 5.0 on any connection, sends what its test says, and does nothing of
// its own accord.
package devicetest

import (
	"errors"
	"fmt"
	"net"
	"sync"
	"testing"
	"time"

	"github.com/ravindu-rev/ruralz/internal/gateway/mqtt/packet"
)

// patience is how long a device waits for the server until its test has failed.
const patience = 30 * time.Second

// Closed is what Hears returns once the connection has ended.
const Closed = "closed"

// Device is the device at one end of a connection. Whatever the server sends is read
// at once, so a test holds it up in nothing.
type Device struct {
	t    testing.TB
	v    packet.Version
	conn net.Conn
	// got is what the server sent. It closes once nothing more comes.
	got chan packet.Packet
}

// New returns a device that speaks version v on conn, which ends with the test.
func New(t testing.TB, conn net.Conn, v packet.Version) *Device {
	d := &Device{t: t, v: v, conn: conn, got: make(chan packet.Packet, 64)}
	var reading sync.WaitGroup
	reading.Go(d.read)
	t.Cleanup(func() {
		_ = conn.Close()
		for range d.got {
			// Nobody looked at this one.
		}
		reading.Wait()
	})
	return d
}

// read reads what the server sends until the connection ends.
func (d *Device) read() {
	defer close(d.got)
	in := packet.NewReader(d.conn, packet.Server, packet.Limits{Packet: packet.MaxSize, Head: packet.MaxSize})
	in.SetVersion(d.v)
	for {
		p, err := in.Next()
		if problem := (*packet.Error)(nil); errors.As(err, &problem) {
			d.t.Errorf("the server sent what no device takes: %v", err)
		}
		if err != nil {
			return
		}
		d.got <- p
	}
}

// Version returns the version that the device speaks.
func (d *Device) Version() packet.Version { return d.v }

// Send sends packets. What a server that has closed the connection does not take is
// lost, as it is for any device.
func (d *Device) Send(ps ...packet.Packet) {
	d.t.Helper()
	var b []byte
	for _, p := range ps {
		var err error
		if b, err = p.Append(b, d.v); err != nil {
			d.t.Fatalf("a %s that no device sends: %v", p.Type(), err)
		}
	}
	d.Raw(string(b))
}

// Raw sends bytes that need not be a packet.
func (d *Device) Raw(b string) { _, _ = d.conn.Write([]byte(b)) }

// Next returns the next packet of the server, and nil once the connection has ended.
func (d *Device) Next() packet.Packet {
	d.t.Helper()
	select {
	case p := <-d.got:
		return p
	case <-time.After(patience):
		d.t.Fatal("the server says nothing")
		return nil
	}
}

// Hears returns the next packet of the server in a few words: its type, the packet
// identifier of a PUBACK, its reason code, which in 3.1.1 is the return code of a
// CONNACK, and its Reason String where it has one. It is Closed once the connection
// has ended.
func (d *Device) Hears() string {
	d.t.Helper()
	switch p := d.Next().(type) {
	case nil:
		return Closed
	case *packet.Connack:
		return words(p, "", p.Code, &p.Properties)
	case *packet.Ack:
		return words(p, fmt.Sprintf(" %d", p.ID), p.Code, &p.Properties)
	case *packet.Disconnect:
		return words(p, "", p.Code, &p.Properties)
	default:
		return p.Type().String()
	}
}

// words returns p as Hears does.
func words(p packet.Packet, id string, code packet.ReasonCode, with *packet.Properties) string {
	s := fmt.Sprintf("%s%s 0x%02X", p.Type(), id, uint8(code))
	if reason, ok := with.Text(packet.ReasonString); ok {
		s += " " + reason
	}
	return s
}

// Connect sends a CONNECT. The Client Identifier of the device is "d" and its keep alive
// is a minute, unless with says otherwise.
func (d *Device) Connect(with ...func(*packet.Connect)) {
	d.t.Helper()
	c := &packet.Connect{Version: d.v, CleanStart: true, ClientID: "d", KeepAlive: 60}
	for _, f := range with {
		f(c)
	}
	d.Send(c)
}

// SignIn is Connect, and returns what the server says to it.
func (d *Device) SignIn(with ...func(*packet.Connect)) string {
	d.t.Helper()
	d.Connect(with...)
	return d.Hears()
}

// Named sets the Client Identifier.
func Named(id string) func(*packet.Connect) { return func(c *packet.Connect) { c.ClientID = id } }

// As sets the User Name and the Password.
func As(name, password string) func(*packet.Connect) {
	return func(c *packet.Connect) {
		c.HasUserName, c.UserName, c.HasPassword, c.Password = true, name, true, password
	}
}

// Secret sets the Password alone, which only 5.0 allows without a User Name; a device
// of 3.1.1 sends an empty one with it.
func Secret(password string) func(*packet.Connect) {
	return func(c *packet.Connect) {
		c.HasUserName, c.HasPassword, c.Password = c.Version != packet.V5, true, password
	}
}

// Will sets the Will Message.
func Will(topic, payload string) func(*packet.Connect) {
	return func(c *packet.Connect) { c.Will = &packet.Will{Topic: topic, Payload: []byte(payload)} }
}

// Publish sends a message, with QoS 0 if id is 0 and with QoS 1 otherwise.
func (d *Device) Publish(id uint16, topic, payload string, with ...func(*packet.Properties)) {
	d.t.Helper()
	p := &packet.Publish{Topic: topic, ID: id, Payload: []byte(payload)}
	if id != 0 {
		p.QoS = packet.AtLeastOnce
	}
	for _, f := range with {
		f(&p.Properties)
	}
	d.Send(p)
}

// Goes checks that the connection is open, and that the server has said nothing that
// nobody looked at.
func (d *Device) Goes() {
	d.t.Helper()
	d.Send(&packet.Pingreq{})
	if got, want := d.Hears(), packet.TypePingresp.String(); got != want {
		d.t.Errorf("the server says %s to a %s, want %s", got, packet.TypePingreq, want)
	}
}

// Leave ends the connection as a device does that has nothing more to say.
func (d *Device) Leave() {
	d.t.Helper()
	d.Send(&packet.Disconnect{})
	d.Vanish()
}

// Vanish ends the connection without a word.
func (d *Device) Vanish() { _ = d.conn.Close() }
