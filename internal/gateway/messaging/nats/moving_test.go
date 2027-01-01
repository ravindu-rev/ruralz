// Copyright 2027 Revington
// SPDX-License-Identifier: Apache-2.0

package nats

import (
	"context"
	"net"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/ravindu-rev/ruralz/internal/gateway/ingress/ingresstest"
	"github.com/ravindu-rev/ruralz/internal/gateway/messaging/messagingtest"
	"github.com/ravindu-rev/ruralz/internal/gateway/messaging/wire/wiretest"
	"github.com/ravindu-rev/ruralz/internal/gateway/upstream/resilience"
	"github.com/ravindu-rev/ruralz/internal/goroutine/goroutinetest"
)

// twoServers returns a consumer at the first of two servers, which has one of
// three places taken.
func twoServers(t *testing.T) (j *jet, r *ingresstest.Reader, first *host, i *ingresstest.Item) {
	t.Helper()
	j = newJet(t, "a:1")
	b := j.bench("a:1")
	b.Subscription.MaxInFlight = 3
	r = ingresstest.Read(t, b)
	r.Connected(t)
	first = j.host()
	j.next().give(1, "1")
	return j, r, first, r.Next(t)
}

// The source goes to another server before one that shuts down ends its
// connection. What Work has is confirmed there, what is on its way comes still,
// and nobody hears of it.
func TestASourceWhoseServerShutsDown(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		j, r, first, one := twoServers(t)
		answer := make(chan func(), 1)
		j.set(func() {
			j.info = func(h *host, line string) {
				answer <- func() { h.reply(line, `{"created":"2027-01-01T00:00:00Z","config":`+fitting+`}`) }
			}
		})
		j.st.play("b:1", j.play)
		first.hold()
		old := j.open
		first.say(leaving)
		second := j.host()
		<-first.left
		old.give(2, "2")
		two := r.Next(t)
		select {
		case <-first.gone:
			t.Fatal("the source left a server that may still have messages for it")
		case <-time.After(30 * time.Millisecond):
		}
		first.release()
		<-first.gone
		wiretest.Soon(t, answer, "a question to the other server")()
		if j.words("+WPI", 1, 2) != second {
			t.Error("the Node renews the messages at the server that is gone")
		}
		if got := j.next(); got.host != second || got.Batch != 1 {
			t.Errorf("the Node asks for %+v, want the place that is free of the other server", got.pull)
		}
		one.End(true)
		two.End(true)
		if j.words("+ACK", 1, 2) != second {
			t.Error("the Node confirms the messages to the server that is gone")
		}
		if got := r.States(); len(got) != 1 {
			t.Errorf("the source said %v, want that it was connected all the time", got)
		}
	})
}

// What comes over the old connection once the source asks over the other one may
// be beyond what Work can begin with, and goes back.
func TestTooManyMessagesOfTwoServers(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		j, _, first, _ := twoServers(t)
		j.st.play("b:1", j.play)
		first.hold()
		old := j.open
		first.say(leaving)
		second := j.host()
		j.words("+WPI", 1)
		if got := j.next(); got.host != second || got.Batch != 2 {
			t.Errorf("the Node asks for %+v, want two messages of the other server", got.pull)
		}
		old.give(2, "2")
		j.word(2, "-NAK").confirm()
	})
}

// While no other server is there, the source stays with the one that shuts down.
func TestASourceWhoseServerShutsDownAlone(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		j, r, first, one := twoServers(t)
		j.st.play("a:1", nil)
		first.say(leaving)
		for _, d := range []time.Duration{250 * time.Millisecond, 500 * time.Millisecond, time.Second} {
			j.due(d)
		}
		j.armed(2 * time.Second)
		if got, want := j.st.Asked(), []string{"a:1", "b:1", "a:1", "b:1", "a:1"}; len(got) != 9 || !slices.Equal(got[:5], want) {
			t.Errorf("the source went to %v, want all servers at once and each time that it is due", got)
		}
		j.open.give(2, "2")
		r.Next(t).End(true)
		j.confirmed(2)
		if got := r.States(); len(got) != 1 {
			t.Errorf("the source said %v, want that it is connected", got)
		}
		// The server closes the connection before there is another one.
		j.st.Leave()
		if why := r.Away(t); why.Kind != resilience.KindReset {
			t.Errorf("state = %v, want a reset", why)
		}
		j.st.play("b:1", j.play)
		j.back(r)
		j.words("+WPI", 1)
		one.End(true)
		j.confirmed(1)
	})
}

// A panic on the way to another server ends that try alone. The source stays with the one
// that shuts down, so that its state says nothing of the panic, and tells of it all the same.
func TestAPanicOnTheWayToAnotherServer(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		j := newJet(t, "a:1")
		b := j.bench("a:1")
		panics := messagingtest.Hear(&b.Subscription.Connection)
		dial := b.Subscription.Dial
		var panicked atomic.Bool
		b.Subscription.Dial = func(ctx context.Context, network, address string) (net.Conn, error) {
			if address == "b:1" && panicked.CompareAndSwap(false, true) {
				goroutinetest.Panic()
			}
			return dial(ctx, network, address)
		}
		r := ingresstest.Read(t, b)
		r.Connected(t)
		first := j.host()
		j.next().give(1, "1")
		r.Next(t).End(true)
		j.confirmed(1)
		j.next()
		j.st.play("a:1", nil)
		j.st.play("b:1", j.play)
		first.say(leaving)
		j.due(250 * time.Millisecond)
		second := j.host()
		<-first.gone
		j.next().give(2, "2")
		r.Next(t).End(true)
		if j.words("+ACK", 2) != second {
			t.Error("the Node confirms the message to the server that is gone")
		}
		states := r.States()
		if len(states) != 1 {
			t.Errorf("the source said %v, want that it was connected all the time", states)
		}
		panics.Once(t, states)
	})
}

// Two servers can shut down one after the other.
func TestTwoServersShutDown(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		j, r, first, _ := twoServers(t)
		first.hold() // It never lets the Node go.
		j.st.play("a:1", nil)
		j.st.play("b:1", j.play)
		first.say(leaving)
		second := j.host()
		j.next()
		j.st.play("b:1", nil)
		j.st.play("c:1", j.play)
		second.hold()
		second.say(strings.Replace(leaving, "b:1", "c:1", 1))
		third := j.host()
		if got := j.next(); got.host != third {
			t.Error("the Node asks another server than the last one")
		}
		<-first.gone // The Node keeps two connections at most.
		j.due(10 * time.Second)
		<-second.gone // It waits for the last message no longer than for a connection.
		if got := r.States(); len(got) != 1 {
			t.Errorf("the source said %v, want that it was connected all the time", got)
		}
	})
}

// A source can close while it is on its way to another server.
func TestCloseWhileAServerShutsDown(t *testing.T) {
	for name, play := range map[string]func(j *jet) func(p *peer){
		"before the other one answers": func(*jet) func(p *peer) {
			return func(p *peer) { p.say(greeting); _, _, _ = p.next(); _, _, _ = p.next() }
		},
		"after that": func(j *jet) func(p *peer) { return j.play },
	} {
		t.Run(name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				j, r, first, one := twoServers(t)
				one.End(true)
				j.confirmed(1)
				j.st.play("b:1", play(j))
				first.say(leaving)
				for len(j.st.Asked()) < 2 {
					time.Sleep(time.Millisecond)
				}
				wiretest.Soon(t, r.Closing(t.Context()), "the end of Close")
				<-first.gone
			})
		})
	}
}

// While a server shuts down the source has two connections, and one more
// goroutine while it opens the second one.
func TestConsumerGoroutinesWhileAServerShutsDown(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		j := newJet(t, "a:1")
		var r *ingresstest.Reader
		wiretest.Labeled(t, func() { r = ingresstest.Read(t, j.bench("a:1")) })
		r.Connected(t)
		first := j.host()
		j.next()
		j.st.play("b:1", j.play)
		first.hold()
		first.say(leaving)
		j.host()
		j.next()
		// The library has one more, which waits for the last message.
		wiretest.Goroutines(t, 10)
		first.release()
		wiretest.Goroutines(t, 5)
	})
}
