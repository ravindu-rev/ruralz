// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package export

import (
	"slices"
	"strings"
	"testing"

	"github.com/ravindu-rev/ruralz/internal/config/tree"
)

// orderBundle returns a Bundle with the validation.json-schema Policy order, whose schema is
// schema, a Route of two methods and another Route that attach it, and docs.
func orderBundle(schema string, docs ...string) map[string]string {
	const attach = "  policies:\n    - name: order\n"
	return bundleOf(gatewayYAML(""), append(docs, upstreamYAML("orders", "http"), policyYAML("order", "validation.json-schema", "  config:\n    schema: "+schema+"\n"),
		routeYAML("orders", "    path: {exact: /v1/orders}\n    methods: [PUT, POST]\n", attach+toUpstream("orders")),
		routeYAML("offers", "    path: {exact: /v1/offers}\n    methods: [POST]\n", attach+toUpstream("orders")))...)
}

// TestBodySchemasWithReferences: a body schema that refers to parts of itself stands once in
// the document, under the name of its Policy, and its references lead there. One that names
// itself or a part of it keeps its references and has an $id, since it is a document of its
// own then. Any other schema stands where a request has its body.
func TestBodySchemasWithReferences(t *testing.T) {
	const ref = `{"$ref":"#/components/schemas/order"}`
	for _, tc := range []struct {
		name, schema string
		// body is what each operation has, and own what stands under the name of the
		// Policy, "" for nothing.
		body, own string
	}{
		{"no reference", `{type: object, properties: {sku: {type: string}}}`, `{"properties":{"sku":{"type":"string"}},"type":"object"}`, ""},
		{
			"a definition that refers to itself", `{type: array, items: {$ref: "#/$defs/line"}, $defs: {line: {properties: {parts: {items: {$ref: "#/$defs/line"}}}}}}`, ref,
			`{"$defs":{"line":{"properties":{"parts":{"items":{"$ref":"#/components/schemas/order/$defs/line"}}}}},"items":{"$ref":"#/components/schemas/order/$defs/line"},"type":"array"}`,
		},
		{
			"the schema as a whole", `{type: object, properties: {next: {anyOf: [{$ref: "#"}, {type: "null"}]}, twin: {$dynamicRef: "#"}}}`, ref,
			`{"properties":{"next":{"anyOf":[{"$ref":"#/components/schemas/order"},{"type":"null"}]},"twin":{"$dynamicRef":"#/components/schemas/order"}},"type":"object"}`,
		},
		{
			"values that look like references", `{type: object, default: {$ref: "#/a"}, examples: [{$ref: "#/a"}], properties: {a: {const: {$ref: "#/a", $id: b}}, b: {enum: [{$ref: "#/a"}]}}}`,
			`{"default":{"$ref":"#/a"},"examples":[{"$ref":"#/a"}],"properties":{"a":{"const":{"$id":"b","$ref":"#/a"}},"b":{"enum":[{"$ref":"#/a"}]}},"type":"object"}`, "",
		},
		{
			"properties that are named like keywords", `{type: object, properties: {$ref: {type: string}, $id: {type: string}, default: {$ref: "#/properties/$ref"}}, dependentSchemas: {const: {$ref: "#/properties/$id"}}}`, ref,
			`{"dependentSchemas":{"const":{"$ref":"#/components/schemas/order/properties/$id"}},"properties":{"$id":{"type":"string"},"$ref":{"type":"string"},` +
				`"default":{"$ref":"#/components/schemas/order/properties/$ref"}},"type":"object"}`,
		},
		{
			"a part with a name", `{type: array, items: {$ref: "#line"}, $defs: {line: {$anchor: line, properties: {of: {$ref: "#/$defs/line"}}}}}`, ref,
			`{"$defs":{"line":{"$anchor":"line","properties":{"of":{"$ref":"#/$defs/line"}}}},"$id":"order","items":{"$ref":"#line"},"type":"array"}`,
		},
		{
			"a part that extends the whole", `{$dynamicAnchor: node, type: object, properties: {children: {type: array, items: {$dynamicRef: "#node"}}}}`, ref,
			`{"$dynamicAnchor":"node","$id":"order","properties":{"children":{"items":{"$dynamicRef":"#node"},"type":"array"}},"type":"object"}`,
		},
		{
			"an $id", `{$id: "https://shop.example/order", type: object, properties: {of: {$ref: "#/$defs/line"}}, $defs: {line: {$id: line, type: string}}}`, ref,
			`{"$defs":{"line":{"$id":"line","type":"string"}},"$id":"https://shop.example/order","properties":{"of":{"$ref":"#/$defs/line"}},"type":"object"}`,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			api := apiOf(t, validated(t, orderBundle(tc.schema)))
			var bodies []string
			for _, op := range api.Operations {
				bodies = append(bodies, op.OperationID+" "+compact(t, op.Body))
			}
			if want := []string{"offers " + tc.body, "orders-put " + tc.body, "orders-post " + tc.body}; !slices.Equal(bodies, want) {
				t.Errorf("the bodies are %q, want %q", bodies, want)
			}
			own := ""
			if n := api.Types["order"]; n != nil {
				own = compact(t, n)
			}
			if own != tc.own || len(api.Types) > 1 {
				t.Errorf("the type order is %s, want %s, among %d", own, tc.own, len(api.Types))
			}
		})
	}
}

// TestReferencesOfOpenAPI: each reference in a document leads to a place in it, for the
// schemas of Policies and for the types of gRPC messages, also for a message that has the
// name of a Policy.
func TestReferencesOfOpenAPI(t *testing.T) {
	set := compile(t, `message order { order next = 1; kind of = 2; } enum kind { NEW = 0; } service S {
		rpc Do(order) returns (order) { option (google.api.http) = {post: "/v1/messages" body: "*"}; } }`)
	files := orderBundle(`{type: object, properties: {lines: {items: {$ref: "#/$defs/a line~1"}}}, $defs: {"a line/": {type: object}, "a line~1": {$ref: "#/$defs/a%20line~1"}}}`,
		grpcYAML("messages", set), routeYAML("messages", "    path: {exact: /v1/messages}\n    methods: [POST]\n", toUpstream("messages")))
	files["protos/messages.binpb"] = set
	v := validated(t, files)
	api := apiOf(t, v)
	if api.Types["order"] == nil || api.Types["order-2"] == nil || api.Types["kind-2"] == nil || len(api.Types) != 3 {
		t.Errorf("the types are %v, want order of the Policy, and order-2 and kind-2 of the messages", api.Types)
	}
	doc, seen := OpenAPI(v, api), 0
	references(doc, func(ref *tree.Node) {
		seen++
		n, ok := doc, strings.HasPrefix(ref.Text, "#/")
		for _, name := range strings.Split(strings.TrimPrefix(ref.Text, "#/"), "/") {
			if ok {
				n, ok = n.Get(strings.NewReplacer("%20", " ", "~1", "/", "~0", "~").Replace(name))
			}
		}
		if !ok {
			t.Errorf("nothing is at %s", ref.Text)
		}
	})
	if seen != 8 {
		t.Errorf("the document has %d references, want 8:\n%s", seen, encodeYAML(t, doc))
	}
}
