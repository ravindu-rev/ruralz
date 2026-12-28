// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package gitops

import (
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/ravindu-rev/ruralz/internal/clock/clocktest"
	"github.com/ravindu-rev/ruralz/internal/config/hub"
	"github.com/ravindu-rev/ruralz/internal/control/access"
	"github.com/ravindu-rev/ruralz/internal/control/audit"
	"github.com/ravindu-rev/ruralz/internal/control/builder"
	"github.com/ravindu-rev/ruralz/internal/control/config"
	"github.com/ravindu-rev/ruralz/internal/control/definition"
	"github.com/ravindu-rev/ruralz/internal/control/fleet"
	"github.com/ravindu-rev/ruralz/internal/control/gitsig"
	"github.com/ravindu-rev/ruralz/internal/controlstore"
	"github.com/ravindu-rev/ruralz/internal/controlstore/controlstoretest"
	"github.com/ravindu-rev/ruralz/internal/errcode"
	"github.com/ravindu-rev/ruralz/internal/signed"
	"github.com/ravindu-rev/ruralz/internal/testkit/gitserver"
	"github.com/ravindu-rev/ruralz/internal/testkit/versions"
	"github.com/ravindu-rev/ruralz/internal/ulid"
	"github.com/ravindu-rev/ruralz/pkg/config/v1alpha1"
)

// The definitions and files the tests commit.
const (
	devDoc       = "apiVersion: ruralz/v1alpha1\nkind: Environment\nmetadata: {name: dev}\nspec: {variables: {ORDERS_ADDR: \"orders.dev:80\"}}\n"
	prodDoc      = "apiVersion: ruralz/v1alpha1\nkind: Environment\nmetadata: {name: prod}\nspec: {variables: {ORDERS_ADDR: \"orders.prod:80\"}, promotion: {from: dev, requireApproval: true}}\n"
	paymentsDoc  = "apiVersion: ruralz/v1alpha1\nkind: Environment\nmetadata: {name: payments}\nspec: {variables: {ORDERS_ADDR: \"orders.pay:80\"}}\n"
	devClusters  = "apiVersion: ruralz/v1alpha1\nkind: Cluster\nmetadata: {name: dev-1}\nspec: {environment: dev, rollout: {strategy: all-at-once}}\n"
	upstreamDoc  = "apiVersion: ruralz/v1alpha1\nkind: Upstream\nmetadata: {name: orders}\nspec: {protocol: http, endpoints: [{address: \"${ORDERS_ADDR}\"}]}\n"
	routeDoc     = "apiVersion: ruralz/v1alpha1\nkind: Route\nmetadata: {name: orders}\nspec: {match: {path: {prefix: /orders}}, upstreams: [{name: orders}]}\n"
	pluginDoc    = "apiVersion: ruralz/v1alpha1\nkind: Plugin\nmetadata: {name: deny}\nspec: {image: \"registry.example/acme/deny@sha256:1111111111111111111111111111111111111111111111111111111111111111\", abi: ruralz.plugin.v1, phases: [onRequestHeaders], capabilities: [response.send]}\n"
	signDoc      = "apiVersion: ruralz/v1alpha1\nkind: Policy\nmetadata: {name: sign}\nspec: {type: auth.jwt-sign, config: {algorithm: RS256, paths: [data.token], signingKey: {secretRef: {provider: file, name: /run/key.pem}}}}\n"
	environments = "control/environments.yaml"
)

// shop returns the files of a repository with two Environments and their
// Bundle, with others added, replaced or, when empty, left out.
func shop(files map[string]string) map[string]string {
	out := map[string]string{
		environments: devDoc + "---\n" + prodDoc, "bundle/ruralz.yaml": gatewayDoc, "bundle/upstreams.yaml": upstreamDoc, "bundle/routes.yaml": routeDoc,
	}
	maps.Copy(out, files)
	maps.DeleteFunc(out, func(_, text string) bool { return text == "" })
	return out
}

// rig runs a Controller over a Git server and an in-memory Control Store.
type rig struct {
	*Controller
	clk    *clocktest.Fake
	store  *controlstoretest.Store
	server *gitserver.Server
	origin *gitserver.Repo
	stop   func()

	// noted wakes until after a change of what mu guards.
	noted chan struct{}

	mu      sync.Mutex
	cfg     *config.Config
	key     *ecdsa.PrivateKey
	users   []access.SigningKey
	trust   string
	online  error
	pulls   int
	fetches []bool
	kept    []string
	failed  []string
	// between runs in a pass once the definitions are applied, before the
	// builds, with the names of the Environments.
	between func(environments []string)
}

// Fetch fails the online check of a Plugin.
func (r *rig) Fetch(context.Context, string) ([]byte, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.pulls++
	return nil, r.online
}

var _ hub.PluginArtifacts = (*rig)(nil)

// newRig returns a rig whose server holds the empty repository shop, which
// git.url names.
func newRig(t *testing.T) *rig {
	t.Helper()
	clk := clocktest.New(time.Date(2026, 12, 1, 12, 0, 0, 0, time.UTC))
	r := &rig{
		clk: clk, store: controlstoretest.New(clk), server: gitserver.Start(t, gitserver.Options{}), noted: make(chan struct{}, 1),
		key: newKey(t), online: errors.New("the registry does not answer"),
	}
	r.origin = r.server.Create("shop")
	r.cfg = &config.Config{Git: config.Git{Repository: r.repository(t, "shop")}}
	r.Controller = r.controller(t, t.TempDir())
	t.Cleanup(func() { r.halt() })
	return r
}

// controller returns another Controller over the rig, as another replica's.
func (r *rig) controller(t *testing.T, dir string) *Controller {
	t.Helper()
	b, err := builder.New(builder.Options{
		Store: r.store, Clock: r.clk, Workers: 1, PluginArtifacts: r,
		Signer: func() (signed.Signer, error) {
			r.mu.Lock()
			defer r.mu.Unlock()
			if r.key == nil {
				return nil, errcode.Errorf(builder.CodeKey, "no online key")
			}
			return signed.KeySigner{Key: r.key}, nil
		},
		Failed: func(environment, code string) { r.note(func() { r.failed = append(r.failed, environment+" "+code) }) },
	})
	if err != nil {
		t.Fatal(err)
	}
	c, err := New(Options{
		Dir: dir, Store: r.store, Builder: b, Clock: r.clk, Actor: audit.Actor{Kind: audit.ActorReplica, Name: "r1"},
		Definitions: definition.New(definition.Options{Store: r.store, Clock: r.clk, Active: func(k fleet.SourceKind) bool { return k == fleet.SourceGit }}),
		Config:      func() *config.Config { r.mu.Lock(); defer r.mu.Unlock(); return r.cfg },
		SigningKeys: func() ([]access.SigningKey, error) { r.mu.Lock(); defer r.mu.Unlock(); return r.users, nil },
		Trust:       func() string { r.mu.Lock(); defer r.mu.Unlock(); return r.trust },
		Fetched:     func(ok bool) { r.note(func() { r.fetches = append(r.fetches, ok) }) },
		Kept: func(names []string) {
			var between func([]string)
			r.note(func() { r.kept, between = names, r.between })
			if between != nil {
				between(names)
			}
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	return c
}

func newKey(t *testing.T) *ecdsa.PrivateKey {
	t.Helper()
	k, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	return k
}

// repository returns the settings of a repository of the rig's server.
func (r *rig) repository(t *testing.T, name string) config.Repository {
	t.Helper()
	return config.Repository{URL: r.server.URL(name), Branch: "main", CAFile: r.server.CAFile(t)}
}

// note changes what the rig's hooks return or hold.
func (r *rig) note(fn func()) {
	r.mu.Lock()
	defer r.mu.Unlock()
	fn()
	wake(r.noted)
}

// reload applies a changed copy of the process configuration.
func (r *rig) reload(change func(*config.Config)) {
	r.note(func() {
		next := *r.cfg
		change(&next)
		r.cfg = &next
	})
	r.Reload()
}

// lead starts a leader term.
func (r *rig) lead(t *testing.T) {
	t.Helper()
	ctx, cancel := context.WithCancel(t.Context())
	done := make(chan struct{})
	c := r.Controller
	go func() {
		defer close(done)
		c.Run(ctx)
	}()
	r.stop = func() {
		cancel()
		<-done
	}
}

// halt ends the leader term, if any.
func (r *rig) halt() {
	if r.stop != nil {
		r.stop()
		r.stop = nil
	}
}

// commit writes files to a branch of the shop repository.
func (r *rig) commit(t *testing.T, message string, files map[string]string) string {
	t.Helper()
	return commitText(t, r.origin, message, files)
}

// limit bounds how long a test waits for the Controller, in real time: only
// a test that fails gets there. TestEditorReads fetches a file above the
// 64 MiB of a source, which the race detector makes take half a minute on a
// busy machine.
const limit = 3 * time.Minute

// until waits until cond holds, looking again after every change of the
// committed state and of what the rig's hooks hold.
func (r *rig) until(t *testing.T, what string, cond func() bool) {
	t.Helper()
	late := time.After(limit)
	for {
		changed := r.store.Changed()
		if cond() {
			return
		}
		select {
		case <-changed:
		case <-r.noted:
		case <-late:
			t.Fatalf("waited too long for %s; the audit log is\n%s", what, strings.Join(r.audits(t), "\n"))
		}
	}
}

// await waits until cond holds for the committed state it is given. It must
// not read the store itself: a read inside a read waits for a write that
// waits for the first one.
func (r *rig) await(t *testing.T, what string, cond func(controlstore.View) bool) {
	t.Helper()
	r.until(t, what, func() (ok bool) {
		if err := r.store.View(func(v controlstore.View) { ok = cond(v) }); err != nil {
			t.Fatal(err)
		}
		return ok
	})
}

// builds returns an Environment's builds, newest first.
func (r *rig) builds(t *testing.T, environment string) []fleet.Build {
	t.Helper()
	var out []fleet.Build
	if err := view(r.store, func(v controlstore.View) (err error) {
		out, err = fleet.Builds(v, environment)
		return err
	}); err != nil {
		t.Fatal(err)
	}
	return out
}

// built waits until an Environment's newest build is of a commit and
// returns it.
func (r *rig) built(t *testing.T, environment, commit string) fleet.Build {
	t.Helper()
	return r.awaitBuild(t, "a build of "+environment+" at "+commit, environment, func(builds []fleet.Build) bool { return builds[0].Source.Ref == commit })
}

// awaitBuild waits until cond holds for the builds of an Environment, one or
// more, newest first, and returns the newest. None comes while control/ of the
// newest commit is refused and nothing in force defines the Environment, which
// ends the test at once with the reason.
func (r *rig) awaitBuild(t *testing.T, what, environment string, cond func([]fleet.Build) bool) fleet.Build {
	t.Helper()
	var out fleet.Build
	r.awaitCommit(t, what, func(v controlstore.View) (done, never bool) {
		builds, err := fleet.Builds(v, environment)
		if err != nil {
			return false, false
		}
		if len(builds) > 0 && cond(builds) {
			out = builds[0]
			return true, false
		}
		_, _, defined, err := fleet.Get[fleet.Environment](v, fleet.BucketEnvironments, environment)
		return false, err == nil && !defined
	})
	return out
}

// awaitDefinitions waits until the definitions of the newest commit are in
// force. They never are once they are refused, which ends the test at once with
// the reason.
func (r *rig) awaitDefinitions(t *testing.T) {
	t.Helper()
	tip := r.origin.Tip("main")
	r.awaitCommit(t, "the definitions of commit "+tip, func(v controlstore.View) (done, never bool) {
		d, _, err := fleet.DefinitionsOf(v, fleet.SourceGit)
		return err == nil && d.InForce == tip, true
	})
}

// awaitCommit waits until cond is done for the committed state. Where cond
// says that it never will be while control/ of the newest commit is refused, a
// refusal ends the test at once with the reason.
func (r *rig) awaitCommit(t *testing.T, what string, cond func(controlstore.View) (done, never bool)) {
	t.Helper()
	var refused fleet.Definitions
	tip := r.origin.Tip("main")
	r.await(t, what, func(v controlstore.View) bool {
		done, never := cond(v)
		if done || !never {
			return done
		}
		d, _, err := fleet.DefinitionsOf(v, fleet.SourceGit)
		if err != nil || d.Code == "" || d.Source.Ref != tip {
			return false
		}
		refused = d
		return true
	})
	if refused.Code != "" {
		t.Fatalf("waiting for %s never ends, since control/ of commit %s is refused with %s: %s", what, tip, refused.Code, refused.Diagnostics)
	}
}

// source returns the record of a tracked branch, zero for none.
func (r *rig) source(t *testing.T, url string) fleet.GitSource {
	t.Helper()
	var g fleet.GitSource
	if err := view(r.store, func(v controlstore.View) (err error) {
		g, _, _, err = fleet.Get[fleet.GitSource](v, fleet.BucketGitSources, fleet.GitSourceKey(url, "main"))
		return err
	}); err != nil {
		t.Fatal(err)
	}
	return g
}

// audits returns the audit log as "actor action result target" lines.
func (r *rig) audits(t *testing.T) []string {
	t.Helper()
	var out []string
	if err := view(r.store, func(v controlstore.View) error {
		for _, e := range v.AuditEntries() {
			var a audit.Entry
			if err := json.Unmarshal(e.Data, &a); err != nil {
				return err
			}
			out = append(out, a.Actor.Kind+" "+a.Action+" "+a.Result+" "+strings.ReplaceAll(a.Target, r.server.URL(""), ""))
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	return out
}

// due waits until a timer is due in d, as the Controller's are once it has
// done what the time before gave it to do.
func (r *rig) due(t *testing.T, d time.Duration) {
	t.Helper()
	ctx, cancel := context.WithTimeout(t.Context(), limit)
	defer cancel()
	if err := r.clk.BlockUntilDue(ctx, r.clk.Now().Add(d)); err != nil {
		t.Fatalf("nothing is due in %s: %v", d, err)
	}
}

// advance moves the clock by d once a timer is due then.
func (r *rig) advance(t *testing.T, d time.Duration) {
	t.Helper()
	r.due(t, d)
	r.clk.Advance(d)
}

// pollBoth moves the clock on to the next poll of the two repositories of a
// test, once each waits for it: one that is still at the fetch before would
// poll only later.
func (r *rig) pollBoth(t *testing.T) {
	t.Helper()
	ctx, cancel := context.WithTimeout(t.Context(), limit)
	defer cancel()
	if err := r.clk.BlockUntilAllDue(ctx, r.clk.Now().Add(PollInterval), 2); err != nil {
		t.Fatalf("a repository does not wait for its next poll: %v", err)
	}
	r.clk.Advance(PollInterval)
}

// TestController follows a repository: it applies control/, builds every
// Environment with its own variables at each commit a poll finds, and
// records the source and who changed what.
func TestController(t *testing.T) {
	r := newRig(t)
	first := r.commit(t, "Add the shop\n\nAll of it.", shop(nil))
	r.lead(t)
	dev, prod := r.built(t, "dev", first), r.built(t, "prod", first)
	if !dev.Succeeded() || !prod.Succeeded() || dev.Digest == prod.Digest {
		t.Fatalf("the builds are %+v and %+v, want a Revision each with its own variables", dev, prod)
	}
	want := fleet.Source{
		Kind: fleet.SourceGit, Name: r.server.URL("shop"), Path: "bundle", Ref: first, Subject: "Add the shop", Time: time.Date(2026, 12, 1, 12, 0, 0, 0, time.UTC),
	}
	if s := prod.Source; s.Kind != want.Kind || s.Name != want.Name || s.Path != want.Path || s.Ref != want.Ref || s.Subject != want.Subject || !s.Time.Equal(want.Time) {
		t.Errorf("the build's source is %+v, want %+v", s, want)
	}
	r.advance(t, PollInterval)
	r.due(t, PollInterval)
	second := r.commit(t, "Time out sooner", map[string]string{"bundle/routes.yaml": strings.Replace(routeDoc, "spec: {", "spec: {timeout: 3s, ", 1)})
	r.advance(t, PollInterval)
	if b := r.built(t, "prod", second); !b.Succeeded() || b.Digest == prod.Digest {
		t.Errorf("the second commit gave %+v", b)
	}
	r.built(t, "dev", second)
	r.until(t, "the source's record", func() bool {
		g := r.source(t, r.server.URL("shop"))
		return g.Commit == second && g.Code == "" && g.Settings != ""
	})
	r.halt()
	if got, want := r.audits(t), []string{
		"replica source.changed success Git source shop branch main added",
		"git definition.changed success Environment dev at commit " + first,
		"git definition.changed success Environment prod at commit " + first,
		"git revision.recorded success Environment dev at commit " + first,
		"git revision.recorded success Environment prod at commit " + first,
		"git revision.recorded success Environment dev at commit " + second,
		"git revision.recorded success Environment prod at commit " + second,
	}; !slices.Equal(got, want) {
		t.Errorf("the audit log is\n%s\nwant\n%s", strings.Join(got, "\n"), strings.Join(want, "\n"))
	}
	if !slices.Equal(r.kept, []string{"dev", "prod"}) || slices.Contains(r.fetches, false) || len(r.fetches) != 3 {
		t.Errorf("the hooks saw %v and the fetches %v", r.kept, r.fetches)
	}
}

// TestNewLeader builds only what the leader before did not, on another
// replica and after a restart.
func TestNewLeader(t *testing.T) {
	r := newRig(t)
	first := r.commit(t, "first", shop(nil))
	r.lead(t)
	r.built(t, "dev", first)
	r.built(t, "prod", first)
	r.halt()
	before := len(r.audits(t))
	r.Controller = r.controller(t, t.TempDir())
	r.lead(t)
	r.advance(t, PollInterval)
	second := r.commit(t, "second", map[string]string{"bundle/routes.yaml": strings.Replace(routeDoc, "/orders", "/v2/orders", 1)})
	r.advance(t, PollInterval)
	r.built(t, "prod", second)
	r.halt()
	if got := r.audits(t)[before:]; len(got) != 2 || !strings.HasSuffix(got[0], "Environment dev at commit "+second) || !strings.HasSuffix(got[1], "Environment prod at commit "+second) {
		t.Errorf("the new leader recorded\n%s", strings.Join(got, "\n"))
	}
	if b := r.builds(t, "prod"); len(b) != 2 {
		t.Errorf("prod has %d builds, want one per commit", len(b))
	}
	// The same Controller leads again: what an earlier term fetched is not
	// taken for the branch's tip.
	third := r.commit(t, "third", map[string]string{"bundle/routes.yaml": ""})
	r.lead(t)
	if b := r.built(t, "prod", third); !b.Succeeded() {
		t.Errorf("the third commit gave %+v", b)
	}
}

// TestAnotherSourceSince builds the branch's commit again once a CRD source
// built the Environment since, as when its binding was taken back, so that
// the newest build is of what the Environment has. A pushed Bundle stands
// beside the commit, which is not built again for it.
func TestAnotherSourceSince(t *testing.T) {
	r := newRig(t)
	first := r.commit(t, "first", shop(nil))
	r.lead(t)
	dev := r.built(t, "dev", first)
	r.halt()
	for _, tt := range []struct {
		kind  fleet.SourceKind
		again bool
	}{{fleet.SourcePush, false}, {fleet.SourceCRD, true}} {
		last, err := ulid.Parse(r.builds(t, "dev")[0].ID)
		if err != nil {
			t.Fatal(err)
		}
		id, err := ulid.After(last, r.clk.Now(), nil)
		if err != nil {
			t.Fatal(err)
		}
		other := fleet.Build{ID: id.String(), Environment: "dev", Source: fleet.Source{Kind: tt.kind, Name: "shop", Ref: "sha256:aa"}, Digest: dev.Digest}
		op, err := fleet.Put(fleet.BucketBuilds, fleet.Key("dev", other.ID), other, controlstore.Cond{})
		if err != nil {
			t.Fatal(err)
		}
		if _, err := r.store.Propose(t.Context(), controlstore.Proposal{Ops: []controlstore.Op{op}}); err != nil {
			t.Fatal(err)
		}
		before := len(r.builds(t, "dev"))
		r.lead(t)
		if tt.again {
			if b := r.built(t, "dev", first); b.ID <= other.ID || b.Digest != dev.Digest {
				t.Errorf("after a %s build the commit is %+v, want a newer build of the same Revision", tt.kind, b)
			}
			before++
		}
		r.due(t, PollInterval)
		r.halt()
		if got := r.builds(t, "dev"); len(got) != before {
			t.Errorf("after a %s build dev has %d builds, want %d", tt.kind, len(got), before)
		}
	}
}

// TestBundleSources builds Environments bound to a directory of another
// repository from there, whatever becomes of the git.url repository.
func TestBundleSources(t *testing.T) {
	r := newRig(t)
	payments := r.server.Create("payments")
	other := commitText(t, payments, "payments", map[string]string{"deploy/edge/ruralz.yaml": gatewayDoc})
	r.cfg.Git.Bundles = []config.GitBundle{{Repository: r.repository(t, "payments"), Directory: "deploy/edge", Environments: []string{"payments"}}}
	first := r.commit(t, "first", shop(map[string]string{"control/payments.yaml": paymentsDoc}))
	r.lead(t)
	if b := r.built(t, "payments", other); !b.Succeeded() || b.Source.Name != r.server.URL("payments") || b.Source.Path != "deploy/edge" {
		t.Errorf("payments built %+v", b)
	}
	r.built(t, "prod", first)
	// Broken definitions are recorded and change nothing; every Environment
	// still builds under the ones in force.
	broken := r.commit(t, "break control", map[string]string{"control/payments.yaml": strings.Replace(paymentsDoc, "variables:", "variable:", 1)})
	r.pollBoth(t)
	r.built(t, "prod", broken)
	r.await(t, "the refused definitions", func(v controlstore.View) bool {
		d, _, err := fleet.DefinitionsOf(v, fleet.SourceGit)
		return err == nil && d.Code == "RZ-CFG-006" && d.InForce == first && d.Source.Ref == broken
	})
	next := commitText(t, payments, "next", map[string]string{"deploy/edge/upstreams.yaml": strings.ReplaceAll(upstreamDoc, "${ORDERS_ADDR}", "orders:80")})
	r.pollBoth(t)
	if b := r.built(t, "payments", next); !b.Succeeded() {
		t.Errorf("payments built %+v", b)
	}
	if b := r.builds(t, "payments"); len(b) != 2 {
		t.Errorf("payments has %d builds, want one per commit of its own repository", len(b))
	}
}

// TestMissingOverlay points the finding about an overlay the Bundle does not
// have to where the Environment names it in control/, at the commit in
// force, and builds again once the Environment names none, though its Bundle
// is of another repository and did not change.
func TestMissingOverlay(t *testing.T) {
	r := newRig(t)
	payments := r.server.Create("payments")
	other := commitText(t, payments, "payments", map[string]string{"ruralz.yaml": gatewayDoc})
	r.cfg.Git.Bundles = []config.GitBundle{{Repository: r.repository(t, "payments"), Directory: ".", Environments: []string{"payments"}}}
	doc := func(overlay string) string {
		return "apiVersion: ruralz/v1alpha1\nkind: Environment\nmetadata:\n  name: payments\nspec:\n" + overlay + "  variables: {ORDERS_ADDR: \"orders.pay:80\"}\n"
	}
	finding := func(line int, name string) string {
		return fmt.Sprintf(`[{"code":"RZ-CFG-009","severity":"error","file":"control/environments.yaml","line":%d,"column":12,"resource":{"kind":"Environment","name":"payments"},`+
			`"path":["spec","overlay"],"message":"overlay directory \"overlays/%s/\" does not exist"}]`, line, name)
	}
	recorded := func(what string, n int, want string) {
		t.Helper()
		last := r.awaitBuild(t, what, "payments", func(builds []fleet.Build) bool { return len(builds) == n })
		if last.Source.Ref != other || string(last.Diagnostics) != want || last.Succeeded() != (want == "") {
			t.Errorf("%s: %+v with %s, want %s", what, last, last.Diagnostics, want)
		}
	}
	r.commit(t, "name an overlay", map[string]string{environments: devDoc + "---\n" + doc("  overlay: production\n")})
	r.lead(t)
	recorded("an overlay that is not there", 1, finding(11, "production"))
	// The lines move, and the finding of the next build with them.
	r.commit(t, "comment", map[string]string{environments: "# The Environments.\n" + devDoc + "---\n" + doc("  overlay: production\n")})
	r.pollBoth(t)
	r.await(t, "the overlay's new place", func(v controlstore.View) bool {
		e, _, _, err := fleet.Get[fleet.Environment](v, fleet.BucketEnvironments, "payments")
		return err == nil && e.OverlayAt != nil && e.OverlayAt.Line == 12
	})
	r.commit(t, "its own name", map[string]string{environments: "# The Environments.\n" + devDoc + "---\n" + doc("  overlay: payments\n")})
	r.pollBoth(t)
	recorded("the overlay of its own name", 2, finding(12, "payments"))
	r.commit(t, "name none", map[string]string{environments: devDoc + "---\n" + doc("")})
	r.pollBoth(t)
	recorded("no overlay named", 3, "")
}

// TestPassSeesOneCommit builds no commit under the definitions of the one
// before it, though a fetch finds it between the two steps.
func TestPassSeesOneCommit(t *testing.T) {
	r := newRig(t)
	first := r.commit(t, "first", shop(nil))
	defined, fetched := false, make(chan struct{})
	r.between = func(environments []string) {
		if len(environments) == 2 {
			r.note(func() { r.between, defined = nil, true })
			select {
			case <-fetched:
			case <-t.Context().Done(): // The test failed before the fetch.
			}
		}
	}
	r.lead(t)
	r.awaitDefinitions(t)
	r.until(t, "the pass between its definitions and its builds", func() bool {
		r.mu.Lock()
		defer r.mu.Unlock()
		return defined
	})
	second := r.commit(t, "second", map[string]string{environments: strings.ReplaceAll(devDoc+"---\n"+prodDoc, ":80", ":81")})
	r.advance(t, PollInterval)
	r.due(t, PollInterval)
	close(fetched)
	last := r.built(t, "prod", second)
	all := r.builds(t, "prod")
	if len(all) != 2 || all[1].Source.Ref != first || all[1].Inputs == last.Inputs || all[1].Digest == last.Digest {
		t.Errorf("prod has the builds %+v, want one per commit with the variables it defines", all)
	}
}

// TestInPlace fails the build of a Bundle whose directory is a link, and
// refuses a control/ that is one instead of deleting its definitions.
func TestInPlace(t *testing.T) {
	r := newRig(t)
	first := r.commit(t, "first", shop(nil))
	r.lead(t)
	good := r.built(t, "prod", first)
	linked := r.origin.Commit(t, "main", gitserver.Commit{
		Files: map[string][]byte{environments: nil, "bundle/ruralz.yaml": nil, "bundle/upstreams.yaml": nil, "bundle/routes.yaml": nil, "next/ruralz.yaml": []byte(gatewayDoc)},
		Links: map[string]string{"bundle": "next", "control": "next"}, Message: "link both",
	})
	r.advance(t, PollInterval)
	b := r.built(t, "prod", linked)
	if b.Code != "RZ-CFG-001" || !strings.Contains(string(b.Diagnostics), "bundle is a symbolic link, not a directory") {
		t.Errorf("prod built %+v", b)
	}
	if err := view(r.store, func(v controlstore.View) error {
		d, _, err := fleet.DefinitionsOf(v, fleet.SourceGit)
		envs, eerr := fleet.List[fleet.Environment](v, fleet.BucketEnvironments, "")
		if d.Code != "RZ-CFG-001" || d.InForce != first || len(envs) != 2 {
			t.Errorf("the definitions stand as %+v with %d Environments", d, len(envs))
		}
		return errors.Join(err, eerr)
	}); err != nil {
		t.Fatal(err)
	}
	r.until(t, "both failures counted", func() bool {
		r.mu.Lock()
		defer r.mu.Unlock()
		return slices.Equal(r.failed, []string{"dev RZ-CFG-001", "prod RZ-CFG-001"})
	})
	if again := r.builds(t, "prod"); len(again) != 2 || again[1].Digest != good.Digest {
		t.Errorf("the builds are %+v", again)
	}
}

// TestFetchFails records a failing source once, tries again with a growing
// backoff and clears the failure once a fetch succeeds.
func TestFetchFails(t *testing.T) {
	r := newRig(t)
	r.lead(t)
	failed := func() fleet.GitSource {
		t.Helper()
		var g fleet.GitSource
		r.until(t, "a failed fetch", func() bool {
			g = r.source(t, r.server.URL("shop"))
			return g.Code != ""
		})
		return g
	}
	g := failed()
	start := r.clk.Now().UTC()
	if g.Code != CodeFetch || !strings.Contains(g.Error, "remote repository is empty") || !g.Since.Equal(start) || g.Commit != "" {
		t.Errorf("the source is %+v", g)
	}
	for _, wait := range []time.Duration{10 * time.Second, 20 * time.Second, 40 * time.Second, 80 * time.Second, 160 * time.Second, 5 * time.Minute} {
		r.advance(t, wait)
	}
	if g := failed(); !g.Since.Equal(start) {
		t.Errorf("the failure is dated %s, want %s", g.Since, start)
	}
	r.due(t, 5*time.Minute)
	first := r.commit(t, "first", shop(nil))
	r.advance(t, 5*time.Minute)
	r.built(t, "prod", first)
	if g := r.source(t, r.server.URL("shop")); g.Commit != first || g.Code != "" || g.Error != "" || !g.Since.IsZero() {
		t.Errorf("the source is %+v after a fetch that succeeded", g)
	}
	r.halt()
	if got := r.audits(t); got[0] != "replica source.changed success Git source shop branch main added" || slices.ContainsFunc(got[1:], func(s string) bool { return strings.Contains(s, "source.changed") }) {
		t.Errorf("the audit log is %q", got)
	}
	if len(r.fetches) != 8 || slices.Index(r.fetches, true) != 7 {
		t.Errorf("the fetches were %v", r.fetches)
	}
}

// TestReload tracks the branches of a new process configuration at once,
// audits what changed and deletes what no source names.
func TestReload(t *testing.T) {
	r := newRig(t)
	first := r.commit(t, "first", shop(map[string]string{"control/payments.yaml": paymentsDoc}))
	r.lead(t)
	r.built(t, "payments", first)
	payments := r.server.Create("payments")
	other := commitText(t, payments, "payments", map[string]string{"bundle/ruralz.yaml": gatewayDoc})
	r.reload(func(c *config.Config) {
		c.Git.Bundles = []config.GitBundle{{Repository: r.repository(t, "payments"), Directory: "bundle", Environments: []string{"payments"}}}
	})
	if b := r.built(t, "payments", other); !b.Succeeded() || b.Source.Name != r.server.URL("payments") {
		t.Errorf("payments built %+v", b)
	}
	repositories := func() int {
		entries, err := os.ReadDir(r.o.Dir)
		if err != nil {
			t.Fatal(err)
		}
		return len(entries)
	}
	if n := repositories(); n != 2 {
		t.Errorf("%d repositories on disk, want 2", n)
	}
	r.reload(func(c *config.Config) { c.Git.Bundles = nil })
	if b := r.built(t, "payments", first); !b.Succeeded() || b.Source.Name != r.server.URL("shop") {
		t.Errorf("payments built %+v", b)
	}
	// A webhook for a source no longer tracked fetches nothing.
	r.kick(r.server.URL("payments"))
	r.halt()
	if n := repositories(); n != 1 {
		t.Errorf("%d repositories on disk, want 1", n)
	}
	var got []string
	for _, a := range r.audits(t) {
		if s, ok := strings.CutPrefix(a, "replica source.changed success Git source "); ok {
			got = append(got, s)
		}
	}
	if want := []string{"shop branch main added", "payments branch main added", "payments branch main removed"}; !slices.Equal(got, want) {
		t.Errorf("the audit log says %q, want %q", got, want)
	}
	if n := len(payments.Requests()); n != 1 {
		t.Errorf("the removed source was fetched %d times, want once", n)
	}
}

// TestSettingsChange audits a source whose credentials file changed.
func TestSettingsChange(t *testing.T) {
	r := newRig(t)
	first := r.commit(t, "first", shop(nil))
	r.lead(t)
	r.built(t, "prod", first)
	credentials := filepath.Join(t.TempDir(), "token")
	if err := os.WriteFile(credentials, []byte("t0ken\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	r.reload(func(c *config.Config) { c.Git.CredentialsFile = credentials })
	r.until(t, "the audit entry", func() bool {
		return slices.Contains(r.audits(t), "replica source.changed success Git source shop branch main changed")
	})
	if n := len(r.builds(t, "prod")); n != 1 {
		t.Errorf("prod has %d builds, want one", n)
	}
}

// TestRetries makes a build again whose online check failed: after a
// growing wait, and at once under a new trust policy or configuration.
func TestRetries(t *testing.T) {
	r := newRig(t)
	pulls := func() int { r.mu.Lock(); defer r.mu.Unlock(); return r.pulls }
	first := r.commit(t, "first", shop(map[string]string{"bundle/plugins.yaml": pluginDoc, environments: devDoc}))
	r.lead(t)
	b := r.built(t, "dev", first)
	if b.Code != "RZ-CFG-028" || !b.Retry {
		t.Fatalf("dev built %+v, want a failed online check", b)
	}
	again := func(what string, want int, do func()) {
		t.Helper()
		do()
		for deadline := time.Now().Add(limit); pulls() < want; time.Sleep(time.Millisecond) {
			if time.Now().After(deadline) {
				t.Fatalf("%s: %d pulls, want %d", what, pulls(), want)
			}
		}
	}
	again("after 1 min", 2, func() { r.advance(t, time.Minute) })
	again("after 2 min more", 3, func() {
		r.due(t, 2*time.Minute)
		r.advance(t, time.Minute)
		r.advance(t, time.Minute)
	})
	r.due(t, 4*time.Minute)
	again("under a new trust policy", 4, func() { r.note(func() { r.trust = "sha256:1" }); r.Reload() })
	again("under a new configuration", 5, func() { r.reload(func(*config.Config) {}) })
	r.halt()
	if n := len(r.builds(t, "dev")); n != 1 || pulls() != 5 {
		t.Errorf("%d builds after %d pulls, want the same failure recorded once", n, pulls())
	}
	// A new leader waits as long after the build it finds, and no longer.
	r.Controller = r.controller(t, t.TempDir())
	again("under a new leader", 6, func() { r.lead(t) })
}

// TestLevels builds a commit again that failed at an older schema level
// once the Control Store's version allows its fields, and nothing else. Both
// versions serve ruralz/v1alpha1 alone.
func TestLevels(t *testing.T) {
	r := newRig(t)
	r.store = controlstoretest.NewAt(r.clk, controlstore.Version{Major: 0, Minor: 1})
	r.Controller = r.controller(t, t.TempDir())
	files := shop(nil)
	for name, docs := range files {
		files[name] = versions.In(v1alpha1.APIVersion, docs)
	}
	first := r.commit(t, "first", files)
	r.lead(t)
	r.built(t, "prod", first)
	second := r.commit(t, "sign", map[string]string{"bundle/sign.yaml": versions.In(v1alpha1.APIVersion, signDoc)})
	r.advance(t, PollInterval)
	if b := r.built(t, "prod", second); b.Succeeded() {
		t.Fatalf("a field of the next level built %+v", b)
	}
	if err := r.store.Advance(); err != nil {
		t.Fatal(err)
	}
	r.until(t, "a Revision at the new level", func() bool {
		b := r.builds(t, "prod")
		return b[0].Succeeded() && b[0].Source.Ref == second
	})
	third := r.commit(t, "unrelated", map[string]string{"README.md": "shop"})
	r.advance(t, PollInterval)
	r.built(t, "prod", third)
	if n := len(r.builds(t, "prod")); n != 4 {
		t.Errorf("prod has %d builds, want 4", n)
	}
}

// TestKeys builds nothing without an online key, once there is one builds
// what is due, and signs again under a new one.
func TestKeys(t *testing.T) {
	r := newRig(t)
	key := r.key
	r.key = nil
	first := r.commit(t, "first", shop(nil))
	r.lead(t)
	r.awaitDefinitions(t)
	r.advance(t, PollInterval)
	if n := len(r.builds(t, "prod")); n != 0 {
		t.Errorf("%d builds without a key", n)
	}
	r.note(func() { r.key = key })
	r.Reload()
	b := r.built(t, "prod", first)
	signer := func(v controlstore.View) string {
		env, _, _, err := fleet.Get[signed.Envelope](v, fleet.BucketRevisionSignatures, fleet.Key("prod", b.Digest.String()))
		if err != nil {
			t.Fatal(err)
		}
		return env.KeyID
	}
	next := newKey(t)
	id, err := signed.KeyID(&next.PublicKey)
	if err != nil {
		t.Fatal(err)
	}
	r.note(func() { r.key = next })
	r.Reload()
	r.await(t, "the new signature", func(v controlstore.View) bool { return signer(v) == id })
}

// TestDamagedRepository reports a repository whose files were lost, and
// builds once the next fetch has replaced it.
func TestDamagedRepository(t *testing.T) {
	r := newRig(t)
	first := r.commit(t, "first", shop(nil))
	r.lead(t)
	r.built(t, "prod", first)
	r.halt()
	// A new process opens the repository on disk, whose newest commit is
	// there without its files.
	repo := NewRepo(r.o.Dir, r.cfg.Git.Repository, nil)
	second := r.commit(t, "second", shop(map[string]string{"bundle/routes.yaml": strings.Replace(routeDoc, "/orders", "/v2", 1)}))
	if _, err := repo.Fetch(t.Context(), nil); err != nil {
		t.Fatal(err)
	}
	var packs []string
	if err := filepath.WalkDir(filepath.Join(repo.dir, "objects"), func(p string, d fs.DirEntry, err error) error {
		if err == nil && d.Type().IsRegular() {
			packs = append(packs, p)
		}
		return err
	}); err != nil {
		t.Fatal(err)
	}
	r.Controller = r.controller(t, r.o.Dir)
	b := &branch{settings: r.cfg.Git.Repository, repo: repo, kick: make(chan struct{}, 1)}
	r.branches[r.cfg.Git.Repository] = b
	for _, p := range packs {
		if err := os.Remove(p); err != nil {
			t.Fatal(err)
		}
	}
	repo.git = nil
	r.lead(t)
	r.advance(t, 10*time.Second)
	if b := r.built(t, "prod", second); !b.Succeeded() {
		t.Errorf("prod built %+v", b)
	}
	r.until(t, "the source to recover", func() bool {
		g := r.source(t, r.server.URL("shop"))
		return g.Commit == second && g.Code == ""
	})
}

// author names a build's authors: user, or name and email.
func authorsOf(b fleet.Build) string {
	var out []string
	for _, a := range b.Source.Authors {
		if a.User != "" {
			out = append(out, fmt.Sprintf("%s %t", a.User, a.Verified))
			continue
		}
		out = append(out, strings.TrimSpace(a.Name+" "+a.Email))
	}
	return strings.Join(out, ", ")
}

// TestAuthors names every author of the commits since the last Revision:
// users by their signature or write-back, others as the commits call them,
// and until a Revision ran everywhere, the authors before too.
func TestAuthors(t *testing.T) {
	r := newRig(t)
	key := gitserver.NewSigningKey(t)
	k, err := gitsig.ParseKey(key.Public())
	if err != nil {
		t.Fatal(err)
	}
	r.users = []access.SigningKey{{User: "alice", Kind: k.Kind, Fingerprint: k.Fingerprint, PublicKey: k.Public}}
	change := func(n int, sign bool, author string) string {
		c := gitserver.Commit{Files: gitserver.Text(shop(map[string]string{"bundle/routes.yaml": strings.Replace(routeDoc, "/orders", fmt.Sprintf("/v%d", n), 1)})), Author: author, Message: fmt.Sprint(n)}
		if sign {
			c.Sign = key.Sign
		}
		return r.origin.Commit(t, "main", c)
	}
	complete := func(b fleet.Build) {
		t.Helper()
		id := "01JZZZZZZZZZZZZZZZZZZZZZ" + b.ID[len(b.ID)-2:]
		op, err := fleet.Put(fleet.BucketRollouts, fleet.Key("dev-1", id), fleet.Rollout{ID: id, Cluster: "dev-1", Environment: "dev", Digest: b.Digest, State: fleet.RolloutComplete}, controlstore.Cond{})
		if err != nil {
			t.Fatal(err)
		}
		if _, err := r.store.Propose(t.Context(), controlstore.Proposal{Ops: []controlstore.Op{op}}); err != nil {
			t.Fatal(err)
		}
	}
	files := gitserver.Text(shop(map[string]string{environments: devDoc, "control/clusters.yaml": devClusters}))
	first := r.origin.Commit(t, "main", gitserver.Commit{Files: files, Message: "first", Sign: key.Sign})
	r.lead(t)
	b := r.built(t, "dev", first)
	if got := authorsOf(b); got != "alice true, earlier commits" {
		t.Errorf("the first Revision is by %q", got)
	}
	complete(b)
	// Two commits between two polls; the second is not signed by a user.
	change(2, true, "")
	third := change(3, false, "Bob <bob@example.com>")
	r.advance(t, PollInterval)
	b = r.built(t, "dev", third)
	if got := authorsOf(b); got != "alice true, Bob bob@example.com" || b.Source.ApprovalsNeeded() != 2 {
		t.Errorf("the second Revision is by %q", got)
	}
	// It has not run in every Cluster, so its authors are carried over.
	fourth := change(4, true, "Bob <bob@example.com>")
	r.advance(t, PollInterval)
	b = r.built(t, "dev", fourth)
	if got := authorsOf(b); got != "alice true, Bob bob@example.com" {
		t.Errorf("a Revision after one that ran nowhere is by %q", got)
	}
	complete(b)
	fifth := change(5, true, "Bob <bob@example.com>")
	r.advance(t, PollInterval)
	b = r.built(t, "dev", fifth)
	if got := authorsOf(b); got != "alice true" || b.Source.ApprovalsNeeded() != 1 {
		t.Errorf("a Revision after a complete one is by %q", got)
	}
	complete(b)
	// A rewritten history hides who changed what.
	sixth := r.origin.Commit(t, "main", gitserver.Commit{Files: gitserver.Text(shop(map[string]string{environments: devDoc, "control/clusters.yaml": devClusters})), Parents: []string{}, Message: "rewrite", Sign: key.Sign})
	r.advance(t, PollInterval)
	b = r.built(t, "dev", sixth)
	if got := authorsOf(b); got != "alice true, earlier commits" || b.Source.ApprovalsNeeded() != 2 {
		t.Errorf("a rewritten history is by %q", got)
	}
}

// TestSharedHistory reads the commits of one span once a pass, however many
// Environments they reach.
func TestSharedHistory(t *testing.T) {
	r := newRig(t)
	first := r.commit(t, "first", shop(nil))
	r.lead(t)
	r.built(t, "dev", first)
	r.built(t, "prod", first)
	r.halt()
	reads := 0
	keys := r.o.SigningKeys
	r.o.SigningKeys = func() ([]access.SigningKey, error) { reads++; return keys() }
	second := r.commit(t, "second", map[string]string{"bundle/routes.yaml": strings.Replace(routeDoc, "/orders", "/v2", 1)})
	r.lead(t)
	r.built(t, "prod", second)
	r.halt()
	if reads != 1 {
		t.Errorf("the commits between two Revisions were judged %d times for two Environments and the definitions, want once", reads)
	}
}
