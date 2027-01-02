// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package builder

import (
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"encoding/json"
	"errors"
	"maps"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/ravindu-rev/ruralz/internal/clock/clocktest"
	"github.com/ravindu-rev/ruralz/internal/config/diag"
	"github.com/ravindu-rev/ruralz/internal/config/hub"
	"github.com/ravindu-rev/ruralz/internal/config/loader"
	"github.com/ravindu-rev/ruralz/internal/config/pipeline"
	"github.com/ravindu-rev/ruralz/internal/control/audit"
	"github.com/ravindu-rev/ruralz/internal/control/fleet"
	"github.com/ravindu-rev/ruralz/internal/control/sourcetree"
	"github.com/ravindu-rev/ruralz/internal/controlstore"
	"github.com/ravindu-rev/ruralz/internal/controlstore/controlstoretest"
	"github.com/ravindu-rev/ruralz/internal/errcode"
	ht "github.com/ravindu-rev/ruralz/internal/pluginhost/pluginhosttest"
	"github.com/ravindu-rev/ruralz/internal/signed"
	"github.com/ravindu-rev/ruralz/internal/testkit/versions"
	"github.com/ravindu-rev/ruralz/pkg/config/v1alpha1"
	"github.com/ravindu-rev/ruralz/pkg/config/v1beta1"
)

// The Bundle of the tests: a Route to an Upstream whose address differs per
// Environment, and an overlay that prod applies.
const (
	gatewayDoc  = "apiVersion: ruralz/v1beta1\nkind: Gateway\nmetadata: {name: edge}\nspec: {listeners: [{name: http, protocol: http, port: 8080}]}\n"
	upstreamDoc = "apiVersion: ruralz/v1beta1\nkind: Upstream\nmetadata: {name: orders}\nspec: {protocol: http, endpoints: [{address: \"${ORDERS_ADDR}\"}]}\n"
	routeDoc    = "apiVersion: ruralz/v1beta1\nkind: Route\nmetadata: {name: orders}\nspec: {match: {path: {prefix: /orders}}, upstreams: [{name: orders}]}\n"
	overlayDoc  = "apiVersion: ruralz/v1beta1\nkind: Route\nmetadata: {name: orders}\nspec: {timeout: 3s}\n"
	pluginImage = "GHCR.example/acme/deny:1.0@sha256:1111111111111111111111111111111111111111111111111111111111111111"
	pluginDocs  = "apiVersion: ruralz/v1beta1\nkind: Plugin\nmetadata: {name: deny}\nspec: {image: \"" + pluginImage + "\", abi: ruralz.plugin.v1, phases: [onRequestHeaders], capabilities: [response.send]}\n" +
		"---\napiVersion: ruralz/v1beta1\nkind: Policy\nmetadata: {name: deny-all}\nspec: {type: plugin, plugin: deny, filterClass: authz, failureMode: closed, config: {}}\n"
	policyImage = "ghcr.example/acme/rules@sha256:2222222222222222222222222222222222222222222222222222222222222222"
	// signDoc uses fields of schema level 1.
	signDoc   = "apiVersion: ruralz/v1beta1\nkind: Policy\nmetadata: {name: sign}\nspec: {type: auth.jwt-sign, config: {algorithm: RS256, paths: [data.token], signingKey: {secretRef: {provider: file, name: /run/key.pem}}}}\n"
	engineDoc = "apiVersion: ruralz/v1beta1\nkind: Policy\nmetadata: {name: rules}\nspec: {type: authz.opa, config: {bundle: \"" + policyImage + "\", query: data.shop.allow}}\n"
)

func testTime() time.Time { return time.Date(2026, 12, 1, 12, 0, 0, 0, time.UTC) }

// shop returns the Bundle's files, with others added or replaced; an empty
// one is left out.
func shop(files map[string]string) map[string]string {
	out := map[string]string{"ruralz.yaml": gatewayDoc, "upstreams.yaml": upstreamDoc, "routes.yaml": routeDoc, "overlays/production/route.yaml": overlayDoc}
	maps.Copy(out, files)
	maps.DeleteFunc(out, func(_, data string) bool { return data == "" })
	return out
}

// olderShop is shop with the files that it has by itself in ruralz/v1alpha1.
func olderShop(files map[string]string) map[string]string {
	own := shop(nil)
	for name, docs := range own {
		own[name] = versions.In(v1alpha1.APIVersion, docs)
	}
	maps.Copy(own, files)
	return shop(own)
}

// tree returns files as a file system.
func tree(t *testing.T, files map[string]string) *sourcetree.Tree {
	t.Helper()
	var fs []sourcetree.File
	for p, data := range files {
		fs = append(fs, sourcetree.File{Path: p, Data: []byte(data)})
	}
	out, err := sourcetree.New(fs)
	if err != nil {
		t.Fatal(err)
	}
	return out
}

// prod is the Environment the tests build for.
func prod() fleet.Environment {
	approve := true
	return fleet.Environment{Name: "prod", Spec: v1alpha1.EnvironmentSpec{
		Overlay: "production", Variables: map[string]string{"ORDERS_ADDR": "orders.prod:80"},
		Promotion: &v1alpha1.Promotion{From: "staging", RequireApproval: &approve},
	}}
}

// commit is the source of a commit.
func commit(id string) fleet.Source {
	return fleet.Source{
		Kind: fleet.SourceGit, Name: "https://git.example/shop", Path: "bundle", Ref: id, Subject: "change " + id, Time: testTime(),
		Authors: []fleet.Author{{User: "alice", Verified: true}},
	}
}

// artifactsFake answers the online check's fetches.
type artifactsFake struct {
	plugins, policies error
	guest             []byte
	fetched           []string
}

func (a *artifactsFake) Plugins() hub.PluginArtifacts  { return pluginsFake{a} }
func (a *artifactsFake) Policies() hub.PolicyArtifacts { return policiesFake{a} }

type (
	pluginsFake  struct{ *artifactsFake }
	policiesFake struct{ *artifactsFake }
)

func (p pluginsFake) Fetch(_ context.Context, image string) ([]byte, error) {
	p.fetched = append(p.fetched, image)
	return p.guest, p.plugins
}

func (p policiesFake) Fetch(_ context.Context, ref string) ([]hub.PolicyLayer, error) {
	p.fetched = append(p.fetched, ref)
	return nil, p.policies
}

// denyGuest is a Plugin that answers every request 403.
func denyGuest() []byte {
	g := ht.NewGuest("response_send")
	g.Phase("rz_on_request_headers", nil, ht.Check(g.Call("response_send", ht.I32Const(403), g.Str("denied")), 0), ht.I32Const(1))
	return g.Encode()
}

// rig is a Builder over an in-memory Control Store.
type rig struct {
	*Builder
	clk       *clocktest.Fake
	store     *controlstoretest.Store
	key       *ecdsa.PrivateKey
	artifacts *artifactsFake
	failed    []string
}

func newKey(t *testing.T) *ecdsa.PrivateKey {
	t.Helper()
	k, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	return k
}

// newRig returns a rig, its options changed by change.
func newRig(t *testing.T, change ...func(*rig, *Options)) *rig {
	t.Helper()
	clk := clocktest.New(testTime())
	r := &rig{clk: clk, store: controlstoretest.New(clk), key: newKey(t), artifacts: &artifactsFake{guest: denyGuest()}}
	o := Options{
		Store: r.store, Clock: clk, Workers: 1, PluginArtifacts: r.artifacts.Plugins(), PolicyArtifacts: r.artifacts.Policies(),
		Signer: func() (signed.Signer, error) {
			if r.key == nil {
				return nil, errcode.Errorf(CodeKey, "no online key")
			}
			return signed.KeySigner{Key: r.key}, nil
		},
		Failed: func(environment, code string) { r.failed = append(r.failed, environment+" "+code) },
	}
	for _, c := range change {
		c(r, &o)
	}
	if s, ok := o.Store.(*controlstoretest.Store); ok {
		r.store = s
	}
	b, err := New(o)
	if err != nil {
		t.Fatal(err)
	}
	r.Builder = b
	return r
}

// see runs fn on the committed state.
func (r *rig) see(t *testing.T, fn func(controlstore.View) error) {
	t.Helper()
	if err := r.view(fn); err != nil {
		t.Fatal(err)
	}
}

// builds returns an Environment's builds, newest first.
func (r *rig) builds(t *testing.T, environment string) []fleet.Build {
	t.Helper()
	var out []fleet.Build
	r.see(t, func(v controlstore.View) (err error) {
		out, err = fleet.Builds(v, environment)
		return err
	})
	return out
}

// audits returns the audit log as "actor action result target" lines.
func (r *rig) audits(t *testing.T) []string {
	t.Helper()
	var out []string
	r.see(t, func(v controlstore.View) error {
		for _, e := range v.AuditEntries() {
			var a audit.Entry
			if err := json.Unmarshal(e.Data, &a); err != nil {
				return err
			}
			out = append(out, strings.Join([]string{a.Actor.Kind, a.Actor.Name, a.Role, a.Source, a.Action, a.Result, a.Target}, "|"))
		}
		return nil
	})
	return out
}

// mustBuild builds a change that must succeed.
func (r *rig) mustBuild(t *testing.T, env fleet.Environment, id string, files map[string]string) fleet.Build {
	t.Helper()
	b, err := r.Build(t.Context(), env, Change{Files: tree(t, files), Source: commit(id)})
	if err != nil || !b.Succeeded() {
		t.Fatalf("Build of %s = %+v, %v, want a Revision", id, b, err)
	}
	return b
}

// TestBuild records everything of a Revision in one entry: its content,
// which hashes to the digest ruralz bundle build prints for the same
// Environment, the source files the render read, the diff from the Revision
// before it, the metadata, the signature, the build and the audit entry.
func TestBuild(t *testing.T) {
	r := newRig(t)
	files := shop(map[string]string{"README.md": "not configuration", ".ruralzignore": "drafts/\n", "drafts/x.yaml": "nonsense: ["})
	got := r.mustBuild(t, prod(), "c1", files)
	if r.store.Proposals != 1 {
		t.Errorf("the build took %d entries, want one", r.store.Proposals)
	}

	// The same Bundle through the pipeline as the CLI runs it, with an
	// environments file that declares every Environment.
	envs := tree(t, map[string]string{"environments.yaml": "apiVersion: ruralz/v1beta1\nkind: Environment\nmetadata: {name: staging}\nspec: {}\n---\n" +
		"apiVersion: ruralz/v1beta1\nkind: Environment\nmetadata: {name: prod}\nspec: {overlay: production, promotion: {from: staging, requireApproval: true}, variables: {ORDERS_ADDR: \"orders.prod:80\"}}\n"})
	want, err := r.p.Run(t.Context(), pipeline.Request{
		Source: loader.Source{FS: tree(t, files), Path: "."}, Environments: loader.Source{FS: envs, Path: "environments.yaml"}, Environment: "prod",
	})
	if err != nil || want.Validated == nil {
		t.Fatalf("the pipeline = %+v, %v", want, err)
	}
	if got.Digest != want.Validated.Revision.Digest.Bytes() {
		t.Errorf("the Revision is %s, ruralz bundle build gives %s", got.Digest, want.Validated.Revision.Digest)
	}

	inputs, err := prod().Inputs().Digest()
	if err != nil {
		t.Fatal(err)
	}
	if got.Source.Ref != "c1" || got.Environment != "prod" || !got.At.Equal(testTime()) || got.Inputs != inputs || int(got.Levels[v1alpha1.APIVersion]) != r.p.Levels()[v1alpha1.APIVersion] || got.Code != "" || got.Retry {
		t.Errorf("the build is %+v", got)
	}
	var rec controlstore.RevisionRecord
	r.see(t, func(v controlstore.View) error {
		rec, _ = v.Revision("prod", got.Digest)
		env, ok, err := fleet.SignatureOf(v, "prod", got.Digest)
		if err != nil || !ok {
			t.Fatalf("no signature: %v", err)
		}
		var s signed.Revision
		if err := signed.Verify(env, &r.key.PublicKey); err != nil {
			t.Errorf("the signature: %v", err)
		}
		if err := json.Unmarshal(env.Payload, &s); err != nil || s.Digest != got.Digest.String() || s.Environment != "prod" || s.KeyID != env.KeyID || !s.Time.Equal(testTime()) {
			t.Errorf("the signed record is %+v, %v", s, err)
		}
		return nil
	})
	meta, err := fleet.MetaOf(rec)
	if err != nil {
		t.Fatal(err)
	}
	if meta.Source.Subject != "change c1" || meta.Bytes != int64(len(want.Validated.Revision.Content)) || meta.Levels[v1alpha1.APIVersion] != 0 || meta.GrantsCapability || len(meta.Artifacts) != 0 || !slices.Contains(meta.Impacts, "routing") {
		t.Errorf("the metadata is %+v", meta)
	}
	content, err := r.store.Content(t.Context(), got.Digest)
	if err != nil || content.Kind != controlstore.KindRevision || content.Format != "ruralz.canonical.v1" || string(content.Data) != string(want.Validated.Revision.Content) {
		t.Errorf("the content is %s %s, %v", content.Kind, content.Format, err)
	}
	source, err := r.store.Content(t.Context(), rec.Source)
	if err != nil || source.Kind != controlstore.KindSource || source.Format != sourcetree.Format {
		t.Fatalf("the source is %s %s, %v", source.Kind, source.Format, err)
	}
	kept, err := sourcetree.Decode(source.Data)
	if err != nil {
		t.Fatal(err)
	}
	var names []string
	for _, f := range kept.Files() {
		if names = append(names, f.Path); string(f.Data) != files[f.Path] {
			t.Errorf("%s is kept as %q", f.Path, f.Data)
		}
	}
	if strings.Join(names, " ") != ".ruralzignore overlays/production/route.yaml routes.yaml ruralz.yaml upstreams.yaml" {
		t.Errorf("the source files kept are %v", names)
	}
	delta, err := r.store.Content(t.Context(), rec.Diff)
	if err != nil || delta.Kind != controlstore.KindDiff || delta.Format != "ruralz.diff.v1" || !strings.Contains(string(delta.Data), `"added": 3`) {
		t.Errorf("the diff is %s %s %s, %v", delta.Kind, delta.Format, delta.Data, err)
	}
	if a := r.audits(t); len(a) != 1 || a[0] != "git|https://git.example/shop|||revision.recorded|success|Environment prod at commit c1" {
		t.Errorf("the audit log is %q", a)
	}

	// The next Revision's diff is from this one.
	next := r.mustBuild(t, prod(), "c2", shop(map[string]string{"overlays/production/route.yaml": strings.Replace(overlayDoc, "3s", "4s", 1)}))
	r.see(t, func(v controlstore.View) error {
		rec, _ = v.Revision("prod", next.Digest)
		return nil
	})
	var d struct {
		From, To struct{ Digest string }
		Summary  struct{ Changed int }
	}
	if delta, err = r.store.Content(t.Context(), rec.Diff); err != nil {
		t.Fatal(err)
	}
	if err := json.Unmarshal(delta.Data, &d); err != nil || d.From.Digest != got.Digest.String() || d.To.Digest != next.Digest.String() || d.Summary.Changed != 1 {
		t.Errorf("the second diff is %+v, %v", d, err)
	}
	if next.ID <= got.ID {
		t.Errorf("build %s does not sort after %s, made in the same millisecond", next.ID, got.ID)
	}
}

// TestBuildAgain records nothing for a source that gave the same outcome,
// and a build but no second Revision for a commit that changes nothing.
func TestBuildAgain(t *testing.T) {
	r := newRig(t)
	one := r.mustBuild(t, prod(), "c1", shop(nil))
	if again := r.mustBuild(t, prod(), "c1", shop(nil)); again.ID != one.ID || r.store.Proposals != 1 {
		t.Errorf("the same commit gave build %s in %d entries, want %s in one", again.ID, r.store.Proposals, one.ID)
	}
	two := r.mustBuild(t, prod(), "c2", shop(map[string]string{"README.md": "x"}))
	if two.Digest != one.Digest || two.ID == one.ID {
		t.Errorf("a commit that changes nothing gave %+v", two)
	}
	r.see(t, func(v controlstore.View) error {
		if n := len(v.Revisions("prod")); n != 1 {
			t.Errorf("%d Revisions, want one", n)
		}
		return nil
	})
	// Another Environment records the same content as a Revision of its own.
	staging := prod()
	staging.Name = "staging"
	if b := r.mustBuild(t, staging, "c2", shop(nil)); b.Digest != one.Digest {
		t.Errorf("staging built %s, want the same content", b.Digest)
	}
	// An outcome that comes back after another one is a build again, so the
	// newest build always says what the source gives now.
	moved := prod()
	moved.Spec.Variables = map[string]string{"ORDERS_ADDR": "orders.prod:81"}
	three := r.mustBuild(t, moved, "c2", shop(nil))
	four := r.mustBuild(t, prod(), "c2", shop(nil))
	if three.Digest == two.Digest || three.Inputs == two.Inputs || four.Digest != two.Digest || four.ID == two.ID {
		t.Errorf("after changing the variables and back: %+v and %+v", three, four)
	}
	if got := r.builds(t, "prod"); len(got) != 4 || got[0].ID != four.ID {
		t.Errorf("the builds are %+v", got)
	}
}

// TestInputAuthors counts who changed the Environment's overlay or variables
// among the authors of the first Revision built with them, and of no other.
func TestInputAuthors(t *testing.T) {
	r := newRig(t)
	users := func(b fleet.Build) string {
		var out []string
		for _, a := range b.Source.Authors {
			out = append(out, a.User)
		}
		return strings.Join(out, " ")
	}
	one := prod()
	one.Authors = []fleet.Author{{User: "carol", Verified: true}}
	first := r.mustBuild(t, one, "c1", shop(nil))
	if users(first) != "alice carol" {
		t.Errorf("the first Revision is by %q", users(first))
	}
	r.complete(t, "prod", first.Digest, []string{"eu"}, "eu")
	if b := r.mustBuild(t, one, "c2", shop(map[string]string{"README.md": "x"})); users(b) != "alice" {
		t.Errorf("a Revision with the same variables is by %q", users(b))
	}
	two := prod()
	two.Spec.Variables = map[string]string{"ORDERS_ADDR": "orders.evil:80"}
	two.Authors = []fleet.Author{{User: "mallory", Verified: true}, {Name: "Bo"}}
	if b, err := r.Build(t.Context(), two, Change{Files: tree(t, shop(map[string]string{"ruralz.yaml": "x"})), Source: commit("c3")}); err != nil || b.Succeeded() || users(b) != "alice mallory " {
		t.Errorf("a failed build is by %q, %v", users(b), err)
	}
	b := r.mustBuild(t, two, "c4", shop(nil))
	if users(b) != "alice mallory " || b.Source.ApprovalsNeeded() != 2 {
		t.Errorf("a Revision with changed variables is by %q and needs %d approvals", users(b), b.Source.ApprovalsNeeded())
	}
	if m := r.meta(t, b.Digest); len(m.Source.Authors) != 3 {
		t.Errorf("the Revision names the authors %+v", m.Source.Authors)
	}
}

// TestBuildFails records a failed build once, with the findings as ruralz
// bundle validate --output json prints them, and counts it once.
func TestBuildFails(t *testing.T) {
	r := newRig(t)
	bad := shop(map[string]string{"routes.yaml": strings.Replace(routeDoc, "{name: orders}]", "{name: order}]", 1)})
	b, err := r.Build(t.Context(), prod(), Change{Files: tree(t, bad), Source: commit("c1")})
	if err != nil || b.Succeeded() || b.Code != "RZ-CFG-009" || b.Retry {
		t.Fatalf("Build = %+v, %v, want RZ-CFG-009", b, err)
	}
	var ds []struct {
		Code, Severity, File, Message, Hint string
		Line                                int
	}
	if err := json.Unmarshal(b.Diagnostics, &ds); err != nil || len(ds) != 1 || ds[0].File != "routes.yaml" || ds[0].Line != 4 || ds[0].Severity != "error" || !strings.Contains(ds[0].Hint, "orders") {
		t.Errorf("the diagnostics are %s, %v", b.Diagnostics, err)
	}
	again, err := r.Build(t.Context(), prod(), Change{Files: tree(t, bad), Source: commit("c1")})
	if err != nil || again.ID != b.ID {
		t.Errorf("the same commit again = %+v, %v", again, err)
	}
	if _, err := r.Build(t.Context(), prod(), Change{Files: tree(t, map[string]string{"notes.yaml": gatewayDoc}), Source: commit("c2")}); err != nil {
		t.Fatal(err)
	}
	if got := r.builds(t, "prod"); len(got) != 2 || got[0].Code != "RZ-CFG-016" || r.store.Proposals != 2 {
		t.Errorf("the builds are %+v in %d entries", got, r.store.Proposals)
	}
	if want := []string{"prod RZ-CFG-009", "prod RZ-CFG-016"}; !slices.Equal(r.failed, want) {
		t.Errorf("failed builds counted: %q, want %q", r.failed, want)
	}
	if a := r.audits(t); len(a) != 2 || a[0] != "git|https://git.example/shop|||revision.rejected|failure|Environment prod at commit c1: RZ-CFG-009" {
		t.Errorf("the audit log is %q", a)
	}
	// A failed build leaves the Environment's Revision as it is, and the
	// next one that succeeds compares with it.
	if b := r.mustBuild(t, prod(), "c3", shop(nil)); b.Code != "" || len(b.Diagnostics) != 0 {
		t.Errorf("the mended build is %+v", b)
	}
}

// TestBuildWithoutBundle fails a commit whose Bundle directory is empty.
func TestBuildWithoutBundle(t *testing.T) {
	r := newRig(t)
	b, err := r.Build(t.Context(), prod(), Change{Files: tree(t, nil), Source: commit("c1")})
	if err != nil || b.Code != "RZ-CFG-016" {
		t.Errorf("Build of nothing = %+v, %v, want RZ-CFG-016", b, err)
	}
}

// TestBuildSourceFindings fails a build whose source found an error before
// any render, and keeps a warning of the source beside the render's own.
func TestBuildSourceFindings(t *testing.T) {
	r := newRig(t)
	link := diag.List{{Code: "RZ-CFG-001", Severity: diag.SeverityError, Location: diag.Location{File: "bundle"}, Message: "bundle is a symbolic link, not a directory"}}
	b, err := r.Build(t.Context(), prod(), Change{Source: commit("c1"), Findings: link})
	if err != nil || b.Code != "RZ-CFG-001" || b.Retry || !b.Digest.IsZero() || !strings.Contains(string(b.Diagnostics), "bundle is a symbolic link") {
		t.Fatalf("Build = %+v, %v, want RZ-CFG-001", b, err)
	}
	if b.Levels == nil || b.Inputs.IsZero() {
		t.Errorf("the build names no levels or inputs: %+v", b)
	}
	link[0].Severity = diag.SeverityWarning
	b, err = r.Build(t.Context(), prod(), Change{Files: tree(t, shop(nil)), Source: commit("c2"), Findings: link})
	if err != nil || !b.Succeeded() || !strings.Contains(string(b.Diagnostics), "bundle is a symbolic link") {
		t.Errorf("Build = %+v, %v, want a Revision with a warning", b, err)
	}
}

// TestBuildOnline checks the Plugin and policy artifacts a Bundle names: a
// registry that does not answer fails the build until it does, and a
// signature that does not verify is audited, whatever the code of its kind.
func TestBuildOnline(t *testing.T) {
	r := newRig(t)
	files := shop(map[string]string{"plugins.yaml": pluginDocs, "routes.yaml": strings.Replace(routeDoc, "upstreams:", "policies: [{name: deny-all}], upstreams:", 1)})
	build := func() fleet.Build {
		t.Helper()
		b, err := r.Build(t.Context(), prod(), Change{Files: tree(t, files), Source: commit("c1")})
		if err != nil {
			t.Fatal(err)
		}
		return b
	}
	r.artifacts.plugins = errors.New("dial tcp: connection refused")
	if b := build(); b.Code != "RZ-CFG-028" || !b.Retry {
		t.Errorf("without the registry: %+v, want RZ-CFG-028 to try again", b)
	}
	if build(); r.store.Proposals != 1 || len(r.failed) != 1 {
		t.Errorf("the same outcome again took %d entries, counted %q", r.store.Proposals, r.failed)
	}
	r.artifacts.plugins = errcode.Errorf("RZ-CFG-033", "no signature of the trust policy's keys")
	if b := build(); b.Code != "RZ-CFG-033" || !b.Retry {
		t.Errorf("with a bad signature: %+v, want RZ-CFG-033", b)
	}
	a := r.audits(t)
	if len(a) != 3 || a[2] != "git|https://git.example/shop|||signature.failed|failure|Plugin deny of Environment prod at commit c1" {
		t.Errorf("the audit log is %q", a)
	}
	r.artifacts.plugins = nil
	if b := build(); !b.Succeeded() {
		t.Errorf("once the registry answers: %+v", b)
	}
	// Policy artifacts are fetched the same way.
	a = r.audits(t)
	files["rules.yaml"], r.artifacts.policies = engineDoc, errors.New("timeout")
	files["routes.yaml"] = strings.Replace(files["routes.yaml"], "[{name: deny-all}]", "[{name: rules}]", 1)
	if b := build(); b.Code != "RZ-CFG-054" || !b.Retry || !slices.Contains(r.artifacts.fetched, policyImage) {
		t.Errorf("without the policy artifact: %+v, fetched %q", b, r.artifacts.fetched)
	}
	if again := r.audits(t); len(again) != len(a)+1 || strings.Contains(again[len(a)], "signature.failed") {
		t.Errorf("without the policy artifact the audit log is %q", again)
	}
	r.artifacts.policies = errcode.Wrap("RZ-CFG-054", errcode.Errorf("RZ-CFG-033", "no signature of the trust policy's keys"))
	if b := build(); b.Code != "RZ-CFG-054" || !b.Retry {
		t.Errorf("with a bad signature of the policy artifact: %+v, want RZ-CFG-054", b)
	}
	if again := r.audits(t); len(again) != len(a)+3 || again[len(a)+2] != "git|https://git.example/shop|||signature.failed|failure|Policy rules of Environment prod at commit c1" {
		t.Errorf("with a bad signature of the policy artifact the audit log is %q", again)
	}
}

// TestBuildMeta records what an approver and a Rollout read of a Revision:
// the Capabilities its diff grants, its impact classes, the schema level it
// needs and the artifacts it names.
func TestBuildMeta(t *testing.T) {
	r := newRig(t)
	r.mustBuild(t, prod(), "c1", shop(nil))
	twice := strings.ReplaceAll(strings.ReplaceAll(pluginDocs, "name: deny}", "name: deny-too}"), "plugin: deny,", "plugin: deny-too,")
	twice = strings.ReplaceAll(twice, "name: deny-all}", "name: deny-again}")
	b := r.mustBuild(t, prod(), "c2", shop(map[string]string{"plugins.yaml": pluginDocs, "again.yaml": twice}))
	meta := r.meta(t, b.Digest)
	if !meta.GrantsCapability || !slices.Contains(meta.Impacts, "plugin") || !slices.Contains(meta.Impacts, "security") {
		t.Errorf("a new Plugin's metadata is %+v", meta)
	}
	if want := []string{"ghcr.example/acme/deny@sha256:" + strings.Repeat("1", 64)}; !slices.Equal(meta.Artifacts, want) {
		t.Errorf("the artifacts are %q, want %q", meta.Artifacts, want)
	}
	// The same Plugins again grant nothing new.
	b = r.mustBuild(t, prod(), "c3", shop(map[string]string{"plugins.yaml": pluginDocs, "again.yaml": twice, "sign.yaml": signDoc}))
	if meta = r.meta(t, b.Digest); meta.GrantsCapability || meta.Levels[v1alpha1.APIVersion] != 1 {
		t.Errorf("the metadata of a Bundle that uses a field of level 1 is %+v", meta)
	}
}

// TestBuildSignatures records who signed each artifact as its fetch found,
// within bounds, and nothing of those whose signatures nobody checked.
func TestBuildSignatures(t *testing.T) {
	const other = "registry.example/acme/other@sha256:2222222222222222222222222222222222222222222222222222222222222222"
	known := map[string]fleet.ArtifactSignature{}
	r := newRig(t, func(_ *rig, o *Options) {
		o.Signatures = func(a string) (fleet.ArtifactSignature, bool) { s, ok := known[a]; return s, ok }
	})
	files := shop(map[string]string{"plugins.yaml": pluginDocs, "again.yaml": strings.ReplaceAll(strings.ReplaceAll(strings.ReplaceAll(strings.ReplaceAll(
		pluginDocs, "name: deny}", "name: deny-too}"), "plugin: deny,", "plugin: deny-too,"), "name: deny-all}", "name: deny-again}"), pluginImage, other)})
	artifact := "ghcr.example/acme/deny@sha256:" + strings.Repeat("1", 64)
	long := strings.Repeat("é", maxSignerText)
	known[artifact] = fleet.ArtifactSignature{Signers: []string{"key sha256:1", long, "c", "d", "e"}}
	meta := r.meta(t, r.mustBuild(t, prod(), "c1", files).Digest)
	if len(meta.Artifacts) != 2 || len(meta.Signatures) != 1 || meta.Signatures[0].Artifact != artifact || len(meta.Signatures[0].Signers) != maxSigners ||
		meta.Signatures[0].Signers[0] != "key sha256:1" || meta.Signatures[0].Signers[1] != long[:maxSignerText] {
		t.Errorf("the signatures of %q are %+v", meta.Artifacts, meta.Signatures)
	}
	known[artifact] = fleet.ArtifactSignature{Unverified: "no Sigstore bundle referrer"}
	files["routes.yaml"] = strings.Replace(files["routes.yaml"], "/orders", "/v2", 1)
	if meta = r.meta(t, r.mustBuild(t, prod(), "c2", files).Digest); len(meta.Signatures) != 1 || meta.Signatures[0].Unverified != "no Sigstore bundle referrer" {
		t.Errorf("the signatures under mode warn are %+v", meta.Signatures)
	}
}

// meta returns the metadata of a Revision of prod.
func (r *rig) meta(t *testing.T, d controlstore.Digest) fleet.RevisionMeta {
	t.Helper()
	var out fleet.RevisionMeta
	r.see(t, func(v controlstore.View) (err error) {
		rec, ok := v.Revision("prod", d)
		if !ok {
			t.Fatalf("Revision %s is not recorded", d)
		}
		out, err = fleet.MetaOf(rec)
		return err
	})
	return out
}

// TestBuildLevels renders at the schema levels of the Control Store's
// version, so a replica of the next release refuses a field the others do
// not know until the upgrade is finalized. Both versions serve
// ruralz/v1alpha1 alone.
func TestBuildLevels(t *testing.T) {
	r := newRig(t, func(r *rig, o *Options) {
		o.Store = controlstoretest.NewAt(r.clk, controlstore.Version{Major: 0, Minor: 1})
	})
	build := func(id string, files map[string]string) fleet.Build {
		t.Helper()
		b, err := r.Build(t.Context(), prod(), Change{Files: tree(t, olderShop(files)), Source: commit(id)})
		if err != nil {
			t.Fatal(err)
		}
		return b
	}
	sign := map[string]string{"sign.yaml": versions.In(v1alpha1.APIVersion, signDoc)}
	if b := build("c1", nil); !b.Succeeded() || b.Levels[v1alpha1.APIVersion] != 0 {
		t.Errorf("a Bundle of level 0 = %+v", b)
	}
	if b := build("c2", sign); b.Code != "RZ-CFG-024" || b.Retry {
		t.Errorf("a field of level 1 before the upgrade is finalized = %+v, want RZ-CFG-024", b)
	}
	if err := r.store.Advance(); err != nil {
		t.Fatal(err)
	}
	if b := build("c2", sign); !b.Succeeded() || b.Levels[v1alpha1.APIVersion] != 1 {
		t.Errorf("the same commit after the upgrade is finalized = %+v", b)
	}
}

// TestBuildLevelOfAVariable builds a Bundle whose expression reads a variable of schema level 4 as
// it builds one with a field of that level, in either apiVersion: not under a Control Store whose
// release has no such variable, and then with the level in the metadata, which a Rollout holds its
// Nodes against. The same Policy without the variable needs no level.
func TestBuildLevelOfAVariable(t *testing.T) {
	r := newRig(t, func(r *rig, o *Options) {
		o.Store = controlstoretest.NewAt(r.clk, controlstore.Version{Major: 0, Minor: 5})
	})
	rule := func(version, rule string) map[string]string {
		return shop(map[string]string{"here.yaml": versions.In(version, "apiVersion: ruralz/v1beta1\nkind: Policy\nmetadata: {name: here}\nspec: {type: authz.cel, config: {rule: '"+rule+"'}}\n")})
	}
	build := func(id string, files map[string]string) fleet.Build {
		t.Helper()
		b, err := r.Build(t.Context(), prod(), Change{Files: tree(t, files), Source: commit(id)})
		if err != nil {
			t.Fatal(err)
		}
		return b
	}
	const read = `region != "us-east-1"`
	for version, want := range map[string]string{
		v1alpha1.APIVersion: "variable region is at schema level 4, and this Bundle is rendered at level 3",
		v1beta1.APIVersion:  "variable region is at schema level 1, and this Bundle is rendered at level 0",
	} {
		b := build("before "+version, rule(version, read))
		if b.Code != "RZ-CFG-024" || b.Retry || !strings.Contains(string(b.Diagnostics), want) || !strings.Contains(string(b.Diagnostics), `"path":["spec","config","rule"]`) {
			t.Errorf("a rule of %s that reads region before the upgrade is finalized = %+v, want RZ-CFG-024 at it with %q", version, b, want)
		}
	}
	if b := build("none", rule(v1beta1.APIVersion, `source.ip != "192.0.2.1"`)); !b.Succeeded() || r.meta(t, b.Digest).Levels[v1alpha1.APIVersion] != 0 {
		t.Errorf("a rule without it = %+v, want a Revision of level 0", b)
	}
	if err := r.store.Advance(); err != nil {
		t.Fatal(err)
	}
	for _, version := range []string{v1alpha1.APIVersion, v1beta1.APIVersion} {
		b := build("after "+version, rule(version, read))
		if !b.Succeeded() {
			t.Fatalf("the rule of %s once the upgrade is finalized = %+v", version, b)
		}
		if got := r.meta(t, b.Digest).Levels; !maps.Equal(got, map[string]uint32{v1alpha1.APIVersion: 4}) {
			t.Errorf("the Revision of %s needs levels %v, want 4 of ruralz/v1alpha1", version, got)
		}
	}
}

// beta returns docs in ruralz/v1beta1.
func beta(docs string) string { return versions.In(v1beta1.APIVersion, docs) }

// newVersionRig returns a rig whose binary first serves ruralz/v1beta1, in
// release 0.4 of a table of its own, over a Control Store of the release
// before it. Its row is all that a release adds to serve another apiVersion.
func newVersionRig(t *testing.T) *rig {
	t.Helper()
	return newRig(t, func(r *rig, o *Options) {
		o.Store = controlstoretest.NewAt(r.clk, controlstore.Version{Major: 0, Minor: 3})
		o.Converters = versions.All()
		o.Releases = []Release{
			{Version: controlstore.Version{Major: 0, Minor: 3}, Levels: map[string]int{v1alpha1.APIVersion: 2}},
			{Version: controlstore.Version{Major: 0, Minor: 4}, Levels: map[string]int{v1alpha1.APIVersion: 2, v1beta1.APIVersion: 0}},
		}
	})
}

// TestConverters: a source converts what it reads between the apiVersions
// that a render reads, which another one joins once the upgrade to the
// release that serves it is finalized.
func TestConverters(t *testing.T) {
	r := newVersionRig(t)
	serves := func(want ...string) {
		t.Helper()
		if c, err := r.Converters(); err != nil || !slices.Equal(c.Served(), want) {
			t.Errorf("Converters = %v, %v, want those of %v", c.Served(), err, want)
		}
	}
	serves(v1alpha1.APIVersion)
	if err := r.store.Advance(); err != nil {
		t.Fatal(err)
	}
	serves(v1alpha1.APIVersion, v1beta1.APIVersion)
}

// TestBuildNewVersion builds from no source in an apiVersion that the
// Control Store's version does not serve, whether a base file, an overlay or
// control/ holds it: a replica of the release before could not read it once
// it led. The same commit builds once the upgrade is finalized, to the
// Revision of the same Bundle in the older version.
func TestBuildNewVersion(t *testing.T) {
	r := newVersionRig(t)
	const why = `apiVersion \"ruralz/v1beta1\" is not served at the schema levels in force`
	sources := map[string]map[string]string{
		"a base file": olderShop(map[string]string{"upstreams.yaml": beta(upstreamDoc)}),
		"an overlay":  olderShop(map[string]string{"overlays/production/more.yaml": beta(strings.ReplaceAll(upstreamDoc, "orders", "more"))}),
	}
	for name, files := range sources {
		b, err := r.Build(t.Context(), prod(), Change{Files: tree(t, files), Source: commit(name)})
		if err != nil || b.Code != "RZ-CFG-007" || b.Retry || !strings.Contains(string(b.Diagnostics), why) {
			t.Errorf("%s in ruralz/v1beta1 before the upgrade is finalized = %+v, %v, want RZ-CFG-007", name, b, err)
		}
		if stands, err := r.Stands(prod(), b, commit(name)); err != nil || !stands {
			t.Errorf("the refused build of %s does not stand while the upgrade is under way: %v", name, err)
		}
	}
	control := loader.Source{Path: "control", FS: tree(t, map[string]string{
		"control/environments.yaml": beta("apiVersion: ruralz/v1beta1\nkind: Environment\nmetadata: {name: qa}\nspec: {overlay: production}\n"),
	})}
	if d, err := r.Definitions(t.Context(), control); err != nil || d.Diagnostics().FirstErrorCode() != "RZ-CFG-007" || len(d.All()) != 0 {
		t.Errorf("control/ in ruralz/v1beta1 before the upgrade is finalized = %+v, %v, want RZ-CFG-007", d, err)
	}

	before := map[string]fleet.Build{}
	for _, b := range r.builds(t, "prod") {
		before[b.Source.Ref] = b
	}
	if err := r.store.Advance(); err != nil {
		t.Fatal(err)
	}
	want := r.mustBuild(t, prod(), "older", olderShop(nil)).Digest
	for name, files := range sources {
		if stands, err := r.Stands(prod(), before[name], commit(name)); err != nil || stands {
			t.Errorf("the refused build of %s stands once the upgrade is finalized: %v", name, err)
		}
		b := r.mustBuild(t, prod(), name, files)
		if !maps.Equal(b.Levels, map[string]uint32{v1alpha1.APIVersion: 2, v1beta1.APIVersion: 0}) {
			t.Errorf("%s is built at levels %v", name, b.Levels)
		}
		if name == "a base file" && b.Digest != want {
			t.Errorf("%s in ruralz/v1beta1 gives another Revision than in ruralz/v1alpha1", name)
		}
	}
	if d, err := r.Definitions(t.Context(), control); err != nil || len(d.Diagnostics()) != 0 || len(d.All()) != 1 {
		t.Errorf("control/ in ruralz/v1beta1 once the upgrade is finalized = %+v, %v", d, err)
	}
}

// TestNeededLevel records the level that a Revision needs in the hub's
// form: fields of level 1 of ruralz/v1alpha1 need Nodes of that level when
// ruralz/v1beta1 holds them too, where they are of level 0.
func TestNeededLevel(t *testing.T) {
	r := newVersionRig(t)
	if err := r.store.Advance(); err != nil {
		t.Fatal(err)
	}
	for doc, want := range map[string]uint32{"": 0, versions.In(v1alpha1.APIVersion, signDoc): 1, beta(signDoc): 1} {
		files := olderShop(map[string]string{"upstreams.yaml": beta(upstreamDoc), "sign.yaml": doc})
		meta := r.meta(t, r.mustBuild(t, prod(), "sign "+doc, files).Digest)
		if !maps.Equal(meta.Levels, map[string]uint32{v1alpha1.APIVersion: want}) {
			t.Errorf("the Revision with %q needs levels %v, want %d of ruralz/v1alpha1 alone", doc, meta.Levels, want)
		}
	}
}

func TestLevelsOf(t *testing.T) {
	r := newRig(t)
	own := r.p.Levels()
	for v, want := range map[controlstore.Version]int{
		{}:                   own[v1alpha1.APIVersion],
		{Major: 0, Minor: 1}: 0,
		{Major: 0, Minor: 2}: 1,
		{Major: 0, Minor: 3}: 2,
		{Major: 0, Minor: 4}: 3,
		{Major: 0, Minor: 5}: 3,
		{Major: 0, Minor: 6}: 4,
	} {
		if got := levelsOf(releases(), v, own); got[v1alpha1.APIVersion] != want {
			t.Errorf("levelsOf(%s) = %v, want level %d", v, got, want)
		}
	}
	all := releases()
	if last := all[len(all)-1]; !maps.Equal(last.Levels, own) {
		t.Errorf("the newest row of releases is %s with levels %v, and this release serves %v: a release that raises a level or first serves an apiVersion adds its row", last.Version, last.Levels, own)
	}
	if !slices.IsSortedFunc(all, func(a, b Release) int { return a.Version.Compare(b.Version) }) {
		t.Error("releases is not in version order")
	}
}

// TestNoSigner builds and records nothing without an online key.
func TestNoSigner(t *testing.T) {
	r := newRig(t)
	r.key = nil
	if b, err := r.Build(t.Context(), prod(), Change{Files: tree(t, shop(nil)), Source: commit("c1")}); codeOf(err) != CodeKey {
		t.Errorf("Build = %+v, %v, want RZ-CP-014", b, err)
	}
	if _, err := r.Push(t.Context(), prod(), pushed(t, shop(nil)), controlstore.Digest{}); codeOf(err) != CodeKey {
		t.Errorf("Push = %v, want RZ-CP-014", err)
	}
	if _, err := r.Resign(t.Context()); codeOf(err) != CodeKey {
		t.Errorf("Resign = %v, want RZ-CP-014", err)
	}
	if r.store.Proposals != 0 || len(r.audits(t)) != 0 {
		t.Errorf("%d entries were committed", r.store.Proposals)
	}
}

func codeOf(err error) string {
	code, _ := errcode.CodeOf(err)
	return code
}
