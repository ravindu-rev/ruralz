// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package export

import (
	"maps"
	"slices"
	"strings"
	"testing"

	"github.com/ravindu-rev/ruralz/internal/config/diag"
	"github.com/ravindu-rev/ruralz/internal/config/hub"
	"github.com/ravindu-rev/ruralz/internal/config/tree"
	"github.com/ravindu-rev/ruralz/pkg/config/v1alpha1"
)

// part is a parameter or the body of a request: the schema of its value, and whether no
// request goes without it.
type part struct {
	schema *tree.Node
	needed bool
}

// document is a schema's document: the types that a $ref in it names.
type document map[string]*tree.Node

// follow returns the schema n, or the one of the type that it refers to.
func (d document) follow(n *tree.Node) *tree.Node {
	for {
		ref, ok := n.Get("$ref")
		if !ok {
			return n
		}
		n = d[ref.Text[strings.LastIndexByte(ref.Text, '/')+1:]]
		if n == nil {
			return &tree.Node{Kind: tree.KindString, Text: "no type for " + ref.Text}
		}
	}
}

// alike reports whether the schema a of the document d says the same as b of the document
// e. seen has the pairs that are compared already: a type inside itself leads back to one.
func (d document) alike(a *tree.Node, e document, b *tree.Node, seen map[[2]*tree.Node]bool) bool {
	a, b = d.follow(a), e.follow(b)
	if seen[[2]*tree.Node{a, b}] {
		return true
	}
	seen[[2]*tree.Node{a, b}] = true
	if a.Kind != b.Kind || a.Text != b.Text || a.Bool != b.Bool || len(a.Items) != len(b.Items) || len(a.Members) != len(b.Members) {
		return false
	}
	for i := range a.Items {
		if !d.alike(a.Items[i], e, b.Items[i], seen) {
			return false
		}
	}
	for _, m := range a.Members {
		if other, ok := b.Get(m.Key); !ok || !d.alike(m.Value, e, other, seen) {
			return false
		}
	}
	return true
}

// arguments are what the arguments of a tool set in its requests.
type arguments struct {
	document
	// parts are the parameters and the body, each under its place and name, and choices the
	// sentences on parameters that exclude one another.
	parts   map[string]part
	choices []string
}

// argumentsOf returns those of a tool with the input schema schema. inPath are the captures
// of its Route, and body is the field that is the body of its requests, "*" where each
// member of the body is an argument, or "".
func argumentsOf(schema *tree.Node, inPath []string, body string) *arguments {
	a := &arguments{document: document{}, parts: map[string]part{}}
	rest := schema.Clone()
	if defs, ok := rest.Get("$defs"); ok {
		for _, m := range defs.Members {
			a.document[m.Key] = m.Value
		}
		rest.Delete("$defs")
	}
	properties, required := objectOf(rest)
	for _, name := range inPath {
		if s, ok := properties.Get(name); ok {
			a.parts["path "+name] = part{s, slices.Contains(textsOf(required), name)}
			properties.Delete(name)
			required.Items = slices.DeleteFunc(required.Items, func(n *tree.Node) bool { return n.Text == name })
		}
	}
	if body != "*" {
		a.query(rest, "", body, true, nil)
		return a
	}
	if len(required.Items) == 0 {
		rest.Delete("required")
	}
	if len(properties.Members) == 0 {
		rest.Delete("properties")
	}
	a.parts["body"] = part{rest, len(required.Items) > 0}
	return a
}

// query adds the parameters that the members of object are, whose names begin with prefix,
// and the member that is the body. around are the schemas that it stands in: a type inside
// itself has no parameters there.
func (a *arguments) query(object *tree.Node, prefix, body string, needed bool, around []*tree.Node) {
	object = a.follow(object)
	if slices.Contains(around, object) {
		return
	}
	around = append(around, object)
	properties, required := objectOf(object)
	if say, ok := object.Get("description"); ok {
		a.say(say.Text, prefix, body)
	}
	for _, m := range properties.Members {
		is := part{m.Value, needed && slices.Contains(textsOf(required), m.Key)}
		of, ok := a.follow(m.Value).Get("type")
		switch {
		case prefix == "" && m.Key == body:
			a.parts["body"] = is
		case ok && of.Text == "object":
			a.query(m.Value, prefix+m.Key+".", "", is.needed, around)
		default:
			a.parts["query "+prefix+m.Key] = is
		}
	}
}

// say adds each sentence of text with the names that the parameters have.
func (a *arguments) say(text, prefix, body string) {
	const before, behind = "At most one of ", " may be set."
	for text != "" {
		sentence, rest, _ := strings.Cut(strings.TrimPrefix(text, before), behind)
		names := strings.Split(sentence, ", ")
		for i, name := range names {
			if names[i] = prefix + name; prefix == "" && name == body {
				names[i] = "the body"
			}
		}
		a.choices = append(a.choices, before+strings.Join(names, ", ")+behind)
		text = strings.TrimSpace(rest)
	}
}

// objectOf returns the properties and the required list of a schema, empty ones without.
func objectOf(schema *tree.Node) (properties, required *tree.Node) {
	properties, required = &tree.Node{Kind: tree.KindMap}, &tree.Node{Kind: tree.KindList}
	if n, ok := schema.Get("properties"); ok {
		properties = n
	}
	if n, ok := schema.Get("required"); ok {
		required = n
	}
	return properties, required
}

// textsOf returns the items of a list of strings.
func textsOf(list *tree.Node) []string {
	var out []string
	for _, n := range list.Items {
		out = append(out, n.Text)
	}
	return out
}

// partsOf returns the parameters and the body of an operation, as argumentsOf names them.
func partsOf(op Operation) map[string]part {
	parts := map[string]part{}
	for _, p := range op.Params {
		parts[string(p.In)+" "+p.Name] = part{p.Schema, p.Required}
	}
	if op.Body != nil {
		parts["body"] = part{op.Body, !op.BodyOptional}
	}
	return parts
}

// toolYAML returns the Route of an MCP Server and its Policy, whose one tool calls the Route
// api and takes its input schema from there.
func toolYAML() []string {
	return []string{
		routeYAML("mcp", "    hosts: [mcp.example]\n    path: {exact: /mcp}\n", "  policies:\n    - name: tools\n"),
		policyYAML("tools", "ai.mcp", "  config:\n    serverName: shop\n    tools: [{name: call, route: api, description: Calls it., inputSchemaFrom: openapi}]\n"),
	}
}

// agree fails the test unless the tool of toolYAML and the only operation of the Route api
// take the same: each capture of the path, the parameters query and, unless body is "", a
// body, all with the same schemas and needed alike, and the sentences choices on parameters
// that exclude one another. body is the field that is the body, or "*" where each member of
// the body is an argument.
func agree(t *testing.T, v *hub.Validated, body string, query, choices []string) {
	t.Helper()
	r, _ := v.Bundle.Get(hub.ID{Kind: v1alpha1.KindPolicy, Name: "tools"})
	schema, ok := r.Tree.At(diag.Path{diag.Field("spec"), diag.Field("config"), diag.Field("tools"), diag.Index(0), diag.Field("inputSchema")})
	api := apiOf(t, v)
	if !ok || len(api.Operations) != 1 {
		t.Fatalf("the tool has the input schema %v and its Route the operations %+v, want one of each", schema, api.Operations)
	}
	op := api.Operations[0]
	var want []string
	for _, name := range captures(op.Path) {
		want = append(want, "path "+name)
	}
	for _, name := range query {
		want = append(want, "query "+name)
	}
	if body != "" {
		want = append(want, "body")
	}
	slices.Sort(want)
	tool, parts := argumentsOf(schema, captures(op.Path), body), partsOf(op)
	for of, names := range map[string][]string{"the tool": slices.Sorted(maps.Keys(tool.parts)), "the operation": slices.Sorted(maps.Keys(parts))} {
		if !slices.Equal(names, want) {
			t.Errorf("%s takes %q, want %q", of, names, want)
		}
	}
	for name, of := range tool.parts {
		other, ok := parts[name]
		if ok && (of.needed != other.needed || !tool.alike(of.schema, api.Types, other.schema, map[[2]*tree.Node]bool{})) {
			t.Errorf("%s of the tool is %s (needed %t), that of the operation %s (needed %t)", name, compact(t, of.schema), of.needed, compact(t, other.schema), other.needed)
		}
	}
	slices.Sort(tool.choices)
	for of, say := range map[string]string{"the tool": strings.Join(tool.choices, " "), "the operation": op.Description} {
		if all := strings.Join(choices, " "); say != all {
			t.Errorf("%s says %q, want %q", of, say, all)
		}
	}
}

// TestOperationsOfCallTools: the input schema that inputSchemaFrom gives a tool on a Route
// that makes gRPC calls asks for what the operation of the Route takes: the parameters of
// its path and of its query and its body, each of the same type and required alike, and it
// says of the same ones that they exclude one another.
func TestOperationsOfCallTools(t *testing.T) {
	const things = `proto2 package t;
		message Thing {
			required string id = 1; optional Filter filter = 2; repeated Kind kinds = 3; optional google.protobuf.Timestamp since = 4;
			oneof by { string city = 5; Zip zip = 6; Line kept = 7; } map<string, Line> labels = 8; repeated Line lines = 9; optional Line line = 10;
			required Page page = 11; optional int64 count = 12 [json_name = "a.b"]; optional Free free = 13;
		}
		message Filter { optional string author = 1; oneof when { int32 year = 2; string month = 3; } required Page page = 4; optional Filter not = 5; }
		message Zip { optional string code = 1; } message Page { required int32 size = 1; optional bytes token = 2; }
		message Line { required string sku = 1; optional Kind kind = 2; repeated Line parts = 3; optional Page page = 4; }
		message Free { map<int32, bool> flags = 1; } message Named { required string name = 1; optional Line line = 2; }
		enum Kind { NEW = 0; OLD = 1; }
		service S {
			rpc Do(Thing) returns (Page) { option (google.api.http) = {get: "/v1/things/{id}" additional_bindings {post: "/v1/things/{id}" body: "*"}
				additional_bindings {put: "/v1/things/{id}" body: "line"} additional_bindings {patch: "/v1/things/{id}/lines/{line.sku}/{line.kind}" body: "line"}
				additional_bindings {patch: "/v1/things/{id}" body: "kept"} additional_bindings {delete: "/v1/things/{id}/pages/{page.size}/{city}"}
				additional_bindings {post: "/v1/kinds" body: "kinds"}}; }
			rpc Name(Named) returns (Page) { option (google.api.http) = {get: "/v1/{name=shelves/*/books/*}" additional_bindings {post: "/v1/{name=shelves/*/books/*}" body: "*"}
				additional_bindings {post: "/v1/{name=shelves/*}/books" body: "line"}}; }
			rpc Page(Page) returns (Page) { option (google.api.http) = {post: "/v1/pages/{size}/{token}" body: "*"}; }
		}`
	const free = `package t; import "google/protobuf/struct.proto"; message Out {} service S {
			rpc Set(google.protobuf.Struct) returns (Out) { option (google.api.http) = {post: "/v1/free" body: "*"}; }
			rpc Ping(Out) returns (Out) { option (google.api.http) = {get: "/v1/ping"}; }
		}`
	const by, when = "At most one of city, zip, kept may be set.", "At most one of filter.year, filter.month may be set."
	// of are the parameters that a field with a message has in a query.
	of := map[string][]string{
		"filter": {"filter.author", "filter.month", "filter.page.size", "filter.page.token", "filter.year"},
		"kept":   {"kept.kind", "kept.page.size", "kept.page.token", "kept.sku"},
		"line":   {"line.kind", "line.page.size", "line.page.token", "line.sku"},
		"page":   {"page.size", "page.token"},
		"zip":    {"zip.code"},
	}
	for _, tc := range []struct {
		name, source, path, method, body string
		// query are the fields that the query sets, and choices the sentences on them.
		query   string
		choices []string
	}{
		{"parameters of a query", things, `{template: "/v1/things/{thing}"}`, "GET", "", "city count filter kept kinds line page since zip", []string{by, when}},
		{"a message as the body", things, `{template: "/v1/things/{id}"}`, "POST", "*", "", nil},
		{"a field as the body", things, `{exact: /v1/things/main}`, "PUT", "line", "city count filter kept kinds page since zip", []string{by, when}},
		{
			"a body that the path sets a part of", things, `{template: "/v1/things/{id}/lines/{sku}/{kind}"}`, "PATCH", "line",
			"city count filter kept kinds page since zip",
			[]string{by, when},
		},
		{
			"a body that excludes parameters", things, `{template: "/v1/things/{id}"}`, "PATCH", "kept",
			"city count filter kinds line page since zip",
			[]string{"At most one of city, zip, the body may be set.", when},
		},
		{
			"a query without what the path sets", things, `{template: "/v1/things/{id}/pages/{size}/{city}"}`, "DELETE", "",
			"count filter kinds line page.token since",
			[]string{when},
		},
		{"a list as the body", things, `{exact: /v1/kinds}`, "POST", "kinds", "city count filter id kept line page since zip", []string{by, when}},
		{"captures that are parts of a field", things, `{template: "/v1/shelves/{shelf}/books/{book}"}`, "GET", "", "line", nil},
		{"a body beside them", things, `{template: "/v1/shelves/{shelf}/books/{book}"}`, "POST", "*", "", nil},
		{"a field with needed members as the body", things, `{template: "/v1/shelves/{shelf}/books"}`, "POST", "line", "", nil},
		{"nothing left for the body", things, `{template: "/v1/pages/{size}/{token}"}`, "POST", "", "", nil},
		{"a body of any members", free, `{exact: /v1/free}`, "POST", "*", "", nil},
		{"nothing at all", free, `{exact: /v1/ping}`, "GET", "", "", nil},
	} {
		t.Run(tc.name, func(t *testing.T) {
			v := validated(t, callBundle(map[string]string{"shop": compile(t, tc.source)},
				append(toolYAML(), routeYAML("api", "    hosts: [api.example]\n    path: "+tc.path+"\n    methods: ["+tc.method+"]\n", toUpstream("shop")))...))
			var query []string
			for _, name := range strings.Fields(tc.query) {
				if inside := of[name]; inside != nil {
					query = append(query, inside...)
				} else {
					query = append(query, name)
				}
			}
			agree(t, v, tc.body, query, tc.choices)
		})
	}
}

// TestOperationsOfCompositionTools: a tool on a composition whose steps ask models takes
// what the operation of its Route does: the captures of the path, and the members of the
// body as the validation Policy of the Route has them.
func TestOperationsOfCompositionTools(t *testing.T) {
	v := validated(t, bundleOf(gatewayYAML(""), append(toolYAML(), aiUpstreamYAML("small"), aiUpstreamYAML("large"),
		policyYAML("question", "validation.json-schema", `  config:
    schema: {type: object, required: [question], additionalProperties: false, properties: {question: {type: string, maxLength: 2000}, tone: {enum: [brief, long]}}}
`),
		routeYAML("api", "    hosts: [api.example]\n    path: {template: \"/v1/shops/{shop}/advice\"}\n    methods: [POST]\n", `  policies:
    - name: question
  composition:
    mode: aggregate
    steps:
      - {name: small, upstream: small, path: "/v1/chat/completions?", group: small}
      - {name: large, upstream: large, path: "/v1/chat/completions?", group: large}
`))...))
	agree(t, v, "*", nil, nil)
}
