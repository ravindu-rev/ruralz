// Copyright 2027 Revington
// SPDX-License-Identifier: Apache-2.0

package eventsource

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"maps"
	"reflect"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/ravindu-rev/ruralz/internal/gateway/body"
	"github.com/ravindu-rev/ruralz/internal/gateway/ingress"
	"github.com/ravindu-rev/ruralz/internal/gateway/ingress/ingresstest"
	"github.com/ravindu-rev/ruralz/internal/gateway/messaging"
	"github.com/ravindu-rev/ruralz/internal/gateway/retire"
	"github.com/ravindu-rev/ruralz/internal/gateway/snapshot"
	"github.com/ravindu-rev/ruralz/internal/goroutine/goroutinetest"
	"github.com/ravindu-rev/ruralz/internal/telemetry/catalog"
	"github.com/ravindu-rev/ruralz/internal/telemetry/emit"
	"github.com/ravindu-rev/ruralz/pkg/config/v1alpha1"
)

// puppeteer returns a rig without a source whose consumers are puppets.
func puppeteer(t *testing.T, kind ingresstest.Kind) (*rig, *puppets) {
	t.Helper()
	r := newRig(t, kind, nil)
	return r, r.withPuppets()
}

// counts checks how many consumers there were so far, once the source has settled, and
// which of them, from 1, close.
func (r *rig) counts(p *puppets, n int, closing ...int) {
	r.t.Helper()
	r.settled()
	all := p.opened()
	var got []int
	for i, c := range all {
		if c.closing() {
			got = append(got, i+1)
		}
	}
	if len(all) != n || !slices.Equal(got, closing) {
		r.t.Fatalf("%d consumers were opened, of which %v close; want %d and %v", len(all), got, n, closing)
	}
}

// waitsFor waits until consumer c closes.
func (r *rig) waitsFor(c *puppet) {
	r.t.Helper()
	r.await("a consumer to close", c.closing)
}

// isDown checks whether the source is down, once it has settled.
func (r *rig) isDown(want bool) {
	r.t.Helper()
	r.settled()
	if down := r.status.down(); slices.Contains(down, orders) != want {
		r.t.Errorf("the sources %v are down", down)
	}
}

// TestSubscription checks what the consumer of each broker gets: the name and the fields of
// the source, the limits of a request, the way to the brokers and a log that names the source.
func TestSubscription(t *testing.T) {
	eachKind(t, func(t *testing.T, kind ingresstest.Kind) {
		r, p := puppeteer(t, kind)
		r.activate(nil)
		got := p.await(1).Subscription
		if got.Work == nil || got.OnState == nil || got.OnRecover == nil || got.Dropped == nil || got.Clock == nil {
			t.Error("the consumer lacks a function")
		}
		got.Logger.Warn("a consumer says something")
		if l := r.log.lines(t, "a consumer says something"); len(l) != 1 || l[0][catalog.KeyEventSource] != orders {
			t.Errorf("the log has %v of the consumer, want one line with the source", l)
		}
		want := ingress.Subscription{
			Source: orders, Topics: []string{topic}, Group: "ruralz", MaxValueBytes: 10 << 20, MaxHeaderBytes: 64 << 10,
			Stream: r.source.Stream, Start: r.source.Start, MaxInFlight: r.source.MaxInFlight, MaxFetchBytes: r.source.MaxFetchBytes,
		}
		if kind == ingresstest.Kafka != (want.MaxFetchBytes > 0) || kind == ingresstest.JetStream != (want.Stream != "") {
			t.Fatalf("the source has %+v", r.source)
		}
		want.Addresses, want.Node = []string{"a"}, "one"
		want.Clock, got.OnState, got.OnRecover = got.Clock, nil, nil
		got.Work, got.Dropped, got.Logger = nil, nil, nil
		if !reflect.DeepEqual(got, want) {
			t.Errorf("the consumer gets %+v, want %+v", got, want)
		}
	})
}

// TestFirstRevision checks that a source starts with the first Revision that it is in, and
// not before the Engine is told of that.
func TestFirstRevision(t *testing.T) {
	r, p := puppeteer(t, ingresstest.Kafka)
	r.publish()
	if r.orders() != nil {
		t.Error("there is a source that no Revision has")
	}
	r.activate(nil)
	p.await(1)
	r.counts(p, 1)
	r.isDown(false)
}

// TestConsumerGoesOn checks what ends no consumer: a Revision with the same source, other
// attempts and another onPoison, which the message reads when it needs them, and a limit
// that the broker is not asked by.
func TestConsumerGoesOn(t *testing.T) {
	eachKind(t, func(t *testing.T, kind ingresstest.Kind) {
		changes := map[string]func(r *rig){
			"nothing":                 func(*rig) {},
			"attempts":                func(r *rig) { r.source.Attempts = 9 },
			"onPoison.action":         func(r *rig) { r.source.OnPoison = v1alpha1.EventPoisonActionSkip },
			"onPoison.upstream":       func(r *rig) { r.source.DeadLetters = "others" },
			"limits.maxBufferedBytes": func(r *rig) { r.limits.MaxBufferedBytes = 32 << 20 },
		}
		if kind == ingresstest.Kafka {
			changes["limits.maxRequestBodyBytes"] = func(r *rig) { r.limits.MaxRequestBodyBytes = 1 << 20 }
			changes["limits.maxRequestHeaderBytes"] = func(r *rig) { r.limits.MaxRequestHeaderBytes = 32 << 10 }
		}
		for name, change := range changes {
			t.Run(name, func(t *testing.T) {
				r, p := puppeteer(t, kind)
				r.activate(nil)
				p.await(1).takes()
				change(r)
				r.activate(nil)
				r.counts(p, 1)
			})
		}
	})
}

// besides are the changes that give a source of kind a second consumer beside the first.
func besides(kind ingresstest.Kind) map[string]func(r *rig) {
	out := map[string]func(r *rig){
		"the way to the brokers": func(r *rig) { r.source.Brokers = newWay(r.clk, "b") },
		"a secret":               func(r *rig) { r.way.rotate("two") },
	}
	if kind != ingresstest.Kafka {
		out["maxInFlight"] = func(r *rig) { r.source.MaxInFlight++ }
		out["limits.maxRequestBodyBytes"] = func(r *rig) { r.limits.MaxRequestBodyBytes = 1 << 20 }
		out["limits.maxRequestHeaderBytes"] = func(r *rig) { r.limits.MaxRequestHeaderBytes = 32 << 10 }
	}
	return out
}

// TestSecondConsumer checks that a consumer with new settings starts beside the one that is
// there where the source reads the same, and that the first one goes on until the second
// takes messages. The source is never down.
func TestSecondConsumer(t *testing.T) {
	eachKind(t, func(t *testing.T, kind ingresstest.Kind) {
		for name, change := range besides(kind) {
			t.Run(name, func(t *testing.T) {
				r, p := puppeteer(t, kind)
				r.activate(nil)
				p.await(1).takes()
				r.settled()
				change(r)
				r.activate(nil)
				second := p.await(2)
				r.counts(p, 2)
				if first := p.await(1).Subscription; reflect.DeepEqual(first.Addresses, second.Addresses) && first.Node == second.Node &&
					first.MaxInFlight == second.MaxInFlight && first.MaxValueBytes == second.MaxValueBytes && first.MaxHeaderBytes == second.MaxHeaderBytes {
					t.Error("the second consumer is as the first one")
				}
				second.takes()
				r.waitsFor(p.await(1))
				r.counts(p, 2, 1)
				r.activate(nil)
				r.counts(p, 2, 1)
				if changes := r.status.changes; len(changes) != 0 {
					t.Errorf("the source was down: %v", changes)
				}
				if got := len(r.log.lines(t, msgRenewed)); got != 1 {
					t.Errorf("the log says %d times that the source has new settings", got)
				}
			})
		}
	})
}

// TestFirstConsumerIsLost checks that the second consumer counts once the first one has lost
// its broker, so that the source is down for what the second one says.
func TestFirstConsumerIsLost(t *testing.T) {
	r, p := puppeteer(t, ingresstest.JetStream)
	r.activate(nil)
	first := p.await(1)
	first.takes()
	r.activate(otherWay(r))
	second := p.await(2)
	first.lost(away())
	r.waitsFor(first)
	r.isDown(false)
	second.lost(signInRefused())
	r.isDown(true)
	second.takes()
	r.isDown(false)
	r.counts(p, 2, 1)
	if got := len(r.log.lines(t, msgRenewed)); got != 0 {
		t.Errorf("the log says %d times that one consumer took over from the other", got)
	}
}

// TestSecondConsumerIsRefused checks that the first consumer goes on for as long as the
// second one gets no connection, and that the log has each cause of that once.
func TestSecondConsumerIsRefused(t *testing.T) {
	r, p := puppeteer(t, ingresstest.MQTT)
	r.activate(nil)
	p.await(1).takes()
	r.activate(otherWay(r))
	second := p.await(2)
	for _, why := range []func(){
		func() { second.lost(signInRefused()) }, func() { second.lost(signInRefused()) }, func() { r.activate(nil) }, func() { second.lost(away()) },
	} {
		why()
		r.counts(p, 2)
	}
	r.isDown(false)
	lines := r.log.lines(t, msgBeside)
	if len(lines) != 2 || lines[0]["reason"] != messaging.ReasonSignIn.String() || lines[0]["level"] != "WARN" {
		t.Errorf("the log has %v", lines)
	}
	second.takes()
	r.waitsFor(p.await(1))
}

// TestThirdConsumer checks that a change while there are two consumers replaces the second
// one, and that the first stays until the third takes messages.
func TestThirdConsumer(t *testing.T) {
	eachKind(t, func(t *testing.T, kind ingresstest.Kind) {
		r, p := puppeteer(t, kind)
		r.activate(nil)
		p.await(1).takes()
		r.activate(otherWay(r))
		p.await(2)
		r.activate(func(src *snapshot.EventSource) { src.Brokers = newWay(r.clk, "c") })
		third := p.await(3)
		r.waitsFor(p.await(2))
		r.counts(p, 3, 2)
		third.takes()
		r.waitsFor(p.await(1))
		r.counts(p, 3, 1, 2)
		if third.Addresses[0] != "c" {
			t.Errorf("the source reads from %v", third.Addresses)
		}
	})
}

// TestBackToTheFirst checks that the first consumer goes on, and the second one ends, when a
// Revision has the settings of the first one again.
func TestBackToTheFirst(t *testing.T) {
	r, p := puppeteer(t, ingresstest.Kafka)
	r.activate(nil)
	p.await(1).takes()
	r.activate(otherWay(r))
	p.await(2).lost(away())
	r.settled()
	r.activate(func(src *snapshot.EventSource) { src.Brokers = r.way })
	r.waitsFor(p.await(2))
	r.counts(p, 2, 2)
	r.isDown(false)
	// What kept the second one is over, so the same cause is new later on.
	r.activate(otherWay(r))
	p.await(3).lost(away())
	r.counts(p, 3, 2)
	r.clk.Advance(time.Minute)
	if got := len(r.log.lines(t, msgBeside)); got != 2 {
		t.Errorf("the log has the cause %d times", got)
	}
}

// TestThreeConsumersAtMost checks that a source has no more than three consumers, those that
// close included, however many Revisions come: another one starts once one of them is gone,
// for the last of these.
func TestThreeConsumersAtMost(t *testing.T) {
	r, p := puppeteer(t, ingresstest.JetStream)
	p.next(true, nil)
	r.activate(nil)
	first := p.await(1)
	first.takes()
	for i := range 8 {
		r.activate(func(src *snapshot.EventSource) { src.Brokers = newWay(r.clk, fmt.Sprint("way-", i)) })
		r.settled()
	}
	r.counts(p, 3, 2, 3)
	close(p.await(3).let)
	last := p.await(4)
	if last.Addresses[0] != "way-7" {
		t.Errorf("the source reads from %v", last.Addresses)
	}
	last.takes()
	r.waitsFor(first)
	r.counts(p, 4, 1, 2, 3)
	if p.most != 3 {
		t.Errorf("there were %d consumers at a time", p.most)
	}
	for _, c := range []*puppet{first, p.await(2), last} {
		close(c.let)
	}
}

// TestRotatedSecret checks that a source follows the values of a secret without a Revision:
// each new one gives it a second consumer, and it goes on with the first one while no broker
// takes the value.
func TestRotatedSecret(t *testing.T) {
	eachKind(t, func(t *testing.T, kind ingresstest.Kind) {
		r, p := puppeteer(t, kind)
		r.activate(nil)
		p.await(1).takes()
		r.way.rotate("two")
		p.await(2).takes()
		r.waitsFor(p.await(1))
		r.way.rotate("three")
		p.await(3)
		r.way.rotate("nobody knows")
		r.waitsFor(p.await(3))
		p.await(4).lost(signInRefused())
		r.counts(p, 4, 1, 3)
		r.isDown(false)
		r.way.rotate("five")
		r.waitsFor(p.await(4))
		p.await(5).takes()
		r.waitsFor(p.await(2))
		r.counts(p, 5, 1, 2, 3, 4)
		var signedIn []string
		for _, c := range p.opened() {
			signedIn = append(signedIn, c.Node)
		}
		if want := []string{"one", "two", "three", "nobody knows", "five"}; !slices.Equal(signedIn, want) {
			t.Errorf("the consumers signed in with %q, want %q", signedIn, want)
		}
	})
}

// TestRotatedBack checks that the first consumer stays where the secret gets the value back
// that it signs in with.
func TestRotatedBack(t *testing.T) {
	r, p := puppeteer(t, ingresstest.Kafka)
	r.activate(nil)
	p.await(1).takes()
	r.way.rotate("two")
	p.await(2)
	r.way.rotate("one")
	r.waitsFor(p.await(2))
	r.counts(p, 2, 2)
}

// TestSecretWithoutAValue checks that a source goes on with its consumer while nothing can be
// made of the new value of a secret, and looks for another one at the pace of a sign-in.
func TestSecretWithoutAValue(t *testing.T) {
	r, p := puppeteer(t, ingresstest.JetStream)
	r.activate(nil)
	p.await(1).takes()
	r.way.refuse(errBadSecret)
	r.way.rotate("")
	r.counts(p, 1)
	r.isDown(false)
	for _, pause := range []time.Duration{time.Second, 2 * time.Second, 4 * time.Second} {
		r.due(pause)
	}
	r.counts(p, 1)
	if lines := r.log.lines(t, msgBeside); len(lines) != 1 || lines[0]["error"] != errBadSecret.Error() {
		t.Errorf("the log has %v", lines)
	}
	r.way.refuse(nil)
	r.way.rotate("two")
	p.await(2).takes()
	r.waitsFor(p.await(1))
}

// afters are the changes with which a source of kind reads something else, so that its
// consumer ends before another one starts.
func afters(kind ingresstest.Kind) map[string]func(src *snapshot.EventSource) {
	out := map[string]func(src *snapshot.EventSource){
		"topics": otherTopics,
		"group":  func(src *snapshot.EventSource) { src.Group = "others" },
	}
	switch kind {
	case ingresstest.Kafka:
		out["maxFetchBytes"] = func(src *snapshot.EventSource) { src.MaxFetchBytes *= 2 }
		out["start"] = func(src *snapshot.EventSource) { src.Start = v1alpha1.EventStartLatest }
		out["protocol"] = func(src *snapshot.EventSource) {
			src.Protocol, src.MaxFetchBytes, src.MaxInFlight, src.Stream = v1alpha1.UpstreamProtocolNATS, 0, 1, "ORDERS"
		}
	case ingresstest.JetStream:
		out["stream"] = func(src *snapshot.EventSource) { src.Stream = "OTHERS" }
		out["start"] = func(src *snapshot.EventSource) { src.Start = v1alpha1.EventStartLatest }
	case ingresstest.MQTT:
	}
	return out
}

// TestReadsSomethingElse checks that the consumer of a source that reads something else ends
// first, and only then another one starts.
func TestReadsSomethingElse(t *testing.T) {
	eachKind(t, func(t *testing.T, kind ingresstest.Kind) {
		for name, change := range afters(kind) {
			t.Run(name, func(t *testing.T) {
				r, p := puppeteer(t, kind)
				p.next(true, nil)
				r.activate(nil)
				first := p.await(1)
				first.takes()
				r.activate(change)
				r.waitsFor(first)
				r.counts(p, 1, 1)
				p.next(false, nil)
				r.activate(nil)
				r.counts(p, 1, 1)
				close(first.let)
				got := p.await(2).Subscription
				if !slices.Equal(got.Topics, r.source.Topics) || got.Group != r.source.Group || got.Stream != r.source.Stream ||
					got.Start != r.source.Start || got.MaxFetchBytes != r.source.MaxFetchBytes || got.MaxInFlight != r.source.MaxInFlight {
					t.Errorf("the new consumer gets %+v of %+v", got, r.source)
				}
				r.counts(p, 2, 1)
			})
		}
	})
}

// TestReadsSomethingElseWithTwo checks that both consumers of a source end before another one
// starts that reads something else.
func TestReadsSomethingElseWithTwo(t *testing.T) {
	r, p := puppeteer(t, ingresstest.JetStream)
	p.next(true, nil)
	r.activate(nil)
	first := p.await(1)
	first.takes()
	r.activate(otherWay(r))
	second := p.await(2)
	r.activate(otherTopics)
	r.waitsFor(first)
	r.waitsFor(second)
	p.next(false, nil)
	close(first.let)
	r.await("the first consumer to be gone", func() bool { p.mu.Lock(); defer p.mu.Unlock(); return p.open == 1 })
	r.counts(p, 2, 1, 2)
	close(second.let)
	p.await(3)
	r.counts(p, 3, 1, 2)
}

// TestSourceComesBack checks that a source starts anew also where it is as it was before,
// once a Revision without it, or with other topics, has come and gone: the old consumer has
// left its group by then, or is about to.
func TestSourceComesBack(t *testing.T) {
	eachKind(t, func(t *testing.T, kind ingresstest.Kind) {
		for name, between := range map[string]func(r *rig){
			"from nowhere": func(r *rig) { r.publish() },
			"from other topics": func(r *rig) {
				src := r.source
				src.Topics = []string{"orders/returned"}
				r.publish(src)
			},
		} {
			t.Run(name, func(t *testing.T) {
				r, p := puppeteer(t, kind)
				p.next(true, nil)
				r.activate(nil)
				first := p.await(1)
				first.takes()
				between(r)
				r.waitsFor(first)
				p.next(false, nil)
				r.activate(nil)
				r.counts(p, 1, 1)
				close(first.let)
				if got := p.await(2).Topics; !slices.Equal(got, r.source.Topics) {
					t.Errorf("the source reads %q", got)
				}
				r.counts(p, 2, 1)
			})
		}
	})
}

// TestSourceLeaves checks that nothing is left of a source that the Revision leaves out: its
// state clears at once, and the rest goes with its consumer. Other sources do not feel it.
func TestSourceLeaves(t *testing.T) {
	r, p := puppeteer(t, ingresstest.Kafka)
	p.next(true, nil)
	other := r.source
	other.Name, other.Topics = "others", []string{"returns"}
	r.publish(r.source, other)
	p.await(2)
	leaves, stays := p.await(1), p.await(2)
	if leaves.Topics[0] == "returns" {
		leaves, stays = stays, leaves
	}
	leaves.lost(away())
	stays.takes()
	r.isDown(true)
	r.publish(other)
	r.waitsFor(leaves)
	r.await("the state to clear", func() bool { return len(r.status.down()) == 0 })
	if stays.closing() {
		t.Error("the other source ends too")
	}
	if r.orders() == nil {
		t.Error("the source is gone before its consumer")
	}
	if got, want := r.budget.Used(), int64(2<<20); got != want {
		t.Errorf("%d bytes are reserved while the consumer closes, want %d", got, want)
	}
	close(leaves.let)
	r.await("the source to be gone", func() bool { return r.orders() == nil })
	if got, want := r.budget.Used(), int64(1<<20); got != want {
		t.Errorf("%d bytes are reserved for the other source, want %d", got, want)
	}
	close(stays.let)
}

// TestOldConsumerSaysNothing checks that a consumer on its way out decides nothing: neither
// that the source is down nor that it takes messages.
func TestOldConsumerSaysNothing(t *testing.T) {
	r, p := puppeteer(t, ingresstest.MQTT)
	p.next(true, nil)
	r.activate(nil)
	first := p.await(1)
	first.takes()
	r.settled()
	r.activate(otherWay(r))
	second := p.await(2)
	second.takes()
	r.waitsFor(first)
	first.lost(away())
	r.isDown(false)
	second.lost(signInRefused())
	r.isDown(true)
	first.takes()
	r.isDown(true)
	if lines := r.log.lines(t, msgStops); len(lines) != 1 || lines[0]["reason"] != messaging.ReasonSignIn.String() {
		t.Errorf("the log has %v", lines)
	}
	close(first.let)
	close(second.let)
}

// TestState checks the degraded reason and the log lines of a source over its life: each
// cause at once and once, and in the end what is true.
func TestState(t *testing.T) {
	r, p := puppeteer(t, ingresstest.Kafka)
	r.activate(nil)
	c := p.await(1)
	r.isDown(false)
	if r.log.has("event source") {
		t.Error("the log has something of a source that connects for the first time")
	}
	c.lost(away())
	r.isDown(true)
	c.lost(away())
	r.isDown(true)
	c.lost(signInRefused())
	r.isDown(true)
	if lines := r.log.lines(t, msgStops); len(lines) != 2 || lines[0]["event_source"] != orders || lines[0]["level"] != "WARN" ||
		lines[0]["error"] == nil || lines[1]["reason"] != messaging.ReasonSignIn.String() {
		t.Errorf("the log has %v", lines)
	}
	c.takes()
	r.isDown(false)
	if got := len(r.log.lines(t, msgTakes)); got != 1 {
		t.Errorf("the log says %d times that the source takes messages", got)
	}
	// Within a minute the same cause is only counted, and the log ends with what is true.
	for range 3 {
		c.lost(away())
		r.isDown(true)
		c.takes()
		r.isDown(false)
	}
	if stops, takes := len(r.log.lines(t, msgStops)), len(r.log.lines(t, msgTakes)); stops != 2 || takes != 1 {
		t.Errorf("the log says %d times that the source stops and %d times that it goes on", stops, takes)
	}
	r.clk.Advance(time.Minute)
	stops, takes := r.log.lines(t, msgStops), r.log.lines(t, msgTakes)
	if len(stops) != 3 || stops[2]["count"] != 3.0 || len(takes) != 2 {
		t.Errorf("the log has %v and %v", stops, takes)
	}
	if got := r.status.changes; !slices.Equal(got, []bool{true, false, true, false, true, false, true, false}) {
		t.Errorf("the source was down and up: %v", got)
	}
}

// starts are the ways in which a consumer does not start.
func starts() map[string]func(r *rig, p *puppets) (ends func()) {
	return map[string]func(r *rig, p *puppets) func(){
		"no value of a secret": func(r *rig, _ *puppets) func() {
			r.way.refuse(errBadSecret)
			return func() { r.way.refuse(nil) }
		},
		"settings that no broker takes": func(_ *rig, p *puppets) func() {
			p.next(false, func() error { return errors.New("no stream has the name") })
			return func() { p.next(false, nil) }
		},
		"a fault": func(_ *rig, p *puppets) func() {
			p.next(false, func() error { panic("no such map") })
			return func() { p.next(false, nil) }
		},
	}
}

// TestStartFails checks that a source whose consumer does not start is down and tries again
// at the pace of a sign-in, with what it had taken given back, and that a Revision has it
// try at once.
func TestStartFails(t *testing.T) {
	eachKind(t, func(t *testing.T, kind ingresstest.Kind) {
		for name, fail := range starts() {
			t.Run(name, func(t *testing.T) {
				r, p := puppeteer(t, kind)
				ends := fail(r, p)
				r.activate(nil)
				r.await("the source to be down", func() bool { return len(r.status.down()) == 1 })
				for _, pause := range []time.Duration{1, 2, 4, 8, 16, 30, 30} {
					r.due(pause * time.Second)
				}
				r.waits(30 * time.Second)
				if used, lent := r.budget.Used(), r.way.lent(); used != 0 || lent != 0 {
					t.Errorf("a source without a consumer has %d bytes and %d leases", used, lent)
				}
				r.activate(nil)
				r.waits(time.Second)
				if got := len(r.log.lines(t, msgStops)); got != 1 {
					t.Errorf("the log has the cause %d times", got)
				}
				ends()
				r.clk.Advance(time.Second)
				p.await(1).takes()
				r.isDown(false)
			})
		}
	})
}

// TestNoConsumerForTheProtocol checks a Node that has no client for the broker of a source.
func TestNoConsumerForTheProtocol(t *testing.T) {
	r := newRig(t, ingresstest.Kafka, func(c *Config) { c.Consumers = nil })
	r.activate(nil)
	r.await("the source to be down", func() bool { return len(r.status.down()) == 1 })
	r.waits(time.Second)
	if lines := r.log.lines(t, msgStops); len(lines) != 1 || lines[0]["error"] != "the Node has no consumer for the protocol kafka" {
		t.Errorf("the log has %v", lines)
	}
}

// TestSecondStartFails checks that a source goes on with its consumer where the one that is to
// take its place does not start, and that it tries that again.
func TestSecondStartFails(t *testing.T) {
	for name, fail := range starts() {
		t.Run(name, func(t *testing.T) {
			r, p := puppeteer(t, ingresstest.JetStream)
			r.activate(nil)
			p.await(1).takes()
			r.settled()
			r.activate(otherWay(r))
			p.await(2)
			ends := fail(r, p)
			to := newWay(r.clk, "c")
			if name == "no value of a secret" {
				to.refuse(errBadSecret)
			}
			r.activate(func(src *snapshot.EventSource) { src.Brokers = to })
			r.waitsFor(p.await(2))
			r.due(time.Second)
			r.waits(2 * time.Second)
			r.counts(p, 2, 2)
			r.isDown(false)
			if got := len(r.log.lines(t, msgBeside)); got != 1 {
				t.Errorf("the log has the cause %d times", got)
			}
			ends()
			to.refuse(nil)
			r.clk.Advance(2 * time.Second)
			p.await(3).takes()
			r.waitsFor(p.await(1))
		})
	}
}

// TestFaultOfASource checks that a fault while a source follows a Revision ends neither the
// source nor what it has, and that the next Revision finds it in order.
func TestFaultOfASource(t *testing.T) {
	r, p := puppeteer(t, ingresstest.Kafka)
	r.activate(nil)
	p.await(1).takes()
	r.settled()
	// A source without the handles of its metrics is one that the compiler never makes.
	snap := &snapshot.Snapshot{EventSources: map[string]*snapshot.EventSource{orders: {Name: orders, Brokers: nil}}, Gateway: snapshot.Gateway{Limits: r.limits}}
	src := r.source
	src.Brokers, src.Metrics = nil, emit.NoopEventSource()
	snap.EventSources[orders] = &src
	if _, err := r.snaps.Publish(snap); err != nil {
		t.Fatal(err)
	}
	r.engine.Refresh()
	r.await("the fault", func() bool { return len(r.log.lines(t, msgFault)) == 1 })
	r.counts(p, 1)
	r.activate(nil)
	r.counts(p, 1)
	r.isDown(false)
}

// TestFaultOfAConsumerThatCloses checks that the memory and the lease of a consumer come back
// where its Close has a fault, and that the source goes on with the next one.
func TestFaultOfAConsumerThatCloses(t *testing.T) {
	r, p := puppeteer(t, ingresstest.Kafka)
	r.activate(nil)
	first := p.await(1)
	first.takes()
	first.breaks()
	r.activate(otherTopics)
	p.await(2).takes()
	r.isDown(false)
	if used, lent := r.budget.Used(), r.way.lent(); used != r.source.MaxFetchBytes || lent != 1 {
		t.Errorf("%d bytes and %d leases are taken, want those of one consumer", used, lent)
	}
	if got := len(r.log.lines(t, msgFault)); got != 1 {
		t.Errorf("the log has %d faults", got)
	}
}

// breakable returns a rig on a clock that the test can break, and that clock.
func breakable(t *testing.T, kind ingresstest.Kind) (*rig, *goroutinetest.Clock) {
	t.Helper()
	var clk *goroutinetest.Clock
	r := newRig(t, kind, func(c *Config) {
		clk = goroutinetest.NewClock(c.Clock)
		c.Clock = clk
	})
	r.activate(nil)
	r.await("the source to take messages", r.broker.Taking)
	return r, clk
}

// TestFaultBetweenTwoLooks checks that a fault of the goroutine of a source is one of the Node
// where it is none of a look at the source. The consumer of the source closes, as in the Drain
// that follows, and the message that it works on goes on to its end.
func TestFaultBetweenTwoLooks(t *testing.T) {
	eachKind(t, func(t *testing.T, kind ingresstest.Kind) {
		for name, drains := range map[string]bool{"during a Drain": true, "before it": false} {
			t.Run(name, func(t *testing.T) {
				r, clk := breakable(t, kind)
				endings := r.block()
				r.send("a")
				r.runner.Await(t, 1)
				// The source waits for a time once a second consumer did not start.
				to := newWay(r.clk, "b")
				to.refuse(errBadSecret)
				clk.BreakWait()
				r.activate(func(src *snapshot.EventSource) { src.Brokers = to })
				r.breaks()
				r.await("the consumer to close", func() bool { return len(r.orders().closing()) == 1 })
				if drains {
					r.drain()
				}
				endings <- ok()
				if drains {
					r.ended()
				} else {
					r.await("the source to be gone", func() bool { return r.orders() == nil })
				}
				if got := r.ends(emit.IngressDone); got != 1 {
					t.Errorf("%d messages are done, want the one that was at work", got)
				}
			})
		}
	})
}

// TestFaultOfALine checks that a fault is one of the Node where the log tells, at the end of a
// minute, how often something came, and that the source goes on until the Drain.
func TestFaultOfALine(t *testing.T) {
	r, clk := breakable(t, ingresstest.MQTT)
	dropped := r.broker.Consumers()[0].Subscription.Dropped
	for range 2 {
		dropped("firmware", 70<<20)
	}
	clk.Break()
	r.clk.Advance(time.Minute)
	r.breaks()
	r.send("a")
	r.confirmed()
}

// TestFaultOfAClient checks that a panic from which the client of a broker recovers has a line
// with the name of the source, and with the type and the place of the panic in the place of its
// value, and that those which follow within a minute have one line at its end.
func TestFaultOfAClient(t *testing.T) {
	r := run(t, ingresstest.Kafka, nil)
	sub := r.broker.Consumers()[0].Subscription
	for range 3 {
		if sub.Try(func() error { goroutinetest.Panic(); return nil }) == nil {
			t.Error("the client has no error of the panic")
		}
	}
	r.clk.Advance(time.Minute)
	lines := r.log.lines(t, msgFault)
	if len(lines) != 2 || lines[0]["count"] != 1.0 || lines[1]["count"] != 2.0 {
		t.Fatalf("the log has %v, want a line for the first panic and one for the two others", lines)
	}
	for _, l := range lines {
		if l["event_source"] != orders || l["panic_type"] != "string" || !strings.Contains(fmt.Sprint(l["stack"]), goroutinetest.Place) {
			t.Errorf("the log has %v, want the source, and the type and the place of the panic", l)
		}
	}
	if r.log.has(goroutinetest.Value) {
		t.Error("the log has the value of a panic")
	}
	r.send("a")
	r.confirmed()
}

// deafLog has a fault itself at each line about one.
type deafLog struct{ slog.Handler }

func (h deafLog) Handle(ctx context.Context, rec slog.Record) error {
	if rec.Message == msgFault {
		goroutinetest.Panic()
	}
	return h.Handler.Handle(ctx, rec)
}

func (h deafLog) WithAttrs(attrs []slog.Attr) slog.Handler {
	return deafLog{h.Handler.WithAttrs(attrs)}
}

// TestFaultThatTheLogDoesNotTake checks that the fault of a consumer which closes is one of the
// Node where the log cannot take it, and that the consumer has given back what it had and the
// source goes on all the same.
func TestFaultThatTheLogDoesNotTake(t *testing.T) {
	r := newRig(t, ingresstest.Kafka, func(c *Config) { c.Log = slog.New(deafLog{c.Log.Handler()}) })
	p := r.withPuppets()
	r.activate(nil)
	first := p.await(1)
	first.takes()
	first.breaks()
	r.activate(otherTopics)
	r.breaks()
	p.await(2).takes()
	r.isDown(false)
	if used, lent := r.budget.Used(), r.way.lent(); used != r.source.MaxFetchBytes || lent != 1 {
		t.Errorf("%d bytes and %d leases are taken, want those of one consumer", used, lent)
	}
}

// fetching returns a rig for a source of Kafka that fetches 1 MiB, on a Node with room for so
// many times that.
func fetching(t *testing.T, times int64) (*rig, *puppets) {
	t.Helper()
	r, p := puppeteer(t, ingresstest.Kafka)
	// A quarter of the budget is for streams alone.
	r.budget.SetTotal(times * r.source.MaxFetchBytes * 4 / 3)
	if got := r.budget.Effective() - r.budget.StreamShare(); got/r.source.MaxFetchBytes != times {
		t.Fatalf("the budget has %d bytes for the sources", got)
	}
	return r, p
}

// TestFetchedBytes checks that what a source of Kafka fetches is in the buffer budget from
// before its consumer opens until that has closed, and that the others reserve nothing.
func TestFetchedBytes(t *testing.T) {
	eachKind(t, func(t *testing.T, kind ingresstest.Kind) {
		r, p := puppeteer(t, kind)
		want := r.source.MaxFetchBytes
		p.next(true, func() error {
			if got := r.budget.Used(); got != want {
				t.Errorf("%d bytes are reserved as the consumer opens, want %d", got, want)
			}
			return nil
		})
		r.activate(nil)
		c := p.await(1)
		r.publish()
		r.waitsFor(c)
		if got := r.budget.Used(); got != want {
			t.Errorf("%d bytes are reserved while the consumer closes, want %d", got, want)
		}
		close(c.let)
		r.await("the bytes to come back", func() bool { return r.budget.Used() == 0 })
	})
}

// TestNoRoomForASecondFetch checks that the consumer of a Kafka source ends first where the
// Node has no room for a second one beside it.
func TestNoRoomForASecondFetch(t *testing.T) {
	r, p := fetching(t, 1)
	p.next(true, nil)
	r.activate(nil)
	first := p.await(1)
	first.takes()
	r.settled()
	r.activate(otherWay(r))
	r.waitsFor(first)
	r.counts(p, 1, 1)
	p.next(false, nil)
	close(first.let)
	p.await(2).takes()
	r.counts(p, 2, 1)
	if got := r.status.changes; len(got) != 0 {
		t.Errorf("the source was down: %v", got)
	}
}

// TestRoomOfAConsumerThatCloses checks that a source of Kafka waits for the memory of its own
// consumers that close, and does not count that as a try.
func TestRoomOfAConsumerThatCloses(t *testing.T) {
	r, p := fetching(t, 2)
	p.next(true, nil)
	r.activate(nil)
	first := p.await(1)
	first.takes()
	r.activate(otherWay(r))
	second := p.await(2)
	p.next(false, nil)
	r.activate(func(src *snapshot.EventSource) { src.Brokers = newWay(r.clk, "c") })
	r.waitsFor(second)
	r.counts(p, 2, 2)
	close(second.let)
	p.await(3)
	r.counts(p, 3, 2)
	if got := len(r.log.lines(t, msgBeside)); got != 0 {
		t.Errorf("the log has %d causes", got)
	}
	close(first.let)
}

// TestNoRoomAtFirst checks that a source of Kafka without room for what it fetches is down and
// tries again, at the pace at which room comes back.
func TestNoRoomAtFirst(t *testing.T) {
	r, p := fetching(t, 1)
	var other body.Account
	other.Bind(r.budget, body.Gate, 0)
	if err := other.Reserve(1); err != nil {
		t.Fatal(err)
	}
	defer other.ReleaseAll()
	r.activate(nil)
	for _, pause := range []time.Duration{250, 500, 1000, 2000, 4000, 8000, 15000, 15000} {
		r.due(pause * time.Millisecond)
	}
	r.waits(15 * time.Second)
	r.isDown(true)
	if lines := r.log.lines(t, msgStops); len(lines) != 1 || lines[0]["error"] != errNoRoom.Error() {
		t.Errorf("the log has %v", lines)
	}
	other.ReleaseAll()
	r.clk.Advance(15 * time.Second)
	p.await(1).takes()
	r.isDown(false)
}

// TestEachField checks what becomes of a message at work, and of one that waits for its next
// attempt, when one field of the source changes. What is at work goes on to its end, and a
// success counts. What waits goes back to Kafka and JetStream. To MQTT it does so only where
// the source reads something else.
func TestEachField(t *testing.T) {
	eachKind(t, func(t *testing.T, kind ingresstest.Kind) {
		changes := map[string]func(r *rig){}
		for name, change := range besides(kind) {
			changes[name] = change
		}
		elsewhere := afters(kind)
		delete(elsewhere, "protocol") // The broker of the rig has one.
		for name, change := range elsewhere {
			changes[name] = func(r *rig) { change(&r.source) }
		}
		for _, name := range slices.Sorted(maps.Keys(changes)) {
			t.Run(name, func(t *testing.T) {
				r := run(t, kind, func(src *snapshot.EventSource) {
					if kind != ingresstest.Kafka {
						src.MaxInFlight = 2
					}
				})
				work := make(chan ingress.Ending)
				n := map[string]int{}
				r.answer(func(a *ingress.Arrival) ingress.Ending {
					if string(a.Value) == "at work" {
						return <-work
					}
					r.mu.Lock()
					defer r.mu.Unlock()
					if n[string(a.Value)]++; n[string(a.Value)] == 1 {
						return broken()
					}
					return ok()
				})
				r.sendTo(0, "at work")
				r.sendTo(1, "waits")
				r.waits(time.Second)
				r.runner.Await(t, 2)
				changes[name](r)
				r.activate(nil)
				r.await("the old consumer to close", func() bool { return len(r.orders().closing()) == 1 })
				_, ends := elsewhere[name]
				if kind == ingresstest.MQTT && !ends {
					r.due(time.Second)
				}
				work <- ok()
				if kind == ingresstest.MQTT && ends {
					// The one that waits is lost, since the group has no other consumer.
					r.await("the new consumer to take messages", func() bool { return len(r.orders().closing()) == 0 && r.broker.Taking() })
				}
				r.confirmed()
				if got := r.attempts("at work"); !slices.Equal(got, []int{1}) {
					t.Errorf("the attempts of the message at work are %v", got)
				}
				want := []int{1, 1}
				if kind == ingresstest.MQTT {
					if want = []int{1, 2}; ends {
						want = []int{1}
					}
				}
				if got := r.attempts("waits"); !slices.Equal(got, want) {
					t.Errorf("the attempts of the message that waits are %v, want %v", got, want)
				}
			})
		}
	})
}

// TestManyRevisions checks a source over a Revision every 10 ms with something else in each,
// while messages come: each of them is done once.
func TestManyRevisions(t *testing.T) {
	eachKind(t, func(t *testing.T, kind ingresstest.Kind) {
		r := run(t, kind, nil)
		const revisions = 200
		for i := range revisions {
			r.sendTo(i%2, fmt.Sprint(i))
			r.activate(func(src *snapshot.EventSource) {
				switch {
				case i%23 == 0:
					otherTopics(src)
				case i%11 == 0:
					src.Brokers = newWay(r.clk, fmt.Sprint(i))
				case i%7 == 0 && kind != ingresstest.Kafka:
					src.MaxInFlight++
				case i%3 == 0:
					src.Attempts++
				case i%3 == 1:
					src.OnPoison = v1alpha1.EventPoisonActionSkip
				}
			})
			r.clk.Advance(10 * time.Millisecond)
		}
		r.confirmed()
		r.await("one consumer to be left", func() bool { return len(r.broker.Consumers()) == 1 && len(r.orders().closing()) == 0 })
		if kind != ingresstest.MQTT {
			if got := r.ends(emit.IngressDone); got != revisions {
				t.Errorf("%d messages are done, want %d", got, revisions)
			}
		}
		if got := r.ends(emit.IngressSkip) + r.ends(emit.IngressDeadLetter); got != 0 {
			t.Errorf("%d messages were poison", got)
		}
		r.isDown(false)
		if got := r.broker.Consumers()[0].Subscription; !slices.Equal(got.Topics, r.source.Topics) || got.MaxInFlight != r.source.MaxInFlight {
			t.Errorf("the last consumer reads %+v", got)
		}
	})
}

// TestConsumerHasTheGracePeriod checks that a consumer which a Revision ends is cut off after
// the time that the requests of a closing snapshot have, and not before.
func TestConsumerHasTheGracePeriod(t *testing.T) {
	r, p := puppeteer(t, ingresstest.Kafka)
	p.next(true, nil)
	r.activate(nil)
	first := p.await(1)
	r.publish()
	r.waitsFor(first)
	r.endsIn(retire.DefaultGrace)
	r.clk.Advance(retire.DefaultGrace - 1)
	if first.isCut() {
		t.Error("the consumer is cut off before its time")
	}
	r.clk.Advance(1)
	r.await("the consumer to be cut off", first.isCut)
	close(first.let)
}
