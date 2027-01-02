// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package export

import (
	"bytes"
	"slices"
	"strings"
	"testing"

	"github.com/ravindu-rev/ruralz/internal/config/diag"
	"github.com/ravindu-rev/ruralz/internal/config/hub"
	"github.com/ravindu-rev/ruralz/internal/config/profile"
	"github.com/ravindu-rev/ruralz/internal/config/tree"
	"github.com/ravindu-rev/ruralz/pkg/config/v1alpha1"
)

// opKey is the comparable part of an Operation.
type opKey struct {
	route, method, path, params, id string
	body                            bool
}

// keysOf returns the comparable parts of ops.
func keysOf(ops []Operation) []opKey {
	out := make([]opKey, 0, len(ops))
	for _, op := range ops {
		names := make([]string, 0, len(op.Params))
		for _, p := range op.Params {
			names = append(names, p.Name)
		}
		out = append(out, opKey{op.Route, op.Method, op.Path, strings.Join(names, ","), op.OperationID, op.Body != nil})
	}
	return out
}

// TestOperationsQualify: a Route whose match sets no grpc, graphql or
// topic, whose path is exact or template, which no ai.mcp Policy answers and
// which has Upstreams that speak http, a redirect or a composition exports its
// path; every other Route is a Skip naming why.
func TestOperationsQualify(t *testing.T) {
	get := "    methods: [GET]\n"
	tests := []struct {
		name    string
		gateway string // what the Gateway has beside its listeners
		docs    []string
		want    []opKey
		skip    string // "<route>: <reason>" of the Route skipped; "" for none
	}{
		{
			name: "a template Route exports its template",
			docs: []string{upstreamYAML("orders", "http"), routeYAML("orders", "    path: {template: \"/v1/orders/{orderId}/items/{itemId}\"}\n"+get, toUpstream("orders"))},
			want: []opKey{{"orders", "GET", "/v1/orders/{orderId}/items/{itemId}", "orderId,itemId", "orders", false}},
		},
		{
			name: "an exact Route exports its path",
			docs: []string{upstreamYAML("orders", "http"), routeYAML("orders", "    path: {exact: /v1/orders}\n"+get, toUpstream("orders"))},
			want: []opKey{{"orders", "GET", "/v1/orders", "", "orders", false}},
		},
		{
			name: "a composition Route to http Upstreams exports its path",
			docs: []string{upstreamYAML("orders", "http"), upstreamYAML("stock", "http"), routeYAML("summary", "    path: {template: \"/v1/orders/{id}\"}\n"+get, `  composition:
    mode: aggregate
    steps:
      - {name: order, upstream: orders, path: /orders, group: order}
      - {name: stock, upstream: stock, path: /stock, group: stock}
`)},
			want: []opKey{{"summary", "GET", "/v1/orders/{id}", "id", "summary", false}},
		},
		{
			name: "a redirect exports its path",
			docs: []string{routeYAML("old", "    path: {exact: /old}\n"+get, "  redirect: {path: /new}\n")},
			want: []opKey{{"old", "GET", "/old", "", "old", false}},
		},
		{
			name: "match.grpc has no operation",
			docs: []string{upstreamYAML("cart", "grpc"), routeYAML("cart", "    grpc: {service: shop.cart.v1.CartService}\n", toUpstream("cart"))},
			skip: "cart: match.grpc has no OpenAPI operation",
		},
		{
			name: "match.graphql has no operation",
			docs: []string{upstreamYAML("orders", "http"), routeYAML("orders", "    path: {exact: /graphql}\n    graphql: {operationType: query}\n", toUpstream("orders"))},
			skip: "orders: match.graphql has no OpenAPI operation",
		},
		{
			name:    "match.topic has no operation",
			gateway: "  eventSources:\n    - {name: shop, upstream: broker, topics: [orders.created], group: billing}\n",
			docs: []string{
				upstreamYAML("broker", "kafka"), upstreamYAML("orders", "http"),
				routeYAML("orders", "    topic: orders.created\n", "  eventSources: [shop]\n"+toUpstream("orders")),
			},
			skip: "orders: match.topic has no OpenAPI operation",
		},
		{
			name: "a prefix path has no OpenAPI path",
			docs: []string{upstreamYAML("orders", "http"), routeYAML("orders", "    path: {prefix: /v1}\n", toUpstream("orders"))},
			skip: "orders: a prefix path has no OpenAPI path",
		},
		{
			name: "a regex path has no OpenAPI path",
			docs: []string{upstreamYAML("orders", "http"), routeYAML("orders", "    path: {regex: \"/v1/[a-z]+\"}\n", toUpstream("orders"))},
			skip: "orders: a regex path has no OpenAPI path",
		},
		{
			name: "a Route without a path has none",
			docs: []string{upstreamYAML("orders", "http"), routeYAML("orders", get, toUpstream("orders"))},
			skip: "orders: a Route without a path has no OpenAPI path",
		},
		{
			name: "an exact path holding a brace has none",
			docs: []string{upstreamYAML("orders", "http"), routeYAML("orders", "    path: {exact: \"/v1/{orders}\"}\n", toUpstream("orders"))},
			skip: "orders: an exact path holding { or } has no OpenAPI path",
		},
		{
			name: "a Route that publishes to a message broker exports its path",
			docs: []string{
				upstreamYAML("orders", "kafka") + "  messaging: {topic: orders}\n", routeYAML("orders", "    path: {template: \"/v1/orders/{id}/events\"}\n    methods: [POST]\n", toUpstream("orders")),
				upstreamYAML("jobs", "nats") + "  messaging: {topic: jobs}\n", routeYAML("jobs", "    path: {exact: /v1/jobs}\n    methods: [POST]\n", toUpstream("jobs")),
				upstreamYAML("lamps", "mqtt") + "  messaging: {topic: lamps}\n", routeYAML("lamps", "    path: {exact: /v1/lamps}\n    methods: [PUT]\n", toUpstream("lamps")),
			},
			want: []opKey{
				{"jobs", "POST", "/v1/jobs", "", "jobs", false},
				{"lamps", "PUT", "/v1/lamps", "", "lamps", false},
				{"orders", "POST", "/v1/orders/{id}/events", "id", "orders", false},
			},
		},
		{
			name: "an Upstream of another protocol",
			docs: []string{upstreamYAML("feed", "websocket"), routeYAML("feed", "    path: {exact: /feed}\n", toUpstream("feed"))},
			skip: `feed: Upstream "feed" speaks websocket, not http`,
		},
		{
			name: "what its Upstream speaks before what its path lacks",
			docs: []string{upstreamYAML("feed", "websocket"), routeYAML("feed", "    path: {prefix: /feeds}\n", toUpstream("feed"))},
			skip: `feed: Upstream "feed" speaks websocket, not http`,
		},
		{
			name: "an ai Upstream, whose paths and bodies are those of an API of models",
			docs: []string{aiUpstreamYAML("writer"), routeYAML("chat", "    path: {exact: /v1/chat/completions}\n    methods: [POST]\n", toUpstream("writer"))},
			skip: `chat: Upstream "writer" speaks ai, not http`,
		},
		{
			name: "a composition with a step to an ai Upstream exports its path",
			docs: []string{upstreamYAML("orders", "http"), aiUpstreamYAML("writer"), routeYAML("summary", "    path: {template: \"/v1/orders/{id}/summary\"}\n"+get, `  composition:
    mode: sequential
    steps:
      - {name: order, upstream: orders, path: /orders}
      - {name: text, upstream: writer, path: /v1/chat/completions, method: POST}
`)},
			want: []opKey{{"summary", "GET", "/v1/orders/{id}/summary", "id", "summary", false}},
		},
		{
			name: "an MCP Server has no operation, its tool's Route has",
			docs: []string{
				upstreamYAML("orders", "http"), routeYAML("orders", "    hosts: [api.shop.example]\n    path: {exact: /v1/orders}\n"+get, toUpstream("orders")),
				policyYAML("tools", "ai.mcp", `  config:
    serverName: shop
    tools:
      - {name: list_orders, route: orders, description: List the orders., inputSchemaFrom: openapi}
`),
				routeYAML("mcp", "    hosts: [api.shop.example]\n    path: {exact: /mcp}\n", "  policies:\n    - name: tools\n"),
			},
			want: []opKey{{"orders", "GET", "/v1/orders", "", "orders", false}},
			skip: `mcp: ai.mcp Policy "tools" answers MCP messages, which have no OpenAPI operation`,
		},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			v := validated(t, bundleOf(gatewayYAML(tc.gateway), tc.docs...))
			ops, skips := operationsOf(t, v)
			if got := keysOf(ops); !slices.Equal(got, tc.want) {
				t.Errorf("Operations() = %+v, want %+v", got, tc.want)
			}
			var reasons []string
			for _, s := range skips {
				reasons = append(reasons, s.Route+": "+s.Reason)
			}
			var want []string
			if tc.skip != "" {
				want = []string{tc.skip}
			}
			if !slices.Equal(reasons, want) {
				t.Errorf("skips = %q, want %q", reasons, want)
			}
		})
	}
}

// TestOperationsMethods: a Route without methods exports the eight
// OpenAPI methods in document order; a method OpenAPI does not describe,
// such as PURGE or the lower-case get, is a Skip of that method alone;
// and a Route exporting one method keeps its name as operationId.
func TestOperationsMethods(t *testing.T) {
	tests := []struct {
		name    string
		methods string
		want    []opKey
		skips   []string
	}{
		{
			name: "a Route without methods gets all eight",
			want: []opKey{
				{"api", "GET", "/api", "", "api-get", false},
				{"api", "PUT", "/api", "", "api-put", false},
				{"api", "POST", "/api", "", "api-post", false},
				{"api", "DELETE", "/api", "", "api-delete", false},
				{"api", "OPTIONS", "/api", "", "api-options", false},
				{"api", "HEAD", "/api", "", "api-head", false},
				{"api", "PATCH", "/api", "", "api-patch", false},
				{"api", "TRACE", "/api", "", "api-trace", false},
			},
		},
		{
			name:    "methods in OpenAPI order whatever the authored order",
			methods: "    methods: [PATCH, GET, DELETE]\n",
			want: []opKey{
				{"api", "GET", "/api", "", "api-get", false},
				{"api", "DELETE", "/api", "", "api-delete", false},
				{"api", "PATCH", "/api", "", "api-patch", false},
			},
		},
		{
			name:    "a method OpenAPI does not describe is skipped",
			methods: "    methods: [GET, PURGE, get]\n",
			want:    []opKey{{"api", "GET", "/api", "", "api", false}},
			skips:   []string{"api: method PURGE has no OpenAPI operation", "api: method get has no OpenAPI operation"},
		},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			v := validated(t, bundleOf(gatewayYAML(""), upstreamYAML("api", "http"),
				routeYAML("api", "    path: {exact: /api}\n"+tc.methods, toUpstream("api"))))
			ops, skips := operationsOf(t, v)
			if got := keysOf(ops); !slices.Equal(got, tc.want) {
				t.Errorf("Operations() = %+v, want %+v", got, tc.want)
			}
			var got []string
			for _, s := range skips {
				got = append(got, s.Route+": "+s.Reason)
			}
			if !slices.Equal(got, tc.skips) {
				t.Errorf("skips = %q, want %q", got, tc.skips)
			}
		})
	}
}

// TestOperationsCollisions: a path and method an earlier Route exported
// is a Skip of the later Route's method; a template of the hierarchy of
// a path an earlier Route exported takes that path and its capture
// names, so the document holds one path per hierarchy.
func TestOperationsCollisions(t *testing.T) {
	v := validated(t, bundleOf(gatewayYAML(""), upstreamYAML("api", "http"),
		routeYAML("a-orders", "    hosts: [a.example]\n    path: {template: \"/v1/orders/{id}\"}\n    methods: [GET]\n", toUpstream("api")),
		routeYAML("b-orders", "    hosts: [b.example]\n    path: {template: \"/v1/orders/{orderId}\"}\n    methods: [GET, POST]\n", toUpstream("api")),
		routeYAML("c-orders", "    hosts: [c.example]\n    path: {template: \"/v1/orders/{orderId}\"}\n    methods: [POST]\n", toUpstream("api")),
	))
	ops, skips := operationsOf(t, v)
	want := []opKey{
		{"a-orders", "GET", "/v1/orders/{id}", "id", "a-orders", false},
		{"b-orders", "POST", "/v1/orders/{id}", "id", "b-orders", false},
	}
	if got := keysOf(ops); !slices.Equal(got, want) {
		t.Errorf("Operations() = %+v, want %+v", got, want)
	}
	var got []string
	for _, s := range skips {
		got = append(got, s.Route+": "+s.Reason)
	}
	wantSkips := []string{
		`b-orders: GET /v1/orders/{orderId} is already exported by Route "a-orders"`,
		`c-orders: POST /v1/orders/{orderId} is already exported by Route "b-orders"`,
	}
	if !slices.Equal(got, wantSkips) {
		t.Errorf("skips = %q, want %q", got, wantSkips)
	}
}

// TestOperationIDs: the Route name for a Route that exports one method,
// "<route>-<method>" for one that exports several, and "-2" after an
// operationId an earlier operation took.
func TestOperationIDs(t *testing.T) {
	v := validated(t, bundleOf(gatewayYAML(""), upstreamYAML("api", "http"),
		routeYAML("a", "    path: {exact: /a}\n    methods: [GET, POST]\n", toUpstream("api")),
		routeYAML("a-get", "    path: {exact: /b}\n    methods: [GET]\n", toUpstream("api")),
		routeYAML("c", "    path: {exact: /c}\n    methods: [GET, PURGE]\n", toUpstream("api")),
	))
	ops, _ := operationsOf(t, v)
	var ids []string
	for _, op := range ops {
		ids = append(ids, op.OperationID)
	}
	if want := []string{"a-get", "a-post", "a-get-2", "c"}; !slices.Equal(ids, want) {
		t.Errorf("operationIds = %q, want %q", ids, want)
	}
}

// bodyBundle returns a Bundle whose Route orders attaches the
// validation.json-schema Policies named in attach and runs whose schemas
// are first and second.
func bodyBundle(attach string) map[string]string {
	return bundleOf(gatewayYAML(""), upstreamYAML("orders", "http"),
		policyYAML("first", "validation.json-schema", `  slot: first
  config:
    schema:
      type: object
      required: [sku]
      properties:
        sku: {type: string, maxLength: 64}
        quantity: {type: integer, minimum: 1, maximum: 1e3}
`),
		policyYAML("second", "validation.json-schema", `  slot: second
  config:
    schema: {type: array}
`),
		routeYAML("orders", "    path: {exact: /v1/orders}\n    methods: [POST]\n", toUpstream("orders")+attach),
	)
}

// encodeJSON returns n written as JSON by internal/config/profile.
func encodeJSON(t *testing.T, n *tree.Node) string {
	t.Helper()
	var buf bytes.Buffer
	if err := profile.EncodeJSON(&buf, n, profile.EncodeOptions{Verbatim: true}); err != nil {
		t.Fatal(err)
	}
	return buf.String()
}

// TestOperationsBody: the body schema is the config.schema of the first
// validation.json-schema Policy of the Route's effective client chain in
// execution order, as stage G normalized it: numbers exact, members
// sorted; a Route without one has none.
func TestOperationsBody(t *testing.T) {
	tests := []struct {
		name   string
		attach string
		want   string // the JSON of the body schema; "" for none
	}{
		{name: "no validation Policy", want: ""},
		{
			name:   "the Route's validation Policy",
			attach: "  policies:\n    - name: first\n",
			want: `{
  "properties": {
    "quantity": {
      "maximum": 1e3,
      "minimum": 1,
      "type": "integer"
    },
    "sku": {
      "maxLength": 64,
      "type": "string"
    }
  },
  "required": [
    "sku"
  ],
  "type": "object"
}
`,
		},
		{
			name:   "the first of two in execution order",
			attach: "  policies:\n    - name: second\n    - name: first\n",
			want:   "{\n  \"type\": \"array\"\n}\n",
		},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			v := validated(t, bodyBundle(tc.attach))
			ops, skips := operationsOf(t, v)
			if len(ops) != 1 || len(skips) != 0 {
				t.Fatalf("Operations() = %+v, %+v; want one operation", ops, skips)
			}
			got := ""
			if ops[0].Body != nil {
				got = encodeJSON(t, ops[0].Body)
			}
			if got != tc.want {
				t.Errorf("body = %s, want %s", got, tc.want)
			}
		})
	}
}

// TestOperationsShopBundle: of the example Bundle's Routes, the template
// Route reaching http Upstreams through composition exports its GET; the
// gRPC Route and the Route to the ai Upstream are skipped.
func TestOperationsShopBundle(t *testing.T) {
	v := validatedDir(t, examplesDir+"/shop-bundle")
	ops, skips := operationsOf(t, v)
	want := []opKey{{"orders-summary", "GET", "/v1/orders/{orderId}/summary", "orderId", "orders-summary", false}}
	if got := keysOf(ops); !slices.Equal(got, want) {
		t.Errorf("Operations() = %+v, want %+v", got, want)
	}
	var got []string
	for _, s := range skips {
		got = append(got, s.Route+": "+s.Reason)
	}
	wantSkips := []string{"cart-grpc: match.grpc has no OpenAPI operation", `support-chat: Upstream "llm" speaks ai, not http`}
	if !slices.Equal(got, wantSkips) {
		t.Errorf("skips = %q, want %q", got, wantSkips)
	}
}

// TestOperationsOfTools: the input schema that inputSchemaFrom gives the tools
// of an ai.mcp Policy asks for what the operation of the tool's Route takes: its
// path parameters and the members of its body schema.
func TestOperationsOfTools(t *testing.T) {
	v := validatedDir(t, examplesDir+"/mcp-server-bundle")
	ops, _ := operationsOf(t, v)
	r, ok := v.Bundle.Get(hub.ID{Kind: v1alpha1.KindPolicy, Name: "shop-tools"})
	if !ok {
		t.Fatal("the example Bundle has no Policy shop-tools")
	}
	tools, ok := r.Tree.At(diag.Path{diag.Field("spec"), diag.Field("config"), diag.Field("tools")})
	if !ok || len(tools.Items) != 2 {
		t.Fatalf("the Policy shop-tools has the tools %+v, want two", tools)
	}
	schemas := map[string]*tree.Node{}
	for _, tool := range tools.Items {
		name, _ := tool.Get("route")
		schemas[name.Text], _ = tool.Get("inputSchema")
	}
	for _, op := range ops {
		schema, ok := schemas[op.Route]
		if !ok {
			continue // A Route that is no tool, such as that of the metadata.
		}
		delete(schemas, op.Route)
		want := op.Body
		if want == nil {
			want = &tree.Node{Kind: tree.KindMap}
			var properties, required tree.Node
			properties.Kind, required.Kind = tree.KindMap, tree.KindList
			for _, p := range op.Params {
				property := &tree.Node{Kind: tree.KindMap}
				property.Set("type", tree.Pos{}, &tree.Node{Kind: tree.KindString, Text: "string"})
				properties.Set(p.Name, tree.Pos{}, property)
				required.Items = append(required.Items, &tree.Node{Kind: tree.KindString, Text: p.Name})
			}
			want.Set("properties", tree.Pos{}, &properties)
			want.Set("required", tree.Pos{}, &required)
			want.Set("type", tree.Pos{}, &tree.Node{Kind: tree.KindString, Text: "object"})
		}
		if got, want := encodeJSON(t, schema), encodeJSON(t, want); got != want {
			t.Errorf("the tool of %s takes %s, its operation %s", op.Route, got, want)
		}
	}
	for route := range schemas {
		t.Errorf("the Route %s of a tool has no operation", route)
	}
}

// TestOperationsOfAGraph: a Route with a supergraph sends to the Upstreams of its
// subgraphs, which speak graphql, so it has no operation, whatever its match says,
// unless it has a fixed GraphQL operation, whose clients speak HTTP.
func TestOperationsOfAGraph(t *testing.T) {
	ops, skips := operationsOf(t, validatedDir(t, examplesDir+"/graphql-bundle"))
	if want := []opKey{{"product-rest", "GET", "/v1/products/{productId}", "productId", "product-rest", false}}; !slices.Equal(keysOf(ops), want) {
		t.Errorf("Operations() = %+v, want %+v", keysOf(ops), want)
	}
	if want := []Skip{{Route: "shop-graph", Reason: `Upstream "products" speaks graphql, not http`}}; !slices.Equal(skips, want) {
		t.Errorf("skips = %+v, want %+v", skips, want)
	}
}

// TestOperationsNoBundle: a call without a validated Bundle has no
// operation and no Skip.
func TestOperationsNoBundle(t *testing.T) {
	if api, err := Operations(t.Context(), nil, nil); err != nil || api.Operations != nil || api.Skips != nil {
		t.Errorf("Operations() of no Bundle = %+v, %v; want nothing", api, err)
	}
}

// TestHelpers covers the path and method helpers: shapes erase capture
// names, captures list them in order, a method outside the eight ranks
// last, and a method that is no token is quoted in messages.
func TestHelpers(t *testing.T) {
	if got := shapeOf("/v1/{a}/x/{b}/"); got != "/v1/{}/x/{}/" {
		t.Errorf("shapeOf = %q", got)
	}
	if got := shapeOf("/v1/{a}/{b}:cancel"); got != "/v1/{}/{}:cancel" {
		t.Errorf("shapeOf of a path with a verb = %q", got)
	}
	if got := captures("/v1/{a}/x/{b}"); !slices.Equal(got, []string{"a", "b"}) {
		t.Errorf("captures = %q", got)
	}
	if got := captures("/v1/x:cancel/{a}/{b}:cancel"); !slices.Equal(got, []string{"a", "b"}) {
		t.Errorf("captures of a path with a verb = %q", got)
	}
	if got := captures("/v1/{}/x"); got != nil {
		t.Errorf("captures of an empty brace pair = %q, want none", got)
	}
	if methodRank("TRACE") != 7 || methodRank("PURGE") != 8 {
		t.Errorf("methodRank(TRACE, PURGE) = %d, %d; want 7, 8", methodRank("TRACE"), methodRank("PURGE"))
	}
	for in, want := range map[string]string{"PURGE": "PURGE", "a b": `"a b"`, "": `""`} {
		if got := quoteMethod(in); got != want {
			t.Errorf("quoteMethod(%q) = %s, want %s", in, got, want)
		}
	}
	ids := map[string]int{}
	if got := []string{unique(ids, "x"), unique(ids, "x-3"), unique(ids, "x"), unique(ids, "x"), unique(ids, "x-2")}; !slices.Equal(got, []string{"x", "x-3", "x-2", "x-4", "x-2-2"}) {
		t.Errorf("unique = %q", got)
	}
}
