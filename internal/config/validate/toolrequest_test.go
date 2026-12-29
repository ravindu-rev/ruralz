// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package validate

import (
	"fmt"
	"maps"
	"slices"
	"strings"
	"testing"

	"github.com/ravindu-rev/ruralz/internal/cel/celtest"
	"github.com/ravindu-rev/ruralz/internal/config/hub"
	"github.com/ravindu-rev/ruralz/internal/config/tree"
)

// withCEL gives a Validator the CEL compiler.
func withCEL(t testing.TB) func(*Options) {
	return func(o *Options) { o.CEL = celtest.Compiler(t) }
}

// policyDoc returns the Policy name of a type, with the config config and the spec fields
// more, on line 5 of its document.
func policyDoc(name, typ, config, more string) string {
	return "---\napiVersion: ruralz/v1alpha1\nkind: Policy\nmetadata: {name: " + name + "}\nspec: {type: " + typ + ", config: " + config + more + "}\n"
}

// operationRoute returns the Route name with the match match and the Policies policies. It
// sends a query that declares the variables declares, with the expressions variables, to the
// Upstream products.
func operationRoute(name, match, declares string, variables map[string]string, policies ...string) string {
	var refs, vars strings.Builder
	for _, p := range policies {
		refs.WriteString("{name: " + p + "},")
	}
	for _, v := range slices.Sorted(maps.Keys(variables)) {
		vars.WriteString(v + ": '" + variables[v] + "',")
	}
	return "---\napiVersion: ruralz/v1alpha1\nkind: Route\nmetadata: {name: " + name + "}\nspec:\n  match: {hosts: [api.shop.example], " + match + "}\n" +
		"  policies: [" + refs.String() + "]\n  upstreams: [{name: products}]\n" +
		"  graphql:\n    operation:\n      document: 'query Q(" + declares + ") { a }'\n      variables: {" + vars.String() + "}\n"
}

// loadOperationTool loads the base Bundle with the Upstreams of graphUpstreams, docs and
// the tool cart with the fields fields.
func loadOperationTool(t *testing.T, fields string, docs ...string) (*hub.Bundle, *tree.FileTable) {
	t.Helper()
	files := readDirs(t, baseDir)
	files["extra.yaml"] = strings.TrimPrefix(strings.Join(docs, ""), "---\n")
	files["graph.yaml"] = graphUpstreams
	files["tools.yaml"] = cartTool(fields)
	return loadFiles(t, files)
}

// TestOperationTools covers the findings about a tool whose Route has a fixed GraphQL
// operation (docs/architecture/06-ai-llm-gateway.md "MCP Server"). A Route whose variables
// always need what the call of a tool cannot have is RZ-CFG-060, whatever the schema of the
// tool asks for. One whose expressions do not say what they read is RZ-CFG-005 for
// inputSchemaFrom alone.
func TestOperationTools(t *testing.T) {
	const (
		start = `tools.yaml:9:29 error RZ-CFG-060 Policy/tools spec.config.tools[name=cart].route: Route "r" cannot serve a tool: the variables of its operation need `
		from  = `RZ-CFG-005 Policy/tools spec.config.tools[name=cart].inputSchemaFrom: the operation of Route "r" gives no input schema: `
		byID  = `methods: [GET, POST], path: {template: "/v1/products/{id}"}`
		exact = `methods: [GET, POST], path: {exact: /v1/products}`

		oneArgument = " (one argument fills one place in the request, so give them different names)"
		newName     = " (give one of them another name, or write the tool's inputSchema)"
		ownSchema   = " (write the tool's inputSchema)"
		ownOrPolicy = " (write the tool's inputSchema, or attach a validation.json-schema Policy to the Route)"
		noField     = `, which the request of a tool does not have (write it with a headers Policy of the Route, or read the value from an argument or from auth)`
	)
	vars := func(source string) map[string]string { return map[string]string{"a": source} }
	for _, tc := range []struct {
		name   string
		docs   []string
		method string
		want   []string // with inputSchemaFrom
		own    []string // with inputSchema, want for nil
	}{
		{name: "a parameter of the path", method: "GET", docs: []string{operationRoute("r", byID, "$a: ID!", vars("request.pathParams.id"))}},
		{name: "a parameter of the query", method: "GET", docs: []string{operationRoute("r", byID, "$a: ID!", vars("request.query.q"))}},
		{name: "a member of the body", method: "POST", docs: []string{operationRoute("r", byID, "$a: ID!", vars("request.body.q"))}},
		{
			name: "a body for a method without one", method: "GET",
			docs: []string{operationRoute("r", exact, "$a: ID!", vars("request.body.q"))},
			want: []string{start + "the body of a request, and that of a tool has none for GET (give the tool a method whose requests have a body, such as POST) (declared in extra.yaml:11:18)"},
		},
		{
			name: "a body that may be missing", method: "GET",
			docs: []string{operationRoute("r", exact, "$a: ID", vars(`request.body == null ? null : request.body.q`))},
		},
		{
			name: "a query parameter with the name of a capture", method: "GET",
			docs: []string{operationRoute("r", byID, "$a: ID!", vars("request.query.id"))},
			want: []string{
				start + `the query parameter "id", which has the name of a capture of match.path` + oneArgument + " (declared in extra.yaml:11:18)",
				from + `its query parameter "id" has the name of a capture of match.path` + newName + " (declared in extra.yaml:11:18)",
			},
			own: []string{start + `the query parameter "id", which has the name of a capture of match.path` + oneArgument + " (declared in extra.yaml:11:18)"},
		},
		{
			name: "one that may be missing", method: "GET",
			docs: []string{operationRoute("r", byID, "$a: ID", vars(`has(request.query.id) ? dyn(request.query.id) : null`))},
			want: []string{from + `its query parameter "id" has the name of a capture of match.path` + newName + " (declared in extra.yaml:11:18)"},
			own:  []string{},
		},
		{
			name: "members with the names of a capture and of a query parameter", method: "POST",
			docs: []string{operationRoute("r", byID, "$a: JSON", vars(`[request.body.id, request.body.q, request.query.q]`))},
			want: []string{
				start + `the member "id" of the body, which has the name of a capture of match.path` + oneArgument + " (declared in extra.yaml:11:18)",
				start + `the member "q" of the body, which has the name of a query parameter that they read` + oneArgument + " (declared in extra.yaml:11:18)",
				from + `the member "id" of its body has the name of a capture of match.path or of a query parameter` + newName + " (declared in extra.yaml:11:18)",
				from + `the member "q" of its body has the name of a capture of match.path or of a query parameter` + newName + " (declared in extra.yaml:11:18)",
			},
			own: []string{
				start + `the member "id" of the body, which has the name of a capture of match.path` + oneArgument + " (declared in extra.yaml:11:18)",
				start + `the member "q" of the body, which has the name of a query parameter that they read` + oneArgument + " (declared in extra.yaml:11:18)",
			},
		},
		{
			name: "a member that may be missing", method: "POST",
			docs: []string{operationRoute("r", byID, "$a: JSON", vars(`has(request.body.id)`))},
			want: []string{from + `the member "id" of its body has the name of a capture of match.path or of a query parameter` + newName + " (declared in extra.yaml:11:18)"},
			own:  []string{},
		},
		{
			name: "a header field of the client", method: "GET",
			docs: []string{operationRoute("r", exact, "$a: ID!", vars(`request.headers["X-Tenant"]`))},
			want: []string{start + `the header field "x-tenant"` + noField + " (declared in extra.yaml:11:18)"},
		},
		{name: "a header field that may be missing", method: "GET", docs: []string{operationRoute("r", exact, "$a: Boolean", vars(`"x-tenant" in request.headers`))}},
		{
			name: "a header field that a Policy of the Route writes", method: "GET",
			docs: []string{policyDoc("tenant", "headers", `{request: {set: [{name: X-Tenant, value: acme}]}}`, ""), operationRoute("r", exact, "$a: ID!", vars(`request.headers["x-tenant"]`), "tenant")},
		},
		{
			name: "a header field that a Policy writes for some requests", method: "GET",
			docs: []string{policyDoc("tenant", "headers", `{request: {set: [{name: X-Tenant, value: acme}]}}`, `, when: "source.port > 0"`), operationRoute("r", exact, "$a: ID!", vars(`request.headers["x-tenant"]`), "tenant")},
		},
		{
			name: "the credentials of the client", method: "GET",
			docs: []string{
				policyDoc("key", "auth.api-key", `{header: X-Shop-Key}`, ""),
				operationRoute("r", exact, "$a: JSON", vars(`[request.headers.authorization, request.headers["x-shop-key"]]`), "key"),
			},
		},
		{
			name: "the credential of an auth.api-key Policy without a header", method: "GET",
			docs: []string{policyDoc("key", "auth.api-key", `{}`, ""), operationRoute("r", exact, "$a: JSON", vars(`request.headers["x-api-key"]`), "key")},
		},
		{
			name: "a credential of no Policy of the Route", method: "GET",
			docs: []string{operationRoute("r", exact, "$a: JSON", vars(`request.headers["x-api-key"]`))},
			want: []string{start + `the header field "x-api-key"` + noField + " (declared in extra.yaml:11:18)"},
		},
		{
			name: "the header fields of a request with a body", method: "POST",
			docs: []string{operationRoute("r", exact, "$a: JSON", vars(`[request.headers["content-type"], request.headers.traceparent, request.headers["x-forwarded-for"]]`))},
		},
		{
			name: "the same of one without a body", method: "GET",
			docs: []string{operationRoute("r", exact, "$a: JSON", vars(`[request.headers["content-type"], request.headers.traceparent, request.headers["x-forwarded-for"]]`))},
			want: []string{start + `the header field "content-type"` + noField + " (declared in extra.yaml:11:18)"},
		},
		{
			name: "a Plugin, which may write all that a call lacks", method: "GET",
			docs: []string{
				"---\napiVersion: ruralz/v1alpha1\nkind: Plugin\nmetadata: {name: tenancy}\nspec: {image: \"registry.shop.example/tenancy@sha256:" + strings.Repeat("a", 64) + "\", abi: ruralz.plugin.v1, phases: [onRequestHeaders]}\n",
				policyDoc("tenant", "plugin", `{}`, `, plugin: tenancy`),
				operationRoute("r", exact, "$a: JSON", vars(`[request.headers["x-tenant"], request.body.q]`), "tenant"),
			},
		},
		{
			name: "the whole query", method: "GET",
			docs: []string{operationRoute("r", exact, "$a: JSON", vars(`request.query`))},
			want: []string{from + `the expression of its variable "a" takes the query as a whole, or computes the name of a parameter` + ownSchema + " (declared in extra.yaml:11:18)"},
			own:  []string{},
		},
		{
			name: "the whole body", method: "POST",
			docs: []string{operationRoute("r", exact, "$a: JSON", vars(`request.body`))},
			want: []string{from + `the expression of its variable "a" takes the body as a whole, or computes the name of a member` + ownOrPolicy + " (declared in extra.yaml:11:18)"},
			own:  []string{},
		},
		{
			name: "the whole body beside its schema", method: "POST",
			docs: []string{bodyPolicyDoc("order", "{type: object, properties: {sku: {type: string}}}"), operationRoute("r", exact, "$a: JSON", vars(`request.body`), "order")},
		},
		{
			name: "a body that a Policy writes", method: "POST",
			docs: []string{
				policyDoc("edit", "transform.request", `{set: [{target: body, name: q, valueExpression: "1"}]}`, ""),
				operationRoute("r", exact, "$a: JSON", vars(`request.body.q`), "edit"),
			},
			want: []string{from + `Policy "edit" writes the body before the expressions read it` + ownOrPolicy + " (declared in extra.yaml:16:18)"},
			own:  []string{},
		},
		{
			name: "a document that does not parse, a finding of stage K", method: "GET",
			docs: []string{operationRoute("r", exact, "$a: ", vars(`request.body.q`))},
		},
		{
			name: "an expression that does not compile, a finding of stage J", method: "GET",
			docs: []string{operationRoute("r", exact, "$a: ID", vars(`request.body.`))},
		},
	} {
		v := newValidator(t, withCEL(t))
		for _, own := range []bool{false, true} {
			name, want, fields := tc.name, tc.want, "inputSchemaFrom: openapi"
			if own {
				fields = "inputSchema: {type: object, properties: {id: {}, q: {}}, required: [id, q]}"
				if name += ", with a schema of its own"; tc.own != nil {
					want = tc.own
				}
			}
			t.Run(name, func(t *testing.T) {
				b, table := loadOperationTool(t, "method: "+tc.method+", "+fields, tc.docs...)
				res, ds := stageH(t, v, b, table, 2)
				var got []string
				for line := range strings.Lines(diagText(t, ds)) {
					got = append(got, strings.TrimSuffix(line, "\n"))
				}
				if !slices.EqualFunc(got, want, func(got, want string) bool {
					return got == want || strings.HasPrefix(want, from) && strings.HasSuffix(got, " error "+want)
				}) {
					t.Errorf("stage H:\n%s\nwant\n%s", strings.Join(got, "\n"), strings.Join(want, "\n"))
				}
				refused := own || strings.Contains(tc.name, "a finding of stage") || slices.ContainsFunc(want, func(w string) bool { return strings.HasPrefix(w, from) })
				if built := len(res.ToolSchemas) == 1; built == refused {
					t.Errorf("a schema was built: %t", built)
				}
			})
		}
	}
}

// TestOperationToolWithoutCompiler: without the CEL compiler nothing is known of a fixed
// operation, so its Route gets no finding and its tool no schema.
func TestOperationToolWithoutCompiler(t *testing.T) {
	b, table := loadOperationTool(t, "method: GET, inputSchemaFrom: openapi",
		operationRoute("r", "methods: [GET], path: {exact: /v1/products}", "$a: ID!", map[string]string{"a": "request.body.q"}))
	if res, ds := stageH(t, newValidator(t, nil), b, table, 1); len(ds) > 0 || len(res.ToolSchemas) > 0 {
		t.Errorf("%d schemas, findings\n%swant neither", len(res.ToolSchemas), diagText(t, ds))
	}
}

// TestOperationToolSchemas: inputSchemaFrom of a tool whose Route has a fixed GraphQL
// operation stands for what the expressions of its variables read: the captures of the
// path, the parameters of the query and, for a method with a body, its members, each with
// the type that is known of it.
func TestOperationToolSchemas(t *testing.T) {
	const (
		text    = `{"type":"string"}`
		integer = `{"type":"integer"}`
		id      = `{"type":["string","integer"]}`
		note    = `{"type":["string","null"]}`
		path    = `path: {template: "/v1/shops/{shop}/products/{id}"}`
	)
	order := bodyPolicyDoc("order", "{type: object, description: An order., properties: {sku: {type: string}}, required: [sku]}")
	variables := map[string]string{
		"id": "int(request.pathParams.id)", "first": "has(request.query.first) ? int(request.query.first) : 10", "sort": "request.query.sort",
		"sku": "request.body == null ? null : request.body.sku", "note": "request.body == null || !has(request.body.note) ? null : request.body.note",
	}
	const declares = "$id: Int!, $first: Int, $sort: String!, $sku: ID, $note: String"
	for _, tc := range []struct {
		name, method string
		docs         []string
		want         string
	}{
		{
			"the path and the query", "GET",
			[]string{operationRoute("r", "methods: [GET, POST], "+path, declares, variables)},
			`{"additionalProperties":false,"properties":{"first":` + integer + `,"id":` + integer + `,"shop":` + text + `,"sort":` + text + `},"required":["shop","id","sort"],"type":"object"}`,
		},
		{
			"members of the body beside them", "POST",
			[]string{operationRoute("r", "methods: [GET, POST], "+path, declares, variables)},
			`{"additionalProperties":false,"properties":{"first":` + integer + `,"id":` + integer + `,"note":` + note + `,"shop":` + text + `,"sku":{"type":["string","integer","null"]},"sort":` + text +
				`},"required":["shop","id","sort"],"type":"object"}`,
		},
		{
			"members that each call needs", "POST",
			[]string{operationRoute("r", "path: {exact: /v1/orders}", "$sku: ID!, $n: JSON", map[string]string{"sku": "request.body.item.sku", "n": "request.body.n"})},
			`{"additionalProperties":false,"properties":{"item":{"properties":{"sku":` + id + `},"required":["sku"],"type":"object"},"n":{}},"required":["item","n"],"type":"object"}`,
		},
		{
			"the body schema of the Route in the place of the members", "POST",
			[]string{order, operationRoute("r", "methods: [GET, POST], "+path, declares, variables, "order")},
			`{"description":"An order.","properties":{"first":` + integer + `,"id":` + integer + `,"shop":` + text + `,"sku":` + text + `,"sort":` + text +
				`},"required":["shop","id","sort","sku"],"type":"object"}`,
		},
		{
			"no body schema for a method without a body", "GET",
			[]string{order, operationRoute("r", "methods: [GET, POST], "+path, declares, variables, "order")},
			`{"additionalProperties":false,"properties":{"first":` + integer + `,"id":` + integer + `,"shop":` + text + `,"sort":` + text + `},"required":["shop","id","sort"],"type":"object"}`,
		},
		{
			"nothing", "GET",
			[]string{operationRoute("r", "path: {exact: /v1/products}", "$a: String", map[string]string{"a": `"new"`})},
			`{"additionalProperties":false,"type":"object"}`,
		},
		{
			"a parameter that a Policy of the Route writes", "GET",
			[]string{
				policyDoc("sort", "transform.request", `{set: [{target: query, name: sort, valueExpression: "'name'"}]}`, ""),
				operationRoute("r", "path: {exact: /v1/products}", "$a: String, $b: String", map[string]string{"a": "request.query.sort", "b": "request.query.q"}, "sort"),
			},
			`{"additionalProperties":false,"properties":{"q":` + text + `},"required":["q"],"type":"object"}`,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			b, table := loadOperationTool(t, "method: "+tc.method+", inputSchemaFrom: openapi", tc.docs...)
			res, ds := stageH(t, newValidator(t, withCEL(t)), b, table, 2)
			if len(ds) > 0 || len(res.ToolSchemas) != 1 {
				t.Fatalf("%d schemas, findings\n%s", len(res.ToolSchemas), diagText(t, ds))
			}
			if got := jsonOf(t, res.ToolSchemas[0].Schema); got != tc.want {
				t.Errorf("schema\n%s\nwant\n%s", got, tc.want)
			}
		})
	}
}

// TestOperationToolGatewayPolicies: what a Policy of the Gateway writes is no argument of a
// tool, unless the Route excludes it or has another in its slot.
func TestOperationToolGatewayPolicies(t *testing.T) {
	for _, tc := range []struct{ name, spec, want string }{
		{"of every Route", "", `{"additionalProperties":false,"type":"object"}`},
		{"that the Route excludes", "  excludePolicies: [{name: tenant}]\n", "-"},
		{"that the Route replaces", "  policies: [{name: own}]\n", "-"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			files := readDirs(t, baseDir)
			files["ruralz.yaml"] = strings.Replace(files["ruralz.yaml"], "    - name: jwt\n", "    - name: jwt\n    - name: tenant\n", 1)
			route := operationRoute("r", "path: {exact: /v1/products}", "$a: String", map[string]string{"a": `request.headers["x-tenant"]`})
			files["extra.yaml"] = strings.TrimPrefix(policyDoc("tenant", "headers", "{request: {set: [{name: X-Tenant, value: acme}]}}", ", slot: tenant")+
				policyDoc("own", "headers", "{request: {set: [{name: X-Other, value: acme}]}}", ", slot: tenant")+
				strings.Replace(route, "  policies: []\n", tc.spec, 1), "---\n")
			files["graph.yaml"], files["tools.yaml"] = graphUpstreams, cartTool("method: GET, inputSchemaFrom: openapi")
			b, table := loadFiles(t, files)
			res, ds := stageH(t, newValidator(t, withCEL(t)), b, table, 1)
			if tc.want == "-" {
				if len(ds) != 1 || ds[0].Code != CodeToolRoute || !strings.Contains(ds[0].Message, `need the header field "x-tenant"`) {
					t.Errorf("findings\n%swant one about x-tenant", diagText(t, ds))
				}
				return
			}
			if len(ds) > 0 || len(res.ToolSchemas) != 1 {
				t.Fatalf("%d schemas, findings\n%s", len(res.ToolSchemas), diagText(t, ds))
			}
			if got := jsonOf(t, res.ToolSchemas[0].Schema); got != tc.want {
				t.Errorf("schema\n%s\nwant\n%s", got, tc.want)
			}
		})
	}
}

// TestOperationToolSchemaCompiled: what the compiler of schemas refuses gives a tool no
// schema, that of the members which the expressions name and that of the Route's body with
// the query parameters.
func TestOperationToolSchemaCompiled(t *testing.T) {
	refuse := compiler{refuse: func(doc map[string]any) string {
		if p, _ := doc["properties"].(map[string]any); p["q"] != nil {
			return "it has too many properties"
		}
		return ""
	}}
	route := operationRoute("r", "path: {exact: /v1/products}", "$a: String", map[string]string{"a": "request.query.q"})
	withBody := operationRoute("r", "path: {exact: /v1/products}", "$a: String", map[string]string{"a": "request.query.q"}, "order")
	for _, tc := range []struct {
		name string
		c    compiler
		docs []string
		want string
	}{
		{
			"what the variables read", refuse,
			[]string{route},
			`the operation of Route "r" gives no input schema: that of what its variables read does not compile: it has too many properties (write the tool's inputSchema) (declared in extra.yaml:11:18)`,
		},
		{
			"the body schema with them", refuse,
			[]string{bodyPolicyDoc("order", "{type: object}"), withBody},
			`the body schema of Route "r" (Policy "order") does not compile with the captures of match.path and the query parameters of the operation: it has too many properties` +
				` (write the tool's inputSchema, or change the body schema) (declared in extra.yaml:4:55)`,
		},
		{
			"a keyword that would judge a query parameter",
			compiler{obstacle: "/unevaluatedProperties"},
			[]string{bodyPolicyDoc("order", "{type: object, unevaluatedProperties: false}"), withBody},
			`the body schema of Route "r" (Policy "order") cannot take the captures of match.path and the query parameters of the operation as further properties, because of its keyword /unevaluatedProperties` +
				` (write the tool's inputSchema, or change the body schema) (declared in extra.yaml:4:93)`,
		},
		{
			"a member with the name of a query parameter",
			compiler{},
			[]string{bodyPolicyDoc("order", "{type: object, properties: {q: {}}}"), withBody},
			`the body schema of Route "r" (Policy "order") has a property "q" named like a query parameter of the operation` +
				` (write the tool's inputSchema, or change the body schema) (declared in extra.yaml:4:86)`,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			b, table := loadOperationTool(t, "method: POST, inputSchemaFrom: openapi", tc.docs...)
			res, ds := stageH(t, newValidator(t, func(o *Options) { withCEL(t)(o); o.ConfigSchemas = tc.c }), b, table, 1)
			want := "tools.yaml:9:85 error RZ-CFG-005 Policy/tools spec.config.tools[name=cart].inputSchemaFrom: " + tc.want + "\n"
			if got := diagText(t, ds); got != want || len(res.ToolSchemas) > 0 {
				t.Errorf("%d schemas, findings\n%swant none and\n%s", len(res.ToolSchemas), got, want)
			}
		})
	}
}

// TestOperationToolSchemaLimit: the schemas of fixed operations count toward the size of
// the canonical form, each by its own HTTP method, before one is built.
func TestOperationToolSchemaLimit(t *testing.T) {
	tool := func(name, route, method string) string {
		return "      - {name: " + name + ", route: " + route + ", method: " + method + ", description: A tool., inputSchemaFrom: openapi}\n"
	}
	files := readDirs(t, baseDir)
	files["graph.yaml"] = graphUpstreams
	files["extra.yaml"] = strings.TrimPrefix(
		bodyPolicyDoc("order", `{type: object, description: "0123456789"}`)+
			operationRoute("members", `path: {template: "/v1/a/{id}"}`, "$a: String!, $b: String", map[string]string{"a": "request.body.member", "b": "request.query.parameter"})+
			operationRoute("body", `path: {template: "/v1/b/{id}"}`, "$a: String", map[string]string{"a": "request.query.parameter"}, "order")+
			operationRoute("broken", `path: {template: "/v1/c/{id}"}`, "$a: ", nil), "---\n")
	files["tools.yaml"] = strings.SplitAfter(cartTool(""), "tools:\n")[0] +
		tool("members", "members", "POST") + tool("body", "body", "POST") + tool("query", "body", "GET") + tool("broken", "broken", "GET") + tool("again", "body", "POST")
	b, table := loadFiles(t, files)
	const bytes = `{"additionalProperties":false,"type":"object"}`
	var (
		capture   = len(`"id":{"type":"string"},"id",`)
		parameter = len(`"parameter":{"type":"string"},"parameter",`)
		members   = len(bytes) + capture + parameter + len(`{"properties":{"member":{"type":"string"}},"required":["member"],"type":"object"}`)
		body      = len(`{"description":"0123456789","type":"object"}`) + capture + parameter
		query     = len(bytes) + capture + parameter
	)
	for _, tc := range []struct {
		name         string
		limit, built int
		tool         string
		bytes        int
	}{
		{"every schema fits", members + 2*body + query, 4, "", 0},
		{"the last tool passes it", members + 2*body + query - 1, 3, "again", members + 2*body + query},
		{"the one of another HTTP method passes it", members + body + query - 1, 2, "query", members + body + query},
		{"the first tool passes it", members - 1, 0, "members", members},
	} {
		t.Run(tc.name, func(t *testing.T) {
			v := newValidator(t, func(o *Options) { withCEL(t)(o); o.MaxContentBytes = int64(tc.limit) })
			res, ds := stageH(t, v, b, table, 3)
			if len(res.ToolSchemas) != tc.built {
				t.Errorf("%d schemas, want %d", len(res.ToolSchemas), tc.built)
			}
			switch {
			case tc.tool == "":
				if len(ds) > 0 {
					t.Errorf("findings\n%s", diagText(t, ds))
				}
			case len(ds) != 1 || ds[0].Code != CodeLimit || ds[0].Path.String() != "spec.config.tools[name="+tc.tool+"].inputSchemaFrom" ||
				!strings.Contains(ds[0].Message, fmt.Sprintf(" have %d bytes, which passes the limit of %d bytes", tc.bytes, tc.limit)):
				t.Errorf("findings\n%swant %s for tool %s and %d bytes", diagText(t, ds), CodeLimit, tc.tool, tc.bytes)
			}
		})
	}
}
