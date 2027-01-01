// Copyright 2027 Revington
// SPDX-License-Identifier: Apache-2.0

package mqtt

import (
	"bufio"
	"net"
	"slices"
	"sync"
	"testing"

	"github.com/eclipse/paho.golang/packets"

	"github.com/ravindu-rev/ruralz/internal/gateway/messaging"
	"github.com/ravindu-rev/ruralz/internal/gateway/messaging/wire/wiretest"
)

// open opens a client with p that is closed at the end of the test.
func open(t *testing.T, p messaging.Producer) (messaging.Publisher, *wiretest.States) {
	t.Helper()
	return wiretest.Open(t, Open, p)
}

// connected is open, and waits until the client is connected.
func connected(t *testing.T, p messaging.Producer) (messaging.Publisher, *wiretest.States) {
	t.Helper()
	c, st := open(t, p)
	st.Connected(t)
	return c, st
}

// peer is the broker's end of a connection.
type peer struct {
	conn net.Conn
	from *bufio.Reader
}

func newPeer(conn net.Conn) *peer {
	return &peer{conn: packets.NewThreadSafeConn(conn), from: bufio.NewReader(conn)}
}

// next returns the next packet of the client, and nil once it has left.
func (p *peer) next() packets.Packet {
	// The library cannot read a DISCONNECT without a body.
	if b, err := p.from.Peek(2); err == nil && b[0] == disconnect && b[1] == 0 {
		_, _ = p.from.Discard(2)
		return &packets.Disconnect{}
	}
	in, err := packets.ReadPacket(p.from)
	if err != nil {
		return nil
	}
	return in.Content
}

func (p *peer) say(out packets.Packet) { _, _ = out.WriteTo(p.conn) }

// write sends bytes as they are.
func (p *peer) write(b ...byte) { _, _ = p.conn.Write(b) }

// end ends the connection as a broker does.
func (p *peer) end(code byte, properties packets.Properties) {
	p.say(&packets.Disconnect{ReasonCode: code, Properties: &properties})
	_ = p.conn.Close()
}

// broker is a broker of MQTT 5 that says what a test wants.
type broker struct {
	// connack and puback change the answers, which take everything as they are.
	connack func(in *packets.Connect, out *packets.Connack)
	puback  func(in *packets.Publish, out *packets.Puback)
	// Each gets what came.
	connects    chan *packets.Connect
	peers       chan *peer
	publishes   chan *packets.Publish
	pings       chan struct{}
	disconnects chan *packets.Disconnect

	mu sync.Mutex
	// refuse refuses every sign-in, silent answers no ping, and mute confirms no
	// message until it is over.
	refuse, silent, mute bool
	due                  []func()
	got                  []messaging.Message
}

func newBroker() *broker {
	return &broker{
		connects: make(chan *packets.Connect, 64), peers: make(chan *peer, 64), publishes: make(chan *packets.Publish, 4096),
		pings: make(chan struct{}, 64), disconnects: make(chan *packets.Disconnect, 64),
	}
}

// serve answers one client until it leaves.
func (b *broker) serve(conn net.Conn) {
	p := newPeer(conn)
	in, ok := p.next().(*packets.Connect)
	if !ok {
		return
	}
	b.connects <- in
	out := &packets.Connack{Properties: &packets.Properties{}}
	if b.connack != nil {
		b.connack(in, out)
	}
	b.mu.Lock()
	if b.refuse {
		out.ReasonCode = packets.ConnackBadUsernameOrPassword
	}
	b.mu.Unlock()
	if p.say(out); out.ReasonCode != packets.ConnackSuccess {
		return
	}
	b.peers <- p
	b.hear(p)
}

// hear answers what a client sends once it is signed in.
func (b *broker) hear(p *peer) {
	for {
		switch in := p.next().(type) {
		case *packets.Publish:
			b.take(p, in)
		case *packets.Pingreq:
			b.mu.Lock()
			silent := b.silent
			b.mu.Unlock()
			if !silent {
				p.say(&packets.Pingresp{})
			}
			b.pings <- struct{}{}
		case *packets.Disconnect:
			b.disconnects <- in
			return
		default:
			return
		}
	}
}

func (b *broker) take(p *peer, in *packets.Publish) {
	out := &packets.Puback{PacketID: in.PacketID, Properties: &packets.Properties{}}
	if b.puback != nil {
		b.puback(in, out)
	}
	answer := func() { p.say(out) }
	b.mu.Lock()
	b.got = append(b.got, read(in))
	if in.QoS == 0 {
		answer = nil
	} else if b.mute {
		b.due = append(b.due, answer)
		answer = nil
	}
	b.mu.Unlock()
	if answer != nil {
		answer()
	}
	b.publishes <- in
}

// read returns the message that came with in.
func read(in *packets.Publish) messaging.Message {
	m := messaging.Message{Topic: in.Topic, Value: in.Payload}
	if in.Properties.ContentType != "" {
		m.Headers = append(m.Headers, messaging.Header{Name: contentType, Value: in.Properties.ContentType})
	}
	for _, u := range in.Properties.User {
		if u.Key == messageID {
			m.ID = u.Value
			continue
		}
		m.Headers = append(m.Headers, messaging.Header{Name: u.Key, Value: u.Value})
	}
	return m
}

func (b *broker) setMute(mute bool) {
	b.mu.Lock()
	due := b.due
	if b.mute = mute; !mute {
		b.due = nil
	}
	b.mu.Unlock()
	for _, answer := range due {
		if !mute {
			answer()
		}
	}
}

func (b *broker) setRefuse(refuse bool) {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.refuse = refuse
}

func (b *broker) setSilent(silent bool) {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.silent = silent
}

// messages returns what came so far.
func (b *broker) messages() []messaging.Message {
	b.mu.Lock()
	defer b.mu.Unlock()
	return slices.Clone(b.got)
}

// limit sets properties in each CONNACK.
func limit(change func(p *packets.Properties)) func(*packets.Connect, *packets.Connack) {
	return func(_ *packets.Connect, out *packets.Connack) { change(out.Properties) }
}

func order(id string) *messaging.Message {
	return &messaging.Message{Topic: "orders/created", ID: id, Value: []byte("x")}
}
