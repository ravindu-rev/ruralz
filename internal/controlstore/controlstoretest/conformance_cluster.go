// Copyright 2027 Revington
// SPDX-License-Identifier: Apache-2.0

package controlstoretest

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"slices"
	"sync"
	"testing"

	"github.com/ravindu-rev/ruralz/internal/controlstore"
	"github.com/ravindu-rev/ruralz/internal/errcode"
)

// RunClusterConformance checks what Ruralz Control relies on in a Control
// Store driver that runs several replicas.
func RunClusterConformance(t *testing.T, on Runner) {
	runCases(t, on, []conformanceCase{
		{"loss of the leader", testLostLeader},
		{"content", testContent},
		{"removed replica", testRemovedReplica},
		{"handed over leadership", testTransfer},
		{"leader that steps down", testStepDown},
		{"deposed leader", testDeposedLeader},
		{"forwarding", testForwarding},
		{"reports", testReports},
		{"relays", testRelays},
		{"changes for relays", testChanges},
		{"upgrade", testUpgrade},
		{"backup of a follower", func(c *trial) {
			c.three()
			c.testRestore(c.followers()[0])
		}},
	})
}

// testLostLeader: every replica has what was committed, the others elect
// another leader when theirs stops, and it catches up when it comes back.
func testLostLeader(c *trial) {
	t := c.t
	c.three()
	c.applied(c.propose(put("a", "1")).Index)
	old := c.leader()
	lead := c.await(old)
	for id, r := range c.running {
		if got, ok := record(r, "a"); !ok || got != "1" {
			t.Errorf("replica %s has the record %q, %v", id, got, ok)
		}
		if f, age := r.Freshness(); f != controlstore.Fresh {
			t.Errorf("replica %s is %s for %s although there is a leader", id, f, age)
		}
		c.Until("replica "+string(id)+" to know the leader", func() bool {
			got, addr := r.Leader()
			return got == old.ServerID() && addr != ""
		})
		if r != old && r.LeaderInfo() != 0 {
			t.Errorf("LeaderInfo of the follower %s is not 0", id)
		}
	}
	if _, err := c.ask(c.followers()[0], put("x", "y")); !errors.Is(err, controlstore.ErrNoLeader) || controlstore.CodeOf(err) != controlstore.CodeNoLeader {
		t.Errorf("a proposal on a follower = %v, want RZ-CP-004", err)
	}
	c.stop(old.ServerID())
	next := c.leader()
	if l := c.await(next); l.Term <= lead.Term {
		t.Errorf("the next leader has the term %d, want one above %d", l.Term, lead.Term)
	}
	c.propose(put("b", "2"))
	r := c.start(old.ServerID(), Settings{})
	c.Until("the replica that came back to catch up", func() bool { got, _ := record(r, "b"); return got == "2" })
	c.Until("it to be fresh", func() bool { f, _ := r.Freshness(); return f == controlstore.Fresh })
}

// testContent: an object is stored before an entry references it, and a replica
// that missed it fetches it before it serves an assignment that names it.
func testContent(c *trial) {
	t := c.t
	c.three()
	c.epoch(9)
	away := c.followers()[1].ServerID()
	c.stop(away)
	rev := c.revision(`{"routes":[]}`)
	a := assignment(rev, 9, 1, "s")
	c.applied(c.propose(ops(controlstore.Assign{Assignment: a})).Index)
	r := c.start(away, Settings{})
	c.Until("the content that the replica missed", func() bool { return r.HasContent(rev.Digest()) })
	c.Until("the replica to serve the assignment", func() bool { return r.MayServe(a, true) })
	for id, r := range c.running {
		if got, err := c.content(r, rev.Digest()); err != nil || !bytes.Equal(got.Data, rev.Data) {
			t.Errorf("Content on %s = %q, %v", id, got.Data, err)
		}
	}
	lone := controlstore.Object{Kind: controlstore.KindPlan, Format: "plan.v1", Data: []byte("for later")}
	l := c.leader()
	c.Do("an object stored ahead", func(ctx context.Context) {
		if err := l.PutContent(ctx, lone); err != nil {
			t.Errorf("PutContent: %v", err)
		}
	})
	if got, err := c.content(c.followers()[0], lone.Digest()); err != nil || !bytes.Equal(got.Data, lone.Data) {
		t.Errorf("Content that no entry references = %q, %v", got.Data, err)
	}
}

// remove has a replica remove another one.
func (c *trial) remove(by controlstore.Replica, id controlstore.ServerID, audit string) error {
	c.t.Helper()
	var err error
	c.Do("the removal of "+string(id), func(ctx context.Context) { err = by.RemoveVoter(ctx, id, []byte(audit)) })
	return err
}

// testRemovedReplica: the leader removes another replica, in one entry with
// what the audit log says of it. That one never writes again, nor does its
// data directory serve as if it were current.
func testRemovedReplica(c *trial) {
	t := c.t
	c.three()
	l, fs := c.leader(), c.followers()
	gone := fs[1].ServerID()
	for _, tc := range []struct {
		name string
		by   controlstore.Replica
		id   controlstore.ServerID
		want error
	}{
		{"the leader", l, l.ServerID(), controlstore.ErrRemoveRefused},
		{"a voter by a follower", fs[0], gone, controlstore.ErrNoLeader},
		{"a server that nobody knows", l, "nobody", controlstore.ErrNotFound},
	} {
		if err := c.remove(tc.by, tc.id, "refused"); !errors.Is(err, tc.want) {
			t.Errorf("removing %s = %v, want %v", tc.name, err, tc.want)
		}
	}
	c.stop(gone)
	if err := c.remove(l, gone, "removed a replica"); err != nil {
		t.Fatalf("RemoveVoter = %v", err)
	}
	c.view(l, func(v controlstore.View) {
		if !v.Revoked(gone) || v.IsMember(gone) || len(v.Members()) != 2 {
			t.Errorf("after the removal, Members = %+v, and the server ID is revoked: %v", v.Members(), v.Revoked(gone))
		}
	})
	if got := audits(l); !slices.Contains(got, "removed a replica") || slices.Contains(got, "refused") {
		t.Errorf("the audit log holds %q, want the removal and no refused one", got)
	}
	c.applied(c.propose(put("after", "1")).Index)
	if err := c.remove(l, gone, "again"); !errors.Is(err, controlstore.ErrNotFound) {
		t.Errorf("removing it again = %v, want ErrNotFound", err)
	}
	r, err := c.try(gone, Settings{})
	if err != nil {
		var h *controlstore.HaltError
		if !errors.As(err, &h) || h.Reason != controlstore.HaltRemoved {
			t.Errorf("the removed replica starts with %v, want a halt for %q", err, controlstore.HaltRemoved)
		}
		return
	}
	// Under raft nobody tells it, as nobody lets it in.
	c.Until("the removed replica to go stale", func() bool { f, _ := r.Freshness(); return f != controlstore.Fresh })
	if _, ok := record(r, "after"); ok {
		t.Error("the removed replica learned of an entry after its removal")
	}
	if _, err := c.ask(r, put("x", "y")); !errors.Is(err, controlstore.ErrNoLeader) {
		t.Errorf("a proposal of the removed replica = %v, want RZ-CP-004", err)
	}
}

// transfer asks a replica to hand over the leadership of from.
func (c *trial) transfer(r controlstore.Replica, from controlstore.ServerID) error {
	c.t.Helper()
	var err error
	c.Do("the answer to a transfer", func(ctx context.Context) { err = r.TransferLeadership(ctx, from) })
	return err
}

// handOver has the leader l, whose term is lead, hand over to another replica.
// The driver of l may learn of it a moment after the transfer.
func (c *trial) handOver(l controlstore.Replica, lead controlstore.Leadership) {
	c.t.Helper()
	if err := c.transfer(l, l.ServerID()); err != nil {
		c.t.Fatalf("TransferLeadership = %v", err)
	}
	c.lost(lead)
}

// lost waits until the leadership lead is over.
func (c *trial) lost(lead controlstore.Leadership) {
	c.t.Helper()
	c.Until("Lost to close", func() bool {
		select {
		case <-lead.Lost():
			return true
		default:
			return false
		}
	})
}

// testTransfer: a leader hands over to another voter, and has nobody to hand
// over to alone; whoever asks for a replica that does not lead changes nothing.
func testTransfer(c *trial) {
	t := c.t
	solo := c.start("r1", Settings{})
	c.await(solo)
	if err := c.transfer(solo, "r1"); !errors.Is(err, controlstore.ErrNoLeader) {
		t.Errorf("a transfer without another voter = %v, want RZ-CP-004", err)
	}
	c.start("r2", Settings{})
	c.start("r3", Settings{})
	l := c.leader()
	lead := c.await(l)
	if err := c.transfer(l, c.followers()[0].ServerID()); err != nil {
		t.Errorf("a transfer from a follower = %v, want none and no error", err)
	}
	select {
	case <-lead.Lost():
		t.Error("the leadership ended although a follower was named")
	default:
	}
	c.propose(put("before", "1"))
	c.handOver(l, lead)
	next := c.leader()
	if next == l {
		t.Error("the same replica leads after the transfer")
	}
	if after := c.await(next); after.Term <= lead.Term {
		t.Errorf("the next leader has the term %d, want one above %d", after.Term, lead.Term)
	}
	if got, ok := record(next, "before"); !ok || got != "1" {
		t.Errorf("the next leader has the record %q, %v", got, ok)
	}
}

// testStepDown: a leader that steps down for a stop has another replica take
// over, and serves on as a follower of that one until it shuts down. A replica
// that is alone leads on, and a follower that steps down changes nothing.
func testStepDown(c *trial) {
	t := c.t
	stepDown := func(r controlstore.Replica) {
		t.Helper()
		var err error
		c.Do("the step down of "+string(r.ServerID()), func(ctx context.Context) { err = r.StepDown(ctx) })
		if err != nil {
			t.Errorf("StepDown of %s = %v", r.ServerID(), err)
		}
	}
	settings := func(self controlstore.ServerID) Settings {
		return Settings{ForwardHandler: func(_ context.Context, pc *controlstore.PeerConn) { _, _ = io.WriteString(pc, string(self)+" leads\n") }}
	}
	solo := c.start("r1", settings("r1"))
	c.await(solo)
	stepDown(solo)
	if _, err := c.ask(solo, put("alone", "1")); err != nil {
		t.Errorf("a proposal of a replica that is alone, after its StepDown = %v", err)
	}
	c.start("r2", settings("r2"))
	c.start("r3", settings("r3"))
	l := c.leader()
	lead := c.await(l)
	stepDown(c.followers()[0])
	select {
	case <-lead.Lost():
		t.Error("the leadership ended although a follower stepped down")
	default:
	}
	stepDown(l)
	c.lost(lead)
	next := c.leader()
	if next == l {
		t.Error("the replica that stepped down leads")
	}
	c.propose(put("after", "1"))
	c.Until("the next leader's entry on the former one", func() bool { got, _ := record(l, "after"); return got == "1" })
	c.Do("a connection of the former leader to the next one", func(ctx context.Context) {
		conn, err := l.DialLeader(ctx)
		if err != nil {
			t.Errorf("DialLeader of the former leader: %v", err)
			return
		}
		defer func() { _ = conn.Close() }()
		if got, err := bufio.NewReader(conn).ReadString('\n'); err != nil || got != string(next.ServerID())+" leads\n" {
			t.Errorf("the next leader answers %q, %v", got, err)
		}
	})
	c.stop(l.ServerID())
	if err := l.View(func(controlstore.View) {}); !errors.Is(err, controlstore.ErrClosed) {
		t.Errorf("View after the stop = %v, want ErrClosed", err)
	}
}

// testDeposedLeader: an assignment that a leader signed before it was deposed
// is never accepted, nor served, once another one took its place in the order.
func testDeposedLeader(c *trial) {
	t := c.t
	c.three()
	c.epoch(11)
	first, second := c.revision("one"), c.revision("two")
	committed := c.propose(ops(controlstore.Assign{Assignment: assignment(first, 11, 1, "the first leader")}))
	old := c.leader()
	stale := assignment(second, 11, 2, "the first leader")
	c.handOver(old, c.await(old))
	if lead := c.await(c.leader()); lead.BarrierIndex < committed.Index {
		t.Errorf("the next leader began after the entry %d, want all up to %d applied", lead.BarrierIndex, committed.Index)
	}
	fresh := assignment(first, 11, 2, "the second leader")
	c.propose(ops(controlstore.Assign{Assignment: fresh}))
	l := c.leader()
	res, err := c.ask(l, ops(controlstore.Assign{Assignment: stale}))
	var rej *controlstore.Rejection
	if !errors.Is(err, controlstore.ErrRejected) || !errors.As(err, &rej) || rej.Reason != controlstore.RejectFence || rej.Fence != fresh.Fence {
		t.Fatalf("the stale assignment = %v, %+v, want a rejection at the fence of the fresh one", err, res.Rejected)
	}
	c.applied(res.Index)
	for id, r := range c.running {
		c.view(r, func(v controlstore.View) {
			if v.Accepted(stale) || !v.Accepted(fresh) {
				t.Errorf("replica %s accepted the stale assignment (%v), or not the fresh one (%v)", id, v.Accepted(stale), !v.Accepted(fresh))
			}
		})
		if r.MayServe(stale, false) || r.MayServe(stale, true) {
			t.Errorf("replica %s may serve the stale assignment", id)
		}
	}
}

// codeDenied is a refusal that the Control Store itself never gives.
const codeDenied = "RZ-CP-007"

// testForwarding: a status request reaches the leader under the identity of the
// replica that sent it, and a connection of DialLeader its forward Handler; the
// answers come back, a refusal with its code.
func testForwarding(c *trial) {
	t := c.t
	var mu sync.Mutex
	asked := map[controlstore.ServerID]controlstore.PeerIdentity{}
	dialed := map[controlstore.ServerID]controlstore.PeerConn{}
	settings := func(self controlstore.ServerID) Settings {
		return Settings{
			StatusHandler: func(_ context.Context, from controlstore.PeerIdentity, kind string, payload json.RawMessage) (json.RawMessage, error) {
				mu.Lock()
				asked[self] = from
				mu.Unlock()
				switch kind {
				case "refuse":
					return nil, controlstore.Errorf(controlstore.ErrFinalize, "not now")
				case "deny":
					return nil, errcode.Errorf(codeDenied, "not for %s", from.ServerID)
				}
				return json.Marshal(string(self) + " answers " + string(payload))
			},
			ForwardHandler: func(_ context.Context, pc *controlstore.PeerConn) {
				mu.Lock()
				dialed[self] = controlstore.PeerConn{Class: pc.Class, Peer: pc.Peer}
				mu.Unlock()
				if line, err := bufio.NewReader(pc).ReadString('\n'); err == nil {
					_, _ = io.WriteString(pc, string(self)+" got "+line)
				}
			},
		}
	}
	for _, id := range []controlstore.ServerID{"r1", "r2", "r3"} {
		c.start(id, settings(id))
	}
	l, f := c.leader(), c.followers()[0]
	ask := func(r controlstore.Replica, kind, payload string) (string, error) {
		t.Helper()
		var out json.RawMessage
		var err error
		c.Do("the answer to a status request", func(ctx context.Context) { out, err = r.SendStatus(ctx, kind, json.RawMessage(payload)) })
		return string(out), err
	}
	for _, r := range []controlstore.Replica{f, l} {
		want := `"` + string(l.ServerID()) + ` answers {}"`
		if got, err := ask(r, "ack", "{}"); err != nil || got != want {
			t.Errorf("SendStatus on %s = %s, %v, want %s", r.ServerID(), got, err, want)
		}
		mu.Lock()
		if got := asked[l.ServerID()]; got.Role != controlstore.RoleReplica || got.ServerID != r.ServerID() {
			t.Errorf("the leader saw the request of %s as one of %+v", r.ServerID(), got)
		}
		mu.Unlock()
		for kind, want := range map[string]controlstore.StatusError{
			"refuse": {Code: controlstore.CodeFinalize, Detail: "not now"},
			"deny":   {Code: codeDenied, Detail: "not for " + string(r.ServerID())},
		} {
			var refused *controlstore.StatusError
			if _, err := ask(r, kind, "{}"); !errors.As(err, &refused) || *refused != want || controlstore.CodeOf(err) != want.Code {
				t.Errorf("the request %q of %s = %v, want the leader's refusal %v", kind, r.ServerID(), err, &want)
			}
		}
	}
	if _, err := ask(f, controlstore.StatusReplica, "{}"); !errors.Is(err, controlstore.ErrInvalid) {
		t.Errorf("a status request of the store's own kind = %v, want ErrInvalid", err)
	}
	c.Do("the answer on a forwarded connection", func(ctx context.Context) {
		conn, err := f.DialLeader(ctx)
		if err != nil {
			t.Errorf("DialLeader: %v", err)
			return
		}
		defer func() { _ = conn.Close() }()
		if _, err := io.WriteString(conn, "a write\n"); err != nil {
			t.Errorf("write to the leader: %v", err)
		}
		if got, err := bufio.NewReader(conn).ReadString('\n'); err != nil || got != string(l.ServerID())+" got a write\n" {
			t.Errorf("the leader answers %q, %v", got, err)
		}
	})
	mu.Lock()
	if got := dialed[l.ServerID()]; got.Class != controlstore.ClassForward || got.Peer.Role != controlstore.RoleReplica || got.Peer.ServerID != f.ServerID() {
		t.Errorf("the leader served a connection of class %v from %+v, want the follower's", got.Class, got.Peer)
	}
	mu.Unlock()
	c.Do("DialLeader on the leader", func(ctx context.Context) {
		if _, err := l.DialLeader(ctx); !errors.Is(err, controlstore.ErrInvalid) {
			t.Errorf("DialLeader on the leader = %v, want ErrInvalid", err)
		}
	})
}

// testReports: the leader has the newest report of every replica, and nobody
// else has one.
func testReports(c *trial) {
	t := c.t
	ids := []controlstore.ServerID{"r1", "r2", "r3"}
	for _, id := range ids {
		c.start(id, Settings{ConfigDigest: func() string { return "sha256:" + string(id) }})
	}
	index := c.propose(put("a", "1")).Index
	c.applied(index)
	var got []controlstore.LiveReport
	c.Until("the reports of every replica", func() bool {
		c.Clock().Advance(controlstore.ReportInterval)
		got = c.leader().LiveReports()
		return len(got) == len(ids) && !slices.ContainsFunc(got, func(r controlstore.LiveReport) bool { return r.AppliedIndex < index })
	})
	for i, id := range ids {
		r := got[i]
		if r.ServerID != id || r.Address == "" || r.ConfigDigest != "sha256:"+string(id) || r.BinaryVersion != FirstRelease || r.At.IsZero() {
			t.Errorf("the report %d is %+v, want that of %s", i, r, id)
		}
	}
	for _, r := range c.followers() {
		if got := r.LiveReports(); got != nil {
			t.Errorf("the follower %s has the reports %+v", r.ServerID(), got)
		}
	}
}

// finalize asks the leader to finalize.
func (c *trial) finalize(audit string) error {
	c.t.Helper()
	l := c.leader()
	var err error
	c.Do("the answer to a finalize", func(ctx context.Context) { err = l.Finalize(ctx, []byte(audit)) })
	return err
}

// testUpgrade: the replicas run the next release on the Control Store version
// before until an operator finalizes, which the store refuses until every
// replica runs it and the 24-hour soak is over. From then on a binary of the
// release before halts, and one that is two releases ahead is not let in until
// every replica has left the version before behind.
func testUpgrade(c *trial) {
	t := c.t
	c.three()
	refused := func(when string) {
		t.Helper()
		if err := c.finalize("refused"); !errors.Is(err, controlstore.ErrFinalize) {
			t.Errorf("Finalize %s = %v, want RZ-CP-021", when, err)
		}
	}
	refused("without an upgrade")
	for _, id := range []controlstore.ServerID{"r1", "r2", "r3"} {
		if id == "r3" {
			refused("while a replica runs the release before")
		}
		c.start(id, Settings{BinaryVersion: secondRelease})
		c.leader()
	}
	c.Until("the soak to begin", func() bool {
		c.Clock().Advance(controlstore.ReportInterval)
		st, err := c.leader().FinalizeStatus()
		return err == nil && !st.SoakStart.IsZero()
	})
	refused("during the soak")
	// One stops, and so never says that it has a snapshot past the advance.
	behind := c.followers()[1].ServerID()
	c.stop(behind)
	c.Clock().Advance(controlstore.FinalizeSoak)
	if err := c.finalize("finalized"); err != nil {
		t.Fatalf("Finalize after the soak = %v", err)
	}
	l := c.leader()
	var adv controlstore.VersionAdvance
	c.view(l, func(v controlstore.View) {
		adv, _ = v.LastAdvance()
		if !slices.ContainsFunc(v.AuditEntries(), func(e controlstore.AuditEntry) bool {
			return e.Index == adv.Index && string(e.Data) == "finalized"
		}) {
			t.Errorf("the entry %d of the advance holds no audit entry", adv.Index)
		}
	})
	if got := version(l); got != "0.8" {
		t.Errorf("the Control Store version is %s after Finalize, want 0.8", got)
	}
	c.applied(adv.Index)

	other := c.followers()[0].ServerID()
	for _, tc := range []struct{ name, release, reason string }{
		{"ahead, while a replica is behind", thirdRelease, controlstore.HaltReport},
		{"before", FirstRelease, controlstore.HaltVersion},
	} {
		told := make(chan *controlstore.HaltError, 2)
		r, err := c.try(other, Settings{BinaryVersion: tc.release, OnHalt: func(h *controlstore.HaltError) { told <- h }})
		if err == nil {
			// It loaded, and the leader refuses its report then. The store has halted a
			// moment before it tells of that.
			c.Until("the release "+tc.name+" to halt and tell of it", func() bool { return r.Halted() != nil && len(told) > 0 })
			err = r.Halted()
		}
		var h *controlstore.HaltError
		if !errors.As(err, &h) || h.Reason != tc.reason || len(told) != 1 {
			t.Errorf("a binary of the release %s = %v, told %d times, want a halt for %q", tc.name, err, len(told), tc.reason)
		}
	}
	c.start(other, Settings{BinaryVersion: secondRelease})
	c.start(behind, Settings{BinaryVersion: secondRelease})
	c.Until("every replica to leave the version before behind", func() bool {
		c.Clock().Advance(controlstore.ReportInterval)
		for _, r := range c.leader().LiveReports() {
			if r.SnapshotIndex < adv.Index {
				return false
			}
		}
		return len(c.leader().LiveReports()) == 3
	})
}
