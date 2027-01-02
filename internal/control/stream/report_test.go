// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package stream

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"github.com/ravindu-rev/ruralz/internal/clock/clocktest"
	"github.com/ravindu-rev/ruralz/internal/control/fleet"
	"github.com/ravindu-rev/ruralz/internal/controlstore"
	"github.com/ravindu-rev/ruralz/internal/controlstream"
	"github.com/ravindu-rev/ruralz/internal/nodecert"
	"github.com/ravindu-rev/ruralz/internal/signed"
	"github.com/ravindu-rev/ruralz/internal/telemetry/catalog"
)

// frame is what a status-forwarding message holds, its envelope included.
const frame = 64 << 10

// peerOf returns the identity of a replica.
func peerOf(id controlstore.ServerID) controlstore.PeerIdentity {
	return controlstore.PeerIdentity{Role: controlstore.RoleReplica, ServerID: id}
}

// enter opens a stream in a local table.
func enter(t *testing.T, l *local, id string) *session {
	t.Helper()
	s := &session{peer: controlstream.Peer{Identity: nodecert.Identity{Cluster: prod, NodeID: id}}}
	if _, ok := l.enter(s, fleet.NodeStatus{NodeID: id, Cluster: prod}); !ok {
		t.Fatalf("the stream of %s was refused", id)
	}
	return s
}

// drain takes every report a local table has, as a leader that confirms
// each does, and checks that each fits a frame.
func drain(t *testing.T, l *local, aggregate bool) (reports []report) {
	t.Helper()
	for {
		b, more, err := l.collect(aggregate)
		if err != nil {
			t.Fatal(err)
		}
		if b.empty() {
			if more {
				t.Fatal("an empty report leaves something behind")
			}
			return reports
		}
		b.report.Instance = newNodeID(t)
		raw, err := json.Marshal(b.report)
		if err != nil {
			t.Fatal(err)
		}
		// A replica passes the report of a regional relay on within a message of its own.
		relayed := must(json.Marshal(controlstore.RelayedRequest{
			Relay: controlstore.ServerID(newNodeID(t)), Request: controlstore.StatusRequest{Kind: kindReport, Payload: raw},
		}))(t)
		whole := must(json.Marshal(controlstore.StatusRequest{Kind: controlstore.StatusRelayed, Payload: relayed}))(t)
		if len(whole) > frame-512 {
			t.Fatalf("a report of %d bytes with %d Nodes, %d heartbeats and %d events", len(whole), len(b.report.Nodes), len(b.report.Beats), len(b.report.Events))
		}
		l.confirm(b)
		reports = append(reports, b.report)
		if len(reports) > 10_000 {
			t.Fatal("the reports do not end")
		}
	}
}

// TestReportsFitAFrame: whatever the Nodes say, each report of a replica, and each
// of a regional relay with the proofs of its Nodes, fits a status-forwarding message,
// and together they carry every status, event and heartbeat once.
func TestReportsFitAFrame(t *testing.T) {
	for name, proves := range map[string]bool{"a replica": false, "a regional relay": true} {
		t.Run(name, func(t *testing.T) { testReportsFitAFrame(t, proves) })
	}
}

func testReportsFitAFrame(t *testing.T, proves bool) {
	const nodes = 300
	clk := clocktest.New(testStart())
	l := newLocal(clk, proves)
	largest := &ackProof{Certificate: bytes.Repeat([]byte{0xff}, maxProof-1), Ack: signed.Envelope{Payload: []byte("<")}}
	hostile := strings.Repeat("\"\\<", maxEventDetail)
	served := make([]fleet.ServedKey, maxServedText/64)
	for i := range served {
		served[i] = fleet.ServedKey{Issuer: "https://idp.example/\"" + strings.Repeat("<", 30), KeyID: fmt.Sprintf("kid-%04d", i)}
	}
	sessions := make([]*session, nodes)
	for i := range sessions {
		sessions[i] = enter(t, l, fmt.Sprintf("node-%04d", i))
		if i%3 == 0 {
			l.update(sessions[i], true, func(st *fleet.NodeStatus) {
				st.RevokedKeysServed = served
				st.Nack = &fleet.NodeNack{Code: codeDigest, Detail: strings.Repeat("\"\\<", controlstream.MaxNackDetail/3)}
			})
			l.record(event{Kind: eventNack, Cluster: prod, NodeID: sessions[i].peer.NodeID, Code: codeDigest, Digest: digestText, Detail: clean(hostile, maxEventDetail)})
		}
		l.prove(sessions[i], largest)
		l.update(sessions[i], false, func(st *fleet.NodeStatus) { st.RevocationSeq = math.MaxUint64 })
	}
	seen, events := map[string]bool{}, uint64(0)
	for _, r := range drain(t, l, false) {
		for _, raw := range r.Nodes {
			var n nodeReport
			if err := json.Unmarshal(raw, &n); err != nil {
				t.Fatal(err)
			}
			if seen[n.Status.NodeID] {
				t.Errorf("%s is reported twice", n.Status.NodeID)
			}
			if (n.Proof != nil) != proves {
				t.Errorf("%s is reported with a proof: %t", n.Status.NodeID, n.Proof != nil)
			}
			seen[n.Status.NodeID] = true
		}
		for _, e := range r.Events {
			if e.Seq != events+1 {
				t.Fatalf("event %d follows %d", e.Seq, events)
			}
			events = e.Seq
		}
	}
	if len(seen) != nodes || events != nodes/3 {
		t.Errorf("%d Nodes and %d events were reported, want %d and %d", len(seen), events, nodes, nodes/3)
	}
	counters := map[string]fleet.Counters{}
	for i := range maxCounted {
		counters[strings.Repeat("<", maxRolloutID-1)+fmt.Sprint(i)] = fleet.Counters{Requests: 1 << 60, ServerErrors: 1 << 60, Rejections: 1 << 60}
	}
	for _, s := range sessions {
		l.beat(s, clk.Now(), counters)
	}
	if got := drain(t, l, false); len(got) != 0 {
		t.Errorf("heartbeats went %d times before the aggregate", len(got))
	}
	beats := map[string]bool{}
	for _, r := range drain(t, l, true) {
		for _, b := range decoded[beatReport](r.Beats, func(err error) { t.Error(err) }) {
			beats[b.NodeID] = len(b.Counters) == maxCounted
		}
	}
	if len(beats) != nodes {
		t.Errorf("%d heartbeats were reported, want %d", len(beats), nodes)
	}
}

// TestStatusIsCut: the text of a Node's status is cut until it fits half a
// report: first the NACK's detail, then the revoked keys it still serves,
// which the status says.
func TestStatusIsCut(t *testing.T) {
	served := make([]fleet.ServedKey, 2000)
	for i := range served {
		served[i] = fleet.ServedKey{Issuer: "https://idp.example", KeyID: fmt.Sprintf("kid-%04d", i)}
	}
	h := &held{st: fleet.NodeStatus{
		NodeID: "n1", Cluster: prod, RevokedKeysServed: served,
		Nack: &fleet.NodeNack{Code: codeDigest, Detail: strings.Repeat("a", controlstream.MaxNackDetail), At: testStart()},
	}}
	raw := must(encodeStatus(h, testStart()))(t)
	var n nodeReport
	if err := json.Unmarshal(raw, &n); err != nil {
		t.Fatal(err)
	}
	if len(raw) > maxStatusBytes || n.Status.Nack == nil || n.Status.Nack.Code != codeDigest || !n.Status.RevokedKeysCut || len(n.Status.RevokedKeysServed) == 0 {
		t.Errorf("a status of %d bytes: %d keys, cut %v, NACK %+v", len(raw), len(n.Status.RevokedKeysServed), n.Status.RevokedKeysCut, n.Status.Nack)
	}
	if len(h.st.RevokedKeysServed) != len(served) || h.st.RevokedKeysCut || len(h.st.Nack.Detail) != controlstream.MaxNackDetail {
		t.Error("the replica's own status was cut")
	}
	h.st.RevokedKeysServed = served[:3]
	if err := json.Unmarshal(must(encodeStatus(h, testStart()))(t), &n); err != nil || n.Status.RevokedKeysCut && len(n.Status.RevokedKeysServed) != 3 || len(n.Status.Nack.Detail) != controlstream.MaxNackDetail {
		t.Errorf("a status that fits was cut: %v", err)
	}
}

// TestEventsAreBounded: without a leader the newest events are kept.
func TestEventsAreBounded(t *testing.T) {
	l := newLocal(clocktest.New(testStart()), false)
	for range maxEvents + 100 {
		l.record(event{Kind: eventNack, Cluster: prod, NodeID: "n1", Code: codeDigest})
	}
	first, n := uint64(0), 0
	for _, r := range drain(t, l, false) {
		for _, e := range r.Events {
			if first == 0 {
				first = e.Seq
			}
			n++
		}
	}
	if first != 101 || n != maxEvents {
		t.Errorf("%d events from %d on, want %d from 101", n, first, maxEvents)
	}
}

// TestEndedStreamsAreForgotten: a replica forgets a Node that left once a
// leader knows, and without one keeps a bounded number.
func TestEndedStreamsAreForgotten(t *testing.T) {
	clk := clocktest.New(testStart())
	l := newLocal(clk, false)
	enter(t, l, "stays")
	leaves := enter(t, l, "leaves")
	drain(t, l, false)
	l.leave(leaves, clk.Now())
	if _, ok := l.node("leaves"); !ok {
		t.Error("the end of a stream was forgotten before a leader knows")
	}
	drain(t, l, false)
	if _, ok := l.node("leaves"); ok {
		t.Error("a Node that left is kept after the leader knows")
	}
	if _, ok := l.node("stays"); !ok || l.streams() != 1 {
		t.Error("a Node that is connected was forgotten")
	}
	l.leave(leaves, clk.Now())
	if l.streams() != 1 {
		t.Error("a stream ended twice")
	}
	const more = maxEnded + 10
	for i := range more {
		clk.Advance(time.Millisecond)
		l.leave(enter(t, l, fmt.Sprintf("node-%05d", i)), clk.Now())
	}
	if got := len(l.nodes) - l.open; got > maxEnded || got < maxEnded*9/10 {
		t.Errorf("%d ended streams are kept, want at most %d", got, maxEnded)
	}
	if _, ok := l.node(fmt.Sprintf("node-%05d", more-1)); !ok {
		t.Error("the newest was forgotten")
	}
	if _, ok := l.node("node-00000"); ok {
		t.Error("the oldest is kept")
	}
	if len(l.dirty) != len(l.nodes)-1 {
		t.Errorf("%d Nodes wait to be reported, want all but the one that stays of %d", len(l.dirty), len(l.nodes))
	}
}

// TestAnsweredConnectedSince: a replica takes the time since when a Node is
// connected from the leader's answer only when it is earlier than its own.
func TestAnsweredConnectedSince(t *testing.T) {
	const opened = 20 * time.Second
	for _, tc := range []struct {
		name string
		// age is how long the Node is connected as the leader answers, and
		// late how long the answer takes.
		age, late time.Duration
		ended     bool
		want      time.Duration
	}{
		{name: "an earlier time", age: opened, want: 0},
		{name: "an earlier time, late", age: opened, late: 2 * time.Second, want: 2 * time.Second},
		{name: "its own time, late", age: 0, late: 2 * time.Second, want: opened},
		{name: "a stream that ended", age: opened, ended: true, want: opened},
	} {
		t.Run(tc.name, func(t *testing.T) {
			clk := clocktest.New(testStart().Add(opened))
			l := newLocal(clk, false)
			s := enter(t, l, nodeOne)
			if tc.ended {
				l.leave(s, clk.Now())
			}
			clk.Advance(tc.late)
			l.answered(reportAnswer{Connected: map[string]int64{nodeOne: milli(tc.age), "unknown": 1}})
			if st, ok := l.node(nodeOne); !ok || !st.ConnectedAt.Equal(testStart().Add(tc.want)) {
				t.Errorf("connected since %s, want %s", st.ConnectedAt, testStart().Add(tc.want))
			}
		})
	}
}

// TestReportsWaitForALeader: without a leader a replica keeps its Nodes'
// statuses and events, warns once, counts each aggregate that is lost, and
// tells the next leader everything.
func TestReportsWaitForALeader(t *testing.T) {
	d := deploy(t, options{replicas: 2})
	r := d.replicas[1]
	r.store.setCut(true)
	ref := d.deliver(prod, d.revision(upstream("orders", "v1", 10)))
	n, l := d.running(r, ref)
	l.send(nackOf(nil, ref.Digest.String(), codeDigest, false, "the re-hash differs"))
	l.ack(l.take())
	r.waitStatus(n, "the re-hash", func(st fleet.NodeStatus) bool { return st.RehashFailures == 1 && st.Delivery == fleet.DeliverySettled })
	for lost := range 4 {
		d.clk.Advance(reportInterval)
		r.counts(float64(lost+1), catalog.ControlHeartbeatAggregatesDroppedTotal)
		l.sync()
	}
	if _, ok := d.leader.s.Node(n.id.NodeID); ok {
		t.Fatal("the leader knows a Node nobody reported")
	}
	if got := r.logs.count("the leader takes no Node reports"); got != 1 {
		t.Errorf("logged %d times, want once", got)
	}
	r.store.setCut(false)
	d.clk.Advance(reportInterval)
	waitFor(t, "the leader to know everything", func() bool {
		st := d.leader.known(n)
		return st.Connected && st.Acked == ref && st.RehashFailures == 1
	})
	if got := r.value(catalog.ControlHeartbeatAggregatesDroppedTotal); got != 4 {
		t.Errorf("%v aggregates were lost, want one per interval without a leader", got)
	}
	d.leader.counts(1, catalog.ControlNacksTotal, prod, nackTransient, codeDigest)
}

// TestReportsKeepUpWithTheClock: a replica's aggregates come due by the clock
// from the start of its service on, whatever passes before its reporting gets
// to run.
func TestReportsKeepUpWithTheClock(t *testing.T) {
	d := deploy(t, options{})
	synctest.Test(t, func(t *testing.T) {
		reports, clk := 0, clocktest.New(testStart())
		o := d.leader.s.o
		o.Clock = clk
		o.Store = leaderless{Store: o.Store, asked: func() { reports++ }}
		s := must(New(o))(t)
		ctx, cancel := context.WithCancel(t.Context())
		defer cancel()
		clk.Advance(reportInterval)
		go s.report(ctx, testStart())
		for want := 1; want <= 3; want++ {
			synctest.Wait()
			if reports != want {
				t.Errorf("%d reports after %d intervals", reports, want)
			}
			clk.Advance(reportInterval)
		}
	})
}

// TestGarbledReports: a report that does not decode is an error for its
// replica, and one status that does not keeps no other back.
func TestGarbledReports(t *testing.T) {
	d := deploy(t, options{})
	term := d.leader.s.term.Load()
	from := d.replicas[0].store.ServerID()
	if _, err := term.report(t.Context(), peerOf(from), []byte("[]")); err == nil {
		t.Error("a report that is no object was taken")
	}
	good := must(json.Marshal(nodeReport{Stream: 1, Rev: 1, Interval: milli(controlstream.HeartbeatInterval), Status: fleet.NodeStatus{NodeID: "n1", Cluster: prod, Connected: true}}))(t)
	beat := must(json.Marshal(beatReport{NodeID: "n1", Stream: 1, Counters: map[string]fleet.Counters{"r1": {Requests: 3}}}))(t)
	garbled := json.RawMessage(`{"stream":"x"}`)
	raw := must(json.Marshal(report{Instance: "i", Nodes: []json.RawMessage{garbled, good}, Beats: []json.RawMessage{garbled, beat}}))(t)
	if _, err := term.report(t.Context(), peerOf(from), raw); err != nil {
		t.Fatal(err)
	}
	if st, _ := d.leader.s.Node("n1"); st.Counters["r1"].Requests != 3 {
		t.Errorf("a status beside one that does not decode was dropped: %+v", st)
	}
	if got := d.leader.logs.count("a Node status does not decode"); got != 2 {
		t.Errorf("logged %d times, want once for each that does not decode", got)
	}
}

// TestRefusals: an error with a code crosses the status forwarding whole,
// and one without reads RZ-CP-004.
func TestRefusals(t *testing.T) {
	shed := shedError(1500*time.Millisecond, "too many of %s", "them")
	back := refuse(fmt.Errorf("context: %w", shed)).err()
	if retryAfter(t, back) != 1500*time.Millisecond || !strings.Contains(back.Error(), "too many of them") {
		t.Errorf("%v came back as %v", shed, back)
	}
	if err := (refusal{}).err(); err != nil {
		t.Errorf("no refusal is %v", err)
	}
	if got := coded(errors.New("secret detail")); code(got) != controlstream.CodeNoLeader || strings.Contains(got.Error(), "secret") {
		t.Errorf("an error without a code reads %v", got)
	}
	// What the leader refuses the replica itself is no word about the Node.
	if got := coded(&controlstore.StatusError{Code: "RZ-CP-007", Detail: "secret detail"}); code(got) != controlstream.CodeNoLeader || strings.Contains(got.Error(), "secret") {
		t.Errorf("a refusal of the replica's request reads %v", got)
	}
	if got := coded(&controlstore.StatusError{Code: controlstream.CodeNoLeader, Detail: "the leader is starting"}); got.Error() != "RZ-CP-004: the leader is starting" {
		t.Errorf("a leader that is not ready reads %v", got)
	}
	for _, c := range []string{controlstream.CodeToken, controlstream.CodeNodeTaken, controlstream.CodeIdentity} {
		if got := (refusal{Code: c, Detail: "why"}).err(); code(got) != c || !strings.HasSuffix(got.Error(), "why") {
			t.Errorf("%s came back as %v", c, got)
		}
	}
}
