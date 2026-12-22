// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package crd

import (
	"cmp"
	"fmt"
	"maps"
	"slices"
	"strings"
	"testing"
	"time"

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

// defines waits until the Definer was called n times and returns the last
// call's changes: "Environment/prod", a deletion with a leading minus.
func (r *rig) defines(n int) string {
	r.t.Helper()
	r.until(fmt.Sprintf("definition change %d", n), func() bool { return len(r.definer.called()) >= n })
	calls := r.definer.called()
	if len(calls) != n {
		r.t.Fatalf("%d definition changes, want %d", len(calls), n)
	}
	if n == 0 {
		return ""
	}
	var out []string
	for _, c := range calls[n-1] {
		name := string(c.Kind) + "/" + c.Name
		if c.Environment == nil && c.Cluster == nil {
			name = "-" + name
		}
		out = append(out, name)
	}
	return strings.Join(out, " ")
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

// says waits until a cluster-scoped object's condition begins with want.
func (r *rig) says(k v1alpha1.Kind, name, typ, want string) {
	r.t.Helper()
	r.until(string(k)+"/"+name+" "+typ+" "+want, func() bool { return strings.HasPrefix(r.api.condition(k, "", name, typ), want) })
}

func TestControlKindsDefine(t *testing.T) {
	// Environment and Cluster objects become definitions, together, and each
	// change of the set changes what it changed.
	r := newControlRig(t)
	r.api.put(v1alpha1.KindCluster, "", "prod-eu", `{"environment":"prod","region":"eu"}`, "kubectl")
	r.api.put(v1alpha1.KindEnvironment, "", "staging", `{}`, "kubectl")
	r.api.put(v1alpha1.KindEnvironment, "", "prod", `{"promotion":{"from":"staging","requireApproval":true},"variables":{"HOST":"eu"}}`, "argocd")
	r.lead()
	if got, want := r.defines(1), "Cluster/prod-eu Environment/prod Environment/staging"; got != want {
		t.Errorf("the first set changes %s, want %s", got, want)
	}
	if got, want := r.definitions(), []string{"Environment/prod crd", "Environment/staging crd", "Cluster/prod-eu crd"}; !slices.Equal(got, want) {
		t.Errorf("definitions %v, want %v", got, want)
	}
	if c := r.definer.called()[0][1]; c.Environment.Promotion.From != "staging" || !*c.Environment.Promotion.RequireApproval || c.Environment.Variables["HOST"] != "eu" {
		t.Errorf("prod is %+v, want what its object says", c.Environment)
	}
	r.says(v1alpha1.KindCluster, "prod-eu", typeProgrammed, "True Programmed: "+definedText)
	r.says(v1alpha1.KindEnvironment, "prod", typeAccepted, "True Accepted")
	r.says(v1alpha1.KindEnvironment, "prod", typeResolvedRefs, "True ResolvedRefs")

	// The set is committed and audited as a namespace's is.
	set, ok := r.objectSet("")
	want := []string{"argocd Environment and Cluster objects " + set.Source.Ref, "kubectl Environment and Cluster objects " + set.Source.Ref}
	if got := r.audits(); !ok || set.Source.Kind != fleet.SourceCRD || set.Source.Name != "" || !slices.Equal(got, want) {
		t.Errorf("recorded %+v and audited %v, want %v", set, got, want)
	}

	r.api.put(v1alpha1.KindCluster, "", "prod-eu", `{"environment":"prod","region":"eu-west"}`, "kubectl")
	if got, want := r.defines(2), "Cluster/prod-eu"; got != want {
		t.Errorf("a new region changes %s, want %s", got, want)
	}
	r.api.remove(v1alpha1.KindCluster, "", "prod-eu")
	r.api.remove(v1alpha1.KindEnvironment, "", "prod")
	if got, want := r.defines(3), "-Cluster/prod-eu -Environment/prod"; got != want {
		t.Errorf("two deletions change %s, want %s", got, want)
	}
	r.quiet()
	r.defines(3)

	// A label is a change of the set, not of a definition.
	r.api.edit(v1alpha1.KindEnvironment, "", "staging", func(o *kube.Object) { o.Labels = map[string]string{"team": "shop"} })
	r.until("the audit entry of the label", func() bool { return len(r.audits()) >= 5 })
	r.quiet()
	r.defines(3)
	if n := len(r.audits()); n != 5 {
		t.Errorf("%d audit entries for four changes, the first by two, want 5", n)
	}

	// Without controlKinds the definitions stay in force.
	r.bind(false)
	r.api.remove(v1alpha1.KindEnvironment, "", "staging")
	r.quiet()
	r.defines(3)
	if got, want := r.definitions(), []string{"Environment/staging crd"}; !slices.Equal(got, want) {
		t.Errorf("definitions %v once controlKinds is off, want %v", got, want)
	}
}

func TestNoControlObjectsDeleteNothing(t *testing.T) {
	// Turning controlKinds on in a cluster without objects changes nothing;
	// a new leader finds the definitions it made in force.
	r := newControlRig(t)
	r.environment("prod")
	r.lead()
	r.quiet()
	r.defines(0)
	if _, ok := r.objectSet(""); ok {
		t.Error("an empty set was recorded")
	}
	r.api.put(v1alpha1.KindEnvironment, "", "dev", `{}`, "kubectl")
	r.defines(1)
	r.unlead()
	r.w = r.watcher()
	r.lead()
	r.quiet()
	r.defines(1)
}

func TestDefinitionsAreAppliedTogether(t *testing.T) {
	// One object with an error holds every change back. The object says what
	// is wrong, and the others that they wait for it.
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
			"Environment/a": {"False InvalidSpec: RZ-CFG-022 at spec.promotion.from: ", "Unknown NotChecked"},
			"Environment/b": {"False InvalidSpec: RZ-CFG-022 at spec.promotion.from: ", "Unknown NotChecked"},
			"Environment/c": {ok, resolved},
		}, "Environment/a: RZ-CFG-022"},
		{"promotes from itself", map[string]string{"Environment/a": `{"promotion":{"from":"a"}}`}, map[string][2]string{
			"Environment/a": {"False InvalidSpec: RZ-CFG-022", "Unknown NotChecked"},
		}, "Environment/a: RZ-CFG-022"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			r := newControlRig(t)
			r.api.put(v1alpha1.KindEnvironment, "", "staging", `{}`, "kubectl")
			r.lead()
			r.defines(1)
			r.says(v1alpha1.KindEnvironment, "staging", typeProgrammed, "True Programmed")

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
			r.quiet()
			r.defines(1)

			// The change that mends the set applies all of it.
			for id := range tc.objects {
				k, name, _ := strings.Cut(id, "/")
				r.api.remove(v1alpha1.Kind(k), "", name)
			}
			if got := r.defines(2); got != "Environment/sound" {
				t.Errorf("the sound set changes %s, want Environment/sound", got)
			}
		})
	}
}

func TestCircles(t *testing.T) {
	for _, tc := range []struct {
		name string
		from string
		want string
	}{
		{"chain", "a- b-a c-b", ""},
		{"itself", "a-a b-a", "a"},
		{"two", "a-b b-a c-a d-c", "a b"},
		{"three, with a tail and another circle", "a-b b-c c-a d-a e-d x-y y-x z-", "a b c x y"},
		{"nobody there", "a-gone", ""},
	} {
		from := map[string]string{}
		for _, e := range strings.Fields(tc.from) {
			name, to, _ := strings.Cut(e, "-")
			from[name] = to
		}
		if got := strings.Join(slices.Sorted(maps.Keys(circles(from))), " "); got != tc.want {
			t.Errorf("%s: circles %q, want %q", tc.name, got, tc.want)
		}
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
	if got, want := r.defines(1), "Cluster/prod-us"; got != want {
		t.Errorf("the set changes %s, want %s", got, want)
	}
	const held = "Another source, of kind git, defines this Environment"
	r.says(v1alpha1.KindEnvironment, "prod", typeAccepted, "False InvalidSpec: "+held)
	r.says(v1alpha1.KindEnvironment, "prod", typeResolvedRefs, "Unknown NotChecked")
	r.says(v1alpha1.KindEnvironment, "prod", typeProgrammed, "False RolloutPending: "+held)
	r.says(v1alpha1.KindCluster, "prod-us", typeProgrammed, "True Programmed")

	// Even an object with an error of its own holds nothing back then.
	r.api.put(v1alpha1.KindEnvironment, "", "prod", `{"nonsense":1}`, "kubectl")
	r.api.put(v1alpha1.KindEnvironment, "", "dev", `{}`, "kubectl")
	if got, want := r.defines(2), "Environment/dev"; got != want {
		t.Errorf("the set changes %s, want %s", got, want)
	}

	// Once the other source lets go of the name the object defines it.
	r.commit(controlstore.Delete{Bucket: fleet.BucketEnvironments, Key: "prod"}, controlstore.Delete{Bucket: fleet.BucketClusters, Key: "prod-eu"})
	r.api.put(v1alpha1.KindEnvironment, "", "prod", `{}`, "kubectl")
	if got, want := r.defines(3), "Environment/prod"; got != want {
		t.Errorf("the set changes %s, want %s", got, want)
	}
}

func TestEnvironmentAnotherSourceNamesIsKept(t *testing.T) {
	// Deleting the object of an Environment that a Cluster or an Environment
	// of another source names would break that source's definitions: it
	// stays in force until they let go of it.
	r := newControlRig(t)
	r.api.put(v1alpha1.KindEnvironment, "", "dev", `{}`, "kubectl")
	r.api.put(v1alpha1.KindEnvironment, "", "qa", `{}`, "kubectl")
	r.lead()
	r.defines(1)
	git := fleet.Source{Kind: fleet.SourceGit}
	r.put(fleet.BucketClusters, "dev-eu", fleet.Cluster{Name: "dev-eu", Spec: v1alpha1.ClusterSpec{Environment: "dev"}, Source: git})
	r.put(fleet.BucketEnvironments, "prod", fleet.Environment{Name: "prod", Spec: v1alpha1.EnvironmentSpec{Promotion: &v1alpha1.Promotion{From: "qa"}}, Source: git})
	r.api.remove(v1alpha1.KindEnvironment, "", "dev")
	r.api.remove(v1alpha1.KindEnvironment, "", "qa")
	r.until("the record", func() bool { return len(r.logs.lines("definitions kept")) > 0 })
	r.quiet()
	r.defines(1)
	if lines := r.logs.lines("definitions kept"); len(lines) != 1 || !strings.Contains(lines[0], "Environment/dev, Environment/qa") {
		t.Errorf("log %v, want one record of both", lines)
	}
	r.commit(controlstore.Delete{Bucket: fleet.BucketClusters, Key: "dev-eu"})
	if got, want := r.defines(2), "-Environment/dev"; got != want {
		t.Errorf("the set changes %s once dev is let go of, want %s", got, want)
	}
}

func TestChangeThatRelaxesAGateWaits(t *testing.T) {
	// A change the Definer queued is held by its promotion: the object says
	// so, and neither this leader nor the next hands it over again.
	r := newControlRig(t)
	r.api.put(v1alpha1.KindEnvironment, "", "dev", `{}`, "kubectl")
	r.api.put(v1alpha1.KindEnvironment, "", "prod", `{"promotion":{"from":"dev","requireApproval":true}}`, "kubectl")
	r.lead()
	r.defines(1)
	r.definer.mu.Lock()
	r.definer.relaxes["prod"] = true
	r.definer.mu.Unlock()
	r.api.put(v1alpha1.KindEnvironment, "", "prod", `{"promotion":{"from":"dev"}}`, "kubectl")
	r.api.put(v1alpha1.KindCluster, "", "dev-eu", `{"environment":"dev"}`, "kubectl")
	if got, want := r.defines(2), "Cluster/dev-eu Environment/prod"; got != want {
		t.Errorf("the set changes %s, want %s", got, want)
	}
	r.says(v1alpha1.KindEnvironment, "prod", typeProgrammed, "False RolloutPending: The change relaxes a gate and awaits approval")
	r.says(v1alpha1.KindEnvironment, "prod", typeAccepted, "True Accepted")
	r.says(v1alpha1.KindCluster, "dev-eu", typeProgrammed, "True Programmed")
	r.quiet()
	r.defines(2)
	r.unlead()
	r.w = r.watcher()
	r.lead()
	r.quiet()
	r.defines(2)

	promotion := func() (p fleet.Promotion) {
		if err := viewErr(r.store, func(v controlstore.View) (err error) {
			p, _, _, err = fleet.Get[fleet.Promotion](v, fleet.BucketPromotions, "00000001")
			return err
		}); err != nil {
			t.Fatal(err)
		}
		return p
	}
	rejected := promotion()
	rejected.State = fleet.PromotionRejected
	r.put(fleet.BucketPromotions, rejected.ID, rejected)
	r.says(v1alpha1.KindEnvironment, "prod", typeProgrammed, "False RolloutPending: The change relaxes a gate and was rejected")
	r.quiet()
	r.defines(2)

	// An operator who asks again gets another promotion: any change of the
	// object is one.
	r.api.edit(v1alpha1.KindEnvironment, "", "prod", func(o *kube.Object) { o.Annotations = map[string]string{"ask": "again"} })
	if got, want := r.defines(3), "Environment/prod"; got != want {
		t.Errorf("the set changes %s, want %s", got, want)
	}
	r.says(v1alpha1.KindEnvironment, "prod", typeProgrammed, "False RolloutPending: The change relaxes a gate and awaits approval")

	// Approved, the definitions are applied by the code that queued them.
	r.put(fleet.BucketEnvironments, "prod", fleet.Environment{
		Name: "prod", Spec: v1alpha1.EnvironmentSpec{Promotion: &v1alpha1.Promotion{From: "dev"}}, Source: fleet.Source{Kind: fleet.SourceCRD},
	})
	r.says(v1alpha1.KindEnvironment, "prod", typeProgrammed, "True Programmed")
	r.quiet()
	r.defines(3)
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
	r.defines(3)
	if n := len(r.logs.lines("kubernetes object set not applied")); n != 1 {
		t.Errorf("%d records of one cause, want 1", n)
	}

	r.definer.mu.Lock()
	r.definer.lost = true
	r.definer.mu.Unlock()
	r.api.put(v1alpha1.KindEnvironment, "", "qa", `{}`, "kubectl")
	r.defines(4)
	r.says(v1alpha1.KindEnvironment, "qa", typeProgrammed, "False RolloutPending: The change is not applied yet")
	r.commit(controlstore.Put{Bucket: "test", Key: "x", Value: []byte("1")})
	r.quiet()
	r.defines(4)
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
	r.quiet()
	r.defines(0)
}

func TestDefinitionChangesAreInOrder(t *testing.T) {
	// Definers and promotions read the changes in one order, whatever the
	// API server lists first.
	r := newControlRig(t)
	for _, name := range []string{"b", "c", "a"} {
		r.api.put(v1alpha1.KindEnvironment, "", name, `{}`, "kubectl")
		r.api.put(v1alpha1.KindCluster, "", name, `{"environment":"`+name+`"}`, "kubectl")
	}
	r.lead()
	r.defines(1)
	if c := r.definer.called()[0]; !slices.IsSortedFunc(c, func(a, b fleet.DefinitionChange) int {
		return cmp.Or(cmp.Compare(a.Kind, b.Kind), cmp.Compare(a.Name, b.Name))
	}) {
		t.Errorf("changes %+v, want them by kind, then name", c)
	}
}

func TestClusterMovesWithItsDuration(t *testing.T) {
	// A definition holds the values of its object in the Go types: a
	// duration and a percentage read as in a control/ file.
	r := newControlRig(t)
	r.api.put(v1alpha1.KindEnvironment, "", "prod", `{}`, "kubectl")
	r.api.put(v1alpha1.KindCluster, "", "prod-eu", `{"environment":"prod","rollout":{"strategy":"canary","canary":{"percent":25,"bake":"10m"},"autoRollback":false}}`, "kubectl")
	r.lead()
	r.defines(1)
	c := fleet.Cluster{Spec: *r.definer.called()[0][0].Cluster}
	if c.Strategy() != v1alpha1.RolloutStrategyCanary || c.CanaryPercent() != 25 || c.CanaryBake() != 10*time.Minute || c.AutoRollback() {
		t.Errorf("the Cluster is %+v, want what its object says", c.Spec)
	}
}
