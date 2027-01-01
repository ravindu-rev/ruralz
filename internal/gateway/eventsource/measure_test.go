// Copyright 2027 Revington
// SPDX-License-Identifier: Apache-2.0

package eventsource

import (
	"errors"
	"slices"
	"testing"

	"github.com/ravindu-rev/ruralz/internal/gateway/ingress"
	"github.com/ravindu-rev/ruralz/internal/gateway/ingress/ingresstest"
	"github.com/ravindu-rev/ruralz/internal/gateway/snapshot"
)

// lag checks what the source has as its lag in each Revision so far, oldest first, once it
// has settled. An empty text is no series.
func (r *rig) lag(want ...string) {
	r.t.Helper()
	r.settled()
	if got := r.lags(); !slices.Equal(got, want) {
		r.t.Errorf("the source has the lags %q in its Revisions, want %q", got, want)
	}
}

// TestLag checks that a source has as its lag what nobody is done with at its broker, the
// messages that it works on included, and none where its broker never says that.
func TestLag(t *testing.T) {
	eachKind(t, func(t *testing.T, kind ingresstest.Kind) {
		r := run(t, kind, nil)
		want := func(lag string) {
			t.Helper()
			if kind == ingresstest.MQTT {
				lag = ""
			}
			r.lag(lag)
		}
		want("0")
		ends := r.block()
		for _, value := range []string{"first", "second", "third"} {
			r.send(value)
		}
		want("3")
		for _, lag := range []string{"2", "1", "0"} {
			left := len(r.broker.Unconfirmed()) - 1
			ends <- ok()
			r.await("the message to be confirmed", func() bool { return len(r.broker.Unconfirmed()) == left })
			want(lag)
		}
	})
}

// TestLagWithoutABroker checks that a source which reads nothing has no lag rather than 0.
func TestLagWithoutABroker(t *testing.T) {
	r := run(t, ingresstest.JetStream, nil)
	r.block()
	r.send("first")
	r.lag("1")
	r.broker.Stop(nil)
	r.await("the source to be down", func() bool { return len(r.status.down()) == 1 })
	r.lag("")
	r.broker.Start()
	r.await("the source to take messages", func() bool { return len(r.status.down()) == 0 })
	r.lag("1")
}

// TestLagGetsOld checks that a source has no lag once its consumer does not know it any
// more.
func TestLagGetsOld(t *testing.T) {
	r, p := puppeteer(t, ingresstest.Kafka)
	r.activate(nil)
	c := p.await(1)
	r.lag("")
	c.takes()
	c.knows(7)
	r.lag("7")
	c.knows(-1)
	r.lag("")
}

// TestLagInRevisions checks that a Hot Reload takes the lag over to the source of the new
// Revision, and leaves none with the old one.
func TestLagInRevisions(t *testing.T) {
	r, p := puppeteer(t, ingresstest.Kafka)
	r.activate(nil)
	c := p.await(1)
	c.takes()
	c.knows(7)
	r.lag("7")
	r.activate(func(src *snapshot.EventSource) { src.Attempts++ })
	r.lag("", "7")
	r.publish()
	r.waitsFor(c)
	r.lag("", "")
}

// TestLagOfTwoConsumers checks that the consumer which counts says the lag of a source: not
// the one that is to take its place, and none that is on its way out.
func TestLagOfTwoConsumers(t *testing.T) {
	r, p := puppeteer(t, ingresstest.JetStream)
	p.next(true, nil)
	r.activate(nil)
	first := p.await(1)
	first.takes()
	first.knows(7)
	r.activate(otherWay(r))
	second := p.await(2)
	second.knows(9)
	r.lag("", "7")
	second.takes()
	r.waitsFor(first)
	r.lag("", "9")
	second.knows(-1)
	r.lag("", "")
	// A group that reads something else begins once the consumers of the other one are gone.
	r.activate(func(src *snapshot.EventSource) { src.Group = "another" })
	r.waitsFor(second)
	second.knows(9)
	r.lag("", "", "")
	close(first.let)
	close(second.let)
	third := p.await(3)
	third.takes()
	third.knows(1)
	r.lag("", "", "1")
	close(third.let)
}

// TestLagInADrain checks that a source which ends has no lag, though its consumer is not
// closed yet.
func TestLagInADrain(t *testing.T) {
	r, p := puppeteer(t, ingresstest.Kafka)
	p.next(true, nil)
	r.activate(nil)
	c := p.await(1)
	c.takes()
	c.knows(7)
	r.lag("7")
	r.engine.Drain(r.clk.Now().Add(2 * ingress.LeaveTime))
	r.waitsFor(c)
	r.lag("")
	close(c.let)
}

// TestLagOfSourcesBesideAFault checks that a fault while one source says its lag leaves that
// one without, and the others with theirs.
func TestLagOfSourcesBesideAFault(t *testing.T) {
	r, p := puppeteer(t, ingresstest.Kafka)
	other := r.source
	other.Name = "invoices"
	r.publish(r.source, other)
	p.await(2)
	all := p.opened()
	for _, c := range all {
		c.takes()
		c.knows(7)
	}
	r.lag("7", "7")
	c := all[0]
	c.mu.Lock()
	c.broken = errors.New("no such map")
	c.mu.Unlock()
	got := r.lags()
	slices.Sort(got)
	if !slices.Equal(got, []string{"", "7"}) {
		t.Errorf("the sources have the lags %q, want that of the one without a fault", got)
	}
	if lines := r.log.lines(t, msgFault); len(lines) != 1 {
		t.Errorf("the log has %v, want the fault once", lines)
	}
}
