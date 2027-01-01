// Copyright 2027 Revington
// SPDX-License-Identifier: Apache-2.0

package eventsource

import (
	"errors"
	"math"
	"net/http"
	"slices"
	"testing"
	"time"

	"github.com/ravindu-rev/ruralz/internal/gateway/body"
	"github.com/ravindu-rev/ruralz/internal/gateway/ingress"
	"github.com/ravindu-rev/ruralz/internal/gateway/ingress/ingresstest"
	"github.com/ravindu-rev/ruralz/internal/gateway/messaging"
	"github.com/ravindu-rev/ruralz/internal/gateway/snapshot"
	"github.com/ravindu-rev/ruralz/internal/telemetry/emit"
	"github.com/ravindu-rev/ruralz/pkg/config/v1alpha1"
)

const (
	pauseAt    = v1alpha1.EventPoisonActionPause
	skip       = v1alpha1.EventPoisonActionSkip
	deadLetter = v1alpha1.EventPoisonActionDeadLetter
)

// onPoison returns a change of a source to an action and a number of attempts.
func onPoison(action v1alpha1.EventPoisonAction, attempts int) func(*snapshot.EventSource) {
	return func(src *snapshot.EventSource) { src.OnPoison, src.Attempts = action, attempts }
}

// TestHowAMessageEnds holds what becomes of a message after every result at each of its
// attempts: the waits in between, the numbers of the attempts and the end that it is
// counted with.
func TestHowAMessageEnds(t *testing.T) {
	const ms = time.Millisecond
	for _, tc := range []struct {
		name     string
		action   v1alpha1.EventPoisonAction
		attempts int
		endings  []ingress.Ending
		waits    []time.Duration
		numbers  []int
		end      int
		holds    int64
	}{
		{"it succeeds", skip, 3, []ingress.Ending{ok()}, nil, []int{1}, emit.IngressDone, 0},
		{"it succeeds after one failure", skip, 3, []ingress.Ending{broken(), ok()}, []time.Duration{time.Second}, []int{1, 2}, emit.IngressDone, 0},
		{"the last attempt succeeds", skip, 3, []ingress.Ending{broken(), broken(), ok()}, []time.Duration{time.Second, 2 * time.Second}, []int{1, 2, 3}, emit.IngressDone, 0},
		{"the last attempt fails", skip, 3, []ingress.Ending{broken()}, []time.Duration{time.Second, 2 * time.Second}, []int{1, 2, 3}, emit.IngressSkip, 0},
		{"the only attempt fails", skip, 1, []ingress.Ending{broken()}, nil, []int{1}, emit.IngressSkip, 0},
		{"the last attempt fails, and a dead letter tells so", deadLetter, 2, []ingress.Ending{broken()}, []time.Duration{time.Second}, []int{1, 2}, emit.IngressDeadLetter, 0},
		{"it is poison at once", skip, 3, []ingress.Ending{refused()}, nil, []int{1}, emit.IngressSkip, 0},
		{"it is poison at the second attempt", deadLetter, 3, []ingress.Ending{broken(), refused()}, []time.Duration{time.Second}, []int{1, 2}, emit.IngressDeadLetter, 0},
		{"it is poison at the last attempt", skip, 3, []ingress.Ending{broken(), broken(), refused()}, []time.Duration{time.Second, 2 * time.Second}, []int{1, 2, 3}, emit.IngressSkip, 0},
		{"it is held before the first attempt", skip, 3, []ingress.Ending{full(), full(), ok()}, []time.Duration{250 * ms, 500 * ms}, []int{1, 1, 1}, emit.IngressDone, 1},
		{
			"a hold is no attempt, and the pace starts over after one", skip, 2,
			[]ingress.Ending{full(), full(), broken(), full(), ok()},
			[]time.Duration{250 * ms, 500 * ms, time.Second, 250 * ms},
			[]int{1, 1, 1, 2, 2},
			emit.IngressDone, 2,
		},
		{
			"it is held before the last attempt, which fails", skip, 2,
			[]ingress.Ending{broken(), full(), broken()},
			[]time.Duration{time.Second, 250 * ms},
			[]int{1, 2, 2},
			emit.IngressSkip, 1,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			eachKind(t, func(t *testing.T, kind ingresstest.Kind) {
				r := run(t, kind, onPoison(tc.action, tc.attempts))
				r.script(tc.endings...)
				r.send("a")
				for _, w := range tc.waits {
					r.due(w)
				}
				r.confirmed()
				if got := r.attempts("a"); !slices.Equal(got, tc.numbers) {
					t.Errorf("the attempts are %v, want %v", got, tc.numbers)
				}
				for end := range emit.NumIngressResults {
					want := int64(0)
					if end == tc.end {
						want = 1
					}
					if got := r.ends(end); got != want {
						t.Errorf("%d messages have the end %d, want %d", got, end, want)
					}
				}
				if got := r.holds(); got != tc.holds {
					t.Errorf("%d holds, want %d", got, tc.holds)
				}
				if got := len(r.letters.sent()); got != int(r.ends(emit.IngressDeadLetter)) {
					t.Errorf("%d dead letters", got)
				}
			})
		})
	}
}

// TestPaces holds the waits after failures and in a hold, for the shortest and the longest
// jitter.
func TestPaces(t *testing.T) {
	seconds := func(s ...float64) (d []time.Duration) {
		for _, x := range s {
			d = append(d, time.Duration(x*float64(time.Second)))
		}
		return d
	}
	for _, tc := range []struct {
		name  string
		draw  uint64
		end   ingress.Ending
		waits []time.Duration
	}{
		{"failures at least", 0, broken(), seconds(1, 2, 4, 8, 15, 15)},
		{"failures at most", math.MaxUint64, broken(), seconds(2, 4, 8, 16, 30, 30)},
		{"holds at least", 0, full(), seconds(0.25, 0.5, 1, 2, 4, 5, 5)},
		{"holds at most", math.MaxUint64, full(), seconds(0.5, 1, 2, 4, 8, 10, 10)},
	} {
		t.Run(tc.name, func(t *testing.T) {
			eachKind(t, func(t *testing.T, kind ingresstest.Kind) {
				r := run(t, kind, onPoison(skip, 100))
				r.draw.v.Store(tc.draw)
				r.script(tc.end)
				r.send("a")
				for _, w := range tc.waits {
					r.due(w)
				}
				r.runner.Await(t, len(tc.waits)+1)
			})
		})
	}
}

// TestRetryAfter checks that an answer which asks for a wait gets it, up to a minute.
func TestRetryAfter(t *testing.T) {
	for asked, want := range map[time.Duration]time.Duration{
		5 * time.Second: 5 * time.Second, time.Minute: time.Minute, 90 * time.Second: time.Minute, 0: time.Second,
	} {
		t.Run(asked.String(), func(t *testing.T) {
			r := run(t, ingresstest.Kafka, nil)
			end := broken()
			end.RetryAfter = asked
			r.script(end, ok())
			r.send("a")
			r.due(want)
			r.confirmed()
		})
	}
}

// TestLongHold checks that a message of JetStream goes back after a minute of one hold,
// for another Node, and that a source of Kafka or MQTT, which cannot give one back, holds
// it on.
func TestLongHold(t *testing.T) {
	eachKind(t, func(t *testing.T, kind ingresstest.Kind) {
		r := run(t, kind, nil)
		r.script(full())
		r.send("a")
		waited := time.Duration(0)
		for _, w := range []time.Duration{250 * time.Millisecond, 500 * time.Millisecond, time.Second, 2 * time.Second, 4 * time.Second} {
			r.due(w)
			waited += w
		}
		for waited+5*time.Second < longestHold {
			r.due(5 * time.Second)
			waited += 5 * time.Second
		}
		if held, holds := r.held(), r.holds(); held != 1 || holds != 1 {
			t.Errorf("%d messages are held in %d holds", held, holds)
		}
		tries := len(r.attempts("a"))
		if kind == ingresstest.JetStream {
			r.due(longestHold - waited)
			// It comes again at once, since there is no other Node, and is held anew.
			r.due(250 * time.Millisecond)
			if got := r.expiries(); got != 1 {
				t.Errorf("%d holds have expired", got)
			}
			if got := r.holds(); got != 2 {
				t.Errorf("%d holds", got)
			}
		} else {
			r.due(5 * time.Second)
			if got := r.expiries(); got != 0 {
				t.Errorf("%d holds have expired", got)
			}
			if got := r.holds(); got != 1 {
				t.Errorf("%d holds", got)
			}
		}
		r.runner.Await(t, tries+1)
		if got := r.held(); got != 1 {
			t.Errorf("%d messages are held", got)
		}
	})
}

// TestPause checks that a source stops at a poison message and tries it every minute until
// it succeeds, whatever fails or is held in between, and then takes the next one.
func TestPause(t *testing.T) {
	eachKind(t, func(t *testing.T, kind ingresstest.Kind) {
		r := run(t, kind, onPoison(pauseAt, 2))
		r.script(refused(), refused(), broken(), broken(), full(), full(), ok())
		r.send("a")
		r.due(pausedFor)
		if got := r.paused(); got != 1 {
			t.Errorf("%d partitions are paused", got)
		}
		if taking := r.broker.Taking(); taking != (kind == ingresstest.Kafka) {
			t.Errorf("the source takes other messages: %t", taking)
		}
		if kind != ingresstest.MQTT {
			r.send("b")
		}
		for range 3 {
			r.due(pausedFor)
		}
		r.due(250 * time.Millisecond)
		if got := r.held(); got != 1 {
			t.Errorf("%d messages are held in the pause", got)
		}
		r.due(500 * time.Millisecond)
		r.confirmed()
		if got := r.attempts("a"); !slices.Equal(got, []int{1, 2, 3, 4, 5, 5, 5}) {
			t.Errorf("the attempts are %v", got)
		}
		r.await("the source to take messages", r.broker.Taking)
		if got := r.paused(); got != 0 {
			t.Errorf("%d partitions are paused after the message succeeded", got)
		}
		if kind != ingresstest.MQTT {
			if got := r.attempts("b"); !slices.Equal(got, []int{1}) {
				t.Errorf("the attempts of the next message are %v", got)
			}
		}
		// Each cause of the pause has a line of its own.
		lines := r.log.lines(t, msgPaused)
		if len(lines) != 2 {
			t.Fatalf("the log has %d lines about the pause: %v", len(lines), lines)
		}
		for i, want := range []struct{ status, attempts float64 }{{422, 1}, {502, 3}} {
			line := lines[i]
			position, _ := line["position"].(string)
			if line["level"] != "WARN" || line["event_source"] != orders || line["topic"] != topic || line["status"] != want.status ||
				line["attempts"] != want.attempts || (position == "") != (kind == ingresstest.MQTT) {
				t.Errorf("line %d is %v", i, line)
			}
		}
		if got := len(r.log.lines(t, msgGoesOn)); got != 1 {
			t.Errorf("%d lines say that the source goes on", got)
		}
	})
}

// TestPauseInRevisions checks that each new Revision tries a message again at which the
// source is paused, and that what the Revision has for poison messages holds from then on.
func TestPauseInRevisions(t *testing.T) {
	for _, tc := range []struct {
		name    string
		change  func(*snapshot.EventSource)
		endings []ingress.Ending
		// waits come after the attempt with the new Revision, and paused is whether the
		// source is paused meanwhile.
		waits  []time.Duration
		paused int64
		end    int
	}{
		{"nothing changes, and it succeeds", nil, []ingress.Ending{refused(), ok()}, nil, 0, emit.IngressDone},
		{"nothing changes, and it stays poison", nil, []ingress.Ending{refused(), refused(), ok()}, []time.Duration{pausedFor}, 1, emit.IngressDone},
		{"to skip", onPoison(skip, 2), []ingress.Ending{refused()}, nil, 0, emit.IngressSkip},
		{"to a dead letter", onPoison(deadLetter, 2), []ingress.Ending{refused()}, nil, 0, emit.IngressDeadLetter},
		{"more attempts, in a pause", onPoison(pauseAt, 9), []ingress.Ending{refused(), broken(), ok()}, []time.Duration{pausedFor}, 1, emit.IngressDone},
		{"more attempts, to skip", onPoison(skip, 9), []ingress.Ending{refused(), broken(), ok()}, []time.Duration{2 * time.Second}, 0, emit.IngressDone},
		{"no more attempts, to skip", onPoison(skip, 2), []ingress.Ending{refused(), broken()}, nil, 0, emit.IngressSkip},
	} {
		t.Run(tc.name, func(t *testing.T) {
			eachKind(t, func(t *testing.T, kind ingresstest.Kind) {
				r := run(t, kind, onPoison(pauseAt, 2))
				r.script(tc.endings...)
				r.send("a")
				r.await("the pause", func() bool { return r.paused() == 1 })
				consumer := r.broker.Consumers()[0]
				r.activate(tc.change)
				r.runner.Await(t, 2)
				for _, w := range tc.waits {
					r.await("the source to be paused as it should", func() bool { return r.paused() == tc.paused })
					r.due(w)
				}
				r.confirmed()
				if got := r.ends(tc.end); got != 1 {
					t.Errorf("%d messages have the end %d", got, tc.end)
				}
				if got := r.broker.Consumers(); len(got) != 1 || got[0] != consumer {
					t.Error("the Revision has started another consumer")
				}
				r.await("the pause to end", func() bool { return r.paused() == 0 })
			})
		})
	}
}

// TestTwoPauses checks that a source of JetStream or MQTT counts as one paused partition,
// however many messages it is paused at, and as paused until the last of them is done.
func TestTwoPauses(t *testing.T) {
	eachKind(t, func(t *testing.T, kind ingresstest.Kind) {
		if kind == ingresstest.Kafka {
			t.Skip("each message stops its partition")
		}
		r := run(t, kind, func(src *snapshot.EventSource) { src.MaxInFlight = 2 })
		endings := r.block()
		r.send("a")
		r.send("b")
		r.runner.Await(t, 2)
		endings <- refused()
		r.await("the first pause", func() bool { return r.paused() == 1 })
		endings <- refused()
		r.await("two messages to be paused at", func() bool {
			s := &r.orders().stops
			s.mu.Lock()
			defer s.mu.Unlock()
			return s.n == 2
		})
		if got := r.paused(); got != 1 {
			t.Errorf("%d partitions are paused at two messages", got)
		}
		r.activate(nil)
		endings <- ok()
		r.await("one message to be confirmed", func() bool { return len(r.broker.Unconfirmed()) == 1 })
		if got := r.paused(); got != 1 || r.broker.Taking() {
			t.Errorf("with one message left %d partitions are paused, and the source takes messages: %t", got, r.broker.Taking())
		}
		endings <- ok()
		r.confirmed()
		r.await("the pause to end", func() bool { return r.paused() == 0 && r.broker.Taking() })
	})
}

// TestPausedPartition checks that one partition of Kafka stops at a poison message while
// the other goes on, and that two are counted as two.
func TestPausedPartition(t *testing.T) {
	r := run(t, ingresstest.Kafka, nil)
	r.answer(func(a *ingress.Arrival) ingress.Ending {
		if string(a.Value) == "poison" {
			return refused()
		}
		return ok()
	})
	r.sendTo(0, "poison")
	r.sendTo(0, "behind it")
	r.await("the pause", func() bool { return r.paused() == 1 })
	for _, value := range []string{"a", "b"} {
		r.sendTo(1, value)
	}
	r.await("the other partition to go on", func() bool { return len(r.attempts("b")) == 1 })
	r.await("its messages to be confirmed", func() bool { return len(r.broker.Unconfirmed()) == 2 })
	if got := r.attempts("behind it"); got != nil {
		t.Error("the message behind the poison one has run")
	}
	r.sendTo(1, "poison")
	r.await("the second pause", func() bool { return r.paused() == 2 })
}

// letterEnding returns how a try to publish a dead letter ends.
func letterEnding(result ingress.LetterResult, err error) ingress.LetterEnding {
	return ingress.LetterEnding{Result: result, Upstream: "rejected", Err: err}
}

var errQuota = &messaging.Error{Reason: messaging.ReasonQuota, Err: errors.New("nats: maximum bytes exceeded")}

// TestDeadLetter checks what a dead letter tells: the message as it came, and its last
// attempt with how that ended.
func TestDeadLetter(t *testing.T) {
	eachKind(t, func(t *testing.T, kind ingresstest.Kind) {
		r := run(t, kind, onPoison(deadLetter, 2))
		r.script(broken(), ingress.Ending{Status: http.StatusBadGateway, Code: "RZ-UP-011", Answer: 500, Reached: true})
		m := ingress.Message{
			Topic: topic, Key: []byte("7"), Headers: []messaging.Header{{Name: "a", Value: "1"}, {Name: "a", Value: "2"}}, Position: "orders/0/41",
		}
		r.broker.Publish(0, m)
		r.due(time.Second)
		r.confirmed()
		sent := r.letters.sent()
		if len(sent) != 1 {
			t.Fatalf("%d dead letters", len(sent))
		}
		l := sent[0]
		if l.Attempt != 2 || l.Listener != orders || l.Ending.Code != "RZ-UP-011" || l.Ending.Status != http.StatusBadGateway ||
			string(l.Key) != "7" || l.Value != nil || !slices.Equal(l.Headers, m.Headers) || l.Position != m.Position {
			t.Errorf("the dead letter is %+v of %+v", l, l.Message)
		}
	})
}

// TestHeldLetter checks that a message whose dead letter cannot be published now is held
// without another attempt and for as long as that takes, and that no message behind it in
// the partition is taken meanwhile.
func TestHeldLetter(t *testing.T) {
	eachKind(t, func(t *testing.T, kind ingresstest.Kind) {
		r := run(t, kind, onPoison(deadLetter, 1))
		r.script(refused())
		r.letters.answer(func(*ingress.Letter) ingress.LetterEnding { return letterEnding(ingress.LetterHeld, errQuota) })
		r.send("a")
		r.send("b")
		waited := time.Duration(0)
		for _, w := range []time.Duration{250 * time.Millisecond, 500 * time.Millisecond, time.Second, 2 * time.Second, 4 * time.Second} {
			r.due(w)
			waited += w
		}
		for waited < 2*longestHold {
			r.due(5 * time.Second)
			waited += 5 * time.Second
		}
		r.waits(5 * time.Second)
		if held, holds, expiries := r.held(), r.holds(), r.expiries(); held != 1 || holds != 1 || expiries != 0 {
			t.Errorf("%d messages are held in %d holds, %d of which have expired", held, holds, expiries)
		}
		if a, b := r.attempts("a"), r.attempts("b"); len(a) != 1 || b != nil {
			t.Errorf("the message has %d attempts, and the next one %d", len(a), len(b))
		}
		if got := r.paused(); got != 0 {
			t.Errorf("%d partitions are paused", got)
		}
		lines := r.log.lines(t, msgLetterHeld)
		if len(lines) != 1 || lines[0]["upstream"] != "rejected" || lines[0]["error"] != "nats: maximum bytes exceeded" || lines[0]["status"] != 422. {
			t.Errorf("the log has %v", lines)
		}
		r.letters.answer(func(*ingress.Letter) ingress.LetterEnding { return letterEnding(ingress.LetterSent, nil) })
		r.due(5 * time.Second)
		r.confirmed()
		if got := r.ends(emit.IngressDeadLetter); got != 2 {
			t.Errorf("%d messages have ended as dead letters", got)
		}
	})
}

// TestRefusedLetter checks that a dead letter that can never be published pauses the
// source, which then tries the message itself again.
func TestRefusedLetter(t *testing.T) {
	eachKind(t, func(t *testing.T, kind ingresstest.Kind) {
		r := run(t, kind, onPoison(deadLetter, 1))
		r.script(refused(), refused(), refused(), ok())
		cause := errors.New("no such overload")
		r.letters.answer(func(*ingress.Letter) ingress.LetterEnding { return letterEnding(ingress.LetterRefused, cause) })
		r.send("a")
		r.due(pausedFor)
		r.runner.Await(t, 2)
		r.waits(pausedFor)
		if got := r.paused(); got != 1 {
			t.Errorf("%d partitions are paused", got)
		}
		r.activate(nil)
		r.runner.Await(t, 3)
		r.due(pausedFor)
		r.confirmed()
		if got := r.ends(emit.IngressDone); got != 1 {
			t.Errorf("%d messages are done", got)
		}
		if got := len(r.letters.sent()); got != 3 {
			t.Errorf("%d tries to publish the dead letter", got)
		}
		lines := r.log.lines(t, msgLetterRefused)
		if len(lines) != 1 || lines[0]["upstream"] != "rejected" || lines[0]["error"] != cause.Error() {
			t.Errorf("the log has %v", lines)
		}
	})
}

// TestFailureInAPause checks that a failed attempt ends no pause, whether the source is paused
// at the message or for its dead letter: the message was poison, and only a success shows that
// it is no more.
func TestFailureInAPause(t *testing.T) {
	for name, tc := range map[string]struct {
		action  v1alpha1.EventPoisonAction
		letters int
	}{"paused at the message": {pauseAt, 0}, "paused for its dead letter": {deadLetter, 2}} {
		t.Run(name, func(t *testing.T) {
			eachKind(t, func(t *testing.T, kind ingresstest.Kind) {
				r := run(t, kind, onPoison(tc.action, 9))
				r.script(refused(), broken(), ok())
				r.letters.answer(func(*ingress.Letter) ingress.LetterEnding {
					return letterEnding(ingress.LetterRefused, errors.New("no such overload"))
				})
				r.send("a")
				r.due(pausedFor)
				r.runner.Await(t, 2)
				r.waits(pausedFor)
				if got := r.paused(); got != 1 {
					t.Errorf("%d partitions are paused after an attempt that failed", got)
				}
				if got := len(r.log.lines(t, msgGoesOn)); got != 0 {
					t.Errorf("%d lines say that the source goes on", got)
				}
				if got := len(r.letters.sent()); got != tc.letters {
					t.Errorf("%d tries to publish a dead letter, want %d", got, tc.letters)
				}
				r.clk.Advance(pausedFor)
				r.confirmed()
				if got := r.attempts("a"); !slices.Equal(got, []int{1, 2, 3}) {
					t.Errorf("the attempts are %v", got)
				}
			})
		})
	}
}

// TestHoldChangesItsCause checks that a message which waits for room and then for the Upstream
// of its dead letter is in one hold, and that the log has both causes.
func TestHoldChangesItsCause(t *testing.T) {
	eachQueue(t, func(t *testing.T, kind ingresstest.Kind) {
		r, free := tight(t, kind, 8*body.Increment, onPoison(deadLetter, 1))
		r.letters.answer(func(*ingress.Letter) ingress.LetterEnding { return letterEnding(ingress.LetterHeld, errQuota) })
		r.send(large())
		r.due(250 * time.Millisecond)
		r.waits(500 * time.Millisecond)
		free()
		r.clk.Advance(500 * time.Millisecond)
		r.due(time.Second)
		r.waits(2 * time.Second)
		if held, holds := r.held(), r.holds(); held != 1 || holds != 1 {
			t.Errorf("%d messages are held in %d holds", held, holds)
		}
		if room, letter := len(r.log.lines(t, msgNoRoom)), len(r.log.lines(t, msgLetterHeld)); room != 1 || letter != 1 {
			t.Errorf("%d lines are about the room and %d about the dead letter", room, letter)
		}
	})
}

// TestLetterInRevisions checks that what a new Revision has for poison messages holds for
// one whose dead letter waits, without another attempt.
func TestLetterInRevisions(t *testing.T) {
	for _, tc := range []struct {
		name   string
		change func(*snapshot.EventSource)
		end    int
	}{
		{"to skip", onPoison(skip, 1), emit.IngressSkip},
		{"to pause", onPoison(pauseAt, 1), emit.IngressDone},
		{"to another Upstream", func(src *snapshot.EventSource) { src.DeadLetters = "other" }, emit.IngressDeadLetter},
	} {
		t.Run(tc.name, func(t *testing.T) {
			eachKind(t, func(t *testing.T, kind ingresstest.Kind) {
				r := run(t, kind, onPoison(deadLetter, 1))
				r.script(refused(), ok())
				r.letters.answer(func(l *ingress.Letter) ingress.LetterEnding {
					if r.snaps.Active().EventSources[l.Listener].DeadLetters == "other" {
						return letterEnding(ingress.LetterSent, nil)
					}
					return letterEnding(ingress.LetterHeld, errQuota)
				})
				r.send("a")
				r.due(250 * time.Millisecond)
				r.waits(500 * time.Millisecond)
				r.activate(tc.change)
				r.due(500 * time.Millisecond)
				if tc.end == emit.IngressDone {
					r.await("the pause", func() bool { return r.paused() == 1 })
					if got := r.held(); got != 0 {
						t.Errorf("%d messages are held in the pause", got)
					}
					r.due(pausedFor)
				} else if got := len(r.attempts("a")); got != 1 {
					t.Errorf("%d attempts", got)
				}
				r.confirmed()
				if got := r.ends(tc.end); got != 1 {
					t.Errorf("%d messages have the end %d", got, tc.end)
				}
			})
		})
	}
}

// TestArrival checks what the Runner gets with an attempt.
func TestArrival(t *testing.T) {
	schemes := map[ingresstest.Kind]string{ingresstest.Kafka: "kafka", ingresstest.JetStream: "nats", ingresstest.MQTT: "mqtt"}
	eachKind(t, func(t *testing.T, kind ingresstest.Kind) {
		r := run(t, kind, nil)
		r.send("a")
		a := r.runner.Await(t, 1)[0]
		if a.Listener != orders || a.Scheme != schemes[kind] || a.Attempt != 1 || a.Device != nil || string(a.Value) != "a" {
			t.Errorf("the attempt is %+v", a)
		}
		if other := (&snapshot.Snapshot{}); a.Fits(other) {
			t.Error("the message fits a Revision without its source")
		}
	})
}
