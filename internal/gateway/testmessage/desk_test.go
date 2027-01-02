// Copyright 2027 Revington
// SPDX-License-Identifier: Apache-2.0

package testmessage

import (
	"bytes"
	"reflect"
	"slices"
	"strconv"
	"testing"
	"testing/synctest"
	"time"

	"github.com/ravindu-rev/ruralz/internal/adminapi"
	"github.com/ravindu-rev/ruralz/internal/errcode"
	"github.com/ravindu-rev/ruralz/internal/gateway/ingress"
	"github.com/ravindu-rev/ruralz/internal/gateway/messaging"
	"github.com/ravindu-rev/ruralz/internal/gateway/snapshot"
	"github.com/ravindu-rev/ruralz/internal/goroutine/goroutinetest"
	"github.com/ravindu-rev/ruralz/pkg/config/v1alpha1"
)

// TestArrival checks what the consumers of each protocol make of a message: what its broker and
// its client would have added, and in which order.
func TestArrival(t *testing.T) {
	later := time.Date(2027, 1, 31, 9, 0, 0, 1_500_000, time.FixedZone("", 3600))
	for _, tt := range []struct {
		name     string
		protocol v1alpha1.UpstreamProtocol
		in       adminapi.TestMessage
		want     ingress.Message
	}{
		{
			"a record of Kafka", kafka,
			adminapi.TestMessage{Topic: "orders", Key: []byte("7"), Headers: []adminapi.TestHeader{{Name: "b", Value: []byte{0xff}}, {Name: "a"}}},
			ingress.Message{
				Topic: "orders", Key: []byte("7"), Headers: []messaging.Header{{Name: "b", Value: "\xff"}, {Name: "a"}},
				Time: epoch().Truncate(time.Millisecond), Position: "orders/0/1",
			},
		},
		{
			"a record with a time", kafka,
			adminapi.TestMessage{Topic: "returns", Value: []byte{}, Time: later},
			ingress.Message{Topic: "returns", Value: []byte{}, Time: time.Date(2027, 1, 31, 8, 0, 0, 1_000_000, time.UTC), Position: "returns/0/1"},
		},
		{
			"a message of JetStream", nats,
			adminapi.TestMessage{Topic: "orders", Value: []byte("v"), Headers: []adminapi.TestHeader{{Name: "b", Value: []byte("2")}, {Name: "a", Value: []byte("1")}, {Name: "b", Value: []byte("1")}}},
			ingress.Message{
				Topic: "orders", Value: []byte("v"), Headers: []messaging.Header{{Name: "a", Value: "1"}, {Name: "b", Value: "2"}, {Name: "b", Value: "1"}},
				Time: epoch(), Position: "SHOP/1",
			},
		},
		{
			"a message of JetStream with a time", nats,
			adminapi.TestMessage{Topic: "orders", Value: []byte{}, Time: later},
			ingress.Message{Topic: "orders", Value: []byte{}, Time: time.Date(2027, 1, 31, 8, 0, 0, 1_500_000, time.UTC), Position: "SHOP/1"},
		},
		{
			"a message of MQTT", mqtt,
			adminapi.TestMessage{Topic: "orders", Value: []byte("v"), ContentType: "text/csv", Headers: []adminapi.TestHeader{{Name: "b", Value: []byte("2")}, {Name: "a", Value: []byte("1")}}},
			ingress.Message{Topic: "orders", Value: []byte("v"), ContentType: "text/csv", Headers: []messaging.Header{{Name: "b", Value: "2"}, {Name: "a", Value: "1"}}},
		},
	} {
		t.Run(tt.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				src := sourceOf(tt.protocol)
				n := newNode(src)
				r := n.open(t, src, 2)
				n.takes(t, src, &tt.in)
				if got := *r.next(t, 1).Message; !reflect.DeepEqual(got, tt.want) {
					t.Errorf("the consumer hands over %+v, want %+v", got, tt.want)
				}
			})
		})
	}
}

// TestPositions checks that no two messages have the same position, whatever their topics.
func TestPositions(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		src := sourceOf(kafka)
		n := newNode(src)
		r := n.open(t, src, 0)
		for i, want := range []string{"orders/0/1", "returns/0/2", "orders/0/3"} {
			topic, _, _ := bytes.Cut([]byte(want), []byte("/"))
			n.gets(t, src, string(topic), "")
			j := r.next(t, i+1)
			if j.Position != want {
				t.Errorf("the message has the position %q, want %q", j.Position, want)
			}
			j.let(true)
		}
	})
}

// TestOrder checks which messages may be at work beside each other. One that has to wait holds
// up those behind it: of its topic for Kafka, whichever consumer is free, and of its source for
// the others.
func TestOrder(t *testing.T) {
	other := *sourceOf(nats)
	other.Name = "others"
	for _, tt := range []struct {
		name     string
		protocol v1alpha1.UpstreamProtocol
		// most is how many messages a consumer has at a time, and consumers how many there are.
		most, consumers int
		want            []string
	}{
		{"Kafka", kafka, 0, 1, []string{"orders 1", "returns 1", "other 1"}},
		{"Kafka with two consumers", kafka, 0, 2, []string{"orders 1", "returns 1", "other 1"}},
		{"JetStream, one at a time", nats, 1, 1, []string{"orders 1", "other 1"}},
		{"JetStream, two at a time", nats, 2, 1, []string{"orders 1", "orders 2", "other 1"}},
		{"JetStream with two consumers", nats, 1, 2, []string{"orders 1", "orders 2", "other 1"}},
		{"MQTT, three at a time", mqtt, 3, 1, []string{"orders 1", "orders 2", "returns 1", "other 1"}},
	} {
		t.Run(tt.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				src := sourceOf(tt.protocol)
				n := newNode(src, &other)
				var readers []*reader
				for range tt.consumers {
					readers = append(readers, n.open(t, src, tt.most))
				}
				readers = append(readers, n.open(t, &other, 1))
				for _, m := range [][2]string{{"orders", "orders 1"}, {"orders", "orders 2"}, {"returns", "returns 1"}, {"returns", "returns 2"}} {
					n.gets(t, src, m[0], m[1])
				}
				n.gets(t, &other, "orders", "other 1")
				var got []string
				for _, r := range readers {
					got = append(got, r.had()...)
				}
				slices.Sort(tt.want)
				if slices.Sort(got); !slices.Equal(got, tt.want) {
					t.Errorf("at work are %q, want %q", got, tt.want)
				}
			})
		})
	}
}

// TestOneLargeMessage checks that of the messages which are larger than a request may be one is
// at work at a time, and that it holds up those behind the next one.
func TestOneLargeMessage(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		src := sourceOf(mqtt)
		n := newNode(src)
		r := n.open(t, src, 4)
		fits := make([]byte, envelope-len("orders"))
		for _, size := range []int{len(fits), len(fits) + 1, len(fits), len(fits) + 1, 1} {
			n.takes(t, src, &adminapi.TestMessage{Topic: "orders", Value: make([]byte, size)})
		}
		r.next(t, 3)
		r.mu.Lock()
		large := r.jobs[slices.IndexFunc(r.jobs, func(j *job) bool { return len(j.Value) > len(fits) })]
		r.mu.Unlock()
		large.let(true)
		r.next(t, 5)
	})
}

// TestNewestConsumer checks that a message goes to the newest consumer of its source, so that
// during a Hot Reload the one that is about to close gets none that the next one can take.
func TestNewestConsumer(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		src := sourceOf(nats)
		n := newNode(src)
		older, newer := n.open(t, src, 4), n.open(t, src, 1)
		for _, value := range []string{"1", "2"} {
			n.gets(t, src, "orders", value)
		}
		if got, beside := newer.had(), older.had(); !slices.Equal(got, []string{"1"}) || !slices.Equal(beside, []string{"2"}) {
			t.Errorf("the newest consumer has %q and the one before it %q, want the first message and the one that it has no room for", got, beside)
		}
	})
}

// TestGivenBack checks where a message goes that Work gives back: to another consumer at once,
// and to the same one after a rest, in which it holds up nobody.
func TestGivenBack(t *testing.T) {
	t.Run("to another consumer", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			src := sourceOf(nats)
			n := newNode(src)
			older, newer := n.open(t, src, 1), n.open(t, src, 1)
			n.gets(t, src, "orders", "1")
			newer.next(t, 1).let(false)
			older.next(t, 1)
			newer.next(t, 1)
		})
	})
	t.Run("to the same one", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			src := sourceOf(nats)
			n := newNode(src)
			r := n.open(t, src, 1)
			a := n.gets(t, src, "orders", "1")
			first := r.next(t, 1)
			first.let(false)
			n.gets(t, src, "orders", "2")
			r.next(t, 2).let(true)
			n.clk.Advance(rest - 1)
			r.next(t, 2)
			n.clk.Advance(1)
			again := r.next(t, 3)
			if again.Message != first.Message {
				t.Errorf("the consumer gets %+v, want the message that it has given back", *again.Message)
			}
			a.says(t)
			again.let(true)
			a.says(t, adminapi.TestOutcome{Result: adminapi.TestDone})
		})
	})
	t.Run("to the next one of a source that changes", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			src := sourceOf(kafka)
			n := newNode(src)
			r := n.open(t, src, 0)
			n.gets(t, src, "orders", "1")
			n.gets(t, src, "orders", "2")
			j := r.next(t, 1)
			closed := make(chan struct{})
			go func() { defer close(closed); r.Close(t.Context()) }()
			synctest.Wait()
			if !j.stopped() || j.ctx.Err() != nil {
				t.Errorf("Stop is closed: %t, and the context has ended: %v, want that Work has time to end", j.stopped(), j.ctx.Err())
			}
			j.let(false)
			<-closed
			next := n.open(t, src, 0)
			if got := next.had(); !slices.Equal(got, []string{"1"}) {
				t.Errorf("the next consumer has %q, want the first message again", got)
			}
		})
	})
}

// TestBack checks when a message comes to its end without a source that is done with it: no
// source of the active Revision reads it, the Node drains, or nobody waits for it any more. One
// that is at work has its time but for the last of these.
func TestBack(t *testing.T) {
	src := sourceOf(nats)
	changed := func(change func(src *snapshot.EventSource)) []*snapshot.EventSource {
		next := *src
		change(&next)
		return []*snapshot.EventSource{&next}
	}
	for _, tt := range []struct {
		name string
		ends func(n *node, a *answer)
		// stays says that the message goes on, and cut that Work is cut off at once.
		stays, cut bool
	}{
		{"the Revision has no source", func(n *node, _ *answer) { n.activate() }, false, false},
		{"the source reads another topic", func(n *node, _ *answer) {
			n.activate(changed(func(s *snapshot.EventSource) { s.Topics = []string{"returns"} })...)
		}, false, false},
		{"the source has another protocol", func(n *node, _ *answer) { n.activate(changed(func(s *snapshot.EventSource) { s.Protocol = mqtt })...) }, false, false},
		{"the source reads the topic still", func(n *node, _ *answer) {
			n.activate(changed(func(s *snapshot.EventSource) { s.Topics, s.Group = []string{"*"}, "other" })...)
		}, true, false},
		{"the Node drains", func(n *node, _ *answer) { n.desk.Drain() }, false, false},
		{"nobody waits", func(_ *node, a *answer) { a.gone() }, false, true},
	} {
		end := []adminapi.TestOutcome{{Result: adminapi.TestBack}}
		if tt.stays {
			end = nil
		}
		t.Run(tt.name+" for a message that waits", func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				n := newNode(src)
				a := n.gets(t, src, "orders", "1")
				a.says(t)
				tt.ends(n, a)
				a.says(t, end...)
			})
		})
		t.Run(tt.name+" for one that is at work", func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				n := newNode(src)
				r := n.open(t, src, 1)
				a := n.gets(t, src, "orders", "1")
				j := r.next(t, 1)
				j.Tell(ingress.Progress{Attempts: 2, Last: ingress.Ending{Status: 503, Code: "RZ-UP-004"}})
				a.says(t, adminapi.TestOutcome{Attempts: 2, Status: 503, Code: "RZ-UP-004"})
				tt.ends(n, a)
				synctest.Wait()
				if j.stopped() != tt.cut || (j.ctx.Err() != nil) != tt.cut {
					t.Errorf("Stop is closed: %t, and the context has ended: %v, want both %t", j.stopped(), j.ctx.Err(), tt.cut)
				}
				if !tt.cut {
					a.says(t)
					j.let(false)
				}
				if !tt.stays {
					end = []adminapi.TestOutcome{{Attempts: 2, Status: 503, Code: "RZ-UP-004", Result: adminapi.TestBack}}
				}
				a.says(t, end...)
			})
		})
		if tt.cut {
			continue
		}
		t.Run(tt.name+" for one that succeeds", func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				n := newNode(src)
				r := n.open(t, src, 1)
				a := n.gets(t, src, "orders", "1")
				j := r.next(t, 1)
				tt.ends(n, a)
				j.Tell(ingress.Progress{Attempts: 1, Last: ingress.Ending{Status: 200}, Outcome: ingress.Done})
				j.let(true)
				a.says(t, adminapi.TestOutcome{Attempts: 1, Status: 200, Result: adminapi.TestDone})
			})
		})
	}
}

// TestNoMessageAfterADrain checks that a message which comes during a Drain goes to nobody.
func TestNoMessageAfterADrain(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		src := sourceOf(mqtt)
		n := newNode(src)
		r := n.open(t, src, 1)
		n.desk.Drain()
		n.gets(t, src, "orders", "1").says(t, adminapi.TestOutcome{Result: adminapi.TestBack})
		if got := r.had(); len(got) != 0 {
			t.Errorf("Work has %q", got)
		}
	})
}

// TestSays checks what the Desk says of a message as Work goes on with it: each time that it has
// to wait, and its end once Work has returned.
func TestSays(t *testing.T) {
	failed := ingress.Ending{Status: 503, Code: "RZ-UP-004"}
	refused := errcode.Errorf("RZ-UP-012", "messages wait")
	letter := &ingress.Taken{Upstream: "parked", Protocol: nats, Message: &messaging.Message{Topic: "parked.orders"}}
	for _, tt := range []struct {
		name string
		tell []ingress.Progress
		take *ingress.Taken
		done bool
		want []adminapi.TestOutcome
	}{
		{
			"attempts and a success",
			[]ingress.Progress{
				{Attempts: 1, Last: failed}, {Attempts: 2, Last: ingress.Ending{Status: 500}}, {Attempts: 3, Last: ingress.Ending{Status: 200}, Outcome: ingress.Done},
			},
			nil, true,
			[]adminapi.TestOutcome{{Attempts: 1, Status: 503, Code: "RZ-UP-004"}, {Attempts: 2, Status: 500}, {Attempts: 3, Status: 200, Result: adminapi.TestDone}},
		},
		{
			"a hold",
			[]ingress.Progress{{Held: true, Last: ingress.Ending{Status: 429, Code: "RZ-RL-002"}}, {Attempts: 1, Last: ingress.Ending{Status: 204}, Outcome: ingress.Done}},
			nil, true,
			[]adminapi.TestOutcome{{Status: 429, Code: "RZ-RL-002", Held: true}, {Attempts: 1, Status: 204, Result: adminapi.TestDone}},
		},
		{
			"a dead letter that is held first",
			[]ingress.Progress{
				{Attempts: 5, Last: failed, Held: true, Letter: &ingress.LetterEnding{Result: ingress.LetterHeld, Err: refused}},
				{Attempts: 5, Last: failed, Outcome: ingress.DeadLettered},
			},
			letter, true,
			[]adminapi.TestOutcome{
				{Attempts: 5, Status: 503, Code: "RZ-UP-004", Held: true, LetterCode: "RZ-UP-012"},
				{Attempts: 5, Status: 503, Code: "RZ-UP-004", Result: adminapi.TestDeadLetter, DeadLetter: &adminapi.TestLetter{Upstream: "parked", Topic: "parked.orders", Value: []byte{}}},
			},
		},
		{
			"a message that is skipped",
			[]ingress.Progress{{Attempts: 1, Last: ingress.Ending{Status: 400}, Outcome: ingress.Skipped}},
			nil, true,
			[]adminapi.TestOutcome{{Attempts: 1, Status: 400, Result: adminapi.TestSkip}},
		},
		{
			"a pause",
			[]ingress.Progress{{Attempts: 1, Last: ingress.Ending{Status: 404, Code: "RZ-RT-001"}, Outcome: ingress.Paused}},
			nil, false,
			[]adminapi.TestOutcome{{Attempts: 1, Status: 404, Code: "RZ-RT-001", Result: adminapi.TestPause}},
		},
		{
			"a pause at a message that becomes no dead letter",
			[]ingress.Progress{{
				Attempts: 5, Last: failed, Outcome: ingress.Paused,
				Letter: &ingress.LetterEnding{Result: ingress.LetterRefused, Err: errcode.Errorf("RZ-UP-011", "no"), Detail: "messaging.topicExpression failed"},
			}},
			nil, false,
			[]adminapi.TestOutcome{{
				Attempts: 5, Status: 503, Code: "RZ-UP-004", Result: adminapi.TestPause, LetterCode: "RZ-UP-011", LetterDetail: "messaging.topicExpression failed",
			}},
		},
		{"Work that says nothing", nil, nil, true, []adminapi.TestOutcome{{Result: adminapi.TestDone}}},
	} {
		t.Run(tt.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				src := sourceOf(kafka)
				n := newNode(src)
				r := n.open(t, src, 0)
				a := n.gets(t, src, "orders", "1")
				j := r.next(t, 1)
				if tt.take != nil {
					j.Take(tt.take)
				}
				for i, p := range tt.tell {
					j.Tell(p)
					if p.Outcome == 0 {
						a.says(t, tt.want[i])
					}
				}
				a.says(t)
				if paused := tt.want[len(tt.want)-1].Result == adminapi.TestPause; j.stopped() != paused || j.ctx.Err() != nil {
					t.Errorf("Stop is closed: %t, want %t, and the context has ended: %v", j.stopped(), paused, j.ctx.Err())
				}
				j.let(tt.done)
				a.says(t, tt.want[len(tt.want)-1])
			})
		})
	}
}

// TestSaysTheNewest checks that somebody who reads slowly hears of the newest state alone.
func TestSaysTheNewest(t *testing.T) {
	src := sourceOf(kafka)
	n := newNode(src)
	m := newMessage(src, &adminapi.TestMessage{Topic: "orders"})
	n.desk.put(m)
	for i := range 3 {
		n.desk.tell(m, &ingress.Progress{Attempts: i + 1})
	}
	if o, _ := n.desk.look(m); o == nil || o.Attempts != 3 {
		t.Errorf("the Desk says %+v, want the third attempt", o)
	}
	if o, _ := n.desk.look(m); o != nil {
		t.Errorf("the Desk says %+v again", o)
	}
}

// TestPanicOfWork checks that a panic ends the work on one message alone: the message comes
// again, whatever Work has said of it, and the consumer goes on.
func TestPanicOfWork(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		src := sourceOf(nats)
		n := newNode(src)
		r := n.open(t, src, 1)
		a := n.gets(t, src, "orders", "1")
		r.next(t, 1).ends(func() bool {
			r.jobs[0].Take(&ingress.Taken{Protocol: kafka, Message: &messaging.Message{}})
			r.jobs[0].Tell(ingress.Progress{Attempts: 1, Outcome: ingress.DeadLettered})
			goroutinetest.Panic()
			return true
		})
		if got := r.faults.Load(); got != 1 {
			t.Errorf("the consumer tells of %d panics, want one", got)
		}
		a.says(t)
		n.clk.Advance(rest)
		j := r.next(t, 2)
		j.Tell(ingress.Progress{Attempts: 1, Last: ingress.Ending{Status: 200}, Outcome: ingress.Done})
		j.let(true)
		a.says(t, adminapi.TestOutcome{Attempts: 1, Status: 200, Result: adminapi.TestDone})
	})
}

// TestLetterOf checks the form in which a dead letter goes into the answer: as the clients of
// each protocol would send it.
func TestLetterOf(t *testing.T) {
	headers := []messaging.Header{{Name: "b", Value: "\xff"}, {Name: "a", Value: ""}}
	shown := []adminapi.TestHeader{{Name: "b", Value: []byte{0xff}}, {Name: "a", Value: []byte{}}}
	with := func(name, value string) []adminapi.TestHeader {
		return append(slices.Clone(shown), adminapi.TestHeader{Name: name, Value: []byte(value)})
	}
	for _, tt := range []struct {
		name     string
		protocol v1alpha1.UpstreamProtocol
		letter   messaging.Message
		want     adminapi.TestLetter
	}{
		{
			"to Kafka", kafka,
			messaging.Message{Topic: "t", Key: []byte("k"), Value: []byte("v"), Headers: headers, ID: "orders/0/7"},
			adminapi.TestLetter{Upstream: "parked", Topic: "t", Key: []byte("k"), Value: []byte("v"), Headers: with("ruralz-message-id", "orders/0/7")},
		},
		{"to Kafka without a value", kafka, messaging.Message{Topic: "t", Null: true}, adminapi.TestLetter{Upstream: "parked", Topic: "t"}},
		{"to Kafka with an empty one", kafka, messaging.Message{Topic: "t"}, adminapi.TestLetter{Upstream: "parked", Topic: "t", Value: []byte{}}},
		{"to NATS without a value", nats, messaging.Message{Topic: "t", Null: true}, adminapi.TestLetter{Upstream: "parked", Topic: "t", Value: []byte{}}},
		{
			"to NATS", nats,
			messaging.Message{Topic: "t", Value: []byte("v"), Headers: headers, ID: "7"},
			adminapi.TestLetter{Upstream: "parked", Topic: "t", Value: []byte("v"), Headers: with("Nats-Msg-Id", "7")},
		},
		{
			"to MQTT", mqtt,
			messaging.Message{Topic: "t", Value: []byte("v"), Headers: headers, ID: "7"},
			adminapi.TestLetter{Upstream: "parked", Topic: "t", Value: []byte("v"), Headers: with("ruralz-message-id", "7")},
		},
		{"without an ID", mqtt, messaging.Message{Topic: "t", Value: []byte("v"), Headers: headers}, adminapi.TestLetter{Upstream: "parked", Topic: "t", Value: []byte("v"), Headers: shown}},
	} {
		t.Run(tt.name, func(t *testing.T) {
			if got := letterOf(&ingress.Taken{Upstream: "parked", Protocol: tt.protocol, Message: &tt.letter}); !reflect.DeepEqual(*got, tt.want) {
				t.Errorf("letterOf = %+v, want %+v", *got, tt.want)
			}
		})
	}
}

// TestOpenRefuses checks that no consumer opens which could take no message.
func TestOpenRefuses(t *testing.T) {
	n := newNode()
	for protocol, want := range map[v1alpha1.UpstreamProtocol]bool{kafka: true, nats: false, mqtt: false} {
		c, err := n.desk.Open(protocol)(ingress.Subscription{})
		if (err == nil) != want {
			t.Errorf("%s: Open without maxInFlight = %v, want that it opens: %t", protocol, err, want)
		}
		if c != nil {
			c.Close(t.Context())
		}
	}
}

// TestStateOfAConsumer checks that a consumer is connected before Open returns, and says
// nothing else of its state.
func TestStateOfAConsumer(t *testing.T) {
	var states []messaging.State
	c, err := newNode().desk.Open(mqtt)(ingress.Subscription{
		Connection: messaging.Connection{OnState: func(s messaging.State) { states = append(states, s) }}, MaxInFlight: 1,
	})
	if err != nil {
		t.Fatal(err)
	}
	c.Close(t.Context())
	if want := []messaging.State{{Connected: true}}; !slices.Equal(states, want) {
		t.Errorf("the consumer says %+v, want %+v", states, want)
	}
}

// TestCloseForgetsTheConsumer checks that a Desk has nothing left of a consumer that is closed.
func TestCloseForgetsTheConsumer(t *testing.T) {
	n := newNode()
	for i := range 3 {
		c, err := n.desk.Open(kafka)(ingress.Subscription{Source: strconv.Itoa(i)})
		if err != nil {
			t.Fatal(err)
		}
		c.Close(t.Context())
	}
	if len(n.desk.consumers) != 0 {
		t.Errorf("the Desk has %d consumers that are closed", len(n.desk.consumers))
	}
}
