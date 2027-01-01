// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package builder

import (
	"fmt"
	"maps"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/ravindu-rev/ruralz/internal/control/fleet"
	"github.com/ravindu-rev/ruralz/internal/controlstore"
	"github.com/ravindu-rev/ruralz/internal/signed"
	"github.com/ravindu-rev/ruralz/internal/ulid"
	"github.com/ravindu-rev/ruralz/pkg/config/v1alpha1"
)

// record commits a Revision of an Environment whose content is text, with a
// signature, past the builder.
func (r *rig) recordText(t *testing.T, environment, text string) controlstore.Digest {
	t.Helper()
	o := controlstore.Object{Kind: controlstore.KindRevision, Format: "ruralz.canonical.v1", Data: []byte(text)}
	put, err := fleet.Put(fleet.BucketRevisionSignatures, fleet.Key(environment, o.Digest().String()), signed.Envelope{KeyID: "old"}, controlstore.Cond{})
	if err != nil {
		t.Fatal(err)
	}
	r.propose(t, controlstore.Proposal{Content: []controlstore.Object{o}, Ops: []controlstore.Op{
		controlstore.RecordRevision{Revision: controlstore.RevisionRecord{Environment: environment, Digest: o.Digest(), RecordedAt: r.clk.Now()}}, put,
	}})
	return o.Digest()
}

func (r *rig) propose(t *testing.T, p controlstore.Proposal) {
	t.Helper()
	if _, err := r.store.Propose(t.Context(), p); err != nil {
		t.Fatal(err)
	}
}

// put commits a record.
func (r *rig) put(t *testing.T, bucket, key string, rec any) {
	t.Helper()
	op, err := fleet.Put(bucket, key, rec, controlstore.Cond{})
	if err != nil {
		t.Fatal(err)
	}
	r.propose(t, controlstore.Proposal{Ops: []controlstore.Op{op}})
}

// liveFake reports Nodes.
type liveFake struct {
	fleet.Live
	nodes  []fleet.NodeStatus
	steady time.Time
	// moved is when the streams of one Cluster alone were disturbed.
	moved map[string]time.Time
}

func (l *liveFake) Nodes(string) []fleet.NodeStatus { return l.nodes }

func (l *liveFake) Steady(cluster string) time.Time {
	if at := l.moved[cluster]; at.After(l.steady) {
		return at
	}
	return l.steady
}

// TestPruneRevisions deletes the Revisions beyond the latest 50 that no Node
// reports, no rollback may name and no promotion, Rollout or build holds,
// with their signatures, and only once every Node had time to report.
func TestPruneRevisions(t *testing.T) {
	live := &liveFake{steady: testTime().Add(-reconnectGrace + time.Second)}
	r := newRig(t, func(_ *rig, o *Options) { o.Live = live })
	r.put(t, fleet.BucketClusters, "eu", fleet.Cluster{Name: "eu", Spec: v1alpha1.ClusterSpec{Environment: "prod"}})
	var all []controlstore.Digest
	for i := range controlstore.RevisionsKept + 12 {
		all = append(all, r.recordText(t, "prod", fmt.Sprint("revision ", i)))
	}
	live.nodes = []fleet.NodeStatus{{NodeID: "n1", ActiveDigest: all[0], LKGDigest: all[1]}}
	rollout := func(id string, state fleet.RolloutState, d, previous controlstore.Digest) {
		r.put(t, fleet.BucketRollouts, fleet.Key("eu", id), fleet.Rollout{ID: id, Cluster: "eu", Environment: "prod", Digest: d, Previous: previous, State: state})
	}
	rollout("1", fleet.RolloutComplete, all[2], controlstore.Digest{})
	rollout("2", fleet.RolloutFailed, all[3], all[2])
	rollout("3", fleet.RolloutPaused, all[4], all[5])
	promotion := func(id string, state fleet.PromotionState, d controlstore.Digest) {
		r.put(t, fleet.BucketPromotions, id, fleet.Promotion{ID: id, Kind: fleet.PromotionRevision, Environment: "prod", Digest: d, State: state})
	}
	promotion("1", fleet.PromotionStopped, all[6])
	promotion("2", fleet.PromotionAwaitingApproval, all[7])
	promotion("3", fleet.PromotionStopped, all[8])
	r.put(t, fleet.BucketBuilds, fleet.Key("prod", ulid.ULID{1}.String()), fleet.Build{ID: ulid.ULID{1}.String(), Environment: "prod", Source: commit("c"), Digest: all[9]})

	left := func() []int {
		var out []int
		r.see(t, func(v controlstore.View) error {
			for i, d := range all {
				if _, ok := v.Revision("prod", d); ok {
					out = append(out, i)
				}
			}
			return nil
		})
		return out
	}
	if err := r.Prune(t.Context()); err != nil || len(left()) != len(all) {
		t.Errorf("Prune before the Nodes had time to reconnect = %v, %d Revisions left of %d", err, len(left()), len(all))
	}
	r.clk.Advance(time.Second)
	if err := r.Prune(t.Context()); err != nil {
		t.Fatal(err)
	}
	// 3 failed in a Rollout and 6 stopped before a newer promotion; 10 and
	// 11 nothing names.
	got := left()
	if want := []int{0, 1, 2, 4, 5, 7, 8, 9}; len(got) != controlstore.RevisionsKept+len(want) || !slices.Equal(got[:len(want)], want) {
		t.Errorf("the old Revisions left are %v, want %v and the newest %d", got, want, controlstore.RevisionsKept)
	}
	r.see(t, func(v controlstore.View) error {
		for i, d := range all {
			_, signature := v.Record(fleet.BucketRevisionSignatures, fleet.Key("prod", d.String()))
			if signature != slices.Contains(got, i) {
				t.Errorf("Revision %d: its signature is kept: %t", i, signature)
			}
		}
		return nil
	})
	if r.store.HasContent(all[10]) || !r.store.HasContent(all[9]) {
		t.Error("the content of a deleted Revision stays, or that of a kept one is gone")
	}
}

// TestPruneOfADisturbedCluster keeps every Revision that a Node of a Cluster may
// run whose regional relay was lost, also one of the Environment that the Cluster
// was of when the Node enrolled, and deletes the old ones of every other
// Environment meanwhile.
func TestPruneOfADisturbedCluster(t *testing.T) {
	live := &liveFake{moved: map[string]time.Time{"us": testTime()}}
	r := newRig(t, func(_ *rig, o *Options) { o.Live = live })
	r.put(t, fleet.BucketClusters, "eu", fleet.Cluster{Name: "eu", Spec: v1alpha1.ClusterSpec{Environment: "prod"}})
	r.put(t, fleet.BucketClusters, "us", fleet.Cluster{Name: "us", Spec: v1alpha1.ClusterSpec{Environment: "stage"}})
	r.put(t, fleet.BucketNodes, "n1", fleet.Node{ID: "n1", Cluster: "us", Environment: "qa"})
	r.put(t, fleet.BucketNodes, "n2", fleet.Node{ID: "n2", Cluster: "eu", Environment: "prod"})
	environments := []string{"prod", "qa", "stage"}
	for _, environment := range environments {
		for i := range controlstore.RevisionsKept + 2 {
			r.recordText(t, environment, fmt.Sprint(environment, " revision ", i))
		}
	}
	left := func() map[string]int {
		out := map[string]int{}
		r.see(t, func(v controlstore.View) error {
			for _, environment := range environments {
				out[environment] = len(v.Revisions(environment)) - controlstore.RevisionsKept
			}
			return nil
		})
		return out
	}
	for _, step := range []struct {
		after time.Duration
		want  map[string]int
	}{
		{after: 0, want: map[string]int{"prod": 0, "qa": 2, "stage": 2}},
		{after: reconnectGrace, want: map[string]int{"prod": 0, "qa": 0, "stage": 0}},
	} {
		r.clk.Advance(step.after)
		if err := r.Prune(t.Context()); err != nil {
			t.Fatal(err)
		}
		if got := left(); !maps.Equal(got, step.want) {
			t.Errorf("%s after the relay was lost, %v Revisions are left beyond the latest %d, want %v", step.after, got, controlstore.RevisionsKept, step.want)
		}
	}
}

// TestPruneBuilds keeps the newest builds of each Environment, and past
// them what each kind of source last gave.
func TestPruneBuilds(t *testing.T) {
	r := newRig(t)
	made := func(environment string, n int, s fleet.Source, d controlstore.Digest) {
		id := ulid.ULID{0, 0, 0, 0, byte(n >> 8), byte(n)}.String() //nolint:gosec // G115: the two low bytes of a small number.
		r.put(t, fleet.BucketBuilds, fleet.Key(environment, id), fleet.Build{ID: id, Environment: environment, Source: s, Digest: d})
	}
	good := controlstore.Sum([]byte("good"))
	push := fleet.Source{Kind: fleet.SourcePush, Name: "user alice"}
	made("prod", 1, commit("a"), good)
	made("prod", 2, commit("b"), good) // the newest commit that built.
	made("prod", 3, commit("c"), controlstore.Digest{})
	made("prod", 4, commit("d"), controlstore.Digest{}) // the newest commit.
	for i := range fleet.BuildsKept + 3 {
		made("prod", 5+i, push, good)
	}
	made("staging", 1, commit("a"), good)
	if err := r.Prune(t.Context()); err != nil {
		t.Fatal(err)
	}
	got := r.builds(t, "prod")
	if len(got) != fleet.BuildsKept+2 || got[fleet.BuildsKept].Source.Ref != "d" || got[fleet.BuildsKept+1].Source.Ref != "b" {
		t.Errorf("%d builds left, the last ones %+v", len(got), got[len(got)-3:])
	}
	if n := len(r.builds(t, "staging")); n != 1 {
		t.Errorf("%d builds left of staging, want one", n)
	}
	n := r.store.Proposals
	if err := r.Prune(t.Context()); err != nil || r.store.Proposals != n {
		t.Errorf("pruning again took %d entries, %v", r.store.Proposals-n, err)
	}
}

// TestPruneKeepsWhatPromotes keeps the build and the Revision that an
// Environment with promotion.from made of a change until the Environments
// before it are done with the change, wherever each of them reads it and
// however many newer builds follow, and no other old ones.
func TestPruneKeepsWhatPromotes(t *testing.T) {
	const newer = fleet.BuildsKept + 5
	type promotion struct {
		environment, change string
		state               fleet.PromotionState
	}
	// dev, then staging, then prod: each builds every change twice. Of the
	// old ones an Environment keeps a build with its Revision, named by the
	// change, or the Revision alone.
	for _, tt := range []struct {
		name       string
		promotions []promotion
		dev        []string
		staging    []string
		prod       []string
	}{
		{"nothing promotes", nil, nil, nil, nil},
		{
			"the change bakes in the Environment before",
			[]promotion{{"staging", "c1", fleet.PromotionRunning}},
			nil,
			[]string{"rev c1"},
			[]string{"c1"},
		},
		{
			"the change bakes two Environments before",
			[]promotion{{"dev", "c1", fleet.PromotionRunning}},
			[]string{"rev c1"},
			[]string{"c1"},
			[]string{"c1"},
		},
		{
			"each Environment has another change",
			[]promotion{{"dev", "c3", fleet.PromotionAwaitingApproval}, {"staging", "c2", fleet.PromotionQueued}, {"prod", "c1", fleet.PromotionRunning}},
			[]string{"rev c3"},
			[]string{"rev c2", "c3"},
			[]string{"rev c1", "c2", "c3"},
		},
		{
			"a stopped one that may be retried",
			[]promotion{{"staging", "c1", fleet.PromotionStopped}},
			nil,
			[]string{"rev c1"},
			[]string{"c1"},
		},
		{
			"a stopped one before others that never started",
			[]promotion{{"staging", "c1", fleet.PromotionStopped}, {"staging", "c2", fleet.PromotionReplaced}, {"staging", "c3", fleet.PromotionRejected}, {"staging", "c4", fleet.PromotionQueued}},
			nil,
			[]string{"rev c1", "rev c4"},
			[]string{"c1", "c4"},
		},
		{
			"a stopped one that a newer change followed",
			[]promotion{{"staging", "c1", fleet.PromotionStopped}, {"staging", "c2", fleet.PromotionRunning}},
			nil,
			[]string{"rev c2"},
			[]string{"c2"},
		},
		{
			"a change completed last, not promoted further yet",
			[]promotion{{"dev", "c1", fleet.PromotionComplete}},
			[]string{"rev c1"},
			[]string{"c1"},
			[]string{"c1"},
		},
		{
			"a newer change completed",
			[]promotion{{"dev", "c1", fleet.PromotionComplete}, {"staging", "c1", fleet.PromotionComplete}, {"dev", "c2", fleet.PromotionComplete}, {"staging", "c2", fleet.PromotionComplete}},
			[]string{"rev c2"},
			[]string{"c2"},
			[]string{"c2"},
		},
	} {
		t.Run(tt.name, func(t *testing.T) {
			r := newRig(t)
			from := map[string]string{"dev": "", "staging": "dev", "prod": "staging"}
			digests := map[string]controlstore.Digest{}
			for environment, before := range from {
				e := fleet.Environment{Name: environment}
				if before != "" {
					e.Spec.Promotion = &v1alpha1.Promotion{From: before}
				}
				r.put(t, fleet.BucketEnvironments, environment, e)
				for i := range newer {
					change := fmt.Sprint("c", i)
					source := commit(change)
					source.Name = "https://git.example/" + environment
					d := r.recordText(t, environment, environment+" "+change)
					digests[environment+" "+change] = d
					// The first build of each change is of older variables.
					for n := range 2 {
						id := ulid.ULID{0, 0, 0, 0, byte(i), byte(n)}.String()
						r.put(t, fleet.BucketBuilds, fleet.Key(environment, id), fleet.Build{ID: id, Environment: environment, Source: source, Digest: d, Inputs: controlstore.Sum([]byte{byte(n)})})
					}
				}
			}
			for i, p := range tt.promotions {
				id := ulid.ULID{byte(i + 1)}.String()
				r.put(t, fleet.BucketPromotions, id, fleet.Promotion{
					ID: id, Kind: fleet.PromotionRevision, Environment: p.environment, Source: commit(p.change), Digest: digests[p.environment+" "+p.change], State: p.state,
				})
			}
			if err := r.Prune(t.Context()); err != nil {
				t.Fatal(err)
			}
			for environment, want := range map[string][]string{"dev": tt.dev, "staging": tt.staging, "prod": tt.prod} {
				// The builds past the newest ones, oldest first, and the
				// Revisions past the newest ones that have none.
				builds := r.builds(t, environment)
				var got []string
				old := map[string]bool{}
				for _, b := range slices.Backward(builds[fleet.BuildsKept:]) {
					got = append(got, b.Source.Ref)
					old[b.Source.Ref] = true
					if b.Inputs != controlstore.Sum([]byte{1}) {
						t.Errorf("%s keeps the older of the builds of %s", environment, b.Source.Ref)
					}
				}
				r.see(t, func(v controlstore.View) error {
					for i := range newer - controlstore.RevisionsKept {
						change := fmt.Sprint("c", i)
						if _, ok := v.Revision(environment, digests[environment+" "+change]); ok && !old[change] {
							got = append(got, "rev "+change)
						} else if !ok && old[change] {
							t.Errorf("%s keeps the build of %s without its Revision", environment, change)
						}
					}
					return nil
				})
				slices.Sort(got)
				if slices.Sort(want); !slices.Equal(got, want) {
					t.Errorf("%s keeps %q of the old ones, want %q", environment, got, want)
				}
			}
		})
	}
}

// TestPruneKeepsWhatPromotesFirst keeps what the later Environments made of
// the change the first one built last, though its promotion is not recorded
// yet and newer changes fail there.
func TestPruneKeepsWhatPromotesFirst(t *testing.T) {
	r := newRig(t)
	r.put(t, fleet.BucketEnvironments, "staging", fleet.Environment{Name: "staging"})
	r.put(t, fleet.BucketEnvironments, "prod", prod())
	for i := range fleet.BuildsKept + 5 {
		id, change := ulid.ULID{0, 0, 0, 0, byte(i)}.String(), fmt.Sprint("c", i)
		first := fleet.Build{ID: id, Environment: "staging", Source: commit(change)}
		if i < 2 {
			first.Digest = r.recordText(t, "staging", change)
		}
		r.put(t, fleet.BucketBuilds, fleet.Key("staging", id), first)
		r.put(t, fleet.BucketBuilds, fleet.Key("prod", id), fleet.Build{ID: id, Environment: "prod", Source: commit(change), Digest: r.recordText(t, "prod", "prod "+change)})
	}
	if err := r.Prune(t.Context()); err != nil {
		t.Fatal(err)
	}
	if b := r.builds(t, "prod"); len(b) != fleet.BuildsKept+1 || b[fleet.BuildsKept].Source.Ref != "c1" {
		t.Errorf("prod keeps %d builds, the oldest %+v, want the one of c1", len(b), b[len(b)-1])
	}
}

// TestPruneCycle ends with Environments that promote in a circle, which no
// definition does, and with one whose predecessor is gone.
func TestPruneCycle(t *testing.T) {
	r := newRig(t)
	for environment, from := range map[string]string{"a": "b", "b": "a", "c": "gone", "d": "d"} {
		r.put(t, fleet.BucketEnvironments, environment, fleet.Environment{Name: environment, Spec: v1alpha1.EnvironmentSpec{Promotion: &v1alpha1.Promotion{From: from}}})
		r.put(t, fleet.BucketPromotions, environment, fleet.Promotion{ID: environment, Kind: fleet.PromotionRevision, Environment: environment, Source: commit("c0"), State: fleet.PromotionQueued})
	}
	if err := r.Prune(t.Context()); err != nil {
		t.Fatal(err)
	}
}

// TestResign signs every recorded Revision again once another online key is
// active, in entries of a bounded size, each audited.
func TestResign(t *testing.T) {
	r := newRig(t)
	for i := range opsPerEntry + 1 {
		r.recordText(t, "prod", fmt.Sprint("revision ", i))
	}
	b := r.mustBuild(t, prod(), "c1", shop(nil))
	count := func(keyID string) (n int) {
		r.see(t, func(v controlstore.View) error {
			for _, rec := range v.Revisions("prod") {
				env, _, err := fleet.SignatureOf(v, "prod", rec.Digest)
				if err != nil {
					return err
				}
				if env.KeyID == keyID && signed.Verify(env, &r.key.PublicKey) == nil {
					n++
				}
			}
			return nil
		})
		return n
	}
	for _, step := range []struct {
		name   string
		signed int
	}{{"the Revisions the key did not sign", opsPerEntry + 1}, {"a new key", opsPerEntry + 2}} {
		if step.name == "a new key" {
			r.key = newKey(t)
		}
		id, err := signed.KeyID(&r.key.PublicKey)
		if err != nil {
			t.Fatal(err)
		}
		before := r.store.Proposals
		n, err := r.Resign(t.Context())
		if err != nil || n != step.signed || r.store.Proposals != before+2 {
			t.Errorf("%s: Resign = %d in %d entries, %v, want %d in 2", step.name, n, r.store.Proposals-before, err, step.signed)
		}
		if got := count(id); got != opsPerEntry+2 {
			t.Errorf("%s: %d of %d Revisions are signed by key %s", step.name, got, opsPerEntry+2, id)
		}
		if a := r.audits(t); !strings.HasSuffix(a[len(a)-1], "Revisions signed again with online key "+id) || !strings.HasPrefix(a[len(a)-1], "system|ruralz-control|||revision.recorded|success|") {
			t.Errorf("%s: the last audit entry is %q", step.name, a[len(a)-1])
		}
		if n, err = r.Resign(t.Context()); n != 0 || err != nil || r.store.Proposals != before+2 {
			t.Errorf("%s: Resign again = %d, %v, want nothing to do", step.name, n, err)
		}
	}
	// A build of a recorded Revision under a new key signs it again.
	r.key = newKey(t)
	if _, err := r.Build(t.Context(), prod(), Change{Files: tree(t, shop(nil)), Source: commit("c1")}); err != nil {
		t.Fatal(err)
	}
	r.see(t, func(v controlstore.View) error {
		if env, _, err := fleet.SignatureOf(v, "prod", b.Digest); err != nil || signed.Verify(env, &r.key.PublicKey) != nil {
			t.Errorf("the Revision is still signed by %s, %v", env.KeyID, err)
		}
		return nil
	})
}
