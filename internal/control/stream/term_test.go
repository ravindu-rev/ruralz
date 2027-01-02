// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package stream

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/ravindu-rev/ruralz/internal/clock/clocktest"
	"github.com/ravindu-rev/ruralz/internal/control/audit"
	"github.com/ravindu-rev/ruralz/internal/control/fleet"
	"github.com/ravindu-rev/ruralz/internal/control/pki"
	"github.com/ravindu-rev/ruralz/internal/controlstore"
	"github.com/ravindu-rev/ruralz/internal/controlstream"
	"github.com/ravindu-rev/ruralz/internal/enrolltoken"
	"github.com/ravindu-rev/ruralz/internal/telemetry/aggregate"
	"github.com/ravindu-rev/ruralz/internal/telemetry/catalog"
)

// TestAuditorGroups: what a fleet reports of one Revision is one entry with
// its first Nodes, whatever their number, and what the audit log does not
// record is left out.
func TestAuditorGroups(t *testing.T) {
	a := newAuditor()
	for i := range 100 {
		a.add(event{Kind: eventNack, Cluster: prod, NodeID: fmt.Sprintf("n%03d", i), Code: codeSignature, Deterministic: true, Digest: digestText})
	}
	a.add(event{Kind: eventNack, Cluster: other, NodeID: "m1", Code: codeSignature, Deterministic: true, Digest: digestText})
	a.add(event{Kind: eventRehash, Cluster: prod, NodeID: "m2", Code: codeDigest})
	a.add(event{Kind: eventAck, Cluster: prod, NodeID: "m3", Code: codeSignature})
	a.add(event{Kind: eventNack, Cluster: prod, NodeID: "m4", Code: codeCompileTimeout, Digest: digestText})
	// A pair a stale replica sent again, below the one the Node accepted.
	a.add(event{Kind: eventNack, Cluster: prod, NodeID: "m5", Code: codeSignature, Digest: digestText})
	// A Plugin's signature, beside an outage that makes the NACK transient.
	a.add(event{Kind: eventNack, Cluster: other, NodeID: "m6", Code: codeSignature, Digest: digestText, SignatureFailed: true})
	// The signature of an artifact whose kind has a code of its own, then two
	// codes that are of no signature, and each code without the Node's word.
	for i, code := range []string{codePolicyArtifact, codePinned, codeDigest, codeCompileTimeout} {
		a.add(event{Kind: eventNack, Cluster: other, NodeID: fmt.Sprintf("a%d", i), Code: code, Deterministic: true, Digest: digestText, SignatureFailed: true})
		a.add(event{Kind: eventNack, Cluster: other, NodeID: fmt.Sprintf("b%d", i), Code: code, Deterministic: true, Digest: digestText})
	}
	want := []struct {
		action, target string
		digests        []string
	}{
		{audit.ActionSignatureFailed, "Cluster prod: 100 reports refused a configuration message with " + codeSignature + "; Nodes n000, n001, n002, n003, n004 and others", []string{digestText}},
		{audit.ActionSignatureFailed, "Cluster other: 2 reports refused a configuration message with " + codeSignature + "; Nodes m1, m6", []string{digestText}},
		{audit.ActionRevisionRejected, "Cluster prod: 1 reports failed the re-hash of a Node's configuration with " + codeDigest + "; Nodes m2", nil},
		{audit.ActionSignatureFailed, "Cluster prod: 1 reports acknowledged revocations with a signature that does not verify; Nodes m3", nil},
		{audit.ActionSignatureFailed, "Cluster other: 1 reports refused a configuration message with " + codePolicyArtifact + "; Nodes a0", []string{digestText}},
		{audit.ActionSignatureFailed, "Cluster other: 1 reports refused a configuration message with " + codePinned + "; Nodes a1", []string{digestText}},
		{audit.ActionRevisionRejected, "Cluster other: 2 reports refused a configuration message with " + codeDigest + "; Nodes a2, b2", []string{digestText}},
	}
	got := a.take(testStart(), "replica-1")
	if len(got) != len(want) {
		t.Fatalf("%d entries, want %d: %+v", len(got), len(want), got)
	}
	for i, e := range got {
		if e.Action != want[i].action || e.Target != want[i].target || !slices.Equal(e.Digests, want[i].digests) || e.Result != audit.ResultFailure ||
			e.Actor != (audit.Actor{Kind: audit.ActorReplica, Name: "replica-1"}) || !e.Time.Equal(testStart()) {
			t.Errorf("entry %d is %+v, want %+v", i, e, want[i])
		}
	}
	if again := a.take(testStart(), "replica-1"); len(again) != 0 {
		t.Errorf("the events are audited twice: %+v", again)
	}
}

// TestAuditorIsBounded: in an interval a Cluster has 16 groups and one more for
// each action, whatever its Nodes send, and every event the log records is in
// one of them. A code that is of no signature opens no group, also when the Node
// says that a signature failed.
func TestAuditorIsBounded(t *testing.T) {
	const events = 48
	digest := func(i int) string { return controlstore.Sum([]byte(strconv.Itoa(i))).String() }
	for _, tt := range []struct {
		name string
		// event is the event of Node i.
		event func(i int) event
		// groups have a code of their own, rest are the targets of the others, and
		// counted is how many events all of them hold.
		groups  int
		rest    []string
		counted int
	}{
		{"Revisions", func(i int) event {
			return event{Kind: eventNack, Cluster: prod, Code: codeDigest, Digest: digest(i)}
		}, maxAuditKeys, []string{
			"Cluster prod: 32 further reports of a configuration that does not match its digest; Nodes n016, n017, n018, n019, n020 and others",
		}, events},
		{"Revisions, by turns with either action", func(i int) event {
			e := event{Kind: eventRehash, Cluster: prod, Code: codeDigest, Digest: digest(i)}
			if i%2 == 1 {
				e.Kind, e.Code, e.SignatureFailed = eventNack, codePinned, true
			}
			return e
		}, maxAuditKeys, []string{
			"Cluster prod: 16 further reports of a configuration that does not match its digest; Nodes n016, n018, n020, n022, n024 and others",
			"Cluster prod: 16 further reports of a signature that does not verify; Nodes n017, n019, n021, n023, n025 and others",
		}, events},
		{"codes", func(i int) event {
			return event{Kind: eventNack, Cluster: prod, Code: madeUp(20 + i), Deterministic: true, Digest: digestText, SignatureFailed: true}
		}, 4, nil, 4}, // Those of actionOf.
		{"Clusters", func(i int) event {
			return event{Kind: eventRehash, Cluster: fmt.Sprintf("c%03d", i), Code: codeDigest, Digest: digestText}
		}, events, nil, events},
	} {
		t.Run(tt.name, func(t *testing.T) {
			a := newAuditor()
			for i := range events {
				e := tt.event(i)
				e.NodeID = fmt.Sprintf("n%03d", i)
				a.add(e)
			}
			got := a.take(testStart(), "replica-1")
			if len(got) != tt.groups+len(tt.rest) {
				t.Fatalf("%d entries, want %d", len(got), tt.groups+len(tt.rest))
			}
			for i, want := range tt.rest {
				if e := got[tt.groups+i]; e.Target != want || len(e.Digests) != 0 {
					t.Errorf("the rest is %+v, want %q without a Revision", e, want)
				}
			}
			counted := 0
			for _, e := range got {
				var n int
				_, reports, _ := strings.Cut(e.Target, ": ")
				if _, err := fmt.Sscanf(reports, "%d ", &n); err != nil {
					t.Errorf("the entry %+v has no count: %v", e, err)
				}
				counted += n
			}
			if counted != tt.counted {
				t.Errorf("the entries count %d events, want %d", counted, tt.counted)
			}
		})
	}
}

// madeUp returns the code of the form RZ-CFG-NNN that a Node gives the number i.
func madeUp(i int) string { return fmt.Sprintf("RZ-%s-%03d", "CFG", i) }

// TestAuditorKeepsClustersApart: a Cluster whose Nodes report more than its
// share, with codes and digests of their own making, takes no room from another:
// the entries of that one keep their code, their Revision and their Nodes. What
// is over a Cluster's share still names the Cluster.
func TestAuditorKeepsClustersApart(t *testing.T) {
	a := newAuditor()
	quiet := event{Kind: eventNack, Cluster: prod, Code: codeSignature, Deterministic: true, Digest: digestText}
	for i := range 500 {
		noisy := event{Kind: eventNack, Cluster: other, NodeID: "loud", Code: madeUp(i), Deterministic: i%2 == 0, Digest: controlstore.Sum(fmt.Append(nil, i)).String(), SignatureFailed: true}
		a.add(noisy)
		noisy.Code = codePinned
		a.add(noisy)
		noisy.Code = codeDigest
		a.add(noisy)
	}
	for _, id := range []string{"q1", "q2"} {
		quiet.NodeID = id
		a.add(quiet)
	}
	var own, rest []audit.Entry
	loud := 0
	for _, e := range a.take(testStart(), "replica-1") {
		switch {
		case strings.HasPrefix(e.Target, "Cluster prod: "):
			own = append(own, e)
		case strings.Contains(e.Target, " further reports "):
			rest = append(rest, e)
		default:
			loud++
		}
	}
	if want := "Cluster prod: 2 reports refused a configuration message with " + codeSignature + "; Nodes q1, q2"; len(own) != 1 || own[0].Target != want ||
		own[0].Action != audit.ActionSignatureFailed || !slices.Equal(own[0].Digests, []string{digestText}) {
		t.Errorf("the entries of the quiet Cluster are %+v, want %q of the Revision alone", own, want)
	}
	if loud != maxAuditKeys {
		t.Errorf("the loud Cluster has %d entries with a code, want %d", loud, maxAuditKeys)
	}
	if len(rest) != 2 || !strings.HasPrefix(rest[0].Target, "Cluster other: ") || !strings.HasPrefix(rest[1].Target, "Cluster other: ") {
		t.Errorf("the rest of the loud Cluster is %+v, want one entry for each action", rest)
	}
}

// TestAuditOfManyClusters: the entries of an interval reach the audit log
// whatever the number of Clusters, also when one Raft entry cannot hold them.
func TestAuditOfManyClusters(t *testing.T) {
	const (
		clusters = 200
		entries  = clusters * (maxAuditKeys + 1)
	)
	d := deploy(t, options{})
	a := d.leader.s.term.Load().audits
	for i := range entries {
		a.add(event{
			Kind: eventNack, Cluster: fmt.Sprintf("cluster-%03d", i%clusters), NodeID: fmt.Sprintf("%026d", i), Code: codeDigest,
			Digest: controlstore.Sum(fmt.Append(nil, i)).String(),
		})
	}
	d.gathered(entries)
	waitFor(t, "every audit entry", func() bool { return len(d.audits(audit.ActionRevisionRejected)) == entries })
	raw := make([][]byte, 0, entries)
	for _, e := range d.audits(audit.ActionRevisionRejected) {
		raw = append(raw, must(e.Encode())(t))
	}
	if _, err := controlstore.EncodeCommand(controlstore.Command{Ops: []controlstore.Op{controlstore.AppendAudit{Entries: raw}}}); !errors.Is(err, controlstore.ErrEntryTooLarge) {
		t.Errorf("the entries fit in one Raft entry (%v), so the test shows nothing", err)
	}
}

// TestArtifactSignatureIsAudited: a NACK that says that the signature of an
// artifact did not pass on the Node reaches the audit log from the replica that
// holds its stream. The same code without it does not, nor does the word beside
// a code that is of no signature, which ends no stream either.
func TestArtifactSignatureIsAudited(t *testing.T) {
	d := deploy(t, options{replicas: 2})
	r := d.replicas[1]
	ref := d.deliver(prod, d.revision(upstream("orders", "v1", 10)))
	n, l := d.running(r, ref)
	for i, tt := range []struct {
		code   string
		failed bool
	}{{codePolicyArtifact, false}, {codeBadPlugin, true}, {codePolicyArtifact, true}} {
		ref = d.deliver(prod, d.revision(upstream("orders", "v2", 10+i)))
		nack := nackOf(l.take().nonce, ref.Digest.String(), tt.code, true, "the artifact is refused")
		nack.GetNack().SignatureFailed = tt.failed
		l.send(nack)
		waitFor(t, "the leader to know the NACK", func() bool { st := d.leader.known(n); return st.Nack != nil && st.Nack.Assignment == ref })
	}
	d.gathered(1)
	waitFor(t, "the audit entry", func() bool { return len(d.audits(audit.ActionSignatureFailed)) > 0 })
	if e := d.audits(audit.ActionSignatureFailed); len(e) != 1 || !slices.Equal(e[0].Digests, []string{ref.Digest.String()}) ||
		!strings.Contains(e[0].Target, "1 reports refused a configuration message with "+codePolicyArtifact+"; Nodes "+n.id.NodeID) {
		t.Errorf("the audit log holds %+v, want the last NACK alone", e)
	}
}

// TestNodeEventsAreAudited: the audit log records, within ten seconds and
// once, the signatures and digests that failed on a Node, and no other
// NACK.
func TestNodeEventsAreAudited(t *testing.T) {
	d := deploy(t, options{replicas: 2})
	r := d.replicas[1]
	ref := d.deliver(prod, d.revision(upstream("orders", "v1", 10)))
	n, l := d.running(r, ref)
	l.send(nackOf(nil, ref.Digest.String(), codeDigest, false, "the re-hash differs"))
	got := l.take()
	l.nack(got, codeSignature, true)
	next := d.deliver(prod, d.revision(upstream("orders", "v2", 10)))
	got = l.take()
	l.nack(got, codeBadPlugin, true)
	r.waitStatus(n, "the NACKs", func(st fleet.NodeStatus) bool { return st.Nack != nil && st.Nack.Assignment == next })
	waitFor(t, "the leader to know them", func() bool { st := d.leader.known(n); return st.Nack != nil && st.Nack.Assignment == next })
	if got := len(d.audits(audit.ActionSignatureFailed)) + len(d.audits(audit.ActionRevisionRejected)); got != 0 {
		t.Errorf("%d entries before the interval passed", got)
	}
	d.gathered(2)
	waitFor(t, "the audit entries", func() bool {
		return len(d.audits(audit.ActionSignatureFailed)) == 1 && len(d.audits(audit.ActionRevisionRejected)) == 1
	})
	for action, code := range map[string]string{audit.ActionSignatureFailed: codeSignature, audit.ActionRevisionRejected: codeDigest} {
		e := d.audits(action)[0]
		if !strings.Contains(e.Target, code) || !strings.Contains(e.Target, n.id.NodeID) || !slices.Equal(e.Digests, []string{ref.Digest.String()}) || e.Actor.Name != string(d.leader.id) {
			t.Errorf("%s is audited as %+v", action, e)
		}
	}
	for range 3 {
		l.until(d.clk.Now().Add(auditInterval))
	}
	if a, b := len(d.audits(audit.ActionSignatureFailed)), len(d.audits(audit.ActionRevisionRejected)); a != 1 || b != 1 {
		t.Errorf("%d and %d entries later, want one of each", a, b)
	}
}

// TestLeaderKeepsUpWithTheClock: the leader's work comes due by the clock,
// whatever passes between two of its looks at it: while it looks, and before
// its first look.
func TestLeaderKeepsUpWithTheClock(t *testing.T) {
	for _, tt := range []struct {
		name string
		// pass lets the audit interval pass, and calls lead to start the
		// leader's work.
		pass func(t *testing.T, clk *clocktest.Held, lead func())
	}{
		{"while it looks", func(t *testing.T, clk *clocktest.Held, lead func()) {
			t.Helper()
			lead()
			ctx, cancel := context.WithTimeout(t.Context(), waitBound)
			defer cancel()
			for i := range time.Duration(2) {
				if err := clk.BlockUntilDue(ctx, testStart().Add((i+1)*tickInterval)); err != nil {
					t.Fatalf("the leader does not look at the clock: %v", err)
				}
				if i == 1 {
					clk.Hold(1, auditInterval)
				}
				clk.Advance(tickInterval)
			}
		}},
		{"before it looks", func(_ *testing.T, clk *clocktest.Held, lead func()) {
			clk.Advance(auditInterval)
			lead()
		}},
	} {
		t.Run(tt.name, func(t *testing.T) {
			d := deploy(t, options{})
			s := d.leader.s
			clk := &clocktest.Held{Fake: clocktest.New(testStart())}
			tm := must(newTerm(&Service{o: s.o, clk: clk, log: s.log, met: s.met}))(t)
			tm.audits.add(event{Kind: eventAck, Cluster: prod, NodeID: "n"})
			ctx, cancel := context.WithCancel(t.Context())
			done := make(chan struct{})
			t.Cleanup(func() {
				cancel()
				<-done
			})
			tt.pass(t, clk, func() {
				go func() {
					defer close(done)
					tm.lead(ctx)
				}()
			})
			waitFor(t, "the audit entry", func() bool { return len(d.audits(audit.ActionSignatureFailed)) == 1 })
		})
	}
}

// TestSweep: the leader deletes the Enrollment tokens past their hour and
// the Nodes whose last certificate expired thirty days ago, and forgets
// what those reported; every other record stays.
func TestSweep(t *testing.T) {
	d := deploy(t, options{})
	r := d.replicas[0]
	count := func(bucket string) int {
		n := 0
		d.view(func(v controlstore.View) {
			v.Records(bucket, "", func(controlstore.Record) bool { n++; return true })
		})
		return n
	}
	tokens := make([]string, 0, sweepBatch+20)
	d.limits.set(10_000, 10_000)
	for range cap(tokens) {
		tokens = append(tokens, d.mint(prod))
	}
	gone := d.newcomer(prod)
	if _, err := r.redeem(gone, tokens[0]); err != nil {
		t.Fatal(err)
	}
	revokedNode := d.node(prod)
	if _, err := d.leader.s.Revoke(t.Context(), revokedNode.id.NodeID, auditRevoked); err != nil {
		t.Fatal(err)
	}
	d.clk.Advance(sweepInterval)
	fresh := d.mint(prod)
	for at := d.clk.Now().Add(TokenLifetime - sweepInterval); d.clk.Now().Before(at); {
		d.clk.Advance(sweepInterval)
	}
	// The leader looks at the time once a second.
	waitFor(t, "the expired tokens to go", func() bool {
		d.clk.Advance(tickInterval)
		return count(fleet.BucketEnrollmentTokens) == 1
	})
	if rec := d.token(fresh); rec.ID == "" {
		t.Error("a token that is still good was deleted")
	}

	expired := d.record(gone.id.NodeID).NotAfter
	if !expired.Equal(d.record(revokedNode.id.NodeID).NotAfter) {
		t.Fatal("the two certificates expire apart")
	}
	d.clk.Set(expired.Add(forgetAfter - pki.NodeLifetime/2))
	kept := d.node(prod)
	kept.open(r).sync()
	waitFor(t, "the leader to know the Node", func() bool { return r.known(kept).Connected })
	for at := expired.Add(forgetAfter - 3*sweepInterval); at.Before(expired.Add(forgetAfter)); at = at.Add(sweepInterval) {
		d.clk.Set(at)
		d.due(at.Add(tickInterval))
	}
	if d.record(gone.id.NodeID).ID == "" || d.record(revokedNode.id.NodeID).ID == "" {
		t.Error("a Node went before thirty days passed since its certificate expired")
	}
	d.clk.Set(expired.Add(forgetAfter + sweepInterval))
	waitFor(t, "the forgotten Nodes to go", func() bool {
		d.clk.Advance(tickInterval)
		return count(fleet.BucketNodes) == 1
	})
	if d.record(kept.id.NodeID).ID == "" {
		t.Error("a Node with a certificate was deleted")
	}
	d.remove(fleet.BucketNodes, kept.id.NodeID)
	for range 2 {
		d.clk.Advance(sweepInterval)
	}
	waitFor(t, "the status of a Node without a record to go", func() bool {
		d.clk.Advance(sweepInterval)
		_, ok := r.s.Node(kept.id.NodeID)
		return !ok
	})
}

// TestCapacity: a Cluster's Nodes with a certificate count against its cap,
// a place taken for a Node whose commit fails is given back, and records
// that change are counted again within a minute, or a second at the cap.
func TestCapacity(t *testing.T) {
	d := deploy(t, options{})
	c := &capacity{store: d.leader.store, clk: d.clk, log: slog.New(slog.DiscardHandler)}
	d.node(prod)
	d.node(other)
	if !c.room(prod, 2) || c.room(prod, 1) {
		t.Error("one Node of two does not leave one place")
	}
	release, ok := c.reserve(prod, 2)
	if !ok || c.room(prod, 2) {
		t.Error("the second place was not taken")
	}
	if _, ok := c.reserve(prod, 2); ok {
		t.Error("a third Node of two")
	}
	release()
	if _, ok := c.reserve(prod, 2); !ok {
		t.Error("a place given back is not free")
	}
	if !c.room(other, 2) {
		t.Error("another Cluster's place was taken")
	}
	// The reserved Node never came: the records decide at the next count.
	d.clk.Advance(capacityFloor)
	if !c.room(prod, 2) {
		t.Error("at the cap the records are not counted again after a second")
	}
	d.node(prod)
	if !c.room(prod, 3) {
		t.Error("two Nodes of three")
	}
	n := d.node(prod)
	if !c.room(prod, 3) {
		t.Error("within a minute only this leader's own additions count")
	}
	d.clk.Advance(capacityAge)
	if c.room(prod, 3) {
		t.Error("three Nodes of three leave a place after a minute")
	}
	rec := d.record(n.id.NodeID)
	rec.RevokedAt = d.clk.Now()
	d.put(fleet.BucketNodes, n.id.NodeID, rec)
	if c.room(prod, 3) {
		t.Error("the records were counted twice within a second")
	}
	d.clk.Advance(capacityFloor)
	if !c.room(prod, 3) {
		t.Error("a revoked Node takes a place")
	}
	// A release after another count changes nothing.
	release, _ = c.reserve(prod, 3)
	d.clk.Advance(capacityAge)
	if !c.room(prod, 3) {
		t.Error("two Nodes of three")
	}
	release()
	if c.room(prod, 2) {
		t.Error("a place was given back twice")
	}
}

// TestNackSeries: what the alert on tampering reads exists at 0 for every
// Cluster from the moment the leader leads, for a Cluster defined later at
// once, and for a deleted one no more; so do the connected Nodes on every
// replica.
func TestNackSeries(t *testing.T) {
	d := deploy(t, options{replicas: 2})
	leader, follower := d.replicas[0], d.replicas[1]
	exists := func(cluster string) bool {
		all := true
		for _, kind := range catalog.NackKinds() {
			v, ok := leader.series(catalog.ControlNacksTotal, cluster, kind, codeDigest)
			all = all && ok && v == 0
		}
		return all
	}
	connected := func(r *replica, cluster string) bool {
		v, ok := r.series(catalog.ControlConnectedNodes, cluster)
		return ok && v == 0
	}
	if !exists(prod) || !exists(other) {
		t.Error("a Cluster lacks its series when the leader leads")
	}
	if _, ok := follower.series(catalog.ControlNacksTotal, prod, nackTransient, codeDigest); ok {
		t.Error("a follower exports the leader's series")
	}
	d.define("staging")
	waitFor(t, "the series of the new Cluster", func() bool {
		return exists("staging") && connected(leader, "staging") && connected(follower, "staging")
	})
	d.remove(fleet.BucketClusters, "staging")
	waitFor(t, "the series of the deleted Cluster to go", func() bool {
		_, nacks := leader.series(catalog.ControlNacksTotal, "staging", nackTransient, codeDigest)
		_, nodes := follower.series(catalog.ControlConnectedNodes, "staging")
		return !nacks && !nodes
	})
	d.lead(follower)
	if v, ok := follower.series(catalog.ControlNacksTotal, prod, nackDeterministic, codeDigest); !ok || v != 0 {
		t.Error("the next leader lacks the series")
	}
}

// TestLeadershipIsNeeded: a replica that does not lead answers every kind of
// request with RZ-CP-004.
func TestLeadershipIsNeeded(t *testing.T) {
	d := deploy(t, options{})
	d.lead(nil)
	for kind, k := range d.replicas[0].s.Status() {
		raw, err := k.Answer(t.Context(), controlstore.PeerIdentity{Role: controlstore.RoleReplica}, []byte("{}"))
		if err != nil || !strings.Contains(string(raw), controlstream.CodeNoLeader) {
			t.Errorf("%s answers %s, %v", kind, raw, err)
		}
	}
	if _, _, err := d.replicas[0].s.Mint(t.Context(), MintRequest{Cluster: prod, Audit: func(enrolltoken.Token) ([]byte, error) { return nil, nil }}); code(err) != controlstream.CodeNoLeader {
		t.Errorf("Mint without leading: %v", err)
	}
}

// TestUnregisteredNackCode: a code this release does not know counts as one
// value, since Nodes choose it, and the Node's status keeps it.
func TestUnregisteredNackCode(t *testing.T) {
	d := deploy(t, options{replicas: 2})
	r := d.replicas[1]
	d.deliver(prod, d.revision(upstream("orders", "v1", 10)))
	unknown := []string{"RZ-CFG-" + "997", "RZ-CFG-" + "998"}
	for _, code := range unknown {
		n := d.node(prod)
		l := n.open(r)
		l.nack(l.take(), code, true)
		waitFor(t, "the leader to know the NACK", func() bool { st := d.leader.known(n); return st.Nack != nil && st.Nack.Code == code })
		if _, ok := d.leader.series(catalog.ControlNacksTotal, prod, nackDeterministic, code); ok {
			t.Errorf("%s has a series of its own", code)
		}
	}
	d.leader.counts(float64(len(unknown)), catalog.ControlNacksTotal, prod, nackDeterministic, aggregate.Unmatched)
}
