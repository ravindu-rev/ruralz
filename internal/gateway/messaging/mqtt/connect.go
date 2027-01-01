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
	// largestPacket is the largest packet that a broker may send to a client that
	// publishes (target). The client tells it in its CONNECT.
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
	// errNoSession is for a packet with an ID that the client has no use for.
	errNoSession = errors.New("the client has no session that the packet belongs to")
	errTaken     = errors.New("it has a session for a client that is new")
	errTakesNone = errors.New("it takes no packet at all")
)

// dialer connects to brokers and signs in, for a client that publishes or for one
// that consumes.
type dialer struct {
	*messaging.Connection
	// takes has the packets that the broker may send, receive is how many messages
	// of QoS 1 may wait for the PUBACK of the client, and largest is the size of the
	// largest packet that it reads.
	takes   kinds
	receive uint16
	largest int
}

// side is what a client does with what its broker sends. The library calls its
// methods, each on a goroutine that has to go on soon: agree before it reads on,
// loose on one of its own, and the others on the one that reads.
type side interface {
	// agree takes what the broker says in its CONNACK, or returns why the client has
	// no use for that broker.
	agree(ack *paho.Connack) error
	// hear gets each packet that has a Packet ID, and an oversize for a message that
	// is too large.
	hear(p packets.Packet) error
	// loose gets each message of QoS 0, and passed returns once the client has
	// taken the last one: nothing else is read before.
	loose(m *paho.Publish)
	passed()
	// ponged is told of each answer to a ping.
	ponged()
}

// open connects to the broker at address and signs in, and sets in l the
// connection and what the broker says to every client. The error is an
// *messaging.Error or the cause of ctx, and then nothing stays open.
func (d *dialer) open(ctx context.Context, address string, l *line, s side) error {
	over, err := d.Connect(ctx, address)
	if err != nil {
		return err
	}
	l.wire = wire.New(over, over, nil)
	l.watch = &watch{from: l.wire, takes: d.takes, largest: d.largest, past: func(id uint16) error {
		return s.hear(&oversize{packets.Publish{PacketID: id}})
	}}
	err = wire.Exchange(ctx, d.Connection, l.wire.Fail, func() error {
		lib := paho.NewClient(paho.ClientConfig{
			Conn: handed{l.wire, l.watch, s}, Session: book{l.wire, s}, PingHandler: pinger{l.wire, s}, AuthHandler: plain{},
			OnPublishReceived: []func(paho.PublishReceived) (bool, error){func(m paho.PublishReceived) (bool, error) {
				wire.Guard(func() { s.loose(m.Packet) }, l.wire.Fail)
				return true, nil
			}},
			PacketTimeout: forever, OnClientError: l.leave,
		})
		// The end of ctx ends the connection, and that the library.
		ack, err := lib.Connect(context.WithoutCancel(ctx), d.hello())
		switch {
		case err == nil:
			l.greet(ack)
			return s.agree(ack)
		case ack != nil && ack.ReasonCode >= firstError:
			return noEntry(ack)
		}
		return l.refused(err)
	})
	if err != nil {
		l.close(ctx)
	}
	return err
}

// hello returns the CONNECT of a client whose session ends with its connection,
// and with it all that the broker knows of the client.
//
// A client that consumes does not say how large a message it takes. A broker drops a
// larger one, and may count it against the Receive Maximum for as long as the
// connection lasts, as Mosquitto does: after a few of them it sends nothing more.
func (d *dialer) hello() *paho.Connect {
	receive := d.receive
	hello := &paho.Connect{
		// A broker takes the connection of a Client ID away when another one
		// comes, which two connections of one Node never do to each other.
		ClientID:   "ruralz-" + d.Node + "-" + rand.Text()[:randomPart],
		CleanStart: true,
		KeepAlive:  uint16(keepAlive / time.Second),
		Properties: &paho.ConnectProperties{ReceiveMaximum: &receive, RequestProblemInfo: true},
	}
	if !d.takes.has(packets.PUBLISH) {
		largest := uint32(d.largest) //nolint:gosec // G115: no packet of MQTT has more than 2^28 bytes.
		hello.Properties.MaximumPacketSize = &largest
	}
	if b := d.SignIn.Basic; b != nil {
		hello.UsernameFlag, hello.Username = true, b.Username
		hello.PasswordFlag, hello.Password = true, b.Password.Reveal()
	}
	return hello
}

// handed is the connection as the library has it. The library closes it when it
// cannot read a packet, and then nobody waits for a farewell.
type handed struct {
	*wire.Conn
	watch *watch
	side  side
}

// Read implements net.Conn. The library reads on as soon as it has put a message
// of QoS 0 away for the client, of which it would take as many as come.
func (h handed) Read(p []byte) (n int, err error) {
	wire.Guard(func() {
		if h.watch.loose {
			h.watch.loose = false
			h.side.passed()
		}
		n, err = h.watch.Read(p)
	}, h.Fail)
	if err != nil {
		h.Fail(err)
	}
	if n == 0 {
		err = h.Err()
	}
	return n, err
}

// Close implements net.Conn.
func (h handed) Close() error {
	h.Fail(errGaveUp)
	return nil
}

// book is the session of the library, which keeps nothing: what has a Packet ID
// goes to the client, and what the client sends goes out beneath the library.
type book struct {
	over *wire.Conn
	side side
}

// PacketReceived implements session.SessionManager.
func (b book) PacketReceived(p *packets.ControlPacket, _ chan<- *packets.Publish) (err error) {
	wire.Guard(func() { err = b.side.hear(p.Content) }, b.over.Fail)
	return err
}

// AddToSession implements session.SessionManager.
func (book) AddToSession(context.Context, session.Packet) (<-chan packets.ControlPacket, error) {
	return nil, errNoSession
}

// ConAckReceived implements session.SessionManager. MQTT allows no CONNACK with
// a session that the client did not ask for, nor one with a limit of zero.
func (book) ConAckReceived(_ io.Writer, _ *packets.Connect, ack *packets.Connack) error {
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
func (book) ConnectionLost(*packets.Disconnect) error { return nil }

// PacketNotSent implements session.SessionManager.
func (book) PacketNotSent(uint16, <-chan packets.ControlPacket) {}

// Ack implements session.SessionManager.
func (book) Ack(*packets.Publish) error { return errNoSession }

// Close implements session.SessionManager.
func (book) Close() error { return nil }

// SetErrorLogger implements session.SessionManager.
func (book) SetErrorLogger(log.Logger) {}

// SetDebugLogger implements session.SessionManager.
func (book) SetDebugLogger(log.Logger) {}

// pinger is the pinger of the library, which sends nothing: a wire.Beat asks
// whether the broker is there.
type pinger struct {
	over *wire.Conn
	side side
}

// Run implements paho.Pinger.
func (pinger) Run(context.Context, net.Conn, uint16) error { return nil }

// PacketSent implements paho.Pinger.
func (pinger) PacketSent() {}

// PacketReceived implements paho.Pinger.
func (pinger) PacketReceived() {}

// PingResp implements paho.Pinger.
func (p pinger) PingResp() { wire.Guard(p.side.ponged, p.over.Fail) }

// SetDebug implements paho.Pinger.
func (pinger) SetDebug(log.Logger) {}

// plain takes the place of an authentication that goes on after the CONNECT,
// which the client never asks for. The library calls it for a broker that claims
// one all the same.
type plain struct{}

// Authenticate answers a further step of the broker with nothing.
func (plain) Authenticate(*paho.Auth) *paho.Auth { return &paho.Auth{} }

// Authenticated has nothing left to do.
func (plain) Authenticated() {}
