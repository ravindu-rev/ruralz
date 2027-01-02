// Copyright 2027 Revington
// SPDX-License-Identifier: Apache-2.0

package eventsource

import (
	"slices"
	"strings"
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

// largest is the largest value that a request takes in the tests of the memory.
const largest = 2 * body.Increment

// large is the value of a message that is poison for its size, and takes three increments
// of the buffer budget.
func large() string { return strings.Repeat("x", largest+1) }

// eachQueue runs f for the kinds of brokers whose messages are reserved one by one.
func eachQueue(t *testing.T, f func(t *testing.T, kind ingresstest.Kind)) {
	t.Helper()
	eachKind(t, func(t *testing.T, kind ingresstest.Kind) {
		if kind == ingresstest.Kafka {
			t.Skip("the records of a source are in its maxFetchBytes")
		}
		f(t, kind)
	})
}

// tight returns a rig whose source takes messages, on a Node whose budget has total bytes,
// of which something else has taken all that gates may. The Runner refuses a value over the
// limit, as the request handler does. free gives the room back.
func tight(t *testing.T, kind ingresstest.Kind, total int64, change func(*snapshot.EventSource)) (r *rig, free func()) {
	t.Helper()
	r = newRig(t, kind, nil)
	r.limits.MaxRequestBodyBytes = largest
	r.budget.SetTotal(total)
	r.answer(func(a *ingress.Arrival) ingress.Ending {
		if int64(len(a.Value)) > r.snaps.Active().Gateway.Limits.MaxRequestBodyBytes {
			return tooLarge()
		}
		return ok()
	})
	r.activate(change)
	r.await("the source to take messages", r.broker.Taking)
	var other body.Account
	other.Bind(r.budget, body.Gate, 0)
	if err := other.Reserve(total - r.budget.StreamShare() - r.budget.Used()); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(other.ReleaseAll)
	return r, other.ReleaseAll
}

func tooLarge() ingress.Ending { return ingress.Ending{Status: 413, Code: "RZ-RT-003"} }

// TestNoRoom checks that a message without room in the buffer budget waits for it without
// an attempt, and that the budget has it from the first attempt to its end.
func TestNoRoom(t *testing.T) {
	eachQueue(t, func(t *testing.T, kind ingresstest.Kind) {
		r, free := tight(t, kind, 8*body.Increment, nil)
		r.send(strings.Repeat("a", body.Increment+1))
		r.due(250 * time.Millisecond)
		r.waits(500 * time.Millisecond)
		if got := len(r.runner.Arrivals()); got != 0 {
			t.Errorf("%d attempts without room", got)
		}
		if held, holds := r.held(), r.holds(); held != 1 || holds != 1 {
			t.Errorf("%d messages are held in %d holds", held, holds)
		}
		free()
		endings := r.block()
		r.due(500 * time.Millisecond)
		r.runner.Await(t, 1)
		if got := r.budget.Used(); got != 2*body.Increment {
			t.Errorf("%d bytes are reserved for the message", got)
		}
		endings <- broken()
		r.waits(time.Second)
		if got := r.budget.Used(); got != 2*body.Increment {
			t.Errorf("%d bytes are reserved between two attempts", got)
		}
		r.clk.Advance(time.Second)
		endings <- ok()
		r.confirmed()
		r.await("its bytes to come back", func() bool { return r.budget.Used() == 0 })
		lines := r.log.lines(t, msgNoRoom)
		if len(lines) != 1 || lines[0]["topic"] != topic {
			t.Errorf("the log has %v", lines)
		}
	})
}

// TestNoRoomForLong checks that JetStream gets a message back that had no room for a
// minute, and that no attempt of it was made.
func TestNoRoomForLong(t *testing.T) {
	r, free := tight(t, ingresstest.JetStream, 8*body.Increment, nil)
	r.send("a")
	r.waits(250 * time.Millisecond)
	r.clk.Advance(longestHold)
	r.await("the hold to expire", func() bool { return r.expiries() == 1 })
	r.await("the message to be held anew", func() bool { return r.holds() == 2 && r.held() == 1 })
	if got := len(r.runner.Arrivals()); got != 0 {
		t.Errorf("%d attempts without room", got)
	}
	r.waits(250 * time.Millisecond)
	free()
	r.due(250 * time.Millisecond)
	r.confirmed()
}

// TestLargeMessageWithoutRoom checks that the verdict on a value over
// limits.maxRequestBodyBytes waits for no room, and what each onPoison then does with the
// message: only its dead letter waits.
func TestLargeMessageWithoutRoom(t *testing.T) {
	eachQueue(t, func(t *testing.T, kind ingresstest.Kind) {
		for _, action := range []v1alpha1.EventPoisonAction{skip, pauseAt, deadLetter} {
			t.Run(string(action), func(t *testing.T) {
				const total = 8 * body.Increment
				r, free := tight(t, kind, total, onPoison(action, 3))
				taken := r.budget.Used()
				r.send(large())
				r.runner.Await(t, 1)
				switch action {
				case skip:
					r.confirmed()
					if got := r.ends(emit.IngressSkip); got != 1 {
						t.Errorf("%d messages are skipped", got)
					}
				case pauseAt:
					r.waits(pausedFor)
					if got := r.paused(); got != 1 {
						t.Errorf("%d partitions are paused", got)
					}
				case deadLetter:
					r.due(250 * time.Millisecond)
					r.waits(500 * time.Millisecond)
					if held, sent := r.held(), len(r.letters.sent()); held != 1 || sent != 0 {
						t.Errorf("%d messages are held for their dead letter, and %d letters went out without room", held, sent)
					}
					if got := len(r.log.lines(t, msgNoRoom)); got != 1 {
						t.Errorf("%d lines say that there is no room", got)
					}
					free()
					r.letters.answer(func(*ingress.Letter) ingress.LetterEnding {
						if got := r.budget.Used(); got != 3*body.Increment {
							t.Errorf("%d bytes are reserved while the dead letter goes out", got)
						}
						return letterEnding(ingress.LetterSent, nil)
					})
					r.clk.Advance(500 * time.Millisecond)
					r.confirmed()
					taken = 0
				}
				if got := r.holds(); got != 0 != (action == deadLetter) {
					t.Errorf("%d holds", got)
				}
				if got := len(r.runner.Arrivals()); got != 1 {
					t.Errorf("%d attempts", got)
				}
				r.await("the budget to be where it was", func() bool { return r.budget.Used() == taken })
			})
		}
	})
}

// TestRoomComesBackInAPause checks that a large message at which the source is paused asks
// for its room with each further try, after a minute and with a Revision, until it has it.
func TestRoomComesBackInAPause(t *testing.T) {
	eachQueue(t, func(t *testing.T, kind ingresstest.Kind) {
		for name, next := range map[string]func(r *rig){
			"after a minute":  func(r *rig) { r.due(pausedFor) },
			"with a Revision": func(r *rig) { r.activate(nil) },
		} {
			t.Run(name, func(t *testing.T) {
				r, free := tight(t, kind, 8*body.Increment, nil)
				taken := r.budget.Used()
				r.send(large())
				r.waits(pausedFor)
				next(r)
				r.runner.Await(t, 2)
				r.waits(pausedFor)
				if got := r.budget.Used(); got != taken {
					t.Errorf("%d bytes are taken, want the %d of the others", got, taken)
				}
				free()
				if got := r.budget.Used(); got != 0 {
					t.Errorf("%d bytes are taken before the next try", got)
				}
				for n := range 2 {
					next(r)
					r.runner.Await(t, 3+n)
					r.waits(pausedFor)
					if got := r.budget.Used(); got != 3*body.Increment {
						t.Errorf("%d bytes are reserved for the message at which the source is paused", got)
					}
				}
				if paused, held := r.paused(), r.held(); paused != 1 || held != 0 {
					t.Errorf("%d partitions are paused and %d messages held", paused, held)
				}
				// A Revision with room for the value ends the pause.
				r.limits.MaxRequestBodyBytes *= 2
				r.activate(nil)
				r.confirmed()
				r.await("its bytes to come back", func() bool { return r.budget.Used() == 0 })
			})
		}
	})
}

// TestBudgetSmallerThanTheMessage checks that a message which the whole budget could not
// hold waits for nothing, at any step, and takes nothing of the budget.
func TestBudgetSmallerThanTheMessage(t *testing.T) {
	eachQueue(t, func(t *testing.T, kind ingresstest.Kind) {
		for _, tc := range []struct {
			name   string
			action v1alpha1.EventPoisonAction
			limit  int64
			end    int
		}{
			{"skip", skip, largest, emit.IngressSkip},
			{"pause", pauseAt, largest, -1},
			{"dead-letter", deadLetter, largest, emit.IngressDeadLetter},
			{"a request may have the value", pauseAt, 2 * largest, emit.IngressDone},
		} {
			t.Run(tc.name, func(t *testing.T) {
				r, _ := tight(t, kind, 3*body.Increment, nil)
				r.budget.SetTotal(2 * body.Increment)
				r.limits.MaxRequestBodyBytes = tc.limit
				r.activate(onPoison(tc.action, 3))
				r.await("the source to take messages", func() bool { return r.broker.Taking() && len(r.broker.Consumers()) == 1 })
				taken := r.budget.Used()
				r.send(large())
				if tc.end < 0 {
					r.waits(pausedFor)
				} else {
					r.confirmed()
					if got := r.ends(tc.end); got != 1 {
						t.Errorf("%d messages have the end %d", got, tc.end)
					}
				}
				if attempts, holds := len(r.runner.Arrivals()), r.holds(); attempts != 1 || holds != 0 {
					t.Errorf("%d attempts and %d holds", attempts, holds)
				}
				if got := r.budget.Used(); got != taken {
					t.Errorf("%d bytes are taken, want the %d of the others", got, taken)
				}
			})
		}
	})
}

// TestOneMessageWithoutRoom checks that one message of a source at most goes on without
// room, for as long as it has none. Another large one waits meanwhile.
func TestOneMessageWithoutRoom(t *testing.T) {
	eachQueue(t, func(t *testing.T, kind ingresstest.Kind) {
		r, free := tight(t, kind, 8*body.Increment, func(src *snapshot.EventSource) { src.MaxInFlight = 2 })
		endings := r.block()
		r.send(large() + "a")
		r.runner.Await(t, 1)
		r.send(large() + "b")
		r.due(250 * time.Millisecond)
		endings <- tooLarge()
		r.waits(pausedFor)
		r.due(500 * time.Millisecond)
		r.waits(time.Second)
		if paused, held, attempts := r.paused(), r.held(), len(r.runner.Arrivals()); paused != 1 || held != 1 || attempts != 1 {
			t.Errorf("%d partitions are paused and %d messages held after %d attempts", paused, held, attempts)
		}
		free()
		r.due(time.Second)
		if got := r.runner.Await(t, 2); !strings.HasSuffix(string(got[1].Value), "b") {
			t.Error("the message that was held has no attempt once there is room")
		}
		endings <- tooLarge()
		r.await("both messages to be poison", func() bool { return r.held() == 0 })
		// The place of the first one is free once it is gone.
		r.activate(onPoison(skip, 3))
		for range 2 {
			endings <- tooLarge()
		}
		r.confirmed()
		r.await("the place of a message without room to be free", func() bool { return !r.orders().unreserved.Load() })
	})
}

// TestPlaceWithoutRoomIsFree checks that the next large message has its verdict at once
// when the one before is gone.
func TestPlaceWithoutRoomIsFree(t *testing.T) {
	eachQueue(t, func(t *testing.T, kind ingresstest.Kind) {
		r, _ := tight(t, kind, 8*body.Increment, onPoison(skip, 3))
		for n := range 3 {
			r.send(large())
			r.runner.Await(t, n+1)
			r.confirmed()
		}
		if got := r.holds(); got != 0 {
			t.Errorf("%d holds", got)
		}
	})
}

// ofRecords has a source of Kafka fetch one increment of the buffer budget at a time, and
// make poison messages dead letters.
func ofRecords(src *snapshot.EventSource) {
	onPoison(deadLetter, 1)(src)
	src.MaxFetchBytes = body.Increment
}

// TestLetterOfARecord checks that the dead letter of a record of Kafka, whose attempts are
// in the memory of its consumer, takes its own bytes of the buffer budget for as long as it
// is to be published, and waits for them.
func TestLetterOfARecord(t *testing.T) {
	for _, tc := range []struct {
		result ingress.LetterResult
		// left is what the record takes after that.
		left int64
	}{{ingress.LetterSent, 0}, {ingress.LetterHeld, 3 * body.Increment}, {ingress.LetterRefused, 0}} {
		t.Run(map[ingress.LetterResult]string{ingress.LetterSent: "sent", ingress.LetterHeld: "held", ingress.LetterRefused: "refused"}[tc.result], func(t *testing.T) {
			r, free := tight(t, ingresstest.Kafka, 8*body.Increment, ofRecords)
			r.letters.answer(func(*ingress.Letter) ingress.LetterEnding {
				if got := r.budget.Used(); got != 4*body.Increment {
					t.Errorf("%d bytes are reserved for what the source fetches and for the dead letter", got)
				}
				return letterEnding(tc.result, errQuota)
			})
			r.send(large())
			r.due(250 * time.Millisecond)
			r.waits(500 * time.Millisecond)
			if held, holds, sent := r.held(), r.holds(), len(r.letters.sent()); held != 1 || holds != 1 || sent != 0 {
				t.Errorf("%d messages are held in %d holds, and %d letters went out without room", held, holds, sent)
			}
			free()
			if got := r.budget.Used(); got != body.Increment {
				t.Errorf("%d bytes are reserved while the letter waits for room", got)
			}
			r.clk.Advance(500 * time.Millisecond)
			switch tc.result {
			case ingress.LetterSent:
				r.confirmed()
			case ingress.LetterHeld:
				r.waits(time.Second)
			default:
				r.waits(pausedFor)
			}
			r.await("the bytes of the record to be where they should", func() bool { return r.budget.Used() == body.Increment+tc.left })
			if got := len(r.runner.Arrivals()); got != 1 {
				t.Errorf("%d attempts", got)
			}
		})
	}
}

// TestLetterReadLater checks that the bytes of a message are reserved for as long as the
// client that published its dead letter reads them, also once the message has ended and
// whichever try the client still has.
func TestLetterReadLater(t *testing.T) {
	eachKind(t, func(t *testing.T, kind ingresstest.Kind) {
		r := run(t, kind, func(src *snapshot.EventSource) {
			onPoison(deadLetter, 1)(src)
			if kind == ingresstest.Kafka {
				ofRecords(src)
			}
		})
		r.await("the source to have its settings", func() bool { return len(r.broker.Consumers()) == 1 })
		taken := r.budget.Used()
		r.script(refused())
		reads := make(chan func(), 2)
		r.letters.answer(func(l *ingress.Letter) ingress.LetterEnding {
			reads <- l.Hold()
			if len(reads) == 1 {
				return letterEnding(ingress.LetterHeld, errQuota)
			}
			return letterEnding(ingress.LetterSent, nil)
		})
		r.send("a")
		r.due(250 * time.Millisecond)
		r.confirmed()
		r.await("the message to end", func() bool { return r.ends(emit.IngressDeadLetter) == 1 })
		for range 2 {
			if got := r.budget.Used(); got != taken+body.Increment {
				t.Errorf("%d bytes are taken while a client reads the message, want %d", got, taken+body.Increment)
			}
			(<-reads)()
		}
		if got := r.budget.Used(); got != taken {
			t.Errorf("%d bytes are taken once no client reads the message, want %d", got, taken)
		}
	})
}

// TestLetterWithoutRoomReadLater checks the one message of a source that goes on without
// room: its place is free for the next one only when no client reads it any more.
func TestLetterWithoutRoomReadLater(t *testing.T) {
	eachKind(t, func(t *testing.T, kind ingresstest.Kind) {
		r, free := tight(t, kind, 3*body.Increment, func(src *snapshot.EventSource) {
			onPoison(deadLetter, 1)(src)
			if kind == ingresstest.Kafka {
				ofRecords(src)
			}
		})
		free()
		r.budget.SetTotal(2 * body.Increment)
		taken := r.budget.Used()
		reads := make(chan func(), 2)
		r.letters.answer(func(l *ingress.Letter) ingress.LetterEnding {
			reads <- l.Hold()
			return letterEnding(ingress.LetterSent, nil)
		})
		r.send(large())
		r.confirmed()
		if r.budget.Used() != taken || r.holds() != 0 {
			t.Errorf("%d bytes are taken and %d holds for a message that no budget holds", r.budget.Used()-taken, r.holds())
		}
		r.send(large())
		r.due(250 * time.Millisecond)
		r.waits(500 * time.Millisecond)
		if got := len(r.letters.sent()); got != 1 {
			t.Errorf("%d dead letters without room at a time", got)
		}
		(<-reads)()
		r.clk.Advance(500 * time.Millisecond)
		r.confirmed()
		(<-reads)()
		if r.orders().unreserved.Load() {
			t.Error("the place is taken by nobody")
		}
	})
}

// headersOf returns n headers, hardly any of which a request could have.
func headersOf(n int) []messaging.Header {
	h := slices.Repeat([]messaging.Header{{Name: "two words", Value: "\x00"}}, n)
	h[n-1] = messaging.Header{Name: "last", Value: "1"}
	return h
}

// TestManyHeaders checks a message with as many headers as a consumer hands over, which may
// have had more: it is poison without an attempt, whatever room the Node has for it, and
// only its dead letter waits for that. One with a header less is like any other.
func TestManyHeaders(t *testing.T) {
	message := func(n int) ingress.Message {
		return ingress.Message{Topic: topic, Value: []byte("a"), Headers: headersOf(n)}
	}
	change := func(kind ingresstest.Kind, action v1alpha1.EventPoisonAction) func(*snapshot.EventSource) {
		return func(src *snapshot.EventSource) {
			if kind == ingresstest.Kafka {
				ofRecords(src)
			}
			onPoison(action, 3)(src)
		}
	}
	eachKind(t, func(t *testing.T, kind ingresstest.Kind) {
		t.Run("one less", func(t *testing.T) {
			r := run(t, kind, change(kind, skip))
			r.broker.Publish(0, message(ingress.MaxHeaders-1))
			r.confirmed()
			if done, attempts := r.ends(emit.IngressDone), len(r.runner.Arrivals()); done != 1 || attempts != 1 {
				t.Errorf("%d messages are done after %d attempts", done, attempts)
			}
		})
		for _, action := range []v1alpha1.EventPoisonAction{skip, pauseAt, deadLetter} {
			t.Run(string(action), func(t *testing.T) {
				r, free := tight(t, kind, 12*body.Increment, change(kind, action))
				r.broker.Publish(0, message(ingress.MaxHeaders))
				said := msgPaused
				switch action {
				case skip:
					r.confirmed()
					said = msgSkipped
				case pauseAt:
					r.due(pausedFor)
					r.waits(pausedFor)
					if got := r.paused(); got != 1 {
						t.Errorf("%d partitions are paused", got)
					}
					r.activate(onPoison(skip, 3))
					r.confirmed()
				case deadLetter:
					r.due(250 * time.Millisecond)
					r.waits(500 * time.Millisecond)
					if held, sent := r.held(), len(r.letters.sent()); held != 1 || sent != 0 {
						t.Errorf("%d messages are held for their dead letter, and %d letters went out without room", held, sent)
					}
					free()
					r.clk.Advance(500 * time.Millisecond)
					r.confirmed()
					sent := r.letters.sent()
					if len(sent) != 1 || sent[0].Attempt != 0 || sent[0].Ending.Code != "RZ-RT-002" || sent[0].Ending.Status != 431 || len(sent[0].Headers) != ingress.MaxHeaders {
						t.Errorf("%d dead letters, the first %+v with %d headers", len(sent), sent[0].Ending, len(sent[0].Headers))
					}
					said = msgNoRoom
				}
				if attempts, holds := len(r.runner.Arrivals()), r.holds(); attempts != 0 || holds != 0 != (action == deadLetter) {
					t.Errorf("%d attempts and %d holds", attempts, holds)
				}
				lines := r.log.lines(t, said)
				if len(lines) != 1 || lines[0]["attempts"] != 0. || action != deadLetter && (lines[0]["code"] != "RZ-RT-002" || lines[0]["status"] != 431.) {
					t.Errorf("the log has %v", lines)
				}
			})
		}
	})
}

// TestSizeOf holds what a message takes of the buffer budget: all that its sender decides
// on, and beyond 256 headers the list of them as well.
func TestSizeOf(t *testing.T) {
	headers := func(n int) []messaging.Header {
		return slices.Repeat([]messaging.Header{{Name: "ab", Value: "c"}}, n)
	}
	for _, tc := range []struct {
		name string
		m    ingress.Message
		want int64
	}{
		{"nothing", ingress.Message{}, 0},
		{"every field", ingress.Message{Topic: "1", Key: []byte("12"), Value: []byte("123"), ContentType: "1234", Position: "12345", Headers: headers(2)}, 21},
		{"256 headers", ingress.Message{Headers: headers(256)}, 3 * 256},
		{"257 headers", ingress.Message{Headers: headers(257)}, 35 * 257},
	} {
		if got := sizeOf(&tc.m); got != tc.want {
			t.Errorf("%s: %d bytes, want %d", tc.name, got, tc.want)
		}
	}
}
