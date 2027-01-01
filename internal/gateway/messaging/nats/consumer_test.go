// Copyright 2027 Revington
// SPDX-License-Identifier: Apache-2.0

package nats

import (
	"context"
	"fmt"
	"slices"
	"strconv"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"github.com/ravindu-rev/ruralz/internal/gateway/ingress"
	"github.com/ravindu-rev/ruralz/internal/gateway/ingress/ingresstest"
	"github.com/ravindu-rev/ruralz/internal/gateway/messaging"
	"github.com/ravindu-rev/ruralz/internal/gateway/messaging/messagingtest"
	"github.com/ravindu-rev/ruralz/internal/gateway/messaging/wire"
	"github.com/ravindu-rev/ruralz/internal/gateway/messaging/wire/wiretest"
	"github.com/ravindu-rev/ruralz/internal/gateway/upstream/resilience"
	"github.com/ravindu-rev/ruralz/internal/goroutine/goroutinetest"
)

// A Node asks for as many messages as Work can begin with at once, in one request
// at a time: what the server gives out never waits at the Node.
func TestTheNodeAsksForWhatWorkCanDo(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		j := newJet(t, "a:1")
		j.probes = true
		b := j.bench("a:1")
		b.Subscription.MaxInFlight, b.Subscription.MaxValueBytes, b.Subscription.MaxHeaderBytes = 3, 1000, 100
		room := int64(1000 + 100 + envelope)
		r := ingresstest.Read(t, b)
		// The answer to the first request says at once whether the Node may have
		// messages.
		first := j.next()
		if want := (pull{Batch: 3, MaxBytes: 3 * room, NoWait: true}); first.pull != want {
			t.Errorf("the Node asks for %+v first, want %+v", first.pull, want)
		}
		if got := r.States(); len(got) != 0 {
			t.Errorf("the source said %v before the server answered", got)
		}
		first.status("404 No Messages")
		r.Connected(t)
		all := j.next()
		if want := (pull{Batch: 3, MaxBytes: 3 * room, Expires: 30 * time.Second}); all.pull != want {
			t.Errorf("the Node asks for %+v, want %+v", all.pull, want)
		}
		all.give(1, "1")
		items := r.Some(t, 1)
		j.silent("while the request is open for two more")
		all.give(2, "2")
		all.give(3, "3")
		items = append(items, r.Some(t, 2)...)
		j.silent("while Work can begin with none")
		items[0].End(true)
		j.word(1, "+ACK").confirm()
		one := j.next()
		if want := (pull{Batch: 1, MaxBytes: room, Expires: 30 * time.Second}); one.pull != want {
			t.Errorf("the Node asks for %+v, want %+v", one.pull, want)
		}
		// Two more places get free while the request is open for one.
		items[1].End(true)
		items[2].End(true)
		j.confirmed(2, 3)
		j.silent("while the request is open")
		one.give(4, "4")
		if two := j.next(); two.Batch != 2 {
			t.Errorf("the Node asks for %+v, want 2 messages", two.pull)
		}
		r.Next(t).End(true)
	})
}

// The first request can bring messages at once.
func TestTheFirstRequestBringsMessages(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		j := newJet(t, "a:1")
		j.probes = true
		b := j.bench("a:1")
		b.Subscription.MaxInFlight = 3
		r := ingresstest.Read(t, b)
		first := j.next()
		first.give(1, "1")
		r.Connected(t)
		r.Next(t).End(true)
		j.word(1, "+ACK").confirm()
		j.silent("while the request is open for two more")
		first.status("408 Request Timeout")
		if got := j.next(); got.Batch != 3 || got.NoWait {
			t.Errorf("the Node asks for %+v, want 3 messages when there are some", got.pull)
		}
	})
}

// A durable consumer that is paused, or has as many messages without an
// acknowledgment as it may have, answers the first request with nothing.
func TestTheFirstRequestHasNoAnswer(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		j := newJet(t, "a:1")
		j.probes = true
		r := ingresstest.Read(t, j.bench("a:1"))
		h := j.host()
		first := j.next()
		j.armed(10 * time.Second)
		j.st.Clock.Pass(10*time.Second - 1)
		if got := r.States(); len(got) != 0 {
			t.Errorf("the source said %v before its time", got)
		}
		j.due(1)
		r.Connected(t)
		<-h.left
		if got := j.next(); got.NoWait || got.reply == first.reply {
			t.Errorf("the Node asks for %+v at %s, want a request that waits", got.pull, got.reply)
		}
	})
}

// A message that is larger than what the Node asks for comes alone, and one more
// only when Work has returned it.
func TestALargeMessage(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		j := newJet(t, "a:1")
		b := j.bench("a:1")
		b.Subscription.MaxInFlight, b.Subscription.MaxValueBytes, b.Subscription.MaxHeaderBytes = 4, 1000, 0
		room := int64(1000 + envelope)
		large := strings.Repeat("large", int(room))
		r := ingresstest.Read(t, b)
		r.Connected(t)
		j.next().give(1, "before")
		j.open.status("409 Message Size Exceeds MaxBytes")
		if want := (pull{Batch: 1, Expires: lasts}); j.next().pull != want {
			t.Errorf("the Node asks for %+v, want %+v", j.open.pull, want)
		}
		j.open.give(2, large)
		items := both(t, r)
		if string(items[1].Value) != large {
			t.Errorf("Work got a value of %d bytes", len(items[1].Value))
		}
		// Small ones go on beside it, in the places that are free.
		if want := (pull{Batch: 2, MaxBytes: 2 * room, Expires: lasts}); j.next().pull != want {
			t.Errorf("the Node asks for %+v, want %+v", j.open.pull, want)
		}
		j.open.give(3, "beside")
		items = append(items, r.Next(t))
		j.open.status("409 Message Size Exceeds MaxBytes")
		j.silent("though Work has a large message")
		// Another Node may have taken the next one meanwhile.
		j.due(time.Second)
		if want := (pull{Batch: 1, MaxBytes: room, Expires: lasts}); j.next().pull != want {
			t.Errorf("the Node asks for %+v, want %+v", j.open.pull, want)
		}
		j.open.status("409 Message Size Exceeds MaxBytes")
		j.silent("though Work has a large message")
		items[1].End(true)
		j.word(2, "+ACK").confirm()
		if want := (pull{Batch: 1, Expires: lasts}); j.next().pull != want {
			t.Errorf("the Node asks for %+v, want %+v", j.open.pull, want)
		}
		j.open.give(4, large)
		r.Next(t).End(true)
		j.word(4, "+ACK").confirm()
		items[0].End(true)
		items[2].End(true)
		j.confirmed(1, 3)
	})
}

// A message that takes the room of several takes their places as well.
func TestAMessageWithTheRoomOfThree(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		j := newJet(t, "a:1")
		b := j.bench("a:1")
		b.Subscription.MaxInFlight, b.Subscription.MaxValueBytes, b.Subscription.MaxHeaderBytes = 4, 1000, 0
		room := 1000 + envelope
		r := ingresstest.Read(t, b)
		r.Connected(t)
		j.next().give(1, strings.Repeat("x", 2*room+1))
		i := r.Next(t)
		j.open.status("408 Request Timeout")
		if got := j.next(); got.Batch != 1 || got.MaxBytes != int64(room) {
			t.Errorf("the Node asks for %+v, want the one that there is room for", got.pull)
		}
		i.End(true)
		j.word(1, "+ACK").confirm()
	})
}

// A durable consumer can bound what one request asks for.
func TestTheLimitsOfTheConsumer(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		j := newJet(t, "a:1")
		j.probes = true
		j.config = strings.Replace(fitting, "{", `{"max_batch":2,"max_expires":1000000000,"max_bytes":4096,`, 1)
		b := j.bench("a:1")
		b.Subscription.MaxInFlight = 10
		r := ingresstest.Read(t, b)
		if want := (pull{Batch: 2, MaxBytes: 4096, NoWait: true}); j.next().pull != want {
			t.Errorf("the Node asks for %+v first, want %+v", j.open.pull, want)
		}
		j.open.status("409 Message Size Exceeds MaxBytes")
		r.Connected(t)
		if want := (pull{Batch: 1, Expires: time.Second}); j.next().pull != want {
			t.Errorf("the Node asks for %+v, want %+v", j.open.pull, want)
		}
		j.open.give(1, "1")
		if want := (pull{Batch: 2, MaxBytes: 4096, Expires: time.Second}); j.next().pull != want {
			t.Errorf("the Node asks for %+v, want %+v", j.open.pull, want)
		}
		r.Next(t).End(true)
	})
}

// A request whose end never comes is lost: its server is gone, or the durable
// consumer has another leader that knows nothing of it.
func TestARequestThatIsLost(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		j := newJet(t, "a:1")
		b := j.bench("a:1")
		b.Subscription.MaxInFlight = 2
		r := ingresstest.Read(t, b)
		r.Connected(t)
		h := j.host()
		lost := j.next()
		for range 2 {
			h.beat() // The server answers the pings meanwhile.
		}
		j.st.Clock.Pass(10*time.Second - 1)
		j.silent("though the request is not lost yet")
		j.due(1)
		<-h.left
		again := j.next()
		if again.reply == lost.reply || again.Batch != 2 {
			t.Errorf("the Node asks for %+v at %s, want the same once more", again.pull, again.reply)
		}
		again.give(1, "1")
		r.Next(t).End(true)
		j.word(1, "+ACK").confirm()
		if got := r.States(); len(got) != 1 {
			t.Errorf("the source said %v, want that it is connected", got)
		}
	})
}

// A server that ends a request before its time is not asked again at once.
func TestAnEndBeforeItsTime(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		j := newJet(t, "a:1")
		r := ingresstest.Read(t, j.bench("a:1"))
		r.Connected(t)
		j.next().status("408 Request Timeout")
		j.silent("just after the last request has ended")
		j.due(time.Second)
		// Later it is, as after the end of its time.
		j.next()
		j.due(14 * time.Second)
		j.st.Clock.Pass(time.Second)
		j.open.status("408 Request Timeout")
		j.next()
	})
}

// What ends a request and passes by itself is no news. The Node looks at the
// durable consumer again and goes on.
func TestTheServerEndsARequest(t *testing.T) {
	for _, status := range []string{
		"409 Leadership Change", "409 Server Shutdown", "409 Consumer is push based", "409 Exceeded MaxRequestBatch of 1", "503",
	} {
		t.Run(status, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				j := newJet(t, "a:1")
				r := ingresstest.Read(t, j.bench("a:1"))
				r.Connected(t)
				j.next().status(status)
				j.silent("just after the last request has failed")
				j.due(250 * time.Millisecond)
				j.next().give(1, "1")
				r.Next(t).End(true)
				j.word(1, "+ACK").confirm()
				if got := r.States(); len(got) != 1 {
					t.Errorf("the source said %v, want that it is connected", got)
				}
			})
		})
	}
}

// What an operator has to do something about is news, and passes once that is
// done.
func TestTheServerRefusesARequest(t *testing.T) {
	for status, want := range map[string]messaging.Reason{
		"409 Exceeded MaxWaiting": messaging.ReasonQuota,
		"400 Bad Request":         messaging.ReasonConsumer,
		"423 Nats-Wrong-Pin-Id":   messaging.ReasonConsumer,
	} {
		t.Run(status, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				j := newJet(t, "a:1")
				j.probes = true
				b := j.bench("a:1")
				b.Subscription.MaxInFlight = 2
				r := ingresstest.Read(t, b)
				// Before it was ever connected, the source says so once, however often it
				// tries.
				for _, pause := range []time.Duration{time.Second, 2 * time.Second, 4 * time.Second} {
					j.next().status(status)
					if why := r.Away(t); !wiretest.Refused(why, want) {
						t.Fatalf("state = %v, want %v", why, want)
					}
					j.due(pause)
				}
				if got := r.States(); len(got) != 1 {
					t.Errorf("the source said %v, want the reason once", got)
				}
				j.next().status("404 No Messages")
				r.Connected(t)
				// While Work has a message the connection lasts, for the sake of it.
				j.next().give(1, "1")
				i := r.Next(t)
				j.open.status(status)
				if why := r.Away(t); !wiretest.Refused(why, want) {
					t.Fatalf("state = %v, want %v", why, want)
				}
				i.End(true)
				j.word(1, "+ACK").confirm()
				j.due(time.Second)
				j.next().status("404 No Messages")
				r.Connected(t)
				if n := len(j.hosts); n != 4 {
					t.Errorf("the Node has connected %d times, want once more after each refusal without a message", n)
				}
			})
		})
	}
}

// Trouble that should pass by itself and does not is news after the
// connectTimeout.
func TestTroubleThatDoesNotPass(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		j := newJet(t, "a:1")
		r := ingresstest.Read(t, j.bench("a:1"))
		r.Connected(t)
		j.set(func() { j.info = func(*host, string) {} })
		j.next().status("409 Leadership Change")
		j.due(250 * time.Millisecond)
		j.armed(10 * time.Second)
		j.st.Clock.Pass(10*time.Second - 1)
		if got := r.States(); len(got) != 1 {
			t.Errorf("the source said %v before its time", got)
		}
		j.due(1)
		if why := r.Away(t); why.Kind != resilience.KindTimeout {
			t.Errorf("state = %v, want a timeout", why)
		}
		j.set(func() { j.info = nil })
		j.back(r)
		if n := len(j.hosts); n != 2 {
			t.Errorf("the Node has connected %d times, want once more", n)
		}
	})
}

// A server can say at any time that the user may not do something, such as after
// its operator took a permission away.
func TestAPermissionThatIsTakenAway(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		j := newJet(t, "a:1")
		r := ingresstest.Read(t, j.bench("a:1"))
		r.Connected(t)
		j.next()
		j.host().say(`-ERR 'Permissions Violation for Publish to "$JS.ACK.ORDERS.billing.1.1.1.1.0"'`)
		if why := r.Away(t); !wiretest.Refused(why, messaging.ReasonNotReadable) || !strings.Contains(why.Error(), "$JS.ACK.ORDERS.billing") {
			t.Errorf("state = %v, want that the Node may not read", why)
		}
		j.back(r)
		j.host().say(`-ERR 'Permissions Violation for Subscription to "_INBOX.ruralz.X.*"'`)
		if why := r.Away(t); !wiretest.Refused(why, messaging.ReasonSignIn) {
			t.Errorf("state = %v, want a refused sign-in", why)
		}
	})
}

// both returns the next two messages that Work gets, in their order.
func both(t *testing.T, r *ingresstest.Reader) []*ingresstest.Item {
	t.Helper()
	items := r.Some(t, 2)
	slices.SortFunc(items, func(a, b *ingresstest.Item) int { return strings.Compare(a.Position, b.Position) })
	return items
}

// A source that is paused asks for nothing. What is on its way all the same goes
// back at once, and the source goes on with the last message that is paused.
func TestAPauseTakesTheRequestBack(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		j := newJet(t, "a:1")
		b := j.bench("a:1")
		b.Subscription.MaxInFlight = 4
		r := ingresstest.Read(t, b)
		r.Connected(t)
		h := j.host()
		j.next().give(1, "1")
		j.open.give(2, "2")
		items := both(t, r)
		h.hold()
		before := j.open
		items[0].Pause(true)
		<-h.left
		before.give(3, "3")
		j.word(3, "-NAK").confirm()
		h.release()
		r.None(t, "while the source is paused")
		j.silent("while the source is paused")
		// Two are paused at once.
		items[1].Pause(true)
		items[0].Pause(false)
		j.silent("while another message is paused")
		items[1].End(true)
		j.word(2, "+ACK").confirm()
		if after := j.next(); after.reply == before.reply || after.Batch != 3 {
			t.Errorf("the Node asks for %+v at %s, want the three places in a request of its own", after.pull, after.reply)
		}
		items[0].End(true)
		j.word(1, "+ACK").confirm()
		if got := r.States(); len(got) != 1 {
			t.Errorf("the source said %v, want that it is connected", got)
		}
	})
}

// The library takes each PONG for the answer to its own ping. While the one to a
// ping of the Node is out, no subscription ends: messages on their way would be
// lost to an AckWait.
func TestAPauseWaitsForThePong(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		j := newJet(t, "a:1")
		b := j.bench("a:1")
		b.Subscription.MaxInFlight = 2
		r := ingresstest.Read(t, b)
		r.Connected(t)
		h := j.host()
		j.next().give(1, "1")
		i := r.Next(t)
		j.due(10 * time.Second)
		j.word(1, "+WPI").confirm()
		h.hold()
		j.due(wire.Silence - 10*time.Second)
		h.until("a ping", func() bool { return h.owed == 1 })
		i.Pause(true)
		select {
		case <-h.left:
			t.Error("the subscription ends while a PONG is out")
		case <-time.After(30 * time.Millisecond):
		}
		h.pong()
		<-h.left
		j.open.give(2, "2")
		j.word(2, "-NAK").confirm()
	})
}

// A source that closes gives back what is on its way, and waits until the server
// has heard all of it.
func TestCloseWaitsForTheServer(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		j := newJet(t, "a:1")
		b := j.bench("a:1")
		b.Subscription.MaxInFlight = 4
		r := ingresstest.Read(t, b)
		r.Connected(t)
		h := j.host()
		j.next().give(1, "1")
		j.open.give(2, "2")
		items := both(t, r)
		h.hold()
		closed := r.Closing(t.Context())
		<-h.left
		j.open.give(3, "3")
		j.word(3, "-NAK").confirm()
		for _, i := range items {
			<-i.Stop
		}
		items[0].End(true)
		confirmed := j.word(1, "+ACK")
		items[1].End(false)
		j.word(2, "-NAK").confirm()
		confirmed.confirm()
		still(t, closed, "the last message may be on its way")
		h.release()
		wiretest.Soon(t, closed, "the end of Close")
		if got := r.States(); len(got) != 1 {
			t.Errorf("the source said %v, want nothing of its end", got)
		}
	})
}

// still fails the test if closed is.
func still(t *testing.T, closed <-chan struct{}, why string) {
	t.Helper()
	select {
	case <-closed:
		t.Fatalf("Close has returned though %s", why)
	case <-time.After(30 * time.Millisecond):
	}
}

// Close waits for a server that answers nothing for as long as it may.
func TestCloseGivesTheServerItsTime(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		j := newJet(t, "a:1")
		r := ingresstest.Read(t, j.bench("a:1"))
		r.Connected(t)
		j.next().give(1, "1")
		i := r.Next(t)
		closed := r.Closing(t.Context())
		<-i.Stop
		i.End(true)
		j.word(1, "+ACK")
		j.armed(ingress.LeaveTime)
		j.st.Clock.Pass(ingress.LeaveTime - 1)
		still(t, closed, "the server may still answer")
		j.due(1)
		wiretest.Soon(t, closed, "the end of Close")
	})
}

// What is done while there is no connection is confirmed over another one, also
// when the source closes meanwhile.
func TestCloseConfirmsOverAnotherConnection(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		j := newJet(t, "a:1")
		r := ingresstest.Read(t, j.bench("a:1"))
		r.Connected(t)
		j.next().give(1, "1")
		i := r.Next(t)
		j.st.Leave()
		_ = r.Away(t)
		closed := r.Closing(t.Context())
		<-i.Stop
		i.End(true)
		j.due(250 * time.Millisecond)
		j.word(1, "+ACK").confirm()
		wiretest.Soon(t, closed, "the end of Close")
		j.silent("of a source that closes")
		if got := r.States(); len(got) != 2 {
			t.Errorf("the source said %v, want nothing of the last connection", got)
		}
	})
}

// A source that closes has nothing to wait for while there is no connection and
// nothing to say, whatever keeps it from one.
func TestCloseBeforeTheFirstConnection(t *testing.T) {
	for name, play := range map[string]func(j *jet){
		"no server":              func(j *jet) { j.st.play("a:1", nil) },
		"a server without words": func(j *jet) { j.st.play("a:1", func(p *peer) { _, _, _ = p.next() }) },
		"no answer of JetStream": func(j *jet) { j.info = func(*host, string) {} },
	} {
		t.Run(name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				j := newJet(t, "a:1")
				play(j)
				r := ingresstest.Read(t, j.bench("a:1"))
				for len(j.st.Asked()) == 0 {
					time.Sleep(time.Millisecond)
				}
				closed := r.Closing(t.Context())
				if name == "a server without words" {
					// The exchange with it may last until the end of LeaveTime.
					j.due(ingress.LeaveTime)
				}
				wiretest.Soon(t, closed, "the end of Close")
			})
		})
	}
}

// A panic at a message ends no Node, neither one of Work nor one of what reads the
// connection. It costs the connection, and a message that Work has goes back over the next
// one. The source tells of the panic once, and nobody gets its value, which may be a part
// of the message.
func TestAPanicAtAMessage(t *testing.T) {
	for name, tc := range map[string]struct {
		spoil func(s *ingress.Subscription)
		// back says that Work had the message.
		back bool
	}{
		"as it comes": {func(s *ingress.Subscription) { messagingtest.Spoil(&s.Connection) }, false},
		"in Work": {func(s *ingress.Subscription) {
			work := s.Work
			s.Work = func(ctx context.Context, d *ingress.Delivery) bool {
				if string(d.Value) == goroutinetest.Value {
					goroutinetest.Panic()
				}
				return work(ctx, d)
			}
		}, true},
	} {
		t.Run(name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				j := newJet(t, "a:1")
				b := j.bench("a:1")
				panics := messagingtest.Hear(&b.Subscription.Connection)
				b.Open = func(s ingress.Subscription) (ingress.Consumer, error) {
					tc.spoil(&s)
					return OpenConsumer(s)
				}
				r := ingresstest.Read(t, b)
				r.Connected(t)
				j.next().give(1, goroutinetest.Value)
				if why := r.Away(t); why.Kind != resilience.KindReset {
					t.Errorf("state = %v, want a reset", why)
				}
				j.due(250 * time.Millisecond)
				if tc.back {
					j.word(1, "-NAK").confirm()
				}
				r.Connected(t)
				j.next().give(2, "2")
				r.Next(t).End(true)
				j.confirmed(2)
				wiretest.Soon(t, r.Closing(t.Context()), "the end of Close")
				panics.Once(t, r.States())
			})
		})
	}
}

// No message is larger than a server of NATS can be told to take, and none has more
// headers than its stream takes.
func TestAMessageThatNoServerTakes(t *testing.T) {
	for name, line := range map[string]string{
		"a larger one":      "MSG x 1 " + strconv.Itoa(largestMessage+1),
		"with more headers": fmt.Sprintf("HMSG x 1 %d %d", largestHeaders+1, largestHeaders+1),
	} {
		t.Run(name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				j := newJet(t, "a:1")
				r := ingresstest.Read(t, j.bench("a:1"))
				r.Connected(t)
				j.host().say(line)
				if why := r.Away(t); why.Kind != resilience.KindReset {
					t.Errorf("state = %v, want a connection that ended", why)
				}
			})
		})
	}
}

// A client has the goroutines that its documentation counts.
func TestConsumerGoroutines(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		j := newJet(t, "a:1")
		var r *ingresstest.Reader
		wiretest.Labeled(t, func() { r = ingresstest.Read(t, j.bench("a:1")) })
		r.Connected(t)
		j.next()
		wiretest.Goroutines(t, 5)
		j.open.give(1, "1")
		i := r.Next(t)
		wiretest.Goroutines(t, 6)
		i.End(true)
		j.word(1, "+ACK").confirm()
		wiretest.Goroutines(t, 5)
		wiretest.Soon(t, r.Closing(t.Context()), "the end of Close")
		wiretest.Goroutines(t, 0)
	})
}
