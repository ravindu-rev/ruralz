// Copyright 2027 Revington
// SPDX-License-Identifier: Apache-2.0

package eventsource

import (
	"fmt"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/ravindu-rev/ruralz/internal/gateway/ingress"
	"github.com/ravindu-rev/ruralz/internal/gateway/ingress/ingresstest"
	"github.com/ravindu-rev/ruralz/internal/gateway/retire"
	"github.com/ravindu-rev/ruralz/internal/gateway/snapshot"
	"github.com/ravindu-rev/ruralz/internal/goroutine"
	"github.com/ravindu-rev/ruralz/internal/goroutine/goroutinetest"
	"github.com/ravindu-rev/ruralz/internal/telemetry/emit"
)

// otherWay returns a change that gives the source another way to its broker, so that a new
// consumer takes the place of the old one.
func otherWay(r *rig) func(*snapshot.EventSource) {
	return func(src *snapshot.EventSource) { src.Brokers = newWay(r.clk, "b") }
}

// otherTopics has the source read something else, so that no message of the old consumer
// has a place any more.
func otherTopics(src *snapshot.EventSource) { src.Topics = append(src.Topics, "orders/returned") }

// stage is what a message does between two attempts.
type stage struct {
	name    string
	change  func(*snapshot.EventSource)
	endings []ingress.Ending
	// waits is the pause that the message is in.
	waits time.Duration
}

func stages() []stage {
	return []stage{
		{"it waits for the next attempt", onPoison(skip, 3), []ingress.Ending{broken(), ok()}, time.Second},
		{"it is held", onPoison(skip, 3), []ingress.Ending{full(), ok()}, 250 * time.Millisecond},
		{"its dead letter waits", onPoison(deadLetter, 1), []ingress.Ending{refused(), ok()}, 250 * time.Millisecond},
		{"the source is paused at it", onPoison(pauseAt, 3), []ingress.Ending{refused(), ok()}, pausedFor},
	}
}

// TestMessageOfAnOldConsumer checks what becomes of a message between two attempts when a
// new consumer takes the place of its own. Kafka and JetStream have it back at once, and the
// new one begins with its first attempt. One of MQTT goes on where it is, with all that it
// needs.
func TestMessageOfAnOldConsumer(t *testing.T) {
	for _, st := range stages()[:3] {
		t.Run(st.name, func(t *testing.T) {
			eachKind(t, func(t *testing.T, kind ingresstest.Kind) {
				r := run(t, kind, st.change)
				r.script(st.endings...)
				held := true
				r.letters.answer(func(*ingress.Letter) ingress.LetterEnding {
					if held {
						held = false
						return letterEnding(ingress.LetterHeld, errQuota)
					}
					return letterEnding(ingress.LetterSent, nil)
				})
				r.send("a")
				r.waits(st.waits)
				old := r.broker.Consumers()[0]
				r.activate(otherWay(r))
				r.await("the new consumer to take messages", func() bool {
					return slices.ContainsFunc(r.broker.Consumers(), func(c *ingresstest.Consumer) bool { return c != old })
				})
				want := []int{1, 1}
				if kind == ingresstest.MQTT {
					if got := len(r.attempts("a")); got != 1 {
						t.Errorf("%d attempts before the next one is due", got)
					}
					r.due(st.waits)
					switch {
					case st.endings[0] == broken():
						want = []int{1, 2}
					case st.endings[0] == refused():
						want = []int{1}
					}
				}
				r.confirmed()
				if got := r.attempts("a"); !slices.Equal(got, want) {
					t.Errorf("the attempts are %v, want %v", got, want)
				}
				r.await("the old consumer to be gone", func() bool { return len(r.broker.Consumers()) == 1 })
				if got := r.broker.Consumers()[0]; got == old {
					t.Error("the old consumer is still there")
				}
			})
		})
	}
}

// TestPauseOfAnOldConsumer checks that a message at which the source is paused goes back
// from every broker when a new consumer takes the place of its own. The source is paused at
// it again then.
func TestPauseOfAnOldConsumer(t *testing.T) {
	eachKind(t, func(t *testing.T, kind ingresstest.Kind) {
		r := run(t, kind, nil)
		r.script(refused())
		r.send("a")
		r.waits(pausedFor)
		old := r.broker.Consumers()[0]
		r.activate(otherWay(r))
		r.await("the message to come to the new consumer", func() bool {
			c := r.broker.Consumers()
			return len(c) == 1 && c[0] != old && len(r.orders().closing()) == 0 && r.paused() == 1
		})
		// The Revision may have had it tried in the old one as well.
		got := r.attempts("a")
		if n := len(got); n < 2 || got[0] != 1 || got[n-1] != 1 {
			t.Errorf("the attempts are %v, want the first one again in the new consumer", got)
		}
	})
}

// TestMessageWithoutAPlace checks that a message between two attempts goes back at once, in
// no time, when a Revision has the source read something else. Only then the new consumer
// begins, which gets it from the broker.
func TestMessageWithoutAPlace(t *testing.T) {
	for _, st := range stages() {
		t.Run(st.name, func(t *testing.T) {
			eachKind(t, func(t *testing.T, kind ingresstest.Kind) {
				r := run(t, kind, st.change)
				r.script(st.endings...)
				r.letters.answer(func(*ingress.Letter) ingress.LetterEnding { return letterEnding(ingress.LetterHeld, errQuota) })
				r.send("a")
				r.waits(st.waits)
				old := r.broker.Consumers()[0]
				r.activate(otherTopics)
				r.await("the new consumer to take messages", func() bool {
					c := r.broker.Consumers()
					return len(c) == 1 && c[0] != old && len(c[0].Subscription.Topics) == 2
				})
				// That of an MQTT broker went to nobody, since the group had no consumer.
				r.confirmed()
				want := []int{1, 1}
				if kind == ingresstest.MQTT {
					want = []int{1}
				}
				if got := r.attempts("a"); !slices.Equal(got, want) {
					t.Errorf("the attempts are %v, want %v", got, want)
				}
			})
		})
	}
}

// TestAttemptOfAnOldConsumer checks that an attempt which is under way when its consumer
// closes goes on to its end, and that a success counts. After a failure the message goes
// back, but to MQTT, where its next attempt follows in the old consumer.
func TestAttemptOfAnOldConsumer(t *testing.T) {
	for name, tc := range map[string]struct {
		end ingress.Ending
		// numbers are those of its attempts, and atHome those in a consumer of MQTT.
		numbers, atHome []int
		waits           time.Duration
	}{
		"it succeeds":     {ok(), []int{1}, []int{1}, 0},
		"it fails":        {broken(), []int{1, 1}, []int{1, 2}, time.Second},
		"it is held":      {full(), []int{1, 1}, []int{1, 1}, 250 * time.Millisecond},
		"it is poison":    {refused(), []int{1, 1}, []int{1}, 0},
		"it runs nowhere": {ingress.Ending{Superseded: true}, []int{1, 1}, nil, 0},
	} {
		t.Run(name, func(t *testing.T) {
			eachKind(t, func(t *testing.T, kind ingresstest.Kind) {
				if kind == ingresstest.MQTT && tc.atHome == nil {
					t.Skip("the message fits the Revision, so nothing but another one can have it run")
				}
				r := run(t, kind, onPoison(skip, 3))
				endings := r.block()
				r.send("a")
				r.runner.Await(t, 1)
				r.activate(otherWay(r))
				r.await("the old consumer to close", func() bool { return len(r.orders().closing()) == 1 })
				endings <- tc.end
				want := tc.numbers
				if kind == ingresstest.MQTT {
					want = tc.atHome
					if tc.waits > 0 {
						r.due(tc.waits)
					}
				}
				if len(want) > 1 {
					endings <- ok()
				}
				r.confirmed()
				if got := r.attempts("a"); !slices.Equal(got, want) {
					t.Errorf("the attempts are %v, want %v", got, want)
				}
				if done, skips := r.ends(emit.IngressDone), r.ends(emit.IngressSkip); done+skips != 1 || skips == 1 != (kind == ingresstest.MQTT && tc.end == refused()) {
					t.Errorf("%d messages are done and %d skipped", done, skips)
				}
			})
		})
	}
}

// TestAttemptWithoutAPlace checks that an attempt goes on to its end, and its success
// counts, when a Revision has the source read something else, and that the new consumer
// begins only after that.
func TestAttemptWithoutAPlace(t *testing.T) {
	eachKind(t, func(t *testing.T, kind ingresstest.Kind) {
		for name, end := range map[string]ingress.Ending{"it succeeds": ok(), "it fails": broken(), "it is poison": refused()} {
			t.Run(name, func(t *testing.T) {
				r := run(t, kind, onPoison(skip, 3))
				endings := r.block()
				r.send("a")
				r.runner.Await(t, 1)
				r.activate(otherTopics)
				r.await("the old consumer to close", func() bool { return len(r.orders().closing()) == 1 })
				if got := len(r.broker.Consumers()); got > 1 || got == 1 && kind != ingresstest.MQTT {
					t.Errorf("%d consumers are open while the old one ends", got)
				}
				endings <- end
				r.await("the new consumer to take messages", func() bool {
					c := r.broker.Consumers()
					return len(c) == 1 && len(c[0].Subscription.Topics) == 2
				})
				want := int64(0)
				if end == ok() {
					want = 1
				}
				if kind != ingresstest.MQTT && end != ok() {
					// The message comes again to the new one.
					endings <- ok()
					want = 1
				}
				r.confirmed()
				if got := r.ends(emit.IngressDone); got != want {
					t.Errorf("%d messages are done, want %d", got, want)
				}
				if got := r.ends(emit.IngressSkip); got != 0 {
					t.Errorf("%d messages are skipped by a Revision that has no place for them", got)
				}
			})
		}
	})
}

// TestGracePeriod checks that the messages of an old consumer have as long as the requests
// of a snapshot that closes. After that an attempt is cut off, and the message goes back.
func TestGracePeriod(t *testing.T) {
	eachKind(t, func(t *testing.T, kind ingresstest.Kind) {
		r := run(t, kind, nil)
		endings := r.block()
		r.send("a")
		r.runner.Await(t, 1)
		r.activate(otherWay(r))
		r.endsIn(retire.DefaultGrace)
		r.clk.Advance(retire.DefaultGrace - time.Second)
		if got := len(r.orders().closing()); got != 1 {
			t.Errorf("%d consumers are on their way out a second before the grace period ends", got)
		}
		r.clk.Advance(time.Second)
		r.runner.Await(t, 2)
		endings <- ok()
		r.confirmed()
		if got := r.attempts("a"); !slices.Equal(got, []int{1, 1}) {
			t.Errorf("the attempts are %v", got)
		}
		r.await("the old consumer to be gone", func() bool { return len(r.orders().closing()) == 0 })
	})
}

// TestGracePeriodOfManyAttempts checks that the grace period ends the attempts that a
// message has in a closing consumer of MQTT.
func TestGracePeriodOfManyAttempts(t *testing.T) {
	const grace = 20 * time.Second
	r := newRig(t, ingresstest.MQTT, func(c *Config) { c.Grace = grace })
	r.activate(onPoison(skip, 100))
	r.await("the source to take messages", r.broker.Taking)
	r.script(broken())
	r.send("a")
	r.waits(time.Second)
	r.activate(otherWay(r))
	r.endsIn(grace)
	for _, w := range []time.Duration{1, 2, 4, 8} {
		r.due(w * time.Second)
	}
	r.waits(15 * time.Second)
	r.script(ok())
	r.clk.Advance(5 * time.Second)
	r.confirmed()
	if got := r.attempts("a"); !slices.Equal(got, []int{1, 2, 3, 4, 5, 1}) {
		t.Errorf("the attempts are %v, want five in the old consumer and the first one in the new", got)
	}
}

// TestSupersededOnTheWay checks that a message goes on with its consumer where the Runner
// had a Revision without a place for it, which another one that has it followed at once. It
// was no attempt and no hold.
func TestSupersededOnTheWay(t *testing.T) {
	eachKind(t, func(t *testing.T, kind ingresstest.Kind) {
		r := run(t, kind, nil)
		consumer := r.broker.Consumers()[0]
		r.script(broken(), ingress.Ending{Superseded: true}, ok())
		r.send("a")
		r.due(time.Second)
		r.runner.Await(t, 2)
		r.activate(nil)
		r.confirmed()
		if got := r.attempts("a"); !slices.Equal(got, []int{1, 2, 2}) {
			t.Errorf("the attempts are %v", got)
		}
		if got := r.broker.Consumers(); len(got) != 1 || got[0] != consumer {
			t.Error("the consumer has changed")
		}
		if got := r.holds(); got != 0 {
			t.Errorf("%d holds", got)
		}
	})
}

// TestPartitionMoves checks that a message whose partition goes to another Node goes back in
// each of its stages, and that no other partition feels it.
func TestPartitionMoves(t *testing.T) {
	for _, st := range stages() {
		t.Run(st.name, func(t *testing.T) {
			r := run(t, ingresstest.Kafka, st.change)
			r.script(st.endings...)
			r.letters.answer(func(*ingress.Letter) ingress.LetterEnding { return letterEnding(ingress.LetterHeld, errQuota) })
			r.send("a")
			r.waits(st.waits)
			r.broker.Move(0)
			r.confirmed()
			if got := r.attempts("a"); !slices.Equal(got, []int{1, 1}) {
				t.Errorf("the attempts are %v", got)
			}
		})
	}
}

// TestRunnerPanics checks that an attempt with a fault of the Node is a failed one, and that
// the log has the fault without what it said, which may be of the message.
func TestRunnerPanics(t *testing.T) {
	eachKind(t, func(t *testing.T, kind ingresstest.Kind) {
		r := run(t, kind, nil)
		n := 0
		r.answer(func(a *ingress.Arrival) ingress.Ending {
			if n++; n == 1 {
				panic("the value " + string(a.Value))
			}
			return ok()
		})
		r.send("secret")
		r.due(time.Second)
		r.confirmed()
		if got := r.attempts("secret"); !slices.Equal(got, []int{1, 2}) {
			t.Errorf("the attempts are %v", got)
		}
		lines := r.log.lines(t, msgFault)
		if len(lines) != 1 || lines[0]["panic_type"] != "string" || lines[0]["level"] != "ERROR" || lines[0]["event_source"] != orders {
			t.Errorf("the log has %v", lines)
		}
		if r.log.has("secret") {
			t.Error("the log has the value of a message")
		}
	})
}

// TestFaultOfAnotherGoroutine checks that the log has the type and the stack of a fault as
// they were where it happened, also when the attempt had to wait for that goroutine.
func TestFaultOfAnotherGoroutine(t *testing.T) {
	r := run(t, ingresstest.Kafka, nil)
	n := 0
	r.answer(func(*ingress.Arrival) ingress.Ending {
		if n++; n == 1 {
			var work goroutine.Group
			defer work.Wait()
			work.Go(goroutinetest.Panic)
		}
		return ok()
	})
	r.send("a")
	r.due(time.Second)
	r.confirmed()
	lines := r.log.lines(t, msgFault)
	if len(lines) != 1 || lines[0]["panic_type"] != "string" || !strings.Contains(fmt.Sprint(lines[0]["stack"]), goroutinetest.Place) {
		t.Errorf("the log has %v, want the type and the place of the fault", lines)
	}
}

// TestLettersPanic checks that a fault while a dead letter goes out holds the message, and
// that the letter is tried again without another attempt.
func TestLettersPanic(t *testing.T) {
	eachKind(t, func(t *testing.T, kind ingresstest.Kind) {
		r := run(t, kind, onPoison(deadLetter, 1))
		r.script(refused())
		n := 0
		r.letters.answer(func(*ingress.Letter) ingress.LetterEnding {
			if n++; n == 1 {
				panic("no such map")
			}
			return letterEnding(ingress.LetterSent, nil)
		})
		r.send("a")
		r.waits(250 * time.Millisecond)
		if got := r.held(); got != 1 {
			t.Errorf("%d messages are held", got)
		}
		r.clk.Advance(250 * time.Millisecond)
		r.confirmed()
		if attempts, letters := len(r.attempts("a")), len(r.letters.sent()); attempts != 1 || letters != 2 {
			t.Errorf("%d attempts and %d tries of the letter", attempts, letters)
		}
	})
}

// TestFaultBetweenTwoTries checks that a fault which no try of a message can hold ends that
// message alone: it goes back, to Kafka once its consumer wants it, and the source goes on.
func TestFaultBetweenTwoTries(t *testing.T) {
	eachKind(t, func(t *testing.T, kind ingresstest.Kind) {
		r := run(t, kind, nil)
		r.script(broken(), ok())
		// One fault ends the attempt, and the next one the hold after it.
		r.draw.faults.Store(2)
		r.send("a")
		r.await("the faults", func() bool { return r.draw.faults.Load() <= 0 && len(r.log.lines(t, msgFault)) > 0 })
		if kind == ingresstest.Kafka {
			if got := r.attempts("a"); !slices.Equal(got, []int{1}) {
				t.Errorf("the attempts are %v before the consumer wants the message back", got)
			}
			r.broker.Move(0)
		}
		r.confirmed()
		want := []int{1, 1}
		if kind == ingresstest.MQTT {
			// Nobody else was in the group when the connection ended.
			want = []int{1}
		}
		if got := r.attempts("a"); !slices.Equal(got, want) {
			t.Errorf("the attempts are %v, want %v", got, want)
		}
		r.await("the source to take messages", r.broker.Taking)
		r.send("b")
		r.confirmed()
		if got := r.attempts("b"); !slices.Equal(got, []int{1}) {
			t.Errorf("the attempts of the next message are %v", got)
		}
	})
}

// TestDropped checks that each message that the consumer reads past is counted, and that
// the log tells of it at most once a minute, with how many there were.
func TestDropped(t *testing.T) {
	r := run(t, ingresstest.MQTT, nil)
	dropped := r.broker.Consumers()[0].Subscription.Dropped
	for n := range 3 {
		dropped("firmware", 70<<20+int64(n))
	}
	if got := r.ends(emit.IngressDropped); got != 3 {
		t.Errorf("%d messages are counted as dropped", got)
	}
	r.clk.Advance(time.Minute)
	lines := r.log.lines(t, msgDropped)
	if len(lines) != 2 {
		t.Fatalf("the log has %v", lines)
	}
	for i, want := range []struct{ bytes, count float64 }{{70 << 20, 1}, {70<<20 + 2, 2}} {
		line := lines[i]
		if line["level"] != "WARN" || line["event_source"] != orders || line["topic"] != "firmware" || line["bytes"] != want.bytes || line["count"] != want.count {
			t.Errorf("line %d is %v", i, line)
		}
	}
}
