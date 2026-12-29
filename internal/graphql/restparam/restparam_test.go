// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package restparam

import (
	"encoding/json"
	"errors"
	"strings"
	"testing"

	"github.com/ravindu-rev/ruralz/internal/cel/celtest"
	"github.com/ravindu-rev/ruralz/internal/config/hub"
	"github.com/ravindu-rev/ruralz/internal/config/tree"
	"github.com/ravindu-rev/ruralz/internal/expr"
	"github.com/ravindu-rev/ruralz/internal/graphql"
	"github.com/ravindu-rev/ruralz/pkg/config/v1alpha1"
)

// describe writes r one thing a line: a "!" stands behind what is needed.
func describe(t *testing.T, r *Request) string {
	t.Helper()
	var lines []string
	say := func(what string, needed bool, schema *tree.Node) {
		b, err := json.Marshal(schema.JSONValue())
		if err != nil {
			t.Fatal(err)
		}
		if needed {
			what += "!"
		}
		lines = append(lines, what+" "+string(b))
	}
	for _, part := range []struct {
		name string
		list []Parameter
	}{{"path", r.Path}, {"query", r.Query}, {"header", r.Header}} {
		for _, p := range part.list {
			say(part.name+" "+p.Name, p.Needed, p.Schema)
		}
	}
	if r.OpenQuery != "" {
		lines = append(lines, "open query: "+r.OpenQuery)
	}
	if b := r.Body; b != nil {
		say("body", b.Needed, b.Schema)
		if b.Open != "" {
			lines = append(lines, "open body: "+b.Open)
		}
		if b.Rewrites != "" {
			lines = append(lines, "body of "+b.Rewrites)
		}
	}
	if r.Plugin != "" {
		lines = append(lines, "plugin "+r.Plugin)
	}
	return strings.Join(lines, "\n")
}

// policy returns a Policy of a type, whose when is when.
func policy(name string, typ v1alpha1.PolicyType, when string, config any) *hub.Resource {
	p := &v1alpha1.Policy{Metadata: v1alpha1.ObjectMeta{Name: name}, Spec: v1alpha1.PolicySpec{Type: typ, When: when}}
	return &hub.Resource{ID: hub.ID{Kind: v1alpha1.KindPolicy, Name: name}, Object: p, Config: config}
}

// headers and transform return Policies of their type.
func headers(name, when string, c v1alpha1.HeaderRequestOps) *hub.Resource {
	return policy(name, v1alpha1.PolicyTypeHeaders, when, &v1alpha1.HeadersConfig{Request: &c})
}

func transform(name, when string, c v1alpha1.TransformRequestConfig) *hub.Resource {
	return policy(name, v1alpha1.PolicyTypeTransformRequest, when, &c)
}

// references returns what an expression of a variable reads.
func references(t *testing.T) func(string) (expr.Refs, error) {
	c := celtest.Compiler(t)
	return func(source string) (expr.Refs, error) {
		return c.References(celtest.At(expr.PlaceOperationVariables), source)
	}
}

// TestOf checks what is known of the requests of a Route by the expressions of its
// variables, the types of these and the Policies before them.
func TestOf(t *testing.T) {
	set := func(target v1alpha1.TransformRequestTarget, name string) v1alpha1.TransformRequestConfig {
		return v1alpha1.TransformRequestConfig{Set: []v1alpha1.TransformRequestSet{{Target: target, Name: name, ValueExpression: `"x"`}}}
	}
	cases := []struct {
		name string
		// declares are the variables of the operation, and variables their expressions.
		declares  string
		variables map[string]string
		policies  []*hub.Resource
		want      string
	}{
		{name: "nothing", declares: "$id: ID", variables: map[string]string{"id": `consumer.name`}},
		{
			name: "parameters are text", declares: "$id: ID!, $sort: String!, $tenant: String!",
			variables: map[string]string{"id": `request.pathParams.productId`, "sort": `request.query.sort`, "tenant": `request.headers["X-Tenant"]`},
			want: `path productId! {"type":"string"}
query sort! {"type":"string"}
header x-tenant! {"type":"string"}`,
		},
		{
			name: "text that an expression converts", declares: "$a: Int, $b: Int, $c: Float, $d: Boolean, $n: Int",
			variables: map[string]string{
				"a": `int(request.query.a)`, "b": `uint(request.query.b)`, "c": `double(request.query.c)`, "d": `bool(request.query.d)`, "n": `int(request.pathParams.n)`,
			},
			want: `path n! {"type":"integer"}
query a! {"type":"integer"}
query b! {"minimum":0,"type":"integer"}
query c! {"type":"number"}
query d! {"type":"boolean"}`,
		},
		{
			name: "text that is read in two ways", declares: "$a: Int, $b: Int, $c: String, $d: Int",
			variables: map[string]string{
				// a is a number in every run, and b and d only where it looks like one.
				"a": `request.query.a == "0" ? 1 : int(request.query.a)`,
				"b": `{"n": int(request.query.b), "text": request.query.b}`,
				"c": `request.query.d == "" ? "" : request.query.d`,
				"d": `request.method == "GET" ? int(request.query.d) : 0`,
			},
			want: `query a! {"type":"string"}
query b! {"type":"integer"}
query d! {"type":"string"}`,
		},
		{
			name: "what may be missing", declares: "$first: Int, $after: String, $debug: Boolean, $lang: String",
			variables: map[string]string{
				"first": `has(request.query.first) ? int(request.query.first) : 10`,
				"after": `"after" in request.query ? dyn(request.query.after) : null`,
				"debug": `has(request.query.debug)`,
				"lang":  `"X-Lang" in request.headers ? request.headers["x-lang"] : "en"`,
			},
			want: `query after {"type":"string"}
query debug {"type":"string"}
query first {"type":"integer"}
header x-lang {"type":"string"}`,
		},
		{
			name: "a parameter that one variable needs", declares: "$a: String, $b: Boolean",
			variables: map[string]string{"a": `request.query.q`, "b": `has(request.query.q)`},
			want:      `query q! {"type":"string"}`,
		},
		{
			name: "a query that is taken whole", declares: "$a: String, $b: JSON, $c: JSON",
			variables: map[string]string{"a": `request.query.q`, "c": `request.query`, "b": `request.query[request.method]`},
			want: `query q! {"type":"string"}
open query: b`,
		},
		{
			name:     "members have the types of their variables",
			declares: "$a: Int!, $b: Float, $c: String!, $d: Boolean!, $e: ID!, $f: [String!]!, $g: [[Int]], $h: NewOrder!, $i: [Line!]!",
			variables: map[string]string{
				"a": `request.body.a`, "b": `request.body.b`, "c": `request.body.c`, "d": `request.body.d`, "e": `request.body.e`,
				"f": `request.body.f`, "g": `request.body.g`, "h": `request.body.h`, "i": `request.body.i`,
			},
			want: `body! {"properties":{` +
				`"a":{"maximum":2147483647,"minimum":-2147483648,"type":"integer"},` +
				`"b":{"type":["number","null"]},` +
				`"c":{"type":"string"},` +
				`"d":{"type":"boolean"},` +
				`"e":{"type":["string","integer"]},` +
				`"f":{"items":{"type":"string"},"type":"array"},` +
				`"g":{"items":{"items":{"maximum":2147483647,"minimum":-2147483648,"type":["integer","null"]},"type":["array","null"]},"type":["array","null"]},` +
				`"h":{},` +
				`"i":{"type":"array"}` +
				`},"required":["a","b","c","d","e","f","g","h","i"],"type":"object"}`,
		},
		{
			name: "members that an expression computes with", declares: "$input: NewOrder!, $n: Int!",
			variables: map[string]string{
				"input": `{"sku": request.body.sku, "note": has(request.body.note) ? request.body.note : ""}`,
				"n":     `int(request.body.count)`,
			},
			want: `body! {"properties":{"count":{},"note":{},"sku":{}},"required":["count","sku"],"type":"object"}`,
		},
		{
			name: "members of members", declares: "$city: String!, $zip: String, $note: String",
			variables: map[string]string{
				"city": `request.body.to.address.city`,
				"zip":  `has(request.body.to.address.zip) ? request.body.to.address.zip : null`,
				"note": `has(request.body.extra) ? request.body.extra.note : null`,
			},
			want: `body! {"properties":{` +
				`"extra":{"properties":{"note":{"type":["string","null"]}},"type":"object"},` +
				`"to":{"properties":{"address":{"properties":{"city":{"type":"string"},"zip":{"type":["string","null"]}},"required":["city"],"type":"object"}},"required":["address"],"type":"object"}` +
				`},"required":["to"],"type":"object"}`,
		},
		{
			name: "a body that may be missing", declares: "$note: String",
			variables: map[string]string{"note": `request.body != null ? request.body.note : null`},
			want:      `body {"properties":{"note":{"type":["string","null"]}},"type":"object"}`,
		},
		{
			name: "one member for two variables", declares: "$a: String!, $b: String!, $c: String!, $d: Int!",
			variables: map[string]string{"a": `request.body.same`, "b": `request.body.same`, "c": `request.body.other`, "d": `request.body.other`},
			want:      `body! {"properties":{"other":{},"same":{"type":"string"}},"required":["other","same"],"type":"object"}`,
		},
		{
			name: "a member that a variable takes in one branch", declares: "$a: String",
			variables: map[string]string{"a": `size(request.body.a) > 10 ? "long" : request.body.a`},
			want:      `body! {"properties":{"a":{}},"required":["a"],"type":"object"}`,
		},
		{
			name: "names that in looks for", declares: "$a: String, $b: Boolean, $c: Boolean",
			variables: map[string]string{
				"a": `"note" in request.body ? request.body.note : null`,
				"b": `"gift" in request.body`,
				"c": `"new" in request.body.tags`,
			},
			want: `body! {"properties":{"gift":{},"note":{"type":["string","null"]},"tags":{}},"required":["tags"],"type":"object"}`,
		},
		{
			name: "in alone says of no object", declares: "$a: Boolean",
			variables: map[string]string{"a": `"new" in request.body`},
			want:      `body! {}`,
		},
		{
			name: "an object in one branch", declares: "$a: String",
			variables: map[string]string{"a": `type(request.body.a) == string ? request.body.a : request.body.a.text`},
			want:      `body! {"properties":{"a":{"properties":{"text":{"type":["string","null"]}}}},"required":["a"],"type":"object"}`,
		},
		{
			name: "the body is the value", declares: "$input: NewOrder!",
			variables: map[string]string{"input": `request.body`},
			want:      "body! {}\nopen body: input",
		},
		{
			name: "the body is a value that may be null", declares: "$lines: [Int!]",
			variables: map[string]string{"lines": `request.body`},
			want:      `body {"items":{"maximum":2147483647,"minimum":-2147483648,"type":"integer"},"type":["array","null"]}` + "\nopen body: lines",
		},
		{
			name: "the body and a member of it", declares: "$input: NewOrder!, $id: ID!",
			variables: map[string]string{"input": `request.body`, "id": `request.body.id`},
			want:      `body! {"properties":{"id":{"type":["string","integer"]}},"required":["id"],"type":"object"}` + "\nopen body: input",
		},
		{
			name: "a member by a computed name", declares: "$a: JSON",
			variables: map[string]string{"a": `request.body[request.query.k]`},
			want:      "query k! {\"type\":\"string\"}\nbody {}\nopen body: a",
		},
		{
			name: "a headers Policy", declares: "$a: String, $b: String, $c: String, $d: String",
			variables: map[string]string{
				"a": `request.headers["x-a"]`, "b": `request.headers["x-b"]`, "c": `request.headers["x-c"]`, "d": `request.headers["x-d"]`,
			},
			policies: []*hub.Resource{
				headers("some", `request.method == "GET"`, v1alpha1.HeaderRequestOps{Set: []v1alpha1.HeaderRequestSet{{Name: "X-D"}}}),
				headers("all", "", v1alpha1.HeaderRequestOps{
					Set: []v1alpha1.HeaderRequestSet{{Name: "X-A"}}, Add: []v1alpha1.HeaderRequestSet{{Name: "X-B"}}, Remove: []string{"X-C"},
				}),
				policy("response", v1alpha1.PolicyTypeHeaders, "", &v1alpha1.HeadersConfig{}),
			},
			want: `header x-b {"type":"string"}
header x-d {"type":"string"}`,
		},
		{
			name: "a transform.request Policy", declares: "$a: String, $b: String, $c: String, $d: String",
			variables: map[string]string{
				"a": `request.headers["x-a"]`, "b": `request.query.b`, "c": `request.query.c`, "d": `request.query.a + request.query.d`,
			},
			policies: []*hub.Resource{
				transform("header", "", set(v1alpha1.TransformRequestTargetHeader, "X-A")),
				transform("query", "", set(v1alpha1.TransformRequestTargetQuery, "b")),
				transform("some", `source.port > 0`, set(v1alpha1.TransformRequestTargetQuery, "d")),
				transform("path", "", set(v1alpha1.TransformRequestTargetPath, "")),
				transform("remove", "", v1alpha1.TransformRequestConfig{Remove: []v1alpha1.TransformRequestRemove{{Target: v1alpha1.TransformRequestTargetQuery, Name: "c"}}}),
			},
			want: `query a! {"type":"string"}
query d {"type":"string"}`,
		},
		{
			name: "a transform.request Policy that writes the body", declares: "$input: NewOrder!, $id: ID!",
			variables: map[string]string{"input": `request.body`, "id": `request.body.id`},
			policies:  []*hub.Resource{transform("by-path", "", set(v1alpha1.TransformRequestTargetBody, "customer")), transform("other", "", v1alpha1.TransformRequestConfig{Body: "{}"})},
			want:      "body {}\nopen body: input\nbody of by-path",
		},
		{
			name: "a Policy that writes a body nobody reads", declares: "$id: ID!",
			variables: map[string]string{"id": `request.pathParams.id`},
			policies:  []*hub.Resource{transform("body", "", v1alpha1.TransformRequestConfig{Body: "{}"})},
			want:      `path id! {"type":"string"}`,
		},
		{
			name: "a Plugin", declares: "$id: ID!",
			variables: map[string]string{"id": `request.query.id`},
			policies:  []*hub.Resource{policy("first", v1alpha1.PolicyTypePlugin, "", json.RawMessage(`{}`)), policy("second", v1alpha1.PolicyTypePlugin, "", nil)},
			want:      "query id! {\"type\":\"string\"}\nplugin first",
		},
	}
	refs := references(t)
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			o := &v1alpha1.GraphQLOperation{Document: "query Q(" + tc.declares + ") { a }", Variables: tc.variables}
			r, err := Of(o, tc.policies, refs)
			if err != nil {
				t.Fatalf("Of = %v", err)
			}
			if got := describe(t, r); got != tc.want {
				t.Errorf("Of =\n%s\nwant\n%s", got, tc.want)
			}
		})
	}
}

// TestOfNestsShallow checks that neither the names of an expression nor the type of a
// variable nests a schema deeper than a Bundle may: what is deeper is any JSON.
func TestOfNestsShallow(t *testing.T) {
	refs := references(t)
	depth := func(n *tree.Node) int {
		b, err := json.Marshal(n.JSONValue())
		if err != nil {
			t.Fatal(err)
		}
		deepest, open := 0, 0
		for _, c := range string(b) {
			switch c {
			case '{', '[':
				open++
				deepest = max(deepest, open)
			case '}', ']':
				open--
			}
		}
		return deepest
	}
	for _, tc := range []struct{ name, declares, source string }{
		{"members", "$a: Int", "request.body" + strings.Repeat(".a", 100)},
		{"lists", "$a: " + strings.Repeat("[", 100) + "Int" + strings.Repeat("]", 100), "request.body.a"},
		{"lists of a member", "$a: " + strings.Repeat("[", 100) + "Int" + strings.Repeat("]", 100), "request.body" + strings.Repeat(".a", 10)},
	} {
		r, err := Of(&v1alpha1.GraphQLOperation{Document: "query (" + tc.declares + ") { a }", Variables: map[string]string{"a": tc.source}}, nil, refs)
		if err != nil {
			t.Fatalf("%s: Of = %v", tc.name, err)
		}
		if n := depth(r.Body.Schema); n < maxDepth || n > 2*maxDepth+2 {
			t.Errorf("%s: the schema nests %d deep, want about %d", tc.name, n, 2*maxDepth)
		}
	}
}

// TestOfBodyWrites checks each way in which a transform.request Policy writes the body.
func TestOfBodyWrites(t *testing.T) {
	refs := references(t)
	o := &v1alpha1.GraphQLOperation{Document: "query ($id: ID!) { a }", Variables: map[string]string{"id": "request.body.id"}}
	for name, c := range map[string]v1alpha1.TransformRequestConfig{
		"body":     {Body: "request.body"},
		"set":      {Set: []v1alpha1.TransformRequestSet{{Target: v1alpha1.TransformRequestTargetBody, Name: "a", ValueExpression: "1"}}},
		"remove":   {Remove: []v1alpha1.TransformRequestRemove{{Target: v1alpha1.TransformRequestTargetBody, Name: "a"}}},
		"arrayOps": {ArrayOps: []v1alpha1.ArrayOp{{}}},
		"replace":  {Replace: []v1alpha1.Replace{{}}},
	} {
		r, err := Of(o, []*hub.Resource{transform("edit", `source.port > 0`, c)}, refs)
		if err != nil {
			t.Fatal(err)
		}
		if got, want := describe(t, r), "body {}\nbody of edit"; got != want {
			t.Errorf("%s: Of = %q, want %q", name, got, want)
		}
	}
}

// TestOfMutation checks that a mutation is told apart, and what is no operation.
func TestOfMutation(t *testing.T) {
	refs := references(t)
	for document, want := range map[string]bool{"{ a }": false, "query { a }": false, "mutation { a }": true} {
		if r, err := Of(&v1alpha1.GraphQLOperation{Document: document}, nil, refs); err != nil || r.Mutation != want || r.Body != nil {
			t.Errorf("Of(%q) = %+v, %v; want Mutation %v", document, r, err, want)
		}
	}
	if _, err := Of(&v1alpha1.GraphQLOperation{Document: "query {"}, nil, refs); err == nil {
		t.Error("a broken document has no error")
	} else if e := (*graphql.Error)(nil); !errors.As(err, &e) {
		t.Errorf("the error of a broken document is a %T: %v", err, err)
	}
	if _, err := Of(&v1alpha1.GraphQLOperation{Document: "query ($a: Int) { a }", Variables: map[string]string{"a": "request."}}, nil, refs); err == nil {
		t.Error("a broken expression has no error")
	}
}
