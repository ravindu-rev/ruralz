// Copyright 2027 Revington
// SPDX-License-Identifier: Apache-2.0

package mqtt

import (
	"context"
	"crypto/rand"
	"errors"
	"io"
	"net"
	"time"

	"github.com/eclipse/paho.golang/packets"
	"github.com/eclipse/paho.golang/paho"
	"github.com/eclipse/paho.golang/paho/log"
	"github.com/eclipse/paho.golang/paho/session"

	"github.com/ravindu-rev/ruralz/internal/gateway/messaging"
	"github.com/ravindu-rev/ruralz/internal/gateway/messaging/wire"
)

const (
	// forever stands for the time limit of the library, which takes it from the
	// time of day. The client bounds the sign-in on its own clock and ends the
	// connection then, and the library with it.
	forever = 24 * time.Hour
	// largestPacket is the largest packet that a broker may send (target). The
	// client tells it in its CONNECT.
	largestPacket = 64 << 10
	// keepAlive is how long a broker has to keep a connection on which it hears
	// nothing, unless it asks for another time (target).
	keepAlive = 2 * wire.Silence
	// randomPart is how much of a Client ID is random.
	randomPart = 13
)

var (
	// errGaveUp is the cause of a connection that the library closed. It says why
	// only after that.
	errGaveUp = errors.New("the client cannot read what the broker sends")
	// errNoSession is for a packet with an ID that is no message.
	errNoSession = errors.New("the client does nothing but publish")
	errTaken     = errors.New("it has a session for a client that is new")
	errTakesNone = errors.New("it takes no packet at all")
)

// dialer connects to brokers and signs in. Publishers use it, and whoever
// consumes messages can too.
type dialer struct {
	*messaging.Connection
	// takes has the packets that the broker may send.
	takes kinds
}

// open connects to the broker at address and signs in, and sets in c the
// connection and what the broker allows. The error is an *messaging.Error or the
// cause of ctx, and then nothing stays open.
func (d *dialer) open(ctx context.Context, address string, c *conn) error {
	over, err := d.Connect(ctx, address)
	if err != nil {
		return err
	}
	w := &watch{takes: d.takes}
	c.wire = wire.New(over, over, w.see)
	err = wire.Exchange(ctx, d.Connection, c.wire.Fail, func() error {
		lib := paho.NewClient(paho.ClientConfig{
			Conn: handed{c.wire}, Session: acks{c.flight, c.wire}, PingHandler: still{}, AuthHandler: plain{},
			PacketTimeout: forever, OnClientError: c.leave,
		})
		// The end of ctx ends the connection, and that the library.
		ack, err := lib.Connect(context.WithoutCancel(ctx), d.hello())
		switch {
		case err == nil:
			c.agree(ack)
			return nil
		case ack != nil && ack.ReasonCode >= firstError:
			return noEntry(ack)
		}
		return c.refused(err)
	})
	if err != nil {
		c.close(ctx)
	}
	return err
}

// hello returns the CONNECT of a client whose session ends with its connection,
// and with it all that the broker knows of the client.
func (d *dialer) hello() *paho.Connect {
	receive, largest := uint16(1), uint32(largestPacket)
	hello := &paho.Connect{
		// A broker takes the connection of a Client ID away when another one
		// comes, which two connections of one Node never do to each other.
		ClientID:   "ruralz-" + d.Node + "-" + rand.Text()[:randomPart],
		CleanStart: true,
		KeepAlive:  uint16(keepAlive / time.Second),
		Properties: &paho.ConnectProperties{ReceiveMaximum: &receive, MaximumPacketSize: &largest, RequestProblemInfo: true},
	}
	if b := d.SignIn.Basic; b != nil {
		hello.UsernameFlag, hello.Username = true, b.Username
		hello.PasswordFlag, hello.Password = true, b.Password.Reveal()
	}
	return hello
}

// handed is the connection as the library has it. The library closes it when it
// cannot read a packet, and then nobody waits for a farewell.
type handed struct{ *wire.Conn }

// Close implements net.Conn.
func (h handed) Close() error {
	h.Fail(errGaveUp)
	return nil
}

// acks is the session of the library, in which there is nothing but the
// confirmations of messages that go out beneath the library.
type acks struct {
	*flight
	over *wire.Conn
}

// PacketReceived implements session.SessionManager, on the goroutine of the
// library that reads.
func (a acks) PacketReceived(p *packets.ControlPacket, _ chan<- *packets.Publish) error {
	ack, ok := p.Content.(*packets.Puback)
	if !ok {
		return errNoSession
	}
	wire.Guard(func() { a.confirm(ack) }, a.over.Fail)
	return nil
}

// AddToSession implements session.SessionManager.
func (acks) AddToSession(context.Context, session.Packet) (<-chan packets.ControlPacket, error) {
	return nil, errNoSession
}

// ConAckReceived implements session.SessionManager. MQTT allows no CONNACK with
// a session that the client did not ask for, nor one with a limit of zero.
func (acks) ConAckReceived(_ io.Writer, _ *packets.Connect, ack *packets.Connack) error {
	p := ack.Properties
	switch {
	case ack.SessionPresent:
		return errTaken
	case p.ReceiveMaximum != nil && *p.ReceiveMaximum == 0, p.MaximumPacketSize != nil && *p.MaximumPacketSize == 0:
		return errTakesNone
	}
	return nil
}

// ConnectionLost implements session.SessionManager. The end of the connection
// ends the messages on it.
func (acks) ConnectionLost(*packets.Disconnect) error { return nil }

// PacketNotSent implements session.SessionManager.
func (acks) PacketNotSent(uint16, <-chan packets.ControlPacket) {}

// Ack implements session.SessionManager.
func (acks) Ack(*packets.Publish) error { return errNoSession }

// Close implements session.SessionManager.
func (acks) Close() error { return nil }

// SetErrorLogger implements session.SessionManager.
func (acks) SetErrorLogger(log.Logger) {}

// SetDebugLogger implements session.SessionManager.
func (acks) SetDebugLogger(log.Logger) {}

// still is the pinger of the library, which has nothing to do: a wire.Beat asks
// whether the broker is there.
type still struct{}

// Run implements paho.Pinger.
func (still) Run(context.Context, net.Conn, uint16) error { return nil }

// PacketSent implements paho.Pinger.
func (still) PacketSent() {}

// PacketReceived implements paho.Pinger.
func (still) PacketReceived() {}

// PingResp implements paho.Pinger.
func (still) PingResp() {}

// SetDebug implements paho.Pinger.
func (still) SetDebug(log.Logger) {}

// plain takes the place of an authentication that goes on after the CONNECT,
// which the client never asks for. The library calls it for a broker that claims
// one all the same.
type plain struct{}

// Authenticate answers a further step of the broker with nothing.
func (plain) Authenticate(*paho.Auth) *paho.Auth { return &paho.Auth{} }

// Authenticated has nothing left to do.
func (plain) Authenticated() {}
