// Copyright 2027 Revington
// SPDX-License-Identifier: Apache-2.0

package feed

import (
	"encoding/json"
	"testing"
	"time"

	"github.com/ravindu-rev/ruralz/internal/clock"
	"github.com/ravindu-rev/ruralz/internal/clock/clocktest"
	"github.com/ravindu-rev/ruralz/internal/controlstore"
	"github.com/ravindu-rev/ruralz/internal/controlstore/frame"
)

// beats is a relay with a state, whose replica the test plays.
type beats struct {
	*Follower
	t   *testing.T
	clk clock.Clock
	s   *script
	// last is the number of the last alive that the replica has read.
	last uint64
}

// newBeats returns one, whose replica has read its first alive.
func newBeats(t *testing.T, clk clock.Clock) *beats {
	t.Helper()
	f, s, _ := scripted(t, clk, "0.7.0", controlstore.NewMirror(controlstore.Known{}))
	b := &beats{Follower: f, t: t, clk: clk, s: s}
	b.sent(1)
	s.say(message{Version: &v07, Batch: &batch{Whole: WholeStart, Items: []json.RawMessage{ofEU(), thing(t, "eu/a")}, At: at(9)}})
	return b
}

// sent reads the alives of the relay up to the one with a number, and returns when
// that came.
func (b *beats) sent(number uint64) time.Time {
	b.t.Helper()
	for {
		var a alive
		if err := frame.ReadHeader(b.s.conn, &a); err != nil {
			b.t.Fatal(err)
		}
		if b.last++; a.Number != b.last {
			b.t.Fatalf("the alive %d has the number %d", b.last, a.Number)
		}
		if a.Number == number {
			return b.clk.Now()
		}
	}
}

// beat sends a beat with an age that the replica told when it had the alive
// number.
func (b *beats) beat(number uint64, age time.Duration) {
	b.t.Helper()
	b.s.say(message{Version: &v07, Beat: &beat{Age: age, Bound: bound, Alive: number}})
	pass(0)
}

// want checks the age of the state, and that the relay is stale from the bound on.
func (b *beats) want(age time.Duration, when string) {
	b.t.Helper()
	state := controlstore.Fresh
	if age >= bound {
		state = controlstore.Stale
	}
	if f, got := b.Freshness(); got != age || f != state {
		b.t.Errorf("%s: the state is %s old and %s, want %s and %s", when, got, f, age, state)
	}
}

// TestFirstBeat: the first alive goes at once after the beginning, so the first
// beat already tells the age of the state. Before it the relay is stale.
func TestFirstBeat(t *testing.T) {
	bubble(t, func(t *testing.T, clk clock.Clock) {
		began := clk.Now()
		b := newBeats(t, clk)
		if took := clk.Since(began); took != 0 {
			t.Errorf("the relay waits %s with its first alive", took)
		}
		pass(200 * time.Millisecond)
		if f, _ := b.Freshness(); f != controlstore.Stale {
			t.Errorf("a relay that heard no beat yet is %s", f)
		}
		b.beat(1, 0)
		b.want(200*time.Millisecond, "after the first beat")
	})
}

// TestLateBeat: a beat that waited on its way makes the state no fresher than it
// was when the replica told it.
func TestLateBeat(t *testing.T) {
	bubble(t, func(t *testing.T, clk clock.Clock) {
		b := newBeats(t, clk)
		// The replica told it at once, and the network held it for 700 ms.
		pass(700 * time.Millisecond)
		b.beat(1, 50*time.Millisecond)
		b.want(750*time.Millisecond, "after a beat that took 700 ms")
		sent := b.sent(4)
		pass(5 * time.Second)
		b.beat(4, 0)
		b.want(clk.Since(sent), "after a beat that took five seconds")
		if f, _ := b.Freshness(); f != controlstore.Stale {
			t.Errorf("the relay is %s", f)
		}
	})
}

// TestBeatsAtOnce: beats that arrive together after a wait count as of when each
// was told, and not one of them as of now.
func TestBeatsAtOnce(t *testing.T) {
	bubble(t, func(t *testing.T, clk clock.Clock) {
		b := newBeats(t, clk)
		b.beat(1, 0)
		sent := b.sent(3)
		// The replica told its leader age eight times after that, and the
		// network held all of it, and the alives of the relay too.
		pass(3 * time.Second)
		for i := range 8 {
			b.beat(3, time.Duration(i)*bound/beatsPerBound)
			b.want(clk.Since(sent), "after one of several beats that were held")
		}
		if _, age := b.Freshness(); age < 3*time.Second {
			t.Errorf("the state is %s old", age)
		}
	})
}

// TestBeatWithAnOldNumber: a beat that returns an alive from before the last one
// that came back tells nothing, and one that returns the last one again tells the
// age from then.
func TestBeatWithAnOldNumber(t *testing.T) {
	bubble(t, func(t *testing.T, clk clock.Clock) {
		b := newBeats(t, clk)
		second, third := b.sent(2), b.sent(3)
		b.beat(2, 0)
		b.want(clk.Since(second), "after a beat with the second number")
		b.beat(1, 0)
		b.want(clk.Since(second), "after a beat with the first one")
		pass(100 * time.Millisecond)
		b.beat(2, 50*time.Millisecond)
		b.want(clk.Since(second), "after a beat with the second one again")
		b.beat(3, 0)
		b.want(clk.Since(third), "after a beat with the third one")
	})
}

// TestBeatWithAnUnknownNumber: a beat that returns no alive, or one that the relay
// did not send, tells nothing of the age, and not the bound either.
func TestBeatWithAnUnknownNumber(t *testing.T) {
	bubble(t, func(t *testing.T, clk clock.Clock) {
		b := newBeats(t, clk)
		for _, number := range []uint64{0, 99, 1 << 63} {
			b.beat(number, 0)
			if f, _ := b.Freshness(); f != controlstore.Stale || b.StaleAfter() != 0 {
				t.Errorf("after a beat with the number %d the state is %s, with a bound of %s", number, f, b.StaleAfter())
			}
		}
		pass(200 * time.Millisecond)
		b.beat(1, 0)
		b.want(200*time.Millisecond, "after a beat with a number that the relay sent")
	})
}

// TestBeatFromTheFuture: a replica that tells an age below zero makes the state no
// fresher than one that hears from a leader right now.
func TestBeatFromTheFuture(t *testing.T) {
	bubble(t, func(t *testing.T, clk clock.Clock) {
		b := newBeats(t, clk)
		pass(200 * time.Millisecond)
		b.beat(1, -time.Hour)
		b.want(200*time.Millisecond, "after a beat with an age below zero")
	})
}

// TestBeatNeverTakesBack: what a relay knew of the age it still knows when a beat
// tells an older one, as after it went to another replica.
func TestBeatNeverTakesBack(t *testing.T) {
	bubble(t, func(t *testing.T, clk clock.Clock) {
		b := newBeats(t, clk)
		b.beat(1, 0)
		b.beat(1, 900*time.Millisecond)
		b.want(0, "after a beat with an older age")
	})
}

// TestAlives: the relay sends its first alive at once and the next ones each
// 125 ms, until a beat tells it the bound of its replica. Then it sends them as
// often as the replica sends its beats, and never less than four within the time
// after which a replica gives up on a silent relay.
func TestAlives(t *testing.T) {
	for _, tc := range []struct{ bound, every time.Duration }{
		{0, 125 * time.Millisecond},
		{time.Second, 125 * time.Millisecond},
		{10 * time.Second, 1250 * time.Millisecond},
		{time.Minute, controlstore.SilenceLimit / 4},
		{time.Nanosecond, 10 * time.Millisecond},
	} {
		t.Run(tc.bound.String(), func(t *testing.T) {
			bubble(t, func(t *testing.T, clk clock.Clock) {
				b := newBeats(t, clk)
				every := 125 * time.Millisecond
				for n := uint64(2); n < 10; n++ {
					if n == 5 {
						b.s.say(message{Version: &v07, Beat: &beat{Bound: tc.bound, Alive: 1}})
						b.sent(n)
						every, n = tc.every, n+1
					}
					began := clk.Now()
					if took := b.sent(n).Sub(began); took != every {
						t.Errorf("the alive %d came after %s, want %s", n, took, every)
					}
				}
			})
		})
	}
}

// TestAlivesKept: a relay whose replica returns nothing remembers the newest alives
// alone.
func TestAlivesKept(t *testing.T) {
	clk := clocktest.New(begin)
	p := newPulse(clk, func() time.Duration { return 0 })
	for i := range uint64(3 * alivesKept) {
		if n := p.next(); n != i+1 {
			t.Fatalf("the alive %d has the number %d", i+1, n)
		}
		clk.Advance(time.Second)
	}
	if len(p.sent) != alivesKept {
		t.Errorf("the relay remembers %d alives, want %d", len(p.sent), alivesKept)
	}
	if _, ok := p.returned(2 * alivesKept); ok {
		t.Error("the relay knows when it sent an alive that it does not remember")
	}
	if sent, ok := p.returned(2*alivesKept + 1); !ok || !sent.Equal(begin.Add(2*alivesKept*time.Second)) {
		t.Errorf("the relay sent the oldest alive that it remembers at %s, %t", sent, ok)
	}
	if sent, ok := p.returned(3 * alivesKept); !ok || !sent.Equal(begin.Add((3*alivesKept-1)*time.Second)) || len(p.sent) != 1 {
		t.Errorf("the relay sent the newest alive at %s, %t, and remembers %d", sent, ok, len(p.sent))
	}
}

// TestPulseOfAReplica: a replica returns the number of the last alive that it had,
// which it reads before its beat tells the age.
func TestPulseOfAReplica(t *testing.T) {
	bubble(t, func(t *testing.T, clk clock.Clock) {
		r := newReplica(t, clk, 100)
		c := rawFeed(t, r.server(), hello{})
		c.nextBatch()
		for _, tc := range []struct {
			sends []uint64
			want  uint64
		}{{nil, 1}, {nil, 1}, {[]uint64{2}, 2}, {[]uint64{3, 4, 5}, 5}, {nil, 5}} {
			for _, n := range tc.sends {
				c.lives(n)
			}
			if m := c.next(); m.Beat == nil || m.Beat.Alive != tc.want {
				t.Errorf("after the alives %v: %+v, want a beat that returns %d", tc.sends, m, tc.want)
			}
		}
	})
}

// overALine feeds a relay from a leader over a line with a delay in each
// direction.
func overALine(t *testing.T, clk clock.Clock, delay time.Duration) (*following, *line, *replica) {
	t.Helper()
	r, l := newReplica(t, clk, 100), &line{clk: clk, delay: delay}
	return followOver(t, clk, "0.7.0", map[string]*Server{"r1:8092": r.server()}, l), l, r
}

// TestSlowRoundTrip: a relay whose round trip takes half of the bound is fresh from
// its first beat on, for as long as the connection lasts, also when its replica is a
// follower. It never takes its state for too fresh, and for too old by at most a
// round trip and the time between two beats.
func TestSlowRoundTrip(t *testing.T) {
	const heartbeat = bound / 10
	for _, delay := range []time.Duration{0, bound / 40, bound / 10, bound / 4} {
		t.Run(delay.String(), func(t *testing.T) {
			bubble(t, func(t *testing.T, clk clock.Clock) {
				f, l, r := overALine(t, clk, delay)
				pass(2*delay + time.Millisecond)
				for i := range 3000 {
					if i%10 == 0 {
						r.hear(0)
					}
					fresh, age := f.Freshness()
					if fresh != controlstore.Fresh {
						t.Fatalf("after %d ms the relay is %s with a state of %s", 10*i, fresh, age)
					}
					if told := l.age(); age < told || age > told+heartbeat+2*delay+bound/beatsPerBound {
						t.Fatalf("after %d ms the relay takes its state for %s old, and the replica wrote the last beat %s ago", 10*i, age, told)
					}
					pass(heartbeat / 10)
				}
			})
		})
	}
}

// TestHeldConnection: while the network holds back what the replica sends, the relay
// becomes stale on time. What then comes, all at once, makes it no fresher than it
// is, and the first beat that the replica told after that makes it fresh again.
func TestHeldConnection(t *testing.T) {
	bubble(t, func(t *testing.T, clk clock.Clock) {
		const delay = 10 * time.Millisecond
		f, l, _ := overALine(t, clk, delay)
		pass(time.Second)
		if fresh, age := f.Freshness(); fresh != controlstore.Fresh {
			t.Fatalf("the relay is %s with a state of %s", fresh, age)
		}
		letGo := l.hold()
		pass(bound)
		if fresh, age := f.Freshness(); fresh != controlstore.Stale {
			t.Errorf("the relay is %s after %s without a beat", fresh, age)
		}
		pass(3 * time.Second)
		letGo()
		pass(0)
		if fresh, age := f.Freshness(); fresh != controlstore.Stale || age < 4*time.Second {
			t.Errorf("after the beats that were held the relay is %s with a state of %s", fresh, age)
		}
		pass(2*delay + bound/beatsPerBound)
		if fresh, age := f.Freshness(); fresh != controlstore.Fresh || age < l.age() {
			t.Errorf("once the connection is good again the relay is %s with a state of %s", fresh, age)
		}
	})
}
