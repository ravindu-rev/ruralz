// Copyright 2027 Revington
// SPDX-License-Identifier: Apache-2.0

package eventsource

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/ravindu-rev/ruralz/internal/gateway/ingress"
	"github.com/ravindu-rev/ruralz/internal/gateway/ingress/ingresstest"
	"github.com/ravindu-rev/ruralz/internal/gateway/snapshot"
	"github.com/ravindu-rev/ruralz/internal/telemetry/emit"
)

// drainFor is the time of a Drain in these tests.
const drainFor = 25 * time.Second

// drain begins a Drain with its deadline in drainFor.
func (r *rig) drain() { r.engine.Drain(r.clk.Now().Add(drainFor)) }

// ended waits until the Drain has ended every source.
func (r *rig) ended() {
	r.t.Helper()
	ctx, cancel := context.WithTimeout(r.t.Context(), patience)
	defer cancel()
	if err := r.engine.Wait(ctx); err != nil {
		r.t.Fatal(err)
	}
}

// TestDrain checks that a Drain ends all sources at once, each with all its consumers, and
// that the messages of each have until the time in which a consumer leaves its group.
func TestDrain(t *testing.T) {
	r, p := puppeteer(t, ingresstest.Kafka)
	p.next(true, nil)
	other := r.source
	other.Name, other.Topics = "others", []string{"returns"}
	r.publish(r.source, other)
	p.await(2)
	for _, c := range p.opened() {
		c.takes()
	}
	r.settled()
	r.source.Brokers = newWay(r.clk, "b")
	r.publish(r.source, other)
	p.await(3)
	r.drain()
	for _, c := range p.opened() {
		r.waitsFor(c)
	}
	r.publish(r.source, other)
	r.counts(p, 3, 1, 2, 3)
	r.clk.Advance(drainFor - ingress.LeaveTime - 1)
	for i, c := range p.opened() {
		if c.isCut() {
			t.Errorf("consumer %d is cut off before its time", i+1)
		}
	}
	r.clk.Advance(1)
	for _, c := range p.opened() {
		r.await("a consumer to be cut off", c.isCut)
		close(c.let)
	}
	r.ended()
}

// TestDrainWithoutASource checks that a Drain is over at once where there is no source, and
// that no source starts any more.
func TestDrainWithoutASource(t *testing.T) {
	r, p := puppeteer(t, ingresstest.MQTT)
	r.drain()
	r.ended()
	r.activate(nil)
	if r.orders() != nil || len(p.opened()) != 0 {
		t.Error("a source starts after the Drain")
	}
}

// TestDrainOfASourceThatDoesNotRun checks that a source which waits for its next try to start
// ends with the Drain.
func TestDrainOfASourceThatDoesNotRun(t *testing.T) {
	r, _ := puppeteer(t, ingresstest.Kafka)
	r.way.refuse(errBadSecret)
	r.activate(nil)
	r.waits(time.Second)
	r.drain()
	r.ended()
	if down := r.status.down(); len(down) != 0 {
		t.Errorf("the sources %v are down after the Drain", down)
	}
}

// TestWaitGivesUp checks that Wait returns with its context, and says how many sources are
// still there.
func TestWaitGivesUp(t *testing.T) {
	r, p := puppeteer(t, ingresstest.Kafka)
	p.next(true, nil)
	r.activate(nil)
	p.await(1)
	r.drain()
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	if err := r.engine.Wait(ctx); !errors.Is(err, context.Canceled) || !strings.Contains(err.Error(), "1 sources") {
		t.Errorf("Wait = %v", err)
	}
	close(p.await(1).let)
	r.ended()
	if err := r.engine.Wait(ctx); err != nil {
		t.Errorf("Wait after the end = %v", err)
	}
}

// TestDrainOfAMessage checks what a Drain does to a message in each of its stages. An attempt
// under way goes on, and its success counts. Between two attempts the message goes back to
// Kafka and JetStream at once. One of MQTT goes on, unless the source is paused at it.
func TestDrainOfAMessage(t *testing.T) {
	for _, st := range append(stages(), stage{name: "an attempt is under way"}) {
		t.Run(st.name, func(t *testing.T) {
			eachKind(t, func(t *testing.T, kind ingresstest.Kind) {
				r := run(t, kind, st.change)
				atWork := st.endings == nil
				var endings chan<- ingress.Ending
				if atWork {
					endings = r.block()
				} else {
					r.script(st.endings...)
				}
				held := true
				r.letters.answer(func(*ingress.Letter) ingress.LetterEnding {
					if held {
						held = false
						return letterEnding(ingress.LetterHeld, errQuota)
					}
					return letterEnding(ingress.LetterSent, nil)
				})
				r.send("a")
				if atWork {
					r.runner.Await(t, 1)
				} else {
					r.waits(st.waits)
				}
				r.drain()
				goesOn := atWork || kind == ingresstest.MQTT && st.waits != pausedFor
				switch {
				case atWork:
					r.await("the consumer to close", func() bool { return len(r.orders().closing()) == 1 })
					endings <- ok()
				case goesOn:
					r.due(st.waits)
				}
				r.ended()
				ends := r.ends(emit.IngressDone) + r.ends(emit.IngressDeadLetter)
				if left := len(r.broker.Unconfirmed()); goesOn != (ends == 1) || kind != ingresstest.MQTT && goesOn != (left == 0) {
					t.Errorf("%d messages have ended and %d are left at the broker", ends, left)
				}
			})
		})
	}
}

// TestDrainDeadline checks that an attempt which outlasts the Drain is cut off in time for
// the consumer to leave, and that so is a message of MQTT that waits for its next one.
func TestDrainDeadline(t *testing.T) {
	eachKind(t, func(t *testing.T, kind ingresstest.Kind) {
		for name, waits := range map[string]bool{"at work": false, "between two attempts": true} {
			if waits && kind != ingresstest.MQTT {
				continue
			}
			t.Run(name, func(t *testing.T) {
				r := run(t, kind, onPoison(skip, 100))
				if waits {
					r.script(broken())
				} else {
					r.block()
				}
				r.send("a")
				r.runner.Await(t, 1)
				r.drain()
				left := drainFor - ingress.LeaveTime
				if waits {
					for _, w := range []time.Duration{1, 2, 4, 8} {
						r.due(w * time.Second)
						left -= w * time.Second
					}
					r.waits(15 * time.Second)
				}
				r.endsIn(left)
				r.clk.Advance(left - 1)
				if r.orders() == nil {
					t.Error("the source has ended before its time")
				}
				r.clk.Advance(1)
				r.ended()
				if got := r.ends(emit.IngressDone); got != 0 {
					t.Errorf("%d messages are done", got)
				}
			})
		}
	})
}

// TestEnd checks that End cuts off at once what is at work, after Drain and without it.
func TestEnd(t *testing.T) {
	eachKind(t, func(t *testing.T, kind ingresstest.Kind) {
		for name, drains := range map[string]bool{"during a Drain": true, "at once": false} {
			t.Run(name, func(t *testing.T) {
				r := run(t, kind, nil)
				r.block()
				r.send("a")
				r.runner.Await(t, 1)
				if drains {
					r.drain()
					r.await("the consumer to close", func() bool { return len(r.orders().closing()) == 1 })
				}
				r.engine.End()
				r.ended()
				r.engine.End()
				r.engine.Drain(r.clk.Now())
			})
		}
	})
}

// TestDrainOfAnOldConsumer checks that the time of a Drain holds for a consumer too that a
// Revision has ended before.
func TestDrainOfAnOldConsumer(t *testing.T) {
	r, p := puppeteer(t, ingresstest.JetStream)
	p.next(true, nil)
	r.activate(nil)
	old := p.await(1)
	old.takes()
	r.activate(otherTopics)
	r.waitsFor(old)
	r.engine.Drain(r.clk.Now().Add(5 * time.Second))
	r.clk.Advance(5*time.Second - ingress.LeaveTime)
	r.await("the old consumer to be cut off", old.isCut)
	close(old.let)
	r.ended()
	r.counts(p, 1, 1)
}

// TestWhatMQTTStillHas checks that a Node which drains works off what an MQTT broker has for
// it, message after message, and that Kafka and JetStream keep it.
func TestWhatMQTTStillHas(t *testing.T) {
	eachKind(t, func(t *testing.T, kind ingresstest.Kind) {
		r := run(t, kind, nil)
		endings := r.block()
		for i := range 4 {
			r.send(fmt.Sprint(i))
		}
		r.runner.Await(t, 1)
		r.drain()
		r.await("the consumer to close", func() bool { return len(r.orders().closing()) == 1 })
		endings <- ok()
		want := int64(1)
		if kind == ingresstest.MQTT {
			want = 4
			for range 3 {
				endings <- ok()
			}
		}
		r.ended()
		if got := r.ends(emit.IngressDone); got != want {
			t.Errorf("%d messages are done, want %d", got, want)
		}
		if got := len(r.broker.Unconfirmed()); kind != ingresstest.MQTT && got != 3 {
			t.Errorf("%d messages are left at the broker, want 3", got)
		}
	})
}

// TestUpgrade checks that the sources of a successor run with its first Revision while those
// of the old process still read, and that the group gets every message over the handover.
func TestUpgrade(t *testing.T) {
	eachKind(t, func(t *testing.T, kind ingresstest.Kind) {
		old := run(t, kind, nil)
		successor := newRig(t, kind, nil)
		successor.broker = old.broker
		successor.opens.Store(old.opens.Load())
		const messages = 60
		for i := range messages {
			old.sendTo(i%2, fmt.Sprint(i))
			switch i {
			case messages / 3:
				successor.activate(nil)
				old.await("both to take messages", func() bool { return len(old.broker.Consumers()) == 2 })
			case 2 * messages / 3:
				old.drain()
			}
		}
		old.ended()
		successor.confirmed()
		if got := old.ends(emit.IngressDone) + successor.ends(emit.IngressDone); got != messages {
			t.Errorf("%d messages are done, want %d", got, messages)
		}
		var twice []string
		for i := range messages {
			if n := len(old.attempts(fmt.Sprint(i))) + len(successor.attempts(fmt.Sprint(i))); n != 1 {
				twice = append(twice, fmt.Sprintf("%d: %d", i, n))
			}
		}
		if len(twice) > 0 {
			t.Errorf("messages with another number of attempts than one: %v", twice)
		}
	})
}

// TestRevisionOfTwoSources checks that one source of a Revision starts, goes on and ends
// without a word to the other one.
func TestRevisionOfTwoSources(t *testing.T) {
	r, p := puppeteer(t, ingresstest.JetStream)
	other := r.source
	other.Name, other.Group = "others", "others"
	r.publish(other)
	p.await(1).takes()
	r.publish(other, r.source)
	p.await(2).takes()
	r.settled()
	other.Group = "others-2"
	r.publish(other, r.source)
	p.await(3)
	r.publish(other)
	r.waitsFor(p.await(2))
	var groups []string
	for _, c := range p.opened() {
		if !c.closing() {
			groups = append(groups, c.Group)
		}
	}
	if !slices.Equal(groups, []string{"others-2"}) {
		t.Errorf("the groups that go on are %q", groups)
	}
}

// TestNoRevisionYet checks that an Engine which is told of a Revision that is not there has no
// source, as before the first one.
func TestNoRevisionYet(t *testing.T) {
	r, p := puppeteer(t, ingresstest.Kafka)
	r.engine.Refresh()
	if r.orders() != nil || len(p.opened()) != 0 {
		t.Error("there is a source without a Revision")
	}
	r.activate(func(src *snapshot.EventSource) { src.Group = "first" })
	if got := p.await(1).Group; got != "first" {
		t.Errorf("the source reads as %q", got)
	}
}
