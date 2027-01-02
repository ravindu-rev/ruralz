// Copyright 2027 Revington
// SPDX-License-Identifier: Apache-2.0

package nats

import (
	"math"
	"sync/atomic"
	"testing"
	"testing/synctest"

	"github.com/ravindu-rev/ruralz/internal/gateway/ingress"
	"github.com/ravindu-rev/ruralz/internal/gateway/ingress/ingresstest"
	"github.com/ravindu-rev/ruralz/internal/gateway/messaging/wire/wiretest"
	"github.com/ravindu-rev/ruralz/pkg/config/v1alpha1"
)

// waits fails the test unless the source says at once that so many messages wait.
func waits(t *testing.T, r *ingresstest.Reader, want int64, when string) {
	t.Helper()
	if got, known := r.Lag(); !known || got != want {
		t.Errorf("Lag = %d, %t %s, want %d", got, known, when, want)
	}
}

// What waits is what the server has still to deliver and what is out there without a
// confirmation, at any Node. Each message and each confirmation has a part of that, and the
// answer to a question all of it.
func TestHowManyMessagesWait(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		j := newJet(t, "a:1")
		j.counts = countsOf(7, 5, 2) // Other Nodes have two of them.
		b := j.bench("a:1")
		b.Subscription.MaxInFlight = 4
		r := ingresstest.Read(t, b)
		j.next()
		j.passes(lasts)
		r.Connected(t)
		waits(t, r, 7, "before the first message")
		j.open.counted(8, 1, 8, 4, "first")
		first := r.Next(t)
		waits(t, r, 7, "while Work has the first message")
		first.End(true)
		w := j.word(8, "+ACK")
		waits(t, r, 7, "before the server has heard that the message is done")
		w.confirm()
		r.Waiting(t, 6)
		j.open.counted(3, 2, 9, 4, "again")
		r.Next(t)
		waits(t, r, 6, "with a message that came again, which was out there before")
		j.open.counted(9, 1, 12, 1, "after those of others")
		r.Next(t)
		waits(t, r, 4, "with fewer messages to deliver and one more out there")
		// The server alone knows what the other Nodes have done since.
		j.set(func() { j.counts = countsOf(20, 100, 50) })
		j.passes(ingress.LagPace)
		r.Waiting(t, 150)
		j.open.counted(10, 1, 20, 101, "late")
		r.Next(t)
		waits(t, r, 150, "with a message that the answer has counted")
		// No number is more than others can be added to.
		j.set(func() { j.counts = countsOf(math.MaxUint64, math.MaxUint64, math.MaxUint64) })
		j.passes(ingress.LagPace)
		r.Pass(t, "sure that very many messages wait", func() bool {
			n, known := r.Lag()
			return known && n > math.MaxInt64/2
		})
	})
}

// A source asks at a fixed pace what waits, also while it is paused and gets no message,
// and not while it has no durable consumer or closes.
func TestHowOftenASourceAsksWhatWaits(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		j := newJet(t, "a:1")
		var asked atomic.Int64
		answers := func(h *host, line string) {
			asked.Add(1)
			h.reply(line, `{"created":"2027-01-01T00:00:00Z"`+countsOf(1, 0, uint64(asked.Load()))+`,"config":`+fitting+`}`) //nolint:gosec // G115: a few questions.
		}
		j.info = answers
		r := ingresstest.Read(t, j.bench("a:1"))
		r.Connected(t)
		r.Waiting(t, 1)
		const paces, paused = 18, 2
		var poison *ingresstest.Item
		// keeps has the Node keep the message, of which it says at each pace that it works on it,
		// and now and then once more.
		keeps := func() {
			t.Helper()
			j.word(1, "+WPI").confirm()
			for len(j.told) > 0 {
				(<-j.told).confirm()
			}
		}
		j.next()
		for n := range paces {
			if n == paused {
				j.open.counted(1, 1, 1, paused, "poison")
				poison = r.Next(t)
				poison.Pause(true)
			}
			if poison != nil {
				j.due(ingress.LagPace)
				keeps()
			} else {
				j.passes(ingress.LagPace)
			}
			r.Waiting(t, int64(n)+2)
		}
		if got := asked.Load(); got != paces+1 {
			t.Errorf("the source asked %d times in %d paces, want once for each and at the beginning", got, paces)
		}
		closed := r.Closing(t.Context())
		r.Unsure(t, "once it closes")
		for range 3 {
			j.due(ingress.LagPace)
			keeps()
		}
		if got := asked.Load(); got != paces+1 {
			t.Error("a closing source asked what waits")
		}
		poison.End(true)
		for over := false; !over; {
			w := wiretest.Soon(t, j.told, "the end of the message")
			over = w.word == "+ACK" // It may have been about to renew it.
			w.confirm()
		}
		wiretest.Soon(t, closed, "the end of Close")
	})
}

// An answer that says nothing of the durable consumer is no news of the source, whose
// number nobody hears once it is too old. The next answer that says it counts.
func TestAnswersWithoutWhatWaits(t *testing.T) {
	for name, answer := range map[string]func(h *host, line string){
		"an error": func(h *host, line string) {
			h.reply(line, `{"error":{"code":503,"err_code":10008,"description":"JetStream system temporarily unavailable"}}`)
		},
		"another durable consumer": func(h *host, line string) {
			h.reply(line, `{"created":"2027-01-02T00:00:00Z"`+countsOf(0, 9, 9)+`,"config":`+fitting+`}`)
		},
		"what nobody can read": func(h *host, line string) { h.reply(line, `{"num_pending":`) },
		"that nobody listens":  func(h *host, line string) { h.reply(line, "NATS/1.0 503\r\n\r\n") },
		"nothing":              func(*host, string) {},
	} {
		t.Run(name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				j := newJet(t, "a:1")
				j.counts = countsOf(0, 0, 3)
				r := ingresstest.Read(t, j.bench("a:1"))
				r.Connected(t)
				waits(t, r, 3, "at the beginning")
				j.set(func() { j.info = answer })
				j.due(ingress.LagPace)
				j.due(ingress.LagAge - ingress.LagPace)
				j.armed(ingress.LagPace)
				waits(t, r, 3, "for as long as the number may be old")
				j.st.Clock.Pass(1)
				r.Unsure(t, "since too long ago")
				j.set(func() { j.info, j.counts = nil, countsOf(0, 0, 4) })
				j.due(ingress.LagPace - 1)
				r.Waiting(t, 4)
				if all := r.States(); len(all) != 1 {
					t.Errorf("the source told %v, want that it is connected all the time", all)
				}
			})
		})
	}
}

// What waits at a durable consumer goes with it: the number is that of the one which takes
// its place.
func TestHowManyMessagesWaitAtANewConsumer(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		o := newOrders(t)
		b := o.bench()
		b.Subscription.Start = v1alpha1.EventStartLatest
		r := ingresstest.Read(t, b)
		r.Connected(t)
		o.send("1", "2", "3")
		r.Waiting(t, 3)
		i, born := r.Next(t), o.info().Created
		o.delete()
		r.Pass(t, "at a new consumer", func() bool { n := o.info(); return n != nil && !n.Created.Equal(born) })
		r.Waiting(t, 0) // It begins behind all of them.
		i.End(true)
		o.send("4", "5")
		r.Waiting(t, 2)
	})
}
