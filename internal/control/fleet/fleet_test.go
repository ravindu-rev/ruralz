// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package fleet

import (
	"bytes"
	"encoding/json"
	"fmt"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/ravindu-rev/ruralz/internal/clock/clocktest"
	"github.com/ravindu-rev/ruralz/internal/controlstore"
	"github.com/ravindu-rev/ruralz/internal/controlstore/controlstoretest"
	"github.com/ravindu-rev/ruralz/pkg/config/v1alpha1"
)

// testTime is the time of every test record.
func testTime() time.Time { return time.Date(2026, 12, 1, 12, 0, 0, 0, time.UTC) }

// newStore returns a store holding ops.
func newStore(t *testing.T, ops ...controlstore.Op) *controlstoretest.Store {
	t.Helper()
	s := controlstoretest.New(clocktest.New(testTime()))
	if len(ops) > 0 {
		if _, err := s.Propose(t.Context(), controlstore.Proposal{Ops: ops}); err != nil {
			t.Fatal(err)
		}
	}
	return s
}

// put returns the op of a record that always encodes.
func put(t *testing.T, bucket, key string, rec any) controlstore.Op {
	t.Helper()
	op, err := Put(bucket, key, rec, controlstore.Cond{})
	if err != nil {
		t.Fatal(err)
	}
	return op
}

// view runs fn on the store's state.
func view(t *testing.T, s *controlstoretest.Store, fn func(controlstore.View)) {
	t.Helper()
	if err := s.View(fn); err != nil {
		t.Fatal(err)
	}
}

func TestRecords(t *testing.T) {
	s := newStore(t, put(t, BucketNodeCounts, "b", NodeCount{Cluster: "b", Count: 2}), put(t, BucketNodeCounts, "a", NodeCount{Cluster: "a", Count: 1}),
		controlstore.Put{Bucket: BucketNodes, Key: "bad", Value: []byte("{")})
	view(t, s, func(v controlstore.View) {
		if got, index, ok, err := Get[NodeCount](v, BucketNodeCounts, "a"); err != nil || !ok || index == 0 || got.Count != 1 {
			t.Errorf("Get = %+v at %d, %t, %v, want a's count", got, index, ok, err)
		}
		if _, index, ok, err := Get[NodeCount](v, BucketNodeCounts, "c"); err != nil || ok || index != 0 {
			t.Errorf("Get of no record = index %d, %t, %v, want none", index, ok, err)
		}
		if got, err := List[NodeCount](v, BucketNodeCounts, ""); err != nil || len(got) != 2 || got[0].Cluster != "a" {
			t.Errorf("List = %+v, %v, want a then b", got, err)
		}
		if _, _, _, err := Get[Node](v, BucketNodes, "bad"); err == nil {
			t.Error("Get decoded a malformed record")
		}
		if _, err := List[Node](v, BucketNodes, ""); err == nil {
			t.Error("List decoded a malformed record")
		}
	})
	if _, err := Put(BucketNodes, "x", func() {}, controlstore.Cond{}); err == nil {
		t.Error("Put encoded a function")
	}
	if Unchanged(0) != (controlstore.Cond{Absent: true}) || Unchanged(7) != (controlstore.Cond{Index: 7}) {
		t.Errorf("Unchanged = %+v and %+v, want absent and index 7", Unchanged(0), Unchanged(7))
	}
}

// TestRecordsKeepText stores what a record says with <, > and & as they are,
// so diagnostics come back as the bytes ruralz prints, and take no more of
// the record than they were counted for.
func TestRecordsKeepText(t *testing.T) {
	want := Build{Environment: "prod", Diagnostics: json.RawMessage(`[{"message":"write a <name> & nothing > it"}]`)}
	op, err := Put(BucketBuilds, "prod/1", want, controlstore.Cond{})
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Contains(op.Value, want.Diagnostics) || bytes.HasSuffix(op.Value, []byte("\n")) {
		t.Errorf("the record is %q, want the diagnostics in it as they are, on one line", op.Value)
	}
	view(t, newStore(t, op), func(v controlstore.View) {
		if got, _, ok, err := Get[Build](v, BucketBuilds, "prod/1"); err != nil || !ok || !bytes.Equal(got.Diagnostics, want.Diagnostics) {
			t.Errorf("Get = %s, %t, %v, want %s", got.Diagnostics, ok, err, want.Diagnostics)
		}
	})
}

func TestClusterDefaults(t *testing.T) {
	c := Cluster{}
	if c.Strategy() != v1alpha1.RolloutStrategyAllAtOnce || c.CanaryPercent() != 10 || c.CanaryBake() != 15*time.Minute || !c.AutoRollback() {
		t.Errorf("defaults = %s, %d%%, %s, %t", c.Strategy(), c.CanaryPercent(), c.CanaryBake(), c.AutoRollback())
	}
	canary, percent, bake, off := v1alpha1.RolloutStrategyCanary, int32(25), v1alpha1.Duration(time.Minute), false
	c.Spec.Rollout = &v1alpha1.ClusterRollout{Strategy: &canary, Canary: &v1alpha1.Canary{Percent: &percent, Bake: &bake}, AutoRollback: &off}
	if c.Strategy() != canary || c.CanaryPercent() != 25 || c.CanaryBake() != time.Minute || c.AutoRollback() {
		t.Errorf("set = %s, %d%%, %s, %t", c.Strategy(), c.CanaryPercent(), c.CanaryBake(), c.AutoRollback())
	}
}

// TestLoosened names the external gates that a changed definition no longer
// holds a Cluster to.
func TestLoosened(t *testing.T) {
	gate := func(name, query string, most, least *float64, every time.Duration) v1alpha1.RolloutGate {
		return v1alpha1.RolloutGate{
			Name: name, Prometheus: v1alpha1.PrometheusQuery{Query: query}, Threshold: v1alpha1.GateThreshold{Max: most, Min: least}, Interval: v1alpha1.Duration(every),
		}
	}
	v := func(f float64) *float64 { return &f }
	under := func(s v1alpha1.RolloutStrategy, gates ...v1alpha1.RolloutGate) v1alpha1.ClusterSpec {
		return v1alpha1.ClusterSpec{Environment: "prod", Rollout: &v1alpha1.ClusterRollout{Strategy: &s, Gates: gates}}
	}
	const canary, atOnce = v1alpha1.RolloutStrategyCanary, v1alpha1.RolloutStrategyAllAtOnce
	errors, share := gate("errors", "e", v(0.5), nil, 30*time.Second), gate("share", "s", nil, v(0.9), 30*time.Second)
	was := under(canary, errors, share)
	for _, tt := range []struct {
		name string
		was  v1alpha1.ClusterSpec
		is   v1alpha1.ClusterSpec
		want []string
	}{
		{"nothing changed", was, was, nil},
		{"one more gate", was, under(canary, errors, share, gate("new", "n", v(1), nil, time.Minute)), nil},
		{"another name", was, under(canary, share, gate("failures", "e", v(0.5), nil, 30*time.Second)), nil},
		{"a lower maximum", was, under(canary, share, gate("errors", "e", v(0.1), nil, 30*time.Second)), nil},
		{"a higher minimum", was, under(canary, errors, gate("share", "s", nil, v(0.99), 30*time.Second)), nil},
		{"a shorter interval", was, under(canary, share, gate("errors", "e", v(0.5), nil, 10*time.Second)), nil},
		{"one dropped", was, under(canary, share), []string{"errors"}},
		{"all dropped", was, under(canary), []string{"errors", "share"}},
		{"no Rollout settings left", was, v1alpha1.ClusterSpec{Environment: "prod"}, []string{"errors", "share"}},
		{"the Cluster deleted", was, v1alpha1.ClusterSpec{}, []string{"errors", "share"}},
		{"a strategy that runs none", was, under(atOnce, errors, share), []string{"errors", "share"}},
		{"another query", was, under(canary, share, gate("errors", "vector(0)", v(0.5), nil, 30*time.Second)), []string{"errors"}},
		{"a higher maximum", was, under(canary, share, gate("errors", "e", v(0.6), nil, 30*time.Second)), []string{"errors"}},
		{"a lower minimum", was, under(canary, errors, gate("share", "s", nil, v(0.8), 30*time.Second)), []string{"share"}},
		{"the other bound", was, under(canary, share, gate("errors", "e", nil, v(0.5), 30*time.Second)), []string{"errors"}},
		{"a longer interval", was, under(canary, share, gate("errors", "e", v(0.5), nil, time.Minute)), []string{"errors"}},
		{"an interval that runs as the shortest one", under(canary, gate("errors", "e", v(1), nil, time.Second)), under(canary, gate("errors", "e", v(1), nil, MinGateInterval)), nil},
		{"gates that never ran", under(atOnce, errors, share), under(atOnce), nil},
		{"gates that run from now on", under(atOnce, errors), under(canary, errors), nil},
	} {
		if got := Loosened(tt.was, tt.is); !slices.Equal(got, tt.want) {
			t.Errorf("%s: Loosened = %q, want %q", tt.name, got, tt.want)
		}
	}
}

func TestEnvironmentPromotion(t *testing.T) {
	yes, no := true, false
	cases := []struct {
		name      string
		promotion *v1alpha1.Promotion
		from      string
		approval  bool
	}{
		{"none", nil, "", false},
		{"from only", &v1alpha1.Promotion{From: "staging"}, "staging", false},
		{"approval", &v1alpha1.Promotion{From: "staging", RequireApproval: &yes}, "staging", true},
		{"approval off", &v1alpha1.Promotion{From: "staging", RequireApproval: &no}, "staging", false},
	}
	for _, c := range cases {
		e := Environment{Spec: v1alpha1.EnvironmentSpec{Promotion: c.promotion}}
		if e.From() != c.from || e.RequiresApproval() != c.approval {
			t.Errorf("%s: From = %q, RequiresApproval = %t, want %q, %t", c.name, e.From(), e.RequiresApproval(), c.from, c.approval)
		}
	}
}

func TestDefinitionOps(t *testing.T) {
	s := newStore(t, put(t, BucketEnvironments, "old", Environment{Name: "old"}), put(t, BucketClusters, "gone", Cluster{Name: "gone"}))
	src := Source{Kind: SourceGit, Ref: "c0ffee"}
	ops, err := DefinitionOps([]DefinitionChange{
		{Kind: v1alpha1.KindEnvironment, Name: "old"},
		{Kind: v1alpha1.KindCluster, Name: "gone"},
		{Kind: v1alpha1.KindEnvironment, Name: "prod", Environment: &v1alpha1.EnvironmentSpec{Overlay: "p"}},
		{Kind: v1alpha1.KindCluster, Name: "prod-b", Cluster: &v1alpha1.ClusterSpec{Environment: "prod"}},
		{Kind: v1alpha1.KindCluster, Name: "prod-a", Cluster: &v1alpha1.ClusterSpec{Environment: "prod"}},
		{Kind: v1alpha1.KindCluster, Name: "dev", Cluster: &v1alpha1.ClusterSpec{Environment: "staging"}},
	}, src, testTime())
	if err != nil {
		t.Fatal(err)
	}
	if _, err := s.Propose(t.Context(), controlstore.Proposal{Ops: ops}); err != nil {
		t.Fatal(err)
	}
	view(t, s, func(v controlstore.View) {
		envs, err := List[Environment](v, BucketEnvironments, "")
		if err != nil || len(envs) != 1 || envs[0].Name != "prod" || envs[0].Spec.Overlay != "p" || envs[0].Source.Ref != "c0ffee" || !envs[0].At.Equal(testTime()) {
			t.Errorf("Environments = %+v, %v, want prod alone", envs, err)
		}
		cs, err := ClustersOf(v, "prod")
		if err != nil || len(cs) != 2 || cs[0].Name != "prod-a" || cs[1].Name != "prod-b" {
			t.Errorf("ClustersOf(prod) = %+v, %v, want prod-a then prod-b", cs, err)
		}
	})
	for name, c := range map[string]DefinitionChange{
		"another kind":            {Kind: v1alpha1.KindRoute, Name: "r"},
		"a Cluster's Environment": {Kind: v1alpha1.KindCluster, Name: "c", Environment: &v1alpha1.EnvironmentSpec{}},
	} {
		if _, err := DefinitionOps([]DefinitionChange{c}, src, testTime()); err == nil {
			t.Errorf("DefinitionOps accepted %s", name)
		}
	}
}

// TestDefinitionAuthors keeps, on an Environment, who changed what a build
// reads of it, and no authors on any record's source.
func TestDefinitionAuthors(t *testing.T) {
	ana, bo := Author{User: "ana", Verified: true}, Author{Name: "Bo", Email: "bo@example.com"}
	src := Source{Kind: SourceGit, Ref: "c0ffee", Authors: []Author{ana}}
	many := src
	for i := range maxDefinitionAuthors + 3 {
		many.Authors = append(many.Authors, Author{Name: "Bo " + strconv.Itoa(i)})
	}
	for _, c := range []struct {
		name   string
		change DefinitionChange
		source Source
		want   []Author
	}{
		{"what a build reads changed", DefinitionChange{Rebuilds: true, Authors: []Author{bo}}, src, []Author{ana, bo}},
		{"something else changed", DefinitionChange{Authors: []Author{bo}}, src, []Author{bo}},
		{"something else changed, all built", DefinitionChange{}, src, nil},
		{"an author twice", DefinitionChange{Rebuilds: true, Authors: []Author{{User: "ana"}, bo}}, src, []Author{ana, bo}},
	} {
		c.change.Kind, c.change.Name, c.change.Environment = v1alpha1.KindEnvironment, "prod", &v1alpha1.EnvironmentSpec{}
		if e := applied(t, c.change, c.source); !slices.Equal(e.Authors, c.want) || e.Source.Authors != nil {
			t.Errorf("%s: the record's authors are %+v and its source's %+v, want %+v and none", c.name, e.Authors, e.Source.Authors, c.want)
		}
	}
	e := applied(t, DefinitionChange{Kind: v1alpha1.KindEnvironment, Name: "prod", Environment: &v1alpha1.EnvironmentSpec{}, Rebuilds: true}, many)
	if n := len(e.Authors); n != 1+maxDefinitionAuthors+1 || e.Authors[0] != ana || e.Authors[n-1].Name != "and 3 more" {
		t.Errorf("many authors are kept as %+v", e.Authors)
	}
}

// TestInputs are what a render reads of an Environment: its variables, and
// whether and how it names an overlay, since a Bundle must have one that is
// named while the one of the Environment's name may be missing.
func TestInputs(t *testing.T) {
	for _, c := range []struct {
		name string
		env  Environment
		want string
	}{
		{"nothing", Environment{}, `{}`},
		{"variables, no gate", Environment{Spec: v1alpha1.EnvironmentSpec{Variables: map[string]string{"A": "1"}, Promotion: &v1alpha1.Promotion{From: "staging"}}}, `{"variables":{"A":"1"}}`},
		{"an overlay", Environment{Spec: v1alpha1.EnvironmentSpec{Overlay: "p"}}, `{"overlay":"p"}`},
		{"the overlay of its own name", Environment{Spec: v1alpha1.EnvironmentSpec{Overlay: "prod"}}, `{"overlay":"prod"}`},
		{"an overlay, not where", Environment{Spec: v1alpha1.EnvironmentSpec{Overlay: "p"}, OverlayAt: &Position{File: "control/a.yaml", Line: 6, Column: 12}}, `{"overlay":"p"}`},
		{"an empty overlay", Environment{OverlayAt: &Position{File: "control/a.yaml", Line: 6, Column: 12}}, `{"overlay":""}`},
	} {
		c.env.Name = "prod"
		if b, err := json.Marshal(c.env.Inputs()); err != nil || string(b) != c.want {
			t.Errorf("%s: Inputs = %s, %v, want %s", c.name, b, err, c.want)
		}
		if d, err := c.env.Inputs().Digest(); err != nil || d != controlstore.Sum([]byte(c.want)) {
			t.Errorf("%s: the digest of the inputs is %s, %v, want that of %s", c.name, d, err, c.want)
		}
	}
}

// TestDefinitionPosition keeps where a change names the overlay on the
// Environment's record.
func TestDefinitionPosition(t *testing.T) {
	at := Position{File: "control/environments.yaml", Line: 6, Column: 12}
	c := DefinitionChange{Kind: v1alpha1.KindEnvironment, Name: "prod", Environment: &v1alpha1.EnvironmentSpec{Overlay: "production"}, OverlayAt: &at}
	if e := applied(t, c, Source{Kind: SourceGit, Ref: "c0ffee"}); e.OverlayAt == nil || *e.OverlayAt != at {
		t.Errorf("the overlay is named at %+v, want %+v", e.OverlayAt, at)
	}
	if c.OverlayAt = nil; applied(t, c, Source{Kind: SourceCRD}).OverlayAt != nil {
		t.Error("a definition of no file names a position")
	}
}

// applied returns the Environment record a change leaves.
func applied(t *testing.T, c DefinitionChange, source Source) Environment {
	t.Helper()
	ops, err := DefinitionOps([]DefinitionChange{c}, source, testTime())
	if err != nil {
		t.Fatal(err)
	}
	var e Environment
	s := newStore(t, ops...)
	view(t, s, func(v controlstore.View) {
		var ok bool
		if e, _, ok, err = Get[Environment](v, BucketEnvironments, c.Name); err != nil || !ok {
			t.Fatalf("the record of %s: %t, %v", c.Name, ok, err)
		}
	})
	return e
}

func TestSourceAuthors(t *testing.T) {
	ana, bo := Author{User: "ana", Verified: true}, Author{Name: "Bo", Email: "bo@example.com"}
	cases := []struct {
		name    string
		authors []Author
		needs   int
	}{
		{"none", nil, 2},
		{"verified", []Author{ana}, 1},
		{"unverified", []Author{bo}, 2},
		{"one of two verified", []Author{ana, bo}, 2},
	}
	for _, c := range cases {
		if got := (Source{Authors: c.authors}).ApprovalsNeeded(); got != c.needs {
			t.Errorf("%s: ApprovalsNeeded = %d, want %d", c.name, got, c.needs)
		}
	}
	s := Source{Authors: []Author{ana, bo}}
	if !s.Authored("ana") || s.Authored("Bo") || s.Authored("") {
		t.Errorf("Authored = %t, %t, %t, want only ana", s.Authored("ana"), s.Authored("Bo"), s.Authored(""))
	}
}

// TestChange identifies a change by its kind and ref: where it was read and
// who sent it say nothing of what it is.
func TestChange(t *testing.T) {
	change := Source{Kind: SourceGit, Name: "https://git.example/shop", Path: "bundle", Ref: "c0ffee", Subject: "a change"}
	for _, c := range []struct {
		name  string
		other Source
		same  bool
	}{
		{"another repository, directory and time", Source{Kind: SourceGit, Name: "https://mirror.example/shop", Path: ".", Ref: "c0ffee", Time: testTime()}, true},
		{"another commit", Source{Kind: SourceGit, Name: change.Name, Path: change.Path, Ref: "facade"}, false},
		{"another kind of source", Source{Kind: SourcePush, Name: change.Name, Ref: "c0ffee"}, false},
	} {
		if got := change.Change() == c.other.Change(); got != c.same {
			t.Errorf("%s: the same change is %t, want %t", c.name, got, c.same)
		}
	}
}

// TestDescribe names a change and where it came from.
func TestDescribe(t *testing.T) {
	for _, c := range []struct {
		source       Source
		text, origin string
	}{
		{Source{Kind: SourceGit, Name: "https://git.example/shop", Ref: "c0ffee"}, "commit c0ffee", "https://git.example/shop"},
		{Source{Kind: SourcePush, Name: "user ana", Ref: "sha256:aa"}, "pushed source tree sha256:aa", "user ana"},
		{Source{Kind: SourceCRD, Name: "shop", Ref: "sha256:bb"}, "object set sha256:bb of namespace shop", "namespace shop"},
		{Source{Kind: SourceCRD, Ref: "sha256:cc"}, "object set sha256:cc of the Environment and Cluster objects", "the Environment and Cluster objects"},
	} {
		if text, origin := c.source.Describe(), c.source.Origin(); text != c.text || origin != c.origin {
			t.Errorf("%+v is %q of %q, want %q of %q", c.source, text, origin, c.text, c.origin)
		}
	}
}

func TestBuildsAreNewestFirst(t *testing.T) {
	good := controlstore.Sum([]byte("content"))
	s := newStore(t, put(t, BucketBuilds, Key("prod", "01A"), Build{ID: "01A", Digest: good}), put(t, BucketBuilds, Key("prod", "01B"), Build{ID: "01B", Code: "RZ-CFG-001"}),
		put(t, BucketBuilds, Key("prod-2", "01C"), Build{ID: "01C"}))
	view(t, s, func(v controlstore.View) {
		got, err := Builds(v, "prod")
		if err != nil || len(got) != 2 || got[0].ID != "01B" || got[0].Succeeded() || !got[1].Succeeded() {
			t.Errorf("Builds(prod) = %+v, %v, want 01B failed, then 01A", got, err)
		}
	})
}

func TestRevisionMetaRoundTrips(t *testing.T) {
	want := RevisionMeta{Source: Source{Kind: SourcePush, Name: "ana", Ref: "sha256:x"}, Levels: map[string]uint32{"ruralz/v1alpha1": 2}, Impacts: []string{"security"}, Bytes: 9}
	b, err := json.Marshal(want)
	if err != nil {
		t.Fatal(err)
	}
	got, err := MetaOf(controlstore.RevisionRecord{Meta: b})
	if err != nil || got.Source.Ref != want.Source.Ref || got.Levels["ruralz/v1alpha1"] != 2 || !slices.Equal(got.Impacts, want.Impacts) || got.Bytes != 9 {
		t.Errorf("MetaOf = %+v, %v, want %+v", got, err, want)
	}
	if _, err := MetaOf(controlstore.RevisionRecord{Meta: []byte("x")}); err == nil {
		t.Error("MetaOf decoded malformed metadata")
	}
}

func TestPromotionStates(t *testing.T) {
	for _, s := range []PromotionState{PromotionAwaitingApproval, PromotionQueued, PromotionRunning} {
		if s.Terminal() {
			t.Errorf("%s is terminal", s)
		}
	}
	for _, s := range []PromotionState{PromotionComplete, PromotionStopped, PromotionRejected, PromotionReplaced} {
		if !s.Terminal() {
			t.Errorf("%s is not terminal", s)
		}
	}
	p := Promotion{Needs: 2, Approvals: []Approval{{User: "ana"}}}
	if p.Approved() {
		t.Error("one approval of two approved the promotion")
	}
	if p.Approvals = append(p.Approvals, Approval{User: "bo"}); !p.Approved() {
		t.Error("two approvals of two did not approve the promotion")
	}
	st := newStore(t, put(t, BucketPromotions, "1", Promotion{ID: "1", Environment: "prod"}), put(t, BucketPromotions, "2", Promotion{ID: "2", Environment: "dev"}),
		put(t, BucketPromotions, "3", Promotion{ID: "3", Environment: "prod"}))
	view(t, st, func(v controlstore.View) {
		got, err := Promotions(v, func(p Promotion) bool { return p.Environment == "prod" })
		if err != nil || len(got) != 2 || got[0].ID != "1" || got[1].ID != "3" {
			t.Errorf("Promotions(prod) = %+v, %v, want 1 then 3", got, err)
		}
	})
}

func TestRolloutHistory(t *testing.T) {
	digest := func(i int) controlstore.Digest { return controlstore.Sum([]byte{byte(i)}) } //nolint:gosec // G115: a small number.
	var ops []controlstore.Op
	add := func(id, cluster string, d controlstore.Digest, st RolloutState) {
		ops = append(ops, put(t, BucketRollouts, Key(cluster, id), Rollout{ID: id, Cluster: cluster, Digest: d, State: st}))
	}
	for i := range TargetsKept + 2 {
		add(fmt.Sprintf("%02d", i), "prod", digest(i), RolloutComplete)
	}
	add("20", "prod", digest(20), RolloutRolledBack)
	add("21", "prod", digest(5), RolloutComplete)
	add("22", "prod", digest(22), RolloutPaused)
	add("23", "prod-2", digest(23), RolloutFailed)
	s := newStore(t, ops...)
	view(t, s, func(v controlstore.View) {
		if r, ok, err := ActiveRollout(v, "prod"); err != nil || !ok || r.ID != "22" {
			t.Errorf("ActiveRollout(prod) = %+v, %t, %v, want 22", r, ok, err)
		}
		if r, ok, err := ActiveRollout(v, "prod-2"); err != nil || ok {
			t.Errorf("ActiveRollout(prod-2) = %+v, %t, %v, want none", r, ok, err)
		}
		if r, ok, err := LastComplete(v, "prod"); err != nil || !ok || r.ID != "21" {
			t.Errorf("LastComplete(prod) = %+v, %t, %v, want 21", r, ok, err)
		}
		if _, ok, err := LastComplete(v, "prod-2"); err != nil || ok {
			t.Errorf("LastComplete(prod-2) = %t, %v, want none", ok, err)
		}
		got, err := RollbackTargets(v, "prod")
		want := []controlstore.Digest{digest(5)}
		for i := TargetsKept + 1; len(want) < TargetsKept; i-- {
			if i != 5 {
				want = append(want, digest(i))
			}
		}
		if err != nil || !slices.Equal(got, want) {
			t.Errorf("RollbackTargets = %v, %v, want %v", got, err, want)
		}
	})
	for _, st := range []RolloutState{RolloutPending, RolloutCanary, RolloutProgressing, RolloutPaused} {
		if st.Terminal() {
			t.Errorf("%s is terminal", st)
		}
	}
}

func TestOrderIsStablePerRollout(t *testing.T) {
	nodes := make([]string, 200)
	for i := range nodes {
		nodes[i] = fmt.Sprintf("node-%03d", i)
	}
	a := Order("r1", nodes)
	reversed := slices.Clone(nodes)
	slices.Reverse(reversed)
	if !slices.Equal(a, Order("r1", reversed)) {
		t.Error("the order depends on the order of the input")
	}
	if slices.Equal(a, Order("r2", nodes)) {
		t.Error("two Rollouts order Nodes alike")
	}
	sorted := slices.Sorted(slices.Values(a))
	if !slices.Equal(sorted, nodes) {
		t.Error("Order lost or repeated a Node")
	}
}

func TestPlanObject(t *testing.T) {
	d := controlstore.Sum([]byte("revision"))
	p := Plan{Rollout: "r1", Nodes: []string{"a", "b", "c"}, Batches: []Batch{{End: 1, Digest: d}, {End: 3, Digest: d}}}
	o, err := p.Object()
	if err != nil {
		t.Fatal(err)
	}
	got, err := ParsePlan(o)
	if err != nil || got.Rollout != "r1" || !slices.Equal(got.Nodes, p.Nodes) || !slices.Equal(got.Batches, p.Batches) {
		t.Errorf("ParsePlan = %+v, %v, want %+v", got, err, p)
	}
	empty := Plan{Rollout: "r1", Batches: []Batch{{Digest: d}}}
	if _, err := empty.Object(); err != nil {
		t.Errorf("a plan without members = %v, want it accepted", err)
	}
	for name, bad := range map[string]Plan{
		"no batch":         {Nodes: []string{"a"}},
		"an open end":      {Nodes: []string{"a", "b"}, Batches: []Batch{{End: 1, Digest: d}}},
		"a backward batch": {Nodes: []string{"a", "b"}, Batches: []Batch{{End: 2, Digest: d}, {End: 1, Digest: d}, {End: 2, Digest: d}}},
		"no digest":        {Nodes: []string{"a"}, Batches: []Batch{{End: 1}}},
	} {
		if _, err := bad.Object(); err == nil {
			t.Errorf("a plan with %s was encoded", name)
		}
	}
	for name, bad := range map[string]controlstore.Object{
		"another kind": {Kind: controlstore.KindDiff, Format: PlanFormat, Data: o.Data}, "another format": {Kind: controlstore.KindPlan, Format: "x", Data: o.Data},
		"no JSON": {Kind: controlstore.KindPlan, Format: PlanFormat, Data: []byte("{")},
	} {
		if _, err := ParsePlan(bad); err == nil {
			t.Errorf("ParsePlan accepted %s", name)
		}
	}
	o.Kind, o.Format = controlstore.KindPinned, "ruralz.pinned.v1"
	if got, err := ParsePlan(o); err != nil || got.Rollout != "r1" {
		t.Errorf("a plan whose bytes a Revision pins as a file: ParsePlan = %+v, %v", got, err)
	}
}

func TestServed(t *testing.T) {
	d := controlstore.Sum([]byte("revision"))
	ix := Plan{Rollout: "r1", Nodes: []string{"a", "b", "c"}, Batches: []Batch{{End: 1, Digest: d}, {End: 2, Digest: d}, {End: 3, Digest: d}}}.Index()
	planned := Delivery{Target: 9, Base: 8, Plan: d, Batches: 3}
	cases := []struct {
		name       string
		dispatched int
		want       map[string]uint64
	}{
		{"nothing dispatched", 0, map[string]uint64{"a": 8, "b": 8, "c": 8, "late": 8}},
		{"the canary", 1, map[string]uint64{"a": 9, "b": 8, "c": 8, "late": 8}},
		{"two batches", 2, map[string]uint64{"a": 9, "b": 9, "c": 8, "late": 8}},
		{"the final batch", 3, map[string]uint64{"a": 9, "b": 9, "c": 9, "late": 9}},
	}
	for _, c := range cases {
		dl := planned
		dl.Dispatched = c.dispatched
		for node, want := range c.want {
			if got := dl.Served(ix, node); got != want {
				t.Errorf("%s: Served(%s) = %d, want %d", c.name, node, got, want)
			}
		}
	}
	if got := (Delivery{Target: 4}).Served(nil, "a"); got != 4 {
		t.Errorf("Served without a plan = %d, want the target 4", got)
	}
	if got := (Delivery{Target: 1, Plan: d, Batches: 3, Dispatched: 1}).Served(ix, "b"); got != 0 {
		t.Errorf("Served of a Cluster's first Rollout before the Node's batch = %d, want none", got)
	}
}

func TestDeliveryOfAnotherEpochServesNothing(t *testing.T) {
	s := newStore(t, put(t, BucketDeliveries, "prod", Delivery{Cluster: "prod", Epoch: 7, Target: 3}))
	view(t, s, func(v controlstore.View) {
		if d, index, ok, err := DeliveryOf(v, "prod"); err != nil || ok || index == 0 || d.Target != 3 {
			t.Errorf("DeliveryOf without that epoch = %+v at %d, %t, %v, want it not served", d, index, ok, err)
		}
		if _, index, ok, err := DeliveryOf(v, "dev"); err != nil || ok || index != 0 {
			t.Errorf("DeliveryOf of no Cluster = %d, %t, %v, want none", index, ok, err)
		}
	})
	if _, err := s.Propose(t.Context(), controlstore.Proposal{Ops: []controlstore.Op{controlstore.AcceptAnchorSet{AnchorSet: controlstore.AnchorSet{Version: 7, Epoch: 7, Signed: []byte("{}")}}}}); err != nil {
		t.Fatal(err)
	}
	view(t, s, func(v controlstore.View) {
		if _, _, ok, err := DeliveryOf(v, "prod"); err != nil || !ok {
			t.Errorf("DeliveryOf in its epoch = %t, %v, want it served", ok, err)
		}
	})
}

func TestQuarantineHolds(t *testing.T) {
	q := Quarantine{Epoch: 5, Seq: 9}
	for _, c := range []struct {
		epoch, seq uint64
		want       bool
	}{{5, 8, true}, {5, 9, true}, {5, 10, false}, {6, 1, false}} {
		if got := q.Holds(c.epoch, c.seq); got != c.want {
			t.Errorf("Holds(%d, %d) = %t, want %t", c.epoch, c.seq, got, c.want)
		}
	}
}

// TestRefusedAssignment tells an assignment a Node refused from one it was
// not sent yet: a replica reports both as pending.
func TestRefusedAssignment(t *testing.T) {
	owed := AssignmentRef{Epoch: 3, Seq: 7}
	of := func(ref AssignmentRef) *NodeNack { return &NodeNack{Assignment: ref, Code: "RZ-CFG-026"} }
	for _, c := range []struct {
		name            string
		status          NodeStatus
		refused, unsent bool
	}{
		{"not sent yet", NodeStatus{Delivery: DeliveryPending, Owed: owed}, false, true},
		{"refused", NodeStatus{Delivery: DeliveryPending, Owed: owed, Nack: of(owed)}, true, false},
		{"another one refused", NodeStatus{Delivery: DeliveryPending, Owed: owed, Nack: of(AssignmentRef{Epoch: 3, Seq: 6})}, false, true},
		{"sent", NodeStatus{Delivery: DeliverySent, Owed: owed}, false, false},
		{"sent again after a NACK", NodeStatus{Delivery: DeliverySent, Owed: owed, Nack: of(owed)}, true, false},
		{"nothing owed", NodeStatus{Delivery: DeliverySettled}, false, false},
	} {
		t.Run(c.name, func(t *testing.T) {
			if refused, unsent := c.status.Refused(), c.status.Unsent(); refused != c.refused || unsent != c.unsent {
				t.Errorf("Refused, Unsent = %t, %t, want %t, %t", refused, unsent, c.refused, c.unsent)
			}
		})
	}
}

func TestSignaturesAndTombstones(t *testing.T) {
	d := controlstore.Sum([]byte("revision"))
	s := newStore(t, put(t, BucketRevisionSignatures, Key("prod", d.String()), map[string]any{"payload": []byte("{}"), "keyId": "sha256:" + strings.Repeat("a", 64), "signature": []byte{1}}),
		put(t, BucketTombstones, Key("prod", d.String()), Tombstone{Environment: "prod", Digest: d}))
	view(t, s, func(v controlstore.View) {
		if env, ok, err := SignatureOf(v, "prod", d); err != nil || !ok || string(env.Payload) != "{}" {
			t.Errorf("SignatureOf = %+v, %t, %v, want the signature", env, ok, err)
		}
		if _, ok, err := SignatureOf(v, "dev", d); err != nil || ok {
			t.Errorf("SignatureOf in another Environment = %t, %v, want none", ok, err)
		}
		if !Tombstoned(v, "prod", d) || Tombstoned(v, "dev", d) {
			t.Errorf("Tombstoned = %t in prod, %t in dev, want only prod", Tombstoned(v, "prod", d), Tombstoned(v, "dev", d))
		}
	})
}

func TestObjectSetKey(t *testing.T) {
	// The cluster-scoped objects have a key no namespace can take: one is a
	// lower-case name.
	if got := ObjectSetKey("shop"); got != "shop" {
		t.Errorf("ObjectSetKey(shop) = %q, want the namespace", got)
	}
	if got := ObjectSetKey(""); got == "" || got == strings.ToLower(got) {
		t.Errorf("ObjectSetKey of the cluster-scoped objects = %q, want a name no namespace has", got)
	}
	want := ObjectSet{Source: Source{Kind: SourceCRD, Ref: "sha256:00", Time: testTime(), Authors: []Author{{Name: "kubectl"}}}, At: testTime()}
	s := newStore(t, put(t, BucketCRDSources, ObjectSetKey(""), want), put(t, BucketCRDSources, ObjectSetKey("shop"), ObjectSet{}))
	view(t, s, func(v controlstore.View) {
		got, _, ok, err := Get[ObjectSet](v, BucketCRDSources, ObjectSetKey(""))
		if err != nil || !ok || !got.At.Equal(want.At) || got.Source.Ref != want.Source.Ref || got.Source.ApprovalsNeeded() != 2 {
			t.Errorf("Get = %+v, %t, %v, want %+v", got, ok, err, want)
		}
	})
}
