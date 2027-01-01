// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package fleet

import (
	"encoding/json"
	"fmt"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/ravindu-rev/ruralz/internal/clock/clocktest"
	"github.com/ravindu-rev/ruralz/internal/controlstore"
	"github.com/ravindu-rev/ruralz/internal/controlstore/controlstoretest"
	"github.com/ravindu-rev/ruralz/pkg/config/v1alpha1"
)

// describe writes conditions as TYPE=REASON(MESSAGE).
func describe(cs []Condition) string {
	var out []string
	for _, c := range cs {
		s := c.Type + "=" + c.Reason
		if c.Status == ConditionUnknown || (c.Status == ConditionTrue) != (c.Reason == c.Type) {
			s = c.Status + " " + s
		}
		if c.Message != "" {
			s += "(" + c.Message + ")"
		}
		out = append(out, s)
	}
	return strings.Join(out, " ")
}

// TestSpecConditions sorts the errors of a build into Accepted and
// ResolvedRefs, by the order in which their reasons stand.
func TestSpecConditions(t *testing.T) {
	const (
		field     = `{"code":"RZ-CFG-006","severity":"error","resource":{"kind":"Route","name":"orders"},"path":["spec","mach"],"message":"unknown field"}`
		reference = `{"code":"RZ-CFG-009","severity":"error","resource":{"kind":"Route","name":"orders"},"path":["spec","upstreams",{"name":"x"}],"message":"no Upstream x"}`
		guardrail = `{"code":"RZ-CFG-019","severity":"error","resource":{"kind":"Route","name":"pay"},"path":["spec"],"message":"not overridable"}`
		digest    = `{"code":"RZ-CFG-021","severity":"error","resource":{"kind":"Plugin","name":"geo"},"path":["spec","image"],"message":"no digest"}`
		schema    = `{"code":"RZ-CFG-021","severity":"error","resource":{"kind":"Plugin","name":"geo"},"path":["spec","configSchema"],"message":"a bad schema"}`
		warning   = `{"code":"RZ-CFG-013","severity":"warning","resource":{"kind":"Route","name":"orders"},"path":["spec"],"message":"a secret?"}`
		artifact  = `{"code":"RZ-CFG-028","severity":"error","resource":{"kind":"Plugin","name":"geo"},"path":["spec","image"],"message":"no such image"}`
		pin       = `{"code":"RZ-CFG-063","severity":"error","resource":{"kind":"Upstream","name":"cart"},"path":["spec","grpc","descriptors"],"message":"no such file"}`
		other     = `{"code":"RZ-CFG-027","severity":"error","resource":{"kind":"Policy","name":"trusted"},"path":["spec","config","trustedDocuments"],"message":"another digest"}`
		policy    = `{"code":"RZ-CFG-054","severity":"error","resource":{"kind":"Policy","name":"opa"},"path":["spec","config","policy"],"message":"another digest"}`
		broken    = `{"code":"RZ-CFG-062","severity":"error","resource":{"kind":"Route","name":"graph"},"path":["spec","graphql","supergraph"],"message":"no supergraph"}`
		form      = `{"code":"RZ-CFG-027","severity":"error","resource":{"kind":"Route","name":"orders"},"message":"another form"}`
		renders   = `{"code":"RZ-CFG-027","severity":"error","message":"renders to another digest"}`
		file      = `{"code":"RZ-CFG-001","severity":"error","message":"not YAML"}`
	)
	const unknown = " Unknown ResolvedRefs=NotChecked(not known while the change is not accepted)"
	for _, tt := range []struct {
		name, diagnostics, want string
	}{
		{"nothing", "", "Accepted=Accepted ResolvedRefs=ResolvedRefs"},
		{"a warning", "[" + warning + "]", "Accepted=Accepted ResolvedRefs=ResolvedRefs"},
		{"an unknown field", "[" + field + "]", "Accepted=InvalidSpec(RZ-CFG-006: unknown field)" + unknown},
		{"a missing reference", "[" + reference + "]", "Accepted=Accepted ResolvedRefs=RefNotFound(RZ-CFG-009: no Upstream x)"},
		{"an unknown field after a guardrail", "[" + guardrail + "," + field + "]", "Accepted=InvalidSpec(RZ-CFG-006: unknown field)" + unknown},
		{"a guardrail alone", "[" + guardrail + "]", "Accepted=GuardrailViolation(RZ-CFG-019: not overridable)" + unknown},
		{"an image without a digest", "[" + digest + "]", "Accepted=Accepted ResolvedRefs=PluginDigestMissing(RZ-CFG-021: no digest)"},
		{"another fault of a Plugin", "[" + schema + "]", "Accepted=InvalidSpec(RZ-CFG-021: a bad schema)" + unknown},
		{"a file", "[" + file + "]", "Accepted=InvalidSpec(RZ-CFG-001: not YAML)" + unknown},
		{"the first of each", "[" + field + "," + file + "," + reference + "," + digest + "]", "Accepted=InvalidSpec(RZ-CFG-006: unknown field) ResolvedRefs=PluginDigestMissing(RZ-CFG-021: no digest)"},
		{"an artifact nobody can fetch", "[" + artifact + "]", "Accepted=Accepted ResolvedRefs=RefNotFound(RZ-CFG-028: no such image)"},
		{"an artifact of another digest", "[" + policy + "]", "Accepted=Accepted ResolvedRefs=RefNotFound(RZ-CFG-054: another digest)"},
		{"a pinned file that is missing", "[" + pin + "]", "Accepted=Accepted ResolvedRefs=RefNotFound(RZ-CFG-063: no such file)"},
		{"pinned content of another digest", "[" + other + "]", "Accepted=Accepted ResolvedRefs=RefNotFound(RZ-CFG-027: another digest)"},
		{"pinned content that breaks the rules of its field", "[" + broken + "]", "Accepted=InvalidSpec(RZ-CFG-062: no supergraph)" + unknown},
		{"a resource that is not in canonical form", "[" + form + "]", "Accepted=InvalidSpec(RZ-CFG-027: another form)" + unknown},
		{"a Bundle of another digest", "[" + renders + "]", "Accepted=InvalidSpec(RZ-CFG-027: renders to another digest)" + unknown},
	} {
		got, err := SpecConditions(json.RawMessage(tt.diagnostics))
		if err != nil || describe(got) != tt.want {
			t.Errorf("%s: %s, %v, want %s", tt.name, describe(got), err, tt.want)
		}
	}
	if _, err := SpecConditions(json.RawMessage("{")); err == nil {
		t.Error("broken diagnostics gave conditions")
	}
}

// refusing is what Nodes that refuse a Revision report.
type refusing []NodeStatus

func (refusing) Node(string) (NodeStatus, bool) { return NodeStatus{}, false }
func (r refusing) Nodes(cluster string) []NodeStatus {
	return slices.DeleteFunc(slices.Clone(r), func(n NodeStatus) bool { return n.Cluster != cluster })
}
func (refusing) Steady(string) time.Time  { return time.Time{} }
func (refusing) Changed() <-chan struct{} { return nil }

// TestProgrammed follows a Revision's newest Rollout in each Cluster of its
// Environment: the Cluster where it stands worst speaks, the first in the
// order a promotion takes them between equals.
func TestProgrammed(t *testing.T) {
	clk := clocktest.New(time.Date(2026, 12, 1, 12, 0, 0, 0, time.UTC))
	before, d, after := controlstore.Sum([]byte("a")), controlstore.Sum([]byte("b")), controlstore.Sum([]byte("c"))
	for _, tt := range []struct {
		name     string
		clusters []string
		// rollouts are CLUSTER STATE of d, oldest first, and one of the
		// Revision recorded before d or after it when a minus or a plus
		// follows. What stopped one follows a colon, after "revert " while it
		// reverts. A "CLUSTER refuses CODE" is a Node's NACK of d, and one
		// with a plus of the later Revision.
		rollouts []string
		want     string
	}{
		{"no Cluster", nil, nil, "Programmed=RolloutPending(Environment prod has no Cluster)"},
		{"no Rollout", []string{"eu"}, nil, "Programmed=RolloutPending(the Rollout to Cluster eu is pending)"},
		{"another Revision's", []string{"eu"}, []string{"eu complete-"}, "Programmed=RolloutPending(the Rollout to Cluster eu is pending)"},
		{"complete everywhere", []string{"eu", "us"}, []string{"eu complete", "us complete"}, "Programmed=Programmed"},
		{"complete before the next", []string{"eu"}, []string{"eu complete", "eu complete+"}, "Programmed=Programmed"},
		{"before it went back", []string{"eu"}, []string{"eu complete-", "eu complete", "eu complete-"}, "Programmed=RolledBack(Cluster eu went back to " + DisplayID(before) + ")"},
		{"back again", []string{"eu"}, []string{"eu complete", "eu complete-", "eu complete"}, "Programmed=Programmed"},
		{"while it goes back", []string{"eu"}, []string{"eu complete", "eu progressing-"}, "Programmed=Programmed"},
		{"the worst of two Clusters", []string{"eu", "us"}, []string{"eu paused", "us failed"}, "Programmed=RolloutFailed(the Rollout to Cluster us is failed)"},
		{"one Cluster left", []string{"eu", "us"}, []string{"eu complete"}, "Programmed=RolloutPending(the Rollout to Cluster us is pending)"},
		{"a canary", []string{"eu"}, []string{"eu canary"}, "Programmed=RolloutPending(the Rollout to Cluster eu is canary)"},
		{"progressing", []string{"eu"}, []string{"eu progressing"}, "Programmed=RolloutPending(the Rollout to Cluster eu is progressing)"},
		{"paused", []string{"eu"}, []string{"eu paused"}, "Programmed=RolloutPaused(the Rollout to Cluster eu is paused)"},
		{"rolled back", []string{"eu", "us"}, []string{"eu complete", "us rolled-back"}, "Programmed=RolledBack(the Rollout to Cluster us is rolled-back)"},
		{"failed", []string{"eu", "us"}, []string{"eu failed", "us complete"}, "Programmed=RolloutFailed(the Rollout to Cluster eu is failed)"},
		{"tried again", []string{"eu"}, []string{"eu failed", "eu complete"}, "Programmed=Programmed"},
		{"paused by a NACK", []string{"eu"}, []string{"eu paused:RZ-PLG-004"}, "Programmed=NodeNack(the Rollout to Cluster eu is paused: refused with RZ-PLG-004)"},
		{"rolled back by a NACK", []string{"eu"}, []string{"eu rolled-back:RZ-CFG-012"}, "Programmed=NodeNack(the Rollout to Cluster eu is rolled-back: refused with RZ-CFG-012)"},
		{"failed by a NACK", []string{"eu"}, []string{"eu failed:RZ-CFG-012"}, "Programmed=NodeNack(the Rollout to Cluster eu is failed: refused with RZ-CFG-012)"},
		{"reverting for a NACK", []string{"eu"}, []string{"eu canary:revert RZ-CFG-012"}, "Programmed=NodeNack(the Rollout to Cluster eu is canary: refused with RZ-CFG-012)"},
		{"reverting for a gate", []string{"eu"}, []string{"eu canary:revert "}, "Programmed=RolloutPending(the Rollout to Cluster eu is canary)"},
		{"refused while it runs", []string{"eu"}, []string{"eu progressing", "eu refuses RZ-CFG-052", "eu refuses RZ-CFG-047"}, "Programmed=NodeNack(the Rollout to Cluster eu is progressing: a Node refuses the Revision with RZ-CFG-047)"},
		{"refused after it ended", []string{"eu"}, []string{"eu rolled-back", "eu refuses RZ-CFG-047"}, "Programmed=RolledBack(the Rollout to Cluster eu is rolled-back)"},
		{"refused in another Cluster", []string{"eu"}, []string{"eu progressing", "dev-1 refuses RZ-CFG-047"}, "Programmed=RolloutPending(the Rollout to Cluster eu is progressing)"},
		{"another Revision refused", []string{"eu"}, []string{"eu progressing", "eu refuses+ RZ-CFG-047"}, "Programmed=RolloutPending(the Rollout to Cluster eu is progressing)"},
		{"paused for a revoked key", []string{"eu"}, []string{"eu paused:RZ-CP-023"}, "Programmed=RolloutPaused(the Rollout to Cluster eu is paused)"},
	} {
		store := controlstoretest.New(clk)
		var ops []controlstore.Op
		put := func(bucket, key string, rec any) {
			op, err := Put(bucket, key, rec, controlstore.Cond{})
			if err != nil {
				t.Fatal(err)
			}
			ops = append(ops, op)
		}
		for _, digest := range []controlstore.Digest{before, d, after} {
			record := controlstore.RecordRevision{Revision: controlstore.RevisionRecord{Environment: "prod", Digest: digest, RecordedAt: clk.Now()}}
			if _, err := store.Propose(t.Context(), controlstore.Proposal{Ops: []controlstore.Op{record}}); err != nil {
				t.Fatal(err)
			}
		}
		put(BucketClusters, "dev-1", Cluster{Name: "dev-1", Spec: v1alpha1.ClusterSpec{Environment: "dev"}})
		for _, c := range tt.clusters {
			put(BucketClusters, c, Cluster{Name: c, Spec: v1alpha1.ClusterSpec{Environment: "prod"}})
		}
		var live refusing
		for i, r := range tt.rollouts {
			cluster, state, _ := strings.Cut(r, " ")
			of := d
			if nack, ok := strings.CutPrefix(state, "refuses"); ok {
				if nack, ok = strings.CutPrefix(nack, "+"); ok {
					of = after
				}
				live = append(live, NodeStatus{Cluster: cluster, Nack: &NodeNack{Code: strings.TrimSpace(nack), Assignment: AssignmentRef{Digest: of}}})
				continue
			}
			state, code, _ := strings.Cut(state, ":")
			for suffix, digest := range map[string]controlstore.Digest{"-": before, "+": after} {
				if s, ok := strings.CutSuffix(state, suffix); ok {
					state, of = s, digest
				}
			}
			rec := Rollout{ID: fmt.Sprintf("01J%023d", i), Cluster: cluster, Environment: "prod", Digest: of, State: RolloutState(state)}
			if c, reverts := strings.CutPrefix(code, "revert "); reverts {
				code, rec.Revert = c, &Revert{At: clk.Now()}
			}
			if rec.Code = code; code != "" {
				rec.Reason = "refused with " + code
			}
			put(BucketRollouts, Key(cluster, rec.ID), rec)
		}
		if _, err := store.Propose(t.Context(), controlstore.Proposal{Ops: ops}); err != nil {
			t.Fatal(err)
		}
		if err := store.View(func(v controlstore.View) {
			p, err := NewProgramming(v, live)
			if err != nil {
				t.Fatal(err)
			}
			got, err := p.Of("prod", d)
			if err != nil || describe([]Condition{got}) != tt.want {
				t.Errorf("%s: %s, %v, want %s", tt.name, describe([]Condition{got}), err, tt.want)
			}
		}); err != nil {
			t.Fatal(err)
		}
	}
}

// TestConditions gives a failed build no Revision to program.
func TestConditions(t *testing.T) {
	clk := clocktest.New(time.Date(2026, 12, 1, 12, 0, 0, 0, time.UTC))
	store := controlstoretest.New(clk)
	b := Build{Environment: "prod", Source: Source{Kind: SourceGit, Ref: "c1"}, Code: "RZ-CFG-006", Diagnostics: json.RawMessage(`[{"code":"RZ-CFG-006","severity":"error","message":"unknown field"}]`)}
	if err := store.View(func(v controlstore.View) {
		p, err := NewProgramming(v, nil)
		if err != nil {
			t.Fatal(err)
		}
		got, err := p.Conditions(b)
		if want := "Accepted=InvalidSpec(RZ-CFG-006: unknown field) Unknown ResolvedRefs=NotChecked(not known while the change is not accepted) Programmed=RolloutPending(commit c1 has no Revision)"; err != nil || describe(got) != want {
			t.Errorf("a failed build has %s, %v, want %s", describe(got), err, want)
		}
		b.Digest, b.Code, b.Diagnostics = controlstore.Sum([]byte("a")), "", nil
		got, err = p.Conditions(b)
		if want := "Accepted=Accepted ResolvedRefs=ResolvedRefs Programmed=RolloutPending(Environment prod has no Cluster)"; err != nil || describe(got) != want {
			t.Errorf("a recorded build has %s, %v, want %s", describe(got), err, want)
		}
	}); err != nil {
		t.Fatal(err)
	}
}

// TestConditionsIn tells of one Cluster's Rollout whatever the others of
// its Environment do, and of the change's findings in each alike.
func TestConditionsIn(t *testing.T) {
	store := controlstoretest.New(clocktest.New(time.Date(2026, 12, 1, 12, 0, 0, 0, time.UTC)))
	d := controlstore.Sum([]byte("a"))
	var ops []controlstore.Op
	for i, c := range []struct {
		name  string
		state RolloutState
	}{{"eu", RolloutComplete}, {"us", RolloutPaused}} {
		id := fmt.Sprintf("01J%023d", i)
		for bucket, rec := range map[string]any{
			BucketClusters: Cluster{Name: c.name, Spec: v1alpha1.ClusterSpec{Environment: "prod"}},
			BucketRollouts: Rollout{ID: id, Cluster: c.name, Environment: "prod", Digest: d, State: c.state},
		} {
			key := c.name
			if bucket == BucketRollouts {
				key = Key(c.name, id)
			}
			op, err := Put(bucket, key, rec, controlstore.Cond{})
			if err != nil {
				t.Fatal(err)
			}
			ops = append(ops, op)
		}
	}
	if _, err := store.Propose(t.Context(), controlstore.Proposal{Ops: ops}); err != nil {
		t.Fatal(err)
	}
	built := Build{Environment: "prod", Source: Source{Kind: SourceGit, Ref: "c1"}, Digest: d}
	failed := Build{Environment: "prod", Source: Source{Kind: SourceGit, Ref: "c2"}, Code: "RZ-CFG-009", Diagnostics: json.RawMessage(`[{"code":"RZ-CFG-009","severity":"error","message":"no Upstream orders"}]`)}
	if err := store.View(func(v controlstore.View) {
		p, err := NewProgramming(v, nil)
		if err != nil {
			t.Fatal(err)
		}
		for _, tt := range []struct {
			name, cluster string
			build         Build
			want          string
		}{
			{"where it is complete", "eu", built, "Accepted=Accepted ResolvedRefs=ResolvedRefs Programmed=Programmed"},
			{"where it is paused", "us", built, "Accepted=Accepted ResolvedRefs=ResolvedRefs Programmed=RolloutPaused(the Rollout to Cluster us is paused)"},
			{"of a failed build", "eu", failed, "Accepted=Accepted ResolvedRefs=RefNotFound(RZ-CFG-009: no Upstream orders) Programmed=RolloutPending(commit c2 has no Revision)"},
		} {
			if got, err := p.ConditionsIn(tt.cluster, tt.build); err != nil || describe(got) != tt.want {
				t.Errorf("%s: %s, %v, want %s", tt.name, describe(got), err, tt.want)
			}
		}
	}); err != nil {
		t.Fatal(err)
	}
}

// TestProgrammingRollouts reads a Cluster's Rollouts once, newest first,
// for every condition told from them and for who else asks.
func TestProgrammingRollouts(t *testing.T) {
	store := controlstoretest.New(clocktest.New(time.Date(2026, 12, 1, 12, 0, 0, 0, time.UTC)))
	d := controlstore.Sum([]byte("a"))
	var ops []controlstore.Op
	for i, cluster := range []string{"eu", "us", "eu"} {
		id := fmt.Sprintf("01J%023d", i)
		op, err := Put(BucketRollouts, Key(cluster, id), Rollout{ID: id, Cluster: cluster, Environment: "prod", Digest: d, State: RolloutComplete}, controlstore.Cond{})
		if err != nil {
			t.Fatal(err)
		}
		ops = append(ops, op)
	}
	if _, err := store.Propose(t.Context(), controlstore.Proposal{Ops: ops}); err != nil {
		t.Fatal(err)
	}
	if err := store.View(func(v controlstore.View) {
		p, err := NewProgramming(v, nil)
		if err != nil {
			t.Fatal(err)
		}
		first, err := p.Rollouts("eu")
		if err != nil || len(first) != 2 || first[0].ID < first[1].ID {
			t.Fatalf("the Rollouts of eu are %+v, %v", first, err)
		}
		// A condition is told from the very records that were read.
		first[0].State, first[1].State = RolloutFailed, RolloutFailed
		if c, err := p.In("prod", "eu", d); err != nil || c.Reason != ReasonRolloutFailed {
			t.Errorf("the Revision is %+v, %v", c, err)
		}
		if again, err := p.Rollouts("eu"); err != nil || &again[0] != &first[0] {
			t.Errorf("the Rollouts of eu were read again, %v", err)
		}
		if got, err := p.Rollouts("lab"); err != nil || len(got) != 0 {
			t.Errorf("a Cluster without Rollouts has %+v, %v", got, err)
		}
	}); err != nil {
		t.Fatal(err)
	}
}
