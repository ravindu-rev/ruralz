// Copyright 2027 Revington
// SPDX-License-Identifier: Apache-2.0

package relay

import (
	"maps"
	"slices"
	"testing"

	"github.com/ravindu-rev/ruralz/internal/controlstore"
)

// TestStateOfOtherClusters: a regional relay may get a state of other Clusters at
// the index that it had, and serves the artifacts of their Environments from then
// on and none of the others.
func TestStateOfOtherClusters(t *testing.T) {
	s := newStore(t)
	revisions := map[string]controlstore.Digest{}
	for _, env := range []string{"prod", "qa"} {
		revisions[env] = s.record(env, "one", "registry.example/"+env+"/plugin@sha256:"+controlstore.Sum([]byte(env)).String()[len("sha256:"):])
	}
	m, kept := controlstore.NewMirror(controlstore.Known{}), newRetained()
	// serves has the mirror hold the state of one Environment, and returns the
	// Environments whose artifacts are served then.
	serves := func(env string) []string {
		t.Helper()
		_ = s.View(func(v controlstore.View) {
			version, _ := v.Item(controlstore.Part{Kind: controlstore.PartVersion})
			rec, ok := v.Item(controlstore.Part{Kind: controlstore.PartRevision, Scope: env, Digest: revisions[env]})
			if !ok {
				t.Fatalf("there is no Revision of %s", env)
			}
			if _, err := m.Load(v.Position(), []controlstore.Item{version, rec, {Scope: []string{env + "-eu"}}}, false); err != nil {
				t.Fatal(err)
			}
		})
		out := map[string]bool{}
		m.View(func(v controlstore.View) {
			for env := range revisions {
				if len(kept.under(v, env, "registry.example/"+env+"/plugin").artifacts) > 0 {
					out[env] = true
				}
			}
			all, _, err := kept.all(v)
			if err != nil || len(all.artifacts) != len(out) {
				t.Errorf("all = %+v, %v, want the artifacts of %v", all, err, out)
			}
		})
		return slices.Sorted(maps.Keys(out))
	}
	for _, env := range []string{"prod", "qa", "prod"} {
		if got := serves(env); !slices.Equal(got, []string{env}) {
			t.Errorf("with the state of %s the artifacts of %v are served", env, got)
		}
	}
}
