// Copyright 2027 Revington
// SPDX-License-Identifier: Apache-2.0

package controlstore

import (
	"encoding/json"
	"errors"
	"reflect"
	"slices"
	"testing"
	"time"
)

// everyPart names every part of a small state.
func everyPart(v View) []Part {
	parts := []Part{{Kind: PartVersion}, {Kind: PartAnchorSet}, {Kind: PartMembers}, {Kind: PartNewestAudit}}
	for _, id := range v.RevokedIDs() {
		parts = append(parts, Part{Kind: PartRevoked, Key: string(id)})
	}
	for bucket := range v.st.buckets {
		v.Records(bucket, "", func(r Record) bool {
			parts = append(parts, Part{Kind: PartRecord, Scope: r.Bucket, Key: r.Key})
			return true
		})
	}
	for _, env := range v.Environments() {
		for _, r := range v.Revisions(env) {
			parts = append(parts, Part{Kind: PartRevision, Scope: env, Digest: r.Digest})
		}
	}
	for _, c := range v.Clusters() {
		for _, a := range v.Assignments(c) {
			parts = append(parts, Part{Kind: PartAssignment, Scope: c, Seq: a.Fence.Seq})
		}
		parts = append(parts, Part{Kind: PartPromotion, Scope: c})
	}
	return parts
}

// itemsOf returns the items of parts, without those that the state never had.
func itemsOf(v View, parts []Part) []Item {
	var out []Item
	for _, p := range parts {
		if it, ok := v.Item(p); ok {
			out = append(out, it)
		}
	}
	return out
}

// fullFixture is a machine that has one of everything.
func fullFixture(t *testing.T) *fixture {
	t.Helper()
	f := newFixture(t)
	f.openEpoch(5)
	rev := f.record("revision 1")
	f.record("revision 2")
	f.mustAccept(Assign{Assignment: assignment("eu", "prod", rev, 5, 1, "one")})
	f.mustAccept(Assign{Assignment: assignment("eu", "prod", rev, 5, 2, "two")})
	f.mustAccept(Promote{Promotion: Promotion{Cluster: "eu", PromotedDigest: rev, Fence: Fence{Epoch: 5, Seq: 1}, Signed: []byte("promoted")}})
	f.mustAccept(Put{Bucket: "deliveries", Key: "eu", Value: []byte("plan"), Refs: []Digest{digest("plan")}}, AppendAudit{Entries: [][]byte{[]byte("e")}})
	f.idx++
	f.m.SetConfiguration(f.idx, []Member{{ServerID: "r1", Address: "r1:8092", Voter: true}})
	f.mustAccept(AddPending{Member: PendingMember{ServerID: "r2", Address: "r2:8092"}}, RevokePeer{ServerID: "r0"})
	return f
}

// mirrorOf returns a mirror that holds the whole state of a fixture.
func mirrorOf(t *testing.T, f *fixture) *Mirror {
	t.Helper()
	m := NewMirror(Known{})
	f.view(func(v View) {
		if _, err := m.Load(v.Position(), append(itemsOf(v, everyPart(v)), Item{Scope: []string{"eu"}}), false); err != nil {
			t.Fatalf("Load: %v", err)
		}
	})
	return m
}

// TestMirrorReadsAsReplica has a mirror of everything answer what the machine
// answers.
func TestMirrorReadsAsReplica(t *testing.T) {
	f := fullFixture(t)
	m := mirrorOf(t, f)
	answers := func(v View) []any {
		version, set := v.Version()
		anchor, _ := v.AnchorSet()
		delivery, _ := v.Record("deliveries", "eu")
		latest, _ := v.LatestAssignment("eu")
		promotion, _ := v.Promotion("eu")
		return []any{
			v.Index(), version, set, anchor, v.Epoch(), v.Clusters(), v.Assignments("eu"), latest, promotion, v.AssignmentFence("eu"), v.PromotionFence("eu"),
			v.Accepted(latest), v.Latest(latest), delivery, v.Environments(), v.Revisions("prod"), v.References(), v.Members(), v.KnowsMembers(), v.NewestAudit(),
			v.Pending(), v.RevokedIDs(), v.Revoked("r0"), v.Revoked("r1"),
		}
	}
	var want, got []any
	f.view(func(v View) { want = answers(v) })
	m.View(func(v View) { got = answers(v) })
	for i := range want {
		if !reflect.DeepEqual(got[i], want[i]) {
			t.Errorf("answer %d of the mirror = %+v, want %+v", i, got[i], want[i])
		}
	}
	if p := m.Position(); p != f.position() {
		t.Errorf("position = %+v, want %+v", p, f.position())
	}
	m.View(func(v View) {
		if _, ok := v.ChangesAfter(m.Position()); ok {
			t.Error("a mirror remembers no changes, and tells some")
		}
	})
}

// TestMirrorFollows gives a mirror what changed, and compares it with the
// machine after each step. The content that is named no longer is returned.
func TestMirrorFollows(t *testing.T) {
	f := fullFixture(t)
	m := mirrorOf(t, f)
	late := digest("late")
	plan, next := digest("plan"), digest("next plan")
	for _, step := range []struct {
		name     string
		ops      []Op
		released []Digest
	}{
		{"records", []Op{putOf("nodes", "n1", "x"), putOf("nodes", "n2", "x")}, nil},
		{"a plan replaced", []Op{Put{Bucket: "deliveries", Key: "eu", Value: []byte("next"), Refs: []Digest{next}}}, []Digest{plan}},
		{"a Revision, and a record gone", []Op{RecordRevision{Revision: RevisionRecord{Environment: "qa", Digest: late, Pinned: []Digest{digest("file")}}}, Delete{Bucket: "nodes", Key: "n1"}}, nil},
		{"an assignment", []Op{Assign{Assignment: assignment("eu", "prod", digest("revision 2"), 5, 3, "three")}, DropAssignments{Cluster: "eu", Below: 3}}, nil},
		{"the plan gone", []Op{Delete{Bucket: "deliveries", Key: "eu"}}, []Digest{next}},
		{"an audit entry", []Op{AppendAudit{Entries: [][]byte{[]byte("e")}}}, nil},
		{"a pending member", []Op{AddPending{Member: PendingMember{ServerID: "r3", Address: "r3:8092"}}}, nil},
		{"no pending member any more", []Op{RemovePending{ServerID: "r3"}, RevokePeer{ServerID: "r2"}}, nil},
	} {
		f.at = f.at.Add(time.Minute)
		f.mustAccept(step.ops...)
		changed := m.Changed()
		var released []Digest
		f.view(func(v View) {
			changes, ok := v.ChangesAfter(m.Position())
			if !ok {
				t.Fatalf("%s: the machine cannot tell the changes", step.name)
			}
			var parts []Part
			for _, c := range changes {
				parts = append(parts, c.Part)
			}
			var err error
			if released, err = m.Apply(v.Position(), itemsOf(v, parts)); err != nil {
				t.Fatalf("%s: Apply: %v", step.name, err)
			}
		})
		if !reflect.DeepEqual(released, step.released) {
			t.Errorf("%s released %v, want %v", step.name, released, step.released)
		}
		select {
		case <-changed:
		default:
			t.Errorf("%s: Changed is still open", step.name)
		}
		if got, want := mirrored(m.View), mirrored(f.view); !reflect.DeepEqual(got, want) {
			t.Errorf("%s: the mirror holds\n%+v\nwant\n%+v", step.name, got, want)
		}
	}
}

// mirrored returns every part that a view has.
func mirrored(view func(func(View))) []Item {
	var out []Item
	view(func(v View) { out = itemsOf(v, everyPart(v)) })
	slices.SortFunc(out, func(a, b Item) int {
		key := func(it Item) string {
			if it.Record != nil {
				return it.Record.Bucket + "/" + it.Record.Key
			}
			return string(it.Revoked)
		}
		return compareStrings(key(a), key(b))
	})
	return out
}

// compareStrings orders two strings.
func compareStrings(a, b string) int {
	switch {
	case a < b:
		return -1
	case a > b:
		return 1
	default:
		return 0
	}
}

// TestMirrorChangesAsAWhole refuses states and changes that it cannot take as
// a whole, and keeps what it has then.
func TestMirrorChangesAsAWhole(t *testing.T) {
	f := fullFixture(t)
	m := mirrorOf(t, f)
	before, at := mirrored(m.View), m.Position()
	good := Item{Record: &Record{Bucket: "nodes", Key: "n9", Value: []byte("x")}}
	bad := Item{Record: &Record{Bucket: "no bucket", Key: "n9"}}
	next := Position{Epoch: 5, Index: at.Index + 1, Entry: digest("next")}
	older := Position{Epoch: 5, Index: at.Index - 1, Entry: digest("older")}
	scope := Item{Scope: []string{"eu"}}
	state := func(epoch uint64) []Item {
		return []Item{scope, good, {AnchorSet: &AnchorSet{Version: epoch, Epoch: epoch, Signed: []byte("a")}}}
	}
	for name, call := range map[string]func() error{
		"a malformed item in a whole state": func() error { _, err := m.Load(next, append(state(5), bad), false); return err },
		"a state that says no Clusters":     func() error { _, err := m.Load(next, state(5)[1:], false); return err },
		"a state of another storeEpoch":     func() error { _, err := m.Load(Position{Epoch: 6, Index: 99}, state(5), false); return err },
		"an older state":                    func() error { _, err := m.Load(older, state(5), false); return err },
		"a state of an earlier storeEpoch":  func() error { _, err := m.Load(Position{Epoch: 4, Index: 99}, state(4), false); return err },
		"the same after a lost history":     func() error { _, err := m.Load(Position{Epoch: 4, Index: 99}, state(4), true); return err },
		"a malformed item in changes":       func() error { _, err := m.Apply(next, []Item{good, bad}); return err },
		"changes of another storeEpoch":     func() error { _, err := m.Apply(Position{Epoch: 6, Index: 99}, []Item{good}); return err },
		"an anchor set of another storeEpoch": func() error {
			_, err := m.Apply(next, []Item{good, {AnchorSet: &AnchorSet{Version: 9, Epoch: 9, Signed: []byte("a")}}})
			return err
		},
		"changes that go back":           func() error { _, err := m.Apply(Position{Epoch: 5, Index: at.Index - 1}, []Item{good}); return err },
		"changes that name the Clusters": func() error { _, err := m.Apply(next, []Item{scope, good}); return err },
	} {
		if err := call(); !errors.Is(err, ErrInvalid) {
			t.Errorf("%s: %v, want ErrInvalid", name, err)
		}
		if got := mirrored(m.View); !reflect.DeepEqual(got, before) || m.Position() != at {
			t.Errorf("%s changed the mirror", name)
		}
	}
}

// TestMirrorTakesAnOlderState: once the deployment lost the history of the state
// that there is, an older one of its storeEpoch takes the place of that.
func TestMirrorTakesAnOlderState(t *testing.T) {
	m := mirrorOf(t, fullFixture(t))
	older := Position{Epoch: 5, Index: m.Position().Index - 1, Entry: digest("older")}
	state := []Item{{Scope: []string{"us"}}, {AnchorSet: &AnchorSet{Version: 5, Epoch: 5, Signed: []byte("a")}}}
	if _, err := m.Load(older, state, true); err != nil {
		t.Fatalf("Load: %v", err)
	}
	if got := mirrored(m.View); m.Position() != older || len(got) != 1 {
		t.Errorf("the mirror is at %+v with %+v, want the older state alone", m.Position(), got)
	}
}

// TestMirrorTakesAnotherState replaces everything: what only the old state had
// is gone, its content too.
func TestMirrorTakesAnotherState(t *testing.T) {
	f := fullFixture(t)
	m := mirrorOf(t, f)
	kept := digest("revision 2")
	released, err := m.Load(Position{Epoch: 8, Index: 3}, []Item{
		{Scope: []string{"us", "ap"}},
		{AnchorSet: &AnchorSet{Version: 8, Epoch: 8, Signed: []byte("a")}},
		{Revision: &RevisionRecord{Environment: "qa", Digest: kept}},
	}, false)
	if err != nil {
		t.Fatalf("Load: %v", err)
	}
	want := []Digest{digest("plan"), digest("revision 1")}
	slices.SortFunc(want, func(a, b Digest) int { return slices.Compare(a[:], b[:]) })
	if !reflect.DeepEqual(released, want) {
		t.Errorf("released %v, want %v", released, want)
	}
	m.View(func(v View) {
		if v.Index() != 3 || v.Epoch() != 8 || len(v.Clusters()) != 0 || v.KnowsMembers() || v.RevokedIDs() != nil || !reflect.DeepEqual(v.References(), []Digest{kept}) {
			t.Errorf("the mirror still holds something of the old state: index %d, storeEpoch %d, Clusters %v, revoked %v, content %v", v.Index(), v.Epoch(), v.Clusters(), v.RevokedIDs(), v.References())
		}
	})
}

// TestMirrorBeginsWithWhatIsKnown: what a mirror knew last says to the next one
// which replicas there are and were, and how old a state may be, until the first
// one is there, and nothing of a Cluster.
func TestMirrorBeginsWithWhatIsKnown(t *testing.T) {
	f := fullFixture(t)
	known := mirrorOf(t, f).Known()
	want := Known{
		Position: f.position(), Members: []Member{{ServerID: "r1", Address: "r1:8092", Voter: true}},
		Pending: []PendingMember{{ServerID: "r2", Address: "r2:8092", At: t0}}, Revoked: []ServerID{"r0"},
	}
	if !reflect.DeepEqual(known, want) {
		t.Fatalf("Known() = %+v, want %+v", known, want)
	}
	m := NewMirror(known)
	if got := m.Known(); !reflect.DeepEqual(got, known) {
		t.Errorf("the next mirror knows %+v, want %+v", got, known)
	}
	if got := m.Position(); got != known.Position {
		t.Errorf("Position() = %+v, want the known one", got)
	}
	m.View(func(v View) {
		if !v.Revoked("r0") || v.Revoked("r1") || !v.IsMember("r1") || !v.KnowsMembers() || len(v.Pending()) != 1 || v.Covers("eu") || v.Epoch() != 0 {
			t.Errorf("without a state the mirror has revoked %v, members %v, pending %v, storeEpoch %d", v.RevokedIDs(), v.Members(), v.Pending(), v.Epoch())
		}
	})
	p := known.Position
	state := func(epoch uint64) []Item {
		return []Item{{Scope: []string{"eu"}}, {AnchorSet: &AnchorSet{Version: epoch, Epoch: epoch, Signed: []byte("a")}}}
	}
	for name, call := range map[string]func() error{
		"an older state": func() error {
			_, err := m.Load(Position{Epoch: p.Epoch, Index: p.Index - 1}, state(p.Epoch), false)
			return err
		},
		"a state of an earlier storeEpoch": func() error {
			_, err := m.Load(Position{Epoch: p.Epoch - 1, Index: 99}, state(p.Epoch-1), true)
			return err
		},
		"changes of a state that is gone": func() error { _, err := m.Apply(Position{Epoch: p.Epoch, Index: p.Index + 1}, nil); return err },
	} {
		if err := call(); !errors.Is(err, ErrInvalid) || !reflect.DeepEqual(m.Known(), known) {
			t.Errorf("%s: %v, want ErrInvalid and nothing changed", name, err)
		}
	}
	// A state takes the place of all that was known.
	if _, err := m.Load(Position{Epoch: p.Epoch, Index: p.Index + 1}, state(p.Epoch), false); err != nil {
		t.Fatal(err)
	}
	if got := m.Known(); got.Members != nil || got.Pending != nil || got.Revoked != nil || got.Position.Index != p.Index+1 {
		t.Errorf("with a state the mirror still knows %+v", got)
	}
}

// TestGenerationOfAMirror: each whole state has a number of its own, also one at
// the index of the last, so that whoever keeps what it read can tell them apart.
// A change is none, and a replica has one state for ever.
func TestGenerationOfAMirror(t *testing.T) {
	f := fullFixture(t)
	generation := func(m *Mirror) (out uint64) {
		m.View(func(v View) { out = v.Generation() })
		return out
	}
	m := NewMirror(Known{})
	if got := generation(m); got != 0 {
		t.Errorf("before a state the generation is %d, want 0", got)
	}
	f.view(func(v View) {
		if got := v.Generation(); got != 0 {
			t.Errorf("the generation of a replica is %d, want 0", got)
		}
		for want := uint64(1); want <= 2; want++ {
			if _, err := m.Load(v.Position(), append(itemsOf(v, everyPart(v)), Item{Scope: []string{"eu"}}), false); err != nil {
				t.Fatal(err)
			}
			if got := generation(m); got != want {
				t.Errorf("after %d whole states of one index the generation is %d", want, got)
			}
		}
	})
	f.mustAccept(Put{Bucket: "deliveries", Key: "eu", Value: []byte("plan 2"), Refs: []Digest{digest("plan")}})
	f.view(func(v View) {
		if _, err := m.Apply(v.Position(), itemsOf(v, []Part{{Kind: PartRecord, Scope: "deliveries", Key: "eu"}})); err != nil {
			t.Fatal(err)
		}
	})
	if got := generation(m); got != 2 {
		t.Errorf("after a change the generation is %d, want still 2", got)
	}
}

// TestMirrorCovers: a mirror says of which Clusters its state is, none before the
// first one, and a replica's state is of all.
func TestMirrorCovers(t *testing.T) {
	covered := func(view func(func(View))) []string {
		var out []string
		view(func(v View) {
			for _, c := range []string{"ap", "eu", "us"} {
				if v.Covers(c) {
					out = append(out, c)
				}
			}
		})
		return out
	}
	m := NewMirror(Known{})
	if got := covered(m.View); got != nil {
		t.Errorf("an empty mirror covers %v", got)
	}
	f := newFixture(t)
	if got := covered(f.m.View); len(got) != 3 {
		t.Errorf("a replica covers %v alone", got)
	}
	for _, scope := range [][]string{{"eu", "us"}, {"ap"}, {}, {"us"}} {
		// As a relay gets it, which has to tell no Cluster from none said.
		raw, err := json.Marshal(Item{Scope: scope})
		if err != nil {
			t.Fatal(err)
		}
		var it Item
		if err := json.Unmarshal(raw, &it); err != nil {
			t.Fatal(err)
		}
		if _, err := m.Load(Position{Index: m.Position().Index + 1}, []Item{it}, false); err != nil {
			t.Fatal(err)
		}
		if got := covered(m.View); !slices.Equal(got, scope) {
			t.Errorf("the mirror covers %v, want %v", got, scope)
		}
	}
}

// TestItemIsOnePart refuses an item of nothing, of two parts, and of a part
// that cannot be read.
func TestItemIsOnePart(t *testing.T) {
	version := v02
	d := digest("x")
	for name, it := range map[string]Item{
		"nothing":                          {},
		"two parts":                        {Version: &version, NewestAudit: t0},
		"the Clusters beside a part":       {Scope: []string{"eu"}, Version: &version},
		"no Cluster beside a part":         {Scope: []string{}, Version: &version},
		"an anchor set without signature":  {AnchorSet: &AnchorSet{Version: 1, Epoch: 1}},
		"a record without a key":           {Record: &Record{Bucket: "nodes"}},
		"a Revision without Environment":   {Revision: &RevisionRecord{Digest: d}},
		"an assignment without a sequence": {Assignment: &Assignment{Cluster: "eu", Digest: d, Signed: []byte("a")}},
		"a promotion without a digest":     {Promotion: &Promotion{Cluster: "eu", Fence: Fence{Seq: 1}, Signed: []byte("a")}},
		"a version that is gone":           {Gone: &Part{Kind: PartVersion}},
		"pending members alone":            {Pending: []PendingMember{{ServerID: "r2", Address: "r2:8092"}}},
		"pending members beside a part":    {Pending: []PendingMember{{ServerID: "r2", Address: "r2:8092"}}, Version: &version},
		"a revoked ID that is none":        {Revoked: "no ID"},
		"two parts with a revoked ID":      {Revoked: "r0", Version: &version},
		"a part of an unknown kind":        {Gone: &Part{Kind: "quorum"}},
	} {
		if err := it.Validate(); !errors.Is(err, ErrInvalid) {
			t.Errorf("%s: %v, want ErrInvalid", name, err)
		}
	}
}
