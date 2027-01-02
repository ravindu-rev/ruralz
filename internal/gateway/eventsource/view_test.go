// Copyright 2027 Revington
// SPDX-License-Identifier: Apache-2.0

package eventsource

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/ravindu-rev/ruralz/internal/adminapi"
	"github.com/ravindu-rev/ruralz/internal/errcode"
	"github.com/ravindu-rev/ruralz/internal/gateway/body"
	"github.com/ravindu-rev/ruralz/internal/gateway/ingress"
	"github.com/ravindu-rev/ruralz/internal/gateway/ingress/ingresstest"
	"github.com/ravindu-rev/ruralz/internal/gateway/messaging"
	"github.com/ravindu-rev/ruralz/internal/gateway/snapshot"
	"github.com/ravindu-rev/ruralz/internal/gateway/upstream/resilience"
)

// viewOf returns what the view has of sources, as the body of /debug/event-sources.
func viewOf(t *testing.T, sources ...adminapi.EventSourceInfo) string {
	t.Helper()
	b, err := json.Marshal(adminapi.EventSources{EventSources: append([]adminapi.EventSourceInfo{}, sources...)})
	if err != nil {
		t.Fatal(err)
	}
	return string(b)
}

// view returns the body of /debug/event-sources.
func (r *rig) view() string {
	r.t.Helper()
	return viewOf(r.t, r.engine.View().EventSources...)
}

// shows waits until the view has these sources and nothing else.
func (r *rig) shows(sources ...adminapi.EventSourceInfo) {
	r.t.Helper()
	r.showsAfter(0, sources...)
}

// showsAfter is shows, while time goes on in these steps.
func (r *rig) showsAfter(step time.Duration, sources ...adminapi.EventSourceInfo) {
	r.t.Helper()
	want, got := viewOf(r.t, sources...), ""
	for over := time.After(patience); ; {
		if got = r.view(); got == want {
			return
		}
		select {
		case <-over:
			r.t.Fatalf("the view is\n%s\nwant\n%s", got, want)
		case <-time.After(time.Millisecond):
			r.clk.Advance(step)
		}
	}
}

// at returns the time d after the rig began, as a view has it.
func at(d time.Duration) *string { return stamp(time.Date(2027, 1, 1, 0, 0, 0, 0, time.UTC).Add(d)) }

// part returns what a view has of a partition of the topic of a rig in which nothing is in
// the way.
func part(number int32, next, end int64) adminapi.PartitionInfo {
	return adminapi.PartitionInfo{Topic: text(topic), Partition: &number, NextOffset: offset(next), EndOffset: offset(end)}
}

// reading returns what a view has of the source while it takes messages and has none, from
// the start of the rig on.
func (r *rig) reading() adminapi.EventSourceInfo {
	s := adminapi.EventSourceInfo{
		Name: orders, Upstream: "events", Protocol: string(r.source.Protocol), Group: r.source.Group, Reading: true, Since: at(0), Lag: new(int64),
		Held: []adminapi.HeldInfo{}, Partitions: []adminapi.PartitionInfo{{}},
	}
	switch r.kind {
	case ingresstest.Kafka:
		s.Partitions = []adminapi.PartitionInfo{part(0, 0, 0), part(1, 0, 0)}
	case ingresstest.MQTT:
		s.Lag = nil
	case ingresstest.JetStream:
	}
	return s
}

// has returns s with n messages at work, the first in partition 0 of a Kafka and the second in
// partition 1, and nothing else at its broker.
func (r *rig) has(s adminapi.EventSourceInfo, n int64) adminapi.EventSourceInfo {
	s.AtWork = n
	if s.Lag != nil {
		s.Lag = &n
	}
	if r.kind == ingresstest.Kafka {
		s.Partitions = []adminapi.PartitionInfo{part(0, 0, min(n, 1)), part(1, 0, max(n-1, 0))}
	}
	return s
}

// stands returns s standing still at its first message for why.
func (r *rig) stands(s adminapi.EventSourceInfo, why adminapi.StoppedInfo) adminapi.EventSourceInfo {
	switch r.kind {
	case ingresstest.Kafka:
		why.Position = text(topic + "/0/0")
	case ingresstest.JetStream:
		why.Position = text("events/1")
	case ingresstest.MQTT:
	}
	s.Partitions = slices.Clone(s.Partitions)
	s.Partitions[0].Topic, s.Partitions[0].Stopped = text(topic), &why
	return s
}

// ended returns the status of an attempt as a view has it.
func ended(status int) *int { return &status }

// TestViewOfASource checks what the view has of a source that is not there yet, whose broker
// is away, whose sign-in is refused and that takes messages: whether it reads, since when,
// and why not, in the words that never vary.
func TestViewOfASource(t *testing.T) {
	eachKind(t, func(t *testing.T, kind ingresstest.Kind) {
		r := newRig(t, kind, nil)
		if got := r.view(); got != `{"eventSources":[]}` {
			t.Errorf("the view is %s before the first Revision", got)
		}
		r.broker.Stop(nil)
		r.activate(nil)
		down := r.reading()
		down.Reading, down.ErrorKind, down.Lag = false, text("connect"), nil
		if kind == ingresstest.Kafka {
			// The group has given it none yet.
			down.Partitions = []adminapi.PartitionInfo{}
		}
		r.shows(down)
		r.clk.Advance(time.Minute)
		r.broker.Stop(signInRefused())
		down.ErrorKind, down.Reason = text("refused"), text("the broker refused the sign-in of the Node")
		r.shows(down)
		r.broker.Start()
		up := r.reading()
		up.Since = at(time.Minute)
		r.shows(up)
		r.clk.Advance(time.Minute)
		r.broker.Stop(nil)
		down.Since, down.ErrorKind, down.Reason = at(2*time.Minute), text("connect"), nil
		if kind == ingresstest.Kafka {
			down.Partitions = []adminapi.PartitionInfo{part(0, 0, -1), part(1, 0, -1)}
		}
		r.shows(down)
		r.broker.Start()
		up.Since = at(2 * time.Minute)
		r.shows(up)
	})
}

// TestViewOfHeldMessages checks that the view counts the messages at work, and those among
// them that wait, by the code of what each waits for.
func TestViewOfHeldMessages(t *testing.T) {
	eachKind(t, func(t *testing.T, kind ingresstest.Kind) {
		r := run(t, kind, func(src *snapshot.EventSource) {
			if kind != ingresstest.Kafka {
				src.MaxInFlight = 2
			}
		})
		r.answer(func(a *ingress.Arrival) ingress.Ending {
			if string(a.Value) == "b" {
				return ingress.Ending{Status: 503, Code: "RZ-UP-004"}
			}
			return full()
		})
		r.sendTo(0, "a")
		r.sendTo(1, "b")
		s := r.has(r.reading(), 2)
		s.Held = []adminapi.HeldInfo{{Code: text("RZ-RT-005"), Messages: 1}, {Code: text("RZ-UP-004"), Messages: 1}}
		r.shows(s)
		r.answer(func(*ingress.Arrival) ingress.Ending { return full() })
		s.Held = []adminapi.HeldInfo{{Code: text("RZ-RT-005"), Messages: 2}}
		r.showsAfter(time.Second, s)
		ends := r.block()
		s.Held = []adminapi.HeldInfo{{Code: text("RZ-RT-005"), Messages: 1}}
		go func() { ends <- broken() }()
		r.showsAfter(time.Second, s)
		r.answer(func(*ingress.Arrival) ingress.Ending { return ok() })
		close(ends)
		s = r.reading()
		if kind == ingresstest.Kafka {
			s.Partitions = []adminapi.PartitionInfo{part(0, 1, 1), part(1, 1, 1)}
		}
		r.showsAfter(time.Second, s)
	})
}

// TestViewOfAHold checks the code of a message that waits for anything beside an attempt.
func TestViewOfAHold(t *testing.T) {
	for _, tc := range []struct {
		name  string
		code  string
		kinds []ingresstest.Kind
		hold  func(t *testing.T, kind ingresstest.Kind) *rig
	}{
		{"room for its bytes", "RZ-RT-004", []ingresstest.Kind{ingresstest.JetStream, ingresstest.MQTT}, func(t *testing.T, kind ingresstest.Kind) *rig {
			r, _ := tight(t, kind, 8*body.Increment, nil)
			return r
		}},
		{"room for its dead letter", "RZ-RT-004", []ingresstest.Kind{ingresstest.Kafka}, func(t *testing.T, kind ingresstest.Kind) *rig {
			r, _ := tight(t, kind, 64<<20, onPoison(deadLetter, 1))
			r.script(refused())
			return r
		}},
		{"the Upstream of its dead letter", "RZ-UP-012", nil, func(t *testing.T, kind ingresstest.Kind) *rig {
			r := run(t, kind, onPoison(deadLetter, 1))
			r.script(refused())
			r.letters.answer(func(*ingress.Letter) ingress.LetterEnding {
				return letterEnding(ingress.LetterHeld, errcode.Wrap("RZ-UP-012", errQuota))
			})
			return r
		}},
		{"an Upstream of its dead letter that gives no code", "", nil, func(t *testing.T, kind ingresstest.Kind) *rig {
			r := run(t, kind, onPoison(deadLetter, 1))
			r.script(refused())
			r.letters.answer(func(*ingress.Letter) ingress.LetterEnding { return letterEnding(ingress.LetterHeld, errQuota) })
			return r
		}},
		{"a fault of the Node to end", "RZ-RT-025", nil, func(t *testing.T, kind ingresstest.Kind) *rig {
			r := run(t, kind, nil)
			r.script(broken())
			r.draw.faults.Store(1)
			return r
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			eachKind(t, func(t *testing.T, kind ingresstest.Kind) {
				if len(tc.kinds) > 0 && !slices.Contains(tc.kinds, kind) {
					t.Skip("a source of this kind does not wait for that here")
				}
				r := tc.hold(t, kind)
				r.send("a")
				s := r.has(r.reading(), 1)
				s.Held = []adminapi.HeldInfo{{Code: text(tc.code), Messages: 1}}
				r.shows(s)
			})
		})
	}
}

// TestViewOfAPause checks what the view has of a source that is paused at a poison message:
// since when, which one, and its last attempt, until it succeeds.
func TestViewOfAPause(t *testing.T) {
	eachKind(t, func(t *testing.T, kind ingresstest.Kind) {
		r := run(t, kind, onPoison(pauseAt, 2))
		last := ingress.Ending{Status: 502, Code: "RZ-UP-011", Answer: 500, Reached: true}
		r.script(broken(), last, refused(), full(), ok())
		r.send("a")
		r.due(time.Second)
		s := r.has(r.reading(), 1)
		s.Paused = 1
		poison := adminapi.StoppedInfo{Since: at(time.Second), Cause: adminapi.StoppedPoison, Code: text("RZ-UP-011"), Status: ended(502), Attempts: 2}
		r.shows(r.stands(s, poison))
		r.due(pausedFor)
		poison.Code, poison.Status, poison.Attempts = nil, ended(422), 3
		r.shows(r.stands(s, poison))
		// A hold is no attempt, and no end of the pause.
		r.due(pausedFor)
		s.Held = []adminapi.HeldInfo{{Code: text("RZ-RT-005"), Messages: 1}}
		r.shows(r.stands(s, poison))
		r.due(250 * time.Millisecond)
		s = r.reading()
		if kind == ingresstest.Kafka {
			s.Partitions[0] = part(0, 1, 1)
		}
		r.shows(s)
	})
}

// TestViewOfTwoPauses checks that a source of JetStream or MQTT which is paused at several
// messages shows the oldest one, and how many there are.
func TestViewOfTwoPauses(t *testing.T) {
	eachQueue(t, func(t *testing.T, kind ingresstest.Kind) {
		r := run(t, kind, func(src *snapshot.EventSource) { src.MaxInFlight = 2 })
		ends := map[string]chan ingress.Ending{"a": make(chan ingress.Ending), "b": make(chan ingress.Ending)}
		r.answerWith(func(ctx context.Context, a *ingress.Arrival) ingress.Ending {
			select {
			case e := <-ends[string(a.Value)]:
				return e
			case <-ctx.Done():
				return ingress.Ending{}
			}
		})
		r.send("a")
		r.send("b")
		r.runner.Await(t, 2)
		s := r.has(r.reading(), 2)
		oldest := adminapi.StoppedInfo{Since: at(0), Cause: adminapi.StoppedPoison, Status: ended(422), Attempts: 1}
		ends["a"] <- refused()
		s.Paused = 1
		r.shows(r.stands(s, oldest))
		r.clk.Advance(time.Second)
		ends["b"] <- refused()
		s.Paused = 2
		r.shows(r.stands(s, oldest))
		r.activate(nil)
		ends["a"] <- ok()
		s = r.has(r.reading(), 1)
		s.Paused = 1
		s = r.stands(s, adminapi.StoppedInfo{Since: at(time.Second), Cause: adminapi.StoppedPoison, Status: ended(422), Attempts: 1})
		if kind == ingresstest.JetStream {
			s.Partitions[0].Stopped.Position = text("events/2")
		}
		r.shows(s)
		ends["b"] <- ok()
		r.shows(r.reading())
	})
}

// TestViewOfARefusedLetter checks why a source stands still at a message whose dead letter
// nobody can take, by what refused that.
func TestViewOfARefusedLetter(t *testing.T) {
	const size, expression = "the message is larger than the broker takes", "messaging.key: the expression fails for this request"
	for _, tc := range []struct {
		name         string
		code         string
		end          ingress.LetterEnding
		kind, reason string
	}{
		{"by its broker", "RZ-UP-013", ingress.LetterEnding{Kind: resilience.KindRefused, Detail: size}, "refused", size},
		{"for its size", "RZ-RT-003", ingress.LetterEnding{}, "", "the dead letter is larger than messaging.maxValueBytes of its Upstream"},
		{"for an expression", "RZ-RT-015", ingress.LetterEnding{Detail: expression}, "", expression},
		{"for a fault", "RZ-RT-025", ingress.LetterEnding{}, "", "the Node has a fault"},
		{"for anything else", "", ingress.LetterEnding{}, "", "the dead letter cannot be published"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			eachKind(t, func(t *testing.T, kind ingresstest.Kind) {
				r := run(t, kind, onPoison(deadLetter, 1))
				r.script(tooLarge())
				end := tc.end
				end.Result, end.Upstream, end.Err = ingress.LetterRefused, "rejected", errors.New("20000000 bytes")
				if tc.code != "" {
					end.Err = errcode.Wrap(tc.code, end.Err)
				}
				r.letters.answer(func(*ingress.Letter) ingress.LetterEnding { return end })
				r.send("a")
				s := r.has(r.reading(), 1)
				s.Paused = 1
				r.shows(r.stands(s, adminapi.StoppedInfo{
					Since: at(0), Cause: adminapi.StoppedDeadLetter, ErrorKind: text(tc.kind), Reason: text(tc.reason), Code: text("RZ-RT-003"), Status: ended(413), Attempts: 1,
				}))
			})
		})
	}
}

// TestViewOfAFaultOfAMessage checks that a source of Kafka shows the partition that a fault of
// the Node leaves standing at a message, until another consumer gets it. The other brokers
// take the message back.
func TestViewOfAFaultOfAMessage(t *testing.T) {
	r := run(t, ingresstest.Kafka, nil)
	r.script(broken(), ok())
	r.draw.faults.Store(2)
	r.send("a")
	r.shows(r.stands(r.has(r.reading(), 1), adminapi.StoppedInfo{Since: at(0), Cause: adminapi.StoppedFault, Code: text("RZ-RT-025"), Attempts: 1}))
	r.broker.Move(0)
	s := r.reading()
	s.Partitions[0] = part(0, 1, 1)
	r.shows(s)
}

// TestViewOfPartitions checks the partitions of a source of Kafka: those that stand still
// first, each by topic and number, with null for what nobody knows, and why one stands still:
// the message at which the source is paused goes before what its consumer says.
func TestViewOfPartitions(t *testing.T) {
	r, p := puppeteer(t, ingresstest.Kafka)
	r.activate(onPoison(pauseAt, 1))
	c := p.await(1)
	c.takes()
	start := r.clk.Now()
	batch, lost := messaging.Refused(messaging.ReasonBatch, errors.New("20000000 bytes")), &messaging.Error{Kind: resilience.KindConnect, Err: errors.New("refused")}
	c.has(
		ingress.Partition{Topic: "b", Number: 0, Next: 3, End: 9, Offset: -1},
		ingress.Partition{Topic: "a", Number: 2, Next: -1, End: -1, Offset: -1},
		ingress.Partition{Topic: "a", Number: 10, Next: 5, End: 8, Stopped: batch, Since: start.Add(time.Second), Offset: 6},
		ingress.Partition{Topic: "a", Number: 9, Next: 4, End: 8, Stopped: lost, Since: start.Add(2 * time.Second), Offset: -1},
		ingress.Partition{Topic: "b", Number: 1, Next: 7, End: 9, Stopped: lost, Since: start.Add(3 * time.Second), Offset: 8},
	)
	r.script(refused())
	// The last one is of a partition that the consumer knows nothing of any more.
	var ends []chan struct{}
	for _, m := range []ingress.Message{{Topic: "b", Position: "b/1/7"}, {Topic: "c", Position: "c/4/2"}} {
		stop, ended := make(chan struct{}), make(chan struct{})
		go func() {
			defer close(ended)
			c.Work(context.Background(), &ingress.Delivery{Message: &m, Stop: stop, Pause: func(bool) {}})
		}()
		t.Cleanup(func() { close(stop); <-ended })
		ends = append(ends, ended)
	}
	named := func(topic string, number int32, next, end int64, why *adminapi.StoppedInfo) adminapi.PartitionInfo {
		return adminapi.PartitionInfo{Topic: &topic, Partition: &number, NextOffset: offset(next), EndOffset: offset(end), Stopped: why}
	}
	poison := func(position string) *adminapi.StoppedInfo {
		return &adminapi.StoppedInfo{Since: at(0), Cause: adminapi.StoppedPoison, Position: &position, Status: ended(422), Attempts: 1}
	}
	s := r.reading()
	s.Lag, s.AtWork, s.Paused = nil, 2, 2
	s.Partitions = []adminapi.PartitionInfo{
		named("a", 9, 4, 8, &adminapi.StoppedInfo{Since: at(2 * time.Second), Cause: adminapi.StoppedUnreadable, ErrorKind: text("connect")}),
		named("a", 10, 5, 8, &adminapi.StoppedInfo{
			Since: at(time.Second), Cause: adminapi.StoppedUnreadable, ErrorKind: text("refused"), Reason: text("a batch of records does not fit maxFetchBytes"),
			Position: text("a/10/6"),
		}),
		named("b", 1, 7, 9, poison("b/1/7")),
		named("c", 4, -1, -1, poison("c/4/2")),
		named("a", 2, -1, -1, nil),
		named("b", 0, 3, 9, nil),
	}
	r.shows(s)
	if len(ends) != 2 {
		t.Fatal("the messages have ended")
	}
}

// TestViewOfManyPartitions checks that the view has 1,000 partitions of a source at most,
// those that stand still among them, and says how many it leaves out.
func TestViewOfManyPartitions(t *testing.T) {
	r, p := puppeteer(t, ingresstest.Kafka)
	r.activate(nil)
	c := p.await(1)
	c.takes()
	var parts []ingress.Partition
	for n := range int32(1234) {
		x := ingress.Partition{Topic: "a", Number: n, Next: 1, End: 1, Offset: -1}
		if n == 700 || n == 1233 {
			x.Stopped = messaging.Refused(messaging.ReasonDamaged, nil)
		}
		parts = append(parts, x)
	}
	for _, n := range []int{1000, 1001, 1234} {
		c.has(parts[len(parts)-n:]...)
		got := r.engine.View().EventSources[0]
		var numbers []int32
		for _, x := range got.Partitions {
			numbers = append(numbers, *x.Partition)
		}
		if len(numbers) != 1000 || got.PartitionsOmitted != n-1000 {
			t.Fatalf("the view has %d of %d partitions and leaves out %d", len(numbers), n, got.PartitionsOmitted)
		}
		if numbers[0] != 700 || numbers[1] != 1233 || !slices.IsSorted(numbers[2:]) || numbers[2] != int32(1234-n) { //nolint:gosec // G115: these are small.
			t.Errorf("of %d partitions the view begins with %v, want those first that stand still", n, numbers[:3])
		}
	}
}

// TestViewOfTwoConsumers checks a source with a second consumer beside the first one: the
// view says what the one that counts does, and has the partitions of both, each once.
func TestViewOfTwoConsumers(t *testing.T) {
	r, p := puppeteer(t, ingresstest.Kafka)
	p.next(true, nil)
	r.activate(nil)
	first := p.await(1)
	first.takes()
	first.knows(4)
	p0, p1 := ingress.Partition{Topic: topic, Number: 0, Next: 1, End: 5, Offset: -1}, ingress.Partition{Topic: topic, Number: 1, Next: 2, End: 2, Offset: -1}
	first.has(p0, p1)
	r.activate(otherWay(r))
	second := p.await(2)
	second.lost(signInRefused())
	older := p1
	older.Next = 0
	second.has(older, ingress.Partition{Topic: topic, Number: 2, Next: -1, End: -1, Offset: -1})
	lag := int64(4)
	s := r.reading()
	s.Lag, s.Partitions = &lag, []adminapi.PartitionInfo{part(0, 1, 5), part(1, 2, 2), part(2, -1, -1)}
	r.shows(s)
	second.takes()
	r.waitsFor(first)
	s.Lag, s.Partitions = nil, []adminapi.PartitionInfo{part(0, 1, 5), part(1, 0, 2), part(2, -1, -1)}
	r.shows(s)
	close(first.let)
	s.Partitions = s.Partitions[1:]
	r.shows(s)
	close(second.let)
}

// TestViewOfAnEndingSource checks a source that the new Revision leaves out while it has a
// message at work: the view has it until that is done, and says that it is ending.
func TestViewOfAnEndingSource(t *testing.T) {
	eachKind(t, func(t *testing.T, kind ingresstest.Kind) {
		r := run(t, kind, nil)
		ends := r.block()
		r.send("a")
		r.runner.Await(t, 1)
		r.clk.Advance(time.Minute)
		r.publish()
		s := r.reading()
		s.Reading, s.Ending, s.Since, s.Lag, s.AtWork = false, true, at(time.Minute), nil, 1
		if kind == ingresstest.Kafka {
			s.Partitions = []adminapi.PartitionInfo{}
		}
		r.shows(s)
		ends <- ok()
		r.shows()
	})
}

// TestViewInADrain checks that a source ends in a Drain too. The Revision still has it once it
// is gone, and so does the view, with nothing that anybody would know of it.
func TestViewInADrain(t *testing.T) {
	eachKind(t, func(t *testing.T, kind ingresstest.Kind) {
		r := run(t, kind, nil)
		ends := r.block()
		r.send("a")
		r.runner.Await(t, 1)
		r.engine.Drain(r.clk.Now().Add(time.Minute))
		s := r.reading()
		s.Reading, s.Ending, s.Lag, s.AtWork = false, true, nil, 1
		if kind == ingresstest.Kafka {
			s.Partitions = []adminapi.PartitionInfo{}
		}
		r.shows(s)
		ends <- ok()
		s.Since, s.AtWork = nil, 0
		r.shows(s)
	})
}

// TestViewBetweenTwoConsumers checks a source that is to read something else. Until the
// consumer with its old settings has closed, that is what it waits for, then nobody knows
// whether it will read, and what kept it from that before still holds while that is so.
func TestViewBetweenTwoConsumers(t *testing.T) {
	r, p := puppeteer(t, ingresstest.JetStream)
	p.next(true, nil)
	r.activate(nil)
	first := p.await(1)
	first.takes()
	first.knows(4)
	lag := int64(4)
	s := r.reading()
	s.Lag = &lag
	r.shows(s)
	r.clk.Advance(time.Minute)
	r.activate(func(src *snapshot.EventSource) { src.Group = "another" })
	r.waitsFor(first)
	s = r.reading()
	s.Reading, s.Since, s.Lag, s.Reason = false, at(time.Minute), nil, text("what the source read with its old settings has not ended yet")
	r.shows(s)
	r.isDown(false)
	close(first.let)
	second := p.await(2)
	s.Reason = nil
	r.shows(s)
	second.lost(signInRefused())
	s.ErrorKind, s.Reason = text("refused"), text("the broker refused the sign-in of the Node")
	r.shows(s)
	r.activate(otherWay(r))
	third := p.await(3)
	r.shows(s)
	r.clk.Advance(time.Minute)
	third.takes()
	s.Reading, s.Since, s.ErrorKind, s.Reason = true, at(2*time.Minute), nil, nil
	r.shows(s)
	for _, c := range []*puppet{second, third} {
		close(c.let)
	}
}

// TestViewOfAStartThatFails checks why a source does not run whose consumer does not start,
// in the words that the log has too, and that what the log alone has of the cause is not
// there.
func TestViewOfAStartThatFails(t *testing.T) {
	reasons := map[string]string{ //nolint:gosec // G101: the words of the view, no credential.
		"no value of a secret":          "a secret or a certificate of the Upstream has no value that a broker could take",
		"settings that no broker takes": "the source or its Upstream has settings that no broker could take",
		"a fault":                       "the Node has a fault",
	}
	eachKind(t, func(t *testing.T, kind ingresstest.Kind) {
		for name, fail := range starts() {
			t.Run(name, func(t *testing.T) {
				r, p := puppeteer(t, kind)
				ends := fail(r, p)
				r.activate(nil)
				s := r.reading()
				s.Reading, s.Lag, s.Reason = false, nil, text(reasons[name])
				if kind == ingresstest.Kafka {
					s.Partitions = []adminapi.PartitionInfo{}
				}
				r.shows(s)
				lines := r.log.lines(t, msgStops)
				if len(lines) != 1 || cmp.Or(lines[0]["reason"], lines[0]["error"]) != any(reasons[name]) {
					t.Errorf("the log has %v, want the words of the view", lines)
				}
				ends()
				r.activate(nil)
				p.await(1).takes()
				s.Reading, s.Reason = true, nil
				r.shows(s)
			})
		}
	})
}

// TestViewWithoutRoom checks a source of Kafka for whose fetches the Node has no room, and one
// whose protocol it has no client for.
func TestViewWithoutRoom(t *testing.T) {
	for _, tc := range []struct {
		name, reason string
		change       func(*Config)
	}{
		{"no room", "limits.maxBufferedBytes has no room for maxFetchBytes", func(c *Config) { c.Budget.SetTotal(1 << 20) }},
		{"no client", "the Node has no consumer for the protocol kafka", func(c *Config) { c.Consumers = nil }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			r := newRig(t, ingresstest.Kafka, tc.change)
			r.activate(nil)
			s := r.reading()
			s.Reading, s.Lag, s.Partitions, s.Reason = false, nil, []adminapi.PartitionInfo{}, text(tc.reason)
			r.shows(s)
		})
	}
}

// TestViewOfASourceWithoutALook checks a source that the Revision has and the Engine has not
// begun with, and that the view has the sources by their names.
func TestViewOfASourceWithoutALook(t *testing.T) {
	r := newRig(t, ingresstest.MQTT, nil)
	other := r.source
	other.Name, other.Upstream = "invoices", "ledger"
	snap := &snapshot.Snapshot{EventSources: map[string]*snapshot.EventSource{orders: &r.source, "invoices": &other}}
	if err := r.snaps.WaitActivate(t.Context()); err != nil {
		t.Fatal(err)
	}
	if _, err := r.snaps.Publish(snap); err != nil {
		t.Fatal(err)
	}
	s := r.reading()
	s.Reading, s.Since = false, nil
	first := s
	first.Name, first.Upstream = "invoices", "ledger"
	r.shows(first, s)
}

// TestViewBesideAFault checks that a fault while one source says what it knows leaves the
// others whole, and that the log has it.
func TestViewBesideAFault(t *testing.T) {
	r, p := puppeteer(t, ingresstest.Kafka)
	r.publish(r.source)
	first := p.await(1)
	other := r.source
	other.Name = "invoices"
	r.publish(r.source, other)
	second := p.await(2)
	lag := int64(7)
	for _, c := range []*puppet{first, second} {
		c.takes()
		c.knows(lag)
		c.has(ingress.Partition{Topic: topic, Next: 1, End: 8, Offset: -1})
	}
	s := r.reading()
	s.Lag, s.Partitions = &lag, []adminapi.PartitionInfo{part(0, 1, 8)}
	whole := s
	whole.Name = "invoices"
	r.shows(whole, s)
	first.mutes()
	s.Lag, s.Partitions = nil, []adminapi.PartitionInfo{}
	r.shows(whole, s)
	if lines := r.log.lines(t, msgFault); len(lines) != 1 {
		t.Errorf("the log has %v, want the fault once a minute", lines)
	}
}

// TestViewHidesWhatMessagesHave checks that nothing of a message but its topic and its
// position gets into the view, nor what a broker, an expression or a secret says, in any
// state that has one of these at hand.
func TestViewHidesWhatMessagesHave(t *testing.T) {
	const canary = "canary"
	message := ingress.Message{
		Topic: topic, Key: []byte(canary + "-key"), Value: []byte(canary + "-value"), ContentType: canary + "/type",
		Headers: []messaging.Header{{Name: canary + "-name", Value: canary + "-header"}},
	}
	words := errors.New("no subscriber of " + canary + "-computed-topic for the user " + canary + "-credential")
	letter := func(end ingress.LetterEnding) func(*rig, *puppets) {
		return func(r *rig, _ *puppets) {
			r.letters.answer(func(*ingress.Letter) ingress.LetterEnding { return end })
		}
	}
	for _, tc := range []struct {
		name string
		// has is what the view has once the source is in that state.
		has string
		// before is called before the source starts. Its consumers are puppets where
		// puppets is set.
		before  func(r *rig, p *puppets)
		puppets bool
		ending  ingress.Ending
		action  func(*snapshot.EventSource)
	}{
		{"at work", `"atWork":1`, nil, false, ingress.Ending{}, nil},
		{"held", `"RZ-RT-005"`, nil, false, full(), nil},
		{"poison", `"cause":"poison"`, nil, false, refused(), onPoison(pauseAt, 1)},
		{"with a dead letter that waits", `"RZ-UP-013"`, letter(ingress.LetterEnding{
			Result: ingress.LetterHeld, Err: errcode.Wrap("RZ-UP-013", words), Kind: resilience.KindRefused, Detail: messaging.ReasonBusy.String(),
		}), false, refused(), onPoison(deadLetter, 1)},
		{"with a dead letter that a broker refused", `"reason":"the broker has no such topic"`, letter(ingress.LetterEnding{
			Result: ingress.LetterRefused, Err: errcode.Wrap("RZ-UP-013", words), Kind: resilience.KindRefused, Detail: messaging.ReasonUnknownTopic.String(),
		}), false, refused(), onPoison(deadLetter, 1)},
		{"with a dead letter that cannot be made", `"cause":"dead_letter"`, letter(ingress.LetterEnding{
			Result: ingress.LetterRefused, Err: errcode.Wrap("RZ-RT-015", words),
		}), false, refused(), onPoison(deadLetter, 1)},
		{"with a broker that is away", `"errorKind":"connect"`, func(r *rig, _ *puppets) {
			r.broker.Stop(&messaging.Error{Kind: resilience.KindConnect, Err: words})
		}, false, ok(), nil},
		{"with a broker that refuses the sign-in", `"errorKind":"refused"`, func(r *rig, _ *puppets) {
			r.broker.Stop(messaging.Refused(messaging.ReasonSignIn, words))
		}, false, ok(), nil},
		{"with a secret that no broker takes", `"reason":"a secret`, func(r *rig, _ *puppets) { r.way.refuse(words) }, false, ok(), nil},
		{"with settings that no broker takes", `"reason":"the source`, func(_ *rig, p *puppets) { p.next(false, func() error { return words }) }, true, ok(), nil},
		{"with a fault", `"reason":"the Node has a fault"`, func(_ *rig, p *puppets) { p.next(false, func() error { panic(words) }) }, true, ok(), nil},
	} {
		t.Run(tc.name, func(t *testing.T) {
			eachKind(t, func(t *testing.T, kind ingresstest.Kind) {
				r := newRig(t, kind, nil)
				var p *puppets
				if tc.puppets {
					p = r.withPuppets()
				}
				if tc.before != nil {
					tc.before(r, p)
				}
				if tc.ending == (ingress.Ending{}) {
					r.block()
				} else {
					r.script(tc.ending)
				}
				r.activate(tc.action)
				if !tc.puppets && !strings.HasPrefix(tc.name, "with a broker") && !strings.HasPrefix(tc.name, "with a secret") {
					r.await("the source to take messages", r.broker.Taking)
					m := message
					r.broker.Publish(0, m)
				}
				r.await("the view to have "+tc.has, func() bool { return strings.Contains(r.view(), tc.has) })
				if got := r.view(); strings.Contains(got, canary) {
					t.Errorf("the view is %s", got)
				}
			})
		})
	}
}

// TestViewMeanwhile checks that whoever asks for the view or the lag gets in the way of no
// message.
func TestViewMeanwhile(t *testing.T) {
	eachKind(t, func(t *testing.T, kind ingresstest.Kind) {
		r := run(t, kind, onPoison(skip, 1))
		n := 0
		r.answer(func(*ingress.Arrival) ingress.Ending {
			n++
			return []ingress.Ending{ok(), full(), refused()}[n%3]
		})
		for i := range 30 {
			r.send(fmt.Sprint(i))
		}
		r.await("every message to be confirmed", func() bool {
			r.engine.View()
			r.engine.Measure()
			r.clk.Advance(time.Second)
			return len(r.broker.Unconfirmed()) == 0
		})
	})
}

// TestLongPosition checks that the log and the view have the numbers of a position whole,
// however long the name of its topic is.
func TestLongPosition(t *testing.T) {
	name := strings.Repeat("a", 249)
	position := name + "/2147483647/1234567890123"
	r := run(t, ingresstest.Kafka, onPoison(pauseAt, 1))
	r.script(refused())
	r.broker.Publish(0, ingress.Message{Topic: name, Position: position})
	r.await("the line of the pause", func() bool { return r.log.has(msgPaused) })
	if lines := r.log.lines(t, msgPaused); len(lines) != 1 || lines[0]["position"] != position {
		t.Errorf("the log has %v, want the position %s", lines, position)
	}
	if got := r.view(); !strings.Contains(got, `"position":"`+position+`"`) {
		t.Errorf("the view is %s, want the position %s", got, position)
	}
}
