// Copyright 2027 Revington
// SPDX-License-Identifier: Apache-2.0

package mqtt

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"net"
	"slices"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"github.com/eclipse/paho.golang/packets"

	"github.com/ravindu-rev/ruralz/internal/gateway/messaging"
	"github.com/ravindu-rev/ruralz/internal/gateway/messaging/messagingtest"
	"github.com/ravindu-rev/ruralz/internal/gateway/messaging/wire"
	"github.com/ravindu-rev/ruralz/internal/gateway/messaging/wire/wiretest"
	"github.com/ravindu-rev/ruralz/internal/gateway/upstream/resilience"
	"github.com/ravindu-rev/ruralz/internal/goroutine"
	"github.com/ravindu-rev/ruralz/pkg/config/v1alpha1"
)

// play returns a stage with b at the address a:1.
func play(t *testing.T, b *broker) *wiretest.Stage {
	t.Helper()
	s := wiretest.NewStage(t)
	s.Play("a:1", b.serve)
	return s
}

// The PUBLISH has the headers as user properties in their order, apart from the
// content type, which is a property of its own.
func TestThePacketOfAMessage(t *testing.T) {
	t.Parallel()
	type user = packets.User
	for _, tc := range []struct {
		name        string
		m           messaging.Message
		contentType string
		user        []user
	}{
		{"with headers", messaging.Message{ID: "id-1", Value: []byte("{}"), Headers: []messaging.Header{
			{Name: "x-b", Value: "2"}, {Name: "Content-Type", Value: "application/json"}, {Name: "X-A", Value: ""}, {Name: "x-b", Value: "é"},
		}}, "application/json", []user{{Key: "x-b", Value: "2"}, {Key: "X-A"}, {Key: "x-b", Value: "é"}, {Key: "ruralz-message-id", Value: "id-1"}}},
		{"with two content types", messaging.Message{ID: "id-2", Headers: []messaging.Header{
			{Name: "content-type", Value: "text/plain"}, {Name: "content-type", Value: "text/html"},
		}}, "text/plain", []user{{Key: "content-type", Value: "text/html"}, {Key: "ruralz-message-id", Value: "id-2"}}},
		{"with nothing", messaging.Message{}, "", nil},
	} {
		for _, acks := range []v1alpha1.MessagingAcks{v1alpha1.MessagingAcksAll, v1alpha1.MessagingAcksNone} {
			for _, retain := range []bool{false, true} {
				t.Run(fmt.Sprintf("%s, acks %s, retain %v", tc.name, acks, retain), func(t *testing.T) {
					t.Parallel()
					synctest.Test(t, func(t *testing.T) {
						b := newBroker()
						p := play(t, b).Producer("a:1")
						p.Acks, p.Retain = acks, retain
						c, _ := connected(t, p)
						m := tc.m
						m.Topic = "orders/created"
						if err := wiretest.Publish(t, c, &m); err != nil {
							t.Fatalf("Publish = %v", err)
						}
						got := wiretest.Soon(t, b.publishes, "a message")
						qos := byte(1)
						if acks == v1alpha1.MessagingAcksNone {
							qos = 0
						}
						if got.Topic != m.Topic || !bytes.Equal(got.Payload, m.Value) || got.Retain != retain || got.QoS != qos || got.Duplicate || (got.PacketID != 0) != (qos == 1) {
							t.Errorf("the broker got %v", got)
						}
						want := packets.Properties{ContentType: tc.contentType, User: tc.user}
						if have := got.Properties; have.String() != want.String() {
							t.Errorf("the broker got the properties\n%v, want\n%v", have, &want)
						}
					})
				})
			}
		}
	}
}

// What a broker answers has the reason that the client of the Node gets.
func TestReasonsOfAPUBACK(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		none := messaging.ReasonNone
		want := map[byte]messaging.Reason{
			packets.PubackSuccess: none, packets.PubackNoMatchingSubscribers: none,

			packets.PubackNotAuthorized:          messaging.ReasonNotAllowed,
			packets.PubackTopicNameInvalid:       messaging.ReasonInvalid,
			packets.PubackPayloadFormatInvalid:   messaging.ReasonInvalid,
			packets.DisconnectPacketTooLarge:     messaging.ReasonTooLarge,
			packets.DisconnectRetainNotSupported: messaging.ReasonUnsupported,
			packets.DisconnectQoSNotSupported:    messaging.ReasonUnsupported,

			packets.PubackQuotaExceeded:               messaging.ReasonQuota,
			packets.PubackUnspecifiedError:            messaging.ReasonBusy,
			packets.PubackImplementationSpecificError: messaging.ReasonBusy,
			packets.PubackPacketIdentifierInUse:       messaging.ReasonBusy,
			0xFF:                                      messaging.ReasonBusy,
		}
		b := newBroker()
		code := make(chan byte, 1)
		b.puback = func(_ *packets.Publish, out *packets.Puback) {
			out.ReasonCode = <-code
			out.Properties.ReasonString = "because"
		}
		c, st := connected(t, play(t, b).Producer("a:1"))
		for answer, reason := range want {
			code <- answer
			err := wiretest.Publish(t, c, order("1"))
			if reason == none {
				if err != nil {
					t.Errorf("Publish = %v after 0x%02X, want a success", err, answer)
				}
				continue
			}
			if !wiretest.Refused(err, reason) {
				t.Errorf("Publish = %v after 0x%02X, want %q", err, answer, reason)
				continue
			}
			if s := err.Error(); !strings.Contains(s, fmt.Sprintf("0x%02X", answer)) || !strings.Contains(s, `"because"`) {
				t.Errorf("Publish = %v, want what the broker said", err)
			}
		}
		if all := st.All(); len(all) != 1 {
			t.Errorf("the client told %v, want that it stays connected", all)
		}
	})
}

// A broker may leave out a reason code of zero and properties that it has none
// of.
func TestAnAnswerInShort(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		s := wiretest.NewStage(t)
		s.Play("a:1", func(conn net.Conn) {
			p := newPeer(conn)
			p.next()
			p.write(packets.CONNACK<<4, 3, 0, 0, 0)
			for n := 0; ; n++ {
				in, ok := p.next().(*packets.Publish)
				if !ok {
					return
				}
				high, low := byte(in.PacketID>>8), byte(in.PacketID&0xFF)
				if n == 0 {
					p.write(packets.PUBACK<<4, 2, high, low)
				} else {
					p.write(packets.PUBACK<<4, 3, high, low, packets.PubackQuotaExceeded)
				}
			}
		})
		c, _ := connected(t, s.Producer("a:1"))
		if err := wiretest.Publish(t, c, order("1")); err != nil {
			t.Errorf("Publish = %v after a PUBACK of 2 bytes", err)
		}
		if err := wiretest.Publish(t, c, order("2")); !wiretest.Refused(err, messaging.ReasonQuota) {
			t.Errorf("Publish = %v after a PUBACK of 3 bytes, want its reason", err)
		}
	})
}

// A broker ends the connection of a client with more messages under way than its
// Receive Maximum. A message that comes then waits for the PUBACK of another
// one, also of one whose context has ended.
func TestReceiveMaximum(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		b := newBroker()
		b.connack = limit(func(p *packets.Properties) { p.ReceiveMaximum = new(uint16(2)) })
		s := play(t, b)
		c, _ := connected(t, s.Producer("a:1"))
		b.setMute(true)
		gone := errors.New("the client of the Node went away")
		ctx, cancel := context.WithCancelCause(t.Context())
		first := make(chan error, 1)
		go func() {
			_, err := c.Publish(ctx, order("1"), func() {})
			first <- err
		}()
		wiretest.Soon(t, b.publishes, "a message")
		second := wiretest.Published(t, c, order("2"))
		wiretest.Soon(t, b.publishes, "a message")
		cancel(gone)
		if err := <-first; !errors.Is(err, gone) || !messaging.Reached(err) {
			t.Errorf("Publish = %v, want the cause of its context for a message that the broker may have", err)
		}

		// The broker has two messages still, so this one waits, until its context
		// ends.
		ctx, cancel = context.WithCancelCause(t.Context())
		third := make(chan error, 1)
		go func() {
			_, err := c.Publish(ctx, order("3"), func() {})
			third <- err
		}()
		select {
		case in := <-b.publishes:
			t.Fatalf("the broker got %v beyond its Receive Maximum", in)
		case err := <-third:
			t.Fatalf("Publish = %v while the broker takes no more messages", err)
		case <-time.After(5 * time.Millisecond):
		}
		cancel(gone)
		if err := <-third; !errors.Is(err, gone) || messaging.Reached(err) {
			t.Errorf("Publish = %v, want the cause of its context for a message that is unsent", err)
		}

		fourth := wiretest.Published(t, c, order("4"))
		select {
		case in := <-b.publishes:
			t.Fatalf("the broker got %v beyond its Receive Maximum", in)
		case <-time.After(5 * time.Millisecond):
		}
		b.setMute(false)
		for _, p := range []<-chan error{second, fourth} {
			if err := <-p; err != nil {
				t.Errorf("Publish = %v", err)
			}
		}
		var ids []string
		for _, m := range b.messages() {
			ids = append(ids, m.ID)
		}
		if want := []string{"1", "2", "4"}; !slices.Equal(ids, want) {
			t.Errorf("the broker got the messages %v, want %v", ids, want)
		}
	})
}

// A message that waits for a place when the connection ends goes out on the next
// one, where no other message has a place any more.
func TestAPlaceOnTheNextConnection(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		a, b := newBroker(), newBroker()
		a.mute = true
		one := limit(func(p *packets.Properties) { p.ReceiveMaximum = new(uint16(1)) })
		a.connack, b.connack = one, one
		s := play(t, a)
		c, st := connected(t, s.Producer("a:1"))
		first := wiretest.Published(t, c, order("1"))
		wiretest.Soon(t, a.publishes, "a message")
		second := wiretest.Published(t, c, order("2"))
		time.Sleep(5 * time.Millisecond)
		s.Play("a:1", b.serve)
		s.Leave()
		if err := <-first; !wiretest.Of(err, resilience.KindReset) {
			t.Errorf("Publish = %v, want that its connection broke", err)
		}
		_ = st.Away(t)
		st.Connected(t)
		if err := <-second; err != nil {
			t.Errorf("Publish = %v", err)
		}
		if err := wiretest.Publish(t, c, order("3")); err != nil {
			t.Errorf("Publish = %v", err)
		}
		if got := b.messages(); len(got) != 2 || got[0].ID != "2" || got[1].ID != "3" {
			t.Errorf("the next connection got %d messages, want those that had not gone out", len(got))
		}
	})
}

// The client has 1,024 messages under way at most, whatever the broker takes.
func TestTheMostUnderWay(t *testing.T) {
	t.Parallel()
	for name, connack := range map[string]func(*packets.Connect, *packets.Connack){
		"a broker that says nothing":     nil,
		"a broker that says that it can": limit(func(p *packets.Properties) { p.ReceiveMaximum = new(uint16(65535)) }),
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			synctest.Test(t, func(t *testing.T) {
				b := newBroker()
				b.connack = connack
				c, _ := connected(t, play(t, b).Producer("a:1"))
				b.setMute(true)
				all := make([]<-chan error, mostUnconfirmed+1)
				for i := range all {
					all[i] = wiretest.Published(t, c, order(fmt.Sprint(i)))
				}
				for range mostUnconfirmed {
					wiretest.Soon(t, b.publishes, "a message")
				}
				select {
				case <-b.publishes:
					t.Errorf("the broker got more than %d messages", mostUnconfirmed)
				case <-time.After(5 * time.Millisecond):
				}
				b.setMute(false)
				for _, p := range all {
					if err := <-p; err != nil {
						t.Errorf("Publish = %v", err)
					}
				}
			})
		})
	}
}

// A broker ends the connection of a client that asks for what it does not have,
// and with it all other messages under way.
func TestWhatTheBrokerDoesNotHave(t *testing.T) {
	t.Parallel()
	all, none := v1alpha1.MessagingAcksAll, v1alpha1.MessagingAcksNone
	for _, tc := range []struct {
		name   string
		limit  func(p *packets.Properties)
		acks   v1alpha1.MessagingAcks
		retain bool
		ok     bool
	}{
		{"QoS 1", func(p *packets.Properties) { p.MaximumQOS = new(byte(0)) }, all, false, false},
		{"QoS 1, which nobody asks for", func(p *packets.Properties) { p.MaximumQOS = new(byte(0)) }, none, false, true},
		{"QoS 2", func(p *packets.Properties) { p.MaximumQOS = new(byte(1)) }, all, false, true},
		{"retained messages", func(p *packets.Properties) { p.RetainAvailable = new(byte(0)) }, all, true, false},
		{"retained messages, with acks none", func(p *packets.Properties) { p.RetainAvailable = new(byte(0)) }, none, true, false},
		{"retained messages, which nobody asks for", func(p *packets.Properties) { p.RetainAvailable = new(byte(0)) }, all, false, true},
		{"nothing", func(p *packets.Properties) { p.RetainAvailable = new(byte(1)) }, all, true, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			synctest.Test(t, func(t *testing.T) {
				b := newBroker()
				b.connack = limit(tc.limit)
				p := play(t, b).Producer("a:1")
				p.Acks, p.Retain = tc.acks, tc.retain
				c, st := connected(t, p)
				err := wiretest.Publish(t, c, order("1"))
				if tc.ok && err != nil || !tc.ok && !wiretest.Refused(err, messaging.ReasonUnsupported) {
					t.Errorf("Publish = %v", err)
				}
				if n := len(b.messages()); !tc.ok && n != 0 {
					t.Errorf("the broker got %d messages that it does not take", n)
				}
				if all := st.All(); len(all) != 1 {
					t.Errorf("the client told %v, want that it stays connected", all)
				}
			})
		})
	}
}

// A packet of just the Maximum Packet Size goes out, and one more byte stays
// here.
func TestMaximumPacketSize(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		const largest = 300
		b := newBroker()
		b.connack = limit(func(p *packets.Properties) { p.MaximumPacketSize = new(uint32(largest)) })
		c, st := connected(t, play(t, b).Producer("a:1"))
		m := &messaging.Message{Topic: "orders", ID: "1", Headers: []messaging.Header{{Name: "content-type", Value: "a"}}}
		// The fixed header, the topic, the Packet ID and the properties: their
		// length, the content type and the message ID.
		overhead := (1 + 2) + (2 + len("orders")) + 2 + 1 + (1 + 2 + len("a")) + (1 + 2 + len("ruralz-message-id") + 2 + len("1"))
		m.Value = bytes.Repeat([]byte("x"), largest-overhead+1)
		if err := wiretest.Publish(t, c, m); !wiretest.Refused(err, messaging.ReasonTooLarge) {
			t.Errorf("Publish = %v for a packet of %d bytes, want that it is too large", err, largest+1)
		}
		m.Value = m.Value[1:]
		if err := wiretest.Publish(t, c, m); err != nil {
			t.Errorf("Publish = %v for a packet of %d bytes", err, largest)
		}
		if got := b.messages(); len(got) != 1 || len(got[0].Value) != len(m.Value) {
			t.Errorf("%d messages arrived, want the smaller one alone", len(got))
		}
		if all := st.All(); len(all) != 1 {
			t.Errorf("the client told %v, want that it stays connected", all)
		}
	})
}

// A Packet ID is never zero, and never one that is still under way.
func TestPacketIDs(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		f := &flight{places: make(chan struct{}, 8), waiting: map[uint16]chan error{}, last: 65532}
		begin := func() uint16 {
			id, _, err := f.begin(t.Context(), nil)
			if err != nil {
				t.Fatal(err)
			}
			return id
		}
		var got []uint16
		for range 4 {
			got = append(got, begin())
		}
		if want := []uint16{65533, 65534, 65535, 1}; !slices.Equal(got, want) {
			t.Errorf("the Packet IDs are %v, want %v", got, want)
		}
		f.end(65534, nil)
		f.last = 65532
		if got := []uint16{begin(), begin()}; !slices.Equal(got, []uint16{65534, 2}) {
			t.Errorf("the next Packet IDs are %v, want the one that is free again and the next new one", got)
		}
		if f.end(7, nil) || len(f.places) != 5 {
			t.Errorf("%d messages have a place after a confirmation of none, want 5", len(f.places))
		}
	})
}

// The library reads the PUBACKs on a goroutine of its own, where a panic would end
// the Node.
func TestAFaultAtAConfirmationEndsTheConnectionAlone(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		ours, broker := net.Pipe()
		defer func() { _ = broker.Close() }()
		set := &messaging.Connection{}
		panics := messagingtest.Hear(set)
		over := wire.New(set, ours, ours, func([]byte) error { return nil })
		f := &flight{places: make(chan struct{}, 1), waiting: map[uint16]chan error{}}
		id, answer, err := f.begin(t.Context(), over.Done())
		if err != nil {
			t.Fatal(err)
		}
		close(answer) // So the answer panics.
		if err := (book{over, &conn{flight: f}}).PacketReceived(&packets.ControlPacket{Content: &packets.Puback{PacketID: id}}, nil); err != nil {
			t.Errorf("PacketReceived = %v", err)
		}
		if f, ok := errors.AsType[goroutine.Fault](over.Err()); !ok || !strings.Contains(f.RuntimeText(), "closed channel") || panics.Count() != 1 {
			t.Errorf("the connection has the error %v and told of %d panics, want the fault, told once", over.Err(), panics.Count())
		}
		over.Wait()
	})
}

// A message is published when its own PUBACK comes, and not by any other.
func TestConfirmationsOfNobody(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		s := wiretest.NewStage(t)
		begun, reads := make(chan struct{}), make(chan struct{})
		got := make(chan *packets.Publish, 4)
		s.Play("a:1", func(conn net.Conn) {
			p := newPeer(conn)
			p.next()
			p.say(&packets.Connack{Properties: &packets.Properties{}})
			if _, err := p.from.Peek(1); err != nil { // The first message begins.
				return
			}
			close(begun)
			<-reads
			for id := range uint16(5) {
				p.say(&packets.Puback{PacketID: 2 + id, Properties: &packets.Properties{}})
			}
			for {
				in, ok := p.next().(*packets.Publish)
				if !ok {
					return
				}
				got <- in
				p.say(&packets.Puback{PacketID: in.PacketID, Properties: &packets.Properties{}})
			}
		})
		c, st := connected(t, s.Producer("a:1"))
		large := order("1")
		large.Value = bytes.Repeat([]byte("x"), 128<<10)
		first := wiretest.Published(t, c, large)
		wiretest.Soon(t, begun, "a message")
		second := wiretest.Published(t, c, order("2"))
		time.Sleep(5 * time.Millisecond)
		close(reads)
		for _, p := range []<-chan error{first, second} {
			if err := <-p; err != nil {
				t.Errorf("Publish = %v", err)
			}
		}
		for _, want := range []string{"1", "2"} {
			if m := read(wiretest.Soon(t, got, "a message")); m.ID != want {
				t.Errorf("the broker got message %s, want %s", m.ID, want)
			}
		}
		if all := st.All(); len(all) != 1 {
			t.Errorf("the client told %v, want that it stays connected", all)
		}
	})
}

// A message whose context ends before its turn never reaches the broker, and
// gives its place to the next one.
func TestAWithdrawnMessageStaysHere(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		s := wiretest.NewStage(t)
		b := newBroker()
		begun, reads := make(chan struct{}), make(chan struct{})
		s.Play("a:1", func(conn net.Conn) {
			p := newPeer(conn)
			p.next()
			p.say(&packets.Connack{Properties: &packets.Properties{ReceiveMaximum: new(uint16(2))}})
			if _, err := p.from.Peek(1); err != nil {
				return
			}
			close(begun)
			<-reads
			b.hear(p)
		})
		c, _ := connected(t, s.Producer("a:1"))
		large := order("1")
		large.Value = bytes.Repeat([]byte("x"), 128<<10)
		first := wiretest.Published(t, c, large)
		wiretest.Soon(t, begun, "a message")
		gone := errors.New("the client of the Node went away")
		for range 3 {
			ctx, cancel := context.WithCancelCause(t.Context())
			released := make(chan struct{})
			second := make(chan error, 1)
			go func() {
				_, err := c.Publish(ctx, order("2"), func() { close(released) })
				second <- err
			}()
			time.Sleep(5 * time.Millisecond)
			cancel(gone)
			if err := <-second; !errors.Is(err, gone) {
				t.Errorf("Publish = %v, want the cause of its context", err)
			}
			wiretest.Soon(t, released, "a release")
		}
		third := wiretest.Published(t, c, order("3"))
		close(reads)
		for _, p := range []<-chan error{first, third} {
			if err := <-p; err != nil {
				t.Errorf("Publish = %v", err)
			}
		}
		if got := b.messages(); len(got) != 2 || got[0].ID != "1" || got[1].ID != "3" {
			t.Errorf("the broker got %d messages, want nothing of those that were taken back", len(got))
		}
	})
}

// A message that the connection of a broker takes no more goes out on the next
// one, and is no failure.
func TestAMessageBehindTheLastOne(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		s := wiretest.NewStage(t)
		begun, leaves := make(chan struct{}), make(chan struct{})
		s.Play("a:1", func(conn net.Conn) {
			p := newPeer(conn)
			p.next()
			p.say(&packets.Connack{Properties: &packets.Properties{}})
			if _, err := p.from.Peek(1); err != nil {
				return
			}
			close(begun)
			<-leaves
		})
		c, st := connected(t, s.Producer("a:1"))
		large := order("1")
		large.Value = bytes.Repeat([]byte("x"), 128<<10)
		first := wiretest.Published(t, c, large)
		wiretest.Soon(t, begun, "a message")
		second := wiretest.Published(t, c, order("2"))
		time.Sleep(5 * time.Millisecond)
		b := newBroker()
		s.Play("a:1", b.serve)
		close(leaves)
		if err := <-first; err == nil {
			t.Error("Publish succeeded for a message that the broker left behind")
		}
		_ = st.Away(t)
		st.Connected(t)
		if err := <-second; err != nil {
			t.Errorf("Publish = %v for a message of which nothing had gone out", err)
		}
	})
}
