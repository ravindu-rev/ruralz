// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package export

import (
	"encoding/json"
	"errors"
	"maps"
	"net/http"
	"slices"
	"strings"
	"testing"

	"github.com/ravindu-rev/ruralz/internal/config/diag"
	"github.com/ravindu-rev/ruralz/internal/config/hub"
	"github.com/ravindu-rev/ruralz/internal/config/tree"
	"github.com/ravindu-rev/ruralz/internal/expr"
	"github.com/ravindu-rev/ruralz/pkg/config/v1alpha1"
)

// fixedYAML returns the Route name on match to the graphql Upstream shop with the fixed
// operation document, whose variables have the expressions variables, and the spec members
// of tail.
func fixedYAML(name, match, document string, variables map[string]string, tail string) string {
	out := toUpstream("shop") + "  graphql:\n    operation:\n      document: '" + document + "'\n"
	if len(variables) > 0 {
		out += "      variables:\n"
	}
	for _, variable := range slices.Sorted(maps.Keys(variables)) {
		text, _ := json.Marshal(variables[variable])
		out += "        " + variable + ": " + string(text) + "\n"
	}
	return routeYAML(name, match, out+tail)
}

// compact returns the JSON text of a schema on one line.
func compact(t *testing.T, n *tree.Node) string {
	t.Helper()
	b, err := json.Marshal(n.JSONValue())
	if err != nil {
		t.Fatal(err)
	}
	return string(b)
}

// describe returns what an operation takes: its method and path, then each parameter and
// the body with its schema, with a mark behind what the operation needs.
func describe(t *testing.T, op Operation) string {
	t.Helper()
	mark := map[bool]string{true: "!", false: ""}
	var out strings.Builder
	out.WriteString(op.Method + " " + op.Path)
	for _, p := range op.Params {
		out.WriteString("\n" + string(p.In) + " " + p.Name + mark[p.Required] + " " + compact(t, p.Schema))
	}
	if op.Body != nil {
		out.WriteString("\nbody" + mark[!op.BodyOptional] + " " + compact(t, op.Body))
	}
	return out.String()
}

// TestOperationsOfFixedOperations: a Route with a fixed GraphQL operation has the operations
// of any Route, and their parameters are what the expressions of its variables read of a
// request: captures, query parameters, header fields and members of the body. What a Policy
// writes is none, and a body schema that the Route declares goes before what they tell.
func TestOperationsOfFixedOperations(t *testing.T) {
	const (
		get  = "    methods: [GET]\n"
		text = ` {"type":"string"}`
	)
	set := func(name, target, field, extra string) string {
		return policyYAML(name, "transform.request", "  slot: "+name+"\n"+extra+`  config: {set: [{target: `+target+`, name: `+field+`, valueExpression: "'x'"}]}`+"\n")
	}
	for _, tc := range []struct {
		name string
		// gateway has further spec members of the Gateway, and docs further resources.
		gateway string
		docs    []string
		// match, document, variables and tail are those of the Route.
		match, document string
		variables       map[string]string
		tail            string
		want            []string
	}{
		{
			name: "nothing", match: "    path: {exact: /all}\n" + get, document: "{ all { id } }",
			want: []string{"GET /all"},
		},
		{
			name: "a capture that nothing reads, and one of another type", match: "    path: {template: \"/{shop}/{page}\"}\n" + get, document: "query($page: Int!) { all(page: $page) { id } }",
			variables: map[string]string{"page": "int(request.pathParams.page)"},
			want:      []string{"GET /{shop}/{page}\npath shop!" + text + "\npath page! {\"type\":\"integer\"}"},
		},
		{
			name: "parameters of the query", match: "    path: {exact: /all}\n" + get, document: "query($q: String!, $page: Int, $cheap: Boolean) { all(q: $q, page: $page, cheap: $cheap) { id } }",
			variables: map[string]string{"q": "request.query.q", "page": "has(request.query.page) ? dyn(int(request.query.page)) : dyn(null)", "cheap": "'cheap' in request.query"},
			want:      []string{"GET /all\nquery cheap" + text + "\nquery page {\"type\":\"integer\"}\nquery q!" + text},
		},
		{
			name: "header fields, without those that a document says elsewhere or no request has", match: "    path: {exact: /all}\n" + get,
			document: "query($a: String, $b: String, $c: [Boolean]) { all(a: $a, b: $b, c: $c) { id } }",
			variables: map[string]string{
				"a": "request.headers['X-Region']", "b": "has(request.headers.lang) ? request.headers.lang : ''",
				"c": "['accept' in request.headers, 'Authorization' in request.headers, 'content-type' in request.headers, 'host' in request.headers, 'a b' in request.headers]",
			},
			want: []string{"GET /all\nheader lang" + text + "\nheader x-region!" + text},
		},
		{
			name: "a body that the operation needs, for every method", match: "    path: {exact: /all}\n    methods: [GET, POST]\n", document: "mutation($n: Int!, $s: Sort) { all(n: $n, s: $s) { id } }",
			variables: map[string]string{"n": "request.body.n", "s": "has(request.body.sort) ? dyn(request.body.sort) : dyn(null)"},
			want: []string{
				`GET /all` + "\n" + `body! {"properties":{"n":{"maximum":2147483647,"minimum":-2147483648,"type":"integer"},"sort":{}},"required":["n"],"type":"object"}`,
				`POST /all` + "\n" + `body! {"properties":{"n":{"maximum":2147483647,"minimum":-2147483648,"type":"integer"},"sort":{}},"required":["n"],"type":"object"}`,
			},
		},
		{
			name: "a body that it runs without, for the methods whose requests have one", match: "    path: {exact: /all}\n", document: "query($s: Sort) { all(s: $s) { id } }",
			variables: map[string]string{"s": "has(request.body.sort) ? dyn(request.body.sort) : dyn(null)"},
			want: []string{
				"GET /all", "PUT /all\nbody {\"properties\":{\"sort\":{}},\"type\":\"object\"}", "POST /all\nbody {\"properties\":{\"sort\":{}},\"type\":\"object\"}",
				"DELETE /all", "OPTIONS /all", "HEAD /all", "PATCH /all\nbody {\"properties\":{\"sort\":{}},\"type\":\"object\"}", "TRACE /all",
			},
		},
		{
			name: "the body schema of the Route", match: "    path: {exact: /all}\n    methods: [POST]\n", document: "query($s: Sort) { all(s: $s) { id } }",
			docs:      []string{policyYAML("body", "validation.json-schema", "  config: {schema: {type: object, required: [sort]}}\n")},
			variables: map[string]string{"s": "request.body.other"}, tail: "  policies:\n    - name: body\n",
			want: []string{`POST /all` + "\n" + `body! {"required":["sort"],"type":"object"}`},
		},
		{
			name: "what Policies of the Route and of the Gateway write", match: "    path: {exact: /all}\n    methods: [POST]\n",
			gateway: "  policies:\n    - name: tenant\n", document: "query($a: ID, $b: ID, $c: ID, $d: ID) { all(a: $a, b: $b, c: $c, d: $d) { id } }",
			docs:      []string{set("tenant", "query", "tenant", ""), set("region", "header", "X-Region", ""), set("maybe", "query", "maybe", "  when: \"'x' in request.query\"\n"), set("body", "body", "id", "")},
			variables: map[string]string{"a": "request.query.tenant", "b": "request.headers['x-region']", "c": "request.query.maybe", "d": "request.body.id"},
			tail:      "  policies:\n    - name: region\n    - name: maybe\n    - name: body\n",
			want:      []string{"POST /all\nquery maybe" + text + "\nbody {}"},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			v := validated(t, bundleOf(gatewayYAML(tc.gateway), append(tc.docs, upstreamYAML("shop", "graphql"), fixedYAML("all", tc.match, tc.document, tc.variables, tc.tail))...))
			ops, skips := operationsOf(t, v)
			var got []string
			for _, op := range ops {
				got = append(got, describe(t, op))
			}
			if !slices.Equal(got, tc.want) || len(skips) > 0 {
				t.Errorf("the operations are\n%s\nand the skips %+v, want\n%s", strings.Join(got, "\n"), skips, strings.Join(tc.want, "\n"))
			}
		})
	}
}

// TestFixedOperationOnASharedPath: an operation on the path that an earlier Route exported
// has the names of its captures, and for each what its own Route takes in that place.
func TestFixedOperationOnASharedPath(t *testing.T) {
	v := validated(t, bundleOf(gatewayYAML(""), upstreamYAML("orders", "http"), upstreamYAML("shop", "graphql"),
		routeYAML("a", "    path: {template: \"/v1/{kind}/{id}\"}\n    methods: [GET]\n", toUpstream("orders")),
		fixedYAML("b", "    path: {template: \"/v1/{type}/{number}\"}\n    methods: [DELETE]\n", "mutation($n: Int!) { drop(n: $n) { id } }", map[string]string{"n": "int(request.pathParams.number)"}, ""),
	))
	ops, skips := operationsOf(t, v)
	if len(ops) != 2 || len(skips) != 0 {
		t.Fatalf("Operations() = %+v, %+v; want two operations", ops, skips)
	}
	if got, want := describe(t, ops[1]), "DELETE /v1/{kind}/{id}\npath kind! {\"type\":\"string\"}\npath id! {\"type\":\"integer\"}"; got != want {
		t.Errorf("the operation of Route b is %s, want %s", got, want)
	}
}

// refusing is a CEL compiler that can read no expression.
type refusing struct{ expr.Compiler }

var errUnread = errors.New("no expression reads")

func (refusing) References(expr.Site, string) (expr.Refs, error) { return expr.Refs{}, errUnread }

// TestFixedOperationThatDoesNotCompile: a Route whose expressions cannot be read is left
// out with the reason, and no other one is.
func TestFixedOperationThatDoesNotCompile(t *testing.T) {
	v := validated(t, bundleOf(gatewayYAML(""), upstreamYAML("orders", "http"), upstreamYAML("shop", "graphql"),
		routeYAML("orders", "    path: {exact: /v1/orders}\n    methods: [GET]\n", toUpstream("orders")),
		fixedYAML("one", "    path: {exact: /one}\n", "query($id: ID) { one(id: $id) { id } }", map[string]string{"id": "request.query.id"}, ""),
	))
	api, err := Operations(t.Context(), v, refusing{})
	want := []Skip{{Route: "one", Reason: "its GraphQL operation does not compile: restparam: variable id: no expression reads"}}
	if err != nil || len(api.Operations) != 1 || api.Operations[0].Route != "orders" || !slices.Equal(api.Skips, want) {
		t.Errorf("Operations() = %+v, %v; want that of orders and %+v", api, err, want)
	}
}

// fixedBundle is the Bundle of the golden files of fixed operations: the Route move, a
// mutation with parameters of the path, the query and the body, whose tenant a Policy of
// the Gateway writes, the Route find, whose operation runs without any of its parameters,
// and the Route loans, which reads header fields. The first two are tools.
func fixedBundle() map[string]string {
	tools := make([]string, 0, 2)
	for _, tool := range []string{"move", "find"} {
		tools = append(tools, "      - {name: "+tool+", route: "+tool+", method: POST, description: Runs it., inputSchemaFrom: openapi}\n")
	}
	return bundleOf(gatewayYAML("  policies:\n    - name: tenant\n"),
		policyYAML("tenant", "headers", "  config: {request: {set: [{name: x-tenant, value: acme}]}}\n"),
		policyYAML("tools", "ai.mcp", "  config:\n    serverName: shop\n    tools:\n"+strings.Join(tools, "")),
		upstreamYAML("shop", "graphql"),
		routeYAML("mcp", "    hosts: [mcp.example]\n    path: {exact: /mcp}\n", "  policies:\n    - name: tools\n"),
		fixedYAML("move", "    hosts: [api.example]\n    path: {template: \"/v1/shelves/{shelf}/books/{place}\"}\n    methods: [POST]\n",
			"mutation($shelf: ID!, $place: Int!, $to: String!, $copies: Int, $note: String, $tenant: ID!) { move(shelf: $shelf, place: $place, to: $to, copies: $copies, note: $note, tenant: $tenant) { id } }",
			map[string]string{
				"shelf": "request.pathParams.shelf", "place": "int(request.pathParams.place)", "to": "request.query[\"to shelf\"]",
				"copies": "request.body.copies", "note": "has(request.body.note) ? dyn(request.body.note) : dyn(null)", "tenant": "request.headers[\"x-tenant\"]",
			}, ""),
		fixedYAML("find", "    hosts: [api.example]\n    path: {exact: /v1/books}\n    methods: [GET, POST]\n",
			"query($q: String, $first: Int, $by: Order) { books(q: $q, first: $first, by: $by) { id } }",
			map[string]string{
				"q": "has(request.query.q) ? dyn(request.query.q) : dyn(null)", "first": "has(request.query.first) ? int(request.query.first) : 10",
				"by": "has(request.body.by) ? dyn(request.body.by) : dyn(null)",
			}, ""),
		fixedYAML("loans", "    path: {exact: /v1/loans}\n    methods: [GET]\n", "query($user: ID!, $lang: String) { loans(user: $user, lang: $lang) { id } }",
			map[string]string{"user": "request.headers[\"X-User\"]", "lang": "has(request.headers.lang) ? dyn(request.headers.lang) : dyn(null)"}, ""),
	)
}

// TestFixedOperationGolden pins both documents for fixed operations: the places and the
// types of the parameters, what of them is required, and the body, which only a method
// whose requests have one takes where the operation runs without it.
func TestFixedOperationGolden(t *testing.T) {
	v := validated(t, fixedBundle())
	api := apiOf(t, v)
	golden(t, "openapi-operations.yaml", encodeYAML(t, OpenAPI(v, api)))
	out, err := Postman(v, api.Operations)
	if err != nil {
		t.Fatal(err)
	}
	golden(t, "postman-operations.json", string(out))
}

// TestOperationsOfFixedTools: the input schema that inputSchemaFrom gives a tool on a fixed
// operation asks for what the operation of its Route takes: the parameters and the members
// of the body, and requires the same of them.
func TestOperationsOfFixedTools(t *testing.T) {
	v := validated(t, fixedBundle())
	r, ok := v.Bundle.Get(hub.ID{Kind: v1alpha1.KindPolicy, Name: "tools"})
	if !ok {
		t.Fatal("the Bundle has no Policy tools")
	}
	tools, _ := r.Tree.At(diag.Path{diag.Field("spec"), diag.Field("config"), diag.Field("tools")})
	schemas := map[string]*tree.Node{}
	for _, tool := range tools.Items {
		name, _ := tool.Get("route")
		schemas[name.Text], _ = tool.Get("inputSchema")
	}
	ops, _ := operationsOf(t, v)
	for _, op := range ops {
		if schemas[op.Route] == nil || op.Method != http.MethodPost {
			continue
		}
		want, required := map[string]string{}, []string{}
		for _, p := range op.Params {
			want[p.Name] = compact(t, p.Schema)
			if p.Required {
				required = append(required, p.Name)
			}
		}
		members, _ := op.Body.Get("properties")
		for _, m := range members.Members {
			want[m.Key] = compact(t, m.Value)
		}
		if names, ok := op.Body.Get("required"); ok {
			for _, n := range names.Items {
				required = append(required, n.Text)
			}
		}
		got, needed := map[string]string{}, []string{}
		properties, _ := schemas[op.Route].Get("properties")
		for _, m := range properties.Members {
			got[m.Key] = compact(t, m.Value)
		}
		if names, ok := schemas[op.Route].Get("required"); ok {
			for _, n := range names.Items {
				needed = append(needed, n.Text)
			}
		}
		slices.Sort(required)
		slices.Sort(needed)
		if !maps.Equal(got, want) || !slices.Equal(needed, required) {
			t.Errorf("the tool of %s takes %v and needs %q, its operation takes %v and needs %q", op.Route, got, needed, want, required)
		}
		delete(schemas, op.Route)
	}
	for route := range schemas {
		t.Errorf("the Route %s of a tool has no operation", route)
	}
}
