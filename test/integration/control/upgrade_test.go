// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

//go:build integration && linux

package control_test

import (
	"maps"
	"net/http"
	"reflect"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/ravindu-rev/ruralz/internal/cli/command"
	"github.com/ravindu-rev/ruralz/internal/control/builder"
	"github.com/ravindu-rev/ruralz/internal/controlstore"
	"github.com/ravindu-rev/ruralz/internal/milestone"
	"github.com/ravindu-rev/ruralz/internal/testkit/kubeapi"
	"github.com/ravindu-rev/ruralz/pkg/config/v1alpha1"
	"github.com/ravindu-rev/ruralz/pkg/config/v1beta1"
)

// The versions of ruralz.io: the one that every release serves, and the one that
// a later release adds.
const (
	alpha = "v1alpha1"
	beta  = "v1beta1"
)

// noConversion is the spec.conversion of a definition that names no webhook.
const noConversion = `{"strategy":"None"}`

// upgrade is a deployment that builds an Environment from Kubernetes objects,
// on its way from one release to the next.
type upgrade struct {
	*deployment
	c *cluster
	// earlier is the release it comes from, and next the one after it.
	earlier, next product
	// digests are those of the Revisions that the objects gave so far, by the
	// release that the answers of the Node name.
	digests map[string]string
	// stored are the versions in which the definitions had objects stored so
	// far.
	stored []string
	// away are the calls of the webhook while a replica was away: the number of
	// the first, and of the one after the last.
	away [][2]int
}

// TestDefinitionsUpgrade is the upgrade test of
// docs/adr/0016-kubernetes-helm-and-crds.md "Confirmation": a deployment of the
// Helm chart goes to a release that serves a second version of ruralz.io in
// the order of docs/engineering/04-release-versioning-and-compatibility.md
// "Release artifacts", once in a wrong one, back before the finalize, and at
// last out of the definitions of that release. Through all of it the objects
// can be read, the same objects give the same Revision, whichever version they
// are applied in and whichever release builds them, no step gives another one,
// and no request to the Node fails.
func TestDefinitionsUpgrade(t *testing.T) {
	s := newSite(t)
	k := s.inKubernetes(t)
	u := &upgrade{digests: map[string]string{}, stored: []string{alpha}}
	u.earlier, u.next = products()
	s.runs = u.earlier
	k.grant(t, false)
	k.define(t, alpha)
	u.deployment = s.bringUp(t, "upgrade", "crd: {controlKinds: true, bindings: [{namespace: shop, environment: upgrade}]}")
	u.c = u.newCluster("upgrade", "")
	_, definition := u.c.definition()
	k.apply(t, alpha, "", definition)
	u.release(t, alpha, "r1")
	u.c.start(t, 1)
	u.quiet(t, alpha)
	l := u.load(t, trickle, u.c.nodes...)
	defer l.stop()

	for _, step := range []struct {
		name string
		run  func(t *testing.T)
	}{
		{"the replicas of the next release", u.replicasFirst},
		{"its definitions before the finalize", u.tooEarly},
		{"back to the earlier release", u.back},
		{"its definitions after the finalize", u.inOrder},
		{"objects in both versions", u.both},
		{"the earlier definitions after the finalize", u.undone},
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
}

// products returns the release that TestDefinitionsUpgrade begins at, and the
// one after it, which is the first to serve ruralz/v1beta1.
func products() (earlier, next product) {
	m2, m3 := milestone.Serving{Release: 2}, milestone.Serving{Release: 3}
	rows := []builder.Release{
		{Version: controlstore.Version{Minor: 3}, Levels: map[string]int{v1alpha1.APIVersion: 2}},
		{Version: controlstore.Version{Minor: 4}, Levels: map[string]int{v1alpha1.APIVersion: 2, v1beta1.APIVersion: 0}},
	}
	return product{version: "0.3.0", serving: &m2, releases: rows[:1]}, product{version: "0.4.0", serving: &m3, releases: rows}
}

// release applies the Bundle in a version of ruralz.io so that the answers of
// the Node name a release, and waits until its Rollout is complete and they
// do. Objects that were applied before give the Revision they gave then.
func (u *upgrade) release(t *testing.T, version, release string) {
	t.Helper()
	was := len(u.c.rollouts(t))
	u.kubernetes.apply(t, version, "shop", strings.Replace(u.bundle(), "${RELEASE}", release, 1))
	var newest rolloutView
	u.clk.until(t, "the Node to answer from "+release, 0, func() bool {
		all := u.c.rollouts(t)
		if len(all) == was {
			return false
		}
		newest = all[0]
		return newest.State == "complete" && serve(u.c.nodes, release)
	})
	if before, ok := u.digests[release]; ok && before != newest.Digest {
		t.Errorf("the objects of %s in %s give the Revision %s, and gave %s before", release, version, newest.Digest, before)
	}
	u.digests[release] = newest.Digest
}

// quiet checks, once a leader had the time to read the objects, that nothing
// follows from the last step: the Cluster has the Rollouts it had, the
// Environment no Revision but those of the objects, and the Route is read in
// each of these versions as it is stored, with its status.
func (u *upgrade) quiet(t *testing.T, versions ...string) {
	t.Helper()
	before := u.c.rollouts(t)
	u.leader(t)
	u.clk.walk(time.Minute)
	if after := u.c.rollouts(t); len(after) != len(before) || after[0].ID != before[0].ID {
		t.Errorf("the Cluster has the Rollouts %+v, want none after %+v", after, before[0])
	}
	var v struct {
		Revisions []struct {
			Digest string `json:"digest"`
		} `json:"revisions"`
	}
	u.staff.ops.call(t, http.MethodGet, "/api/v1/revisions?environment="+u.c.name, nil, &v)
	for _, r := range v.Revisions {
		if !slices.Contains(slices.Collect(maps.Values(u.digests)), r.Digest) {
			t.Errorf("the Environment has the Revision %s, want only %v", r.Digest, u.digests)
		}
	}
	u.readable(t, versions...)
}

// readable checks that the Route is accepted, in a version that the definitions
// had it stored in, and that the API server gives it in each of these versions
// as it is stored, once nothing changes it meanwhile.
func (u *upgrade) readable(t *testing.T, versions ...string) {
	t.Helper()
	var stored map[string]any
	read := map[string]map[string]any{}
	u.clk.until(t, "the Route to be accepted, and to stay as it is while it is read", 0, func() bool {
		if stored, _ = u.kubernetes.Custom("routes", "shop", "orders"); !accepted(stored) {
			return false
		}
		for _, version := range versions {
			o, err := u.kubernetes.Get(t.Context(), "ruralz.io/"+version, "routes", "shop", "orders")
			if err != nil {
				t.Fatalf("the Route in %s: %v", version, err)
			}
			read[version] = o
		}
		after, _ := u.kubernetes.Custom("routes", "shop", "orders")
		return reflect.DeepEqual(after, stored)
	})
	if !slices.ContainsFunc(u.stored, func(version string) bool { return stored["apiVersion"] == "ruralz.io/"+version }) {
		t.Errorf("the Route is stored in %v, want one of %v", stored["apiVersion"], u.stored)
	}
	for version, o := range read {
		if o["apiVersion"] != "ruralz.io/"+version {
			t.Errorf("the Route in %s has the apiVersion %v", version, o["apiVersion"])
		}
		if o["apiVersion"] = stored["apiVersion"]; !reflect.DeepEqual(o, stored) {
			t.Errorf("the Route in %s is %v, and is stored as %v", version, o, stored)
		}
	}
}

// accepted reports whether the newest state of an object has the condition
// Accepted.
func accepted(o map[string]any) bool {
	meta, _ := o["metadata"].(map[string]any)
	status, _ := o["status"].(map[string]any)
	conditions, _ := status["conditions"].([]any)
	return slices.ContainsFunc(conditions, func(c any) bool {
		m, _ := c.(map[string]any)
		return m["type"] == "Accepted" && m["status"] == "True" && m["observedGeneration"] == meta["generation"]
	})
}

// replace has the StatefulSet replace the Pod of every replica by one of a
// release, from the highest ordinal down, each once the one before is back.
func (u *upgrade) replace(t *testing.T, by product, versions ...string) {
	t.Helper()
	u.runs = by
	for _, r := range slices.Backward(u.replicas) {
		had := len(u.kubernetes.Conversions())
		r.stop(t)
		u.restart(t, r)
		u.away = append(u.away, [2]int{had, len(u.kubernetes.Conversions())})
		u.quiet(t, versions...)
	}
	u.clk.until(t, "every replica to report "+by.version, 0, func() bool {
		reports := u.store(t).Replicas
		return len(reports) == len(u.replicas) && !slices.ContainsFunc(reports, func(r binaryReport) bool { return r.BinaryVersion != by.version })
	})
}

// unconverted checks that no definition names a webhook.
func (u *upgrade) unconverted(t *testing.T) {
	t.Helper()
	if got := u.kubernetes.conversions(t); len(got[noConversion]) != len(u.kubernetes.names()) {
		t.Errorf("the definitions say %v, want %s of each", got, noConversion)
	}
}

// finalize has an admin finalize the upgrade, and returns why Ruralz Control
// refuses it, "" when it does not.
func (u *upgrade) finalize(t *testing.T) string {
	t.Helper()
	root := u.staff.root
	code, out, refused := u.ruralz(t, root, nil, append([]string{"control", "finalize"}, root.as(t)...)...)
	if code == command.ExitOK {
		if want := "finalized: the Control Store version is 0.4\n"; out != want {
			t.Errorf("ruralz control finalize printed %q, want %q", out, want)
		}
		return ""
	}
	return refused
}

// replicasFirst: the chart of the next release grants the right to change the
// definitions, and brings its replicas, while the definitions stay those of
// the release before. Each replica opens 8093, and the leader finds nothing to
// convert. The upgrade is not finalized before its soak ended.
func (u *upgrade) replicasFirst(t *testing.T) {
	u.kubernetes.grant(t, true)
	u.replace(t, u.next, alpha)
	for _, s := range u.stand(t, "single") {
		if !slices.Equal(s.Versions, []string{alpha}) || s.Storage != alpha || s.Webhook != "" || s.Message != "" {
			t.Errorf("a definition of the earlier release stands as %+v", s)
		}
	}
	u.unconverted(t)
	if refused := u.finalize(t); !strings.Contains(refused, "the soak ends at") {
		t.Errorf("a finalize before the end of the soak: %q", refused)
	}
	u.release(t, alpha, "r2")
}

// tooEarly: an operator applies the definitions of the next release before the
// finalize. Ruralz Control names no webhook in them and says what is missing,
// in its API and its log. Nobody is harmed: the API server converts by the
// apiVersion alone, and the leader builds from the objects as they are stored.
func (u *upgrade) tooEarly(t *testing.T) {
	u.kubernetes.define(t, alpha, beta)
	for _, s := range u.stand(t, "early") {
		if !slices.Equal(s.Versions, []string{alpha, beta}) || s.Storage != alpha || s.Webhook != "" ||
			!strings.Contains(s.Message, "it has the version "+beta) || !strings.Contains(s.Message, "ruralz control finalize") {
			t.Errorf("a definition that is applied too early stands as %+v", s)
		}
	}
	u.unconverted(t)
	log := u.leader(t).log.String()
	if !slices.ContainsFunc(slices.Collect(strings.Lines(log)), func(line string) bool {
		return strings.Contains(line, `"level":"WARN"`) && strings.Contains(line, `"component":"conversion"`) && strings.Contains(line, `"reason":"early"`)
	}) {
		t.Error("the log of the leader does not tell of definitions that are applied too early")
	}
	u.quiet(t, alpha, beta)
	u.release(t, beta, "r3")
	u.readable(t, alpha, beta)
}

// back: before the finalize the replicas return to the earlier release one by
// one, although the definitions of the next one are there: it reads the
// objects in the version they are stored in. The operator then applies the
// definitions of the earlier release again.
func (u *upgrade) back(t *testing.T) {
	u.replace(t, u.earlier, alpha, beta)
	u.release(t, beta, "r1")
	u.release(t, alpha, "r3")
	u.kubernetes.define(t, alpha)
	u.quiet(t, alpha)
}

// inOrder: with every replica at the next release and its soak over, an admin
// finalizes the upgrade, and an operator applies the definitions. The leader
// has them all name the webhook of the deployment, and no Revision changes.
func (u *upgrade) inOrder(t *testing.T) {
	u.replace(t, u.next, alpha)
	u.clk.skip(controlstore.FinalizeSoak)
	u.clk.until(t, "the replicas to be ready after the soak", 0, func() bool {
		return !slices.ContainsFunc(u.replicas, func(r *replica) bool { return !r.ready() })
	})
	if refused := u.finalize(t); refused != "" {
		t.Fatalf("the finalize after the soak: %s", refused)
	}
	u.quiet(t, alpha)
	u.unconverted(t)
	u.kubernetes.define(t, alpha, beta)
	for _, s := range u.stand(t, "named") {
		if !slices.Equal(s.Versions, []string{alpha, beta}) || s.Storage != alpha || s.Webhook != webhookService || s.Message != "" {
			t.Errorf("a definition of the next release stands as %+v", s)
		}
	}
	const named = `{"strategy":"Webhook","webhook":{"clientConfig":{"service":{"name":"ruralz-control-webhook","namespace":"gateways","path":"/convert","port":8093}},` +
		`"conversionReviewVersions":["v1"]}}`
	if got := u.kubernetes.conversions(t); !slices.Equal(got[named], u.kubernetes.names()) {
		t.Errorf("the definitions say %v, want %s of each", got, named)
	}
	u.quiet(t, alpha, beta)
}

// both: objects change in the one version and in the other, and are read in
// both, through whichever replica the Service leads to, also while one is
// away. The Revisions are those of before the upgrade.
func (u *upgrade) both(t *testing.T) {
	u.release(t, beta, "r1")
	u.readable(t, alpha, beta)
	u.release(t, alpha, "r2")
	u.readable(t, alpha, beta)
	away := u.leader(t)
	lost := len(u.kubernetes.Conversions())
	away.kill()
	u.leader(t)
	back := len(u.kubernetes.Conversions())
	u.readable(t, alpha, beta)
	u.release(t, beta, "r3")
	u.readable(t, alpha, beta)
	u.restart(t, away)
	calls := u.kubernetes.Conversions()
	if len(calls) == 0 {
		t.Error("the API server called no webhook")
	}
	for i, c := range calls {
		// What the replica was converting is lost with it, and read again.
		cut := i >= lost && i < back
		if c.Err != "" && !cut || c.Namespace+"/"+c.Service != webhookService {
			t.Errorf("a conversion by the webhook = %+v", c)
		}
	}
}

// undone: a deployment that is to be restored at the earlier release needs its
// definitions first. As they name no webhook, "kubectl apply" cannot take the
// one out that the leader wrote; "kubectl replace" does, the leader of the
// next release leaves it so, and the objects are read as they are stored.
func (u *upgrade) undone(t *testing.T) {
	k := u.kubernetes
	if err := k.Define("kubectl", kubeapi.ClientSide, crds(t, alpha)...); err == nil || !strings.Contains(err.Error(), "spec.conversion") {
		t.Errorf(`"kubectl apply" of the earlier definitions = %v, want the refusal of a webhook beside the strategy None`, err)
	}
	u.quiet(t, alpha, beta)
	if err := k.Define("kubectl", kubeapi.Replace, crds(t, alpha)...); err != nil {
		t.Fatalf(`"kubectl replace" of the earlier definitions: %v`, err)
	}
	u.stand(t, "single")
	u.unconverted(t)
	u.quiet(t, alpha)
	u.release(t, alpha, "r1")
}
