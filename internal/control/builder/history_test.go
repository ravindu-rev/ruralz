// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package builder

import (
	"fmt"
	"strings"
	"testing"

	"github.com/ravindu-rev/ruralz/internal/control/fleet"
	"github.com/ravindu-rev/ruralz/internal/controlstore"
	"github.com/ravindu-rev/ruralz/internal/ulid"
	"github.com/ravindu-rev/ruralz/pkg/config/v1alpha1"
)

// complete records Clusters of an Environment, whose Rollouts completed a
// Revision in those named in.
func (r *rig) complete(t *testing.T, environment string, d controlstore.Digest, clusters []string, in ...string) {
	t.Helper()
	for _, c := range clusters {
		r.put(t, fleet.BucketClusters, c, fleet.Cluster{Name: c, Spec: v1alpha1.ClusterSpec{Environment: environment}})
	}
	for _, c := range in {
		id := ulid.ULID{0, 0, 0, 0, byte(r.store.Proposals)}.String() //nolint:gosec // G115: a test makes a few proposals.
		r.put(t, fleet.BucketRollouts, fleet.Key(c, id), fleet.Rollout{ID: id, Cluster: c, Environment: environment, Digest: d, State: fleet.RolloutComplete})
	}
}

// authorsOf returns the authors of a build, in order.
func authorsOf(b fleet.Build) string {
	var out []string
	for _, a := range b.Source.Authors {
		out = append(out, a.User+a.Name)
	}
	return strings.Join(out, " ")
}

// TestCarriedAuthors names who changed something that never ran in every
// Cluster of the Environment among the authors of what follows it, so a
// later change of someone else frees nobody to approve their own. A push
// follows every build, and what a source gives next follows no push. Who
// changed the variables counts until a Revision of the source has them.
func TestCarriedAuthors(t *testing.T) {
	const (
		git  = fleet.SourceGit
		push = fleet.SourcePush
		crd  = fleet.SourceCRD
	)
	clusters := []string{"eu", "us"}
	type step struct {
		kind fleet.SourceKind
		by   string
		// fails has the Bundle fail, and ran names the Clusters that ran
		// its Revision to the end before the next step.
		fails bool
		ran   []string
		// address is what the Environment's variable holds from now on, and
		// moved who changed it.
		address, moved string
		want           string
	}
	for _, tt := range []struct {
		name  string
		steps []step
	}{
		{"a commit after one that never ran", []step{{kind: git, by: "alice", want: "alice"}, {kind: git, by: "bob", want: "bob alice"}, {kind: git, by: "carol", want: "carol bob alice"}}},
		{"a commit after one that ran in one Cluster", []step{{kind: git, by: "alice", want: "alice", ran: clusters[:1]}, {kind: git, by: "bob", want: "bob alice"}}},
		{"a commit after one that ran everywhere", []step{{kind: git, by: "alice", want: "alice", ran: clusters}, {kind: git, by: "bob", want: "bob"}}},
		{"a commit after one that failed", []step{{kind: git, by: "alice", want: "alice"}, {kind: git, by: "bob", fails: true, want: "bob alice"}, {kind: git, by: "carol", want: "carol alice"}}},
		{"a push after a commit that never ran", []step{{kind: git, by: "alice", want: "alice"}, {kind: push, by: "bob", want: "bob alice"}}},
		{"a push after another", []step{{kind: git, by: "alice", want: "alice", ran: clusters}, {kind: push, by: "bob", want: "bob"}, {kind: push, by: "carol", want: "carol bob"}}},
		{"a push after another that ran", []step{{kind: git, by: "alice", want: "alice"}, {kind: push, by: "bob", want: "bob alice", ran: clusters}, {kind: push, by: "carol", want: "carol alice"}}},
		{"a commit after a push", []step{{kind: git, by: "alice", want: "alice", ran: clusters}, {kind: push, by: "bob", want: "bob"}, {kind: git, by: "carol", want: "carol"}}},
		{"an object set in place of a commit", []step{{kind: git, by: "alice", want: "alice"}, {kind: crd, by: "kubectl", want: "kubectl alice"}, {kind: git, by: "bob", want: "bob kubectl alice"}}},
		{"variables", []step{
			{kind: git, by: "alice", want: "alice", ran: clusters}, {kind: git, by: "bob", address: "orders:81", moved: "mallory", want: "bob mallory", ran: clusters}, {kind: git, by: "carol", want: "carol"},
		}},
		{"variables a failed commit read", []step{
			{kind: git, by: "alice", want: "alice", ran: clusters}, {kind: git, by: "bob", fails: true, address: "orders:81", moved: "mallory", want: "bob mallory"}, {kind: git, by: "carol", want: "carol mallory"},
		}},
		{"variables a push read first", []step{
			{kind: git, by: "alice", want: "alice", ran: clusters},
			{kind: push, by: "bob", address: "orders:81", moved: "mallory", want: "bob mallory", ran: clusters},
			{kind: push, by: "carol", want: "carol"},
			{kind: git, by: "dave", want: "dave mallory"},
		}},
	} {
		t.Run(tt.name, func(t *testing.T) {
			r := newRig(t)
			env := fleet.Environment{Name: "prod", Spec: v1alpha1.EnvironmentSpec{Variables: map[string]string{"ORDERS_ADDR": "orders:80"}}}
			r.complete(t, "prod", controlstore.Digest{}, clusters)
			for i, s := range tt.steps {
				if s.address != "" {
					env.Spec.Variables = map[string]string{"ORDERS_ADDR": s.address}
					env.Authors = []fleet.Author{{User: s.moved, Verified: true}}
				}
				files := shop(map[string]string{"routes.yaml": strings.Replace(routeDoc, "/orders", fmt.Sprint("/v", i), 1)})
				if s.fails {
					files["routes.yaml"] = "x"
				}
				c := Change{Files: tree(t, files), Source: fleet.Source{Kind: s.kind, Name: "source", Ref: fmt.Sprint("c", i), Time: testTime(), Authors: []fleet.Author{{User: s.by, Verified: true}}}}
				var b fleet.Build
				var err error
				if s.kind == push {
					out, rerr := r.Render(t.Context(), env, c.Files, false)
					if rerr != nil {
						t.Fatal(rerr)
					}
					b, err = r.Push(t.Context(), env, c, out.Digest())
				} else {
					b, err = r.Build(t.Context(), env, c)
				}
				if err != nil || b.Succeeded() == s.fails {
					t.Fatalf("step %d: %+v, %v", i, b, err)
				}
				if got := authorsOf(b); got != s.want {
					t.Errorf("step %d, a %s by %s, is by %q, want %q", i, s.kind, s.by, got, s.want)
				}
				r.complete(t, "prod", b.Digest, nil, s.ran...)
			}
		})
	}
}

// TestStands reports a build that says what building its source again would.
func TestStands(t *testing.T) {
	source := commit("c1")
	env := fleet.Environment{Name: "dev", Spec: v1alpha1.EnvironmentSpec{Variables: map[string]string{"ORDERS_ADDR": "orders:80"}}}
	for _, tt := range []struct {
		name string
		// fails builds a Bundle with an error.
		fails  bool
		change func(env *fleet.Environment, last *fleet.Build, source *fleet.Source)
		want   bool
	}{
		{"the same", false, nil, true},
		{"the same, failed", true, nil, true},
		{"none", false, func(_ *fleet.Environment, last *fleet.Build, _ *fleet.Source) { *last = fleet.Build{} }, false},
		{"another commit", false, func(_ *fleet.Environment, _ *fleet.Build, s *fleet.Source) { s.Ref = "c2" }, false},
		{"another repository", false, func(_ *fleet.Environment, _ *fleet.Build, s *fleet.Source) { s.Name = "https://git.example/other" }, false},
		{"another directory", false, func(_ *fleet.Environment, _ *fleet.Build, s *fleet.Source) { s.Path = "other" }, false},
		{"another kind of source", false, func(_ *fleet.Environment, _ *fleet.Build, s *fleet.Source) { s.Kind = fleet.SourceCRD }, false},
		{"other authors and time", false, func(_ *fleet.Environment, _ *fleet.Build, s *fleet.Source) {
			s.Authors, s.Time, s.Subject = nil, s.Time.Add(1), ""
		}, true},
		{"other variables", false, func(e *fleet.Environment, _ *fleet.Build, _ *fleet.Source) {
			e.Spec.Variables = map[string]string{"ORDERS_ADDR": "orders:81"}
		}, false},
		{"another overlay", false, func(e *fleet.Environment, _ *fleet.Build, _ *fleet.Source) { e.Spec.Overlay = "production" }, false},
		{"another gate", false, func(e *fleet.Environment, _ *fleet.Build, _ *fleet.Source) { e.Spec.Promotion = prod().Spec.Promotion }, true},
		{"other schema levels", false, func(_ *fleet.Environment, last *fleet.Build, _ *fleet.Source) {
			last.Levels = map[string]uint32{v1alpha1.APIVersion: 7}
		}, true},
		{"other schema levels, failed", true, func(_ *fleet.Environment, last *fleet.Build, _ *fleet.Source) {
			last.Levels = map[string]uint32{v1alpha1.APIVersion: 7}
		}, false},
		{"a check that may turn out otherwise", true, func(_ *fleet.Environment, last *fleet.Build, _ *fleet.Source) { last.Retry = true }, true},
	} {
		t.Run(tt.name, func(t *testing.T) {
			r := newRig(t)
			files := shop(nil)
			if tt.fails {
				files["routes.yaml"] = "x"
			}
			last, err := r.Build(t.Context(), env, Change{Files: tree(t, files), Source: source})
			if err != nil || last.Succeeded() == tt.fails {
				t.Fatalf("Build = %+v, %v", last, err)
			}
			env, source := env, source
			if tt.change != nil {
				tt.change(&env, &last, &source)
			}
			if got, err := r.Stands(env, last, source); err != nil || got != tt.want {
				t.Errorf("Stands = %t, %v, want %t", got, err, tt.want)
			}
		})
	}
}

// TestBuildAfterAnotherSource records a change anew once another source of
// the Environment gave something else since, so the newest build is of what
// the Environment has: a commit after an object set, and a push after any
// other build. A push is not in the way of a commit built already.
func TestBuildAfterAnotherSource(t *testing.T) {
	r := newRig(t)
	env := fleet.Environment{Name: "dev", Spec: v1alpha1.EnvironmentSpec{Variables: map[string]string{"ORDERS_ADDR": "orders:80"}}}
	of := func(path string) map[string]string {
		return shop(map[string]string{"routes.yaml": strings.Replace(routeDoc, "/orders", path, 1)})
	}
	objects := fleet.Source{Kind: fleet.SourceCRD, Name: "shop", Ref: "sha256:bb", Time: testTime(), Authors: []fleet.Author{{Name: "kubectl"}}}
	build := func(source fleet.Source, files map[string]string) fleet.Build {
		t.Helper()
		b, err := r.Build(t.Context(), env, Change{Files: tree(t, files), Source: source})
		if err != nil || !b.Succeeded() {
			t.Fatalf("Build of %s = %+v, %v", source.Describe(), b, err)
		}
		return b
	}
	push := func(files map[string]string) fleet.Build {
		t.Helper()
		c := pushed(t, files)
		out, err := r.Render(t.Context(), env, c.Files, false)
		if err != nil {
			t.Fatal(err)
		}
		b, err := r.Push(t.Context(), env, c, out.Digest())
		if err != nil || !b.Succeeded() {
			t.Fatalf("Push = %+v, %v", b, err)
		}
		return b
	}
	first := build(commit("c1"), of("/a"))
	second := build(objects, of("/b"))
	if again := build(objects, of("/b")); again.ID != second.ID {
		t.Errorf("the same objects are build %s after %s", again.ID, second.ID)
	}
	third := build(commit("c1"), of("/a"))
	if third.ID == first.ID || third.Digest != first.Digest {
		t.Errorf("the commit after the objects is build %s of %s, want a new one of %s", third.ID, third.Digest, first.Digest)
	}
	fourth := push(of("/c"))
	if again := push(of("/c")); again.ID != fourth.ID {
		t.Errorf("the same push is build %s after %s", again.ID, fourth.ID)
	}
	if again := build(commit("c1"), of("/a")); again.ID != third.ID {
		t.Errorf("the commit after the push is build %s, want %s still", again.ID, third.ID)
	}
	fifth := build(commit("c2"), of("/d"))
	if sixth := push(of("/c")); sixth.ID <= fifth.ID || sixth.Digest != fourth.Digest {
		t.Errorf("the push after a newer commit is build %s of %s, want one after %s of %s", sixth.ID, sixth.Digest, fifth.ID, fourth.Digest)
	}
	want := []string{
		"git|https://git.example/shop|||revision.recorded|success|Environment dev at commit c1",
		"kubernetes|namespace shop|||revision.recorded|success|Environment dev at object set sha256:bb of namespace shop",
		"git|https://git.example/shop|||revision.recorded|success|Environment dev at commit c1",
		"user|alice|editor|192.0.2.7|revision.pushed|success|Environment dev at pushed source tree sha256:aa",
		"git|https://git.example/shop|||revision.recorded|success|Environment dev at commit c2",
		"user|alice|editor|192.0.2.7|revision.pushed|success|Environment dev at pushed source tree sha256:aa",
	}
	if a := r.audits(t); strings.Join(a, "\n") != strings.Join(want, "\n") {
		t.Errorf("the audit log is\n%s\nwant\n%s", strings.Join(a, "\n"), strings.Join(want, "\n"))
	}
}
