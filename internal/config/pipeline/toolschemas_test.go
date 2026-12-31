// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package pipeline

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"strings"
	"testing"

	"github.com/ravindu-rev/ruralz/internal/config/diag"
	"github.com/ravindu-rev/ruralz/internal/config/hub"
	"github.com/ravindu-rev/ruralz/internal/config/loader"
	"github.com/ravindu-rev/ruralz/internal/config/render"
	"github.com/ravindu-rev/ruralz/internal/config/tree"
	"github.com/ravindu-rev/ruralz/internal/config/validate"
	"github.com/ravindu-rev/ruralz/internal/grpc/descriptor"
	"github.com/ravindu-rev/ruralz/internal/grpc/descriptor/descriptortest"
	"github.com/ravindu-rev/ruralz/internal/grpc/transcode"
	"github.com/ravindu-rev/ruralz/pkg/config/v1alpha1"
)

// toolFiles is a Bundle whose MCP Route serves two tools of Routes with a body
// schema, orders, and without one, carts. schemas are the members that give each
// its input schema.
func toolFiles(orders, carts string) map[string]string {
	tool := func(name, schema string) string {
		return "      - name: " + name + "\n        route: " + name + "\n        method: PUT\n        description: A tool.\n        " + schema + "\n"
	}
	route := func(name, path, tail string) string {
		return "apiVersion: ruralz/v1alpha1\nkind: Route\nmetadata: {name: " + name + "}\nspec:\n  match: {hosts: [api.example], path: {template: " + path + "}, methods: [PUT]}\n  upstreams: [{name: shop}]\n" + tail
	}
	return map[string]string{
		"ruralz.yaml": docs(gatewayDoc, upstreamDoc("shop")),
		"tools.yaml":  policyDoc("tools", "ai.mcp", "  config:\n    serverName: shop\n    tools:\n"+tool("orders", orders)+tool("carts", carts)),
		"body.yaml":   policyDoc("order-body", "validation.json-schema", "  config:\n    schema: {type: object, required: [sku], properties: {sku: {type: string}}, additionalProperties: false}\n"),
		"routes.yaml": docs(
			route("orders", `"/shops/{shop}/orders/{id}"`, "  policies: [{name: order-body}]\n"),
			route("carts", `"/carts/{cart}"`, ""),
			"apiVersion: ruralz/v1alpha1\nkind: Route\nmetadata: {name: mcp}\nspec:\n  match: {path: {exact: /mcp}}\n  policies: [{name: tools}]\n",
		),
	}
}

// The members of a tool that take its input schema from its Route, and those
// that write out the schemas these stand for in toolFiles.
const (
	fromRoute    = "inputSchemaFrom: openapi"
	ordersSchema = "inputSchema: {type: object, required: [shop, id, sku], properties: {shop: {type: string}, id: {type: string}, sku: {type: string}}, additionalProperties: false}"
	cartsSchema  = "inputSchema: {type: object, required: [cart], properties: {cart: {type: string}}}"
)

// toolConfig returns the config of the ai.mcp Policy of a run.
func toolConfig(t *testing.T, res *Result) *v1alpha1.AIMCPConfig {
	t.Helper()
	wantClean(t, "run", res.Diagnostics)
	if res.Validated == nil {
		t.Fatal("no Validated")
	}
	r, _ := res.Validated.Bundle.Get(hub.ID{Kind: v1alpha1.KindPolicy, Name: "tools"})
	cfg, ok := r.Config.(*v1alpha1.AIMCPConfig)
	if !ok {
		t.Fatalf("config %T", r.Config)
	}
	return cfg
}

// TestToolSchemasInCanonicalForm: inputSchemaFrom gives the Revision of the
// Bundle that writes the schema out, so the digest covers what a Node serves;
// the content enters again as the same Revision, and the rendered Bundle keeps
// what its author wrote.
func TestToolSchemasInCanonicalForm(t *testing.T) {
	p := newPipeline(t, Options{})
	written := run(t, p, bundle(toolFiles(ordersSchema, cartsSchema)), Request{})
	res := run(t, p, bundle(toolFiles(fromRoute, fromRoute)), Request{Render: true})
	for i, tool := range toolConfig(t, res).Tools {
		want := toolConfig(t, written).Tools[i]
		got, err := json.Marshal(tool)
		if err != nil {
			t.Fatal(err)
		}
		if w, err := json.Marshal(want); err != nil || !bytes.Equal(got, w) {
			t.Errorf("tool %s\n%s\nwant\n%s", tool.Name, got, w)
		}
	}
	rev := res.Validated.Revision
	if want := written.Validated.Revision; rev.Digest != want.Digest || !bytes.Equal(rev.Content, want.Content) {
		t.Errorf("Revision %s of\n%s\nwant %s of\n%s", rev.Digest, rev.Content, want.Digest, want.Content)
	}

	// A finding about the schema points at the field that stands for it.
	policy, _ := res.Validated.Bundle.Get(hub.ID{Kind: v1alpha1.KindPolicy, Name: "tools"})
	at := diag.Path{diag.Field("spec"), diag.Field("config"), diag.Field("tools"), diag.Keyed("name", "orders"), diag.Field("inputSchema")}
	if loc := locatePath(res.Files, policy, at); loc.File != "tools.yaml" || loc.Line != 14 || loc.Column != 26 {
		t.Errorf("the schema is at %+v, want tools.yaml:14:26, the value of inputSchemaFrom", loc)
	}
	if policy.Source.File != "tools.yaml" {
		t.Errorf("the Policy comes from %q", policy.Source.File)
	}

	again, err := p.FromCanonical(t.Context(), CanonicalRequest{Content: rev.Content, Digest: rev.Digest, Name: "content.json"})
	if err != nil {
		t.Fatal(err)
	}
	wantClean(t, "re-entry", again.Diagnostics)
	if again.Validated == nil || again.Validated.Revision.Digest != rev.Digest {
		t.Error("the content enters again as another Revision")
	}

	var out bytes.Buffer
	if ds, err := p.WriteRendered(t.Context(), &out, res, render.FormatYAML); err != nil || len(ds) > 0 {
		t.Fatalf("WriteRendered: %v %q", err, texts(ds))
	}
	if n := strings.Count(out.String(), fromRoute); n != 2 || strings.Contains(out.String(), "inputSchema:") {
		t.Errorf("the rendered Bundle holds inputSchemaFrom %d times:\n%s", n, out.String())
	}
	loaded, err := p.Run(t.Context(), Request{Source: loader.Source{FS: bundle(map[string]string{"rendered.yaml": out.String()}), Path: "rendered.yaml"}})
	if err != nil {
		t.Fatal(err)
	}
	wantClean(t, "rendered Bundle", loaded.Diagnostics)
	if loaded.Validated == nil || loaded.Validated.Revision.Digest != rev.Digest {
		t.Error("the rendered Bundle loads as another Revision")
	}
}

// TestTranscodingToolSchemasInCanonicalForm: the schema that a tool takes from the
// descriptors of a grpc Upstream stands in the Revision, as if the tool had written it
// out, so another version of the API gives another Revision and the content enters again
// as the same one.
func TestTranscodingToolSchemasInCanonicalForm(t *testing.T) {
	carts := func(quantity string) string {
		return string(descriptortest.Compile(t, descriptortest.Source{Name: "carts.proto", Text: `
			syntax = "proto3";
			package shop.v1;
			import "google/api/annotations.proto";
			message Line { string sku = 1; ` + quantity + ` quantity = 2; }
			message PutRequest { string cart = 1; Line line = 2; bool dry_run = 3; }
			service Carts { rpc Put(PutRequest) returns (Line) { option (google.api.http) = {put: "/carts/{cart}", body: "line"}; } }`}))
	}
	const written = `inputSchema: {type: object, additionalProperties: false, required: [cart], properties: {cart: {type: string}, dryRun: {type: boolean}, ` +
		`line: {type: object, additionalProperties: false, properties: {sku: {type: string}, quantity: {type: boolean}}}}}`
	p := newPipeline(t, Options{Pinned: hub.PinnedHooks{hub.PinnedDescriptors: func(ctx context.Context, data []byte) (any, []hub.PinnedFinding, error) {
		set, err := descriptor.Parse(ctx, data, descriptor.DefaultLimits())
		return transcode.Share(set), nil, err
	}}})
	revision := func(set, schema string) *Result {
		t.Helper()
		files := toolFiles(ordersSchema, schema)
		files["pb/carts.pb"] = set
		files["carts.yaml"] = grpcUpstream("carts", filePin("pb/carts.pb", set))
		const from = "path: {template: \"/carts/{cart}\"}, methods: [PUT]}\n  upstreams: [{name: shop}]"
		if !strings.Contains(files["routes.yaml"], from) {
			t.Fatalf("routes.yaml lacks %s", from)
		}
		files["routes.yaml"] = strings.Replace(files["routes.yaml"], from, strings.Replace(from, "name: shop", "name: carts", 1), 1)
		res := run(t, p, bundle(files), Request{})
		wantClean(t, "run", res.Diagnostics)
		return res
	}
	set := carts("bool")
	res, want := revision(set, fromRoute), revision(set, written).Validated.Revision
	if got := res.Validated.Revision; got.Digest != want.Digest || !bytes.Equal(got.Content, want.Content) {
		t.Errorf("Revision %s of\n%s\nwant %s of\n%s", got.Digest, got.Content, want.Digest, want.Content)
	}
	other := revision(carts("int32"), fromRoute)
	schemaOf := func(res *Result) string {
		text, err := json.Marshal(toolConfig(t, res).Tools[1].InputSchema)
		if err != nil {
			t.Fatal(err)
		}
		return string(text)
	}
	if got := schemaOf(other); !strings.Contains(got, `"quantity":{"maximum":2147483647,"minimum":-2147483648,"type":"integer"}`) || got == schemaOf(res) {
		t.Errorf("the schema for another version of the API is %s", got)
	}
	again, err := p.FromCanonical(t.Context(), CanonicalRequest{Content: want.Content, Digest: want.Digest, Name: "content.json", Pinned: contentsOf(set)})
	if err != nil {
		t.Fatal(err)
	}
	wantClean(t, "re-entry", again.Diagnostics)
	if again.Validated == nil || again.Validated.Revision.Digest != want.Digest {
		t.Error("the content enters again as another Revision")
	}
}

// TestOperationToolSchemasInCanonicalForm: the schema that a tool takes from the
// expressions of a fixed GraphQL operation stands in the Revision, as if the tool had
// written it out, and the content enters again as the same Revision.
func TestOperationToolSchemasInCanonicalForm(t *testing.T) {
	const written = `inputSchema: {type: object, additionalProperties: false, required: [cart, dry, sku], properties: {cart: {type: string}, dry: {type: boolean}, sku: {type: [string, integer]}}}`
	p := newPipeline(t, Options{})
	revision := func(schema string) *Result {
		t.Helper()
		files := toolFiles(ordersSchema, schema)
		files["products.yaml"] = strings.Replace(upstreamDoc("products"), "protocol: http", "protocol: graphql", 1)
		files["routes.yaml"] = strings.Replace(files["routes.yaml"], "path: {template: \"/carts/{cart}\"}, methods: [PUT]}\n  upstreams: [{name: shop}]\n",
			`path: {template: "/carts/{cart}"}, methods: [PUT]}
  upstreams: [{name: products}]
  graphql:
    operation:
      document: 'mutation ($cart: ID!, $sku: ID!, $dry: Boolean) { put(cart: $cart, sku: $sku, dry: $dry) { id } }'
      variables: {cart: request.pathParams.cart, sku: request.body.sku, dry: bool(request.query.dry)}
`, 1)
		res := run(t, p, bundle(files), Request{})
		wantClean(t, "run", res.Diagnostics)
		return res
	}
	want := revision(written).Validated.Revision
	if got := revision(fromRoute).Validated.Revision; got.Digest != want.Digest || !bytes.Equal(got.Content, want.Content) {
		t.Errorf("Revision %s of\n%s\nwant %s of\n%s", got.Digest, got.Content, want.Digest, want.Content)
	}
	again, err := p.FromCanonical(t.Context(), CanonicalRequest{Content: want.Content, Digest: want.Digest, Name: "content.json"})
	if err != nil {
		t.Fatal(err)
	}
	wantClean(t, "re-entry", again.Diagnostics)
	if again.Validated == nil || again.Validated.Revision.Digest != want.Digest {
		t.Error("the content enters again as another Revision")
	}
}

// TestToolSchemaSources: the schema of a tool changes with the path and the body
// schema of its Route and with nothing else, so a Revision that leaves both as
// they are leaves a client's tools as they are.
func TestToolSchemaSources(t *testing.T) {
	p := newPipeline(t, Options{})
	schemas := func(edit func(files map[string]string)) [2]string {
		files := toolFiles(fromRoute, fromRoute)
		edit(files)
		var out [2]string
		for i, tool := range toolConfig(t, run(t, p, bundle(files), Request{})).Tools {
			b, err := json.Marshal(tool.InputSchema)
			if err != nil {
				t.Fatal(err)
			}
			out[i] = string(b)
		}
		return out
	}
	replace := func(file, old, with string) func(map[string]string) {
		return func(files map[string]string) {
			if !strings.Contains(files[file], old) {
				t.Fatalf("%s lacks %s", file, old)
			}
			files[file] = strings.Replace(files[file], old, with, 1)
		}
	}
	base := schemas(func(map[string]string) {})
	for _, tc := range []struct {
		name          string
		edit          func(map[string]string)
		orders, carts bool
	}{
		{"a member of the body schema", replace("body.yaml", "sku: {type: string}", "sku: {type: string, maxLength: 20}"), true, false},
		{"a capture of the path", replace("routes.yaml", "{cart}", "{cartId}"), false, true},
		{"the Route's upstreams", replace("routes.yaml", "upstreams: [{name: shop}]", "upstreams: [{name: shop, weight: 3}]"), false, false},
		{"the tool's description", replace("tools.yaml", "A tool.", "Another text."), false, false},
		{"another Route", func(files map[string]string) { files["more.yaml"] = routeDoc("more", "shop", "") }, false, false},
	} {
		got := schemas(tc.edit)
		if orders, carts := got[0] != base[0], got[1] != base[1]; orders != tc.orders || carts != tc.carts {
			t.Errorf("%s: the schema of orders changed: %t, of carts: %t; want %t and %t", tc.name, orders, carts, tc.orders, tc.carts)
		}
	}
}

// TestToolSchemasPastSourceLimit: the schemas of the tools of one Route count
// toward the limit of the canonical form as often as they stand in it, and the
// run finds that before it builds them.
func TestToolSchemasPastSourceLimit(t *testing.T) {
	files := toolFiles(fromRoute, fromRoute)
	files["body.yaml"] = policyDoc("order-body", "validation.json-schema", "  config:\n    schema: {type: object, description: "+strings.Repeat("d", 1000)+"}\n")
	var tools strings.Builder
	for i := range 40 {
		fmt.Fprintf(&tools, "      - {name: tool-%02d, route: orders, description: A tool., inputSchemaFrom: openapi}\n", i)
	}
	files["tools.yaml"] = policyDoc("tools", "ai.mcp", "  config:\n    serverName: shop\n    tools:\n"+tools.String())
	wantClean(t, "the default limit", run(t, newPipeline(t, Options{}), bundle(files), Request{}).Diagnostics)
	res := run(t, newPipeline(t, Options{Limits: loader.Limits{MaxSourceBytes: 16 << 10}}), bundle(files), Request{})
	if res.Validated != nil || len(res.Diagnostics) != 1 {
		t.Fatalf("Validated %v, findings %q; want one RZ-CFG-001", res.Validated, texts(res.Diagnostics))
	}
	d := res.Diagnostics[0]
	if d.Code != CodeLimit || d.Path.String() != "spec.config.tools[name=tool-14].inputSchemaFrom" || !strings.Contains(d.Message, "passes the limit of 16384 bytes of the canonical form") {
		t.Errorf("finding %s, want RZ-CFG-001 at the tool whose schema passes 16384 bytes", d.AppendText(nil))
	}
}

// TestToolSchemasFault: a schema for a Policy or a tool that the Bundle does not
// hold is a fault of the release and never a Revision without it.
func TestToolSchemasFault(t *testing.T) {
	p := newPipeline(t, Options{})
	res := run(t, p, bundle(toolFiles(ordersSchema, cartsSchema)), Request{})
	b := res.Validated.Bundle
	schema := func() *tree.Node { return &tree.Node{Kind: tree.KindMap} }
	for _, tc := range []struct {
		name string
		s    validate.ToolSchema
		want string
	}{
		{"no such Policy", validate.ToolSchema{Policy: "missing", Tool: "orders", Schema: schema()}, `Policy "missing"`},
		{"a Policy without tools", validate.ToolSchema{Policy: "order-body", Tool: "orders", Schema: schema()}, "no tools"},
		{"no such tool", validate.ToolSchema{Policy: "tools", Tool: "missing", Schema: schema()}, `no tool "missing"`},
		{"a tool with a schema of its own", validate.ToolSchema{Policy: "tools", Tool: "orders", Schema: schema()}, `no tool "orders"`},
	} {
		if _, err := p.withToolSchemas(b, []validate.ToolSchema{tc.s}, res.Files); err == nil || !strings.Contains(err.Error(), tc.want) {
			t.Errorf("%s: %v, want an error with %s", tc.name, err, tc.want)
		}
	}
	if got, err := p.withToolSchemas(b, nil, res.Files); err != nil || got != b {
		t.Errorf("without schemas: %v, %v; want the Bundle itself", got, err)
	}
}
