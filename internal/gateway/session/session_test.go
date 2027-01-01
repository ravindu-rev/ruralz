// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package session

import (
	"context"
	"errors"
	"io"
	"maps"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/ravindu-rev/ruralz/internal/config/canonical"
	"github.com/ravindu-rev/ruralz/internal/config/revision"
	"github.com/ravindu-rev/ruralz/internal/controlstream"
	"github.com/ravindu-rev/ruralz/internal/errcode"
	"github.com/ravindu-rev/ruralz/internal/gateway/source"
	controlv1 "github.com/ravindu-rev/ruralz/internal/gen/proto/ruralz/control/v1"
	"github.com/ravindu-rev/ruralz/internal/testkit/mockcontrol"
)

// accept makes the Node accept the next assignment of digest d, as a
// delivery does, and returns the delivery.
func accept(t *testing.T, r *rig, d revision.Digest) *source.Delivery {
	t.Helper()
	del := r.srv.Deliver(t, d, "", nil)
	got, err := r.store.Accept(del.Assignment, del.Record, nil)
	if err != nil {
		t.Fatal(err)
	}
	return &source.Delivery{Digest: d, Assignment: got.Assignment, Record: got.Record, Done: func(source.Outcome) {}}
}

// serving makes the loader serve a delivery.
func serving(r *rig, d *source.Delivery, content []byte) {
	r.loader.set(func(l *loader) {
		l.state.Active = revision.Revision{Digest: d.Digest, Content: content}
		l.state.Record, l.state.Assignment = d.Record, d.Assignment
	})
}

// TestHello covers what a Node's first message names.
func TestHello(t *testing.T) {
	one := document("1", "orders")
	d1, d2 := revision.Sum(one), revision.Sum(document("2", "orders"))
	cases := []struct {
		name string
		// setup brings the Node to the state it dials in.
		setup       func(t *testing.T, r *rig)
		active, lkg string
		seq         uint64
	}{
		{"no Revision yet", func(*testing.T, *rig) {}, "", "", 0},
		{"the assignment it serves", func(t *testing.T, r *rig) {
			serving(r, accept(t, r, d1), one)
			r.loader.set(func(l *loader) { l.state.LastKnownGood = d2 })
		}, d1.String(), d2.String(), 1},
		{"an assignment it accepted and does not serve", func(t *testing.T, r *rig) {
			serving(r, accept(t, r, d1), one)
			accept(t, r, d2)
		}, d1.String(), "", 2},
		{"signed objects older than the ones it accepted", func(t *testing.T, r *rig) {
			held := accept(t, r, d1)
			accept(t, r, d1) // the process ended before lkg/ held them
			serving(r, held, one)
		}, d1.String(), "", 1},
		{"no active Revision while it boots", func(t *testing.T, r *rig) {
			accept(t, r, d1)
			r.loader.set(func(l *loader) { l.state.LastKnownGood = d1 })
		}, "", d1.String(), 1},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			r := newRig(t)
			id := r.enroll()
			tc.setup(t, r)
			r.start()
			st := r.srv.Accept(t)
			h := st.Hello
			if h.GetActiveDigest() != tc.active || h.GetLkgDigest() != tc.lkg || h.GetAssignmentSeq() != tc.seq {
				t.Errorf("Hello = %v, want active %q, Last-Known-Good %q and assignmentSeq %d", h, tc.active, tc.lkg, tc.seq)
			}
			set, _ := r.srv.AnchorSet()
			if got := h.GetStoreEpoch(); (got != nil) != (tc.seq > 0) || got != nil && !got.AsTime().Equal(set.StoreEpoch.Time) {
				t.Errorf("Hello names the storeEpoch %v, want %v with an assignment only", got, set.StoreEpoch)
			}
			if h.GetBinaryVersion() != testVersion || !maps.Equal(h.GetSchemaLevels(), levels()) || !h.GetAnchorSetVersion().AsTime().Equal(set.Version.Time) {
				t.Errorf("Hello = %v, want version %s, schema levels %v and anchor set %v", h, testVersion, levels(), set.Version)
			}
			if len(h.GetLastNonce()) != 0 || h.GetRevocationSeq() != 0 || len(h.GetRetirementRecords()) != 0 {
				t.Errorf("Hello = %v, want no nonce, revocation or retirement record", h)
			}
			if st.Peer.NodeID != id.NodeID.String() || st.Peer.Cluster != testCluster {
				t.Errorf("the stream is of %+v, want Node %s of %s", st.Peer.Identity, id.NodeID, testCluster)
			}
		})
	}
}

// TestLastNonce: a Hello names the last configuration message the Node
// received, whichever stream brought it.
func TestLastNonce(t *testing.T) {
	r := newRig(t)
	r.start()
	content := document("1", "orders")
	st := r.attach()
	next := func() *controlv1.Hello {
		t.Helper()
		r.clk.Advance(controlstream.HeartbeatInterval) // the backoff starts over
		st.End(nil)
		r.pass(500 * time.Millisecond)
		st = r.attach()
		return st.Hello
	}
	steps := []struct {
		name string
		send func() []byte
	}{
		{"Snapshot", func() []byte { return st.Snapshot(t, content, r.srv.Deliver(t, revision.Sum(content), "", nil)) }},
		{"TrustUpdate", func() []byte { r.srv.Publish(t, nil); return st.Trust(t, r.srv.TrustUpdate(t)) }},
		{"Delta", func() []byte {
			return st.Delta(t, mockcontrol.NewDelta(t, content, content, r.srv.Deliver(t, revision.Sum(content), "", nil)))
		}},
	}
	for _, step := range steps {
		nonce := step.send()
		st.Ack(t)
		if got := next().GetLastNonce(); string(got) != string(nonce) {
			t.Errorf("after a %s Hello names the nonce %x, want %x", step.name, got, nonce)
		}
	}
	if got := next().GetLastNonce(); len(got) != controlstream.NonceBytes {
		t.Errorf("a stream without a configuration message made Hello name %x", got)
	}
}

// gateway is a canonical document of one Gateway with an admin port.
func gateway(port string) []byte {
	return []byte(`{"format":"` + canonical.Format + `","resources":[{"kind":"Gateway","metadata":{"name":"edge"},"spec":{"admin":{"port":` + port + `}}}]}`)
}

// port is what AdminPort returned.
type port struct {
	n  int
	ok bool
}

// boot starts the session as the holder of the lock does and asks for the
// admin port and the first load in the background.
func (r *rig) boot() (<-chan port, <-chan source.Load) {
	r.t.Helper()
	r.serve()
	r.s.Start()
	ports, loads := make(chan port, 1), make(chan source.Load, 1)
	go func() {
		n, ok := r.s.AdminPort(r.t.Context())
		ports <- port{n, ok}
		loads <- r.s.Load(r.t.Context())
	}()
	return ports, loads
}

// TestBootWaitsForADelivery: the first verified delivery of a starting Node
// names its admin port and is its boot load; one that is refused does not
// end the wait, and what comes after the boot goes to the loader.
func TestBootWaitsForADelivery(t *testing.T) {
	r := newRig(t)
	r.enroll()
	ports, loads := r.boot()
	st := r.srv.Accept(t)
	content := gateway("9902")
	d := revision.Sum(content)
	st.Snapshot(t, gateway("9903"), r.srv.Deliver(t, d, "", nil))
	if n := st.Nack(t); n.GetCode() != "RZ-CFG-027" {
		t.Errorf("the broken delivery was answered %v", n)
	}
	nonce := st.Snapshot(t, content, r.srv.Deliver(t, d, "", nil))
	if p := get(r, "the admin port", ports); p != (port{9902, true}) {
		t.Errorf("AdminPort() = %d, %t, want 9902", p.n, p.ok)
	}
	ld := get(r, "the boot load", loads)
	if ld.Unavailable() || ld.Delivery == nil || ld.Delivery.Digest != d {
		t.Fatalf("Load() = %+v, want the delivery of %s", ld, d)
	}
	r.loader.answer(ld, source.Outcome{Active: true})
	wantAck(t, r, st.Ack(t), nonce, d, 2)
	r.run()
	next := gateway("9904")
	st.Snapshot(t, next, r.srv.Deliver(t, revision.Sum(next), "", nil))
	if got := r.offer().Delivery.Digest; got != revision.Sum(next) {
		t.Errorf("the loader was offered %s, want only the delivery after the boot, %s", got, revision.Sum(next))
	}
	st.Ack(t)
}

// TestBootWaitEnds: a starting Node waits 5 s (target) for the Control
// Stream, then boots Last-Known-Good, detached unless it is attached and
// was sent nothing.
func TestBootWaitEnds(t *testing.T) {
	for _, attached := range []bool{false, true} {
		t.Run(map[bool]string{false: "no Ruralz Control", true: "no Revision assigned"}[attached], func(t *testing.T) {
			r := newRig(t)
			r.enroll()
			if !attached {
				r.srv.Down()
			}
			ports, loads := r.boot()
			if attached {
				st := r.srv.Accept(t)
				st.Heartbeat(t)
				st.Reply(t, nil, 1, 0)
				get(r, "the Node to be attached", r.loader.answered)
			}
			r.clk.Advance(BootWait - time.Millisecond)
			select {
			case p := <-ports:
				t.Fatalf("AdminPort() = %d, %t before the boot wait ended", p.n, p.ok)
			default:
			}
			if r.status.detached() {
				t.Error("the Node is detached before its boot wait ended")
			}
			r.clk.Advance(time.Millisecond)
			if p := get(r, "the admin port", ports); p.ok {
				t.Errorf("AdminPort() = %d, want none", p.n)
			}
			if ld := get(r, "the boot load", loads); !ld.Unavailable() || ld.Delivery != nil || ld.Trigger != source.TriggerBoot {
				t.Errorf("Load() = %+v, want an unavailable source", ld)
			}
			if got := r.status.detached(); got == attached {
				t.Errorf("detached is %t after the boot wait, want %t", got, !attached)
			}
		})
	}
}

// TestFirstDeliveryEndsTheBootWait: a starting Node waits for a first
// delivery, so from the moment it takes one it is detached whenever it has
// no stream, also when that ended while the delivery was being verified. A
// Node that took none has the whole wait.
func TestFirstDeliveryEndsTheBootWait(t *testing.T) {
	content := document("1", "orders")
	d := revision.Sum(content)
	cases := []struct {
		name string
		// run brings the Node, within its boot wait, to the end of its
		// first stream.
		run  func(t *testing.T, r *rig)
		want bool
	}{
		{"it booted the delivery", func(t *testing.T, r *rig) {
			r.enroll()
			_, loads := r.boot()
			st := r.attach()
			st.Snapshot(t, content, r.srv.Deliver(t, d, "", nil))
			r.loader.answer(get(r, "the boot load", loads), source.Outcome{Active: true})
			st.Ack(t)
			st.End(nil)
		}, true},
		{"a successor took the delivery", func(t *testing.T, r *rig) {
			r.enroll()
			r.serve()
			r.run()
			st := r.attach()
			st.Snapshot(t, content, r.srv.Deliver(t, d, "", nil))
			r.offer()
			st.Ack(t)
			st.End(nil)
		}, true},
		{"the stream ended before the delivery was verified", func(_ *testing.T, r *rig) {
			r.start()
			r.attach().End(nil)
			r.due(500 * time.Millisecond)
			r.s.offer(source.Load{Delivery: &source.Delivery{Digest: d, Content: content, Done: func(source.Outcome) {}}})
		}, true},
		{"it refused the delivery", func(t *testing.T, r *rig) {
			r.start()
			st := r.attach()
			st.Snapshot(t, document("2", "orders"), r.srv.Deliver(t, d, "", nil))
			st.Nack(t)
			st.End(nil)
		}, false},
		{"it was sent no delivery", func(_ *testing.T, r *rig) {
			r.start()
			r.attach().End(nil)
		}, false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			r := newRig(t)
			tc.run(t, r)
			r.due(500 * time.Millisecond)
			if got := r.status.detached(); got != tc.want {
				t.Errorf("detached is %t once the stream ended, want %t", got, tc.want)
			}
		})
	}
}

// TestSuccessorBoot: a handover successor dials nothing before it holds the
// lock, and then does so under the identity the process before it left.
func TestSuccessorBoot(t *testing.T) {
	r := newRig(t)
	r.enroll()
	r.serve()
	if ld := r.s.Load(t.Context()); !ld.Unavailable() {
		t.Errorf("Load() before the lock = %+v, want an unavailable source", ld)
	}
	if n, ok := r.s.AdminPort(t.Context()); ok {
		t.Errorf("AdminPort() before the lock = %d", n)
	}
	r.srv.NoStream(t)

	// The holder re-enrolls meanwhile: another Store over the directory.
	holder := r.newStore()
	r.newToken()
	if err := r.newEnroller(holder).Enroll(t.Context()); err != nil {
		t.Fatal(err)
	}
	r.run()
	if got, want := r.srv.Accept(t).Peer.NodeID, holder.Current().NodeID.String(); got != want {
		t.Errorf("the successor dials as %s, want %s, which the holder left", got, want)
	}
}

// TestDetached: the degraded state detached follows the stream: raised at
// once when it ends, cleared when the next one brings a message, and the
// metric counts the seconds between.
func TestDetached(t *testing.T) {
	r := newRig(t)
	r.enroll()
	r.srv.Down()
	r.serve()
	r.run()
	seconds := func(want int64) {
		t.Helper()
		if got := r.s.DetachedSeconds(); got != want {
			t.Errorf("detached for %d s, want %d", got, want)
		}
	}
	seconds(0)
	r.pass(500 * time.Millisecond)
	r.pass(time.Second)
	r.pass(2 * time.Second)
	seconds(3)
	if r.status.detached() {
		t.Error("detached is raised during the boot wait")
	}
	r.due(4 * time.Second)
	r.srv.Up()
	r.clk.Advance(4 * time.Second)
	if !r.status.detached() {
		t.Error("detached is not raised after the boot wait")
	}
	seconds(7)
	st := r.attach()
	seconds(0)
	if r.status.detached() || r.reconnected.n.Load() != 1 || r.failed.n.Load() != 4 {
		t.Errorf("attached: detached %t, %d reconnects and %d failures, want 1 and 4", r.status.detached(), r.reconnected.n.Load(), r.failed.n.Load())
	}
	r.clk.Advance(20 * time.Second)
	seconds(0)
	st.End(nil)
	r.eventually("detached to be raised", r.status.detached)
	r.due(500 * time.Millisecond)
	seconds(0)
	r.pass(500 * time.Millisecond)
	st = r.srv.Accept(t)
	st.Heartbeat(t)
	if !r.status.detached() {
		t.Error("detached is cleared before Ruralz Control sent anything")
	}
	st.Reply(t, nil, -1, 0)
	get(r, "the Node to be attached", r.loader.answered)
	if r.status.detached() || r.reconnected.n.Load() != 2 || r.failed.n.Load() != 4 {
		t.Errorf("attached: detached %t, %d reconnects and %d failures, want 2 and 4", r.status.detached(), r.reconnected.n.Load(), r.failed.n.Load())
	}
}

// TestFirstStreamIsNoReconnect: the stream a Node opens at its first attempt
// counts nothing.
func TestFirstStreamIsNoReconnect(t *testing.T) {
	r := newRig(t)
	r.start()
	r.attach()
	if r.reconnected.n.Load() != 0 || r.failed.n.Load() != 0 {
		t.Errorf("%d reconnects and %d failures, want none", r.reconnected.n.Load(), r.failed.n.Load())
	}
}

// TestRedialBackoff: failed dials wait by full jitter under a bound that
// doubles from 1 s to 60 s, which starts over only after a stream that
// lasted; the reason is a warning once while it stays the same.
func TestRedialBackoff(t *testing.T) {
	r := newRig(t)
	r.srv.Refuse(errcode.Errorf(controlstream.CodeNodeTaken, "another Node of this node.id is attached"))
	r.start()
	for _, bound := range []time.Duration{1, 2, 4, 8, 16, 32, 60, 60} {
		r.pass(bound * time.Second / 2)
	}
	r.due(30 * time.Second)
	if n := r.failed.n.Load(); n != 9 {
		t.Errorf("%d failures counted, want 9", n)
	}
	if n := r.log.count("WARN", "could not be opened"); n != 1 {
		t.Errorf("%d warnings of the same reason, want 1; the log:\n%s", n, r.log)
	}
	r.srv.Refuse(errcode.Errorf(controlstream.CodeNoLeader, "no leader"))
	r.pass(30 * time.Second)
	r.due(30 * time.Second)
	if n := r.log.count("WARN", "could not be opened"); n != 2 {
		t.Errorf("%d warnings after another reason, want 2; the log:\n%s", n, r.log)
	}
	r.srv.Refuse(nil)
	r.clk.Advance(30 * time.Second)
	st := r.attach()
	st.End(nil)
	r.pass(30 * time.Second) // a stream that did not last
	st = r.attach()
	r.clk.Advance(controlstream.HeartbeatInterval)
	st.End(nil)
	r.pass(500 * time.Millisecond)
	r.attach()
}

// TestReconnect: after a Reconnect the Node dials once retry_after passed,
// plus a jitter of up to as much again, and at most 5 minutes count.
func TestReconnect(t *testing.T) {
	cases := []struct {
		name   string
		after  time.Duration
		reason controlv1.ReconnectReason
		want   time.Duration
		text   string
	}{
		{"drain", 10 * time.Second, controlv1.ReconnectReason_RECONNECT_REASON_DRAIN, 15 * time.Second, "drain"},
		{"at once", 0, controlv1.ReconnectReason_RECONNECT_REASON_REBALANCE, 500 * time.Millisecond, "rebalance"},
		{"over the cap", time.Hour, controlv1.ReconnectReason_RECONNECT_REASON_SHED, 450 * time.Second, "shed"},
		{"negative", -time.Hour, controlv1.ReconnectReason_RECONNECT_REASON_UNSPECIFIED, 500 * time.Millisecond, "unspecified"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			r := newRig(t)
			r.start()
			st := r.attach()
			r.clk.Advance(BootWait)
			st.Reconnect(t, tc.after, tc.reason)
			st.Gone(t)
			r.due(tc.want)
			if !r.status.detached() {
				t.Error("the Node does not report itself detached while it waits")
			}
			if n := r.log.count("INFO", "asked the Node to dial again: "+tc.text); n != 1 {
				t.Errorf("%d records name the reason %s; the log:\n%s", n, tc.text, r.log)
			}
			r.clk.Advance(tc.want)
			r.attach()
			if n := r.failed.n.Load(); n != 0 {
				t.Errorf("%d failures counted, want none", n)
			}
		})
	}
	t.Run("shed at Hello", func(t *testing.T) {
		r := newRig(t)
		r.start()
		st := r.srv.Accept(t)
		st.Reconnect(t, 20*time.Second, controlv1.ReconnectReason_RECONNECT_REASON_SHED)
		r.pass(30 * time.Second)
		r.attach()
		if r.failed.n.Load() != 1 || r.reconnected.n.Load() != 1 {
			t.Errorf("%d failures and %d reconnects, want 1 and 1", r.failed.n.Load(), r.reconnected.n.Load())
		}
	})
}

// TestReloadDialsAtOnce: a SIGHUP cuts the wait of a detached Node short and
// leaves an attached one alone.
func TestReloadDialsAtOnce(t *testing.T) {
	r := newRig(t)
	r.enroll()
	r.srv.Down()
	r.serve()
	r.run()
	r.due(500 * time.Millisecond)
	r.srv.Up()
	r.s.Reload()
	st := r.attach()
	r.s.Reload()
	r.quiet(st)
	r.srv.NoStream(t)
}

// TestReloadWhileDialing: a SIGHUP that comes while the Node dials has what
// it asked for once Ruralz Control answers, so it does not cut short the
// wait a later Reconnect names.
func TestReloadWhileDialing(t *testing.T) {
	for _, answer := range []string{"a stream", "a Reconnect"} {
		t.Run(answer, func(t *testing.T) {
			r := newRig(t)
			r.start()
			st := r.srv.Accept(t)
			st.Heartbeat(t)
			r.s.Reload()
			if answer == "a stream" {
				st.Reply(t, nil, -1, 0)
				r.wait("the Node to be attached", r.loader.answered)
			}
			st.Reconnect(t, 20*time.Second, controlv1.ReconnectReason_RECONNECT_REASON_DRAIN)
			st.Gone(t)
			r.due(30 * time.Second)
			r.clk.Advance(29 * time.Second)
			r.srv.NoStream(t)
			r.clk.Advance(time.Second)
			r.attach()
		})
	}
}

// TestSilentStream: a stream that brings nothing for three heartbeat
// intervals, and at least 60 s, is dead: the Node dials again.
func TestSilentStream(t *testing.T) {
	for _, tc := range []struct {
		interval, silence time.Duration
	}{{0, 60 * time.Second}, {time.Second, 60 * time.Second}, {30 * time.Second, 90 * time.Second}} {
		t.Run(tc.interval.String(), func(t *testing.T) {
			r := newRig(t)
			r.start()
			st := r.attach()
			r.clk.Advance(time.Second)
			st.Reply(t, nil, -1, tc.interval)
			r.due(tc.silence)
			r.clk.Advance(tc.silence - time.Millisecond)
			if r.status.detached() {
				t.Fatal("the Node gave the stream up too early")
			}
			r.clk.Advance(time.Millisecond)
			st.Gone(t)
			r.eventually("the reason in the log", func() bool { return r.log.count("WARN", errSilent.Error()) == 1 })
		})
	}
}

// TestApplyingIsNoSilence: the time the Node takes to apply a message is not
// silence of Ruralz Control, which counts from the end of it.
func TestApplyingIsNoSilence(t *testing.T) {
	r := newRig(t)
	applying, applied := make(chan uint32), make(chan struct{})
	r.cfg.Count = func(n uint32) {
		applying <- n
		<-applied
	}
	r.start()
	st := r.attach() // its reply withholds the count
	st.Reply(t, nil, 3, 0)
	get(r, "a count", applying)
	r.clk.Advance(2 * controlstream.AckTimeout)
	close(applied)
	st.Reply(t, nil, 4, 0)
	if n := get(r, "the count of the next message", applying); n != 4 {
		t.Errorf("count = %d, want 4", n)
	}
	r.pass(controlstream.AckTimeout)
	st.Gone(t)
	r.eventually("the reason in the log", func() bool { return r.log.count("WARN", errSilent.Error()) == 1 })
}

// TestUnknownMessage: a message a later minor added attaches the Node like
// any other and changes nothing.
func TestUnknownMessage(t *testing.T) {
	r := newRig(t)
	r.start()
	st := r.srv.Accept(t)
	st.Heartbeat(t)
	st.Send(t, &controlv1.StreamResponse{})
	get(r, "the Node to be attached", r.loader.answered)
	r.eventually("the message in the log", func() bool { return r.log.count("DEBUG", "a message this version does not know") == 1 })
	r.quiet(st)
}

// TestMismatch: a mismatched re-hash is reported by a Nack without a nonce,
// once, on the stream or after the next Hello.
func TestMismatch(t *testing.T) {
	r := newRig(t)
	r.start()
	d1, d2 := revision.Sum([]byte("a")), revision.Sum([]byte("b"))
	st := r.attach()
	r.s.Mismatch(d1)
	wantNack(t, st.Nack(t), nil, d1.String(), "RZ-CFG-027", transient, "no longer hashes to its digest")
	st.End(nil)
	r.due(500 * time.Millisecond)
	r.s.Mismatch(d1)
	r.s.Mismatch(d2)
	r.s.Mismatch(d1)
	r.clk.Advance(500 * time.Millisecond)
	st = r.attach()
	wantNack(t, st.Nack(t), nil, d1.String(), "RZ-CFG-027", transient, "")
	wantNack(t, st.Nack(t), nil, d2.String(), "RZ-CFG-027", transient, "")
	r.quiet(st)
}

// TestMismatchesAreBounded: a detached Node remembers the digests of its
// active and Last-Known-Good forms, not every one it ever reports.
func TestMismatchesAreBounded(t *testing.T) {
	r := newRig(t)
	r.serve()
	for i := range 2 * maxOwed {
		r.s.Mismatch(revision.Sum([]byte{byte(i)}))
	}
	if n := len(r.s.owed); n != maxOwed {
		t.Errorf("the session remembers %d digests, want %d", n, maxOwed)
	}
}

// fakeStream is a stream of a Ruralz Control that never ends it.
type fakeStream struct {
	sent   chan *controlv1.StreamRequest
	closed chan struct{}
	once   sync.Once
	half   bool
}

func newFakeStream() *fakeStream {
	return &fakeStream{sent: make(chan *controlv1.StreamRequest, 64), closed: make(chan struct{})}
}

func (f *fakeStream) Send(m *controlv1.StreamRequest) error {
	f.sent <- m
	return nil
}

func (f *fakeStream) Receive() (*controlv1.StreamResponse, error) {
	<-f.closed
	return nil, errors.New("closed")
}

func (f *fakeStream) CloseSend() error {
	f.half = true
	return nil
}

func (f *fakeStream) Close() { f.once.Do(func() { close(f.closed) }) }

// dialFunc is a Dialer of one function.
type dialFunc func(ctx context.Context) (controlstream.ClientStream, error)

func (f dialFunc) Open(ctx context.Context, _ *controlv1.Hello) (controlstream.ClientStream, error) {
	return f(ctx)
}

func (dialFunc) Serves(context.Context) error { return nil }

// opens makes the Node open every stream with f.
func (r *rig) opens(f dialFunc) {
	r.t.Helper()
	r.reaches(Address{HostPort: "control.test:8091", Client: f})
}

// stop calls Stop in the background and returns a channel closed once it
// returned.
func (r *rig) stop() <-chan struct{} {
	done := make(chan struct{})
	go func() {
		defer close(done)
		r.s.Stop()
	}()
	return done
}

// TestStop: a Drain ends the stream with a last Heartbeat that says so, and
// the Node reports no detached state for it.
func TestStop(t *testing.T) {
	r := newRig(t)
	r.start()
	st := r.attach()
	stopped := r.stop()
	if h := st.Heartbeat(t); !h.GetDraining() || h.GetReady() {
		t.Errorf("the last Heartbeat = %v, want draining and not ready", h)
	}
	st.Gone(t)
	r.wait("Stop to return", stopped)
	r.wait("Serve to return", r.served)
	if r.status.detached() || r.s.DetachedSeconds() != 0 || r.log.count("WARN", "") != 0 {
		t.Errorf("the Node that drains reports itself detached; the log:\n%s", r.log)
	}
	r.s.Stop() // again, at once
	r.s.Reload()
	r.srv.NoStream(t)
}

// TestStopIsBounded: Stop waits less than a second for Ruralz Control to
// take the goodbye, or for an Enrollment on its way, and for nothing else.
func TestStopIsBounded(t *testing.T) {
	t.Run("a stream that does not end", func(t *testing.T) {
		r := newRig(t)
		fs := newFakeStream()
		r.enroll()
		r.opens(func(ctx context.Context) (controlstream.ClientStream, error) {
			context.AfterFunc(ctx, fs.Close)
			return fs, nil
		})
		r.start()
		get(r, "the first Heartbeat", fs.sent)
		stopped := r.stop()
		if m := get(r, "the goodbye", fs.sent); !m.GetHeartbeat().GetDraining() {
			t.Errorf("the last message = %v, want a draining Heartbeat", m)
		}
		r.due(goodbyeWait)
		select {
		case <-stopped:
			t.Error("Stop returned before the stream ended")
		default:
		}
		r.clk.Advance(goodbyeWait)
		r.wait("Stop to return", stopped)
		if !fs.half {
			t.Error("the Node did not end its side of the stream")
		}
	})
	t.Run("a dial on its way", func(t *testing.T) {
		r := newRig(t)
		dialing := make(chan struct{})
		r.enroll()
		r.opens(func(ctx context.Context) (controlstream.ClientStream, error) {
			close(dialing)
			<-ctx.Done()
			return nil, ctx.Err()
		})
		r.start()
		r.wait("the dial", dialing)
		r.wait("Stop to return", r.stop())
	})
	t.Run("an Enrollment on its way", func(t *testing.T) {
		r := newRig(t)
		enrolling, release := make(chan struct{}), make(chan struct{})
		r.cfg.Enroller = enrollFunc(func(ctx context.Context) error {
			close(enrolling)
			select {
			case <-release:
				return ctx.Err()
			case <-ctx.Done():
				t.Error("the Enrollment was cut short")
				return ctx.Err()
			}
		})
		r.serve()
		r.run()
		r.wait("the Enrollment", enrolling)
		stopped := r.stop()
		r.due(goodbyeWait)
		close(release)
		r.wait("Stop to return", stopped)
	})
	t.Run("before it dials", func(t *testing.T) {
		r := newRig(t)
		r.enroll()
		r.serve()
		r.wait("Stop to return", r.stop())
		r.wait("Serve to return", r.served)
		if ld := r.s.Load(t.Context()); !ld.Unavailable() {
			t.Errorf("Load() after Stop = %+v", ld)
		}
		r.srv.NoStream(t)
	})
}

// TestGoodbyeSendsTheAnswers: what waits to be sent goes out before the last
// Heartbeat, and a stream that fails meanwhile ends at once.
func TestGoodbyeSendsTheAnswers(t *testing.T) {
	r := newRig(t)
	r.enroll()
	r.serve()
	fs := newFakeStream()
	st := newStream(r.s, r.store.Current(), first, func() {})
	st.answer(ackMessage(&controlv1.Ack{Digest: "a"}))
	st.answer(ackMessage(&controlv1.Ack{Digest: "b"}))
	st.goodbye(fs)
	for _, want := range []string{"a", "b"} {
		if m := <-fs.sent; m.GetAck().GetDigest() != want {
			t.Errorf("sent %v, want the Ack of %s", m, want)
		}
	}
	if m := <-fs.sent; !m.GetHeartbeat().GetDraining() || !fs.half {
		t.Errorf("sent %v last, half-closed %t", m, fs.half)
	}
	canceled := 0
	st = newStream(r.s, r.store.Current(), first, func() { canceled++ })
	st.answer(ackMessage(&controlv1.Ack{}))
	st.goodbye(brokenStream{})
	if canceled != 1 {
		t.Errorf("the broken stream was canceled %d times, want once", canceled)
	}
}

// brokenStream is a stream whose every call fails.
type brokenStream struct{}

func (brokenStream) Send(*controlv1.StreamRequest) error         { return controlstream.ErrStreamEnded }
func (brokenStream) Receive() (*controlv1.StreamResponse, error) { return nil, io.EOF }
func (brokenStream) CloseSend() error                            { return controlstream.ErrStreamEnded }
func (brokenStream) Close()                                      {}

// TestAnswersAreBounded: a stream whose answers nobody takes ends.
func TestAnswersAreBounded(t *testing.T) {
	r := newRig(t)
	r.serve()
	canceled := 0
	st := newStream(r.s, nil, first, func() { canceled++ })
	for range answers {
		st.answer(&controlv1.StreamRequest{})
	}
	if canceled != 0 {
		t.Fatal("the stream ended before its queue was full")
	}
	st.answer(&controlv1.StreamRequest{})
	if err := st.ended(context.Canceled).err; canceled != 1 || err == nil || !strings.Contains(err.Error(), "over the limit") {
		t.Errorf("the stream was canceled %d times because of %v, want once for its full queue", canceled, err)
	}
}

// TestServeTwice: one session has one set of goroutines.
func TestServeTwice(t *testing.T) {
	r := newRig(t)
	s, err := New(r.cfg)
	if err != nil {
		t.Fatal(err)
	}
	if err := s.Serve(t.Context()); !errors.Is(err, ErrConfig) {
		t.Errorf("Serve() without a loader = %v, want ErrConfig", err)
	}
	r.serve()
	r.s.Start()
	r.eventually("Serve to run", func() bool {
		r.s.mu.Lock()
		defer r.s.mu.Unlock()
		return r.s.cancel != nil
	})
	if err := r.s.Serve(t.Context()); !errors.Is(err, ErrRunning) {
		t.Errorf("a second Serve() = %v, want ErrRunning", err)
	}
}

// TestNewChecksItsConfig: every required part is named when it is missing.
func TestNewChecksItsConfig(t *testing.T) {
	r := newRig(t)
	for name, drop := range map[string]func(c *Config){
		"Addresses":    func(c *Config) { c.Addresses = nil },
		"Store":        func(c *Config) { c.Store = nil },
		"Enroller":     func(c *Config) { c.Enroller = nil },
		"Ready":        func(c *Config) { c.Ready = nil },
		"Rollouts":     func(c *Config) { c.Rollouts = nil },
		"Version":      func(c *Config) { c.Version = "" },
		"SchemaLevels": func(c *Config) { c.SchemaLevels = nil },
		"MaxContent":   func(c *Config) { c.MaxContent = 0 },
	} {
		c := r.cfg
		drop(&c)
		if _, err := New(c); !errors.Is(err, ErrConfig) || !strings.Contains(err.Error(), name) {
			t.Errorf("New() without %s = %v", name, err)
		}
	}
	c := r.cfg
	c.Clock, c.Logger, c.Status, c.Metrics, c.Rand = nil, nil, nil, Metrics{}, nil
	if _, err := New(c); err != nil {
		t.Errorf("New() without the optional parts = %v", err)
	}
}
