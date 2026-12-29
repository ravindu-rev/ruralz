// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package rest

import (
	"encoding/json"
	"fmt"
	"maps"
	"net/http"
	"slices"
	"strings"
	"testing"

	"github.com/ravindu-rev/ruralz/internal/config/canonical"
	"github.com/ravindu-rev/ruralz/internal/control/access"
	"github.com/ravindu-rev/ruralz/internal/control/fleet"
	"github.com/ravindu-rev/ruralz/internal/controlstore"
	"github.com/ravindu-rev/ruralz/internal/grpc/descriptor/descriptortest"
)

// push pushes the files of a Bundle to an Environment and returns the
// digest of its Revision.
func (r *fleetRig) push(t *testing.T, environment, token string, files map[string]string) controlstore.Digest {
	t.Helper()
	var env fleet.Environment
	if err := r.store.View(func(v controlstore.View) {
		env, _, _, _ = fleet.Get[fleet.Environment](v, fleet.BucketEnvironments, environment)
	}); err != nil {
		t.Fatal(err)
	}
	rendered, err := r.builder.Render(t.Context(), env, mustTree(t, files), false)
	if err != nil || !rendered.Succeeded() {
		t.Fatalf("Render = %+v, %v", rendered, err)
	}
	var got pushedRevision
	r.post(t, "/api/v1/revisions", token, map[string]any{"environment": environment, "digest": rendered.Digest(), "files": fileList(files)}).into(t, http.StatusCreated, &got)
	return got.Digest
}

// TestRevisions reads what pushes recorded: the Revisions with where they
// came from, their exact content, the resources in them and their diffs.
func TestRevisions(t *testing.T) {
	r := newFleetRig(t)
	r.ungated = []string{"prod"}
	editor, viewer := r.scoped(t, "eve", access.RoleEditor, access.Global()), r.scoped(t, "vic", access.RoleViewer, access.Global())
	first := r.push(t, "dev", editor, shopBundle(nil))
	prod := r.push(t, "prod", editor, shopBundle(nil))
	slower := shopBundle(map[string]string{"routes.yaml": strings.Replace(routeDoc, "spec: {", "spec: {timeout: 7s, ", 1)})
	second := r.push(t, "dev", editor, slower)

	if got := r.get(t, "/api/v1/revisions", viewer).names(t, "revisions", "digest"); got != fmt.Sprintf("%s %s %s", second, prod, first) {
		t.Errorf("the Revisions are %s, want the newest first", got)
	}
	if got := r.get(t, "/api/v1/revisions?environment=dev", viewer).names(t, "revisions", "digest"); got != fmt.Sprintf("%s %s", second, first) {
		t.Errorf("the Revisions of dev are %s", got)
	}
	var page revisionPage
	r.get(t, "/api/v1/revisions?limit=2", viewer).into(t, http.StatusOK, &page)
	if len(page.Revisions) != 2 || page.Next == "" {
		t.Fatalf("the first page is %+v", page)
	}
	if got := r.get(t, "/api/v1/revisions?limit=2&cursor="+page.Next, viewer).names(t, "revisions", "digest"); got != first.String() {
		t.Errorf("the page after %s is %s", page.Next, got)
	}
	// The content is the canonical form the digest names.
	content := r.get(t, "/api/v1/revisions/"+second.String()+"/content", viewer)
	if content.status != http.StatusOK || controlstore.Sum(content.body) != second || content.header.Get("Content-Type") != "application/json" {
		t.Errorf("the content is %d %s of digest %s, want %s", content.status, content.header, controlstore.Sum(content.body), second)
	}
	v := page.Revisions[0]
	if v.Environment != "dev" || v.ID != "rev-"+second.String()[7:19] || !v.RecordedAt.Equal(r.clk.Now()) || v.Source.Kind != fleet.SourcePush || !strings.HasPrefix(v.SigningKeyID, "sha256:") ||
		v.Bytes != int64(len(content.body)) || len(v.SchemaLevels) != 1 || fmt.Sprint(v.Impacts) != "[traffic]" || v.GrantsCapability || v.InUse || v.Tombstoned {
		t.Errorf("the newest Revision is %+v", v)
	}
	if c := v.Conditions; len(c) != 3 || c[0].Status != "True" || c[1].Status != "True" || c[2].Reason != fleet.ReasonRolloutPending {
		t.Errorf("its conditions are %+v", c)
	}

	// The diff from the Revision before it, from nothing, and from another
	// Environment's.
	diff := func(d controlstore.Digest, query string) string {
		t.Helper()
		var got struct {
			Format    string `json:"format"`
			Resources []struct {
				Change string `json:"change"`
				Kind   string `json:"kind"`
				Name   string `json:"name"`
			} `json:"resources"`
		}
		a := r.get(t, "/api/v1/revisions/"+d.String()+"/diff"+query, viewer)
		if a.into(t, http.StatusOK, &got); got.Format != "ruralz.diff.v1" {
			t.Errorf("the diff is %s", a.body)
		}
		var out []string
		for _, c := range got.Resources {
			out = append(out, c.Change+" "+c.Kind+"/"+c.Name)
		}
		return strings.Join(out, ", ")
	}
	for _, tt := range []struct {
		name, query string
		of          controlstore.Digest
		want        string
	}{
		{"its predecessor", "", second, "modified Route/orders"},
		{"none before it", "", first, "added Gateway/shop, added Route/orders, added Upstream/orders"},
		{"the older one named", "?from=" + first.String(), second, "modified Route/orders"},
		{"the newer one named", "?from=" + second.String(), first, "modified Route/orders"},
		{"another Environment's", "?environment=prod&fromEnvironment=dev&from=" + second.String(), prod, "modified Route/orders, modified Upstream/orders"},
		{"itself", "?from=" + second.String(), second, ""},
	} {
		if got := diff(tt.of, tt.query); got != tt.want {
			t.Errorf("%s: the diff has %q, want %q", tt.name, got, tt.want)
		}
	}

	// The resources are the content's, each in its canonical form, which names no
	// apiVersion.
	base := "/api/v1/revisions/" + second.String() + "/resources"
	var resources resourcePage
	r.get(t, base+"?limit=2", viewer).into(t, http.StatusOK, &resources)
	var names []string
	for _, res := range resources.Resources {
		var head struct {
			Kind     string
			Metadata struct{ Name string }
		}
		if err := json.Unmarshal(res.Resource, &head); err != nil {
			t.Fatal(err)
		}
		var members map[string]json.RawMessage
		if err := json.Unmarshal(res.Resource, &members); err != nil {
			t.Fatal(err)
		}
		if got := slices.Sorted(maps.Keys(members)); !slices.Equal(got, []string{"kind", "metadata", "spec"}) {
			t.Errorf("the resource %s has the members %q", res.Resource, got)
		}
		if names = append(names, head.Kind+"/"+head.Metadata.Name); !strings.Contains(string(content.body), string(res.Resource)) || len(res.Conditions) != 3 {
			t.Errorf("the resource %s is not the content's, or has the conditions %+v", res.Resource, res.Conditions)
		}
	}
	if got := strings.Join(names, " "); got != "Gateway/shop Route/orders" || resources.Next != "Route/orders" {
		t.Errorf("the first two resources are %s before %s", got, resources.Next)
	}
	resources = resourcePage{}
	if r.get(t, base+"?limit=2&cursor="+resources.Next+"Route/orders", viewer).into(t, http.StatusOK, &resources); len(resources.Resources) != 1 || resources.Next != "" {
		t.Errorf("the last page of resources is %+v", resources)
	}
	if r.get(t, base+"?kind=Route", viewer).into(t, http.StatusOK, &resources); len(resources.Resources) != 1 || !strings.Contains(string(resources.Resources[0].Resource), `"timeout":"7s"`) {
		t.Errorf("the Routes are %+v", resources)
	}
	var one resourceView
	if r.get(t, base+"/Upstream/orders", viewer).into(t, http.StatusOK, &one); !strings.Contains(string(one.Resource), `"address":"orders.dev:80"`) || len(one.Conditions) != 3 {
		t.Errorf("the Upstream is %s with %+v", one.Resource, one.Conditions)
	}

	dev := r.scoped(t, "dan", access.RoleViewer, access.Scope{Kind: access.ScopeEnvironment, Name: "dev"})
	if got := r.get(t, "/api/v1/revisions", dev).names(t, "revisions", "digest"); got != fmt.Sprintf("%s %s", second, first) {
		t.Errorf("a viewer of dev sees %s", got)
	}
	unknown := digestOf("a").String()
	at := func(rest string) string { return "/api/v1/revisions/" + rest }
	r.refuses(t, []refusal{
		{name: "an unknown Revision", method: http.MethodGet, path: at(unknown), token: viewer, status: http.StatusNotFound, code: access.CodeInvalid},
		{name: "another Environment's to its viewer", method: http.MethodGet, path: at(prod.String()), token: dev, status: http.StatusNotFound, code: access.CodeInvalid},
		{name: "another Environment by name", method: http.MethodGet, path: at(prod.String() + "?environment=prod"), token: dev, status: http.StatusForbidden, code: access.CodeDenied},
		{name: "in the wrong Environment", method: http.MethodGet, path: at(prod.String() + "?environment=dev"), token: viewer, status: http.StatusNotFound, code: access.CodeInvalid},
		{name: "a short digest", method: http.MethodGet, path: at(first.String()[:19]), token: viewer, status: http.StatusBadRequest, code: access.CodeInvalid},
		{name: "the content of an unknown one", method: http.MethodGet, path: at(unknown + "/content"), token: viewer, status: http.StatusNotFound, code: access.CodeInvalid},
		{name: "another Environment's content", method: http.MethodGet, path: at(prod.String() + "/content"), token: dev, status: http.StatusNotFound, code: access.CodeInvalid},
		{name: "a diff from an unknown one", method: http.MethodGet, path: at(first.String() + "/diff?from=" + unknown), token: viewer, status: http.StatusNotFound, code: access.CodeInvalid},
		{name: "a diff from another Environment's", method: http.MethodGet, path: at(first.String() + "/diff?from=" + prod.String()), token: dev, status: http.StatusNotFound, code: access.CodeInvalid},
		{name: "a diff from a short digest", method: http.MethodGet, path: at(first.String() + "/diff?from=sha256:12"), token: viewer, status: http.StatusBadRequest, code: access.CodeInvalid},
		{name: "a diff from an Environment alone", method: http.MethodGet, path: at(first.String() + "/diff?fromEnvironment=prod"), token: viewer, status: http.StatusBadRequest, code: access.CodeInvalid},
		{name: "the resources of an unknown one", method: http.MethodGet, path: at(unknown + "/resources"), token: viewer, status: http.StatusNotFound, code: access.CodeInvalid},
		{name: "an unknown resource", method: http.MethodGet, path: at(second.String() + "/resources/Route/none"), token: viewer, status: http.StatusNotFound, code: access.CodeInvalid},
		{name: "a resource of another kind", method: http.MethodGet, path: at(second.String() + "/resources/Policy/orders"), token: viewer, status: http.StatusNotFound, code: access.CodeInvalid},
	})
}

// TestRevisionLookup answers rev-<12 hex>: at most two Revisions, each once
// whatever Environments record it, so a client can tell an ambiguous one.
func TestRevisionLookup(t *testing.T) {
	r := newFleetRig(t)
	viewer, dev := r.scoped(t, "vic", access.RoleViewer, access.Global()), r.scoped(t, "dan", access.RoleViewer, access.Scope{Kind: access.ScopeEnvironment, Name: "dev"})
	// digest returns one of those that share a prefix.
	digest := func(prefix string, last byte) controlstore.Digest {
		d, err := controlstore.ParseDigest("sha256:" + prefix + strings.Repeat("0", 51) + string(last))
		if err != nil {
			t.Fatal(err)
		}
		return d
	}
	const one, many = "0123456789ab", "abcdef012345"
	r.record(t, "dev", digest(one, '1'), fleet.RevisionMeta{})
	r.record(t, "prod", digest(one, '1'), fleet.RevisionMeta{})
	for i, environment := range []string{"dev", "dev", "prod"} {
		r.record(t, environment, digest(many, byte('1'+i)), fleet.RevisionMeta{})
	}
	for _, tt := range []struct {
		name, query, token string
		want               []controlstore.Digest
	}{
		{"one in two Environments", one, viewer, []controlstore.Digest{digest(one, '1')}},
		{"more than two", many, viewer, []controlstore.Digest{digest(many, '3'), digest(many, '2')}},
		{"whatever the limit", many + "&limit=1", viewer, []controlstore.Digest{digest(many, '3'), digest(many, '2')}},
		{"in one Environment", many + "&environment=prod", viewer, []controlstore.Digest{digest(many, '3')}},
		{"to a viewer of dev", many, dev, []controlstore.Digest{digest(many, '2'), digest(many, '1')}},
		{"none", "ffffffffffff", viewer, nil},
	} {
		var got revisionPage
		r.get(t, "/api/v1/revisions?digestPrefix="+tt.query, tt.token).into(t, http.StatusOK, &got)
		var digests []controlstore.Digest
		for _, v := range got.Revisions {
			digests = append(digests, v.Digest)
		}
		if fmt.Sprint(digests) != fmt.Sprint(tt.want) || got.Next != "" {
			t.Errorf("%s: the lookup answers %v and next %q, want %v", tt.name, digests, got.Next, tt.want)
		}
	}
	var got revisionDetail
	r.get(t, "/api/v1/revisions/"+digest(one, '1').String(), viewer).into(t, http.StatusOK, &got)
	if got.Environment != "prod" || fmt.Sprint(got.Environments) != "[dev prod]" {
		t.Errorf("the Revision in two Environments is of %s among %v, want its newest record", got.Environment, got.Environments)
	}
	if r.get(t, "/api/v1/revisions/"+digest(one, '1').String(), dev).into(t, http.StatusOK, &got); got.Environment != "dev" || fmt.Sprint(got.Environments) != "[dev]" {
		t.Errorf("a viewer of dev sees it of %s among %v", got.Environment, got.Environments)
	}
	var refused []refusal
	for _, prefix := range []string{"0123456789a", "0123456789abc", "0123456789AB", "0123456789ag"} {
		refused = append(refused, refusal{name: "the prefix " + prefix, method: http.MethodGet, path: "/api/v1/revisions?digestPrefix=" + prefix, token: viewer, status: http.StatusBadRequest, code: access.CodeInvalid})
	}
	r.refuses(t, refused)
}

// TestRevisionPins lists what a Revision pins by digest: each file and image
// as its resources name it, with its size and the resources that pin it. Of a
// Revision whose record holds no sizes the list says the rest.
func TestRevisionPins(t *testing.T) {
	r := newFleetRig(t)
	editor, viewer := r.scoped(t, "eve", access.RoleEditor, access.Global()), r.scoped(t, "vic", access.RoleViewer, access.Global())
	const image, manifest = "ghcr.io/acme/stock:2@", "sha256:3333333333333333333333333333333333333333333333333333333333333333"
	cart := descriptortest.Named("cart")
	digest := controlstore.Sum([]byte(cart)).String()
	upstream := func(name, pin string) string {
		return "---\napiVersion: ruralz/v1alpha1\nkind: Upstream\nmetadata: {name: " + name + "}\nspec: {protocol: grpc, endpoints: [{address: \"" + name + ":9090\"}], grpc: {descriptors: {" + pin + "}}}\n"
	}
	d := r.push(t, "dev", editor, shopBundle(map[string]string{
		"grpc.yaml": upstream("stock", `image: "`+image+manifest+`"`) + upstream("cart-us", `file: pb/us/cart.pb, digest: "`+digest+`"`) +
			upstream("cart-eu", `file: pb/cart.pb, digest: "`+digest+`"`) + upstream("cart", `file: pb/cart.pb, digest: "`+digest+`"`),
		"pb/cart.pb": cart, "pb/us/cart.pb": cart,
	}))
	r.record(t, "prod", d, fleet.RevisionMeta{Artifacts: []string{"ghcr.io/acme/stock@" + manifest}})
	want := func(file, layer string) string {
		return `[{"file":"pb/cart.pb","digest":"` + digest + `"` + file + `,"resources":[{"kind":"Upstream","name":"cart"},{"kind":"Upstream","name":"cart-eu"}]},` +
			`{"file":"pb/us/cart.pb","digest":"` + digest + `"` + file + `,"resources":[{"kind":"Upstream","name":"cart-us"}]},` +
			`{"image":"` + image + manifest + `","digest":"` + manifest + `"` + layer + `,"resources":[{"kind":"Upstream","name":"stock"}]}]`
	}
	size := func(content string) string { return fmt.Sprintf(`,"bytes":%d`, len(content)) }
	for _, tt := range []struct {
		name, path, want string
	}{
		{"files and an image", d.String() + "?environment=dev", want(size(cart), size(descriptortest.Named("stock")))},
		{"without their sizes", d.String() + "?environment=prod", want("", "")},
		{"nothing", r.push(t, "dev", editor, shopBundle(nil)).String(), `[]`},
	} {
		var got struct {
			Pinned json.RawMessage `json:"pinned"`
		}
		if r.get(t, "/api/v1/revisions/"+tt.path, viewer).into(t, http.StatusOK, &got); string(got.Pinned) != tt.want {
			t.Errorf("%s: the Revision pins\n%s\nwant\n%s", tt.name, got.Pinned, tt.want)
		}
	}
}

// TestRevisionState shows what a Revision's record does not hold: whether
// it is in use, tombstoned and programmed.
func TestRevisionState(t *testing.T) {
	r := newFleetRig(t)
	viewer := r.scoped(t, "vic", access.RoleViewer, access.Global())
	d := digestOf("a")
	// Its content, which stands for one that pins nothing.
	if err := r.store.PutContent(t.Context(), controlstore.Object{Kind: controlstore.KindRevision, Format: canonical.Format, Data: []byte("a")}); err != nil {
		t.Fatal(err)
	}
	r.record(t, "prod", d, fleet.RevisionMeta{
		Source: commitOf("c1"), Levels: map[string]uint32{"ruralz/v1alpha1": 3}, Impacts: []string{"security", "traffic"}, GrantsCapability: true, Bytes: 17,
		Artifacts: []string{"registry.example/acme/waf@" + digestOf("b").String()}, Signatures: []fleet.ArtifactSignature{{Artifact: "registry.example/acme/waf@" + digestOf("b").String(), Signers: []string{"key x"}}},
	})
	want := func(inUse, tombstoned, programmed string) string {
		return `{"environment":"prod","digest":"<a>","id":"rev-` + d.String()[7:19] + `","recordedAt":"2026-12-01T12:00:00Z","source":` + sourceJSON("c1") + `,"bytes":17,
			"schemaLevels":{"ruralz/v1alpha1":3},"impacts":["security","traffic"],"grantsCapability":true,"artifacts":["registry.example/acme/waf@<b>"],
			"signatures":[{"artifact":"registry.example/acme/waf@<b>","signers":["key x"]}],"inUse":` + inUse + `,"tombstoned":` + tombstoned + `,
			"conditions":[{"type":"Accepted","status":"True","reason":"Accepted"},{"type":"ResolvedRefs","status":"True","reason":"ResolvedRefs"},` + programmed + `],"environments":["prod"],"pinned":[]}`
	}
	path := "/api/v1/revisions/" + d.String()
	r.get(t, path, viewer).is(t, "before its Rollout", http.StatusOK, want("false", "false", `{"type":"Programmed","status":"False","reason":"RolloutPending","message":"the Rollout to Cluster prod-eu is pending"}`))
	for i, cluster := range []string{"prod-eu", "prod-us"} {
		r.assign(t, cluster, "prod", d)
		r.put(t, fleet.BucketRollouts, fleet.Key(cluster, ulid(i)), fleet.Rollout{ID: ulid(i), Cluster: cluster, Environment: "prod", Digest: d, State: fleet.RolloutComplete})
	}
	r.get(t, path, viewer).is(t, "once complete everywhere", http.StatusOK, want("true", "false", `{"type":"Programmed","status":"True","reason":"Programmed"}`))
	r.put(t, fleet.BucketTombstones, fleet.Key("prod", d.String()), fleet.Tombstone{Environment: "prod", Digest: d})
	r.get(t, path, viewer).is(t, "tombstoned", http.StatusOK, want("true", "true", `{"type":"Programmed","status":"True","reason":"Programmed"}`))
}
