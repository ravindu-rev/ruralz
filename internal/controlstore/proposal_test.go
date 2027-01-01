// Copyright 2027 Revington
// SPDX-License-Identifier: Apache-2.0

package controlstore

import (
	"errors"
	"testing"
)

// TestPrepareChecksReferences: an entry names only content that is in its
// proposal as the kind the op needs, or that committed state references, so
// no entry commits whose content no replica holds.
func TestPrepareChecksReferences(t *testing.T) {
	f := newFixture(t)
	held := Object{Kind: KindPlan, Format: "plan.v1", Data: []byte("held")}
	f.mustAccept(Put{Bucket: "rollouts", Key: "a", Refs: []Digest{held.Digest()}})
	rev := Object{Kind: KindRevision, Format: "test.v1", Data: []byte("rev")}
	pinned := Object{Kind: KindPinned, Format: "test.v1", Data: []byte("rev")}
	record := RecordRevision{Revision: RevisionRecord{Environment: "prod", Digest: rev.Digest()}}
	for _, tc := range []struct {
		name string
		p    Proposal
		ok   bool
	}{
		{"content in the proposal", Proposal{Content: []Object{rev}, Ops: []Op{record}}, true},
		{"content referenced before", Proposal{Ops: []Op{Put{Bucket: "rollouts", Key: "b", Refs: []Digest{held.Digest()}}}}, true},
		{"content nowhere", Proposal{Ops: []Op{record}}, false},
		{"content of another kind", Proposal{Content: []Object{{Kind: KindDiff, Format: "test.v1", Data: rev.Data}}, Ops: []Op{record}}, false},
		{"a Revision and a pinned file of the same bytes", Proposal{Content: []Object{rev, pinned}, Ops: []Op{record}}, true},
		{"a malformed object", Proposal{Content: []Object{{Kind: KindRevision, Data: rev.Data}}, Ops: []Op{record}}, false},
		{"no op", Proposal{Content: []Object{rev}}, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			data, err := f.m.Prepare(tc.p, t0)
			if tc.ok != (err == nil) || !tc.ok && !errors.Is(err, ErrInvalid) {
				t.Fatalf("Prepare = %v, want ok %t", err, tc.ok)
			}
			if !tc.ok {
				return
			}
			cmd, err := DecodeCommand(data)
			if err != nil || cmd.Version != v02 || !cmd.At.Equal(t0) || len(cmd.Ops) != len(tc.p.Ops) {
				t.Errorf("the entry is %+v, %v", cmd, err)
			}
		})
	}
}

// TestPrepareNeedsAVersion: before the Control Store version is set, only
// the entry that sets it is proposed.
func TestPrepareNeedsAVersion(t *testing.T) {
	m := NewMachine(v02)
	put := Put{Bucket: "users", Key: "alice"}
	for _, ops := range [][]Op{{put}, {InitVersion{Version: v02}, put}} {
		if _, err := m.Prepare(Proposal{Ops: ops}, t0); CodeOf(err) != CodeNoLeader {
			t.Errorf("Prepare of %d ops before the version is set = %v, want %s", len(ops), err, CodeNoLeader)
		}
	}
	data, err := m.Prepare(Proposal{Ops: []Op{InitVersion{Version: v02}}}, t0)
	if err != nil {
		t.Fatal(err)
	}
	if cmd, err := DecodeCommand(data); err != nil || cmd.Version != v02 {
		t.Errorf("the first entry is in version %v, %v, want %v", cmd.Version, err, v02)
	}
}

// TestCheckClientOps: callers propose no op that the store proposes itself
// after checks of its own.
func TestCheckClientOps(t *testing.T) {
	if err := (Proposal{Ops: []Op{Put{Bucket: "users", Key: "a"}, AppendAudit{}}}).CheckClientOps(); err != nil {
		t.Errorf("CheckClientOps = %v", err)
	}
	for _, op := range []Op{nil, AdvanceVersion{}, RevokePeer{}, SealAudit{}, PruneAudit{}, DeleteRevision{}, Report{}, InitVersion{}} {
		if err := (Proposal{Ops: []Op{Put{Bucket: "users", Key: "a"}, op}}).CheckClientOps(); !errors.Is(err, ErrInvalid) {
			t.Errorf("CheckClientOps with a %T = %v, want ErrInvalid", op, err)
		}
	}
}

// TestOutcome: a proposer learns what the Machine made of its committed
// entry.
func TestOutcome(t *testing.T) {
	rej := &Rejection{Reason: RejectFence}
	if res, err := Outcome(Result{Index: 7, Rejected: rej}, nil); !errors.Is(err, ErrRejected) || !errors.Is(err, error(rej)) || res.Rejected != rej {
		t.Errorf("Outcome of a rejected entry = %+v, %v", res, err)
	}
	halt := &HaltError{Reason: HaltEntry}
	if _, err := Outcome(Result{}, halt); !errors.Is(err, ErrHalted) || !errors.Is(err, error(halt)) {
		t.Errorf("Outcome of an entry that halted = %v", err)
	}
	if res, err := Outcome(Result{Index: 7}, nil); err != nil || res.Index != 7 {
		t.Errorf("Outcome of an accepted entry = %+v, %v", res, err)
	}
}

// TestRefusesPeer: a revoked replica is refused, and so is a stranger once
// the membership is known; a pending member is not. A relay is refused unless
// it is on record, before the membership is known too, and a server ID opens
// nothing in the other role.
func TestRefusesPeer(t *testing.T) {
	f := newFixture(t)
	as := func(role Role, id ServerID) bool {
		var err error
		f.view(func(v View) { err = v.RefusesPeer(PeerIdentity{Role: role, ServerID: id}) })
		return err != nil
	}
	refused := func(id ServerID) bool { return as(RoleReplica, id) }
	if !as(RoleRelay, "relay-eu") {
		t.Error("a relay that nobody recorded is admitted")
	}
	if refused("r1") {
		t.Error("a peer is refused before the membership is known")
	}
	f.idx++
	f.m.SetConfiguration(f.idx, []Member{{ServerID: "r1", Address: "a:1", Voter: true}, {ServerID: "r2", Address: "b:1", Voter: true}})
	f.mustAccept(AddPending{Member: PendingMember{ServerID: "r3", Address: "c:1"}})
	f.idx++
	f.m.SetConfiguration(f.idx, []Member{{ServerID: "r1", Address: "a:1", Voter: true}})
	f.mustAccept(RevokePeer{ServerID: "r2"})
	record, err := Relay{ServerID: "relay-eu", Address: "relay.eu:8091", Clusters: []string{"edge-eu"}}.Record()
	if err != nil {
		t.Fatal(err)
	}
	f.mustAccept(record)
	for id, want := range map[ServerID]bool{"r1": false, "r2": true, "r3": false, "r4": true, "relay-eu": true} {
		if got := refused(id); got != want {
			t.Errorf("RefusesPeer of replica %s refuses: %t, want %t", id, got, want)
		}
	}
	for id, want := range map[ServerID]bool{"relay-eu": false, "r1": true, "r3": true} {
		if got := as(RoleRelay, id); got != want {
			t.Errorf("RefusesPeer of relay %s refuses: %t, want %t", id, got, want)
		}
	}
	f.mustAccept(Delete{Bucket: BucketRelays, Key: "relay-eu"})
	if !as(RoleRelay, "relay-eu") {
		t.Error("a relay that was removed is admitted")
	}
}
