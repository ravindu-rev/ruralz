// Copyright 2027 Revington
// SPDX-License-Identifier: Apache-2.0

package controlstore

import (
	"encoding/json"
	"fmt"
	"reflect"
	"strings"
	"testing"
)

// position returns how far the machine of a fixture is.
func (f *fixture) position() Position {
	var p Position
	f.view(func(v View) { p = v.Position() })
	return p
}

// since returns what changed after p, and whether the machine could tell.
func (f *fixture) since(p Position) ([]Change, bool) {
	var out []Change
	var ok bool
	f.view(func(v View) { out, ok = v.ChangesAfter(p) })
	return out, ok
}

// otherHistory returns whether the machine has another history than p.
func (f *fixture) otherHistory(p Position) (lost bool) {
	f.view(func(v View) { lost = v.OtherHistory(p) })
	return lost
}

// partsSince returns the parts that changed after p, which the machine has to
// know.
func (f *fixture) partsSince(p Position) []Part {
	f.t.Helper()
	changes, ok := f.since(p)
	if !ok {
		f.t.Fatalf("the machine at %+v cannot tell what changed since %+v", f.position(), p)
	}
	var out []Part
	for _, c := range changes {
		out = append(out, c.Part)
	}
	return out
}

// putOf puts a small record.
func putOf(bucket, key, value string) Put {
	return Put{Bucket: bucket, Key: key, Value: []byte(value)}
}

// TestEveryOpNamesWhatItChanges holds every op to the parts of the state that
// a relay could see of its change, and the ops that none sees to none.
func TestEveryOpNamesWhatItChanges(t *testing.T) {
	f := newFixtureOf(t, Version{Major: 0, Minor: 3})
	f.openEpoch(5)
	var digests []Digest
	for i := range RevisionsKept + 2 {
		digests = append(digests, f.record(fmt.Sprintf("revision %d", i)))
	}
	f.mustAccept(putOf("nodes", "n1", "x"))
	f.mustAccept(Assign{Assignment: assignment("eu", "prod", digests[50], 5, 1, "a")})
	f.mustAccept(Assign{Assignment: assignment("eu", "prod", digests[51], 5, 2, "b")})
	late := digest("a late Revision")
	for _, tc := range []struct {
		name string
		op   Op
		want []Part
	}{
		{"put", putOf("nodes", "n2", "y"), []Part{{Kind: PartRecord, Scope: "nodes", Key: "n2"}}},
		{"delete", Delete{Bucket: "nodes", Key: "n1"}, []Part{{Kind: PartRecord, Scope: "nodes", Key: "n1"}}},
		{"delete of nothing", Delete{Bucket: "nodes", Key: "n3"}, nil},
		{"requirement", Require{Bucket: "nodes", Key: "n3", Cond: Cond{Absent: true}}, nil},
		{"assign", Assign{Assignment: assignment("eu", "prod", digests[51], 5, 3, "c")}, []Part{{Kind: PartAssignment, Scope: "eu", Seq: 3}}},
		{
			"promote",
			Promote{Promotion: Promotion{Cluster: "eu", PromotedDigest: digests[51], Fence: Fence{Epoch: 5, Seq: 1}, Signed: []byte("p")}},
			[]Part{{Kind: PartPromotion, Scope: "eu"}},
		},
		{"anchor set of the epoch", AcceptAnchorSet{AnchorSet: AnchorSet{Version: 6, Epoch: 5, Signed: []byte("a")}}, []Part{{Kind: PartAnchorSet}}},
		{"Revision", RecordRevision{Revision: RevisionRecord{Environment: "prod", Digest: late}}, []Part{{Kind: PartRevision, Scope: "prod", Digest: late}}},
		{"Revision again", RecordRevision{Revision: RevisionRecord{Environment: "prod", Digest: late}}, nil},
		{"Revision deleted", DeleteRevision{Environment: "prod", Digest: digests[0]}, []Part{{Kind: PartRevision, Scope: "prod", Digest: digests[0]}}},
		{
			"assignments dropped",
			DropAssignments{Cluster: "eu", Below: 3},
			[]Part{{Kind: PartAssignment, Scope: "eu", Seq: 1}, {Kind: PartAssignment, Scope: "eu", Seq: 2}},
		},
		{"audit entry", AppendAudit{Entries: [][]byte{[]byte("e")}}, []Part{{Kind: PartNewestAudit}}},
		{"backup", RecordBackup{Backup: BackupRecord{ID: "b", Index: 1}}, nil},
		{"pending member", AddPending{Member: PendingMember{ServerID: "r9", Address: "r9:8092"}}, []Part{{Kind: PartMembers}}},
		{"another pending member", AddPending{Member: PendingMember{ServerID: "r8", Address: "r8:8092"}}, []Part{{Kind: PartMembers}}},
		{"pending member removed", RemovePending{ServerID: "r9"}, []Part{{Kind: PartMembers}}},
		{"pending member removed again", RemovePending{ServerID: "r9"}, nil},
		{"peer revoked", RevokePeer{ServerID: "r7"}, []Part{{Kind: PartRevoked, Key: "r7"}}},
		{"peer revoked again", RevokePeer{ServerID: "r7"}, nil},
		{"pending member revoked", RevokePeer{ServerID: "r8"}, []Part{{Kind: PartRevoked, Key: "r8"}, {Kind: PartMembers}}},
		{"report", Report{ServerID: "r1", BinaryVersion: "0.3.0"}, nil},
		{"version", AdvanceVersion{From: v02, To: Version{Major: 0, Minor: 3}}, []Part{{Kind: PartVersion}}},
	} {
		at := f.position()
		f.mustAccept(tc.op)
		if got := f.partsSince(at); !reflect.DeepEqual(got, tc.want) {
			t.Errorf("%s changed %+v, want %+v", tc.name, got, tc.want)
		}
	}
	at := f.position()
	f.idx++
	f.m.SetConfiguration(f.idx, []Member{{ServerID: "r1", Address: "r1:8092", Voter: true}})
	if got, want := f.partsSince(at), []Part{{Kind: PartMembers}}; !reflect.DeepEqual(got, want) {
		t.Errorf("a configuration changed %+v, want %+v", got, want)
	}
}

// TestChangesNameEachPartOnce changes one record several times: it is named
// once, with the Cluster that it had at the position asked from.
func TestChangesNameEachPartOnce(t *testing.T) {
	m := NewMachine(v02, ClusterOf(func(bucket string, value []byte) string {
		if bucket != "nodes" {
			return ""
		}
		cluster, _, _ := strings.Cut(string(value), " ")
		return cluster
	}))
	f := &fixture{t: t, m: m, at: t0}
	f.mustAccept(InitVersion{Version: v02})
	f.mustAccept(putOf("nodes", "n1", "eu 1"), putOf("nodes", "n2", "eu 1"), putOf("rollouts", "r", "eu 1"))
	at := f.position()
	f.mustAccept(putOf("nodes", "n1", "eu 2"))
	f.mustAccept(Delete{Bucket: "nodes", Key: "n2"}, putOf("rollouts", "r", "eu 2"))
	f.mustAccept(Delete{Bucket: "nodes", Key: "n1"}, putOf("nodes", "n3", "us 1"))
	middle := f.position()
	f.mustAccept(putOf("nodes", "n1", "us 1"), putOf("nodes", "n3", "us 2"))
	node := func(key, before string) Change {
		return Change{Part: Part{Kind: PartRecord, Scope: "nodes", Key: key}, Before: before}
	}
	got, _ := f.since(at)
	want := []Change{node("n1", "eu"), node("n2", "eu"), {Part: Part{Kind: PartRecord, Scope: "rollouts", Key: "r"}}, node("n3", "")}
	if !reflect.DeepEqual(got, want) {
		t.Errorf("changes = %+v, want %+v", got, want)
	}
	got, _ = f.since(middle)
	if want := []Change{node("n1", ""), node("n3", "us")}; !reflect.DeepEqual(got, want) {
		t.Errorf("later changes = %+v, want %+v", got, want)
	}
	if got, ok := f.since(f.position()); !ok || len(got) != 0 {
		t.Errorf("changes since the newest entry = %+v, %t, want none", got, ok)
	}
}

// TestChangesReach has a machine remember few changes: whoever lacks as many
// gets them, and whoever lacks one more does not. An entry with two changes of
// which one is forgotten is forgotten whole.
func TestChangesReach(t *testing.T) {
	const kept = 10
	for _, tc := range []struct {
		missed int
		want   bool
	}{{kept - 1, true}, {kept, true}, {kept + 1, false}, {3 * kept, false}} {
		f := &fixture{t: t, m: NewMachine(v02, KeepChanges(kept)), at: t0}
		f.mustAccept(InitVersion{Version: v02})
		at := f.position()
		for i := range tc.missed {
			f.mustAccept(putOf("nodes", fmt.Sprintf("n%02d", i), "x"))
		}
		got, ok := f.since(at)
		if ok != tc.want || ok && len(got) != tc.missed {
			t.Errorf("after %d of %d changes the machine tells %d, %t, want %t", tc.missed, kept, len(got), ok, tc.want)
		}
	}
	f := &fixture{t: t, m: NewMachine(v02, KeepChanges(3)), at: t0}
	f.mustAccept(InitVersion{Version: v02})
	before := f.position()
	f.mustAccept(putOf("nodes", "n1", "x"), putOf("nodes", "n2", "x"))
	after := f.position()
	f.mustAccept(putOf("nodes", "n3", "x"), putOf("nodes", "n4", "x"))
	if got, ok := f.since(before); ok {
		t.Errorf("the machine tells %+v of an entry that it forgot half of", got)
	}
	if got, ok := f.since(after); !ok || len(got) != 2 {
		t.Errorf("the machine tells %+v, %t of the last entry, want its two changes", got, ok)
	}
}

// TestPositionFollowsEveryEntry moves the position with an entry that changes
// nothing: a rejected one, and one that no relay sees.
func TestPositionFollowsEveryEntry(t *testing.T) {
	f := newFixture(t)
	first := f.position()
	if first.Index != 1 || first.Entry.IsZero() {
		t.Fatalf("position = %+v, want that of the first entry", first)
	}
	f.mustReject(RejectCondition, Put{Bucket: "nodes", Key: "n1", Cond: Cond{Index: 9}}, AppendAudit{Entries: [][]byte{[]byte("e")}})
	second := f.position()
	if second.Index != 2 || second.Entry == first.Entry {
		t.Errorf("position = %+v after a rejected entry, want the next one", second)
	}
	if got := f.partsSince(first); len(got) != 0 {
		t.Errorf("a rejected entry changed %+v", got)
	}
	f.mustAccept(putOf("nodes", "n1", "x"))
	if got := f.partsSince(second); len(got) != 1 {
		t.Errorf("the entry after a rejected one changed %+v, want one record", got)
	}
}

// TestChangesOfAnotherHistory asks from positions that the machine cannot
// answer for, and for which it knows that the history of them is lost.
func TestChangesOfAnotherHistory(t *testing.T) {
	f := newFixture(t)
	f.mustAccept(putOf("nodes", "n1", "x"))
	at := f.position()
	f.mustAccept(putOf("nodes", "n2", "x"))
	other := at
	other.Entry = digest("another entry at the same index")
	epoch := at
	epoch.Epoch = 7
	unknown := at
	unknown.Entry = Digest{}
	ahead := f.position()
	ahead.Index++
	for name, p := range map[string]Position{"entry": other, "storeEpoch": epoch, "unknown entry": unknown, "index ahead": ahead, "nothing": {}} {
		if got, ok := f.since(p); ok {
			t.Errorf("%s: the machine tells %+v since %+v", name, got, p)
		}
		if lost := f.otherHistory(p); lost != (name == "entry") {
			t.Errorf("%s: another history = %t", name, lost)
		}
	}
	if f.otherHistory(at) {
		t.Error("the machine takes an entry of its own log for another one")
	}
	other.Epoch = 7
	if f.otherHistory(other) {
		t.Error("the machine takes an entry of another storeEpoch for one of its own")
	}
}

// TestChangesForgotten loses the changes where the state changes as a whole: a
// snapshot that is installed, and a new storeEpoch.
func TestChangesForgotten(t *testing.T) {
	t.Run("snapshot", func(t *testing.T) {
		f := newFixture(t)
		f.mustAccept(putOf("nodes", "n1", "x"))
		at := f.position()
		f.m.Restore(f.m.Snapshot())
		if p := f.position(); p.Index != at.Index || !p.Entry.IsZero() {
			t.Errorf("position = %+v after a snapshot, want index %d without its entry", p, at.Index)
		}
		if got, ok := f.since(at); ok {
			t.Errorf("the machine tells %+v from before the snapshot", got)
		}
		f.mustAccept(putOf("nodes", "n2", "x"))
		at = f.position()
		f.mustAccept(putOf("nodes", "n3", "x"))
		if got := f.partsSince(at); len(got) != 1 {
			t.Errorf("changes after the snapshot = %+v, want one", got)
		}
	})
	t.Run("storeEpoch", func(t *testing.T) {
		f := newFixture(t)
		f.openEpoch(5)
		at := f.position()
		f.mustAccept(AcceptAnchorSet{AnchorSet: AnchorSet{Version: 9, Epoch: 9, Signed: []byte("a")}}, putOf("nodes", "n1", "x"))
		p := f.position()
		if p.Epoch != 9 || p.Entry.IsZero() {
			t.Fatalf("position = %+v, want the entry that opened storeEpoch 9", p)
		}
		sameEpoch := at
		sameEpoch.Epoch = 9
		for _, from := range []Position{at, sameEpoch} {
			if got, ok := f.since(from); ok {
				t.Errorf("the machine tells %+v from before the storeEpoch", got)
			}
		}
		f.mustAccept(putOf("nodes", "n2", "x"))
		if got := f.partsSince(p); len(got) != 1 {
			t.Errorf("changes in the storeEpoch = %+v, want one", got)
		}
	})
	t.Run("rejected storeEpoch", func(t *testing.T) {
		f := newFixture(t)
		f.openEpoch(5)
		at := f.position()
		f.mustReject(RejectCondition, AcceptAnchorSet{AnchorSet: AnchorSet{Version: 9, Epoch: 9, Signed: []byte("a")}}, Put{Bucket: "nodes", Key: "n", Cond: Cond{Index: 1}})
		if got := f.partsSince(at); len(got) != 0 {
			t.Errorf("a rejected storeEpoch changed %+v", got)
		}
	})
	t.Run("configuration without an index of its own", func(t *testing.T) {
		f := newFixture(t)
		at := f.position()
		f.m.SetConfiguration(f.idx, []Member{{ServerID: "r1", Address: "r1:8092"}})
		if got, ok := f.since(at); ok {
			t.Errorf("the machine tells %+v, which cannot name the members", got)
		}
	})
}

// TestPositionOfASnapshot asks from the state that a snapshot brought, which has
// no entry to know it by: only the machine that gave the position answers, and
// only as long as that snapshot is the newest.
func TestPositionOfASnapshot(t *testing.T) {
	f := &fixture{t: t, m: NewMachine(v02, KeepChanges(2)), at: t0}
	f.mustAccept(InitVersion{Version: v02})
	f.m.Restore(f.m.Snapshot())
	at := f.position()
	if !at.Entry.IsZero() {
		t.Fatalf("position = %+v after a snapshot, want one without an entry", at)
	}
	if got := f.partsSince(at); len(got) != 0 {
		t.Errorf("changes since the snapshot = %+v, want none yet", got)
	}
	f.mustAccept(putOf("nodes", "n1", "x"))
	if got := f.partsSince(at); len(got) != 1 {
		t.Errorf("changes since the snapshot = %+v, want one", got)
	}
	b, err := json.Marshal(at)
	if err != nil {
		t.Fatal(err)
	}
	var elsewhere Position
	if err := json.Unmarshal(b, &elsewhere); err != nil {
		t.Fatal(err)
	}
	if got, ok := f.since(elsewhere); ok {
		t.Errorf("the machine tells %+v from a position that came from elsewhere", got)
	}
	for i := range 3 {
		f.mustAccept(putOf("nodes", fmt.Sprintf("m%d", i), "x"))
	}
	if got, ok := f.since(at); ok {
		t.Errorf("the machine tells %+v after it forgot the first change", got)
	}
	f.m.Restore(f.m.Snapshot())
	between := f.position()
	f.m.Restore(f.m.Snapshot())
	if got, ok := f.since(between); ok {
		t.Errorf("the machine tells %+v from a snapshot before the newest", got)
	}
}

// TestPositionOrder orders positions by storeEpoch and then by index.
func TestPositionOrder(t *testing.T) {
	for _, tc := range []struct {
		p, q Position
		want bool
	}{
		{Position{Epoch: 1, Index: 5}, Position{Epoch: 1, Index: 6}, true},
		{Position{Epoch: 1, Index: 6}, Position{Epoch: 1, Index: 6}, false},
		{Position{Epoch: 1, Index: 7}, Position{Epoch: 1, Index: 6}, false},
		{Position{Epoch: 1, Index: 9}, Position{Epoch: 2, Index: 1}, true},
		{Position{Epoch: 2, Index: 1}, Position{Epoch: 1, Index: 9}, false},
	} {
		if got := tc.p.Before(tc.q); got != tc.want {
			t.Errorf("%+v before %+v = %t, want %t", tc.p, tc.q, got, tc.want)
		}
	}
}

// TestPositionsOfReplicasAgree applies the same entries on two machines: one
// continues from the position of the other, membership entries included.
func TestPositionsOfReplicasAgree(t *testing.T) {
	a, b := newFixture(t), newFixture(t)
	for _, f := range []*fixture{a, b} {
		f.mustAccept(putOf("nodes", "n1", "x"))
		f.idx++
		f.m.SetConfiguration(f.idx, []Member{{ServerID: "r2", Address: "r2:8092"}, {ServerID: "r1", Address: "r1:8092", Voter: true}})
	}
	if a.position() != b.position() {
		t.Fatalf("positions %+v and %+v of the same entries", a.position(), b.position())
	}
	b.mustAccept(putOf("nodes", "n2", "x"))
	if got := b.partsSince(a.position()); len(got) != 1 {
		t.Errorf("the other machine tells %+v, want one change", got)
	}
}
