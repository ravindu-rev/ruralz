// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package crd

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/ravindu-rev/ruralz/internal/config/convert"
	"github.com/ravindu-rev/ruralz/internal/config/diag"
	"github.com/ravindu-rev/ruralz/internal/config/loader"
	"github.com/ravindu-rev/ruralz/internal/control/fleet"
	"github.com/ravindu-rev/ruralz/internal/controlstore"
	"github.com/ravindu-rev/ruralz/internal/kube"
	"github.com/ravindu-rev/ruralz/pkg/config/v1alpha1"
)

func TestLimitsAreTheLoaders(t *testing.T) {
	// A set past the limits of a CRD source is one the pipeline refuses,
	// and one within them it reads.
	if MaxObjects != loader.DefaultMaxResources || MaxBytes != loader.DefaultMaxSourceBytes {
		t.Errorf("limits %d objects and %d bytes, want the loader's", MaxObjects, MaxBytes)
	}
}

func TestWatcherIsOffWithoutABinding(t *testing.T) {
	r := newRig(t)
	r.api.put(v1alpha1.KindRoute, "shop", "orders", `{}`, "kubectl")
	r.lead()
	r.quiet()
	if r.connected != 0 || r.api.lists != 0 {
		t.Errorf("%d connections and %d lists without a binding, want none", r.connected, r.api.lists)
	}
}

func TestWatcherFollowsItsSettings(t *testing.T) {
	// A binding starts a source of the eight namespaced kinds and
	// controlKinds one of the two cluster-scoped ones; both end with the
	// setting, and a namespace whose Environments change starts anew.
	r := newRig(t, "shop: staging")
	r.environment("staging", "prod")
	r.api.put(v1alpha1.KindGateway, "shop", "shop", `{}`, "kubectl")
	r.lead()
	r.until("the followers of shop", func() bool { return len(r.api.followed()) == 8 })
	if got := r.api.followed(); slices.ContainsFunc(got, func(s string) bool { return !strings.HasSuffix(s, "/shop") }) {
		t.Errorf("followed %v, want the kinds of shop", got)
	}
	if b := r.builds(1)[0]; !slices.Equal(b.Environments, []string{"staging"}) || b.Source.Name != "shop" {
		t.Errorf("built %v of %s, want staging of shop", b.Environments, b.Source.Name)
	}

	r.bind(true, "shop: prod staging")
	r.until("the followers of the control kinds", func() bool { return len(r.api.followed()) == 10 })
	if got := r.api.followed(); !slices.Contains(got, "environments/") || !slices.Contains(got, "clusters/") {
		t.Errorf("followed %v, want environments and clusters too", got)
	}
	if b := r.builds(2)[1]; !slices.Equal(b.Environments, []string{"prod"}) {
		t.Errorf("built %v after prod was bound, want it alone", b.Environments)
	}

	r.bind(false)
	r.until("every follower to end", func() bool { return len(r.api.followed()) == 0 })
	if r.connected != 1 {
		t.Errorf("%d connections, want one for every source", r.connected)
	}
}

func TestWatcherConnectsAgain(t *testing.T) {
	// Outside a Pod a binding is an error in the log, once, and tried again
	// with backoff, whatever else commits.
	r := newRig(t, "shop: staging")
	r.connects = []error{kube.ErrNotInCluster, kube.ErrNotInCluster, errors.New("no CA bundle")}
	r.lead()
	r.awaitDue(RetryMin)
	r.commit(controlstore.Put{Bucket: "test", Key: "x", Value: []byte("1")})
	r.awaitDue(RetryMin)
	if r.connected != 1 {
		t.Errorf("%d attempts before the backoff passed, want 1", r.connected)
	}
	r.until("the followers of shop", func() bool { return len(r.api.followed()) == 8 })
	if n := len(r.logs.lines("kubernetes objects not read")); n != 2 {
		t.Errorf("%d records for three failures of two causes, want 2", n)
	}
	if n := len(r.logs.lines(kube.ErrNotInCluster.Error())); n != 1 {
		t.Errorf("%d records name the cause that repeats, want 1", n)
	}
}

func TestSetIsTakenOnceItIsQuiet(t *testing.T) {
	// Each change starts the window again, so what is applied together is
	// built together.
	r := newRig(t, "shop: staging")
	r.environment("staging")
	r.lead()
	r.awaitDue(Window)
	for i := range 3 {
		r.clk.Advance(Window - time.Second)
		r.api.put(v1alpha1.KindRoute, "shop", fmt.Sprintf("r%d", i), `{}`, "kubectl")
		r.awaitDue(Window)
	}
	if n := len(r.builder.called()); n != 0 {
		t.Fatalf("%d builds while objects arrive, want none", n)
	}
	r.clk.Advance(Window)
	c := r.builds(1)[0]
	if n := len(c.Files); n != 4 || c.Files["routes/r2.json"] == nil {
		t.Errorf("built %d files, want ruralz.yaml and three Routes", n)
	}
	r.quiet()
	r.builds(1)
}

func TestSetIsTakenAfterTheMaximumDelay(t *testing.T) {
	// Objects that never stop changing hold a set back for MaxDelay at most.
	r := newRig(t, "shop: staging")
	r.environment("staging")
	r.lead()
	r.awaitDue(Window)
	const step = 4 * time.Second
	for i := range int(MaxDelay/step) - 1 {
		r.clk.Advance(step)
		r.api.put(v1alpha1.KindRoute, "shop", "orders", fmt.Sprintf(`{"n":%d}`, i), "kubectl")
		r.awaitDue(min(Window, MaxDelay-time.Duration(i+1)*step))
	}
	if n := len(r.builder.called()); n != 0 {
		t.Fatalf("%d builds before the maximum delay, want none", n)
	}
	r.clk.Advance(step)
	if c := r.builds(1)[0]; !strings.Contains(string(c.Files["routes/orders.json"]), `{"n":13}`) {
		t.Errorf("built %s, want the last change", c.Files["routes/orders.json"])
	}
}

func TestOnlyContentChangesASet(t *testing.T) {
	// A status write, a finalizer or an apply that changes nothing builds
	// nothing, and nor does one that the API server stores in another form;
	// a label does.
	r := newRig(t, "shop: staging")
	r.environment("staging")
	r.api.put(v1alpha1.KindRoute, "shop", "orders", `{"redirect":{}}`, "kubectl")
	r.lead()
	r.builds(1)
	r.quiet()
	r.api.put(v1alpha1.KindRoute, "shop", "orders", `{"redirect":{}}`, "argocd")
	r.quiet()
	r.api.put(v1alpha1.KindRoute, "shop", "orders", `{"redirect":{},"upstreams":null}`, "argocd")
	r.quiet()
	r.builds(1)
	r.api.edit(v1alpha1.KindRoute, "shop", "orders", func(o *kube.Object) { o.Labels = map[string]string{"team": "orders"} })
	if c := r.builds(2)[1]; !strings.Contains(string(c.Files["routes/orders.json"]), `"labels":{"team":"orders"}`) {
		t.Errorf("built %s, want the label", c.Files["routes/orders.json"])
	}
	// Back to what was built two sets ago is a change as well.
	r.api.edit(v1alpha1.KindRoute, "shop", "orders", func(o *kube.Object) { o.Labels = nil })
	if calls := r.builds(3); calls[2].Source.Ref != calls[0].Source.Ref {
		t.Errorf("the first set again has reference %s, want %s", calls[2].Source.Ref, calls[0].Source.Ref)
	}
}

func TestOutageStopsNewChangesOnly(t *testing.T) {
	// While any kind is not read nothing is taken, the log says so once, and
	// what was built stays; once every kind is read again the window starts
	// anew.
	r := newRig(t, "shop: staging")
	r.environment("staging")
	r.api.put(v1alpha1.KindRoute, "shop", "orders", `{}`, "kubectl")
	r.lead()
	r.builds(1)

	r.api.fail(errDown, v1alpha1.KindUpstream)
	r.api.put(v1alpha1.KindRoute, "shop", "orders", `{"n":1}`, "kubectl")
	records := func(text string, n int) func() bool {
		return func() bool { return len(r.logs.lines(text)) >= n }
	}
	r.until("the record of the outage", records("the last set stays", 1))
	r.quiet()
	r.builds(1)
	if lines := r.logs.lines("the last set stays"); len(lines) != 1 || !strings.Contains(lines[0], "kind=Upstream") || !strings.Contains(lines[0], errDown.Error()) {
		t.Errorf("log %v, want one record that names the kind and the cause", lines)
	}
	// A kind that fails and recovers over and over beside it is no news, and
	// the kinds of an API server that is gone fail one after the other.
	for range 10 {
		r.api.fail(errDown, v1alpha1.KindRoute)
		r.clk.Advance(Window - time.Second)
		r.api.fail(nil, v1alpha1.KindRoute)
		r.clk.Advance(Window - time.Second)
	}
	for _, k := range bundleKinds() {
		r.api.fail(errDown, k.name)
		r.clk.Advance(time.Second)
	}
	r.until("the record of every kind", records("the last set stays", 2))
	r.quiet()
	if lines := r.logs.lines("the last set stays"); len(lines) != 2 || !strings.Contains(lines[1], "Gateway, Upstream, Plugin, Policy, Consumer, AIProvider, AIModel, Route") {
		t.Errorf("log %v once every kind fails, want one other record of them all", lines)
	}

	r.api.put(v1alpha1.KindRoute, "shop", "late", `{}`, "kubectl")
	r.api.fail(nil)
	r.wait("the record of the recovery", records("kubernetes objects read again", 1))
	r.awaitDue(Window)
	r.clk.Advance(Window - time.Second)
	if n := len(r.builder.called()); n != 1 {
		t.Errorf("%d builds before the window after the outage passed, want 1", n)
	}
	if c := r.builds(2)[1]; c.Files["routes/late.json"] == nil || !strings.Contains(string(c.Files["routes/orders.json"]), `{"n":1}`) {
		t.Errorf("built %v after the outage, want both changes", c.Files)
	}

	// An outage that ends within the window says nothing, and one that
	// missed no change builds nothing.
	r.api.fail(errDown)
	r.clk.Advance(time.Second)
	r.api.resume()
	r.quiet()
	if n := len(r.logs.lines("the last set stays")); n != 2 {
		t.Errorf("%d records after a short outage, want no other", n)
	}
	r.api.fail(errDown)
	r.until("the record of the third outage", records("the last set stays", 3))
	r.api.resume()
	r.until("the record of its end", records("kubernetes objects read again", 2))
	r.quiet()
	if n := len(r.logs.lines("kubernetes objects read again")); n != 2 {
		t.Errorf("%d records of two recoveries, want 2", n)
	}
	r.builds(2)
}

func TestNewLeaderBuildsOnlyChangedNamespaces(t *testing.T) {
	r := newRig(t, "shop: staging", "pay: prod")
	r.environment("staging", "prod")
	for _, namespace := range []string{"shop", "pay"} {
		r.api.put(v1alpha1.KindRoute, namespace, "orders", `{}`, "kubectl")
	}
	r.lead()
	r.builds(2)
	r.unlead()
	proposals := r.store.Proposals
	r.api.put(v1alpha1.KindRoute, "pay", "orders", `{"n":1}`, "kubectl")

	r.w = r.watcher()
	r.lead()
	if c := r.builds(3)[2]; c.Source.Name != "pay" {
		t.Errorf("the new leader built %s, want pay alone", c.Source.Name)
	}
	r.quiet()
	r.builds(3)
	// The set of pay with its audit entry, and its build.
	if n := r.store.Proposals - proposals; n != 2 {
		t.Errorf("%d proposals by the new leader, want 2", n)
	}
	if n := len(r.audits()); n != 3 {
		t.Errorf("%d audit entries for three changes", n)
	}
}

func TestChangeIsRecordedAndAuditedOnce(t *testing.T) {
	// A set is committed with the time of its newest change and the field
	// managers that made it what it is, none verified, before it is built,
	// and audited once for each of them, whatever the build takes.
	r := newRig(t, "shop: staging")
	r.environment("staging")
	r.api.put(v1alpha1.KindRoute, "shop", "orders", `{}`, "kubectl")
	r.clk.Advance(10 * time.Second)
	r.api.put(v1alpha1.KindUpstream, "shop", "orders", `{}`, "argocd-controller")
	first := r.clk.Now()
	r.builder.errs = []error{errors.New("registry gone"), errors.New("registry gone")}
	r.lead()
	src := r.builds(3)[2].Source
	if want := (fleet.Source{Kind: fleet.SourceCRD, Name: "shop", Ref: src.Ref, Time: first}); src.Kind != want.Kind || src.Name != want.Name || !src.Time.Equal(want.Time) || !strings.HasPrefix(src.Ref, "sha256:") {
		t.Errorf("source %+v, want %+v", src, want)
	}
	if got := authorsOf(src); got != "argocd-controller kubectl" || src.ApprovalsNeeded() != 2 {
		t.Errorf("authors %q need %d approvers, want both managers and 2", got, src.ApprovalsNeeded())
	}
	set, ok := r.objectSet("shop")
	if !ok || set.Source.Ref != src.Ref || set.At.Before(first.Add(Window)) {
		t.Errorf("recorded %+v, %v", set, ok)
	}
	want := []string{"argocd-controller namespace shop " + src.Ref, "kubectl namespace shop " + src.Ref}
	if got := r.audits(); !slices.Equal(got, want) {
		t.Errorf("audited %q, want %q", got, want)
	}

	// Only who changed it since is an author of the next set.
	r.api.put(v1alpha1.KindRoute, "shop", "orders", `{"n":1}`, "helm")
	if src := r.builds(4)[3].Source; authorsOf(src) != "helm" || !src.Time.After(first) {
		t.Errorf("source %+v, want helm's later change", src)
	}

	// A deletion names nobody, needs two approvers and is audited.
	r.api.remove(v1alpha1.KindUpstream, "shop", "orders")
	last := r.builds(5)[4].Source
	if len(last.Authors) != 0 || last.ApprovalsNeeded() != 2 || last.Time.Before(first) {
		t.Errorf("source %+v of a deletion, want no author", last)
	}
	if got := r.audits(); len(got) != 4 || got[3] != " namespace shop "+last.Ref {
		t.Errorf("audited %q, want the deletion without a name", got)
	}
}

func TestAuthorsOfASetThatWasNotCommitted(t *testing.T) {
	// A change that no quorum took is part of the next set, and so are its
	// authors.
	r := newRig(t, "shop: staging")
	r.environment("staging")
	r.api.put(v1alpha1.KindRoute, "shop", "orders", `{}`, "kubectl")
	r.lead()
	r.builds(1)
	r.store.SetLeading(false)
	r.api.put(v1alpha1.KindRoute, "shop", "orders", `{"n":1}`, "ana")
	r.until("a refused commit", func() bool { return len(r.logs.lines("commit the object set")) > 0 })
	// Kubernetes keeps one entry a manager: ana's own is replaced here, as
	// when another API server's clock is behind.
	r.api.edit(v1alpha1.KindRoute, "shop", "orders", func(o *kube.Object) {
		o.Spec, o.Changes = []byte(`{"n":2}`), []kube.Change{{Manager: "bo", Time: testTime().Add(-time.Hour)}}
	})
	r.until("its refused commit", func() bool { return len(r.logs.lines("commit the object set")) > 1 })
	r.store.SetLeading(true)
	if got := authorsOf(r.builds(2)[1].Source); got != "ana bo" {
		t.Errorf("authors %q, want ana and bo", got)
	}
	if n := len(r.audits()); n != 3 {
		t.Errorf("%d audit entries, want 3", n)
	}
	if n := len(r.logs.lines("kubernetes object set not applied")); n > 2 {
		t.Errorf("%d records of one cause, want one a set", n)
	}
}

func TestAuthorsAreBounded(t *testing.T) {
	r := newRig(t, "shop: staging")
	r.environment("staging")
	r.api.edit(v1alpha1.KindRoute, "shop", "orders", func(o *kube.Object) {
		o.Spec = []byte(`{}`)
		for i := range MaxAuthors + 5 {
			o.Changes = append(o.Changes, kube.Change{Manager: fmt.Sprintf("m%03d", i), Time: testTime()})
		}
	})
	r.lead()
	src := r.builds(1)[0].Source
	if n := len(src.Authors); n != MaxAuthors || src.Authors[0].Name != "m000" || len(r.audits()) != MaxAuthors {
		t.Errorf("%d authors from %s and %d audit entries, want the first %d by name", n, src.Authors[0].Name, len(r.audits()), MaxAuthors)
	}
}

func TestNamespaceWithoutObjects(t *testing.T) {
	// One that never held an object builds nothing. One that lost its last
	// object is a change, which no Bundle without a Gateway survives.
	r := newRig(t, "shop: staging")
	r.environment("staging")
	r.lead()
	r.quiet()
	r.builds(0)
	if _, ok := r.objectSet("shop"); ok || len(r.audits()) != 0 {
		t.Error("an empty namespace was recorded")
	}
	r.api.put(v1alpha1.KindGateway, "shop", "shop", `{}`, "kubectl")
	r.builds(1)
	r.api.remove(v1alpha1.KindGateway, "shop", "shop")
	c := r.builds(2)[1]
	if root, ok := c.Files[loader.RootFile]; len(c.Files) != 1 || !ok || len(root) != 0 {
		t.Errorf("built %v, want an empty root file", c.Files)
	}
	res, err := newPipeline(t).Run(t.Context(), requestOf(c.Files))
	if err != nil || res.Diagnostics.FirstErrorCode() != loader.CodeGateway || res.Stopped {
		t.Fatalf("the pipeline says %v, %v, want %s", res.Diagnostics, err, loader.CodeGateway)
	}
	// The conditions carry the message to authors who know objects, no files.
	for _, d := range res.Diagnostics {
		if d.Code == loader.CodeGateway && strings.Contains(d.Message, loader.RootFile) {
			t.Errorf("the message names a file that no object is in: %s", d.Message)
		}
	}
}

func TestBuildIsTriedAgain(t *testing.T) {
	// What a build could not have is asked for again after a backoff, for
	// the Environments that still lack their build, and logged once.
	r := newRig(t, "shop: prod staging")
	r.environment("staging", "prod")
	r.api.put(v1alpha1.KindRoute, "shop", "orders", `{}`, "kubectl")
	r.builder.fail(errDown)
	r.lead()
	r.awaitDue(Window)
	r.clk.Advance(Window)
	r.wait("the record of the first attempt", func() bool { return len(r.logs.lines("kubernetes object set not applied")) == 1 })
	r.commit(controlstore.Put{Bucket: "test", Key: "x", Value: []byte("1")})
	r.clk.Advance(RetryMin - time.Millisecond)
	if n := len(r.builder.called()); n != 1 {
		t.Errorf("%d attempts before the backoff passed, want 1", n)
	}
	r.until("the second attempt", func() bool { return len(r.builder.called()) >= 2 })
	// Another build of staging comes about meanwhile.
	r.builder.mu.Lock()
	both := len(r.builder.calls)
	err := r.builder.record(t.Context(), "staging", r.builder.calls[0].Source, nil)
	r.builder.mu.Unlock()
	if err != nil {
		t.Fatal(err)
	}
	r.until("an attempt after it", func() bool { return len(r.builder.called()) > both+1 })
	r.builder.fail(nil)
	r.until("prod's Revision", func() bool {
		var built bool
		if err := r.store.View(func(v controlstore.View) { _, built, _ = newestBuild(v, "prod") }); err != nil {
			t.Fatal(err)
		}
		return built
	})
	calls := r.builder.called()
	for i, c := range calls {
		// The attempt that was under way may be of both still.
		if i < both && !slices.Equal(c.Environments, []string{"prod", "staging"}) || i > both && !slices.Equal(c.Environments, []string{"prod"}) {
			t.Errorf("attempt %d of %d builds %v, with staging built after %d", i+1, len(calls), c.Environments, both)
		}
	}
	r.quiet()
	r.builds(len(calls))
	if n := len(r.logs.lines("kubernetes object set not applied")); n != 1 {
		t.Errorf("%d records of one cause, want 1", n)
	}
}

func TestInvalidBundleWaitsForTheNextChange(t *testing.T) {
	r := newRig(t, "shop: staging")
	r.environment("staging")
	r.api.put(v1alpha1.KindRoute, "shop", "orders", `{}`, "kubectl")
	r.builder.invalid = func(string, Change) diag.List {
		return diag.List{{Code: "RZ-CFG-005", Severity: diag.SeverityError, Message: "no"}}
	}
	r.lead()
	r.builds(1)
	r.quiet()
	r.builds(1)

	// Neither does a new leader build it again.
	r.unlead()
	r.w = r.watcher()
	r.lead()
	r.quiet()
	r.builds(1)

	r.api.put(v1alpha1.KindRoute, "shop", "orders", `{"n":1}`, "kubectl")
	r.builds(2)
}

func TestBuildIsAskedForUntilTheArtifactIsThere(t *testing.T) {
	// A Builder that records the failed build and returns an error too is
	// called again with backoff, by a new leader at once. Meanwhile the
	// objects say what is missing.
	r := newRig(t, "shop: staging")
	r.environment("staging")
	r.api.put(v1alpha1.KindPlugin, "shop", "geo", `{}`, "kubectl")
	r.builder.invalid = func(string, Change) diag.List {
		return diag.List{{Code: "RZ-CFG-028", Severity: diag.SeverityError, Resource: &diag.ResourceID{Kind: "Plugin", Name: "geo"}, Message: "not found"}}
	}
	r.builder.after(errDown)
	r.lead()
	r.until("three attempts", func() bool { return len(r.builder.called()) >= 3 })
	r.until("the condition", r.is(v1alpha1.KindPlugin, "geo", typeResolvedRefs, "False RefNotFound: Environment staging: RZ-CFG-028: not found"))
	r.unlead()
	before := len(r.builder.called())
	r.w = r.watcher()
	r.lead()
	r.awaitDue(Window)
	r.clk.Advance(Window)
	r.wait("the new leader's attempt", func() bool { return len(r.builder.called()) == before+1 })
	r.builder.mu.Lock()
	r.builder.invalid = nil
	r.builder.mu.Unlock()
	r.builder.after(nil)
	r.until("the condition", r.is(v1alpha1.KindPlugin, "geo", typeResolvedRefs, "True ResolvedRefs"))
	calls := len(r.builder.called())
	r.quiet()
	if n := len(r.builder.called()); n != calls {
		t.Errorf("%d builds after the one that succeeded, want none", n-calls)
	}
}

func TestDefinitionsDecideWhatIsBuilt(t *testing.T) {
	// An Environment builds once it is defined, and again when what a build
	// reads of its definition changes: its overlay and its variables.
	r := newRig(t, "shop: staging prod")
	r.environment("staging")
	r.api.put(v1alpha1.KindRoute, "shop", "orders", `{}`, "kubectl")
	r.lead()
	define := func(spec v1alpha1.EnvironmentSpec) {
		r.put(fleet.BucketEnvironments, "prod", fleet.Environment{Name: "prod", Spec: spec, Source: fleet.Source{Kind: fleet.SourceGit}, At: r.clk.Now()})
	}
	if c := r.builds(1)[0]; !slices.Equal(c.Environments, []string{"staging"}) {
		t.Errorf("built %v, want the defined Environment alone", c.Environments)
	}
	r.quiet()
	r.builds(1)
	define(v1alpha1.EnvironmentSpec{})
	if c := r.builds(2)[1]; !slices.Equal(c.Environments, []string{"prod"}) {
		t.Errorf("built %v, want prod", c.Environments)
	}
	approve := true
	define(v1alpha1.EnvironmentSpec{Promotion: &v1alpha1.Promotion{From: "staging", RequireApproval: &approve}})
	r.quiet()
	r.builds(2)
	define(v1alpha1.EnvironmentSpec{Variables: map[string]string{"HOST": "eu"}})
	r.builds(3)
	define(v1alpha1.EnvironmentSpec{Overlay: "eu", Variables: map[string]string{"HOST": "eu"}})
	r.builds(4)
}

func TestPushedBuildsAreNoneOfTheNamespace(t *testing.T) {
	// A pushed Bundle builds beside the namespace, which stays the primary
	// source: its set is not built again over it, by a new leader either.
	r := newRig(t, "shop: staging")
	r.environment("staging")
	r.api.put(v1alpha1.KindRoute, "shop", "orders", `{}`, "kubectl")
	r.lead()
	r.builds(1)
	r.builder.mu.Lock()
	err := r.builder.record(t.Context(), "staging", fleet.Source{Kind: fleet.SourcePush, Name: "ana", Ref: "sha256:0"}, nil)
	r.builder.mu.Unlock()
	if err != nil {
		t.Fatal(err)
	}
	r.unlead()
	r.w = r.watcher()
	r.lead()
	r.quiet()
	r.builds(1)

	// The build of another source is not the set's.
	r.builder.mu.Lock()
	err = r.builder.record(t.Context(), "staging", fleet.Source{Kind: fleet.SourceGit, Name: "https://git.example", Ref: "0"}, nil)
	r.builder.mu.Unlock()
	if err != nil {
		t.Fatal(err)
	}
	r.unlead()
	r.w = r.watcher()
	r.lead()
	r.builds(2)
}

func TestSetPastItsLimits(t *testing.T) {
	// A namespace past the limits is one change, whatever changes in it,
	// that the pipeline refuses. Once the objects kept are fewer it is
	// listed again, at most every RelistInterval, and is a set like any
	// other as soon as it fits.
	r := newRig(t, "shop: staging")
	r.environment("staging")
	r.w.max.objects = 3
	name := func(i int) string { return fmt.Sprintf("r%d", i) }
	for i := range 9 {
		r.api.put(v1alpha1.KindRoute, "shop", name(i), `{}`, "kubectl")
	}
	lists := func(n int) func() bool {
		return func() bool {
			r.api.mu.Lock()
			defer r.api.mu.Unlock()
			return r.api.lists == n*len(bundleKinds())
		}
	}
	r.lead()
	r.awaitDue(Window)
	r.clk.Advance(Window)
	r.wait("the build", func() bool { return len(r.builder.called()) == 1 })
	if n := len(r.builder.called()[0].Files); n != 5 {
		t.Errorf("%d files, want ruralz.yaml, three Routes and the one past the limit", n)
	}
	r.api.put(v1alpha1.KindRoute, "shop", name(1), `{"n":1}`, "kubectl")
	r.awaitDue(Window)
	r.clk.Advance(Window)

	// r0 to r3 are kept: without three of them the others are asked for,
	// RelistInterval after the first list.
	for i := range 3 {
		r.api.remove(v1alpha1.KindRoute, "shop", name(i))
	}
	r.awaitDue(Window)
	r.clk.Advance(Window)
	r.awaitDue(RelistInterval - 3*Window)
	r.clk.Advance(RelistInterval - 3*Window)
	r.wait("the second list", lists(2))
	// Six are left and four kept, so the same again, no sooner.
	r.api.remove(v1alpha1.KindRoute, "shop", name(3))
	r.api.remove(v1alpha1.KindRoute, "shop", name(4))
	r.awaitDue(Window)
	r.clk.Advance(Window)
	r.awaitDue(RelistInterval - Window)
	r.clk.Advance(RelistInterval - Window - time.Second)
	if !lists(2)() {
		t.Error("listed again before RelistInterval passed")
	}
	r.clk.Advance(time.Second)
	r.wait("the third list", lists(3))
	if n := len(r.builder.called()); n != 1 || len(r.audits()) != 1 {
		t.Errorf("%d builds and %d audit entries while past the limits, want 1 each", n, len(r.audits()))
	}

	// Four are left and all kept: one less fits, without a list.
	r.api.remove(v1alpha1.KindRoute, "shop", name(5))
	c := r.builds(2)[1]
	if len(c.Files) != 4 || c.Files["routes/r8.json"] == nil {
		t.Errorf("built %d files, want ruralz.yaml and the three Routes left", len(c.Files))
	}
	r.quiet()
	if !lists(3)() {
		t.Error("listed again though nothing was left out")
	}
}

func TestBytesCountTowardTheLimits(t *testing.T) {
	r := newRig(t, "shop: staging")
	r.environment("staging")
	r.w.max.bytes = 1000
	for i := range 5 {
		r.api.put(v1alpha1.KindRoute, "shop", fmt.Sprintf("r%d", i), `{"x":"`+strings.Repeat("x", 500)+`"}`, "kubectl")
	}
	r.lead()
	if c := r.builds(1)[0]; len(c.Files) != 3 {
		t.Errorf("%d files, want ruralz.yaml and the two Routes that pass 1000 bytes", len(c.Files))
	}
}

func TestEqualNamespacesAreOneChange(t *testing.T) {
	// promotion.from asks whether another Environment completed the change:
	// two namespaces that hold the same objects have one reference.
	r := newRig(t, "shop-staging: staging", "shop-prod: prod")
	r.environment("staging", "prod")
	for _, namespace := range []string{"shop-prod", "shop-staging"} {
		r.api.put(v1alpha1.KindRoute, namespace, "orders", `{"n":1}`, namespace)
		r.clk.Advance(time.Minute)
	}
	r.lead()
	if c := r.builds(2); c[0].Source.Ref != c[1].Source.Ref || c[0].Source.Name == c[1].Source.Name {
		t.Errorf("sources %+v and %+v, want one reference", c[0].Source, c[1].Source)
	}
}

func TestBuildEndsWithTheTerm(t *testing.T) {
	// Losing the lead cancels a build under way and is no failure.
	r := newRig(t, "shop: staging")
	r.environment("staging")
	r.api.put(v1alpha1.KindRoute, "shop", "orders", `{}`, "kubectl")
	started := make(chan struct{})
	r.w.o.Builder = builderFunc(func(ctx context.Context, _ Change) error {
		close(started)
		<-ctx.Done()
		return ctx.Err()
	})
	r.lead()
	r.until("the build", func() bool {
		select {
		case <-started:
			return true
		default:
			return false
		}
	})
	r.unlead()
	if n := len(r.logs.lines("level=WARN")); n != 0 {
		t.Errorf("%d warnings, want none", n)
	}
}

type builderFunc func(ctx context.Context, c Change) error

func (f builderFunc) Build(ctx context.Context, c Change) error { return f(ctx, c) }

func (f builderFunc) Stands(fleet.Environment, fleet.Build, fleet.Source) (bool, error) {
	return false, nil
}

func (f builderFunc) Converters() (*convert.Registry, error) { return convert.Default(), nil }

func TestUnreadableRecords(t *testing.T) {
	// A record that does not decode stops the namespace's work with an error
	// in the log, and is read again until somebody mends it.
	r := newRig(t, "shop: staging")
	r.environment("staging")
	r.api.put(v1alpha1.KindRoute, "shop", "orders", `{}`, "kubectl")
	r.commit(controlstore.Put{Bucket: fleet.BucketBuilds, Key: fleet.Key("staging", "0"), Value: []byte("{")})
	r.lead()
	r.until("both records", func() bool {
		return len(r.logs.lines("kubernetes object set not applied")) > 0 && len(r.logs.lines("kubernetes status not written")) > 0
	})
	r.quiet()
	r.builds(0)
	r.commit(controlstore.Delete{Bucket: fleet.BucketBuilds, Key: fleet.Key("staging", "0")})
	r.builds(1)
	r.until("the conditions", r.is(v1alpha1.KindRoute, "orders", typeAccepted, "True Accepted"))
	if n := len(r.logs.lines("level=WARN")); n != 2 {
		t.Errorf("%d warnings of one cause, want one for each part", n)
	}
}

func TestFilesServeAnEmptyDirectory(t *testing.T) {
	if _, err := fs.Stat(Files{}, "."); err != nil {
		t.Errorf("Stat of the root: %v", err)
	}
}

func TestBackoffIsFullJitter(t *testing.T) {
	w := New(Options{Rand: zeroSource{}})
	top := New(Options{Rand: fullSource{}})
	for n, ceiling := range map[int]time.Duration{1: 2 * time.Second, 2: 4 * time.Second, 5: 32 * time.Second, 6: RetryMax, 1000: RetryMax} {
		if got := w.backoff(n); got != RetryMin {
			t.Errorf("the shortest backoff after %d failures is %v, want %v", n, got, RetryMin)
		}
		if got := top.backoff(n); got != ceiling {
			t.Errorf("the longest backoff after %d failures is %v, want %v", n, got, ceiling)
		}
	}
	free := New(Options{})
	for range 100 {
		if d := free.backoff(3); d < RetryMin || d > 8*time.Second {
			t.Fatalf("backoff %v, want 1s to 8s", d)
		}
	}
}

// fullSource makes every backoff the longest.
type fullSource struct{}

func (fullSource) Uint64() uint64 { return 1<<64 - 1 }
