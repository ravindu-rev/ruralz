// Copyright 2027 Revington
// SPDX-License-Identifier: Apache-2.0

package eventsource

import (
	"errors"
	"slices"
	"strconv"
	"sync"
	"testing"
	"time"

	"github.com/ravindu-rev/ruralz/internal/errcode"
	"github.com/ravindu-rev/ruralz/internal/gateway/body"
	"github.com/ravindu-rev/ruralz/internal/gateway/ingress"
	"github.com/ravindu-rev/ruralz/internal/gateway/ingress/ingresstest"
	"github.com/ravindu-rev/ruralz/internal/gateway/messaging"
	"github.com/ravindu-rev/ruralz/internal/gateway/snapshot"
	"github.com/ravindu-rev/ruralz/pkg/config/v1alpha1"
)

// byHand is a message that a test gives to Work in the place of a consumer that has no
// broker. It hears how far Work is, takes the dead letter, and wants the message back once
// the source is paused at it.
type byHand struct {
	stop func()
	// done has what Work returned.
	done chan bool

	mu    sync.Mutex
	told  []string
	taken []ingress.Taken
}

// hand gives m to Work.
func (p *puppet) hand(t *testing.T, m ingress.Message) *byHand {
	stop := make(chan struct{})
	h := &byHand{stop: sync.OnceFunc(func() { close(stop) }), done: make(chan bool, 1)}
	d := &ingress.Delivery{Message: &m, Stop: stop, Pause: func(bool) {}, Tell: h.tell, Take: h.take}
	go func() { h.done <- p.Work(t.Context(), d) }()
	return h
}

func (h *byHand) tell(p ingress.Progress) {
	h.mu.Lock()
	defer h.mu.Unlock()
	h.told = append(h.told, sayProgress(&p))
	if p.Outcome == ingress.Paused {
		h.stop()
	}
}

func (h *byHand) take(l *ingress.Taken) {
	h.mu.Lock()
	defer h.mu.Unlock()
	h.taken = append(h.taken, *l)
}

// sayProgress writes p as a test wants it.
func sayProgress(p *ingress.Progress) string {
	s := strconv.Itoa(p.Attempts) + " " + strconv.Itoa(p.Last.Status)
	if p.Last.Code != "" {
		s += " " + p.Last.Code
	}
	if p.Held {
		s += " held"
	}
	s += map[ingress.Outcome]string{ingress.Done: " done", ingress.DeadLettered: " dead letter", ingress.Skipped: " skipped", ingress.Paused: " paused"}[p.Outcome]
	if p.Letter != nil {
		code, _ := errcode.CodeOf(p.Letter.Err)
		s += " for the letter " + code + p.Letter.Detail
	}
	return s
}

// returns checks what Work said of the message and that it has returned done.
func (r *rig) returns(h *byHand, done bool, want ...string) {
	r.t.Helper()
	select {
	case got := <-h.done:
		if got != done {
			r.t.Errorf("Work = %t, want %t", got, done)
		}
	case <-time.After(patience):
		r.t.Fatal("Work does not return")
	}
	h.mu.Lock()
	defer h.mu.Unlock()
	if !slices.Equal(h.told, want) {
		r.t.Errorf("Work tells %q, want %q", h.told, want)
	}
}

// TestToldOfAMessage checks what a consumer that asks for it hears of a message: each attempt
// that another one follows, what holds it back, and its outcome, which comes last.
func TestToldOfAMessage(t *testing.T) {
	coded := func(result ingress.LetterResult, code, detail string) ingress.LetterEnding {
		return ingress.LetterEnding{Result: result, Upstream: "rejected", Err: errcode.Wrap(code, errors.New("no")), Detail: detail}
	}
	sent := ingress.LetterEnding{Result: ingress.LetterSent}
	for _, tc := range []struct {
		name     string
		action   v1alpha1.EventPoisonAction
		attempts int
		headers  int
		endings  []ingress.Ending
		// letters are the ends of the tries to publish the dead letter; the zero one is a
		// fault.
		letters []ingress.LetterEnding
		waits   []time.Duration
		told    []string
		done    bool
	}{
		{name: "it succeeds", action: skip, attempts: 3, endings: []ingress.Ending{ok()}, told: []string{"1 200 done"}, done: true},
		{
			name: "it succeeds after an attempt that failed", action: skip, attempts: 3, endings: []ingress.Ending{broken(), ok()},
			waits: []time.Duration{time.Second}, told: []string{"1 502", "2 200 done"}, done: true,
		},
		{
			name: "it is held before its attempts", action: skip, attempts: 3, endings: []ingress.Ending{full(), broken(), full(), ok()},
			waits: []time.Duration{250 * time.Millisecond, time.Second, 250 * time.Millisecond},
			told:  []string{"0 503 RZ-RT-005 held", "1 502", "1 503 RZ-RT-005 held", "2 200 done"}, done: true,
		},
		{
			name: "the source skips it", action: skip, attempts: 2, endings: []ingress.Ending{broken()},
			waits: []time.Duration{time.Second}, told: []string{"1 502", "2 502 skipped"}, done: true,
		},
		{name: "it has too many headers", action: skip, attempts: 2, headers: ingress.MaxHeaders, told: []string{"0 431 RZ-RT-002 skipped"}, done: true},
		{name: "it becomes a dead letter", action: deadLetter, attempts: 2, endings: []ingress.Ending{refused()}, letters: []ingress.LetterEnding{sent}, told: []string{"1 422 dead letter"}, done: true},
		{
			name: "its dead letter is held", action: deadLetter, attempts: 2, endings: []ingress.Ending{refused()},
			letters: []ingress.LetterEnding{coded(ingress.LetterHeld, "RZ-UP-012", ""), sent}, waits: []time.Duration{250 * time.Millisecond},
			told: []string{"1 422 held for the letter RZ-UP-012", "1 422 dead letter"}, done: true,
		},
		{
			name: "its dead letter cannot be made", action: deadLetter, attempts: 2, endings: []ingress.Ending{refused()},
			letters: []ingress.LetterEnding{coded(ingress.LetterRefused, "RZ-RT-015", " messaging.key: no")}, told: []string{"1 422 paused for the letter RZ-RT-015 messaging.key: no"},
		},
		{name: "the source pauses at it", action: pauseAt, attempts: 2, endings: []ingress.Ending{refused()}, told: []string{"1 422 paused"}},
		{
			name: "the Node has a fault", action: deadLetter, attempts: 2, endings: []ingress.Ending{refused()},
			letters: []ingress.LetterEnding{{}, sent}, waits: []time.Duration{250 * time.Millisecond}, told: []string{"1 500 RZ-RT-025 held", "1 422 dead letter"}, done: true,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			eachKind(t, func(t *testing.T, kind ingresstest.Kind) {
				r, p := puppeteer(t, kind)
				r.activate(onPoison(tc.action, tc.attempts))
				c := p.await(1)
				c.takes()
				if len(tc.endings) > 0 {
					r.script(tc.endings...)
				}
				r.letters.answer(func(*ingress.Letter) ingress.LetterEnding {
					end := tc.letters[len(r.letters.sent())-1]
					if end.Result == 0 {
						panic(errors.New("no letter"))
					}
					return end
				})
				m := ingress.Message{Topic: topic, Value: []byte("a")}
				for range tc.headers {
					m.Headers = append(m.Headers, messaging.Header{Name: "a", Value: "1"})
				}
				h := c.hand(t, m)
				for _, w := range tc.waits {
					r.due(w)
				}
				r.returns(h, tc.done, tc.told...)
			})
		})
	}
}

// TestToldOfNoRoom checks what a consumer hears of a message that limits.maxBufferedBytes
// has no room for: that is before its first attempt, and for a record of Kafka, which is in
// the memory of its consumer, before its dead letter.
func TestToldOfNoRoom(t *testing.T) {
	eachKind(t, func(t *testing.T, kind ingresstest.Kind) {
		r, p := puppeteer(t, kind)
		r.budget.SetTotal(8 * body.Increment)
		r.script(refused())
		r.activate(func(src *snapshot.EventSource) {
			onPoison(deadLetter, 1)(src)
			if kind == ingresstest.Kafka {
				ofRecords(src)
			}
		})
		c := p.await(1)
		c.takes()
		var other body.Account
		other.Bind(r.budget, body.Gate, 0)
		if err := other.Reserve(8*body.Increment - r.budget.StreamShare() - r.budget.Used()); err != nil {
			t.Fatal(err)
		}
		h := c.hand(t, ingress.Message{Topic: topic, Value: []byte("a")})
		r.waits(250 * time.Millisecond)
		other.ReleaseAll()
		r.clk.Advance(250 * time.Millisecond)
		held := "0 503 RZ-RT-004 held"
		if kind == ingresstest.Kafka {
			held = "1 422 held for the letter RZ-RT-004"
		}
		r.returns(h, true, held, "1 422 dead letter")
	})
}

// TestTakenLetter checks that the dead letter of a message goes to the consumer that takes
// it, and that the one of any other consumer goes to its Upstream.
func TestTakenLetter(t *testing.T) {
	eachKind(t, func(t *testing.T, kind ingresstest.Kind) {
		r, p := puppeteer(t, kind)
		r.script(refused())
		r.letters.answer(func(l *ingress.Letter) ingress.LetterEnding {
			if l.Take != nil {
				l.Take(&ingress.Taken{Upstream: "rejected"})
			}
			return ingress.LetterEnding{Result: ingress.LetterSent}
		})
		r.activate(onPoison(deadLetter, 1))
		c := p.await(1)
		c.takes()
		h := c.hand(t, ingress.Message{Topic: topic})
		r.returns(h, true, "1 422 dead letter")
		if len(h.taken) != 1 || h.taken[0].Upstream != "rejected" {
			t.Errorf("taken are %+v, want the letter for rejected", h.taken)
		}
		if !c.Work(t.Context(), &ingress.Delivery{Message: &ingress.Message{Topic: topic}, Stop: make(chan struct{}), Pause: func(bool) {}}) {
			t.Error("the message of a consumer that takes no letters is not done")
		}
		if sent := r.letters.sent(); len(sent) != 2 || sent[1].Take != nil {
			t.Errorf("%d letters were sent, want a second one that nobody takes", len(sent))
		}
	})
}

// TestBetweenAttempts checks the pause of a Node that has one of its own: after each attempt
// that failed, whatever its answer asks for, and for no message that is held.
func TestBetweenAttempts(t *testing.T) {
	eachKind(t, func(t *testing.T, kind ingresstest.Kind) {
		const between = 10 * time.Millisecond
		r := newRig(t, kind, func(c *Config) { c.Between = between })
		r.activate(onPoison(skip, 4))
		r.await("the source to take messages", r.broker.Taking)
		later := broken()
		later.RetryAfter = 5 * time.Second
		r.script(broken(), later, full(), full(), broken(), ok())
		r.send("a")
		for _, w := range []time.Duration{between, between, 250 * time.Millisecond, 500 * time.Millisecond, between} {
			r.due(w)
		}
		r.confirmed()
		if got := r.attempts("a"); !slices.Equal(got, []int{1, 2, 3, 3, 3, 4}) {
			t.Errorf("the attempts are %v", got)
		}
	})
}
