// Copyright 2027 Revington
// SPDX-License-Identifier: Apache-2.0

//go:build integration && linux

package control_test

import (
	"fmt"
	"net/http"
	"reflect"
	"slices"
	"testing"

	"github.com/ravindu-rev/ruralz/internal/milestone"
)

// TestStoredVersionUpgrade is the upgrade test of
// docs/adr/0016-kubernetes-helm-and-crds.md "Confirmation" for the release
// whose definitions have the API server store the objects in another version,
// which the release before serves too
// (docs/engineering/04-release-versioning-and-compatibility.md "Release
// artifacts"): a deployment of the Helm chart goes there with the definitions
// before the replicas, comes back with the definitions of that release in place
// and then without them, and goes there with the replicas first. Meanwhile the
// API server holds objects of one kind in both versions, and through all of it
// they can be read, the same objects give the same Revision, whichever version
// they are applied in, stored in and read in, no step gives another one, and no
// request to the Node fails.
func TestStoredVersionUpgrade(t *testing.T) {
	const name = "stored"
	s := newSite(t)
	k := s.inKubernetes(t)
	m3 := milestone.Serving{Release: 3}
	u := &upgrade{
		// The earlier release reads the objects in the version that its own
		// definitions store them in, whatever the API server says.
		earlier: product{version: "0.5.0", serving: &m3, objects: []string{alpha}}, next: product{version: "0.6.0"},
		digests: map[string]string{}, stored: []string{alpha},
	}
	s.runs = u.earlier
	k.grant(t, true)
	k.define(t, alpha, beta)
	u.deployment = s.bringUp(t, name, fmt.Sprintf("crd: {controlKinds: true, bindings: [{namespace: shop, environment: %s}]}", name))
	u.c = u.newCluster(name, "")
	_, definition := u.c.definition()
	k.apply(t, alpha, "", definition)
	u.release(t, alpha, "r1")
	u.c.start(t, 1)
	u.stores(t, alpha)
	u.quiet(t, alpha, beta)
	l := u.load(t, trickle, u.c.nodes...)
	defer l.stop()

	for _, step := range []struct {
		name string
		run  func(t *testing.T)
	}{
		{"the definitions of the next release before its replicas", func(t *testing.T) {
			u.redefine(t, beta, alpha)
			u.reads(t, alpha)
			// Nothing writes the Environment of the Cluster again, which stays
			// stored as it was, and the one that is new is stored in the other
			// version.
			k.apply(t, beta, "", "apiVersion: ruralz/v1beta1\nkind: Environment\nmetadata: {name: spare}\nspec: {}\n")
			u.quiet(t, alpha, beta)
			u.release(t, beta, "r2")
			u.apart(t)
		}},
		{"the replicas of the next release", func(t *testing.T) {
			u.replace(t, u.next, alpha, beta)
			u.reads(t, beta)
			u.release(t, alpha, "r1")
			u.apart(t)
		}},
		{"every replica at once", func(t *testing.T) {
			had := len(k.Conversions())
			for _, r := range u.replicas {
				r.stop(t)
			}
			for _, r := range u.replicas {
				r.start(t)
			}
			u.clk.until(t, "the replicas to be ready", 0, func() bool {
				return !slices.ContainsFunc(u.replicas, func(r *replica) bool { return !r.ready() })
			})
			u.reads(t, beta)
			u.quiet(t, alpha, beta)
			u.away = append(u.away, [2]int{had, len(k.Conversions())})
			u.release(t, beta, "r2")
			u.apart(t)
		}},
		{"back to the replicas of the earlier release", func(t *testing.T) {
			u.replace(t, u.earlier, alpha, beta)
			u.reads(t, alpha)
			u.release(t, alpha, "r1")
			u.release(t, beta, "r2")
			u.apart(t)
		}},
		{"back to its definitions", func(t *testing.T) {
			u.redefine(t, alpha, beta)
			u.quiet(t, alpha, beta)
			u.release(t, beta, "r1")
			u.apart(t)
		}},
		{"the replicas of the next release before its definitions", func(t *testing.T) {
			u.replace(t, u.next, alpha, beta)
			u.reads(t, alpha)
			u.release(t, alpha, "r2")
			u.redefine(t, beta, alpha)
			u.reads(t, beta)
			u.quiet(t, alpha, beta)
			u.release(t, beta, "r1")
			u.apart(t)
		}},
		{"the definitions of the earlier release under them", func(t *testing.T) {
			u.redefine(t, alpha, beta)
			u.reads(t, alpha)
			u.quiet(t, alpha, beta)
			u.release(t, alpha, "r2")
			u.apart(t)
		}},
	} {
		if !t.Run(step.name, step.run) {
			break
		}
	}
	l.stop()
	for _, n := range u.c.nodes {
		if bad := l.refused(n); bad != 0 || l.of(n)[http.StatusOK] == 0 {
			t.Errorf("Node %s answered %v through the upgrade, want 200 alone", n.name, l.of(n))
		}
	}
	for i, c := range k.Conversions() {
		// What a replica was converting as it ended is lost with it.
		cut := slices.ContainsFunc(u.away, func(calls [2]int) bool { return i >= calls[0] && i < calls[1] })
		if c.Err != "" && !cut || c.Namespace+"/"+c.Service != webhookService {
			t.Errorf("a conversion by the webhook = %+v", c)
		}
	}
	for _, name := range k.names() {
		o, _ := k.Definition(name)
		status, _ := o["status"].(map[string]any)
		if got, want := status["storedVersions"], []any{alpha, beta}; !reflect.DeepEqual(got, want) {
			t.Errorf("%s says that objects are stored in %v, want %v: nothing writes each of them again", name, got, want)
		}
	}
}

// redefine has an operator apply the definitions that serve these versions and
// have the objects stored in the first one. Ruralz Control shows them as they
// are, with the webhook of the deployment in each, and finds nothing wrong.
func (u *upgrade) redefine(t *testing.T, versions ...string) {
	t.Helper()
	u.kubernetes.define(t, versions...)
	if !slices.Contains(u.stored, versions[0]) {
		u.stored = append(u.stored, versions[0])
	}
	u.stores(t, versions[0])
}

// stores waits until Ruralz Control shows that the definitions have the objects
// stored in a version, and checks what else it shows.
func (u *upgrade) stores(t *testing.T, version string) {
	t.Helper()
	for _, s := range u.stands(t, "named, with the objects stored in "+version, func(s standing) bool { return s.Status == "named" && s.Storage == version }) {
		if !slices.Equal(s.Versions, []string{alpha, beta}) || s.Webhook != webhookService || s.Message != "" {
			t.Errorf("a definition that has the objects stored in %s stands as %+v", version, s)
		}
	}
}

// reads waits until the leader reads the objects of every kind in a version.
func (u *upgrade) reads(t *testing.T, version string) {
	t.Helper()
	u.leader(t)
	u.clk.until(t, "the leader to read the objects in "+version, 0, func() bool {
		in := map[string]string{}
		for _, r := range u.kubernetes.Requests() {
			if r.Version != "" && (r.Verb == "list" || r.Verb == "watch") {
				in[r.Resource] = r.Version
			}
		}
		for _, other := range in {
			if other != version {
				return false
			}
		}
		return len(in) == len(u.kubernetes.names())
	})
}

// apart checks that the API server holds objects of one kind in each of the two
// versions, so that what follows is about both.
func (u *upgrade) apart(t *testing.T) {
	t.Helper()
	var in []string
	for _, name := range []string{u.c.name, "spare"} {
		o, _ := u.kubernetes.Custom("environments", "", name)
		in = append(in, fmt.Sprint(o["apiVersion"]))
	}
	if want := []string{"ruralz.io/" + alpha, "ruralz.io/" + beta}; !slices.Equal(in, want) {
		t.Errorf("the Environments are stored in %v, want %v", in, want)
	}
}
