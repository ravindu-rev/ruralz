// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package export

import (
	"context"
	"crypto/sha256"
	"errors"
	"fmt"
	"maps"
	"slices"
	"strings"
	"testing"

	"github.com/ravindu-rev/ruralz/internal/grpc/descriptor/descriptortest"
)

// compile returns the descriptor set of the source text, which begins with its package.
func compile(t *testing.T, text string) string {
	t.Helper()
	syntax := `syntax = "proto3";`
	if rest, ok := strings.CutPrefix(text, "proto2 "); ok {
		syntax, text = `syntax = "proto2";`, rest
	}
	return string(descriptortest.Compile(t, descriptortest.Text(syntax+text+`
		import "google/api/annotations.proto"; import "google/api/httpbody.proto"; import "google/protobuf/timestamp.proto";`)))
}

// grpcYAML returns an Upstream that speaks grpc and pins set, which its Bundle has at
// protos/<name>.binpb.
func grpcYAML(name, set string) string {
	return fmt.Sprintf(`apiVersion: ruralz/v1alpha1
kind: Upstream
metadata: {name: %s}
spec:
  protocol: grpc
  endpoints: [{address: "%s.internal:9000"}]
  grpc: {descriptors: {file: protos/%s.binpb, digest: "sha256:%x"}}
`, name, name, name, sha256.Sum256([]byte(set)))
}

// callBundle returns a Bundle with an Upstream of the descriptors of each of sets, by its
// name, and with docs.
func callBundle(sets map[string]string, docs ...string) map[string]string {
	files := map[string]string{}
	for _, name := range slices.Sorted(maps.Keys(sets)) {
		docs = append(docs, grpcYAML(name, sets[name]))
		files["protos/"+name+".binpb"] = sets[name]
	}
	maps.Copy(files, bundleOf(gatewayYAML(""), docs...))
	return files
}

// tell returns the operations of api, each with its operationId and what [describe] says,
// then the types that they refer to and the Skips.
func tell(t *testing.T, api API) []string {
	t.Helper()
	var out []string
	for _, op := range api.Operations {
		text := op.OperationID + ": " + describe(t, op)
		if op.AnyBody {
			text += "\nany body" + map[bool]string{false: "!"}[op.BodyOptional]
		}
		if op.Description != "" {
			text += "\n" + op.Description
		}
		out = append(out, text)
	}
	for _, name := range slices.Sorted(maps.Keys(api.Types)) {
		out = append(out, "type "+name+" "+compact(t, api.Types[name]))
	}
	for _, s := range api.Skips {
		out = append(out, "skip "+s.Route+": "+s.Reason)
	}
	return out
}

// check fails the test unless api is what want tells.
func check(t *testing.T, api API, want ...string) {
	t.Helper()
	if got := tell(t, api); !slices.Equal(got, want) {
		t.Errorf("the export tells\n%s\nwant\n%s", strings.Join(got, "\n"), strings.Join(want, "\n"))
	}
}

const (
	jsonText  = `{"type":"string"}`
	jsonBool  = `{"type":"boolean"}`
	jsonInt32 = `{"maximum":2147483647,"minimum":-2147483648,"type":"integer"}`
)

// TestOperationsOfCalls: a Route that makes gRPC calls has an operation for each HTTP
// method and path that it takes by the rules of its descriptors. Its parameters and its
// body are the fields of the request message that a request can set.
func TestOperationsOfCalls(t *testing.T) {
	const (
		shop = `package shop.v1;
			message Get { string cart_id = 1; bool lines = 2; Range at = 3; } message Range { int32 low = 1; }
			message Add { string cart_id = 1; Line line = 2; bool dry_run = 3; } message Line { string sku = 1; Kind kind = 2; } enum Kind { NEW = 0; OLD = 1; }
			service Carts {
				rpc GetCart(Get) returns (Line) { option (google.api.http) = {get: "/v1/carts/{cart_id}"}; }
				rpc AddLine(Add) returns (Line) { option (google.api.http) = {post: "/v1/carts/{cart_id}/lines" body: "line"}; }
			}`
		byID    = "\npath cartId! " + jsonText
		ofGet   = "\nquery at.low " + jsonInt32 + "\nquery lines " + jsonBool
		ofAdd   = "\nquery dryRun " + jsonBool + "\nbody {\"$ref\":\"#/components/schemas/shop.v1.Line\"}"
		line    = `type shop.v1.Line {"additionalProperties":false,"properties":{"kind":{"$ref":"#/components/schemas/shop.v1.Kind"},"sku":{"type":"string"}},"type":"object"}`
		kinds   = `type shop.v1.Kind {"enum":["NEW","OLD"],"type":"string"}`
		getPost = "    methods: [GET, POST]\n"
	)
	// one is the source of a service with a method Do for each rule, whose message is In.
	one := func(types string, rules ...string) string {
		var out strings.Builder
		text, proto2 := strings.CutPrefix(types, "proto2 ")
		if proto2 {
			out.WriteString("proto2 ")
		}
		out.WriteString("package t; " + text + " message Out {} service S {")
		for i, rule := range rules {
			fmt.Fprintf(&out, "rpc Do%s(In) returns (Out) { option (google.api.http) = {%s}; }", strings.Repeat("Again", i), rule)
		}
		return out.String() + "}"
	}
	id := "message In { string id = 1; }"
	for _, tc := range []struct {
		name, source, match string
		want                []string
	}{
		{
			"the path of one rule", shop, "    path: {template: \"/v1/carts/{cart}\"}\n    methods: [GET]\n",
			[]string{"api: GET /v1/carts/{cart}\npath cart! " + jsonText + ofGet},
		},
		{
			"the paths of all rules under a prefix", shop, "    path: {prefix: /v1/carts}\n" + getPost,
			[]string{"api-GetCart: GET /v1/carts/{cartId}" + byID + ofGet, "api-AddLine: POST /v1/carts/{cartId}/lines" + byID + ofAdd, kinds, line},
		},
		{
			"a Route without a path and methods", shop, "    hosts: [api.shop.example]\n",
			[]string{
				"api-GetCart-get: GET /v1/carts/{cartId}" + byID + ofGet, "api-GetCart-head: HEAD /v1/carts/{cartId}" + byID + ofGet,
				"api-AddLine: POST /v1/carts/{cartId}/lines" + byID + ofAdd, kinds, line,
			},
		},
		{
			// The path sets the field, which no parameter does.
			"an exact path", shop, "    path: {exact: /v1/carts/main}\n    methods: [GET]\n", []string{"api: GET /v1/carts/main" + ofGet},
		},
		{
			"an exact path with braces, in its normalized form", shop, "    path: {exact: \"/v1/carts/{caf\u00e9}\"}\n    methods: [GET]\n",
			[]string{"api: GET /v1/carts/%7Bcaf%C3%A9%7D" + ofGet},
		},
		{
			"a path.regex", one(id, `get: "/v1/a/{id}"`, `get: "/v1/b"`, `get: "/v1/c"`), "    path: {regex: \"/v1/(a/[0-9]+|b)\"}\n    methods: [GET]\n",
			[]string{
				"api: GET /v1/b\nquery id " + jsonText,
				`skip api: the rule "GET /v1/a/{id}" of method "t.S.Do" has no OpenAPI path: match.path.regex says which values it takes`,
			},
		},
		{
			"any number of segments", one(id, `get: "/v1/{id=files/**}"`, `get: "/v1/b"`), "    path: {prefix: /v1}\n    methods: [GET]\n",
			[]string{
				"api: GET /v1/b\nquery id " + jsonText,
				`skip api: the rule "GET /v1/{id=files/**}" of method "t.S.Do" has no OpenAPI path: it takes any number of segments`,
			},
		},
		{
			"any number of segments of which the Route says how many", one(id, `get: "/v1/{id=files/**}"`), "    path: {template: \"/v1/files/{dir}/{file}\"}\n    methods: [GET]\n",
			[]string{"api: GET /v1/files/{dir}/{file}\npath dir! " + jsonText + "\npath file! " + jsonText},
		},
		{
			"a custom verb", one(id, `post: "/v1/{id}:cancel"`), "    path: {template: \"/v1/{order}\"}\n    methods: [POST]\n",
			[]string{"api: POST /v1/{order}:cancel\npath order! " + jsonText},
		},
		{
			// A capture and a field may have one name, and a literal may be no name at all.
			"the names of wildcards", one(`message In { string name = 1; Book book = 2; string odd = 3 [json_name = "a/b"]; int32 shop = 4; } message Book { string own_id = 1; }`,
				`get: "/v1/{name=shelves/*/a%2Cb/*/books/*}/{book.own_id}/{odd}/{shop}/*/*"`), "    methods: [GET]\n",
			[]string{"api: GET /v1/shelves/{shelves}/a%2Cb/{name}/books/{books}/{book.ownId}/{odd}/{shop}/{segment}/{segment-2}\npath shelves! " + jsonText +
				"\npath name! " + jsonText + "\npath books! " + jsonText + "\npath book.ownId! " + jsonText + "\npath odd! " + jsonText + "\npath shop! " + jsonInt32 +
				"\npath segment! " + jsonText + "\npath segment-2! " + jsonText},
		},
		{
			"a capture named like the field in another place", one(`message In { string a = 1; string b = 2; }`, `get: "/v1/{a}/{b}"`),
			"    path: {template: \"/v1/{b}/{a}\"}\n    methods: [GET]\n",
			[]string{"api: GET /v1/{b}/{a}\npath b! " + jsonText + "\npath a! " + jsonText},
		},
		{
			// A body that no request needs is told where HTTP gives it a meaning.
			"a rule for every HTTP method", one("message In { string id = 1; bool ok = 2; }", `custom { kind: "*" path: "/v1/{id}" } body: "ok"`), "    path: {prefix: /v1}\n",
			[]string{
				"api-Do-get: GET /v1/{id}\npath id! " + jsonText, "api-Do-put: PUT /v1/{id}\npath id! " + jsonText + "\nbody " + jsonBool,
				"api-Do-post: POST /v1/{id}\npath id! " + jsonText + "\nbody " + jsonBool, "api-Do-delete: DELETE /v1/{id}\npath id! " + jsonText,
				"api-Do-options: OPTIONS /v1/{id}\npath id! " + jsonText, "api-Do-head: HEAD /v1/{id}\npath id! " + jsonText,
				"api-Do-patch: PATCH /v1/{id}\npath id! " + jsonText + "\nbody " + jsonBool, "api-Do-trace: TRACE /v1/{id}\npath id! " + jsonText,
			},
		},
		{
			"an HTTP method that OpenAPI does not describe", one(id, `custom { kind: "LIST" path: "/v1/a" }`, `custom { kind: "LIST" path: "/v1/b" } additional_bindings { get: "/v1/b" }`),
			"    path: {prefix: /v1}\n",
			[]string{
				"api-DoAgain-get: GET /v1/b\nquery id " + jsonText, "api-DoAgain-head: HEAD /v1/b\nquery id " + jsonText, "skip api: method LIST has no OpenAPI operation",
			},
		},
		{
			"an HTTP method of the Route that OpenAPI does not describe", one("message In {}", `custom { kind: "*" path: "/v1/a" }`, `custom { kind: "*" path: "/v1/b" }`), "    methods: [PURGE, DELETE, LIST]\n",
			[]string{"api-Do: DELETE /v1/a", "api-DoAgain: DELETE /v1/b", "skip api: method LIST has no OpenAPI operation", "skip api: method PURGE has no OpenAPI operation"},
		},
		{
			// No rule takes PURGE, so the Route answers it with 404.
			"an HTTP method that no rule takes", one(id, `get: "/v1/a"`), "    methods: [GET, PURGE]\n", []string{"api: GET /v1/a\nquery id " + jsonText},
		},
		{
			"several paths of one method", one(id, `get: "/v1/a" additional_bindings { get: "/v1/b/{id}" } additional_bindings { post: "/v1/b" body: "*" }`), "    methods: [GET]\n",
			[]string{"api-Do: GET /v1/a\nquery id " + jsonText, "api-Do-2: GET /v1/b/{id}\npath id! " + jsonText},
		},
		{
			"methods that stream and rules behind another one", `package t; message In { string id = 1; string more = 2; } service S {
				rpc Watch(In) returns (stream In) { option (google.api.http) = {get: "/v1/watch/{id}"}; }
				rpc Plain(In) returns (In); rpc Named(In) returns (In) { option (google.api.http) = {get: "/v1/{id}/{more}"}; }
				rpc Special(In) returns (In) { option (google.api.http) = {get: "/v1/{id}/special"}; } }`,
			"    path: {template: \"/v1/{id}/{more}\"}\n    methods: [GET]\n",
			[]string{
				"api-Named: GET /v1/{id}/{more}\npath id! " + jsonText + "\npath more! " + jsonText, "api-Special: GET /v1/{id}/special\npath id! " + jsonText + "\nquery more " + jsonText,
			},
		},
		{
			// Of /v1/watch/special the rule of Watch goes first.
			"paths of methods that stream alone", `package t; message In { string id = 1; } service S {
				rpc Watch(In) returns (stream In) { option (google.api.http) = {get: "/v1/watch/{id}"}; }
				rpc Special(In) returns (In) { option (google.api.http) = {get: "/v1/{id}/special"}; } }`,
			"    path: {exact: /v1/watch/special}\n",
			[]string{
				"skip api: the google.api.http rules that take its requests are those of methods that stream or that not every Upstream has",
			},
		},
		{
			"required fields and a oneof", one(`proto2 message In { required string id = 1; oneof by { string city = 2; string zip = 3; } required Page page = 4; } message Page { required int32 size = 1; }`,
				`get: "/v1/a"`, `post: "/v1/a" body: "page"`), "    path: {exact: /v1/a}\n" + getPost,
			[]string{
				"api-Do: GET /v1/a\nquery city " + jsonText + "\nquery id! " + jsonText + "\nquery page.size! " + jsonInt32 + "\nquery zip " + jsonText + "\nAt most one of city, zip may be set.",
				"api-DoAgain: POST /v1/a\nquery city " + jsonText + "\nquery id! " + jsonText + "\nquery zip " + jsonText +
					"\nbody! {\"$ref\":\"#/components/schemas/t.Page\"}\nAt most one of city, zip may be set.",
				`type t.Page {"additionalProperties":false,"properties":{"size":` + jsonInt32 + `},"required":["size"],"type":"object"}`,
			},
		},
		{
			"a body of any content", one("message In { string id = 1; google.api.HttpBody raw = 2; }", `put: "/v1/{id}" body: "raw"`), "    path: {prefix: /v1}\n    methods: [PUT]\n",
			[]string{"api: PUT /v1/{id}\npath id! " + jsonText + "\nany body"},
		},
		{
			// The query of no request holds it, so nobody misses a parameter.
			"what no request sets", one(`message In { map<string, string> labels = 1; repeated In more = 2; google.protobuf.Timestamp at = 3; }`, `get: "/v1/a"`), "    methods: [GET]\n",
			[]string{`api: GET /v1/a` + "\n" + `query at {"format":"date-time","type":"string"}`},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			v := validated(t, callBundle(map[string]string{"shop": compile(t, tc.source)}, routeYAML("api", tc.match, toUpstream("shop"))))
			check(t, apiOf(t, v), tc.want...)
		})
	}
}

// TestOperationsThatAreTooLarge: a rule whose requests have a larger schema than a tool may
// have is left out, with those of its HTTP methods that are alike, and the others are not.
func TestOperationsThatAreTooLarge(t *testing.T) {
	var fields strings.Builder
	for i := range 4000 {
		fmt.Fprintf(&fields, "string field_with_a_name_long_enough_to_pass_the_limit_of_a_schema_%04d = %d;", i, i+2)
	}
	v := validated(t, callBundle(map[string]string{"shop": compile(t, `package t; message In { string id = 1; `+fields.String()+` } message Small { string id = 1; } service S {
		rpc Large(In) returns (Small) { option (google.api.http) = {get: "/v1/large"}; } rpc Get(Small) returns (Small) { option (google.api.http) = {get: "/v1/small"}; }
		rpc Body(In) returns (Small) { option (google.api.http) = {custom { kind: "*" path: "/v1/body/{id}" } body: "*"}; } }`)},
		routeYAML("api", "    methods: [GET, POST, HEAD, PATCH]\n", toUpstream("shop"))))
	const large = " has no OpenAPI operation: the parameters and the body of its requests have more than 262144 bytes"
	api := apiOf(t, v)
	var ids []string
	for _, op := range api.Operations {
		ids = append(ids, op.OperationID)
	}
	want := []Skip{
		{Route: "api", Reason: `the rule "GET /v1/large" of method "t.S.Large"` + large},
		{Route: "api", Reason: `the rule "* /v1/body/{id}" of method "t.S.Body"` + large},
	}
	if !slices.Equal(ids, []string{"api-Get-get", "api-Get-head", "api-Body-get", "api-Body-head"}) || !slices.Equal(api.Skips, want) {
		t.Errorf("the operations are %q and the Skips %q, want %q", ids, api.Skips, want)
	}
}

// TestCallsOfSeveralUpstreams: the descriptors of the first Upstream say what a request is,
// and a method that another one lacks is no operation.
func TestCallsOfSeveralUpstreams(t *testing.T) {
	const get, put = `rpc Get(In) returns (In) { option (google.api.http) = {get: "/v1/{id}"}; }`, `rpc Put(In) returns (In) { option (google.api.http) = {put: "/v1/{id}"}; }`
	source := func(methods string) string {
		return compile(t, "package t; message In { string id = 1; } service S {"+methods+"}")
	}
	v := validated(t, callBundle(map[string]string{"new": source(get + put), "old": source("rpc Get(In) returns (In);")},
		routeYAML("api", "    methods: [GET, PUT]\n", "  upstreams:\n    - name: new\n    - name: old\n")))
	check(t, apiOf(t, v), "api: GET /v1/{id}\npath id! "+jsonText)
}

// TestCallsThatNoBundleTells: a Route whose Bundle does not tell what its requests call has
// no operation, and says why.
func TestCallsThatNoBundleTells(t *testing.T) {
	set := compile(t, `package t; message In { string id = 1; } service S { rpc Get(In) returns (In) { option (google.api.http) = {get: "/v1/{id}"}; } }`)
	image, _, _ := strings.Cut(grpcYAML("far", set), "{file")
	image += fmt.Sprintf("{image: \"registry.example/far@sha256:%x\"}}\n", sha256.Sum256([]byte(set)))
	strip := policyYAML("strip", "transform.request", "  config: {set: [{target: path, valueExpression: \"request.path.substring(4)\"}]}\n")
	v := validated(t, callBundle(map[string]string{"near": set}, image, strip,
		routeYAML("far", "    hosts: [a.example]\n    methods: [GET]\n", "  upstreams:\n    - name: near\n    - name: far\n"),
		routeYAML("moved", "    hosts: [b.example]\n    path: {prefix: /api}\n", "  policies:\n    - name: strip\n"+toUpstream("near")),
		routeYAML("near", "    hosts: [c.example]\n    methods: [GET]\n", toUpstream("near")),
	))
	check(t, apiOf(t, v), "near: GET /v1/{id}\npath id! "+jsonText,
		`skip far: the descriptors of Upstream "far" are an image, which the export does not fetch`,
		`skip moved: transform.request Policy "strip" writes the path of its requests, which says what method they call`)
}

// TestCallsOnSharedPaths: OpenAPI has one path of a hierarchy, whose captures have the names
// of the operation that came first, of the same Route or of another one. A path and a
// method that an earlier Route has is a Skip, one for all of them that one Route has.
func TestCallsOnSharedPaths(t *testing.T) {
	set := compile(t, `package t; message In { int32 number = 1; string name = 2; } service S {
		rpc Get(In) returns (In) { option (google.api.http) = {get: "/v1/{number}"}; } rpc Put(In) returns (In) { option (google.api.http) = {put: "/v1/{name}"}; }
		rpc Drop(In) returns (In) { option (google.api.http) = {delete: "/v1/{number}/items/{name}"}; } }`)
	number, name := "\nquery number "+jsonInt32, "\nquery name "+jsonText
	v := validated(t, callBundle(map[string]string{"shop": set}, upstreamYAML("orders", "http"),
		routeYAML("a", "    path: {template: \"/v1/{order}/items/{item}\"}\n    methods: [DELETE, GET]\n", toUpstream("orders")),
		routeYAML("b", "    hosts: [b.example]\n    methods: [GET, PUT]\n", toUpstream("shop")),
		routeYAML("c", "    hosts: [c.example]\n    methods: [GET, PUT, DELETE]\n", toUpstream("shop")),
	))
	check(t, apiOf(t, v),
		"a-get: GET /v1/{order}/items/{item}\npath order! "+jsonText+"\npath item! "+jsonText, "a-delete: DELETE /v1/{order}/items/{item}\npath order! "+jsonText+"\npath item! "+jsonText,
		"b-Get: GET /v1/{number}\npath number! "+jsonInt32+name, "b-Put: PUT /v1/{number}\npath number! "+jsonText+number,
		`skip c: GET /v1/{number} and 1 more are already exported by Route "b"`, `skip c: DELETE /v1/{number}/items/{name} is already exported by Route "a"`,
	)
}

// TestCallTypes: a type of the descriptors has its schema once under its full name. All
// types of a set that has another type of a name have a number behind theirs, so that each
// one refers to its own.
func TestCallTypes(t *testing.T) {
	source := func(pkg, money, more string) string {
		return `package ` + pkg + `; message In { shop.Money price = 1; } service S { rpc Do(In) returns (In) { option (google.api.http) = {post: "/` + pkg + `" body: "*"}; }` + more + ` }
			` + "\nimport \"money.proto\";" + money
	}
	set := func(pkg, money, more string) string {
		text := `syntax = "proto3"; import "google/api/annotations.proto"; ` + source(pkg, "", more)
		return string(descriptortest.Compile(t, descriptortest.Source{Name: "money.proto", Text: `syntax = "proto3"; package shop; message Money { ` + money + ` } message Unused { string id = 1; }`},
			descriptortest.Source{Name: "api.proto", Text: text}))
	}
	const units, cents = "int32 units = 1;", "int32 cents = 1;"
	names := []string{"a", "b", "c", "d", "e"}
	sets := map[string]string{
		"a": set("a", units, ""), "b": set("b", cents, ""), "c": set("c", units, ""), "d": set("d", cents, ""), "e": set("e", "bool free = 1;", ""),
	}
	var docs []string
	for _, name := range names {
		docs = append(docs, routeYAML(name, "    path: {exact: /"+name+"}\n    methods: [POST]\n", toUpstream(name)))
	}
	api := apiOf(t, validated(t, callBundle(sets, docs...)))
	ref := func(name string) string { return `{"$ref":"#/components/schemas/` + name + `"}` }
	in := func(name, money string) string {
		return "type " + name + ` {"additionalProperties":false,"properties":{"price":` + ref(money) + `},"type":"object"}`
	}
	money := func(name, field, schema string) string {
		return "type " + name + ` {"additionalProperties":false,"properties":{"` + field + `":` + schema + `},"type":"object"}`
	}
	check(t, api,
		"a: POST /a\nbody "+ref("a.In"), "b: POST /b\nbody "+ref("b.In-2"), "c: POST /c\nbody "+ref("c.In"), "d: POST /d\nbody "+ref("d.In-2"), "e: POST /e\nbody "+ref("e.In-3"),
		in("a.In", "shop.Money"), in("b.In-2", "shop.Money-2"), in("c.In", "shop.Money"), in("d.In-2", "shop.Money-2"), in("e.In-3", "shop.Money-3"),
		money("shop.Money", "units", jsonInt32), money("shop.Money-2", "cents", jsonInt32), money("shop.Money-3", "free", jsonBool),
	)
}

// TestCallsAreBounded: the operations that make gRPC calls have a limit together, from which
// on no Route has one more, and other Routes have theirs.
func TestCallsAreBounded(t *testing.T) {
	set := compile(t, `package t; message In { string id = 1; } service S {
		rpc A(In) returns (In) { option (google.api.http) = {get: "/v1/a"}; } rpc B(In) returns (In) { option (google.api.http) = {get: "/v1/b"}; }
		rpc C(In) returns (In) { option (google.api.http) = {get: "/v1/c"}; } }`)
	v := validated(t, callBundle(map[string]string{"shop": set}, upstreamYAML("orders", "http"),
		routeYAML("a", "    methods: [GET]\n    hosts: [a.example]\n", toUpstream("shop")),
		routeYAML("b", "    methods: [HEAD]\n    hosts: [b.example]\n", toUpstream("shop")),
		routeYAML("c", "    methods: [GET]\n    path: {exact: /c}\n", toUpstream("orders")),
	))
	p, err := sharedPipeline()
	if err != nil {
		t.Fatal(err)
	}
	// Each operation counts callBytes and the bytes of its only parameter.
	api, err := collect(t.Context(), v, p.CEL(), 2*callBytes+100)
	if err != nil {
		t.Fatal(err)
	}
	id := "\nquery id " + jsonText
	check(t, api, "a-A: GET /v1/a"+id, "a-B: GET /v1/b"+id, "c: GET /c",
		"skip a: its operations from GET /v1/c on are left out: those of all Routes to grpc Upstreams have more than 16 MiB",
		"skip b: its operations from HEAD /v1/a on are left out: those of all Routes to grpc Upstreams have more than 16 MiB")
}

// TestOperationsUnderAnEndedContext: a run that has ended has no document.
func TestOperationsUnderAnEndedContext(t *testing.T) {
	ctx, cancel := context.WithCancel(t.Context())
	v := validated(t, callBundle(map[string]string{"shop": compile(t, `package t; message In {} service S { rpc A(In) returns (In) { option (google.api.http) = {get: "/v1/a"}; } }`)},
		routeYAML("a", "    methods: [GET]\n", toUpstream("shop"))))
	cancel()
	if api, err := Operations(ctx, v, nil); !errors.Is(err, context.Canceled) || api.Operations != nil || api.Skips != nil {
		t.Errorf("Operations() = %+v, %v; want the error of the context alone", api, err)
	}
}

// shelfBundle is the Bundle of the golden files of gRPC methods. Its Route library sends
// what an API with several methods has under /v1 to the Upstream library, and loans the
// calls of one of them on a host of its own.
func shelfBundle(t *testing.T) map[string]string {
	t.Helper()
	set := compile(t, `package library.v1;
		service Books {
			rpc ListBooks(ListBooksRequest) returns (Book) { option (google.api.http) = {get: "/v1/{parent=shelves/*}/books"}; }
			rpc GetBook(GetBookRequest) returns (Book) { option (google.api.http) = {get: "/v1/{name=shelves/*/books/*}"}; }
			rpc CreateBook(CreateBookRequest) returns (Book) { option (google.api.http) = {post: "/v1/{parent=shelves/*}/books" body: "book"}; }
			rpc LendBook(LendBookRequest) returns (Book) { option (google.api.http) = {post: "/v1/books/{book_id}:lend" body: "*"}; }
			rpc PutCover(PutCoverRequest) returns (Book) { option (google.api.http) = {put: "/v1/books/{book_id}/cover" body: "cover"}; }
			rpc GetFile(GetBookRequest) returns (Book) { option (google.api.http) = {get: "/v1/files/{name=**}"}; }
			rpc WatchBooks(ListBooksRequest) returns (stream Book) { option (google.api.http) = {get: "/v1/books:watch"}; }
		}
		message ListBooksRequest { string parent = 1; int32 page_size = 2; Filter filter = 3; repeated Genre genres = 4; }
		message Filter { google.protobuf.Timestamp since = 1; oneof by { string author = 2; string isbn = 3; } }
		message GetBookRequest { string name = 1; }
		message CreateBookRequest { string parent = 1; Book book = 2; bool validate_only = 3; }
		message LendBookRequest { string book_id = 1; string reader = 2; google.protobuf.Timestamp until = 3; }
		message PutCoverRequest { string book_id = 1; google.api.HttpBody cover = 2; }
		message Book { string title = 1; Genre genre = 2; repeated Book sequels = 3; }
		enum Genre { GENRE_UNSPECIFIED = 0; NOVEL = 1; POEMS = 2; }`)
	return callBundle(map[string]string{"library": set},
		routeYAML("library", "    path: {prefix: /v1}\n    methods: [GET, POST, PUT]\n", toUpstream("library")),
		routeYAML("loans", "    hosts: [loans.example]\n    path: {template: \"/v1/books/{book}\"}\n    methods: [POST]\n", toUpstream("library")),
	)
}

// TestCallGolden pins both documents for gRPC methods: their paths, parameters and bodies,
// and in the OpenAPI document the types of the messages.
func TestCallGolden(t *testing.T) {
	v := validated(t, shelfBundle(t))
	api := apiOf(t, v)
	golden(t, "openapi-calls.yaml", encodeYAML(t, OpenAPI(v, api)))
	out, err := Postman(v, api.Operations)
	if err != nil {
		t.Fatal(err)
	}
	golden(t, "postman-calls.json", string(out))
}
