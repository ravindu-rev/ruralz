// Copyright 2027 Revington
// SPDX-License-Identifier: Apache-2.0

package nats

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"net"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/nats-io/nats-server/v2/server"
	"github.com/nats-io/nats.go"
	"github.com/nats-io/nats.go/jetstream"

	"github.com/ravindu-rev/ruralz/internal/brokermsg"
	"github.com/ravindu-rev/ruralz/internal/clock/clocktest"
	"github.com/ravindu-rev/ruralz/internal/gateway/messaging"
	"github.com/ravindu-rev/ruralz/internal/gateway/messaging/messagingtest"
	"github.com/ravindu-rev/ruralz/internal/gateway/messaging/wire"
	"github.com/ravindu-rev/ruralz/internal/gateway/messaging/wire/wiretest"
	"github.com/ravindu-rev/ruralz/internal/goroutine"
	"github.com/ravindu-rev/ruralz/pkg/config/v1alpha1"
)

// streams starts a server with JetStream and returns how its operator manages
// it.
func streams(t *testing.T) (jetstream.JetStream, *server.Server) {
	t.Helper()
	s := run(t, &server.Options{JetStream: true, JetStreamMaxMemory: 64 << 20, JetStreamMaxStore: 64 << 20})
	nc, err := nats.Connect("", nats.InProcessServer(s))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(nc.Close)
	js, err := jetstream.New(nc)
	if err != nil {
		t.Fatal(err)
	}
	return js, s
}

func stream(t *testing.T, js jetstream.JetStream, c jetstream.StreamConfig) jetstream.Stream {
	t.Helper()
	c.Storage = jetstream.MemoryStorage
	st, err := js.CreateOrUpdateStream(t.Context(), c)
	if err != nil {
		t.Fatal(err)
	}
	return st
}

// direct returns a client of s that is connected.
func direct(t *testing.T, s *server.Server, change func(p *messaging.Producer)) (messaging.Publisher, *clocktest.Fake) {
	t.Helper()
	clk := clocktest.New(wiretest.Epoch())
	p := producer(doorTo(s), clk, addressOf(s))
	if change != nil {
		change(&p)
	}
	c, st := open(t, p)
	st.Connected(t)
	return c, clk
}

func TestAStreamStoresTheMessage(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		js, s := streams(t)
		st := stream(t, js, jetstream.StreamConfig{Name: "ORDERS", Subjects: []string{"orders.>"}})
		c, _ := direct(t, s, func(p *messaging.Producer) { p.Stream = "ORDERS" })
		m := &messaging.Message{
			Topic: "orders.created", Value: []byte("{\"n\":1}\r\n\x00"), ID: "id-1",
			Headers: []messaging.Header{{Name: "content-type", Value: "application/json"}, {Name: "x-note", Value: "a: b"}},
		}
		for range 2 { // The second one is a duplicate, which the broker has all the same.
			if err := wiretest.Publish(t, c, m); err != nil {
				t.Fatalf("Publish = %v", err)
			}
		}
		got, err := st.GetLastMsgForSubject(t.Context(), "orders.created")
		if err != nil {
			t.Fatal(err)
		}
		if !bytes.Equal(got.Data, m.Value) || got.Sequence != 1 {
			t.Errorf("the stream has %q as number %d, want %q as the only one", got.Data, got.Sequence, m.Value)
		}
		if h := got.Header; h.Get("content-type") != "application/json" || h.Get("x-note") != "a: b" || h.Get("Nats-Msg-Id") != "id-1" {
			t.Errorf("the stream has the headers %v", h)
		}
	})
}

// What a stream refuses has the reason that the client of the Node gets.
func TestAStreamRefuses(t *testing.T) {
	for _, tc := range []struct {
		name string
		// stream is what the client expects, if anything.
		stream  string
		subject string
		size    int
		// before is how many messages the stream takes first.
		before int
		header string
		want   messaging.Reason
	}{
		{"another stream", "BILLING", "orders.created", 1, 0, "", messaging.ReasonOtherStream},
		{"larger than the stream takes", "", "orders.created", 65, 0, "", messaging.ReasonTooLarge},
		{"a stream with all its messages", "", "few", 1, 1, "", messaging.ReasonQuota},
		{"a stream with all its bytes", "", "small", 64, 1, "", messaging.ReasonQuota},
		{"a subject with all its messages", "", "last.one", 1, 1, "", messaging.ReasonQuota},
		{"a sealed stream", "", "sealed", 1, 0, "", messaging.ReasonInvalid},
		{"a header that the stream does not allow", "", "orders.created", 1, 0, "Nats-TTL", messaging.ReasonInvalid},
	} {
		t.Run(tc.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				js, s := streams(t)
				stream(t, js, jetstream.StreamConfig{Name: "ORDERS", Subjects: []string{"orders.>"}, MaxMsgSize: 64})
				stream(t, js, jetstream.StreamConfig{Name: "FEW", Subjects: []string{"few"}, MaxMsgs: 1, Discard: jetstream.DiscardNew})
				stream(t, js, jetstream.StreamConfig{Name: "SMALL", Subjects: []string{"small"}, MaxBytes: 100, Discard: jetstream.DiscardNew})
				stream(t, js, jetstream.StreamConfig{
					Name: "LAST", Subjects: []string{"last.>"}, MaxMsgsPerSubject: 1, Discard: jetstream.DiscardNew, DiscardNewPerSubject: true,
				})
				sealed := stream(t, js, jetstream.StreamConfig{Name: "SEALED", Subjects: []string{"sealed"}}).CachedInfo().Config
				sealed.Sealed = true
				stream(t, js, sealed)
				c, _ := direct(t, s, func(p *messaging.Producer) { p.Stream = tc.stream })

				m := &messaging.Message{Topic: tc.subject, Value: bytes.Repeat([]byte("x"), tc.size)}
				if tc.header != "" {
					m.Headers = []messaging.Header{{Name: tc.header, Value: "1h"}}
				}
				for range tc.before {
					if err := wiretest.Publish(t, c, m); err != nil {
						t.Fatalf("Publish = %v before the stream is full", err)
					}
				}
				if err := wiretest.Publish(t, c, m); !wiretest.Refused(err, tc.want) {
					t.Errorf("Publish = %v, want %q", err, tc.want)
				}
			})
		})
	}
}

func TestASubjectWithoutAStream(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		js, s := streams(t)
		c, clk := direct(t, s, nil)
		m := &messaging.Message{Topic: "orders.created", Value: []byte("x"), ID: "id"}
		got := wiretest.Published(t, c, m)
		wiretest.Due(t, clk, askAgain)
		wiretest.Due(t, clk, askAgain)
		if err := <-got; !wiretest.Refused(err, messaging.ReasonNoStream) {
			t.Errorf("Publish = %v, want that no stream takes the subject", err)
		}

		// A stream that comes meanwhile, as one does whose leader changes, gets it.
		got = wiretest.Published(t, c, m)
		wiretest.Armed(t, clk, askAgain)
		st := stream(t, js, jetstream.StreamConfig{Name: "ORDERS", Subjects: []string{"orders.>"}})
		clk.Pass(askAgain)
		if err := <-got; err != nil {
			t.Errorf("Publish = %v once there is a stream", err)
		}
		if i, err := st.Info(t.Context()); err != nil || i.State.Msgs != 1 {
			t.Errorf("the stream has %+v, %v; want the message once", i, err)
		}
	})
}

// Nobody listens on the subjects of a stream while it elects a leader. A message
// that comes then may succeed later, unlike one for a subject of no stream.
func TestAStreamWithoutALeader(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		js, s := streams(t)
		stream(t, js, jetstream.StreamConfig{Name: "ORDERS", Subjects: []string{"orders.>"}})
		c, clk := direct(t, s, nil)
		known, unknown := &messaging.Message{Topic: "orders.created"}, &messaging.Message{Topic: "orders.deleted"}
		if err := wiretest.Publish(t, c, known); err != nil {
			t.Fatalf("Publish = %v", err)
		}
		if err := js.DeleteStream(t.Context(), "ORDERS"); err != nil {
			t.Fatal(err)
		}
		try := func(m *messaging.Message) error {
			got := wiretest.Published(t, c, m)
			wiretest.Due(t, clk, askAgain)
			wiretest.Due(t, clk, askAgain)
			return <-got
		}
		if err := try(known); !wiretest.Refused(err, messaging.ReasonBusy) {
			t.Errorf("Publish = %v right after the stream lost its leader, want that the broker is busy", err)
		}
		if err := try(unknown); !wiretest.Refused(err, messaging.ReasonNoStream) {
			t.Errorf("Publish = %v to a subject that no stream took, want that there is no stream", err)
		}
		clk.Pass(leaderless / 2)
		if err := try(known); !wiretest.Refused(err, messaging.ReasonBusy) {
			t.Errorf("Publish = %v %v after that, want that the broker is busy", err, leaderless/2)
		}
		clk.Pass(leaderless / 2)
		if err := try(known); !wiretest.Refused(err, messaging.ReasonNoStream) {
			t.Errorf("Publish = %v %v after that, want that there is no stream", err, leaderless)
		}
		stream(t, js, jetstream.StreamConfig{Name: "ORDERS", Subjects: []string{"orders.>"}})
		if err := wiretest.Publish(t, c, known); err != nil {
			t.Errorf("Publish = %v once the stream is back", err)
		}
	})
}

func TestSubjectsRememberTheLatest(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		k := newSubjects(clocktest.New(wiretest.Epoch()))
		busy := func(subject string) bool { return k.lost(subject).Reason == messaging.ReasonBusy }
		k.taken("first")
		for i := range mostKnown {
			k.taken(fmt.Sprint(i))
			k.taken(fmt.Sprint(i))
		}
		if !busy("first") {
			t.Error("the first subject is forgotten too early")
		}
		for i := range 3 * mostKnown {
			k.taken(fmt.Sprint("more ", i))
		}
		if busy("first") || !busy(fmt.Sprint("more ", 3*mostKnown-1)) {
			t.Error("not the oldest subjects are forgotten")
		}
		if n := len(k.known) + len(k.before); n > 2*mostKnown {
			t.Errorf("%d subjects are kept, want at most %d", n, 2*mostKnown)
		}
	})
}

// A server ends the connection of a client that sends more than its max_payload,
// and with it all other messages under way.
func TestALargeMessageStaysHere(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		s := run(t, &server.Options{MaxPayload: 1000})
		w := listenAt(t, s, "orders.>", stored)
		clk := clocktest.New(wiretest.Epoch())
		c, st := open(t, producer(doorTo(s), clk, addressOf(s)))
		st.Connected(t)
		m := &messaging.Message{Topic: "orders.created", ID: "id"}
		headers := len("NATS/1.0\r\nNats-Msg-Id: id\r\n\r\n")
		m.Value = bytes.Repeat([]byte("x"), 1001-headers)
		if err := wiretest.Publish(t, c, m); !wiretest.Refused(err, messaging.ReasonTooLarge) {
			t.Errorf("Publish = %v, want that the message is too large", err)
		}
		m.Value = m.Value[1:]
		if err := wiretest.Publish(t, c, m); err != nil {
			t.Errorf("Publish = %v for a message of just max_payload", err)
		}
		if got := w.messages(); len(got) != 1 || len(got[0].Value) != len(m.Value) {
			t.Errorf("%d messages arrived, want the smaller one alone", len(got))
		}
		if all := st.All(); len(all) != 1 {
			t.Errorf("the client told %v, want that it stays connected", all)
		}
	})
}

// Anybody who listens on the subject may answer a message, and only a stream
// confirms it.
func TestOnlyAStreamConfirms(t *testing.T) {
	for _, answer := range []string{"", "thanks", "[]", `{"ok":true}`, `{"stream":""}`, `{"stream":7}`} {
		t.Run(answer, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				s := newStage(t)
				answered := make(chan string, 1)
				theirs := make(chan *peer, 1)
				s.play("s:1", func(p *peer) {
					p.say(greeting)
					theirs <- p
					p.serve(func(line, _ string) {
						p.reply(line, answer)
						answered <- line
					})
				})
				c, _ := open(t, s.Producer("s:1"))
				got := wiretest.Published(t, c, &messaging.Message{Topic: "orders"})
				line := <-answered
				select {
				case err := <-got:
					t.Fatalf("Publish = %v after an answer that no stream wrote", err)
				case <-time.After(5 * time.Millisecond):
				}
				(<-theirs).confirm(line, "")
				if err := <-got; err != nil {
					t.Errorf("Publish = %v once the stream has answered", err)
				}
			})
		})
	}
}

// piped returns a connection without a library to a server that says nothing, and the
// panics that it tells of.
func piped(t *testing.T) (*conn, *messagingtest.Panics) {
	t.Helper()
	ours, server := net.Pipe()
	t.Cleanup(func() { _ = server.Close() })
	set := &messaging.Connection{}
	panics := messagingtest.Hear(set)
	c := newConn(clocktest.New(wiretest.Epoch()), nil, "", inboxes+"x.")
	c.wire = wire.New(set, ours, ours, func([]byte) error { return nil })
	return c, panics
}

// The confirmations come on a goroutine of the library, where a panic would end
// the Node.
func TestAFaultAtAConfirmationEndsTheConnectionAlone(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		c, panics := piped(t)
		answer := make(chan error)
		close(answer) // So the answer panics.
		c.waiting[1] = &pending{subject: "orders", answer: answer}
		c.hear(&nats.Msg{Subject: c.inbox + "1", Data: []byte(`{"stream":"ORDERS","seq":1}`)})
		if f, ok := errors.AsType[goroutine.Fault](c.wire.Err()); !ok || !strings.Contains(f.RuntimeText(), "closed channel") || panics.Count() != 1 {
			t.Errorf("the connection has the error %v and told of %d panics, want the fault, told once", c.wire.Err(), panics.Count())
		}
		c.close()
	})
}

func TestAFaultOfTheLibraryLeavesNothingOpen(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		c, _ := piped(t)
		c.lib = new(nats.Conn) // One that never connected cannot close.
		func() {
			defer func() {
				if recover() == nil {
					t.Error("the library did not panic")
				}
			}()
			c.close()
		}()
		if c.wire.Err() == nil {
			t.Error("the connection is open")
		}
	})
}

// What a Node needs to publish is the subject, and where the confirmations come.
func TestPermissions(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		nothing := &server.SubjectPermission{Deny: []string{">"}}
		users := []*server.User{
			{Username: "confirmed", Password: "p", Permissions: &server.Permissions{
				Publish:   &server.SubjectPermission{Allow: []string{"orders.>"}},
				Subscribe: &server.SubjectPermission{Allow: []string{inboxes + ">"}},
			}},
			{Username: "unconfirmed", Password: "p", Permissions: &server.Permissions{
				Publish: &server.SubjectPermission{Allow: []string{"orders.>"}}, Subscribe: nothing,
			}},
			{Username: "tap", Password: "p"},
		}
		s := run(t, &server.Options{Users: users, NoAuthUser: "tap"})
		var mute atomic.Bool
		w := listenAt(t, s, "orders.>", func(a *arrival) string {
			if mute.Load() {
				return ""
			}
			return stored(a)
		})
		as := func(user string, acks v1alpha1.MessagingAcks) (messaging.Publisher, *wiretest.States) {
			p := producer(doorTo(s), clocktest.New(wiretest.Epoch()), addressOf(s))
			p.SignIn.Basic, p.Acks = wiretest.Basic(user, "p"), acks
			return open(t, p)
		}

		c, st := as("confirmed", v1alpha1.MessagingAcksAll)
		st.Connected(t)
		if err := wiretest.Publish(t, c, &messaging.Message{Topic: "orders.created", ID: "1"}); err != nil {
			t.Errorf("Publish = %v with the permissions that a Node needs", err)
		}
		// One message waits on an allowed subject while another one is refused.
		mute.Store(true)
		waits := wiretest.Published(t, c, &messaging.Message{Topic: "orders.slow", ID: "2"})
		for len(w.messages()) < 2 {
			time.Sleep(time.Millisecond)
		}
		for _, subject := range []string{"billing.created", `bil"ling\.é`} {
			if err := wiretest.Publish(t, c, &messaging.Message{Topic: subject, ID: "3"}); !wiretest.Refused(err, messaging.ReasonNotAllowed) {
				t.Errorf("Publish to %s = %v, want that the Node may not", subject, err)
			}
		}
		select {
		case err := <-waits:
			t.Errorf("Publish = %v to an allowed subject, because another one is not", err)
		default:
		}
		if all := st.All(); len(all) != 1 {
			t.Errorf("the client told %v, want that it stays connected", all)
		}

		// Without confirmations the subject is enough, and nobody says that it is not
		// allowed.
		c, st = as("unconfirmed", v1alpha1.MessagingAcksNone)
		st.Connected(t)
		if err := wiretest.Publish(t, c, &messaging.Message{Topic: "orders.created", ID: "4"}); err != nil {
			t.Errorf("Publish = %v with acks none", err)
		}

		// One that could never get a confirmation is not connected.
		_, st = as("unconfirmed", v1alpha1.MessagingAcksAll)
		if got := st.Away(t); !wiretest.Refused(got, messaging.ReasonSignIn) || !errors.Is(got, errNoInbox) {
			t.Errorf("state = %v, want that the sign-in lacks a permission", got)
		}
	})
}

// With acks none a message asks for no answer.
func TestAcksNoneAsksNobody(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		s := newStage(t)
		lines := make(chan string, 16)
		s.play("s:1", func(p *peer) {
			defer close(lines)
			p.say(greeting)
			for {
				line, payload, ok := p.next()
				if !ok {
					return
				}
				lines <- line + "|" + payload
				if line == "PING" {
					p.say("PONG")
				}
			}
		})
		p := s.Producer("s:1")
		p.Acks = v1alpha1.MessagingAcksNone
		c, _ := open(t, p)
		if err := wiretest.Publish(t, c, &messaging.Message{Topic: "orders", Value: []byte("x")}); err != nil {
			t.Errorf("Publish = %v", err)
		}
		if err := wiretest.Publish(t, c, &messaging.Message{Topic: "orders", ID: "7"}); err != nil {
			t.Errorf("Publish = %v", err)
		}
		c.Close(t.Context())
		var got []string
		for l := range lines {
			if !strings.HasPrefix(l, "CONNECT ") && l != "PING|" {
				got = append(got, l)
			}
		}
		want := []string{"PUB orders 1|x", "HPUB orders 28 28|NATS/1.0\r\nNats-Msg-Id: 7\r\n\r\n"}
		if !slices.Equal(got, want) {
			t.Errorf("the server got %q, want %q", got, want)
		}
	})
}

// Headers came with NATS 2.2.
func TestAServerWithoutHeaders(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		s := newStage(t)
		s.play("s:1", func(p *peer) {
			p.say(`INFO {"server_id":"OLD","version":"2.1.9","proto":1,"max_payload":1048576}`)
			p.serve(p.confirm)
		})
		c, _ := open(t, s.Producer("s:1"))
		if err := wiretest.Publish(t, c, &messaging.Message{Topic: "orders", ID: "1"}); !wiretest.Refused(err, messaging.ReasonInvalid) || !errors.Is(err, errNoHeaders) {
			t.Errorf("Publish = %v, want that the server knows no headers", err)
		}
		if err := wiretest.Publish(t, c, &messaging.Message{Topic: "orders"}); err != nil {
			t.Errorf("Publish = %v for a message without headers", err)
		}
	})
}

// The line that begins a message stays under the 4 KiB at which a server closes
// the connection, whatever the subject.
func TestTheLongestSubject(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		s := run(t, &server.Options{})
		subject := strings.Repeat("o", brokermsg.MaxNATSSubject)
		w := listenAt(t, s, subject, stored)
		c, _ := direct(t, s, func(p *messaging.Producer) { p.Stream = "ORDERS" })
		if err := wiretest.Publish(t, c, &messaging.Message{Topic: subject, ID: "id", Value: []byte("x")}); err != nil {
			t.Errorf("Publish = %v", err)
		}
		if got := w.arrivals(); len(got) != 1 || got[0].Topic != subject || got[0].stream != "ORDERS" {
			t.Errorf("%d messages arrived", len(got))
		}
	})
}

// Two headers of one name both arrive, in their order and as they are written.
func TestHeadersArriveAsTheyAre(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		s := run(t, &server.Options{})
		w := listenAt(t, s, "orders", stored)
		c, _ := direct(t, s, nil)
		want := []messaging.Header{{Name: "x-b", Value: "2"}, {Name: "X-A", Value: " 1 "}, {Name: "x-b", Value: ""}, {Name: "nats-x", Value: "é:"}}
		if err := wiretest.Publish(t, c, &messaging.Message{Topic: "orders", Headers: want}); err != nil {
			t.Errorf("Publish = %v", err)
		}
		if got := w.arrivals(); len(got) != 1 || !slices.Equal(got[0].Headers, want) || got[0].ID != "" || got[0].stream != "" {
			t.Errorf("arrived %+v, want the headers %v", got, want)
		}
	})
}

// A message whose context ends before its turn never reaches the server.
func TestAWithdrawnMessageStaysHere(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		s := newStage(t)
		begun, reads, subjects := make(chan struct{}), make(chan struct{}), make(chan string, 4)
		s.play("s:1", func(p *peer) {
			p.welcome()
			if _, err := p.from.Peek(1); err != nil { // The first message begins.
				return
			}
			close(begun)
			<-reads
			p.serve(func(line, _ string) {
				subjects <- strings.Fields(line)[1]
				p.confirm(line, "")
			})
		})
		c, _ := open(t, s.Producer("s:1"))
		first := wiretest.Published(t, c, &messaging.Message{Topic: "first", ID: "1", Value: bytes.Repeat([]byte("x"), 8<<10)})
		<-begun
		gone := errors.New("the client of the Node went away")
		ctx, cancel := context.WithCancelCause(t.Context())
		second := make(chan error, 1)
		released := make(chan struct{})
		go func() {
			_, err := c.Publish(ctx, &messaging.Message{Topic: "second", ID: "2"}, func() { close(released) })
			second <- err
		}()
		time.Sleep(5 * time.Millisecond)
		cancel(gone)
		if err := <-second; !errors.Is(err, gone) {
			t.Errorf("Publish = %v, want the cause of its context", err)
		}
		<-released
		close(reads)
		if err := <-first; err != nil {
			t.Errorf("Publish = %v", err)
		}
		if err := wiretest.Publish(t, c, &messaging.Message{Topic: "third", ID: "3"}); err != nil {
			t.Errorf("Publish = %v", err)
		}
		if a, b := <-subjects, <-subjects; a != "first" || b != "third" {
			t.Errorf("the server got %s and %s, want nothing of the message that was taken back", a, b)
		}
	})
}
