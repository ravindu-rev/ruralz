// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package crd

import (
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strings"
	"sync"
	"testing"

	"github.com/ravindu-rev/ruralz/internal/clock/clocktest"
	"github.com/ravindu-rev/ruralz/internal/config/convert"
	"github.com/ravindu-rev/ruralz/internal/config/diag"
	"github.com/ravindu-rev/ruralz/internal/config/hub"
	"github.com/ravindu-rev/ruralz/internal/control/audit"
	"github.com/ravindu-rev/ruralz/internal/control/builder"
	"github.com/ravindu-rev/ruralz/internal/control/fleet"
	"github.com/ravindu-rev/ruralz/internal/controlstore"
	"github.com/ravindu-rev/ruralz/internal/controlstore/controlstoretest"
	"github.com/ravindu-rev/ruralz/internal/errcode"
	"github.com/ravindu-rev/ruralz/internal/kube"
	"github.com/ravindu-rev/ruralz/internal/pluginhost/pluginhosttest"
	"github.com/ravindu-rev/ruralz/internal/signed"
	"github.com/ravindu-rev/ruralz/pkg/config/v1alpha1"
	"github.com/ravindu-rev/ruralz/pkg/config/v1beta1"
)

// buildRig is the Builder of a replica over an in-memory Control Store.
type buildRig struct {
	*Revisions
	store *controlstoretest.Store

	mu sync.Mutex
	// key signs, nil for none, and registry is why it serves no artifact.
	key      *ecdsa.PrivateKey
	registry error
	// pulled runs at each fetch of a Plugin.
	pulled func()
	pulls  int
}

// Fetch implements hub.PluginArtifacts: a Plugin that answers 403.
func (r *buildRig) Fetch(context.Context, string) ([]byte, error) {
	r.mu.Lock()
	r.pulls++
	err, pulled := r.registry, r.pulled
	r.mu.Unlock()
	if pulled != nil {
		pulled()
	}
	g := pluginhosttest.NewGuest("response_send")
	g.Phase("rz_on_request_headers", nil, pluginhosttest.Check(g.Call("response_send", pluginhosttest.I32Const(403), g.Str("denied")), 0), pluginhosttest.I32Const(1))
	return g.Encode(), err
}

var _ hub.PluginArtifacts = (*buildRig)(nil)

func newBuildRig(t *testing.T, edit ...func(*builder.Options)) *buildRig {
	t.Helper()
	clk := clocktest.New(testTime())
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	r := &buildRig{store: controlstoretest.New(clk), key: key}
	o := builder.Options{Store: r.store, Clock: clk, Workers: 1, PluginArtifacts: r, Signer: func() (signed.Signer, error) {
		r.mu.Lock()
		defer r.mu.Unlock()
		if r.key == nil {
			return nil, errcode.Errorf(builder.CodeKey, "no online key")
		}
		return signed.KeySigner{Key: r.key}, nil
	}}
	for _, e := range edit {
		e(&o)
	}
	r.store = o.Store.(*controlstoretest.Store)
	b, err := builder.New(o)
	if err != nil {
		t.Fatal(err)
	}
	r.Revisions = NewRevisions(r.store, b)
	return r
}

// define defines an Environment with the address of the Upstream.
func (r *buildRig) define(t *testing.T, name, address string) {
	t.Helper()
	env := fleet.Environment{Name: name}
	if address != "" {
		env.Spec.Variables = map[string]string{"ORDERS_ADDR": address}
	}
	op, err := fleet.Put(fleet.BucketEnvironments, name, env, controlstore.Cond{})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := r.store.Propose(t.Context(), controlstore.Proposal{Ops: []controlstore.Op{op}}); err != nil {
		t.Fatal(err)
	}
}

// newest returns the definition and the newest build of an Environment.
func (r *buildRig) newest(t *testing.T, name string) (fleet.Environment, fleet.Build) {
	t.Helper()
	var env fleet.Environment
	var b fleet.Build
	if err := viewErr(r.store, func(v controlstore.View) (err error) {
		if env, _, _, err = fleet.Get[fleet.Environment](v, fleet.BucketEnvironments, name); err != nil {
			return err
		}
		b, _, err = newestBuild(v, name)
		return err
	}); err != nil {
		t.Fatal(err)
	}
	return env, b
}

// shop is a namespace with a Gateway, a Route and its Upstream, and the
// change of its last set.
func shop(environments ...string) Change {
	const (
		gateway  = "apiVersion: ruralz/v1alpha1\nkind: Gateway\nmetadata: {name: edge}\nspec: {listeners: [{name: http, protocol: http, port: 8080}]}\n"
		upstream = `{"apiVersion":"ruralz/v1alpha1","kind":"Upstream","metadata":{"name":"orders"},"spec":{"protocol":"http","endpoints":[{"address":"${ORDERS_ADDR}"}]}}`
		route    = `{"apiVersion":"ruralz/v1alpha1","kind":"Route","metadata":{"name":"orders"},"spec":{"match":{"path":{"prefix":"/orders"}},"upstreams":[{"name":"orders"}]}}`
	)
	return Change{
		Source:       fleet.Source{Kind: fleet.SourceCRD, Name: "shop", Ref: "sha256:aa", Time: testTime(), Authors: []fleet.Author{{Name: "kubectl"}}},
		Environments: environments,
		Files:        Files{"ruralz.yaml": []byte(gateway), "upstreams/orders.json": []byte(upstream), "routes/orders.json": []byte(route)},
	}
}

// withPlugin adds a Plugin to a namespace.
func withPlugin(c Change) Change {
	c.Files["plugins/deny.json"] = []byte(`{"apiVersion":"ruralz/v1alpha1","kind":"Plugin","metadata":{"name":"deny"},"spec":{"image":"ghcr.example/acme/deny:1.0@sha256:` +
		strings.Repeat("1", 64) + `","abi":"ruralz.plugin.v1","phases":["onRequestHeaders"],"capabilities":["response.send"]}}`)
	return c
}

func TestRevisionsBuild(t *testing.T) {
	// Every Environment gets the build of its own variables, a Revision or
	// a failed one, which is an outcome too: it names the resource and the
	// field, as conditions are derived from it. Both carry the change as it
	// is, and are audited by the namespace.
	r := newBuildRig(t)
	r.define(t, "dev", "orders.dev:80")
	r.define(t, "prod", "")
	c := shop("dev", "gone", "prod")
	if err := r.Build(t.Context(), c); err != nil {
		t.Fatalf("Build = %v, want both outcomes recorded", err)
	}
	dev, built := r.newest(t, "dev")
	prod, failed := r.newest(t, "prod")
	if !built.Succeeded() || failed.Succeeded() || failed.Retry {
		t.Fatalf("the builds are %+v and %+v, want a Revision for dev and a failed check for prod", built, failed)
	}
	for _, b := range []fleet.Build{built, failed} {
		if b.Source.Change() != c.Source.Change() || b.Source.Name != "shop" || !b.Source.Time.Equal(c.Source.Time) || authorsOf(b.Source) != "kubectl" {
			t.Errorf("%s's build is of %+v, want %+v", b.Environment, b.Source, c.Source)
		}
	}
	var found diag.List
	if err := json.Unmarshal(failed.Diagnostics, &found); err != nil {
		t.Fatal(err)
	}
	if d := found[0]; d.Code != failed.Code || d.Resource == nil || *d.Resource != (diag.ResourceID{Kind: "Upstream", Name: "orders"}) || d.Path.String() != `spec.endpoints[address="${ORDERS_ADDR}"].address` || d.File != "upstreams/orders.json" {
		t.Errorf("the failed build says %+v, want the address of Upstream orders", d)
	}
	for name, b := range map[string]struct {
		env  fleet.Environment
		last fleet.Build
	}{"dev": {dev, built}, "prod": {prod, failed}} {
		if stands, err := r.Stands(b.env, b.last, c.Source); err != nil || !stands {
			t.Errorf("%s's build stands: %t, %v", name, stands, err)
		}
	}
	var entries []string
	if err := r.store.View(func(v controlstore.View) {
		for _, e := range v.AuditEntries() {
			var a audit.Entry
			if err := json.Unmarshal(e.Data, &a); err != nil {
				t.Error(err)
			}
			entries = append(entries, strings.Join([]string{a.Actor.Kind, a.Actor.Name, a.Action, a.Result, a.Target}, "|"))
		}
	}); err != nil {
		t.Fatal(err)
	}
	if want := []string{
		"kubernetes|namespace shop|revision.recorded|success|Environment dev at object set sha256:aa of namespace shop",
		"kubernetes|namespace shop|revision.rejected|failure|Environment prod at object set sha256:aa of namespace shop: " + failed.Code,
	}; strings.Join(entries, "\n") != strings.Join(want, "\n") {
		t.Errorf("the audit log is\n%s\nwant\n%s", strings.Join(entries, "\n"), strings.Join(want, "\n"))
	}
	proposals := r.store.Proposals
	if err := r.Build(t.Context(), c); err != nil || r.store.Proposals != proposals {
		t.Errorf("the same change again: %v, %d proposals", err, r.store.Proposals-proposals)
	}
}

// TestRevisionsOfADeprecatedVersion builds the objects of a namespace once a
// release deprecates the version that the API server stores, through a
// lifecycle table that no release has. The API server warns the authors: once
// the Control Store's version serves the successor, no build warns of the
// version an object is stored in, and the Revision stays the same.
func TestRevisionsOfADeprecatedVersion(t *testing.T) {
	r := newBuildRig(t, func(o *builder.Options) {
		o.Store = controlstoretest.NewAt(o.Clock, controlstore.Version{Major: 0, Minor: 3})
		o.Releases = []builder.Release{
			{Version: controlstore.Version{Major: 0, Minor: 3}, Levels: map[string]int{v1alpha1.APIVersion: 2}},
			{Version: controlstore.Version{Major: 0, Minor: 4}, Levels: map[string]int{v1alpha1.APIVersion: 2, v1beta1.APIVersion: 0}},
		}
		var err error
		if o.Converters, err = convert.NewRegistry(convert.Lifecycle{APIVersions: map[string]convert.Notice{
			v1alpha1.APIVersion: {Removal: "9.9.0", Replacement: v1beta1.APIVersion},
		}}, convert.V1alpha1(), convert.V1beta1()); err != nil {
			t.Fatal(err)
		}
	})
	r.define(t, "dev", "orders.dev:80")
	build := func(want ...string) (Files, fleet.Build) {
		t.Helper()
		conv, err := r.Converters()
		if err != nil {
			t.Fatal(err)
		}
		c := shop("dev")
		c.Source.Ref += strings.Join(want, "")
		if c.Files, err = assemble(t.Context(), orders(), conv); err != nil {
			t.Fatal(err)
		}
		if err := r.Build(t.Context(), c); err != nil {
			t.Fatal(err)
		}
		_, b := r.newest(t, "dev")
		var found diag.List
		if len(b.Diagnostics) > 0 {
			if err := json.Unmarshal(b.Diagnostics, &found); err != nil {
				t.Fatal(err)
			}
		}
		var got []string
		for _, d := range found {
			got = append(got, fmt.Sprintf("%s %s %s %s/%s: %s (%s)", d.File, d.Severity, d.Code, d.Resource.Kind, d.Resource.Name, d.Message, d.Hint))
		}
		if !b.Succeeded() || !slices.Equal(got, want) {
			t.Errorf("succeeded %t with\n%s\nwant a Revision with\n%s", b.Succeeded(), strings.Join(got, "\n"), strings.Join(want, "\n"))
		}
		return c.Files, b
	}
	var warnings []string
	for _, e := range []string{"routes/orders.json warning RZ-CFG-025 Route/orders", "ruralz.yaml warning RZ-CFG-025 Gateway/edge", "upstreams/orders.json warning RZ-CFG-025 Upstream/orders"} {
		warnings = append(warnings, e+": apiVersion ruralz/v1alpha1 is deprecated and is removed in 9.9.0 (use ruralz/v1beta1)")
	}
	before, first := build(warnings...)
	if err := r.store.Advance(); err != nil {
		t.Fatal(err)
	}
	after, second := build()
	for name, text := range before {
		if want := strings.ReplaceAll(string(text), v1alpha1.APIVersion, v1beta1.APIVersion); string(after[name]) != want || want == string(text) {
			t.Errorf("%s = %s\nwant %s", name, after[name], want)
		}
	}
	if first.ID == second.ID || first.Digest != second.Digest {
		t.Errorf("builds %s of %s and %s of %s, want another one of the same Revision", first.ID, first.Digest, second.ID, second.Digest)
	}
}

// orders are the objects of shop as a source reads them.
func orders() []*entry {
	var out []*entry
	for _, o := range []struct {
		kind       v1alpha1.Kind
		name, spec string
	}{
		{v1alpha1.KindGateway, "edge", `{"listeners":[{"name":"http","protocol":"http","port":8080}]}`},
		{v1alpha1.KindRoute, "orders", `{"match":{"path":{"prefix":"/orders"}},"upstreams":[{"name":"orders"}]}`},
		{v1alpha1.KindUpstream, "orders", `{"protocol":"http","endpoints":[{"address":"${ORDERS_ADDR}"}]}`},
	} {
		out = append(out, newEntry(o.kind, kube.Object{Name: o.name, Spec: []byte(o.spec)}))
	}
	return out
}

func TestRevisionsWithoutAnArtifact(t *testing.T) {
	// A Plugin the registry does not serve fails the build, which is
	// recorded with what is missing, and is asked for again.
	r := newBuildRig(t)
	r.define(t, "dev", "orders.dev:80")
	r.define(t, "prod", "orders.prod:80")
	r.registry = errors.New("no such manifest")
	c := withPlugin(shop("dev", "prod"))
	err := r.Build(t.Context(), c)
	if err == nil || !strings.Contains(err.Error(), "environment dev: RZ-CFG-028") || !strings.Contains(err.Error(), "environment prod: RZ-CFG-028") {
		t.Errorf("Build = %v, want both Environments and the code", err)
	}
	if _, b := r.newest(t, "prod"); !b.Retry || b.Code != "RZ-CFG-028" || !strings.Contains(string(b.Diagnostics), `"resource":{"kind":"Plugin","name":"deny"}`) {
		t.Errorf("the build is %+v, want one that names the Plugin", b)
	}
	r.registry = nil
	if err := r.Build(t.Context(), c); err != nil {
		t.Errorf("Build once the artifact is there = %v", err)
	}
	if _, b := r.newest(t, "prod"); !b.Succeeded() {
		t.Errorf("the build is %+v, want a Revision", b)
	}
}

func TestRevisionsWithoutAKey(t *testing.T) {
	// Without the online key, or a quorum, no Environment is to be had: the
	// build ends at the first.
	r := newBuildRig(t)
	r.define(t, "dev", "orders.dev:80")
	r.define(t, "prod", "orders.prod:80")
	c := withPlugin(shop("dev", "prod"))
	key := r.key
	r.key = nil
	if err := r.Build(t.Context(), c); err == nil || strings.Contains(err.Error(), "prod") || !strings.Contains(err.Error(), "environment dev: "+builder.CodeKey) {
		t.Errorf("Build without a key = %v", err)
	}
	r.key = key
	pulls := r.pulls
	r.store.SetLeading(false)
	if err := r.Build(t.Context(), c); !errors.Is(err, controlstore.ErrNoLeader) || strings.Contains(err.Error(), "prod") || r.pulls != pulls+1 {
		t.Errorf("Build off the leader = %v after %d fetches", err, r.pulls-pulls)
	}
	r.store.SetLeading(true)
	if err := r.Build(t.Context(), c); err != nil {
		t.Errorf("Build = %v", err)
	}
}

func TestRevisionsTakeTurns(t *testing.T) {
	// Of all namespaces one builds at a time: while its artifacts are
	// fetched another one waits, and ends with its context.
	r := newBuildRig(t)
	r.define(t, "dev", "orders.dev:80")
	other := withPlugin(shop("dev"))
	other.Source.Name = "pay"
	r.pulled = func() {
		ctx, cancel := context.WithCancel(t.Context())
		waits := make(chan error, 1)
		go func() { waits <- r.Build(ctx, other) }()
		cancel()
		if err := <-waits; !errors.Is(err, context.Canceled) {
			t.Errorf("Build that waits = %v, want its context's end", err)
		}
	}
	if err := r.Build(t.Context(), withPlugin(shop("dev"))); err != nil {
		t.Fatal(err)
	}
	if r.pulls != 1 {
		t.Errorf("%d fetches, want none of the namespace that waits", r.pulls)
	}
	r.pulled = nil
	if err := r.Build(t.Context(), other); err != nil {
		t.Errorf("Build once it is its turn = %v", err)
	}
	if _, b := r.newest(t, "dev"); b.Source.Name != "pay" {
		t.Errorf("the newest build is of %s, want pay", b.Source.Describe())
	}
}

func TestRevisionsOfADefinitionThatChanged(t *testing.T) {
	// A build reads the definition in force when its turn comes.
	r := newBuildRig(t)
	r.define(t, "dev", "orders.dev:80")
	c := shop("dev")
	if err := r.Build(t.Context(), c); err != nil {
		t.Fatal(err)
	}
	_, first := r.newest(t, "dev")
	r.define(t, "dev", "orders.dev:81")
	env, _ := r.newest(t, "dev")
	if stands, err := r.Stands(env, first, c.Source); err != nil || stands {
		t.Errorf("the build before the change stands: %t, %v", stands, err)
	}
	if err := r.Build(t.Context(), c); err != nil {
		t.Fatal(err)
	}
	if _, b := r.newest(t, "dev"); b.ID == first.ID || b.Digest == first.Digest {
		t.Errorf("the build is %+v, want one with the new address", b)
	}
	env.Spec.Promotion = &v1alpha1.Promotion{From: "qa"}
	_, last := r.newest(t, "dev")
	if stands, err := r.Stands(env, last, c.Source); err != nil || !stands {
		t.Errorf("with another gate the build stands: %t, %v, want it to", stands, err)
	}
}
