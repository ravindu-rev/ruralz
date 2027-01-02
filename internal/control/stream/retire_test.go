// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package stream

import (
	"context"
	"encoding/json"
	"errors"
	"reflect"
	"slices"
	"strings"
	"sync"
	"testing"
	"testing/synctest"

	"github.com/ravindu-rev/ruralz/internal/clock/clocktest"
	"github.com/ravindu-rev/ruralz/internal/control/access"
	"github.com/ravindu-rev/ruralz/internal/control/audit"
	"github.com/ravindu-rev/ruralz/internal/control/backup"
	"github.com/ravindu-rev/ruralz/internal/controlstore"
	"github.com/ravindu-rev/ruralz/internal/controlstream"
	"github.com/ravindu-rev/ruralz/internal/signed"
)

// presents opens a stream whose Hello holds retirement records.
func (n *scripted) presents(r *replica, records ...signed.Envelope) *link {
	n.d.t.Helper()
	h := n.hello()
	h.RetirementRecords = controlstream.SignedList(records)
	return n.openWith(r, h)
}

// own returns the retirement record of the deployment itself.
func (d *deployment) own() signed.Envelope {
	d.t.Helper()
	return d.retirement(d.root, d.epoch, d.serverCA())
}

// stopped checks that a replica serves no Node any more.
func (r *replica) stopped() {
	t := r.d.t
	t.Helper()
	waitFor(t, "the replica to stop serving", func() bool { return r.s.retired.Load() })
	r.d.node(prod).open(r).refused(controlstream.CodeNoLeader)
	if _, err := r.redeem(r.d.newcomer(prod), ""); code(err) != controlstream.CodeNoLeader {
		t.Errorf("%s: Enroll answers %v", r.id, err)
	}
}

// committed returns the retirement record the Control Store holds of this
// deployment.
func (d *deployment) committed() (signed.Envelope, bool) {
	d.t.Helper()
	var env signed.Envelope
	ok := false
	d.view(func(v controlstore.View) {
		var r controlstore.Record
		if r, ok = v.Record(backup.BucketRecovery, backup.RetiredKey(d.epoch)); ok {
			if err := json.Unmarshal(r.Value, &env); err != nil {
				d.t.Fatal(err)
			}
		}
	})
	return env, ok
}

// presentations gathers the calls of OnRetired.
type presentations struct {
	mu      sync.Mutex
	records []signed.Envelope
}

func (p *presentations) add(record signed.Envelope) {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.records = append(p.records, record)
}

func (p *presentations) all() []signed.Envelope {
	p.mu.Lock()
	defer p.mu.Unlock()
	return slices.Clone(p.records)
}

// TestPresentedRetirement: a Node that presents the record of a restore
// that took this deployment's place ends the service of its replica at
// once, which says so before the streams end, and of every other once the
// leader committed the record with its audit entry.
func TestPresentedRetirement(t *testing.T) {
	calls := &presentations{}
	var d *deployment
	var holder *link
	open := 0
	d = deploy(t, options{replicas: 3, onRetired: func(record signed.Envelope) {
		if len(calls.all()) == 0 {
			open = len(d.replicas[1].s.all())
		}
		calls.add(record)
	}})
	ref := d.deliver(prod, d.revision(upstream("orders", "v1", 10)))
	_, holder = d.running(d.replicas[1], ref)
	_, elsewhere := d.running(d.replicas[2], ref)
	record := d.own()
	n := d.node(prod)
	n.presents(d.replicas[1], record).refused(controlstream.CodeNoLeader)
	holder.refused(controlstream.CodeNoLeader)
	elsewhere.refused(controlstream.CodeNoLeader)
	for _, r := range d.replicas {
		r.stopped()
	}
	if got := calls.all(); len(got) != 1 || !reflect.DeepEqual(got[0], record) || open != 2 {
		t.Errorf("OnRetired was called %d times, with %d streams open", len(got), open)
	}
	if got, ok := d.committed(); !ok || !reflect.DeepEqual(got, record) {
		t.Errorf("committed %+v", got)
	}
	entries := d.audits(audit.ActionTrustPolicyChanged)
	if len(entries) != 1 || entries[0].Actor != (audit.Actor{Kind: audit.ActorNode, Name: n.id.NodeID}) || !strings.HasPrefix(entries[0].Source, "127.0.0.1:") ||
		!strings.Contains(entries[0].Target, "presented by node "+n.id.NodeID) {
		t.Errorf("audited %+v", entries)
	}
	if _, _, err := d.leader.s.Mint(t.Context(), MintRequest{Cluster: prod, Audit: auditNothing}); code(err) != controlstream.CodeNoLeader {
		t.Errorf("a retired deployment mints: %v", err)
	}
}

// TestRetirementIsKeptBeforeTheLeaderHasIt: OnRetired hears of a presented
// record before the leader is given it. A replica retires on a record its
// Control Store holds too, so a leader that commits at once would otherwise
// leave out the call, and with it the record's copy in the data directory.
func TestRetirementIsKeptBeforeTheLeaderHasIt(t *testing.T) {
	d := deploy(t, options{})
	record := d.own()
	var s *Service
	waiting := -1
	o := d.leader.s.o
	o.OnRetired = func(signed.Envelope) { waiting = len(s.presented) }
	// Without Run nobody takes the record to the leader.
	s = must(New(o))(t)
	if err := s.present([]signed.Envelope{record}, "n", "127.0.0.1:1"); code(err) != controlstream.CodeNoLeader {
		t.Errorf("a retired replica answers %v", err)
	}
	if waiting != 0 {
		t.Errorf("%d records on their way as OnRetired was called, want 0", waiting)
	}
	if n := len(s.presented); n != 1 {
		t.Errorf("%d records on their way afterwards, want 1", n)
	}
}

// TestRetirementPresentedByTwoNodesAtOnce: a Node that presents the record
// while the data directory still takes it from another one waits for that,
// so the leader is given no record that this replica could lose by stopping.
func TestRetirementPresentedByTwoNodesAtOnce(t *testing.T) {
	d := deploy(t, options{})
	record := d.own()
	synctest.Test(t, func(t *testing.T) {
		calls, keeping, kept := 0, make(chan struct{}, 2), make(chan struct{})
		o := d.leader.s.o
		o.OnRetired = func(signed.Envelope) {
			calls++
			keeping <- struct{}{}
			<-kept
		}
		// Without Run nobody takes the record to the leader.
		s := must(New(o))(t)
		answers := make(chan error, 2)
		present := func(node string) { answers <- s.present([]signed.Envelope{record}, node, "127.0.0.1:1") }
		go present("first")
		<-keeping
		go present("second")
		synctest.Wait()
		if n := len(s.presented); n != 0 {
			t.Errorf("%d records on their way before the first was kept, want 0", n)
		}
		close(kept)
		for range 2 {
			if err := <-answers; code(err) != controlstream.CodeNoLeader {
				t.Errorf("a retired replica answers %v", err)
			}
		}
		if n := len(s.presented); calls != 1 || n != 1 {
			t.Errorf("OnRetired was called %d times and %d records are on their way, want 1 and 1", calls, n)
		}
	})
}

// TestOtherRetirementRecords: the records of the deployments before this
// one, and one no trust root of this one signed, change nothing.
func TestOtherRetirementRecords(t *testing.T) {
	calls := &presentations{}
	d := deploy(t, options{onRetired: calls.add})
	r := d.replicas[0]
	ref := d.deliver(prod, d.revision(upstream("orders", "v1", 10)))
	records := []signed.Envelope{
		d.retirement(d.root, d.epoch-1, d.serverCA()),
		d.retirement(d.root, d.epoch, digestText),
		d.retirement(newKey(t), d.epoch, d.serverCA()),
	}
	n := d.node(prod)
	l := n.presents(r, records...)
	l.ack(l.take())
	r.settled(n, ref)
	if len(calls.all()) != 0 {
		t.Error("OnRetired was called")
	}
	if _, ok := d.committed(); ok {
		t.Error("the deployment retired")
	}
	// The record names it once the root that signs is one of its chain.
	next := d.rotateRoot()
	n.presents(r, append(records, d.retirement(next, d.epoch, d.serverCA()))...).refused(controlstream.CodeNoLeader)
}

// TestRetirementWithoutALeader: a replica that learns of the record while
// there is no leader stops at once and commits it as soon as there is one,
// whose own replica may have retired before it.
func TestRetirementWithoutALeader(t *testing.T) {
	d := deploy(t, options{replicas: 3})
	record := d.own()
	d.lead(nil)
	d.node(prod).presents(d.replicas[1], record).refused(controlstream.CodeNoLeader)
	d.node(prod).presents(d.replicas[2], record).refused(controlstream.CodeNoLeader)
	d.replicas[1].stopped()
	if _, ok := d.committed(); ok {
		t.Fatal("the record committed without a leader")
	}
	if d.replicas[0].s.retired.Load() {
		t.Fatal("the replica that knows nothing retired")
	}
	d.lead(d.replicas[2])
	waitFor(t, "the record to commit", func() bool {
		d.clk.Advance(retireRetry)
		_, ok := d.committed()
		return ok
	})
	for _, r := range d.replicas {
		r.stopped()
	}
	if got := len(d.audits(audit.ActionTrustPolicyChanged)); got != 1 {
		t.Errorf("%d entries were audited, want 1", got)
	}
}

// TestKeptRetirement: a replica that starts with the record a Node presented
// before its restart serves nobody from the start, and has the leader
// commit the record once, with the replica as the actor.
func TestKeptRetirement(t *testing.T) {
	calls := &presentations{}
	var record signed.Envelope
	d := deploy(t, options{replicas: 3, onRetired: calls.add, kept: func(r *replica) *signed.Envelope {
		if r != r.d.replicas[1] {
			return nil
		}
		record = r.d.own()
		return &record
	}})
	kept := d.replicas[1]
	kept.stopped()
	waitFor(t, "the record to commit", func() bool {
		d.clk.Advance(retireRetry)
		got, ok := d.committed()
		return ok && reflect.DeepEqual(got, record)
	})
	for _, r := range d.replicas {
		r.stopped()
	}
	entries := d.audits(audit.ActionTrustPolicyChanged)
	if len(entries) != 1 || entries[0].Actor != (audit.Actor{Kind: audit.ActorReplica, Name: string(kept.id)}) ||
		entries[0].Target != "retirement record of this deployment, kept by replica "+string(kept.id) || entries[0].Result != audit.ResultSuccess {
		t.Errorf("audited %+v", entries)
	}
	if len(calls.all()) != 0 {
		t.Error("OnRetired was called for a record the replica kept")
	}
	asked := kept.store.requests(kindRetired)
	d.clk.Advance(2 * retireRetry)
	d.clk.Advance(2 * retireRetry)
	if got := kept.store.requests(kindRetired); got != asked {
		t.Errorf("the replica sent the record %d times after it was committed", got-asked)
	}
}

// TestRetiredReplicaIsQuiet: a retired replica reports how its streams
// ended and nothing after, so nothing is logged once no leader answers.
func TestRetiredReplicaIsQuiet(t *testing.T) {
	d := deploy(t, options{replicas: 2})
	r := d.replicas[1]
	n, l := d.running(r, d.deliver(prod, d.revision(upstream("orders", "v1", 10))))
	waitFor(t, "the leader to know the stream", func() bool { return d.leader.known(n).Connected })
	d.node(prod).presents(r, d.own()).refused(controlstream.CodeNoLeader)
	l.refused(controlstream.CodeNoLeader)
	waitFor(t, "the leader to know the end", func() bool { return !d.leader.known(n).Connected })
	waitFor(t, "the record to commit", func() bool { _, ok := d.committed(); return ok })
	d.clk.Advance(retireRetry)
	d.lead(nil)
	reports, records := r.store.requests(kindReport), r.store.requests(kindRetired)
	logged := r.logs.count("level=WARN")
	for range 20 {
		d.clk.Advance(reportInterval)
	}
	if got := r.store.requests(kindReport); got != reports {
		t.Errorf("%d reports after the end", got-reports)
	}
	if got := r.store.requests(kindRetired); got != records {
		t.Errorf("the record was sent %d times after it was committed", got-records)
	}
	if got := r.logs.count("level=WARN"); got != logged {
		t.Errorf("%d warnings after the end:\n%s", got-logged, r.logs.text())
	}
}

// leaderless is a replica's Control Store whose status forwarding a test
// answers in the leader's place.
type leaderless struct {
	Store
	asked func()
}

// SendStatus takes every request with an empty answer.
func (s leaderless) SendStatus(context.Context, string, json.RawMessage) (json.RawMessage, error) {
	s.asked()
	return json.RawMessage("{}"), nil
}

// TestRetiredReplicaStopsReporting: the last report of a retired replica
// says how its streams ended. One that held none sends nothing any more, not
// even an empty report as the next aggregate comes due.
func TestRetiredReplicaStopsReporting(t *testing.T) {
	for _, tc := range []struct {
		name string
		open bool
		// want counts the reports after the retirement.
		want int
	}{
		{name: "with a stream", open: true, want: 1},
		{name: "without a stream", open: false, want: 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			d := deploy(t, options{})
			synctest.Test(t, func(t *testing.T) {
				ctx, cancel := context.WithCancel(t.Context())
				defer cancel()
				reports, clk := 0, clocktest.New(testStart())
				o := d.leader.s.o
				o.Clock = clk
				o.Store = leaderless{Store: o.Store, asked: func() { reports++ }}
				// Without Run nothing else sends the leader anything.
				s := must(New(o))(t)
				var stream *session
				if tc.open {
					stream = enter(t, s.local, nodeOne)
				}
				ended := make(chan struct{})
				go func() {
					defer close(ended)
					s.report(ctx, clk.Now())
				}()
				synctest.Wait()
				before := reports
				s.retire(nil)
				if tc.open {
					s.local.leave(stream, clk.Now())
				}
				synctest.Wait()
				clk.Advance(reportInterval)
				synctest.Wait()
				select {
				case <-ended:
				default:
					t.Error("the replica goes on to report")
				}
				if got := reports - before; got != tc.want {
					t.Errorf("%d reports after the deployment retired, want %d", got, tc.want)
				}
			})
		})
	}
}

// TestRetirementOnTheLeader: the leader verifies a record again before it
// commits it, and takes one that is committed already as done.
func TestRetirementOnTheLeader(t *testing.T) {
	d := deploy(t, options{})
	ask := func(record signed.Envelope) refusal {
		t.Helper()
		raw := must(json.Marshal(presented{Record: record, NodeID: newNodeID(t), Source: sourceA}))(t)
		answer := must(d.leader.s.Status()[kindRetired].Answer(t.Context(), controlstore.PeerIdentity{Role: controlstore.RoleReplica, ServerID: "replica-9"}, raw))(t)
		var a refusal
		if err := json.Unmarshal(answer, &a); err != nil {
			t.Fatal(err)
		}
		return a
	}
	if a := ask(d.retirement(newKey(t), d.epoch, d.serverCA())); a.Code != controlstream.CodeIdentity {
		t.Errorf("a record of another root: %+v", a)
	}
	if _, ok := d.committed(); ok {
		t.Fatal("the record of another root committed")
	}
	for range 2 {
		if a := ask(d.own()); a.Code != "" {
			t.Errorf("the deployment's record: %+v", a)
		}
	}
	if got := len(d.audits(audit.ActionTrustPolicyChanged)); got != 1 {
		t.Errorf("%d entries were audited, want 1", got)
	}
}

// TestOwnRetirement: only a record that names this deployment by its
// storeEpoch and server CA, signed by a root of its chain, is its own.
func TestOwnRetirement(t *testing.T) {
	d := deploy(t, options{})
	next := d.rotateRoot()
	garbled := d.own()
	garbled.Payload = []byte("{")
	cases := map[string]struct {
		record signed.Envelope
		want   bool
	}{
		"its own":               {d.own(), true},
		"signed by a new root":  {d.retirement(next, d.epoch, d.serverCA()), true},
		"another storeEpoch":    {d.retirement(d.root, d.epoch+1, d.serverCA()), false},
		"another server CA":     {d.retirement(d.root, d.epoch, digestText), false},
		"another root":          {d.retirement(newKey(t), d.epoch, d.serverCA()), false},
		"a payload that is not": {garbled, false},
	}
	for name, c := range cases {
		d.view(func(v controlstore.View) {
			if got, err := OwnRetirement(v, c.record); err != nil || got != c.want {
				t.Errorf("%s: OwnRetirement = %v, %v, want %v", name, got, err, c.want)
			}
			if got, err := Retired(v); err != nil || got {
				t.Errorf("%s: Retired = %v, %v", name, got, err)
			}
		})
	}
	d.put(backup.BucketRecovery, backup.RetiredKey(d.epoch), d.own())
	d.view(func(v controlstore.View) {
		if got, err := Retired(v); err != nil || !got {
			t.Errorf("Retired = %v, %v once the record is held", got, err)
		}
	})
}

// TestStreamsOfARetiredStore: a replica that starts on, or applies, a
// Control Store that holds its deployment's record serves nobody.
func TestStreamsOfARetiredStore(t *testing.T) {
	d := deploy(t, options{})
	_, l := d.running(d.replicas[0], d.deliver(prod, d.revision(upstream("orders", "v1", 10))))
	d.put(backup.BucketRecovery, backup.RetiredKey(d.epoch), d.own())
	l.refused(controlstream.CodeNoLeader)
	d.replicas[0].stopped()
	if _, err := d.leader.s.Revoke(t.Context(), newNodeID(t), auditRevoked); !errors.Is(err, access.ErrNotFound) {
		t.Errorf("a revocation on a retired deployment: %v", err)
	}
}
