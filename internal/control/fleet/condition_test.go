// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package fleet

import (
	"encoding/json"
	"fmt"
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
		if (c.Status == ConditionTrue) != (c.Reason == c.Type) {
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
// ResolvedRefs, those of the resources that are asked for alone.
func TestSpecConditions(t *testing.T) {
	const (
		field     = `{"code":"RZ-CFG-006","severity":"error","resource":{"kind":"Route","name":"orders"},"path":["spec","mach"],"message":"unknown field"}`
		reference = `{"code":"RZ-CFG-009","severity":"error","resource":{"kind":"Route","name":"orders"},"path":["spec","upstreams",{"name":"x"}],"message":"no Upstream x"}`
		guardrail = `{"code":"RZ-CFG-019","severity":"error","resource":{"kind":"Route","name":"pay"},"path":["spec"],"message":"not overridable"}`
		digest    = `{"code":"RZ-CFG-021","severity":"error","resource":{"kind":"Plugin","name":"geo"},"path":["spec","image"],"message":"no digest"}`
		schema    = `{"code":"RZ-CFG-021","severity":"error","resource":{"kind":"Plugin","name":"geo"},"path":["spec","configSchema"],"message":"a bad schema"}`
		warning   = `{"code":"RZ-CFG-013","severity":"warning","resource":{"kind":"Route","name":"orders"},"path":["spec"],"message":"a secret?"}`
		file      = `{"code":"RZ-CFG-001","severity":"error","message":"not YAML"}`
	)
	orders := func(kind, name string) bool { return kind == "Route" && name == "orders" }
	for _, tt := range []struct {
		name, diagnostics string
		keep              func(kind, name string) bool
		want              string
	}{
		{"nothing", "", nil, "Accepted=Accepted ResolvedRefs=ResolvedRefs"},
		{"a warning", "[" + warning + "]", nil, "Accepted=Accepted ResolvedRefs=ResolvedRefs"},
		{"an unknown field", "[" + field + "]", nil, "Accepted=InvalidSpec(RZ-CFG-006: unknown field) ResolvedRefs=ResolvedRefs"},
		{"a missing reference", "[" + reference + "]", nil, "Accepted=Accepted ResolvedRefs=RefNotFound(RZ-CFG-009: no Upstream x)"},
		{"a guardrail", "[" + guardrail + "," + field + "]", nil, "Accepted=GuardrailViolation(RZ-CFG-019: not overridable) ResolvedRefs=ResolvedRefs"},
		{"an image without a digest", "[" + digest + "]", nil, "Accepted=Accepted ResolvedRefs=PluginDigestMissing(RZ-CFG-021: no digest)"},
		{"another fault of a Plugin", "[" + schema + "]", nil, "Accepted=InvalidSpec(RZ-CFG-021: a bad schema) ResolvedRefs=ResolvedRefs"},
		{"a file", "[" + file + "]", nil, "Accepted=InvalidSpec(RZ-CFG-001: not YAML) ResolvedRefs=ResolvedRefs"},
		{"the first of each", "[" + field + "," + file + "," + reference + "," + digest + "]", nil, "Accepted=InvalidSpec(RZ-CFG-006: unknown field) ResolvedRefs=RefNotFound(RZ-CFG-009: no Upstream x)"},
		{"another resource", "[" + guardrail + "," + digest + "," + file + "]", orders, "Accepted=Accepted ResolvedRefs=ResolvedRefs"},
		{"this resource", "[" + guardrail + "," + reference + "]", orders, "Accepted=Accepted ResolvedRefs=RefNotFound(RZ-CFG-009: no Upstream x)"},
	} {
		got, err := SpecConditions(json.RawMessage(tt.diagnostics), tt.keep)
		if err != nil || describe(got) != tt.want {
			t.Errorf("%s: %s, %v, want %s", tt.name, describe(got), err, tt.want)
		}
	}
	if _, err := SpecConditions(json.RawMessage("{"), nil); err == nil {
		t.Error("broken diagnostics gave conditions")
	}
}

// TestProgrammed follows a Revision's newest Rollout in each Cluster of its
// Environment, in the order a promotion takes them.
func TestProgrammed(t *testing.T) {
	clk := clocktest.New(time.Date(2026, 12, 1, 12, 0, 0, 0, time.UTC))
	d, other := controlstore.Sum([]byte("a")), controlstore.Sum([]byte("b"))
	for _, tt := range []struct {
		name     string
		clusters []string
		// rollouts are CLUSTER STATE of d, oldest first, and one of the
		// other Revision when a star follows. What stopped one follows a
		// colon, after "revert " while it reverts.
		rollouts []string
		want     string
	}{
		{"no Cluster", nil, nil, "Programmed=RolloutPending(Environment prod has no Cluster)"},
		{"no Rollout", []string{"eu"}, nil, "Programmed=RolloutPending(the Rollout to Cluster eu is pending)"},
		{"another Revision's", []string{"eu"}, []string{"eu complete*"}, "Programmed=RolloutPending(the Rollout to Cluster eu is pending)"},
		{"complete everywhere", []string{"eu", "us"}, []string{"eu complete", "us complete"}, "Programmed=Programmed"},
		{"complete before the next", []string{"eu"}, []string{"eu complete", "eu complete*"}, "Programmed=Programmed"},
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
		put(BucketClusters, "dev-1", Cluster{Name: "dev-1", Spec: v1alpha1.ClusterSpec{Environment: "dev"}})
		for _, c := range tt.clusters {
			put(BucketClusters, c, Cluster{Name: c, Spec: v1alpha1.ClusterSpec{Environment: "prod"}})
		}
		for i, r := range tt.rollouts {
			cluster, state, _ := strings.Cut(r, " ")
			state, code, _ := strings.Cut(state, ":")
			state, of := strings.CutSuffix(state, "*")
			rec := Rollout{ID: fmt.Sprintf("01J%023d", i), Cluster: cluster, Environment: "prod", Digest: d, State: RolloutState(state)}
			if c, reverts := strings.CutPrefix(code, "revert "); reverts {
				code, rec.Revert = c, &Revert{At: clk.Now()}
			}
			if rec.Code = code; code != "" {
				rec.Reason = "refused with " + code
			}
			if of {
				rec.Digest = other
			}
			put(BucketRollouts, Key(cluster, rec.ID), rec)
		}
		if _, err := store.Propose(t.Context(), controlstore.Proposal{Ops: ops}); err != nil {
			t.Fatal(err)
		}
		if err := store.View(func(v controlstore.View) {
			got, err := Programmed(v, "prod", d)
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
		got, err := Conditions(v, b)
		if want := "Accepted=InvalidSpec(RZ-CFG-006: unknown field) ResolvedRefs=ResolvedRefs Programmed=RolloutPending(commit c1 has no Revision)"; err != nil || describe(got) != want {
			t.Errorf("a failed build has %s, %v, want %s", describe(got), err, want)
		}
		b.Digest, b.Code, b.Diagnostics = controlstore.Sum([]byte("a")), "", nil
		got, err = Conditions(v, b)
		if want := "Accepted=Accepted ResolvedRefs=ResolvedRefs Programmed=RolloutPending(Environment prod has no Cluster)"; err != nil || describe(got) != want {
			t.Errorf("a recorded build has %s, %v, want %s", describe(got), err, want)
		}
	}); err != nil {
		t.Fatal(err)
	}
}
