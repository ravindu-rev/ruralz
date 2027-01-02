// Copyright 2027 Revington
// SPDX-License-Identifier: Apache-2.0

package nats

import (
	"bytes"
	"errors"
	"io"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/ravindu-rev/ruralz/internal/gateway/messaging"
	"github.com/ravindu-rev/ruralz/internal/gateway/messaging/wire"
	"github.com/ravindu-rev/ruralz/internal/gateway/messaging/wire/wiretest"
	"github.com/ravindu-rev/ruralz/internal/gateway/upstream/resilience"
	"github.com/ravindu-rev/ruralz/pkg/config/v1alpha1"
)

// leaving is the INFO of a server that shuts down, and names another one.
const leaving = `INFO {"server_id":"S","proto":1,"headers":true,"max_payload":1048576,"ldm":true,"connect_urls":["b:1"]}`

// station is a played server that confirms each message while confirms is set.
type station struct {
	confirms atomic.Bool
	peers    chan *peer
	// got has the first line of each message, and left is closed when the client
	// has left.
	got  chan string
	left chan struct{}
}

func (s *stage) station(address string, confirm bool) *station {
	st := &station{peers: make(chan *peer, 1), got: make(chan string, 64), left: make(chan struct{})}
	st.confirms.Store(confirm)
	s.play(address, func(p *peer) {
		defer close(st.left)
		p.welcome()
		st.peers <- p
		p.serve(func(line, payload string) {
			if st.confirms.Load() {
				p.confirm(line, payload)
			}
			st.got <- line
		})
	})
	return st
}

func order(id string) *messaging.Message {
	return &messaging.Message{Topic: "orders", ID: id, Value: []byte("x")}
}

// The client goes to another server before one that shuts down ends its
// connection. No message fails, and nobody hears of it.
func TestAServerThatShutsDown(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		s := newStage(t)
		a := s.station("a:1", false)
		c, st := open(t, s.Producer("a:1"))
		st.Connected(t)
		p := wiretest.Soon(t, a.peers, "a connection")
		slow := wiretest.Published(t, c, order("slow"))
		line := wiretest.Soon(t, a.got, "a message")
		b := s.station("b:1", true)
		p.say(leaving)
		for taken := false; !taken; {
			next := wiretest.Published(t, c, order("next"))
			select {
			case <-b.got:
				taken = true
			case line := <-a.got: // The client was still on its way to the next server.
				p.confirm(line, "")
			case <-time.After(wiretest.Patience):
				t.Fatal("the message went nowhere")
			}
			if err := <-next; err != nil {
				t.Errorf("Publish = %v while a server shuts down", err)
			}
		}
		select {
		case <-a.left:
			t.Error("the client left a server that still had one of its messages")
		default:
		}
		p.confirm(line, "")
		if err := <-slow; err != nil {
			t.Errorf("Publish = %v for a message that was under way at the old server", err)
		}
		wiretest.Soon(t, a.left, "an end of the old connection")
		if all := st.All(); len(all) != 1 {
			t.Errorf("the client told %v, want that it was connected all the time", all)
		}
	})
}

// While no other server is there, the messages stay with the one that shuts
// down.
func TestAServerThatShutsDownAlone(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		s := newStage(t)
		a := s.station("a:1", true)
		p := s.Producer("a:1")
		p.Rand = wiretest.Fixed(0)
		c, st := open(t, p)
		st.Connected(t)
		s.play("a:1", nil)
		wiretest.Soon(t, a.peers, "a connection").say(strings.Replace(leaving, `"b:1"`, "", 1))
		for _, d := range []time.Duration{250 * time.Millisecond, 500 * time.Millisecond, time.Second} {
			wiretest.Due(t, s.Clock, d)
			if err := wiretest.Publish(t, c, order("1")); err != nil {
				t.Errorf("Publish = %v", err)
			}
		}
		wiretest.Armed(t, s.Clock, 2*time.Second)
		if n := len(s.Asked()); n != 5 {
			t.Errorf("the client connected and then tried %d times, want at once and each time that it is due", n-1)
		}
		b := s.station("a:1", true)
		wiretest.Due(t, s.Clock, 2*time.Second)
		wiretest.Soon(t, b.peers, "a connection to the next server")
		wiretest.Soon(t, a.left, "an end of the old connection")
		if err := wiretest.Publish(t, c, order("2")); err != nil {
			t.Errorf("Publish = %v", err)
		}
		wiretest.Soon(t, b.got, "a message at the next server")
		if all := st.All(); len(all) != 1 {
			t.Errorf("the client told %v, want that it was connected all the time", all)
		}
	})
}

// A server that shuts down and refuses the next sign-in is asked at the slow
// pace too, so that no account is locked.
func TestTheNextServerRefusesTheSignIn(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		s := newStage(t)
		a := s.station("a:1", true)
		p := s.Producer("a:1")
		p.Rand = wiretest.Fixed(0)
		_, st := open(t, p)
		st.Connected(t)
		refuse := make(chan struct{}, 8)
		s.play("b:1", func(p *peer) {
			p.say(greeting)
			_, _, _ = p.next()
			refuse <- struct{}{}
			p.say("-ERR 'Authorization Violation'")
		})
		s.play("a:1", nil)
		wiretest.Soon(t, a.peers, "a connection").say(leaving)
		wiretest.Soon(t, refuse, "a try at the next server")
		wiretest.Due(t, s.Clock, time.Second)
		wiretest.Soon(t, refuse, "another try at the next server")
		wiretest.Due(t, s.Clock, 2*time.Second)
		wiretest.Soon(t, refuse, "another try at the next server")
		if all := st.All(); len(all) != 1 {
			t.Errorf("the client told %v, want that it was connected all the time", all)
		}
	})
}

// A server that is gone without a word is found out, and one that answers stays.
func TestASilentServer(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		s := newStage(t)
		a := s.station("a:1", true)
		c, st := open(t, s.Producer("a:1"))
		st.Connected(t)
		p := wiretest.Soon(t, a.peers, "a connection")
		for range 5 {
			wiretest.Due(t, s.Clock, wire.Silence)
			wiretest.Armed(t, s.Clock, wire.Silence)
			if err := wiretest.Publish(t, c, order("0")); err != nil { // It comes after the ping.
				t.Errorf("Publish = %v", err)
			}
			wiretest.Soon(t, a.got, "a message")
		}
		if all := st.All(); len(all) != 1 {
			t.Fatalf("the client told %v, want that it stays connected to a server that answers", all)
		}
		a.confirms.Store(false)
		waits := wiretest.Published(t, c, order("1"))
		wiretest.Soon(t, a.got, "a message")
		s.play("a:1", nil)
		p.mute.Store(true)
		if got := st.Away(t); got.Kind != resilience.KindReset {
			t.Errorf("state = %v, want a broken connection", got)
		}
		if err := <-waits; !wiretest.Of(err, resilience.KindReset) {
			t.Errorf("Publish = %v, want that its connection broke", err)
		}
	})
}

// The client answers the pings of its server.
func TestPingsOfTheServer(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		s := newStage(t)
		pongs := make(chan struct{}, 1)
		s.play("a:1", func(p *peer) {
			p.welcome()
			p.say("PING")
			for {
				line, _, ok := p.next()
				if !ok {
					return
				}
				if line == "PONG" {
					pongs <- struct{}{}
				}
			}
		})
		open(t, s.Producer("a:1"))
		wiretest.Soon(t, pongs, "an answer to the ping")
	})
}

// The log gets a line when something changes, and not at each try.
func TestStatesAreToldOnce(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		s := newStage(t)
		p := s.Producer("a:1", "b:1")
		p.Rand = wiretest.Fixed(0)
		_, st := open(t, p)
		pause := 250 * time.Millisecond
		for range 5 {
			wiretest.Due(t, s.Clock, pause)
			pause *= 2
		}
		wiretest.Armed(t, s.Clock, pause)
		refusals := func(p *peer) { p.say(greeting); _, _, _ = p.next(); p.say("-ERR 'Authorization Violation'") }
		s.play("a:1", refusals)
		s.play("b:1", refusals)
		wiretest.Due(t, s.Clock, pause)
		before := len(s.Asked())
		for _, pause := range []time.Duration{time.Second, 2 * time.Second, 4 * time.Second} {
			wiretest.Due(t, s.Clock, pause)
		}
		st.Await(t, "refused", func(s messaging.State) bool { return wiretest.Refused(s.Err, messaging.ReasonSignIn) })
		if n := len(s.Asked()) - before; n < 3 || n > 4 {
			t.Errorf("the client went to %d servers in 3 tries after a refused sign-in, want one each", n)
		}
		s.play("a:1", func(p *peer) { p.welcome(); p.serve(p.confirm) })
		s.play("b:1", func(p *peer) { p.welcome(); p.serve(p.confirm) })
		st.Connected(t)
		all := st.All()
		if len(all) != 3 || !wiretest.Of(all[0].Err, resilience.KindConnect) || !wiretest.Refused(all[1].Err, messaging.ReasonSignIn) || !all[2].Connected {
			t.Errorf("the client told %v, want each change once", all)
		}
	})
}

// A closed client has left its server, tries nothing more and keeps no timer.
func TestClose(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		s := newStage(t)
		a := s.station("a:1", true)
		c, st := open(t, s.Producer("a:1"))
		st.Connected(t)
		c.Close(t.Context())
		wiretest.Soon(t, a.left, "an end of the connection")
		if n := s.Clock.Pending(); n != 0 {
			t.Errorf("%d timers stay", n)
		}
		s.Clock.Pass(time.Hour)
		if n := len(s.Asked()); n != 1 {
			t.Errorf("the client connected %d times", n)
		}
		if all := st.All(); len(all) != 1 {
			t.Errorf("the client told %v, want nothing of its own end", all)
		}
	})
}

// The end of its time closes a client even while a server reads nothing of what
// it sends.
func TestCloseWhileTheServerReadsNothing(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		s := newStage(t)
		begun := make(chan struct{})
		s.play("a:1", func(p *peer) {
			p.welcome()
			_, _ = p.from.Peek(1)
			close(begun)
			<-t.Context().Done()
		})
		c, st := open(t, s.Producer("a:1"))
		st.Connected(t)
		m := order("1")
		m.Value = bytes.Repeat([]byte("x"), 1<<20-100)
		released := make(chan struct{})
		ended := make(chan error, 1)
		go func() {
			_, err := c.Publish(t.Context(), m, func() { close(released) })
			ended <- err
		}()
		wiretest.Soon(t, begun, "a message")
		c.Close(wiretest.Canceled())
		select {
		case <-released:
		default:
			t.Error("Close returned before the message was released")
		}
		if err := <-ended; err == nil {
			t.Error("Publish succeeded without a confirmation")
		}
	})
}

// The number of goroutines of a client is the one that its documentation has,
// and none outlives it.
func TestGoroutines(t *testing.T) {
	for acks, want := range map[v1alpha1.MessagingAcks]int{v1alpha1.MessagingAcksAll: 6, v1alpha1.MessagingAcksNone: 5} {
		t.Run(string(acks), func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				s := newStage(t)
				s.play("a:1", func(p *peer) {
					p.say(greeting)
					p.serve(p.confirm)
				})
				p := s.Producer("a:1")
				p.Acks = acks
				var c messaging.Publisher
				var st *wiretest.States
				wiretest.Labeled(t, func() { c, st = open(t, p) })
				st.Connected(t)
				if err := wiretest.Publish(t, c, order("1")); err != nil {
					t.Errorf("Publish = %v", err)
				}
				wiretest.Goroutines(t, want)
				c.Close(t.Context())
				wiretest.Goroutines(t, 0)
			})
		})
	}
}

// What a broker sends is bounded, whatever the library would keep.
func TestAServerThatSendsTooMuch(t *testing.T) {
	for name, tc := range map[string]struct {
		says string
		want error
	}{
		"a line without an end": {"INFO " + strings.Repeat("x", longestLine), errLine},
		"a large message":       {"MSG x 1 " + strconv.Itoa(largestReply+1) + "\r\n", nil},
		"a message of no size":  {"MSG x 1 -1\r\n", errProtocol},
		"another protocol":      {"SSH-2.0-OpenSSH\r\n", errProtocol},
	} {
		t.Run(name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				s := newStage(t)
				s.play("a:1", func(p *peer) {
					p.welcome()
					go func() { _, _ = io.Copy(io.Discard, p.from) }()
					_, _ = io.WriteString(p.conn, tc.says)
					<-t.Context().Done()
				})
				_, st := open(t, s.Producer("a:1"))
				if got := st.Away(t); got.Kind != resilience.KindReset || tc.want != nil && !errors.Is(got, tc.want) {
					t.Errorf("state = %v, want a connection that ended for %v", got, tc.want)
				}
				if all := st.All(); !all[0].Connected {
					t.Errorf("the client told %v, want that it was connected", all)
				}
			})
		})
	}
}
