// Copyright 2027 Revington
// SPDX-License-Identifier: Apache-2.0

package feed

import (
	"context"
	"net"
	"strings"
	"testing"
	"time"

	"github.com/ravindu-rev/ruralz/internal/clock"
	"github.com/ravindu-rev/ruralz/internal/controlstore"
)

// bereft is a relay that has the state of a replica that is gone, with the thing
// eu/lost: what its deployment lost, as far as r1 and r2 tell, which are at an
// older state.
type bereft struct {
	*following
	gone, r1, r2 *replica
}

// newBereft returns such a relay, for which nothing answers yet.
func newBereft(t *testing.T, clk clock.Clock) *bereft {
	t.Helper()
	b := &bereft{gone: newReplica(t, clk, 100), r1: newReplica(t, clk, 100), r2: newReplica(t, clk, 100)}
	for range 3 {
		b.gone.put("eu/lost", "1")
	}
	b.following = follow(t, clk, "0.7.0", map[string]*Server{"gone:8092": b.gone.server(), "r1:8092": nil, "r2:8092": nil})
	pass(time.Second)
	if b.fed(); !has(b.mirror, "eu/lost") {
		t.Fatal("the relay does not have the newest state")
	}
	b.vanish()
	return b
}

// vanish takes the replica with the newest state away.
func (b *bereft) vanish() {
	b.fleet.set("gone:8092", nil)
	b.gone.fail(controlstore.ErrHalted)
	b.gone.put("asia/a", "2")
	pass(time.Millisecond)
}

// keeps checks for a time that the relay keeps its state.
func (b *bereft) keeps(d time.Duration, while string) {
	b.t.Helper()
	pass(d)
	if !has(b.mirror, "eu/lost") {
		b.t.Fatalf("%s: the relay gave up its state", while)
	}
}

// takes checks that the relay takes the state that is left, and not soon.
func (b *bereft) takes(after string) {
	b.t.Helper()
	b.keeps(controlstore.RebalanceAfter-maxRetry, after)
	pass(4 * maxRetry)
	if has(b.mirror, "eu/lost") || b.Wholes(WholeLost) != 1 {
		b.t.Errorf("%s: the relay keeps a state that the deployment lost, and says %v", after, b.Status().Said)
	}
}

// once has r say once more how far it is, and nothing after that.
func (b *bereft) once(address string, r *replica) {
	b.t.Helper()
	answered := make(chan struct{}, 16)
	r.mu.Lock()
	r.leader = func(context.Context) (controlstore.Position, error) {
		answered <- struct{}{}
		return r.position(), nil
	}
	r.mu.Unlock()
	b.fleet.set(address, r.server())
	<-answered
	b.fleet.set(address, nil)
	r.mu.Lock()
	r.leader = nil
	r.mu.Unlock()
	pass(time.Millisecond)
	if said := b.Status().Said[address]; !strings.Contains(said, errOutlived.Error()) {
		b.t.Fatalf("the replica at %s said %q", address, said)
	}
}

// breaksOff is a connection that ends at once.
func breaksOff(context.Context) (net.Conn, error) {
	near, far := net.Pipe()
	_ = far.Close()
	return near, nil
}

// TestOneBehindAndThenSilence: one replica says once that it is behind, and then
// nobody answers for longer than it takes. That is no verdict: the replica has to
// say so again from the start.
func TestOneBehindAndThenSilence(t *testing.T) {
	bubble(t, func(t *testing.T, clk clock.Clock) {
		b := newBereft(t, clk)
		b.once("r1:8092", b.r1)
		b.keeps(2*controlstore.RebalanceAfter, "nobody answers")
		b.fleet.set("r1:8092", b.r1.server())
		b.takes("one says so from now on")
	})
}

// TestOneBehindAndOthersStale: the same with others that are stale: whichever of
// them hears from a leader again does not get rid of the newer state.
func TestOneBehindAndOthersStale(t *testing.T) {
	bubble(t, func(t *testing.T, clk clock.Clock) {
		b := newBereft(t, clk)
		b.r2.hear(time.Hour)
		b.fleet.set("r2:8092", b.r2.server())
		b.once("r1:8092", b.r1)
		b.keeps(2*controlstore.RebalanceAfter, "the other replica is stale")
		b.r2.hear(0)
		b.keeps(2*maxRetry, "the other replica hears from a leader again")
	})
}

// TestBehindWithAGap: a replica whose connection broke once in between has to say
// so for the whole time again.
func TestBehindWithAGap(t *testing.T) {
	bubble(t, func(t *testing.T, clk clock.Clock) {
		b := newBereft(t, clk)
		b.fleet.set("r1:8092", b.r1.server())
		b.keeps(controlstore.RebalanceAfter-maxRetry, "one says so")
		b.fleet.put("r1:8092", breaksOff)
		b.keeps(2*maxRetry, "its connections break")
		b.fleet.set("r1:8092", b.r1.server())
		b.takes("it says so again")
	})
}

// TestEveryReplicaBehind: when every replica says for RebalanceAfter that the
// leader is behind the relay, the relay takes the state that there is, and goes on
// with its changes.
func TestEveryReplicaBehind(t *testing.T) {
	bubble(t, func(t *testing.T, clk clock.Clock) {
		b := newBereft(t, clk)
		b.fleet.set("r1:8092", b.r1.server())
		b.fleet.set("r2:8092", b.r2.server())
		until := func(what string, cond func() bool) time.Time {
			t.Helper()
			for range 10_000 {
				if cond() {
					return clk.Now()
				}
				pass(10 * time.Millisecond)
			}
			t.Fatalf("%s: never, as %v", what, b.Status().Said)
			return time.Time{}
		}
		first := until("a first answer", func() bool {
			return strings.Contains(b.Status().Said["r1:8092"], errOutlived.Error())
		})
		taken := until("the state that is left", func() bool { return !has(b.mirror, "eu/lost") })
		if d := taken.Sub(first); d < controlstore.RebalanceAfter-10*time.Millisecond || d > controlstore.RebalanceAfter+maxRetry {
			t.Errorf("the relay took the older state %s after the first answer, want %s", d, controlstore.RebalanceAfter)
		}
		for _, r := range []*replica{b.r1, b.r2} {
			r.put("eu/next", "1")
		}
		pass(time.Second)
		if !has(b.mirror, "eu/next") || b.Status().Peer == "" {
			t.Errorf("the relay does not follow the state that it took: %+v", b.Status())
		}
		if n := b.Wholes(WholeLost); n != 1 {
			t.Errorf("the relay took %d older states, want one", n)
		}
	})
}

// TestBehindInAnEarlierStoreEpoch: a replica of an earlier storeEpoch is behind
// for ever, however far its own log is: the deployment that it belongs to is over.
func TestBehindInAnEarlierStoreEpoch(t *testing.T) {
	bubble(t, func(t *testing.T, clk clock.Clock) {
		b := newBereft(t, clk)
		b.gone.fail(nil)
		b.gone.apply(controlstore.AcceptAnchorSet{AnchorSet: controlstore.AnchorSet{Version: 9, Epoch: 9, Signed: []byte("anchors")}})
		b.fleet.set("gone:8092", b.gone.server())
		pass(2 * maxRetry)
		if p := b.mirror.Position(); p.Epoch != 9 {
			t.Fatalf("the relay is at %+v, want storeEpoch 9", p)
		}
		b.vanish()
		for range 50 {
			b.r1.put("asia/a", "3")
		}
		b.fleet.set("r1:8092", b.r1.server())
		b.keeps(20*controlstore.RebalanceAfter, "one of an earlier storeEpoch says so")
		if said := b.Status().Said["r1:8092"]; !strings.Contains(said, "storeEpoch 5, behind the relay") {
			t.Errorf("the relay says %q", said)
		}
		if f, _ := b.Freshness(); f != controlstore.Rebalancing {
			t.Errorf("the relay is %s with a state that nobody confirms", f)
		}
	})
}

// TestBehindWithOneGoneForGood: a replica that never answers again keeps nobody
// from the state that is left. It only takes longer, as the relay waits for it
// each time.
func TestBehindWithOneGoneForGood(t *testing.T) {
	bubble(t, func(t *testing.T, clk clock.Clock) {
		b := newBereft(t, clk)
		b.fleet.put("r2:8092", func(ctx context.Context) (net.Conn, error) {
			if err := clk.Sleep(ctx, controlstore.SilenceLimit); err != nil {
				return nil, err
			}
			return nil, controlstore.ErrSilent
		})
		b.fleet.set("r1:8092", b.r1.server())
		b.keeps(controlstore.RebalanceAfter, "one says so and one is gone")
		pass(2 * controlstore.RebalanceAfter)
		if has(b.mirror, "eu/lost") {
			t.Errorf("the relay waits for a replica that is gone: %v", b.Status().Said)
		}
	})
}

// TestBehindGoesByTheReplica: who says that the leader is behind the relay is the
// replica that the certificate names, and not the address, which may lead to
// another one each time. Two of them that say so for a while, one after the other,
// make no verdict together, and one makes it alone, whatever else answers there.
func TestBehindGoesByTheReplica(t *testing.T) {
	atOneAddress := func(t *testing.T, clk clock.Clock) *bereft {
		t.Helper()
		b := newBereft(t, clk)
		b.mu.Lock()
		b.settings.Peers = []string{"lb:8092"}
		b.mu.Unlock()
		return b
	}
	bubble(t, func(t *testing.T, clk clock.Clock) {
		b := atOneAddress(t, clk)
		b.fleet.lead("lb:8092", backend{id: "r1", s: b.r1.server()})
		b.keeps(controlstore.RebalanceAfter-maxRetry, "one replica says so")
		b.fleet.lead("lb:8092", backend{id: "r2", s: b.r2.server()})
		b.keeps(controlstore.RebalanceAfter-maxRetry, "another replica says so at the same address")
	})
	bubble(t, func(t *testing.T, clk clock.Clock) {
		b := atOneAddress(t, clk)
		stale := newReplica(t, clk, 100)
		stale.hear(time.Hour)
		b.fleet.lead("lb:8092", backend{id: "r1", s: b.r1.server()}, backend{id: "r2"}, backend{id: "r3", s: stale.server()})
		b.keeps(controlstore.RebalanceAfter-maxRetry, "one says so beside one that is gone and one that is stale")
		pass(2 * controlstore.RebalanceAfter)
		if has(b.mirror, "eu/lost") || b.Wholes(WholeLost) != 1 {
			t.Errorf("what answers beside it at the same address keeps a replica from being heard: %v", b.Status().Said)
		}
	})
}

// TestBehindWithAFailedDial: a dial that fails at the address that a replica
// advertises is a gap in what it says, and one that fails at another address is
// none, since nobody knows whom it would have led to.
func TestBehindWithAFailedDial(t *testing.T) {
	bubble(t, func(t *testing.T, clk clock.Clock) {
		for address, gap := range map[string]bool{"r1:8092": true, "lb:8092": false} {
			r, knew := newReplica(t, clk, 100), newReplica(t, clk, 100)
			knew.put("eu/lost", "1")
			f := followFrom(t, clk, "0.7.0", map[string]*Server{address: nil}, nil, controlstore.Known{
				Position: knew.position(), Members: []controlstore.Member{{ServerID: "r1", Address: "r1:8092"}},
			})
			f.fleet.lead(address, backend{id: "r1", s: r.server()})
			pass(controlstore.RebalanceAfter - maxRetry)
			f.fleet.lead(address, backend{id: "r1"})
			pass(2 * maxRetry)
			f.fleet.lead(address, backend{id: "r1", s: r.server()})
			pass(3 * maxRetry)
			if taken := f.Status().Peer != ""; taken == gap {
				t.Errorf("%s: the relay takes the state that is left %t after a failed dial, want %t", address, taken, !gap)
			}
			f.cancel()
		}
	})
}

// TestBehindTheLeaderToo: a replica that only lags says nothing about the history,
// since its leader has it, and neither does one that cannot ask the leader. Once it
// caught up the relay goes on with its state.
func TestBehindTheLeaderToo(t *testing.T) {
	bubble(t, func(t *testing.T, clk clock.Clock) {
		b := newBereft(t, clk)
		b.r1.follows(b.gone)
		b.fleet.set("r1:8092", b.r1.server())
		b.keeps(20*controlstore.RebalanceAfter, "a replica lags behind its leader")
		b.r1.mu.Lock()
		b.r1.leader = func(context.Context) (controlstore.Position, error) {
			return controlstore.Position{}, controlstore.ErrNoLeader
		}
		b.r1.mu.Unlock()
		b.keeps(20*controlstore.RebalanceAfter, "a replica cannot ask the leader")
		b.r1.catchUp(b.gone)
		pass(2 * maxRetry)
		if got := b.fed(); got != "r1:8092" || !has(b.mirror, "eu/lost") || b.Wholes(WholeStart) != 1 {
			t.Errorf("the relay did not go on with its state: %+v", b.Status())
		}
		for _, reason := range WholeReasons() {
			if n := b.Wholes(reason); n != 0 && reason != WholeStart {
				t.Errorf("the relay took %d whole states for %q", n, reason)
			}
		}
	})
}

// TestBehindAndOneThatHasIt: a replica that has the history speaks against its
// loss, also when it is stale, and so does a leader that is as far as the relay.
func TestBehindAndOneThatHasIt(t *testing.T) {
	bubble(t, func(t *testing.T, clk clock.Clock) {
		b := newBereft(t, clk)
		b.r2.catchUp(b.gone)
		b.r2.hear(time.Hour)
		b.fleet.set("r1:8092", b.r1.server())
		b.fleet.set("r2:8092", b.r2.server())
		b.keeps(20*controlstore.RebalanceAfter, "a stale replica has the history")
		lagging := newReplica(t, clk, 100)
		lagging.follows(b.r2)
		b.fleet.set("r2:8092", lagging.server())
		b.keeps(20*controlstore.RebalanceAfter, "a replica has a leader with the history")
		b.fleet.set("r2:8092", nil)
		b.takes("nobody speaks against it any more")
	})
}

// TestBehindUntilOneFeeds: a feed in between says that the history is there.
func TestBehindUntilOneFeeds(t *testing.T) {
	bubble(t, func(t *testing.T, clk clock.Clock) {
		b := newBereft(t, clk)
		b.fleet.set("r1:8092", b.r1.server())
		b.keeps(controlstore.RebalanceAfter-maxRetry, "one says so")
		b.gone.fail(nil)
		b.fleet.set("gone:8092", b.gone.server())
		pass(2 * maxRetry)
		if got := b.fed(); got != "gone:8092" {
			t.Fatalf("%s feeds the relay", got)
		}
		b.vanish()
		b.takes("the replica with the history is gone again")
	})
}

// TestUnknownToOneBehind: a replica that is behind the relay may not know it yet,
// so its word never ends the relay, also once the relay is sure that the history
// is lost. A replica that is not behind ends it at once.
func TestUnknownToOneBehind(t *testing.T) {
	bubble(t, func(t *testing.T, clk clock.Clock) {
		b := newBereft(t, clk)
		b.r2.m, b.r2.log = controlstore.NewMachine(v07, controlstore.KeepChanges(100)), nil
		b.r2.apply(controlstore.InitVersion{Version: v07})
		b.r2.apply(controlstore.AcceptAnchorSet{AnchorSet: controlstore.AnchorSet{Version: 5, Epoch: 5, Signed: []byte("anchors")}})
		b.fleet.set("r2:8092", b.r2.server())
		b.keeps(20*controlstore.RebalanceAfter, "a replica does not know the relay")
		if said := b.Status().Said["r2:8092"]; !strings.Contains(said, "no relay relay-1 is on record") {
			t.Errorf("the relay says %q", said)
		}
		b.fleet.set("r1:8092", b.r1.server())
		b.takes("the other replica says that the history is lost")
		for range 10 {
			b.r2.put("asia/a", "1")
		}
		b.r1.fail(controlstore.ErrHalted)
		b.r1.put("asia/a", "1")
		if err := b.ends(); err == nil || !strings.Contains(err.Error(), "no relay relay-1 is on record") {
			t.Errorf("Run = %v, want the halt of a removed relay", err)
		}
	})
}

// TestDoubtNeedsSeveralAnswers: the time between two answers counts for no more
// than SilenceLimit, so a relay that did not run for a while asks as often as any
// other, and a replica that left the settings counts no longer.
func TestDoubtNeedsSeveralAnswers(t *testing.T) {
	var d doubt
	now := begin
	again := func(id controlstore.ServerID, after time.Duration) bool {
		now = now.Add(after)
		d.again(asked{address: string(id) + ":8092", id: id}, now)
		return d.lost()
	}
	if again("r1", 0) || again("r1", time.Hour) || again("r1", time.Hour) {
		t.Error("two waits of a relay that did not run make a verdict")
	}
	if !again("r1", time.Hour) {
		t.Error("four answers over the whole time make no verdict")
	}
	if !again("r2", 0) || !again("r2", time.Second) {
		t.Error("the word of another replica ends the verdict")
	}
	d.keep([]string{"r2:8092", "r3:8092"})
	if d.lost() || len(d.runs) != 1 {
		t.Errorf("a replica that is asked no longer still counts: %v", d.runs)
	}
	if again("r1", 0) {
		t.Error("its old answers count once it is asked again")
	}
	for range 30 {
		again("r1", time.Second)
	}
	if !d.lost() {
		t.Error("an answer each second for 30 s makes no verdict")
	}
	d.otherwise("r1")
	if d.lost() {
		t.Error("the verdict outlives another answer")
	}
	for range 30 {
		again("r1", time.Second)
	}
	d.denied()
	if d.lost() || len(d.runs) != 0 {
		t.Error("the verdict outlives a replica that has the history")
	}
}

// TestOutlived compares where a relay and a leader are.
func TestOutlived(t *testing.T) {
	at := controlstore.Position{Epoch: 5, Index: 10}
	for name, tc := range map[string]struct {
		leader *controlstore.Position
		want   bool
	}{
		"no leader":                 {nil, false},
		"behind":                    {&controlstore.Position{Epoch: 5, Index: 9}, true},
		"as far":                    {&controlstore.Position{Epoch: 5, Index: 10}, false},
		"further":                   {&controlstore.Position{Epoch: 5, Index: 11}, false},
		"in an earlier storeEpoch":  {&controlstore.Position{Epoch: 4, Index: 9}, false},
		"in a later storeEpoch":     {&controlstore.Position{Epoch: 6, Index: 1}, false},
		"nowhere, without an epoch": {&controlstore.Position{}, false},
	} {
		if got := outlived(at, tc.leader); got != tc.want {
			t.Errorf("%s: outlived = %t, want %t", name, got, tc.want)
		}
	}
}
