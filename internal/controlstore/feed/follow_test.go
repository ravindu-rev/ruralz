// Copyright 2027 Revington
// SPDX-License-Identifier: Apache-2.0

package feed

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/ravindu-rev/ruralz/internal/clock"
	"github.com/ravindu-rev/ruralz/internal/clock/clocktest"
	"github.com/ravindu-rev/ruralz/internal/controlstore"
	"github.com/ravindu-rev/ruralz/internal/controlstore/controlstoretest/peertest"
	"github.com/ravindu-rev/ruralz/internal/controlstore/frame"
)

// TestRelayFollows keeps the mirror of a relay up to date: it has what it may
// see, hears of its freshness, and lets go of the content that its state names
// no longer.
func TestRelayFollows(t *testing.T) {
	clk := clocktest.New(begin)
	r := newReplica(t, clk, 100)
	f := follow(t, clk, "0.7.3", map[string]*Server{"r1:8092": r.server()})
	if got, want := f.reaches(r), []string{"eu/a=1", "us/a=1"}; !slices.Equal(got, want) {
		t.Errorf("the relay has %v, want %v", got, want)
	}
	if got := f.fed(); got != "r1:8092" || len(f.Status().Said) != 0 {
		t.Errorf("status = %+v, want a feed from r1:8092", f.Status())
	}
	if age := f.beaten(); age != 0 {
		t.Errorf("the state is %s old", age)
	}
	a, b := controlstore.Sum([]byte("a")), controlstore.Sum([]byte("b"))
	r.apply(controlstore.Put{Bucket: things, Key: "eu/a", Value: []byte("2"), Refs: []controlstore.Digest{a, b}}, controlstore.Delete{Bucket: things, Key: "us/a"})
	if got, want := f.reaches(r), []string{"eu/a=2"}; !slices.Equal(got, want) {
		t.Errorf("the relay has %v, want %v", got, want)
	}
	r.apply(controlstore.Put{Bucket: things, Key: "eu/a", Value: []byte("3"), Refs: []controlstore.Digest{b}})
	f.reaches(r)
	peertest.WaitFor(t, "the release of the content", func() bool {
		f.mu.Lock()
		defer f.mu.Unlock()
		return slices.Equal(f.released, []controlstore.Digest{a})
	})
	if n := f.Wholes(WholeStart); n != 1 {
		t.Errorf("%d whole states, want one", n)
	}
	f.cancel()
	if err := f.ends(); !errors.Is(err, context.Canceled) {
		t.Errorf("Run = %v, want the end of its context", err)
	}
}

// TestRelayGoesOnWithItsState loses the feed and takes it up again, at another
// replica of the same log: only what changed meanwhile comes.
func TestRelayGoesOnWithItsState(t *testing.T) {
	clk := clocktest.New(begin)
	r1, r2 := newReplica(t, clk, 100), newReplica(t, clk, 100)
	f := follow(t, clk, "0.7.0", map[string]*Server{"r1:8092": r1.server(), "r2:8092": r2.server()})
	f.reaches(r1)
	if got := f.fed(); got != "r1:8092" {
		t.Fatalf("%s feeds the relay", got)
	}
	r2.put("eu/b", "1")
	r1.fail(controlstore.ErrHalted)
	r1.put("eu/b", "1")
	if got, want := f.reaches(r2), []string{"eu/a=1", "eu/b=1", "us/a=1"}; !slices.Equal(got, want) {
		t.Errorf("the relay has %v, want %v", got, want)
	}
	peertest.WaitFor(t, "a feed of the other replica", func() bool { return f.Status().Peer == "r2:8092" })
	total := int64(0)
	for _, reason := range WholeReasons() {
		total += f.Wholes(reason)
	}
	if total != 1 {
		t.Errorf("the relay took %d whole states, want the first alone", total)
	}
}

// TestFreshnessOfARelay follows the beats: the age that the last one named goes
// on, the relay is stale at the bound of its replica, and has its Nodes leave
// 30 s later. Before its first state it is stale.
func TestFreshnessOfARelay(t *testing.T) {
	clk := clocktest.New(begin)
	f := follow(t, clk, "0.7.0", map[string]*Server{})
	if fresh, _ := f.Freshness(); fresh != controlstore.Stale {
		t.Errorf("a relay without a state is %s", fresh)
	}
	r := newReplica(t, clk, 100)
	r.hear(400 * time.Millisecond)
	f.mu.Lock()
	f.settings.Peers = []string{"r1:8092"}
	f.mu.Unlock()
	f.fleet.set("r1:8092", r.server())
	f.Restart()
	f.fed()
	if age := f.beaten(); age != 400*time.Millisecond {
		t.Errorf("the state is %s old, want the 400 ms of the replica", age)
	}
	// The replica vanishes without a word.
	f.fleet.set("r1:8092", nil)
	r.fail(controlstore.ErrHalted)
	r.put("eu/b", "1")
	f.unfed()
	for _, step := range []struct {
		after time.Duration
		want  controlstore.Freshness
	}{
		{599 * time.Millisecond, controlstore.Fresh},
		{time.Millisecond, controlstore.Stale},
		{controlstore.RebalanceAfter - time.Millisecond, controlstore.Stale},
		{time.Millisecond, controlstore.Rebalancing},
	} {
		clk.Advance(step.after)
		if fresh, age := f.Freshness(); fresh != step.want {
			t.Errorf("a state of %s is %s, want %s", age, fresh, step.want)
		}
	}
}

// script is a replica that says what a test has it say.
type script struct {
	t    *testing.T
	conn net.Conn
	// heard is what the relay said first.
	heard hello
	// stop ends the relay.
	stop context.CancelCauseFunc
}

// scripted runs a Follower against one replica that the test plays, and
// returns both once the relay connected.
func scripted(t *testing.T, clk clock.Clock, binary string, mirror *controlstore.Mirror) (*Follower, *script, chan error) {
	t.Helper()
	conns := make(chan net.Conn, 8)
	f, err := NewFollower(FollowerConfig{
		Mirror: mirror, BinaryVersion: binary, Clock: clk, Logger: slog.New(slog.DiscardHandler), Random: func() float64 { return 0 },
		Settings: func() Settings { return Settings{Peers: []string{"r1:8092"}, Clusters: []string{"eu"}} },
		Dial: func(context.Context, string) (net.Conn, controlstore.ServerID, error) {
			here, there := net.Pipe()
			conns <- here
			return there, "r1", nil
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	ctx, stop := context.WithCancelCause(context.Background())
	result, done := make(chan error, 1), make(chan struct{})
	go func() {
		defer close(done)
		result <- f.Run(ctx)
	}()
	t.Cleanup(func() {
		stop(nil)
		<-done
	})
	s := &script{t: t, stop: stop}
	select {
	case s.conn = <-conns:
	case <-peertest.Context(t).Done():
		t.Fatal("the relay does not connect")
	}
	t.Cleanup(func() { _ = s.conn.Close() })
	if err := frame.ReadHeader(s.conn, &s.heard); err != nil {
		t.Fatal(err)
	}
	return f, s, result
}

// say sends a message.
func (s *script) say(m message) {
	s.t.Helper()
	if err := m.write(s.conn); err != nil {
		s.t.Fatal(err)
	}
}

// raw sends the JSON of a message.
func (s *script) raw(body string) {
	s.t.Helper()
	b := []byte{0, 0, byte(len(body) >> 8), byte(len(body))} //nolint:gosec // G115: the messages of the tests are short.
	if _, err := s.conn.Write(append(b, body...)); err != nil {
		s.t.Fatal(err)
	}
}

// thing is an item with one thing.
func thing(t *testing.T, key string) json.RawMessage {
	t.Helper()
	b, err := json.Marshal(controlstore.Item{Record: &controlstore.Record{Bucket: things, Key: key, Value: []byte("1")}})
	if err != nil {
		t.Fatal(err)
	}
	return b
}

// ofEU is the item by which a whole state says that it is one of the Cluster eu.
func ofEU() json.RawMessage { return json.RawMessage(`{"scope":["eu"]}`) }

// at is a position in a deployment without a storeEpoch.
func at(index uint64) *controlstore.Position {
	return &controlstore.Position{Index: index, Entry: controlstore.Sum(fmt.Append(nil, index))}
}

// loaded returns a mirror that has one thing at index 7.
func loaded(t *testing.T) *controlstore.Mirror {
	t.Helper()
	m := controlstore.NewMirror(controlstore.Known{})
	if _, err := m.Load(*at(7), []controlstore.Item{
		{Scope: []string{"eu"}}, {Record: &controlstore.Record{Bucket: things, Key: "eu/old", Value: []byte("1")}},
	}, false); err != nil {
		t.Fatal(err)
	}
	return m
}

// has returns whether a mirror has a thing.
func has(m *controlstore.Mirror, key string) bool {
	found := false
	m.View(func(v controlstore.View) { _, found = v.Record(things, key) })
	return found
}

// TestWholeStateAtOnceOrNotAtAll sends a whole state in parts: the relay serves
// from the old one until the last part, and keeps it when the connection ends
// before that, or the relay itself stops. Meanwhile a beat says nothing of the
// state that it has.
func TestWholeStateAtOnceOrNotAtAll(t *testing.T) {
	clk := clocktest.New(begin)
	version := &v07
	parts := func(s *script) {
		s.say(message{Version: version, Batch: &batch{Whole: WholeForgotten, Items: []json.RawMessage{ofEU(), thing(t, "eu/new")}}})
		s.say(message{Version: version, Beat: &beat{Bound: bound}})
		s.say(message{Version: version, Batch: &batch{Items: []json.RawMessage{thing(t, "eu/newer")}}})
		s.say(message{Version: version, Beat: &beat{Bound: bound}})
	}
	old := func(t *testing.T, f *Follower, m *controlstore.Mirror) {
		t.Helper()
		if !has(m, "eu/old") || has(m, "eu/new") || m.Position() != *at(7) {
			t.Errorf("the relay is at %+v with half of a state", m.Position())
		}
		if f.Status().Peer != "" {
			t.Error("the relay counts a beat for a state that it does not have")
		}
	}
	t.Run("complete", func(t *testing.T) {
		m := loaded(t)
		f, s, _ := scripted(t, clk, "0.7.0", m)
		if s.heard.At == nil || *s.heard.At != *at(7) || !slices.Equal(s.heard.Clusters, []string{"eu"}) || s.heard.BinaryVersion != "0.7.0" {
			t.Errorf("the relay said %+v", s.heard)
		}
		parts(s)
		old(t, f, m)
		s.say(message{Version: version, Batch: &batch{At: at(9), Sight: "s"}})
		s.say(message{Version: version, Beat: &beat{Bound: bound}})
		peertest.WaitFor(t, "the feed", func() bool { return f.Status().Peer != "" })
		if has(m, "eu/old") || !has(m, "eu/new") || !has(m, "eu/newer") || m.Position() != *at(9) {
			t.Errorf("the relay is at %+v without the whole state", m.Position())
		}
	})
	t.Run("connection ends", func(t *testing.T) {
		m := loaded(t)
		f, s, _ := scripted(t, clk, "0.7.0", m)
		parts(s)
		_ = s.conn.Close()
		peertest.WaitFor(t, "the end of the feed", func() bool { return f.Status().Said["r1:8092"] != "" })
		old(t, f, m)
	})
	t.Run("relay stops", func(t *testing.T) {
		m := loaded(t)
		f, s, result := scripted(t, clk, "0.7.0", m)
		parts(s)
		stopped := errors.New("stopped")
		s.stop(stopped)
		if err := <-result; !errors.Is(err, stopped) {
			t.Errorf("Run = %v, want the cause of its end", err)
		}
		old(t, f, m)
	})
}

// TestStateThatDoesNotFollow takes changes for a state that the relay does not
// have: it drops them and takes the whole state at the next feed, as one that it
// saw with other eyes and not as one that has none.
func TestStateThatDoesNotFollow(t *testing.T) {
	clk := clocktest.New(begin)
	m := loaded(t)
	f, s, _ := scripted(t, clk, "0.7.0", m)
	s.say(message{Version: &v07, Batch: &batch{At: at(8), Sight: "s"}})
	s.say(message{Version: &v07, Batch: &batch{Items: []json.RawMessage{thing(t, "eu/new")}, At: at(3), Sight: "s"}})
	peertest.WaitFor(t, "the end of the feed", func() bool { return f.Status().Said["r1:8092"] != "" })
	if has(m, "eu/new") || m.Position() != *at(8) {
		t.Errorf("the relay went back to %+v", m.Position())
	}
	if h := f.hello(); h.Sight != unseen || h.At == nil || *h.At != *at(8) {
		t.Errorf("the relay asks with %+v, want the whole state", h)
	}
}

// TestRelayThatStartsAgain: a relay whose state went with its process still says
// how far that was. It gets the whole state of a replica that is not before it,
// and of one that is before it only what the deployment itself went back to.
func TestRelayThatStartsAgain(t *testing.T) {
	// again starts a relay that knew the state of a replica, which has the
	// things of the other one and one more.
	again := func(t *testing.T, clk clock.Clock) (f *following, knew, r *replica) {
		t.Helper()
		knew, r = newReplica(t, clk, 100), newReplica(t, clk, 100)
		knew.put("eu/lost", "1")
		return followFrom(t, clk, "0.7.0", map[string]*Server{"r1:8092": nil}, nil, controlstore.Known{Position: knew.position()}), knew, r
	}
	t.Run("the replica is as far", func(t *testing.T) {
		bubble(t, func(t *testing.T, clk clock.Clock) {
			f, knew, _ := again(t, clk)
			f.fleet.set("r1:8092", knew.server())
			pass(2 * maxRetry)
			if f.Wholes(WholeStart) != 1 || !has(f.mirror, "eu/lost") {
				t.Errorf("the relay took no whole state for a start: %v", f.Status().Said)
			}
		})
	})
	t.Run("another storeEpoch began", func(t *testing.T) {
		bubble(t, func(t *testing.T, clk clock.Clock) {
			f, _, r := again(t, clk)
			r.apply(controlstore.AcceptAnchorSet{AnchorSet: controlstore.AnchorSet{Version: 9, Epoch: 9, Signed: []byte("anchors")}})
			f.fleet.set("r1:8092", r.server())
			pass(2 * maxRetry)
			if f.Wholes(WholeStart) != 1 || f.mirror.Position().Epoch != 9 {
				t.Errorf("the relay took no whole state for a start: %v", f.Status().Said)
			}
		})
	})
	t.Run("the replica is behind", func(t *testing.T) {
		bubble(t, func(t *testing.T, clk clock.Clock) {
			f, knew, r := again(t, clk)
			r.follows(knew)
			f.fleet.set("r1:8092", r.server())
			pass(20 * controlstore.RebalanceAfter)
			if f.Status().Peer != "" || !strings.Contains(f.Status().Said["r1:8092"], "behind the relay") {
				t.Errorf("the relay takes an older state than its last one: %+v", f.Status())
			}
			r.mu.Lock()
			r.leader = nil
			r.mu.Unlock()
			pass(controlstore.RebalanceAfter - maxRetry)
			if f.Status().Peer != "" {
				t.Errorf("the relay takes an older state before it is sure")
			}
			pass(4 * maxRetry)
			if f.Wholes(WholeLost) != 1 || f.Status().Peer == "" {
				t.Errorf("the relay never takes the state that is left: %+v", f.Status())
			}
		})
	})
	t.Run("the replica is of an earlier storeEpoch", func(t *testing.T) {
		bubble(t, func(t *testing.T, clk clock.Clock) {
			r := newReplica(t, clk, 100)
			f := followFrom(t, clk, "0.7.0", map[string]*Server{"r1:8092": r.server()}, nil, controlstore.Known{Position: controlstore.Position{Epoch: 9, Index: 2}})
			pass(20 * controlstore.RebalanceAfter)
			if f.Status().Peer != "" || f.mirror.Position().Epoch != 9 {
				t.Errorf("the relay takes a state from before a restore: %+v", f.Status())
			}
		})
	})
	t.Run("the replica has another history", func(t *testing.T) {
		bubble(t, func(t *testing.T, clk clock.Clock) {
			f, _, r := again(t, clk)
			r.put("eu/other", "1")
			f.fleet.set("r1:8092", r.server())
			pass(2 * maxRetry)
			if f.Wholes(WholeLost) != 1 || !has(f.mirror, "eu/other") {
				t.Errorf("the relay does not say that its deployment lost a part of its history: %v", f.Status().Said)
			}
		})
	})
	t.Run("the deployment removed the relay", func(t *testing.T) {
		bubble(t, func(t *testing.T, clk clock.Clock) {
			f, knew, _ := again(t, clk)
			knew.apply(controlstore.Delete{Bucket: controlstore.BucketRelays, Key: string(relay.ServerID)})
			f.fleet.set("r1:8092", knew.server())
			var halt *controlstore.HaltError
			if err := f.ends(); !errors.As(err, &halt) || halt.Reason != controlstore.HaltRemoved {
				t.Errorf("Run = %v, want the halt of a removed relay", err)
			}
		})
	})
}

// TestRelayHalts stops a relay at a message that it must not go past, before
// anything of it changes the state.
func TestRelayHalts(t *testing.T) {
	item := string(thing(t, "eu/new"))
	position := `{"index":9,"epoch":0,"entry":"` + controlstore.Sum([]byte("x")).String() + `"}`
	for _, tc := range []struct {
		name, binary, body, reason string
	}{
		{"newer version", "0.7.0", `{"version":{"major":0,"minor":8},"anything":1}`, controlstore.HaltVersion},
		{"newer version of a batch", "0.7.0", `{"version":{"major":0,"minor":8},"batch":{"whole":"start","items":[` + item + `],"at":` + position + `}}`, controlstore.HaltVersion},
		{"skipped minor", "0.9.0", `{"version":{"major":0,"minor":7},"beat":{"age":0,"bound":1}}`, controlstore.HaltSkippedMinor},
		{"unknown kind", "0.7.0", `{"version":{"major":0,"minor":7},"gossip":{}}`, controlstore.HaltEntry},
		{"no kind", "0.7.0", `{"version":{"major":0,"minor":7}}`, controlstore.HaltEntry},
		{"two kinds", "0.7.0", `{"version":{"major":0,"minor":7},"beat":{"age":0,"bound":1},"batch":{}}`, controlstore.HaltEntry},
		{"no version", "0.7.0", `{"beat":{"age":0,"bound":1}}`, controlstore.HaltEntry},
		{"unknown part of the state", "0.7.0", `{"version":{"major":0,"minor":7},"batch":{"items":[{"gossip":{}}],"at":` + position + `}}`, controlstore.HaltEntry},
		{"unknown field of a record", "0.7.0", `{"version":{"major":0,"minor":7},"batch":{"items":[{"record":{"bucket":"things","key":"eu/new","lease":1}}],"at":` + position + `}}`, controlstore.HaltEntry},
		{"empty item", "0.7.0", `{"version":{"major":0,"minor":7},"batch":{"items":[{}],"at":` + position + `}}`, controlstore.HaltEntry},
		{"no JSON", "0.7.0", `gossip`, controlstore.HaltEntry},
	} {
		t.Run(tc.name, func(t *testing.T) {
			m := loaded(t)
			_, s, result := scripted(t, clocktest.New(begin), tc.binary, m)
			s.raw(tc.body)
			var halt *controlstore.HaltError
			select {
			case err := <-result:
				if !errors.As(err, &halt) || halt.Reason != tc.reason {
					t.Errorf("Run = %v, want a halt for %s", err, tc.reason)
				}
			case <-peertest.Context(t).Done():
				t.Fatal("the relay goes on")
			}
			if m.Position() != *at(7) || has(m, "eu/new") {
				t.Errorf("the relay is at %+v", m.Position())
			}
		})
	}
}

// TestBinaryOfTheReleaseBefore has a relay read the formats of its own release
// and of the one before.
func TestBinaryOfTheReleaseBefore(t *testing.T) {
	m := controlstore.NewMirror(controlstore.Known{})
	_, s, _ := scripted(t, clocktest.New(begin), "0.8.1", m)
	s.say(message{Version: &v07, Batch: &batch{Whole: WholeStart, Items: []json.RawMessage{ofEU(), thing(t, "eu/a")}, At: at(9)}})
	peertest.WaitFor(t, "the state", func() bool { return m.Position() == *at(9) })
}

// TestRemovedRelay tells a removed relay from one that a replica does not know
// yet: it ends for good when a replica that is as far as the relay has no record
// of it.
func TestRemovedRelay(t *testing.T) {
	for _, tc := range []struct {
		name   string
		mirror func(t *testing.T) *controlstore.Mirror
		at     controlstore.Position
		halts  bool
	}{
		{"as far as the relay", loaded, *at(7), true},
		{"further", loaded, *at(8), true},
		{"in a later storeEpoch", loaded, controlstore.Position{Epoch: 3, Index: 1}, true},
		{"behind the relay", loaded, *at(6), false},
		{"relay without a state", func(*testing.T) *controlstore.Mirror { return controlstore.NewMirror(controlstore.Known{}) }, *at(9), false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f, s, result := scripted(t, clocktest.New(begin), "0.7.0", tc.mirror(t))
			s.say(message{Refusal: &refusal{Reason: refusedUnknown, Detail: "no relay relay-1 is on record", At: tc.at}})
			if !tc.halts {
				peertest.WaitFor(t, "the word of the replica", func() bool {
					return strings.Contains(f.Status().Said["r1:8092"], "no relay relay-1 is on record")
				})
				return
			}
			var halt *controlstore.HaltError
			select {
			case err := <-result:
				if !errors.As(err, &halt) || halt.Reason != controlstore.HaltRemoved {
					t.Errorf("Run = %v, want the halt of a removed relay", err)
				}
			case <-peertest.Context(t).Done():
				t.Fatal("the relay goes on")
			}
		})
	}
}

// TestNextPeerAtOnce asks every replica once, without a wait in between, and
// says what each answered. Then it waits 250 ms and twice as long each time, up
// to 5 s.
func TestNextPeerAtOnce(t *testing.T) {
	clk := clocktest.New(begin)
	stale := newReplica(t, clk, 100)
	stale.hear(time.Hour)
	f := follow(t, clk, "0.7.0", map[string]*Server{"r1:8092": stale.server(), "r2:8092": nil, "r3:8092": nil})
	rounds := 0
	for _, wait := range []time.Duration{250, 500, 1000, 2000, 4000, 5000, 5000} {
		rounds++
		f.waiting(3 * rounds)
		next := clk.Now().Add(wait * time.Millisecond)
		peertest.WaitFor(t, "the wait", func() bool {
			at, armed := clk.Next()
			return armed && !at.After(next) && at.After(next.Add(-time.Millisecond))
		})
		if n := f.fleet.asked(); n != 3*rounds {
			t.Fatalf("%d replicas were asked in %d rounds of three", n, rounds)
		}
		clk.Advance(wait * time.Millisecond)
	}
	f.waiting(3 * (rounds + 1))
	if got := f.fleet.dialed[:3]; !slices.Equal(got, []string{"r1:8092", "r2:8092", "r3:8092"}) {
		t.Errorf("the replicas were asked in the order %v", got)
	}
	said := f.Status().Said
	if !strings.Contains(said["r1:8092"], "has not heard from a leader") || !strings.Contains(said["r2:8092"], "dial r2:8092") || len(said) != 3 {
		t.Errorf("the relay says %v", said)
	}
}

// TestLostFeedStartsOver takes up the feed at another replica at once when one
// that lasted ends, and asks the one it lost last. A feed that ended right away
// does not start over, so a relay never asks without a pause.
func TestLostFeedStartsOver(t *testing.T) {
	bubble(t, func(t *testing.T, clk clock.Clock) {
		r1, r2 := newReplica(t, clk, 100), newReplica(t, clk, 100)
		f := follow(t, clk, "0.7.0", map[string]*Server{"r1:8092": r1.server(), "r2:8092": r2.server()})
		if got := f.fed(); got != "r1:8092" {
			t.Fatalf("%s feeds the relay", got)
		}
		// r1 lasts no time at all, r2 longer than the longest wait.
		r1.hear(time.Hour)
		r1.put("eu/b", "1")
		r2.put("eu/b", "1")
		pass(0)
		if got := f.fed(); got != "r2:8092" {
			t.Fatalf("%s feeds the relay", got)
		}
		pass(maxRetry)
		r1.hear(0)
		r2.fail(controlstore.ErrHalted)
		r2.put("eu/c", "1")
		r1.put("eu/c", "1")
		pass(0)
		if got := f.fed(); got != "r1:8092" {
			t.Errorf("%s feeds the relay", got)
		}
		if got := f.fleet.dialed; !slices.Equal(got, []string{"r1:8092", "r2:8092", "r1:8092"}) {
			t.Errorf("the relay asked %v", got)
		}
	})
}

// TestOneAddressManyReplicas: when one address leads to several replicas, a feed
// that ends there comes to another one of them at the same address, at once after
// one that lasted and then with the pauses of any other, and the relay goes on with
// its state.
func TestOneAddressManyReplicas(t *testing.T) {
	bubble(t, func(t *testing.T, clk clock.Clock) {
		r1, r2, r3 := newReplica(t, clk, 100), newReplica(t, clk, 100), newReplica(t, clk, 100)
		f := followFrom(t, clk, "0.7.0", map[string]*Server{"lb:8092": nil}, nil, controlstore.Known{})
		f.fleet.lead("lb:8092", backend{id: "cp-1", s: r1.server()}, backend{id: "cp-2", s: r2.server()}, backend{id: "cp-3", s: r3.server()})
		pass(2 * maxRetry)
		if got := f.Status(); got.Peer != "lb:8092" || got.ServerID != "cp-1" {
			t.Fatalf("the relay is fed by %+v, want by cp-1", got)
		}
		ends := func(r *replica) {
			r.hear(time.Hour)
			r.put("asia/a", "2")
		}
		ends(r1)
		pass(0)
		if got := f.Status(); got.Peer != "lb:8092" || got.ServerID != "cp-2" {
			t.Errorf("once cp-1 is stale the relay is fed by %+v, want by cp-2 at once", got)
		}
		// The next two at this address are stale, and then comes cp-2 again.
		pass(2 * maxRetry)
		r3.hear(time.Hour)
		r2.fail(controlstore.ErrHalted)
		r2.put("asia/a", "2")
		pass(0)
		if got := f.Status(); got.Peer != "" || !strings.Contains(got.Said["lb:8092"], "replica cp-3: refused: this replica has not heard from a leader") {
			t.Errorf("the relay says %+v, want what cp-3 said", got)
		}
		r2.fail(nil)
		pass(2 * minRetry)
		if got := f.Status(); got.Peer != "" || !strings.Contains(got.Said["lb:8092"], "replica cp-1: refused: this replica has not heard from a leader") {
			t.Errorf("the relay says %+v, want what cp-1 said", got)
		}
		pass(4 * minRetry)
		if got := f.Status(); got.ServerID != "cp-2" {
			t.Errorf("the relay is fed by %+v, want by cp-2", got)
		}
		r2.put("eu/b", "1")
		pass(time.Second)
		if !has(f.mirror, "eu/b") || f.Wholes(WholeStart) != 1 || f.Wholes(WholeForgotten)+f.Wholes(WholeSight)+f.Wholes(WholeLost) != 0 {
			t.Error("the relay did not go on with the state that it had from another replica")
		}
	})
}

// TestReasonLoggedOnce: the same of one replica stands in the log once, however
// often the relay asks it and whatever else answers at its address, and again once
// it says something else.
func TestReasonLoggedOnce(t *testing.T) {
	bubble(t, func(t *testing.T, clk clock.Clock) {
		r1, r2 := newReplica(t, clk, 100), newReplica(t, clk, 100)
		r1.hear(time.Hour)
		r2.hear(time.Minute)
		f := followFrom(t, clk, "0.7.0", map[string]*Server{"lb:8092": nil}, nil, controlstore.Known{})
		f.fleet.lead("lb:8092", backend{id: "cp-1", s: r1.server()}, backend{id: "cp-2", s: r2.server()}, backend{id: "cp-3"})
		pass(time.Minute)
		lines := f.logs.with("no relay feed")
		if len(lines) != 3 || !strings.Contains(lines[0], "cp-1") || !strings.Contains(lines[1], "cp-2") || !strings.Contains(lines[2], "dial lb:8092: refused") {
			t.Errorf("after a minute the log has\n%s", strings.Join(lines, ""))
		}
		r2.fail(controlstore.ErrHalted)
		pass(time.Minute)
		if lines := f.logs.with("no relay feed"); len(lines) != 3 {
			// Both are reasons of a replica without a state to give.
			t.Errorf("after another minute the log has\n%s", strings.Join(lines, ""))
		}
		r2.fail(nil)
		r2.leads()
		r2.apply(controlstore.Delete{Bucket: controlstore.BucketRelays, Key: string(relay.ServerID)})
		pass(time.Minute)
		if lines := f.logs.with("is on record"); len(lines) != 1 || !strings.Contains(lines[0], "cp-2") {
			t.Errorf("once cp-2 says something else the log has\n%s", strings.Join(lines, ""))
		}
	})
}

// TestOlderStateUnasked: a relay that is not sure that its deployment lost the
// history takes no older state, whatever the replica says of it, and one that is sure
// takes none of an earlier storeEpoch.
func TestOlderStateUnasked(t *testing.T) {
	for _, reason := range WholeReasons() {
		m := loaded(t)
		f, s, _ := scripted(t, clocktest.New(begin), "0.7.0", m)
		s.say(message{Version: &v07, Batch: &batch{Whole: reason, Items: []json.RawMessage{ofEU(), thing(t, "eu/older")}, At: at(6), Sight: "s"}})
		peertest.WaitFor(t, "the end of the feed", func() bool { return f.Status().Said["r1:8092"] != "" })
		if has(m, "eu/older") || m.Position() != *at(7) || f.Wholes(reason) != 0 {
			t.Errorf("the relay took an older state for %q", reason)
		}
	}
}

// TestHistoryThatWentOn: a deployment that lost its newest entries and wrote others
// since is past the relay, so nothing keeps it from taking that state at once. It
// counts as a history that was lost.
func TestHistoryThatWentOn(t *testing.T) {
	bubble(t, func(t *testing.T, clk clock.Clock) {
		b := newBereft(t, clk)
		for range 3 {
			b.r1.put("eu/other", "1")
		}
		b.fleet.set("r1:8092", b.r1.server())
		pass(maxRetry)
		if has(b.mirror, "eu/lost") || !has(b.mirror, "eu/other") || b.Wholes(WholeLost) != 1 {
			t.Errorf("the relay does not have the history that went on: %+v", b.Status())
		}
	})
}

// TestRestartTakesNewSettings changes the Clusters of a relay: the feed begins
// anew with them, and the relay gets the whole state of what it sees then. Of one
// that its record lacks it gets nothing, and the others stay.
func TestRestartTakesNewSettings(t *testing.T) {
	clk := clocktest.New(begin)
	r := newReplica(t, clk, 100)
	f := follow(t, clk, "0.7.0", map[string]*Server{"r1:8092": r.server()})
	f.reaches(r)
	f.fed()
	f.mu.Lock()
	f.settings.Clusters = []string{"us"}
	f.mu.Unlock()
	f.Restart()
	peertest.WaitFor(t, "the state of the other Cluster", func() bool { return slices.Equal(f.things(), []string{"us/a=1"}) })
	if f.Wholes(WholeSight) != 1 {
		t.Error("the relay did not take the whole state for what it sees")
	}
	f.mu.Lock()
	f.settings.Clusters = []string{"us", "asia"}
	f.mu.Unlock()
	f.Restart()
	r.put("asia/b", "secret")
	r.put("us/b", "1")
	if got := f.reaches(r); !slices.Equal(got, []string{"us/a=1", "us/b=1"}) {
		t.Errorf("the relay has %v", got)
	}
	if f.Wholes(WholeSight) != 1 {
		t.Error("the relay took the whole state once more, and sees nothing else")
	}
}

// TestRelayThatMayNotServeACluster: a relay without a state is refused one while its
// settings name a Cluster that its record lacks, also when it knows from an earlier run
// how far its state was, and gets it once the record has that Cluster. A relay that has
// its state goes on without the Cluster, also over a new connection.
func TestRelayThatMayNotServeACluster(t *testing.T) {
	for _, known := range []controlstore.Known{{}, {Position: controlstore.Position{Epoch: 5, Index: 2}}} {
		t.Run(fmt.Sprintf("known up to %d", known.Position.Index), func(t *testing.T) {
			bubble(t, func(t *testing.T, clk clock.Clock) {
				r := newReplica(t, clk, 100)
				f := followWith(t, clk, "0.7.0", map[string]*Server{"r1:8092": r.server()}, nil, known, func(cfg *FollowerConfig) {
					was := cfg.Settings
					cfg.Settings = func() Settings {
						s := was()
						s.Clusters = []string{"asia", "eu"}
						return s
					}
				})
				pass(maxRetry)
				if said := f.Status().Said["r1:8092"]; !strings.Contains(said, `may not serve the Cluster "asia"`) || f.things() != nil {
					t.Fatalf("the relay has %v, and the replica says %q", f.things(), said)
				}
				r.allow("asia", "eu", "us")
				pass(maxRetry)
				if got, want := f.things(), []string{"asia/a=1", "eu/a=1"}; !slices.Equal(got, want) {
					t.Fatalf("the relay has %v, want %v: %+v", got, want, f.Status())
				}
				r.allow("eu")
				pass(time.Millisecond)
				f.Restart()
				pass(maxRetry)
				if got, want := f.things(), []string{"eu/a=1"}; !slices.Equal(got, want) || f.Status().Peer == "" {
					t.Errorf("the relay has %v, want %v: %+v", got, want, f.Status())
				}
			})
		})
	}
}

// TestBinaryWithoutAVersion refuses a follower that could not judge a format.
func TestBinaryWithoutAVersion(t *testing.T) {
	if _, err := NewFollower(FollowerConfig{BinaryVersion: "next", Clock: clocktest.New(begin)}); !errors.Is(err, controlstore.ErrInvalid) {
		t.Errorf("NewFollower = %v", err)
	}
}
