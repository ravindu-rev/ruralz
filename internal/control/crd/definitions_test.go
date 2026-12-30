// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package crd

import (
	"encoding/json"
	"fmt"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/ravindu-rev/ruralz/internal/config/diag"
	"github.com/ravindu-rev/ruralz/internal/control/audit"
	"github.com/ravindu-rev/ruralz/internal/control/fleet"
	"github.com/ravindu-rev/ruralz/internal/controlstore"
	"github.com/ravindu-rev/ruralz/internal/kube"
	"github.com/ravindu-rev/ruralz/pkg/config/v1alpha1"
)

// newControlRig returns a rig whose Watcher reads the control kinds.
func newControlRig(t *testing.T) *rig {
	t.Helper()
	r := newRig(t)
	r.bind(true)
	return r
}

// changed returns the changes of definitions the objects made, in the order
// they were applied: "Environment/prod", with a leading minus for a
// deletion, and "! RZ-CFG-006" for a set that was refused.
func (r *rig) changed() []string {
	r.t.Helper()
	var out []string
	if err := viewErr(r.store, func(v controlstore.View) error {
		for _, e := range v.AuditEntries() {
			var a audit.Entry
			if err := json.Unmarshal(e.Data, &a); err != nil {
				return err
			}
			if a.Action != audit.ActionDefinitionChanged {
				continue
			}
			if a.Actor != (audit.Actor{Kind: audit.ActorKubernetes, Name: "the Environment and Cluster objects"}) {
				r.t.Errorf("%s is by %+v", a.Target, a.Actor)
			}
			f := strings.Fields(a.Target)
			switch {
			case a.Result != audit.ResultSuccess:
				out = append(out, "! "+f[len(f)-1])
			case f[2] == "deleted":
				out = append(out, "-"+f[0]+"/"+f[1])
			default:
				out = append(out, f[0]+"/"+f[1])
			}
		}
		return nil
	}); err != nil {
		r.t.Fatal(err)
	}
	return out
}

// defines waits until as many definitions changed since the last call as
// it is given, and checks which.
func (r *rig) defines(want ...string) {
	r.t.Helper()
	var got []string
	r.until("the changes "+strings.Join(want, " "), func() bool {
		got = r.changed()[r.seen:]
		return len(got) >= len(want)
	})
	r.seen += len(got)
	if !slices.Equal(got, want) {
		r.t.Errorf("the objects changed %v, want %v", got, want)
	}
}

// still checks that no definition changes however long it takes.
func (r *rig) still() {
	r.t.Helper()
	r.quiet()
	r.defines()
}

// definitions returns every definition in force with its source's kind:
// "Environment/prod crd".
func (r *rig) definitions() []string {
	r.t.Helper()
	var out []string
	if err := viewErr(r.store, func(v controlstore.View) error {
		all, err := definitionsOf(v)
		for _, d := range all {
			out = append(out, d.id.Kind+"/"+d.id.Name+" "+string(d.source))
		}
		return err
	}); err != nil {
		r.t.Fatal(err)
	}
	return out
}

// environmentOf returns an Environment's record.
func (r *rig) environmentOf(name string) fleet.Environment {
	r.t.Helper()
	var e fleet.Environment
	if err := viewErr(r.store, func(v controlstore.View) (err error) {
		e, _, _, err = fleet.Get[fleet.Environment](v, fleet.BucketEnvironments, name)
		return err
	}); err != nil {
		r.t.Fatal(err)
	}
	return e
}

// standing returns how the objects' set is recorded to stand.
func (r *rig) standing() fleet.Definitions {
	r.t.Helper()
	var d fleet.Definitions
	if err := viewErr(r.store, func(v controlstore.View) (err error) {
		d, _, err = fleet.DefinitionsOf(v, fleet.SourceCRD)
		return err
	}); err != nil {
		r.t.Fatal(err)
	}
	return d
}

// promotions returns every definitions promotion, oldest first.
func (r *rig) promotions() []fleet.Promotion {
	r.t.Helper()
	var out []fleet.Promotion
	if err := viewErr(r.store, func(v controlstore.View) (err error) {
		out, err = fleet.Promotions(v, func(p fleet.Promotion) bool { return p.Kind == fleet.PromotionDefinitions })
		return err
	}); err != nil {
		r.t.Fatal(err)
	}
	return out
}

// end takes a promotion to a state as the Rollout engine does, applying its
// changes when it completes.
func (r *rig) end(p fleet.Promotion, state fleet.PromotionState) {
	r.t.Helper()
	p.State = state
	op, err := fleet.Put(fleet.BucketPromotions, p.ID, p, controlstore.Cond{})
	if err != nil {
		r.t.Fatal(err)
	}
	ops := []controlstore.Op{op}
	if state == fleet.PromotionComplete {
		applied, err := fleet.DefinitionOps(p.Changes, p.Source, r.clk.Now())
		if err != nil {
			r.t.Fatal(err)
		}
		ops = append(ops, applied...)
	}
	r.commit(ops...)
}

// says waits until a cluster-scoped object's condition begins with want.
func (r *rig) says(k v1alpha1.Kind, name, typ, want string) {
	r.t.Helper()
	r.until(string(k)+"/"+name+" "+typ+" "+want, func() bool { return strings.HasPrefix(r.api.condition(k, "", name, typ), want) })
}

// git is the source of what the Git source defined.
func git() fleet.Source { return fleet.Source{Kind: fleet.SourceGit} }

func TestControlKindsDefine(t *testing.T) {
	// Environment and Cluster objects become definitions, together, and each
	// change of the set changes what it changed.
	r := newControlRig(t)
	r.api.put(v1alpha1.KindCluster, "", "dev-eu", `{"environment":"dev","region":"eu"}`, "kubectl")
	r.api.put(v1alpha1.KindEnvironment, "", "dev", `{}`, "kubectl")
	r.api.put(v1alpha1.KindEnvironment, "", "staging", `{}`, "kubectl")
	r.api.put(v1alpha1.KindEnvironment, "", "prod", `{"promotion":{"from":"staging","requireApproval":true},"variables":{"HOST":"eu"}}`, "argocd")
	r.lead()
	r.defines("Environment/dev", "Environment/prod", "Environment/staging", "Cluster/dev-eu")
	if got, want := r.definitions(), []string{"Environment/dev crd", "Environment/prod crd", "Environment/staging crd", "Cluster/dev-eu crd"}; !slices.Equal(got, want) {
		t.Errorf("definitions %v, want %v", got, want)
	}
	if e := r.environmentOf("prod"); e.From() != "staging" || !e.RequiresApproval() || e.Spec.Variables["HOST"] != "eu" || authorsOf(fleet.Source{Authors: e.Authors}) != "argocd kubectl" {
		t.Errorf("prod is %+v, want what its object says by who changed the set", e)
	}
	r.says(v1alpha1.KindCluster, "dev-eu", typeProgrammed, "True Programmed: "+definedText)
	r.says(v1alpha1.KindEnvironment, "prod", typeAccepted, "True Accepted")
	r.says(v1alpha1.KindEnvironment, "prod", typeResolvedRefs, "True ResolvedRefs")

	// The set is committed and audited as a namespace's is, and recorded to
	// be in force.
	set, ok := r.objectSet("")
	want := []string{"argocd Environment and Cluster objects " + set.Source.Ref, "kubectl Environment and Cluster objects " + set.Source.Ref}
	if got := r.audits(); !ok || set.Source.Kind != fleet.SourceCRD || set.Source.Name != "" || !slices.Equal(got, want) {
		t.Errorf("recorded %+v and audited %v, want %v", set, got, want)
	}
	if d := r.standing(); d.InForce != set.Source.Ref || d.Source.Ref != set.Source.Ref || d.Code != "" || d.Promotion != "" {
		t.Errorf("the set stands as %+v, want it in force", d)
	}

	r.api.put(v1alpha1.KindCluster, "", "dev-eu", `{"environment":"dev","region":"eu-west"}`, "kubectl")
	r.defines("Cluster/dev-eu")
	r.api.remove(v1alpha1.KindCluster, "", "dev-eu")
	r.api.remove(v1alpha1.KindEnvironment, "", "dev")
	r.defines("-Cluster/dev-eu", "-Environment/dev")
	r.still()

	// A label is a change of the set, not of a definition.
	r.api.edit(v1alpha1.KindEnvironment, "", "staging", func(o *kube.Object) { o.Labels = map[string]string{"team": "shop"} })
	r.until("the audit entry of the label", func() bool { return len(r.audits()) >= 5 })
	r.still()
	if n := len(r.audits()); n != 5 {
		t.Errorf("%d audit entries for four changes, the first by two, want 5", n)
	}
	if set, _ := r.objectSet(""); r.standing().InForce != set.Source.Ref {
		t.Errorf("the set stands as %+v, want %s in force", r.standing(), set.Source.Ref)
	}

	// Without controlKinds the definitions stay in force.
	r.bind(false)
	r.api.remove(v1alpha1.KindEnvironment, "", "staging")
	r.still()
	if got, want := r.definitions(), []string{"Environment/prod crd", "Environment/staging crd"}; !slices.Equal(got, want) {
		t.Errorf("definitions %v once controlKinds is off, want %v", got, want)
	}
}

func TestEmptiedEnvironment(t *testing.T) {
	// An Environment whose variables or whose whole spec a server-side apply
	// empties says what one with {} there says, whether it is listed or
	// changes.
	r := newControlRig(t)
	r.api.put(v1alpha1.KindEnvironment, "", "staging", `{"variables":{"HOST":"eu"}}`, "flux")
	r.api.put(v1alpha1.KindEnvironment, "", "prod", `{"promotion":{"from":"staging"},"variables":null}`, "flux")
	r.lead()
	r.defines("Environment/prod", "Environment/staging")
	if e := r.environmentOf("prod"); e.From() != "staging" || len(e.Spec.Variables) != 0 {
		t.Errorf("prod is %+v, want its promotion and no variable", e)
	}
	r.says(v1alpha1.KindEnvironment, "prod", typeAccepted, "True Accepted")
	r.api.put(v1alpha1.KindEnvironment, "", "staging", `null`, "flux")
	r.defines("Environment/staging")
	if e := r.environmentOf("staging"); len(e.Spec.Variables) != 0 {
		t.Errorf("staging is %+v, want no variable", e)
	}
	r.says(v1alpha1.KindEnvironment, "staging", typeAccepted, "True Accepted")
}

func TestNoControlObjectsDeleteNothing(t *testing.T) {
	// Turning controlKinds on in a cluster without objects changes nothing;
	// a new leader finds the definitions it made in force.
	r := newControlRig(t)
	r.environment("prod")
	r.lead()
	r.still()
	if _, ok := r.objectSet(""); ok || len(r.definer.called()) != 0 {
		t.Error("an empty set was recorded or handed over")
	}
	r.api.put(v1alpha1.KindEnvironment, "", "dev", `{}`, "kubectl")
	r.defines("Environment/dev")
	r.quiet()
	proposals := r.store.Proposals
	r.unlead()
	r.w = r.watcher()
	r.lead()
	r.still()
	if n := r.store.Proposals - proposals; n != 0 {
		t.Errorf("%d proposals by a new leader that finds nothing changed", n)
	}
}

func TestDefinitionsAreAppliedTogether(t *testing.T) {
	// One object with an error holds every change back. The object says what
	// is wrong, the others that they wait for it, and the record of the set
	// names both, for whoever asks Ruralz Control.
	const (
		ok       = "True Accepted"
		resolved = "True ResolvedRefs"
	)
	for _, tc := range []struct {
		name string
		// objects are the changed objects beside Environment staging.
		objects map[string]string
		// want is what Accepted and ResolvedRefs of an object begin with.
		want map[string][2]string
		// first is the error the others name.
		first string
	}{
		{"unknown field", map[string]string{"Environment/prod": `{"overlays":"prod"}`}, map[string][2]string{
			"Environment/prod":    {"False InvalidSpec: RZ-CFG-006 at spec.overlays: ", "Unknown NotChecked: " + notAcceptedText},
			"Environment/staging": {ok, resolved},
		}, "Environment/prod: RZ-CFG-006"},
		{"missing field", map[string]string{"Cluster/prod-eu": ``}, map[string][2]string{
			"Cluster/prod-eu": {"False InvalidSpec: RZ-CFG-005", "Unknown NotChecked"},
		}, "Cluster/prod-eu: RZ-CFG-005"},
		{"missing Environment", map[string]string{"Cluster/prod-eu": `{"environment":"stagin"}`}, map[string][2]string{
			"Cluster/prod-eu":     {ok, `False RefNotFound: RZ-CFG-009 at spec.environment: Environment "stagin" not found (did you mean "staging"?)`},
			"Environment/staging": {ok, resolved},
		}, "Cluster/prod-eu: RZ-CFG-009"},
		{"missing from", map[string]string{"Environment/prod": `{"promotion":{"from":"qa"}}`}, map[string][2]string{
			"Environment/prod": {ok, `False RefNotFound: RZ-CFG-009 at spec.promotion.from: Environment "qa" not found`},
		}, "Environment/prod: RZ-CFG-009"},
		{"promotion cycle", map[string]string{"Environment/a": `{"promotion":{"from":"b"}}`, "Environment/b": `{"promotion":{"from":"a"}}`, "Environment/c": `{"promotion":{"from":"b"}}`}, map[string][2]string{
			"Environment/a": {"False InvalidSpec: RZ-CFG-022 at spec.promotion.from: promotion cycle: a -> b -> a (promotion.from chains must end at an Environment without a promotion)", "Unknown NotChecked"},
			"Environment/b": {"False InvalidSpec: RZ-CFG-022 at spec.promotion.from: promotion cycle: b -> a -> b (", "Unknown NotChecked"},
			"Environment/c": {ok, resolved},
		}, "Environment/a: RZ-CFG-022"},
		{"promotes from itself", map[string]string{"Environment/a": `{"promotion":{"from":"a"}}`}, map[string][2]string{
			"Environment/a": {"False InvalidSpec: RZ-CFG-022 at spec.promotion.from: promotion cycle: a -> a (", "Unknown NotChecked"},
		}, "Environment/a: RZ-CFG-022"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			r := newControlRig(t)
			r.api.put(v1alpha1.KindEnvironment, "", "staging", `{}`, "kubectl")
			r.lead()
			r.defines("Environment/staging")
			r.says(v1alpha1.KindEnvironment, "staging", typeProgrammed, "True Programmed")
			before := r.standing()

			r.api.put(v1alpha1.KindEnvironment, "", "sound", `{}`, "kubectl")
			for id, spec := range tc.objects {
				k, name, _ := strings.Cut(id, "/")
				r.api.put(v1alpha1.Kind(k), "", name, spec, "kubectl")
			}
			for id, want := range tc.want {
				k, name, _ := strings.Cut(id, "/")
				r.says(v1alpha1.Kind(k), name, typeAccepted, want[0])
				r.says(v1alpha1.Kind(k), name, typeResolvedRefs, want[1])
			}
			r.says(v1alpha1.KindEnvironment, "sound", typeProgrammed, "False RolloutPending: The definitions stay as they are, the objects have errors: "+tc.first)
			r.says(v1alpha1.KindEnvironment, "staging", typeProgrammed, "True Programmed")
			about, code, _ := strings.Cut(tc.first, ": ")
			r.defines("! " + code)
			r.still()
			d := r.standing()
			var found diag.List
			if err := json.Unmarshal(d.Diagnostics, &found); err != nil || d.Code != code || d.InForce != before.InForce || d.Source.Ref == before.Source.Ref {
				t.Fatalf("the set stands as %+v, %v", d, err)
			}
			if f := found[0]; f.Code != code || f.File != "" || f.Line != 0 || f.Resource == nil || f.Resource.Kind+"/"+f.Resource.Name != about {
				t.Errorf("the record's first error is %+v, want %s without a file", f, tc.first)
			}

			// The change that mends the set applies all of it.
			for id := range tc.objects {
				k, name, _ := strings.Cut(id, "/")
				r.api.remove(v1alpha1.Kind(k), "", name)
			}
			r.defines("Environment/sound")
			if d := r.standing(); d.Code != "" || len(d.Diagnostics) != 0 || d.InForce != d.Source.Ref {
				t.Errorf("the mended set stands as %+v", d)
			}
		})
	}
}

func TestDefinitionsOfOtherSources(t *testing.T) {
	// A name another source defined is its own: the object is refused, and
	// the others apply, which may name what the other source defined.
	r := newControlRig(t)
	r.environment("prod")
	r.api.put(v1alpha1.KindEnvironment, "", "prod", `{"overlay":"mine"}`, "kubectl")
	r.api.put(v1alpha1.KindCluster, "", "prod-us", `{"environment":"prod"}`, "kubectl")
	r.lead()
	r.defines("Cluster/prod-us")
	const held = "Another source, of kind git, defines this Environment"
	r.says(v1alpha1.KindEnvironment, "prod", typeAccepted, "False InvalidSpec: "+held)
	r.says(v1alpha1.KindEnvironment, "prod", typeResolvedRefs, "Unknown NotChecked")
	r.says(v1alpha1.KindEnvironment, "prod", typeProgrammed, "False RolloutPending: "+held)
	r.says(v1alpha1.KindCluster, "prod-us", typeProgrammed, "True Programmed")

	// Even an object with an error of its own holds nothing back then.
	r.api.put(v1alpha1.KindEnvironment, "", "prod", `{"nonsense":1}`, "kubectl")
	r.api.put(v1alpha1.KindEnvironment, "", "dev", `{}`, "kubectl")
	r.defines("Environment/dev")

	// Once the other source lets go of the name the object defines it, and
	// what is wrong with it is the set's.
	r.commit(controlstore.Delete{Bucket: fleet.BucketEnvironments, Key: "prod"}, controlstore.Delete{Bucket: fleet.BucketClusters, Key: "prod-eu"})
	r.defines("! RZ-CFG-006")
	r.api.put(v1alpha1.KindEnvironment, "", "prod", `{}`, "kubectl")
	r.defines("Environment/prod")
	r.says(v1alpha1.KindEnvironment, "prod", typeProgrammed, "True Programmed")
}

func TestDefinitionsOfAStoppedSource(t *testing.T) {
	// What a source that no longer runs defined stays in force. The objects
	// take over what they define too, behind the gates in force, delete none
	// of the others, and may not take away what those name.
	r := newControlRig(t)
	r.environment("prod", "qa")
	r.put(fleet.BucketEnvironments, "gated", fleet.Environment{Name: "gated", Spec: v1alpha1.EnvironmentSpec{Promotion: &v1alpha1.Promotion{From: "qa"}}, Source: git()})
	waiting := fleet.Promotion{ID: "00000001", Kind: fleet.PromotionDefinitions, Source: git(), State: fleet.PromotionAwaitingApproval}
	r.put(fleet.BucketPromotions, waiting.ID, waiting)
	r.api.put(v1alpha1.KindEnvironment, "", "prod", `{}`, "kubectl")
	r.api.put(v1alpha1.KindEnvironment, "", "gated", `{}`, "kubectl")
	r.api.put(v1alpha1.KindEnvironment, "", "dev", `{}`, "kubectl")
	r.lead()
	r.defines("Environment/dev")
	r.says(v1alpha1.KindEnvironment, "prod", typeAccepted, "False InvalidSpec: Another source")
	r.still()

	r.mu.Lock()
	r.noGit = true
	r.mu.Unlock()
	r.commit(controlstore.Put{Bucket: "test", Key: "configuration", Value: []byte("reloaded")})
	r.defines("Environment/prod")
	r.says(v1alpha1.KindEnvironment, "prod", typeAccepted, "True Accepted")
	r.says(v1alpha1.KindEnvironment, "prod", typeProgrammed, "True Programmed")
	r.says(v1alpha1.KindEnvironment, "gated", typeProgrammed, "False RolloutPending: The change relaxes a gate and awaits approval")
	r.still()
	want := []string{"Environment/dev crd", "Environment/gated git", "Environment/prod crd", "Environment/qa git", "Cluster/prod-eu git", "Cluster/qa-eu git"}
	if got := r.definitions(); !slices.Equal(got, want) {
		t.Errorf("definitions %v, want %v", got, want)
	}
	ps := r.promotions()
	if len(ps) != 2 || ps[0].State != fleet.PromotionReplaced || ps[1].Source.Kind != fleet.SourceCRD || len(ps[1].Changes) != 1 || !slices.Equal(ps[1].Changes[0].Relaxes, []string{"spec.promotion.from"}) {
		t.Fatalf("the promotions are %+v, want the Git source's replaced by one that takes gated over", ps)
	}
	r.end(ps[1], fleet.PromotionComplete)
	r.says(v1alpha1.KindEnvironment, "gated", typeProgrammed, "True Programmed")
	r.until("the set to be in force", func() bool { d := r.standing(); return d.InForce == d.Source.Ref })

	// The Cluster of the stopped source names prod.
	r.api.remove(v1alpha1.KindEnvironment, "", "prod")
	r.api.remove(v1alpha1.KindEnvironment, "", "dev")
	r.defines("-Environment/dev")
	r.until("the record", func() bool { return len(r.logs.lines("definitions kept")) > 0 })
	r.still()
}

func TestStoppedSourceHasNothingWaiting(t *testing.T) {
	// What the Git source had waiting for approval is withdrawn once it no
	// longer runs, though the objects change nothing.
	r := newControlRig(t)
	r.api.put(v1alpha1.KindEnvironment, "", "dev", `{}`, "kubectl")
	r.lead()
	r.defines("Environment/dev")
	r.put(fleet.BucketPromotions, "00000001", fleet.Promotion{ID: "00000001", Kind: fleet.PromotionDefinitions, Source: git(), State: fleet.PromotionAwaitingApproval})
	r.still()
	if p := r.promotions()[0]; p.State != fleet.PromotionAwaitingApproval {
		t.Errorf("what the Git source has waiting is %s while it runs", p.State)
	}
	r.mu.Lock()
	r.noGit = true
	r.mu.Unlock()
	r.commit(controlstore.Put{Bucket: "test", Key: "configuration", Value: []byte("reloaded")})
	r.until("the promotion to be withdrawn", func() bool { return r.promotions()[0].State == fleet.PromotionReplaced })
	r.still()
}

func TestEnvironmentAnotherSourceNamesIsKept(t *testing.T) {
	// Deleting the object of an Environment that a Cluster or an Environment
	// of another source names would break that source's definitions: it
	// stays in force until they let go of it.
	r := newControlRig(t)
	r.api.put(v1alpha1.KindEnvironment, "", "dev", `{}`, "kubectl")
	r.api.put(v1alpha1.KindEnvironment, "", "qa", `{}`, "kubectl")
	r.lead()
	r.defines("Environment/dev", "Environment/qa")
	r.put(fleet.BucketClusters, "dev-eu", fleet.Cluster{Name: "dev-eu", Spec: v1alpha1.ClusterSpec{Environment: "dev"}, Source: git()})
	r.put(fleet.BucketEnvironments, "prod", fleet.Environment{Name: "prod", Spec: v1alpha1.EnvironmentSpec{Promotion: &v1alpha1.Promotion{From: "qa"}}, Source: git()})
	r.api.remove(v1alpha1.KindEnvironment, "", "dev")
	r.api.remove(v1alpha1.KindEnvironment, "", "qa")
	r.until("the record", func() bool { return len(r.logs.lines("definitions kept")) > 0 })
	r.still()
	if lines := r.logs.lines("definitions kept"); len(lines) != 1 || !strings.Contains(lines[0], "Environment/dev, Environment/qa") {
		t.Errorf("log %v, want one record of both", lines)
	}
	r.commit(controlstore.Delete{Bucket: fleet.BucketClusters, Key: "dev-eu"})
	r.defines("-Environment/dev")
}

func TestChangeThatRelaxesAGateWaits(t *testing.T) {
	// What relaxes a gate is queued for approval once: the object says so,
	// and neither this leader nor the next asks again, once it was rejected
	// either. The rest of the set applies.
	r := newControlRig(t)
	r.api.put(v1alpha1.KindEnvironment, "", "dev", `{}`, "kubectl")
	r.api.put(v1alpha1.KindEnvironment, "", "prod", `{"promotion":{"from":"dev","requireApproval":true}}`, "kubectl")
	r.lead()
	r.defines("Environment/dev", "Environment/prod")
	r.api.put(v1alpha1.KindEnvironment, "", "prod", `{"promotion":{"from":"dev"}}`, "argocd")
	r.api.put(v1alpha1.KindCluster, "", "dev-eu", `{"environment":"dev"}`, "kubectl")
	r.defines("Cluster/dev-eu")
	r.says(v1alpha1.KindEnvironment, "prod", typeProgrammed, "False RolloutPending: The change relaxes a gate and awaits approval")
	r.says(v1alpha1.KindEnvironment, "prod", typeAccepted, "True Accepted")
	r.says(v1alpha1.KindCluster, "dev-eu", typeProgrammed, "True Programmed")
	r.still()
	r.unlead()
	r.w = r.watcher()
	r.lead()
	r.still()
	ps := r.promotions()
	if len(ps) != 1 || ps[0].State != fleet.PromotionAwaitingApproval || ps[0].Needs != 2 || !slices.Equal(ps[0].Changes[0].Relaxes, []string{"spec.promotion.requireApproval"}) || r.standing().Promotion != ps[0].ID {
		t.Fatalf("the promotions are %+v, want one of prod that waits", ps)
	}
	if !r.environmentOf("prod").RequiresApproval() {
		t.Error("prod's gate went before the approval")
	}

	r.end(ps[0], fleet.PromotionRejected)
	r.says(v1alpha1.KindEnvironment, "prod", typeProgrammed, "False RolloutPending: The change relaxes a gate and was rejected")
	r.still()
	if ps = r.promotions(); len(ps) != 1 {
		t.Errorf("a rejected change was queued again: %+v", ps)
	}

	// An operator who asks again gets another promotion: any change of the
	// object is one.
	r.api.edit(v1alpha1.KindEnvironment, "", "prod", func(o *kube.Object) { o.Annotations = map[string]string{"ask": "again"} })
	r.says(v1alpha1.KindEnvironment, "prod", typeProgrammed, "False RolloutPending: The change relaxes a gate and awaits approval")
	if ps = r.promotions(); len(ps) != 2 {
		t.Fatalf("%d promotions after the object changed, want 2", len(ps))
	}
	if got := authorsOf(ps[1].Source); got != "argocd kubectl" {
		t.Errorf("the second promotion is by %q, want everyone who changed the set since the one in force", got)
	}

	// Approved, the definitions are applied by the code that runs promotions.
	r.end(ps[1], fleet.PromotionComplete)
	r.says(v1alpha1.KindEnvironment, "prod", typeProgrammed, "True Programmed")
	r.until("the set to be in force", func() bool { d := r.standing(); return d.InForce == d.Source.Ref && d.Promotion == "" })
	r.still()
	if n := len(r.promotions()); n != 2 {
		t.Errorf("%d promotions in the end, want 2", n)
	}
}

func TestLoosenedExternalGateWaits(t *testing.T) {
	// A Cluster object that drops an external gate waits for its approval as
	// an Environment object does that drops a promotion gate, while one that
	// makes the gate stricter applies.
	const spec = `{"environment":"prod","rollout":{"strategy":"canary","gates":[%s]}}`
	gate := func(most string) string {
		return `{"name":"errors","prometheus":{"query":"e"},"threshold":{"max":` + most + `},"interval":"30s"}`
	}
	r := newControlRig(t)
	r.api.put(v1alpha1.KindEnvironment, "", "prod", `{}`, "kubectl")
	r.api.put(v1alpha1.KindCluster, "", "prod-eu", fmt.Sprintf(spec, gate("0.5")), "kubectl")
	r.lead()
	r.defines("Environment/prod", "Cluster/prod-eu")
	r.api.put(v1alpha1.KindCluster, "", "prod-eu", fmt.Sprintf(spec, gate("0.1")), "kubectl")
	r.defines("Cluster/prod-eu")
	r.api.put(v1alpha1.KindCluster, "", "prod-eu", fmt.Sprintf(spec, ""), "kubectl")
	r.says(v1alpha1.KindCluster, "prod-eu", typeProgrammed, "False RolloutPending: The change relaxes a gate and awaits approval")
	ps := r.promotions()
	if len(ps) != 1 || ps[0].State != fleet.PromotionAwaitingApproval || !slices.Equal(ps[0].Changes[0].Relaxes, []string{"spec.rollout.gates[errors]"}) {
		t.Fatalf("the promotions are %+v, want one of prod-eu that waits", ps)
	}
	r.end(ps[0], fleet.PromotionComplete)
	r.says(v1alpha1.KindCluster, "prod-eu", typeProgrammed, "True Programmed")
	r.still()
}

func TestChangeTakenBackIsWithdrawn(t *testing.T) {
	// Taking a change back that waits for approval withdraws it, though the
	// set then changes nothing.
	r := newControlRig(t)
	const gate = `{"promotion":{"from":"dev"}}`
	r.api.put(v1alpha1.KindEnvironment, "", "dev", `{}`, "kubectl")
	r.api.put(v1alpha1.KindEnvironment, "", "prod", gate, "kubectl")
	r.lead()
	r.defines("Environment/dev", "Environment/prod")
	r.api.put(v1alpha1.KindEnvironment, "", "prod", `{}`, "kubectl")
	r.says(v1alpha1.KindEnvironment, "prod", typeProgrammed, "False RolloutPending: The change relaxes a gate and awaits approval")
	r.api.put(v1alpha1.KindEnvironment, "", "prod", gate, "kubectl")
	r.says(v1alpha1.KindEnvironment, "prod", typeProgrammed, "True Programmed")
	r.until("the promotion to be withdrawn", func() bool { return r.promotions()[0].State == fleet.PromotionReplaced })
	r.still()
}

func TestDefineIsTriedAgain(t *testing.T) {
	// A Definer that fails is asked again with backoff, one that took the
	// changes is not, though it has not applied them yet.
	r := newControlRig(t)
	r.api.put(v1alpha1.KindEnvironment, "", "dev", `{}`, "kubectl")
	r.definer.errs = []error{errDown, errDown}
	r.lead()
	r.awaitDue(Window)
	r.clk.Advance(Window)
	r.wait("the first attempt", func() bool { return len(r.definer.called()) == 1 })
	r.clk.Advance(RetryMin - time.Millisecond)
	if n := len(r.definer.called()); n != 1 {
		t.Errorf("%d attempts before the backoff passed, want 1", n)
	}
	r.says(v1alpha1.KindEnvironment, "dev", typeProgrammed, "True Programmed")
	r.defines("Environment/dev")
	if n := len(r.logs.lines("kubernetes object set not applied")); n != 1 {
		t.Errorf("%d records of one cause, want 1", n)
	}

	r.quiet()
	r.definer.mu.Lock()
	r.definer.lost = true
	r.definer.mu.Unlock()
	before := len(r.definer.called())
	r.api.put(v1alpha1.KindEnvironment, "", "qa", `{}`, "kubectl")
	r.says(v1alpha1.KindEnvironment, "qa", typeProgrammed, "False RolloutPending: The change is not applied yet")
	r.commit(controlstore.Put{Bucket: "test", Key: "x", Value: []byte("1")})
	r.still()
	if n := len(r.definer.called()) - before; n != 1 {
		t.Errorf("a set that was taken is handed over %d times, want once", n)
	}
}

func TestTooManyControlObjects(t *testing.T) {
	r := newControlRig(t)
	r.w.max.objects = 2
	for i := range 4 {
		r.api.put(v1alpha1.KindEnvironment, "", fmt.Sprintf("e%d", i), `{}`, "kubectl")
	}
	r.lead()
	const over = ": RZ-CFG-001: there are more than 2 Environment and Cluster objects"
	r.says(v1alpha1.KindEnvironment, "e0", typeAccepted, "Unknown NotChecked"+over)
	r.says(v1alpha1.KindEnvironment, "e0", typeResolvedRefs, "Unknown NotChecked"+over)
	r.says(v1alpha1.KindEnvironment, "e0", typeProgrammed, "False RolloutPending: The definitions stay as they are, the objects have errors"+over)
	r.defines("! RZ-CFG-001")
	r.still()
	if d := r.standing(); d.Code != "RZ-CFG-001" || !strings.Contains(string(d.Diagnostics), "there are more than 2 Environment and Cluster objects") {
		t.Errorf("the set stands as %+v", d)
	}
}

func TestDefinitionTheRecordCannotHold(t *testing.T) {
	// The applier refuses what no record of the Control Store holds: the
	// object says so, the others that they wait for it.
	r := newControlRig(t)
	r.api.put(v1alpha1.KindEnvironment, "", "large", `{"variables":{"BIG":"`+strings.Repeat("x", 300<<10)+`"}}`, "kubectl")
	r.api.put(v1alpha1.KindEnvironment, "", "small", `{}`, "kubectl")
	r.lead()
	r.defines("! RZ-CFG-001")
	r.says(v1alpha1.KindEnvironment, "large", typeAccepted, "False InvalidSpec: RZ-CFG-001: the definition holds more than 256 KiB of JSON")
	r.says(v1alpha1.KindEnvironment, "small", typeAccepted, "True Accepted")
	r.says(v1alpha1.KindEnvironment, "small", typeProgrammed, "False RolloutPending: The definitions stay as they are, the objects have errors: Environment/large: RZ-CFG-001")
	r.still()
	r.api.put(v1alpha1.KindEnvironment, "", "large", `{}`, "kubectl")
	r.defines("Environment/large", "Environment/small")
	r.says(v1alpha1.KindEnvironment, "large", typeProgrammed, "True Programmed")
}

func TestRefusalWhoseReasonIsGone(t *testing.T) {
	// The Git source deletes an Environment while an object that names it is
	// applied, and defines it again: the set is handed over anew, though it
	// is what it was.
	r := newControlRig(t)
	r.environment("prod")
	r.api.put(v1alpha1.KindCluster, "", "prod-us", `{"environment":"prod"}`, "kubectl")
	r.definer.before = func() { r.commit(controlstore.Delete{Bucket: fleet.BucketEnvironments, Key: "prod"}) }
	r.lead()
	r.defines("! RZ-CFG-009")
	r.says(v1alpha1.KindCluster, "prod-us", typeResolvedRefs, "False RefNotFound: RZ-CFG-009")
	r.environment("prod")
	r.defines("Cluster/prod-us")
	r.says(v1alpha1.KindCluster, "prod-us", typeResolvedRefs, "True ResolvedRefs")
	r.says(v1alpha1.KindCluster, "prod-us", typeProgrammed, "True Programmed")
	r.still()
}

func TestOverlayOfAnObject(t *testing.T) {
	// An empty overlay is one the Bundle has not, and none is that of the
	// Environment's name: the definition tells them apart as a file's does.
	r := newControlRig(t)
	r.api.put(v1alpha1.KindEnvironment, "", "dev", `{"overlay":""}`, "kubectl")
	r.lead()
	r.defines("Environment/dev")
	if in := r.environmentOf("dev").Inputs(); in.Overlay == nil || *in.Overlay != "" {
		t.Errorf("an empty overlay is read as %+v", in)
	}
	r.still()
	r.api.put(v1alpha1.KindEnvironment, "", "dev", `{}`, "kubectl")
	r.defines("Environment/dev")
	if in := r.environmentOf("dev").Inputs(); in.Overlay != nil {
		t.Errorf("no overlay is read as %q", *in.Overlay)
	}
	r.api.put(v1alpha1.KindEnvironment, "", "dev", `{"overlay":"lab"}`, "kubectl")
	r.defines("Environment/dev")
	if e := r.environmentOf("dev"); *e.Inputs().Overlay != "lab" || e.OverlayAt != nil {
		t.Errorf("an overlay is read as %+v at %+v, want no place in a file", e.Spec, e.OverlayAt)
	}
	r.still()
}

func TestDefinitionChangesAreInOrder(t *testing.T) {
	// Definers and promotions read the changes by kind, then name, whatever
	// the API server lists first and whichever a change deletes.
	r := newControlRig(t)
	// handed returns the changes of each set that changes something: once
	// they are applied, the same set is handed over without any.
	handed := func() []string {
		var out []string
		for _, call := range r.definer.called() {
			var changes []string
			for _, c := range call.changes {
				changes = append(changes, string(c.Kind)+"/"+c.Name)
			}
			if len(changes) > 0 {
				out = append(out, strings.Join(changes, " "))
			}
		}
		return out
	}
	for _, name := range []string{"b", "c", "a"} {
		r.api.put(v1alpha1.KindEnvironment, "", name, `{}`, "kubectl")
		r.api.put(v1alpha1.KindCluster, "", name, `{"environment":"`+name+`"}`, "kubectl")
	}
	r.lead()
	r.until("the first set", func() bool { return len(handed()) == 1 })
	if got, want := handed()[0], "Cluster/a Cluster/b Cluster/c Environment/a Environment/b Environment/c"; got != want {
		t.Errorf("the first set changes %s, want %s", got, want)
	}

	r.api.remove(v1alpha1.KindCluster, "", "a")
	r.api.put(v1alpha1.KindCluster, "", "d", `{"environment":"b"}`, "kubectl")
	r.api.put(v1alpha1.KindEnvironment, "", "b", `{"variables":{"HOST":"eu"}}`, "kubectl")
	r.api.remove(v1alpha1.KindEnvironment, "", "a")
	r.until("the second set", func() bool { return len(handed()) == 2 })
	if got, want := handed()[1], "Cluster/a Cluster/d Environment/a Environment/b"; got != want {
		t.Errorf("the second set changes %s, want %s", got, want)
	}
}

func TestClusterMovesWithItsDuration(t *testing.T) {
	// A definition holds the values of its object in the Go types: a
	// duration and a percentage read as in a control/ file.
	r := newControlRig(t)
	r.api.put(v1alpha1.KindEnvironment, "", "prod", `{}`, "kubectl")
	r.api.put(v1alpha1.KindCluster, "", "prod-eu", `{"environment":"prod","rollout":{"strategy":"canary","canary":{"percent":25,"bake":"10m"},"autoRollback":false}}`, "kubectl")
	r.lead()
	r.defines("Environment/prod", "Cluster/prod-eu")
	var c fleet.Cluster
	if err := viewErr(r.store, func(v controlstore.View) (err error) {
		c, _, _, err = fleet.Get[fleet.Cluster](v, fleet.BucketClusters, "prod-eu")
		return err
	}); err != nil {
		t.Fatal(err)
	}
	if c.Strategy() != v1alpha1.RolloutStrategyCanary || c.CanaryPercent() != 25 || c.CanaryBake() != 10*time.Minute || c.AutoRollback() {
		t.Errorf("the Cluster is %+v, want what its object says", c.Spec)
	}
}
