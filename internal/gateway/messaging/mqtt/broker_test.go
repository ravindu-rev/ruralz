// Copyright 2027 Revington
// SPDX-License-Identifier: Apache-2.0

package mqtt

import (
	"bufio"
	"fmt"
	"io"
	"net"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"

	"github.com/eclipse/paho.golang/packets"

	"github.com/ravindu-rev/ruralz/internal/gateway/ingress"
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

	// queue has what goes out in its time, for a client that may not read now.
	mu    sync.Mutex
	queue []io.WriterTo
	more  chan struct{}
	// gone counts what the client has read of that.
	gone atomic.Int64
	// The lock of the broker guards what it has of a client that subscribes: its
	// filters, how many more messages without a PUBACK it takes, and the last Packet
	// ID.
	filters []string
	room    int
	last    uint16
	// largest is the largest packet that the client takes; zero for any.
	largest int64
}

func newPeer(conn net.Conn) *peer {
	return &peer{conn: packets.NewThreadSafeConn(conn), from: bufio.NewReader(conn), more: make(chan struct{}, 1)}
}

// later sends out after what waits already, and returns at once.
func (p *peer) later(out io.WriterTo) {
	p.mu.Lock()
	p.queue = append(p.queue, out)
	p.mu.Unlock()
	select {
	case p.more <- struct{}{}:
	default:
	}
}

// flow sends what later has, until the connection ends with the function that it
// returns.
func (p *peer) flow() (end func()) {
	over, ended := make(chan struct{}), make(chan struct{})
	go func() {
		defer close(ended)
		for {
			p.mu.Lock()
			queue := p.queue
			p.queue = nil
			p.mu.Unlock()
			for _, out := range queue {
				p.say(out)
				p.gone.Add(1)
			}
			if len(queue) > 0 {
				continue
			}
			select {
			case <-p.more:
			case <-over:
				return
			}
		}
	}()
	return func() {
		_ = p.conn.Close()
		close(over)
		<-ended
	}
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

func (p *peer) say(out io.WriterTo) { _, _ = out.WriteTo(p.conn) }

// pour sends what from has.
func (p *peer) pour(from io.Reader) { _, _ = io.Copy(p.conn, from) }

// write sends bytes as they are.
func (p *peer) write(b ...byte) { _, _ = p.conn.Write(b) }

// end ends the connection as a broker does.
func (p *peer) end(code byte, properties packets.Properties) {
	p.say(&packets.Disconnect{ReasonCode: code, Properties: &properties})
	_ = p.conn.Close()
}

// broker is a broker of MQTT 5 that says what a test wants.
type broker struct {
	// connack, puback, suback and unsuback change the answers, which take everything
	// as they are. The last two report whether to answer at all.
	connack  func(in *packets.Connect, out *packets.Connack)
	puback   func(in *packets.Publish, out *packets.Puback)
	suback   func(in *packets.Subscribe, out *packets.Suback) bool
	unsuback func(in *packets.Unsubscribe, out *packets.Unsuback) bool
	// Each gets what came. said has what a client that consumes sent, in a word each.
	connects    chan *packets.Connect
	peers       chan *peer
	publishes   chan *packets.Publish
	subscribes  chan *packets.Subscribe
	pings       chan struct{}
	disconnects chan *packets.Disconnect
	said        chan string

	mu sync.Mutex
	// refuse refuses every sign-in, silent answers no ping, and mute confirms no
	// message until it is over. loses gives nobody else what a client that is gone has
	// not confirmed.
	refuse, silent, mute, loses bool
	due                         []func()
	got                         []messaging.Message
	// letters are the messages of QoS 1 that the consumers have not confirmed, group
	// the consumers that are connected, and turn whose turn it is among them.
	letters []*letter
	group   []*peer
	turn    int
}

// letter is a message for the one of the group that subscribes with filter.
type letter struct {
	m      *packets.Publish
	filter string
	// to is the client that gets it, chosen as it came, and sent says that it is on its
	// way there and has no PUBACK. Else it waits until that client has room.
	to   *peer
	sent bool
}

func newBroker() *broker {
	return &broker{
		connects: make(chan *packets.Connect, 64), peers: make(chan *peer, 64), publishes: make(chan *packets.Publish, 4096),
		subscribes: make(chan *packets.Subscribe, 64), pings: make(chan struct{}, 64), disconnects: make(chan *packets.Disconnect, 64),
		said: make(chan string, 4096),
	}
}

// serve answers one client until it leaves.
func (b *broker) serve(conn net.Conn) {
	p := newPeer(conn)
	in, ok := p.next().(*packets.Connect)
	if !ok {
		return
	}
	note(b.connects, in)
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
	p.room = 65535
	if most := in.Properties.ReceiveMaximum; most != nil {
		p.room = int(*most)
	}
	if most := in.Properties.MaximumPacketSize; most != nil {
		p.largest = int64(*most)
	}
	defer p.flow()()
	defer b.forget(p)
	note(b.peers, p)
	b.hear(p)
}

// note puts v into c. Where no test looks at c any more it has room for a while.
func note[T any](c chan<- T, v T) {
	select {
	case c <- v:
	default:
	}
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
				p.later(&packets.Pingresp{})
			}
			note(b.said, "PINGREQ")
			note(b.pings, struct{}{})
		case *packets.Subscribe:
			b.subscribe(p, in)
		case *packets.Unsubscribe:
			b.unsubscribe(p, in)
		case *packets.Puback:
			b.confirmed(p, in)
		case *packets.Disconnect:
			note(b.said, fmt.Sprintf("DISCONNECT 0x%02X", in.ReasonCode))
			note(b.disconnects, in)
			return
		default:
			return
		}
	}
}

// subscribe answers a SUBSCRIBE, and has the client in the group where it grants it
// something. said gets it once the answer is on its way, so that nothing which the
// test sends then goes out before that.
func (b *broker) subscribe(p *peer, in *packets.Subscribe) {
	out := &packets.Suback{PacketID: in.PacketID, Properties: &packets.Properties{}}
	for range in.Subscriptions {
		out.Reasons = append(out.Reasons, packets.SubackGrantedQoS1)
	}
	answers := b.suback == nil || b.suback(in, out)
	for i, o := range in.Subscriptions {
		if code := out.Reasons[min(i, len(out.Reasons)-1)]; answers && code < firstError {
			b.change(func() {
				p.filters = append(p.filters, o.Topic)
				if !slices.Contains(b.group, p) {
					b.group = append(b.group, p)
				}
			})
		}
	}
	if answers {
		p.later(out)
	}
	for _, o := range in.Subscriptions {
		note(b.said, "SUBSCRIBE "+o.Topic)
	}
	note(b.subscribes, in)
	b.change(func() {})
}

// unsubscribe answers an UNSUBSCRIBE, and said gets it as in subscribe. What the
// broker has for the client still goes to it.
func (b *broker) unsubscribe(p *peer, in *packets.Unsubscribe) {
	out := &packets.Unsuback{PacketID: in.PacketID, Properties: &packets.Properties{}, Reasons: make([]byte, len(in.Topics))}
	answers := b.unsuback == nil || b.unsuback(in, out)
	b.change(func() {
		p.filters = slices.DeleteFunc(p.filters, func(filter string) bool { return slices.Contains(in.Topics, filter) })
	})
	if answers {
		p.later(out)
	}
	for _, filter := range in.Topics {
		note(b.said, "UNSUBSCRIBE "+filter)
	}
}

// confirmed takes the PUBACK of a client that consumes. Of a long message it says the
// beginning, and of a PUBACK the reason code if it is an error.
func (b *broker) confirmed(p *peer, in *packets.Puback) {
	said, of := "PUBACK ", fmt.Sprintf("of nothing: %d", in.PacketID)
	if in.ReasonCode != 0 {
		said = fmt.Sprintf("PUBACK 0x%02X ", in.ReasonCode)
	}
	b.change(func() {
		b.letters = slices.DeleteFunc(b.letters, func(l *letter) bool {
			mine := l.to == p && l.sent && l.m.PacketID == in.PacketID
			if mine {
				of = string(l.m.Payload[:min(len(l.m.Payload), 20)])
				p.room++
			}
			return mine
		})
	})
	note(b.said, said+of)
}

// drops reports whether m is larger than the client says that it takes.
func (p *peer) drops(m *packets.Publish) bool {
	size, _ := m.WriteTo(io.Discard)
	return p.largest > 0 && size > p.largest
}

// forget ends the session of a client that is gone. Another one of the group gets
// what it has not confirmed, unless the broker loses that.
func (b *broker) forget(p *peer) {
	b.change(func() {
		b.group = slices.DeleteFunc(b.group, func(other *peer) bool { return other == p })
		b.letters = slices.DeleteFunc(b.letters, func(l *letter) bool {
			mine := l.to == p
			if mine {
				l.to, l.sent = nil, false
			}
			return mine && b.loses
		})
	})
}

// change runs f, gives what is new to the clients of the group, one after the other,
// whether they have room or not, and sends them what they have room for. What nobody
// subscribes to is lost.
func (b *broker) change(f func()) {
	b.mu.Lock()
	defer b.mu.Unlock()
	f()
	b.letters = slices.DeleteFunc(b.letters, func(l *letter) bool {
		for range b.group {
			if l.to != nil {
				break
			}
			if p := b.group[b.turn%len(b.group)]; slices.Contains(p.filters, l.filter) {
				l.to = p
			}
			b.turn++
		}
		return l.to == nil || !l.sent && l.goes()
	})
}

// goes sends l if its client has room, and reports whether the broker then has it no
// more. A message that is larger than the client takes is lost. As at Mosquitto, one
// of QoS 1 that is lost so takes the room of the client all the same.
func (l *letter) goes() (over bool) {
	p := l.to
	switch drops := p.drops(l.m); {
	case l.m.QoS == 0:
		if !drops {
			p.later(l.m)
		}
		return true
	case p.room == 0:
		return false
	default:
		if p.room--; drops {
			return true
		}
	}
	if p.last++; p.last == 0 {
		p.last = 1
	}
	sent := *l.m
	sent.PacketID = p.last
	l.m, l.sent = &sent, true
	p.later(l.m)
	return false
}

// publish sends m as another client does, to the group of the shared subscription
// orders. It goes out once for each of its filters that takes the topic.
func (b *broker) publish(m *ingress.Message, qos byte) {
	p := &packets.Publish{Topic: m.Topic, Payload: m.Value, QoS: qos, Properties: &packets.Properties{ContentType: m.ContentType}}
	for _, h := range m.Headers {
		p.Properties.User = append(p.Properties.User, packets.User{Key: h.Name, Value: h.Value})
	}
	b.change(func() {
		var filters []string
		for _, peer := range b.group {
			for _, filter := range peer.filters {
				if !slices.Contains(filters, filter) && matches(filter, m.Topic) {
					filters = append(filters, filter)
				}
			}
		}
		for _, filter := range filters {
			b.letters = append(b.letters, &letter{m: p, filter: filter})
		}
	})
}

// matches reports whether the filter of a shared subscription takes topic.
func matches(filter, topic string) bool {
	filters, levels := strings.Split(filter, "/")[2:], strings.Split(topic, "/")
	for i, f := range filters {
		switch {
		case f == "#":
			return true
		case i >= len(levels) || f != "+" && f != levels[i]:
			return false
		}
	}
	return len(filters) == len(levels)
}

// unconfirmed returns how many messages have no PUBACK.
func (b *broker) unconfirmed() int {
	b.mu.Lock()
	defer b.mu.Unlock()
	return len(b.letters)
}

// taking reports whether a client of the group has a subscription.
func (b *broker) taking() bool {
	b.mu.Lock()
	defer b.mu.Unlock()
	return slices.ContainsFunc(b.group, func(p *peer) bool { return len(p.filters) > 0 })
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
	note(b.publishes, in)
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

func (b *broker) setSilent() {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.silent = true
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
