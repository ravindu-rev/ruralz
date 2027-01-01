// Copyright 2027 Revington
// SPDX-License-Identifier: Apache-2.0

package control

import (
	"encoding/json"
	"fmt"
	"net/http"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/ravindu-rev/ruralz/internal/control/conversion"
	"github.com/ravindu-rev/ruralz/internal/control/fleet"
	"github.com/ravindu-rev/ruralz/internal/controlstore"
	"github.com/ravindu-rev/ruralz/internal/testkit/kubeapi"
)

// Other Routes of the shop.
const (
	returnsObject = `Route returns {"match":{"path":{"prefix":"/returns"}},"upstreams":[{"name":"orders"}]}`
	refundsObject = `Route refunds {"match":{"path":{"prefix":"/refunds"}},"upstreams":[{"name":"orders"}]}`
)

// applied returns the objects that the shop has now: the plural name of the
// kind, the namespace and the name of each.
func (r *release) applied() [][3]string {
	all := [][3]string{
		{"environments", "", "staging"},
		{"environments", "", "prod"},
		{"clusters", "", "staging-1"},
		{"clusters", "", "prod-1"},
		{"gateways", "shop", "shop"},
		{"upstreams", "shop", "orders"},
		{"routes", "shop", "orders"},
		{"routes", "shop", "returns"},
		{"routes", "shop", "refunds"},
	}
	return slices.DeleteFunc(all, func(o [3]string) bool {
		_, ok := r.Custom(o[0], o[1], o[2])
		return !ok
	})
}

// done reports that the last thing has happened to the shop that happens
// without a Node and an approver, and that every object tells of it.
func (r *release) done(n *node) bool {
	r.h.t.Helper()
	staging, prod := lastBuild(n, "staging"), lastBuild(n, "prod")
	if !staging.Succeeded() || !prod.Succeeded() || staging.Source.Ref != prod.Source.Ref {
		return false
	}
	var all []fleet.Promotion
	var err error
	if viewErr := n.r.store.View(func(v controlstore.View) {
		all, err = fleet.Promotions(v, func(p fleet.Promotion) bool { return p.Kind == fleet.PromotionRevision })
	}); viewErr != nil || err != nil {
		r.h.t.Fatal(viewErr, err)
	}
	last := map[string]fleet.Promotion{}
	for _, p := range all {
		last[p.Environment] = p
	}
	if s, p := last["staging"], last["prod"]; s.Digest != staging.Digest || s.State != fleet.PromotionComplete || p.Digest != prod.Digest || p.State != fleet.PromotionAwaitingApproval {
		return false
	}
	return !slices.ContainsFunc(r.applied(), func(o [3]string) bool {
		want := "True Programmed"
		if o[1] != "" {
			want = "False RolloutPending: The promotion to Environment prod awaits approval"
		}
		return r.says(o[0], o[1], o[2], "Accepted") != "True Accepted" || r.says(o[0], o[1], o[2], "Programmed") != want
	})
}

// settled waits until the shop is done, and stays so for the time in which the
// leader writes what it derived before.
func (r *release) settled(n *node) {
	r.h.t.Helper()
	looks := 0
	r.h.soon("the shop to be built, and every object to tell of it", func() bool {
		if looks++; !r.done(n) {
			looks = 0
		}
		return looks == 10
	})
}

// remains is all that a change of the stored version leaves alone: how many
// changes of objects the leaders committed and audited, every object as it is
// stored, with its status, and the builds, none of which warns of anything.
func (r *release) remains(n *node) []string {
	r.h.t.Helper()
	out := []string{fmt.Sprint(strings.Count(n.out.String(), `"kubernetes object set changed"`), " changes of objects")}
	for _, o := range r.applied() {
		object, _ := r.Custom(o[0], o[1], o[2])
		b, err := json.Marshal(object)
		if err != nil {
			r.h.t.Fatal(err)
		}
		out = append(out, string(b))
	}
	for _, environment := range []string{"staging", "prod"} {
		for _, b := range n.buildsOf(environment) {
			if len(b.Diagnostics) > 0 {
				r.h.t.Errorf("a build of %s warns: %s", environment, b.Diagnostics)
			}
			out = append(out, fmt.Sprint("build ", b.ID, " of ", environment, " gave ", b.Digest, " of ", b.Source.Ref))
		}
	}
	return out
}

// remain checks that before is what there is, once the leader had the time to
// act on what it reads.
func (r *release) remain(n *node, when string, before []string) {
	r.h.t.Helper()
	for range 20 {
		r.h.walk(time.Second)
		pause()
	}
	after := r.remains(n)
	for _, line := range after {
		if !slices.Contains(before, line) {
			r.h.t.Errorf("%s there is another %s", when, line)
		}
	}
	for _, line := range before {
		if !slices.Contains(after, line) {
			r.h.t.Errorf("%s there is no longer %s", when, line)
		}
	}
}

// follows waits until the leader watches the objects of all ten kinds, and
// those of the kinds named, or of all, in a version.
func (r *release) follows(version string, kinds ...string) {
	r.h.t.Helper()
	r.h.soon("the leader to watch the objects in "+version, func() bool {
		in := map[string]string{}
		for _, q := range r.Requests() {
			if q.Account == "ruralz-control" && q.Verb == "watch" && q.Status == http.StatusOK {
				in[q.Resource] = q.Version
			}
		}
		if len(kinds) > 0 {
			for kind := range in {
				if !slices.Contains(kinds, kind) {
					in[kind] = version
				}
			}
		}
		for _, v := range in {
			if v != version {
				return false
			}
		}
		return r.Watches() == 10 && len(in) == 10
	})
}

// TestStoredVersionChanges: the definitions of this release take the place of
// those of the release before, and the other way round, while the leader
// follows the objects. It reads them, and writes their conditions, in the
// version that is stored from then on. That is no change of an object: nothing
// is built, audited or written, whatever versions the objects are stored in,
// and objects that are applied in either version give the Revision that they
// gave before.
func TestStoredVersionChanges(t *testing.T) {
	h := newHarness(t)
	k := h.install("v1alpha1", "v1beta1")
	k.opened()
	n := h.trustedServe(crdSettings)
	b := h.bootstrap(t, n)
	k.names(n)
	k.follows("v1alpha1")
	k.settled(n)
	first := lastBuild(n, "staging").Digest
	for _, step := range []struct {
		name          string
		how           kubeapi.How
		stored, other string
		// object is changed from one text to another, and back.
		object, from, to string
	}{
		{"kubectl apply of the definitions of this release", kubeapi.ClientSide, "v1beta1", "v1alpha1", routeObject, `"timeout":"3s"`, `"timeout":"5s"`},
		{"kubectl replace with those of the release before", kubeapi.Replace, "v1alpha1", "v1beta1", gatewayObject, `"port":8080`, `"port":8081`},
		{"kubectl apply --server-side of those of this release", kubeapi.Forced, "v1beta1", "v1alpha1", upstreamObject, `"address":"${ORDERS_ADDR}"`, `"address":"${ORDERS_ADDR}","weight":2`},
	} {
		before := k.remains(n)
		if err := k.Define("kubectl", step.how, definitions(step.stored, step.other)...); err != nil {
			t.Fatal(err)
		}
		k.follows(step.stored)
		k.names(n)
		h.soon("the sources to show the stored version "+step.stored, func() bool {
			return !slices.ContainsFunc(b.stand(t, n, conversion.Named), func(s standing) bool { return s.Storage != step.stored })
		})
		k.remain(n, "after "+step.name, before)

		asked := len(k.Requests())
		k.applyIn("ruralz.io/"+step.other, "kubectl", "shop", strings.Replace(step.object, step.from, step.to, 1))
		h.soon("another Revision", func() bool {
			last := lastBuild(n, "staging")
			return last.Succeeded() && last.Digest != first
		})
		k.applyIn("ruralz.io/"+step.stored, "kubectl", "shop", step.object)
		h.soon("the first Revision again", func() bool { return lastBuild(n, "staging").Digest == first })
		k.settled(n)
		for _, q := range k.Requests()[asked:] {
			if q.Verb == "patch" && strings.HasSuffix(q.Resource, "/status") && q.Version != step.stored {
				t.Errorf("after %s conditions are written in %s: %+v", step.name, q.Version, q)
			}
		}
	}
	if strings.Contains(n.out.String(), "kubernetes objects not read") {
		t.Error("the log tells of an outage")
	}
}

// inTwoVersions returns the deployment of a cluster whose definitions store the
// objects in ruralz.io/v1beta1, one Route that somebody wrote since they do
// and all other objects from before, and its leader, which has built them.
func inTwoVersions(t *testing.T) (*release, *node, *bootstrapped) {
	t.Helper()
	h := newHarness(t)
	k := h.install("v1alpha1", "v1beta1")
	k.opened()
	k.apply("kubectl", "shop", returnsObject)
	n := h.trustedServe(crdSettings)
	b := h.bootstrap(t, n)
	k.names(n)
	k.settled(n)
	k.define("v1beta1", "v1alpha1")
	k.follows("v1beta1")
	before := k.remains(n)
	_, spec, _ := strings.Cut(returnsObject, " returns ")
	if err := k.Apply("argocd", "shop", `{"apiVersion":"ruralz.io/v1beta1","kind":"Route","metadata":{"name":"returns","finalizers":["example.com/kept"]},"spec":`+spec+`}`); err != nil {
		t.Fatal(err)
	}
	for name, want := range map[string]string{"orders": alpha, "returns": beta} {
		if o, _ := k.Custom("routes", "shop", name); o["apiVersion"] != want {
			t.Fatalf("the Route %s is stored in %v, want %s", name, o["apiVersion"], want)
		}
	}
	if after := k.remains(n); len(after) != len(before) {
		t.Fatalf("a finalizer of a Route is a change of the shop: %v", after)
	}
	return k, n, b
}

// TestStartWithObjectsInTwoVersions: while the only replica of a deployment
// starts, the API server reaches no webhook, and cannot read a kind whose
// objects are stored in two versions. The leader reads them once the replica is
// ready, and nothing has changed: no build, no condition, and the definitions
// name the webhook all the time.
func TestStartWithObjectsInTwoVersions(t *testing.T) {
	k, n, b := inTwoVersions(t)
	before, definitions := k.remains(n), k.changes()
	n.stop()
	asked := len(k.Requests())
	for version, name := range map[string]string{alpha: "returns", beta: "orders"} {
		if _, err := k.Get(t.Context(), version, "routes", "shop", name); err == nil {
			t.Errorf("without a replica the Route %s is read in %s", name, version)
		}
	}
	n.start()
	k.h.soon("the leader to watch every kind again", func() bool {
		in := map[string]bool{}
		for _, q := range k.Requests()[asked:] {
			if q.Account == "ruralz-control" && q.Verb == "watch" && q.Status == http.StatusOK {
				in[q.Resource] = true
			}
		}
		return len(in) == 10 && k.Watches() == 10
	})
	waitFor(t, "the restarted replica to lead", n.leads)
	b.stand(t, n, conversion.Named)
	k.remain(n, "after a start", before)
	if got := k.changes(); got != definitions {
		t.Errorf("the start changed the definitions from %s to %s", definitions, got)
	}
}

// TestObjectsInTwoVersionsWithoutTheWebhook: where the API server does not
// reach the webhook, which the leader does, it reads no kind whose objects are
// stored in two versions, and every other one. What is built stays, the
// sources and the log say what is wrong, and after conversion.MaxUnread the
// leader takes the webhook out of the definitions and builds what changed
// meanwhile.
func TestObjectsInTwoVersionsWithoutTheWebhook(t *testing.T) {
	k, n, b := inTwoVersions(t)
	before := k.remains(n)
	k.cutOff(true)
	n.stop()
	n.start()
	waitFor(t, "the restarted replica to lead", n.leads)
	for _, s := range b.stand(t, n, conversion.Failing) {
		if !strings.HasPrefix(s.Message, "the API server does not read objects through the webhook of this deployment, which answers the leader: the API server does not read the ") || !strings.HasSuffix(s.Message, "connection timed out") {
			t.Errorf("the sources say %q of %s", s.Message, s.Name)
		}
	}
	if got := k.Watches(); got != 9 {
		t.Errorf("the leader watches %d kinds, want all but the Routes", got)
	}
	if after := k.remains(n); !slices.Equal(after, before) {
		t.Errorf("during the outage there is %v, want %v", after, before)
	}
	// A new object takes no conversion.
	k.applyIn(beta, "argocd", "shop", refundsObject)

	for _, s := range b.stand(t, n, conversion.Unnamed) {
		if !strings.Contains(s.Message, "; it is named again after ") || s.Webhook != "" {
			t.Errorf("the sources say %+v", s)
		}
	}
	k.say(`{"strategy":"None"}`)
	k.h.soon("the builds of the change", func() bool { return len(n.buildsOf("staging")) == 2 && len(n.buildsOf("prod")) == 2 })
	k.follows("v1beta1")
	k.settled(n)
	if out := n.out.String(); !strings.Contains(out, `"kubernetes objects not read, the last set stays"`) || !strings.Contains(out, "the API server does not read the Route objects of namespace shop: conversion webhook for ruralz.io/v1") {
		t.Error("the log does not say which objects are not read, or why")
	}

	before = k.remains(n)
	k.cutOff(false)
	k.h.clk.Advance(conversion.HoldBack)
	k.names(n)
	b.stand(t, n, conversion.Named)
	k.follows("v1beta1")
	k.remain(n, "with the webhook again", before)
}

// TestStoredVersionIsNotTold: a leader that the API server does not tell which
// version it stores reads the objects in the newest one, through the webhook,
// and where the API server does not reach that, in the one before it. Nothing
// changes with either.
func TestStoredVersionIsNotTold(t *testing.T) {
	h := newHarness(t)
	k := h.install("v1alpha1", "v1beta1")
	k.Fail(1<<20, "get", kubeapi.Discovery, "", http.StatusForbidden)
	k.opened()
	n := h.trustedServe(crdSettings)
	k.names(n)
	k.follows("v1beta1")
	k.settled(n)
	before := k.remains(n)
	k.cutOff(true)
	n.stop()
	n.start()
	k.follows("v1alpha1", "routes", "upstreams", "gateways", "environments", "clusters")
	k.remain(n, "without the webhook", before)
	k.cutOff(false)
	k.apply("kubectl", "shop", strings.Replace(routeObject, `"timeout":"3s"`, `"timeout":"5s"`, 1))
	h.soon("the builds of a change", func() bool { return len(n.buildsOf("staging")) == 2 && len(n.buildsOf("prod")) == 2 })
	k.settled(n)
}
