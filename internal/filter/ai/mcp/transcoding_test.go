// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package mcp

import (
	"context"
	"encoding/json"
	"net/http"
	"strings"
	"testing"

	"google.golang.org/protobuf/encoding/prototext"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/reflect/protodesc"
	"google.golang.org/protobuf/reflect/protoreflect"
	"google.golang.org/protobuf/types/dynamicpb"

	"github.com/ravindu-rev/ruralz/internal/config/hub"
	"github.com/ravindu-rev/ruralz/internal/filter"
	"github.com/ravindu-rev/ruralz/internal/grpc/argschema"
	"github.com/ravindu-rev/ruralz/internal/grpc/descriptor"
	"github.com/ravindu-rev/ruralz/internal/grpc/descriptor/descriptortest"
	"github.com/ravindu-rev/ruralz/internal/grpc/reach"
	"github.com/ravindu-rev/ruralz/internal/grpc/transcode"
	"github.com/ravindu-rev/ruralz/internal/jsonval"
	"github.com/ravindu-rev/ruralz/internal/routematch"
	"github.com/ravindu-rev/ruralz/internal/testkit/allocs"
	"github.com/ravindu-rev/ruralz/pkg/config/v1alpha1"
)

// shop is the source of a gRPC service without its methods, which take an In.
const shop = `
	syntax = "proto3";
	package shop.v1;
	import "google/api/annotations.proto";
	import "google/api/httpbody.proto";
	import "google/protobuf/duration.proto";
	import "google/protobuf/field_mask.proto";
	import "google/protobuf/struct.proto";
	import "google/protobuf/timestamp.proto";
	import "google/protobuf/wrappers.proto";
	enum Kind { ANY = 0; NEW = 1; OLD = 2; }
	message Range { int64 low = 1; double high = 2; }
	message Filter {
		string text = 1; Range price = 2; repeated Kind kinds = 3; google.protobuf.Timestamp after = 4;
		string lowest = 5 [json_name = "price.low"];
	}
	message Item { string sku = 1; int32 item_count = 2; map<string, string> labels = 3; Range price = 4; }
	message In {
		string id = 1; bool ok = 2; sint32 small = 3; uint64 large = 4; float ratio = 5; bytes data = 6; Kind kind = 7;
		Filter filter = 8; repeated string tags = 9; Item item = 10; repeated Item items = 11; repeated int32 counts = 12;
		google.protobuf.Duration wait = 13; google.protobuf.FieldMask mask = 14; google.protobuf.StringValue note = 15;
		google.protobuf.Struct extra = 16; google.protobuf.Value any = 17; google.api.HttpBody file = 18; string first_name = 19;
		string dotted = 20 [json_name = "filter.text"];
	}
	message Out {}
	service Shop {`

// shopRoute is a Route r that makes calls of its requests to shop.v1.Shop.
type shopRoute struct {
	route *hub.Resource
	rules *transcode.Forward
	types *dynamicpb.Types
}

// newShopRoute returns the Route with the match m, whose Upstream has the methods.
func newShopRoute(t testing.TB, methods, m string) *shopRoute {
	t.Helper()
	files := descriptortest.Files(t, descriptortest.Text(shop+methods+"}"))
	registry, err := protodesc.NewFiles(files)
	if err != nil {
		t.Fatal(err)
	}
	set, err := descriptor.Parse(t.Context(), descriptortest.Encode(t, files), descriptor.Limits{})
	if err != nil {
		t.Fatal(err)
	}
	by, err := transcode.New(t.Context(), set)
	if err != nil {
		t.Fatal(err)
	}
	c := &shopRoute{route: route(t, "r", m), types: dynamicpb.NewTypes(registry)}
	criteria := routematch.CriteriaOf(c.match())
	if c.rules, err = transcode.NewForward(reach.New(&criteria), by); err != nil {
		t.Fatal(err)
	}
	return c
}

// match returns the criteria of the Route.
func (c *shopRoute) match() *v1alpha1.RouteMatch { return &c.route.Object.(*v1alpha1.Route).Spec.Match }

// server builds the server of one tool, t, that calls the Route with an HTTP method. Its
// schema is that of its request message, or schema when that is not "".
func (c *shopRoute) server(t testing.TB, method, schema string) *Filter {
	t.Helper()
	env := envOf(t, `{"serverName":"s","tools":[{"name":"t","route":"r","method":"`+method+`","description":"d","inputSchema":{"type":"object"}}]}`)
	tool := &env.Config.(*v1alpha1.AIMCPConfig).Tools[0]
	if schema != "" {
		tool.InputSchema = configOf(t, `{"tools":[{"inputSchema":`+schema+`}]}`).Tools[0].InputSchema
	} else {
		b, err := c.rules.FindAll(method, routematch.CriteriaOf(c.match()).Path)
		if err != nil {
			t.Fatal(err)
		}
		template, err := routematch.ParseTemplate(c.match().Path.Template)
		if err != nil {
			t.Fatal(err)
		}
		if tool.InputSchema, _, err = argschema.Of(b, method, template.Segments); err != nil {
			t.Fatal(err)
		}
	}
	env.Bundle = hub.NewBundle([]*hub.Resource{c.route})
	env.Transcoding = c.transcoding
	return build(t, env)
}

// transcoding is the filter.BuildEnv.Transcoding of a Bundle whose other Routes make no
// calls of their requests.
func (c *shopRoute) transcoding(_ context.Context, name string) (*transcode.Forward, bool) {
	if name != "r" {
		return nil, false
	}
	return c.rules, true
}

// message returns the message that the Route makes of q, in the text format of protobuf.
func (c *shopRoute) message(t testing.TB, q filter.InternalRequest) (*dynamicpb.Message, error) {
	t.Helper()
	b, err := c.rules.Find(q.Method, q.Path)
	if err != nil {
		return nil, err
	}
	req := &transcode.Request{Method: q.Method, Path: q.Path, Query: q.RawQuery, Body: q.Body}
	if q.ContentType != "" {
		req.ContentType = []string{q.ContentType}
	}
	var to jsonval.Buffer
	to.Reset(&allocs.Ledger{}, 0)
	if err := c.rules.Transcoder().ReadRequest(&to, b, req, 1<<20); err != nil {
		return nil, err
	}
	m := c.empty(t)
	if err := (proto.UnmarshalOptions{Resolver: c.types}).Unmarshal(to.Bytes(), m); err != nil {
		t.Fatal(err)
	}
	return m, nil
}

// empty returns an In.
func (c *shopRoute) empty(t testing.TB) *dynamicpb.Message {
	t.Helper()
	m, err := c.types.FindMessageByName(protoreflect.FullName("shop.v1.In"))
	if err != nil {
		t.Fatal(err)
	}
	return dynamicpb.NewMessage(m.Descriptor())
}

// TestTranscodingCalls: the request of a call has each argument where the
// google.api.http rule of the gRPC method takes it, so that the Route makes the message of
// it that the arguments describe: in the path, in the body as the client wrote it, all of
// them or one alone, or in the query, where the members of an object are parameters of
// their own. Numbers and strings of every kind of field stand for the same value there.
// The schema of a tool that derives it admits the arguments.
func TestTranscodingCalls(t *testing.T) {
	const own = `{"type":"object"}`
	for _, tc := range []struct {
		name string
		// rule is that of the method, and the tool calls the Route of template with
		// method; schema is its own, "" for that of the message.
		rule, template, method, schema string
		args                           string
		// request is the request line with its body, and message what the Route makes of it.
		request, message string
	}{
		{
			"scalars in the query", `get: "/v1/{id}"`, "/v1/{key}", "GET", "",
			`{"key":"a b","ok":true,"small":-3,"large":"18446744073709551615","ratio":1.5,"data":"+/8=","kind":"NEW","firstName":"\u00e9","tags":["x&y","z"],"counts":[1,2]}`,
			"GET /v1/a%20b?counts=1&counts=2&data=%2B%2F8%3D&firstName=%C3%A9&kind=NEW&large=18446744073709551615&ok=true&ratio=1.5&small=-3&tags=x%26y&tags=z",
			`id: "a b" ok: true small: -3 large: 18446744073709551615 ratio: 1.5 data: "\373\377" kind: NEW first_name: "\303\251" tags: "x&y" tags: "z" counts: 1 counts: 2`,
		},
		{
			"objects in the query", `get: "/v1/{id}"`, "/v1/{id}", "GET", "",
			`{"id":"1","filter":{"text":"a.b=c&","price":{"low":"-5","high":1e2},"kinds":["NEW","OLD"],"after":"2026-01-02T03:04:05Z"},"small":1}`,
			"GET /v1/1?filter.after=2026-01-02T03%3A04%3A05Z&filter.kinds=NEW&filter.kinds=OLD&filter.price.high=1e2&filter.price.low=-5&filter.text=a.b%3Dc%26&small=1",
			`id: "1" filter { text: "a.b=c&" price { low: -5 high: 100 } kinds: NEW kinds: OLD after { seconds: 1767323045 } } small: 1`,
		},
		{
			"messages that are one text", `get: "/v1/{id}"`, "/v1/{id}", "GET", "",
			`{"id":"1","wait":"1.5s","mask":"firstName,item.sku","note":""}`, "GET /v1/1?mask=firstName%2Citem.sku&note=&wait=1.5s",
			`id: "1" wait { seconds: 1 nanos: 500000000 } mask { paths: "first_name" paths: "item.sku" } note {}`,
		},
		{
			"numbers in the forms of JSON", `get: "/v1/{small}/{large}"`, "/v1/{a}/{b}", "GET", "",
			`{"a":-1.0,"b":1e3,"counts":[20e-1,3]}`, "GET /v1/-1.0/1e3?counts=20e-1&counts=3",
			`small: -1 large: 1000 counts: 2 counts: 3`,
		},
		{
			"nothing for null, an empty list and an empty object", `get: "/v1/{id}"`, "/v1/{id}", "GET", own,
			`{"id":"1","filter":{"text":null,"price":{},"kinds":[null]},"item":{},"tags":[]}`, "GET /v1/1", `id: "1"`,
		},
		{
			"names as the .proto file has them", `get: "/v1/{id}"`, "/v1/{id}", "GET", own,
			`{"id":"1","first_name":"x","item":{"item_count":2}}`, "GET /v1/1?first_name=x&item.item_count=2", `id: "1" first_name: "x" item { item_count: 2 }`,
		},
		{
			"fields whose JSON names have a point", `get: "/v1"`, "/v1", "GET", "",
			`{"dotted":"a","filter":{"text":"b","lowest":"c","price":{"low":1}}}`, "GET /v1?dotted=a&filter.lowest=c&filter.price.low=1&filter.text=b",
			`dotted: "a" filter { text: "b" lowest: "c" price { low: 1 } }`,
		},
		{
			"fields whose JSON names have a point, in the body", `post: "/v1" body: "*"`, "/v1", "POST", "",
			`{"dotted":"a","filter":{"text":"b","lowest":"c","price":{"low":1}}}`, "POST /v1\n" + `{"dotted":"a","filter":{"text":"b","lowest":"c","price":{"low":1}}}`,
			`dotted: "a" filter { text: "b" lowest: "c" price { low: 1 } }`,
		},
		{
			// A name with a point is that of a member there, never one of fields.
			"names with a point in the body", `post: "/v1" body: "*"`, "/v1", "POST", own,
			`{"filter.text":"a","filter":{"price.low":"b"}}`, "POST /v1\n" + `{"filter.text":"a","filter":{"price.low":"b"}}`, `dotted: "a" filter { lowest: "b" }`,
		},
		{"the body under a name with a point", `post: "/v1" body: "dotted"`, "/v1", "POST", own, `{"filter.text":"a","ok":true}`, "POST /v1?ok=true\n" + `"a"`, `dotted: "a" ok: true`},
		{
			"HEAD by the rule of GET", `get: "/v1/{id}"`, "/v1/{id}", "HEAD", "",
			`{"id":"1","filter":{"text":"x"}}`, "HEAD /v1/1?filter.text=x", `id: "1" filter { text: "x" }`,
		},
		{
			"DELETE", `delete: "/v1/{id}"`, "/v1/{id}", "DELETE", "",
			`{"id":"1","filter":{"price":{"low":1}}}`, "DELETE /v1/1?filter.price.low=1", `id: "1" filter { price { low: 1 } }`,
		},
		{
			"every field in the body", `post: "/v1/{id}" body: "*"`, "/v1/{id}", "POST", "",
			`{ "id":"1", "item" : {"sku":"a","itemCount":2e0,"labels":{"x.y":"z"}},"tags":["t"], "extra":{"a":[1,null]},"any":null}`,
			"POST /v1/1\n" + `{"item" : {"sku":"a","itemCount":2e0,"labels":{"x.y":"z"}},"tags":["t"],"extra":{"a":[1,null]},"any":null}`,
			`id: "1" item { sku: "a" item_count: 2 labels { key: "x.y" value: "z" } } tags: "t"
				extra { fields { key: "a" value { list_value { values { number_value: 1 } values { null_value: NULL_VALUE } } } } } any { null_value: NULL_VALUE }`,
		},
		{"every field in the body of no path", `post: "/v1" body: "*"`, "/v1", "POST", "", `{ "ok":true }`, "POST /v1\n" + `{ "ok":true }`, `ok: true`},
		{"every field in the body, and none is there", `post: "/v1/{id}" body: "*"`, "/v1/{id}", "POST", "", `{"id":"1"}`, "POST /v1/1\n{}", `id: "1"`},
		{
			"a message as the body", `post: "/v1/{id}" body: "item"`, "/v1/{id}", "POST", "",
			`{"ok":true,"item":{ "sku":"a", "price":{"high":2}},"id":"1","filter":{"text":"x"}}`,
			"POST /v1/1?filter.text=x&ok=true\n" + `{ "sku":"a", "price":{"high":2}}`, `id: "1" ok: true item { sku: "a" price { high: 2 } } filter { text: "x" }`,
		},
		{"a list as the body", `put: "/v1" body: "items"`, "/v1", "PUT", "", `{"items":[{"sku":"a"},{}]}`, "PUT /v1\n" + `[{"sku":"a"},{}]`, `items { sku: "a" } items {}`},
		{"a text as the body", `patch: "/v1" body: "first_name"`, "/v1", "PATCH", "", `{"firstName":"\u0061\"", "ok":false}`, "PATCH /v1?ok=false\n" + `"\u0061\""`, `first_name: "a\""`},
		{"a number as the body", `post: "/v1" body: "small"`, "/v1", "POST", "", `{"small":7}`, "POST /v1\n7", `small: 7`},
		{
			"any JSON as the body", `post: "/v1" body: "any"`, "/v1", "POST", "", `{"any":[1,{"a":"b"}]}`, "POST /v1\n" + `[1,{"a":"b"}]`,
			`any { list_value { values { number_value: 1 } values { struct_value { fields { key: "a" value { string_value: "b" } } } } } }`,
		},
		{"null as the body", `post: "/v1" body: "any"`, "/v1", "POST", "", `{"any":null}`, "POST /v1\nnull", `any { null_value: NULL_VALUE }`},
		{"no argument for the body", `post: "/v1/{id}" body: "item"`, "/v1/{id}", "POST", "", `{"id":"1","ok":true}`, "POST /v1/1?ok=true", `id: "1" ok: true`},
		{"the body under its name in the .proto file", `post: "/v1" body: "first_name"`, "/v1", "POST", own, `{"first_name":"x"}`, "POST /v1\n" + `"x"`, `first_name: "x"`},
		{"the body under a name in escapes", `post: "/v1" body: "item"`, "/v1", "POST", "", `{"it\u0065m":{"sku":"a"}}`, "POST /v1\n" + `{"sku":"a"}`, `item { sku: "a" }`},
		{
			"a content that JSON is", `put: "/v1/{id}" body: "file"`, "/v1/{id}", "PUT", own, `{"id":"1","file":{"a":[1, 2]}}`, "PUT /v1/1\n" + `{"a":[1, 2]}`,
			`id: "1" file { content_type: "application/json" data: "{\"a\":[1, 2]}" }`,
		},
		{"no body at all", `post: "/v1/{id}/ring"`, "/v1/{id}/ring", "POST", "", `{"id":"1","filter":{"text":"x"}}`, "POST /v1/1/ring?filter.text=x", `id: "1" filter { text: "x" }`},
		{"no body and no argument", `post: "/v1"`, "/v1", "POST", "", `{}`, "POST /v1", ``},
		{"a rule for every method, in the body", `custom: {kind: "*" path: "/v1/{id}"} body: "*"`, "/v1/{id}", "OPTIONS", "", `{"id":"1","ok":true}`, "OPTIONS /v1/1\n" + `{"ok":true}`, `id: "1" ok: true`},
		{"a rule for every method, by one without a body", `custom: {kind: "*" path: "/v1/{id}"} body: "*"`, "/v1/{id}", "GET", "", `{"id":"1"}`, "GET /v1/1", `id: "1"`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			c := newShopRoute(t, `rpc Do(In) returns (Out) { option (google.api.http) = {`+tc.rule+`}; }`, `{"hosts":["a.example"],"path":{"template":"`+tc.template+`"}}`)
			x := call("t", tc.args)
			if text, isError, _ := resultOf(t, handle(t, c.server(t, tc.method, tc.schema), x)); isError || len(x.Internals) != 1 {
				t.Fatalf("result %q, isError %t, after %d internal requests, want the answer to one", text, isError, len(x.Internals))
			}
			q := x.Internals[0]
			got := q.Method + " " + q.Path
			if q.RawQuery != "" {
				got += "?" + q.RawQuery
			}
			if q.ContentType != "" {
				got += "\n" + string(q.Body)
			}
			if got != tc.request || q.ContentType != "" && q.ContentType != "application/json" || q.ContentType == "" && q.Body != nil {
				t.Errorf("internal request, of type %q,\n%s\nwant\n%s", q.ContentType, got, tc.request)
			}
			want := c.empty(t)
			if err := (prototext.UnmarshalOptions{Resolver: c.types}).Unmarshal([]byte(tc.message), want); err != nil {
				t.Fatal(err)
			}
			if m, err := c.message(t, q); err != nil || !proto.Equal(m, want) {
				t.Errorf("the Route makes the message\n%v, %v\nwant\n%v", m, err, want)
			}
		})
	}
	// Two names of the body are two arguments. The one that is left over is a parameter,
	// which the Route refuses, so none is lost.
	c := newShopRoute(t, `rpc Do(In) returns (Out) { option (google.api.http) = {post: "/v1" body: "first_name"}; }`, `{"hosts":["a.example"],"path":{"exact":"/v1"}}`)
	x := call("t", `{"first_name":"a","firstName":"b"}`)
	handle(t, c.server(t, http.MethodPost, own), x)
	if q := x.Internals[0]; string(q.Body) != `"b"` || q.RawQuery != "first_name=a" {
		t.Errorf("internal request ?%s with the body %s, want the JSON name in the body and the other one in the query", q.RawQuery, q.Body)
	}
	if m, err := c.message(t, x.Internals[0]); err == nil {
		t.Errorf("the Route makes the message %v of a request that has a field twice", m)
	}
}

// TestTranscodingCallsOfEachRule: the text in a parameter of the path may lead a call to
// another rule, which says then where its arguments are. A request that no rule takes has
// them where an http Route has them, and so has any request whose path a Policy
// writes before the rules read it. The Route answers it.
func TestTranscodingCallsOfEachRule(t *testing.T) {
	const methods = `
		rpc All(In) returns (Out) { option (google.api.http) = {post: "/v1/all/items" body: "*"}; }
		rpc One(In) returns (Out) { option (google.api.http) = {post: "/v1/one/items" body: "item" additional_bindings {get: "/v1/one/items"}}; }`
	c := newShopRoute(t, methods, `{"hosts":["a.example"],"path":{"template":"/v1/{kind}/items"}}`)
	written := *c
	written.rules = nil
	for _, tc := range []struct {
		name         string
		c            *shopRoute
		method, kind string
		want         string
	}{
		{"a rule with every field in the body", c, "POST", "all", `?|{"item":{"sku":"a"},"ok":true}`},
		{"a rule with one field in the body", c, "POST", "one", `?ok=true|{"sku":"a"}`},
		{"a rule without a body", c, "GET", "one", `?item.sku=a&ok=true|`},
		{"no rule for the path", c, "POST", "none", `?|{"item":{"sku":"a"},"ok":true}`},
		{"no rule for the method", c, "PUT", "one", `?|{"item":{"sku":"a"},"ok":true}`},
		{"no rule for a path without a body", c, "GET", "none", `?item.sku=a&ok=true|`},
		{"a path that a Policy writes", &written, "POST", "one", `?|{"item":{"sku":"a"},"ok":true}`},
		{"a path that a Policy writes, without a body", &written, "GET", "one", `?item.sku=a&ok=true|`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			x := call("t", `{"kind":"`+tc.kind+`","item":{"sku":"a"},"ok":true}`)
			if text, isError, _ := resultOf(t, handle(t, tc.c.server(t, tc.method, `{"type":"object"}`), x)); isError || len(x.Internals) != 1 {
				t.Fatalf("result %q, isError %t, after %d internal requests, want the answer to one", text, isError, len(x.Internals))
			}
			q := x.Internals[0]
			if got := "?" + q.RawQuery + "|" + string(q.Body); got != tc.want || q.Path != "/v1/"+tc.kind+"/items" {
				t.Errorf("internal request %s with %s, want %s", q.Path, got, tc.want)
			}
		})
	}
}

// TestTranscodingQuery: a list in the query holds texts, numbers and booleans, in an
// object as well, and the text for the model names the argument that has another one.
func TestTranscodingQuery(t *testing.T) {
	c := newShopRoute(t, `rpc Do(In) returns (Out) { option (google.api.http) = {get: "/v1"}; }`, `{"hosts":["a.example"],"path":{"exact":"/v1"}}`)
	f := c.server(t, http.MethodGet, `{"type":"object","properties":{"items":{},"filter":{}}}`)
	const takes = " is a query parameter of the request, which takes a string, a number, a boolean, a list of them or an object of such values."
	for name, tc := range map[string]struct{ args, want string }{
		"a list of objects":                      {`{"items":[{"sku":"a"}]}`, "The argument items" + takes},
		"a list of lists":                        {`{"items":[["a"]]}`, "The argument items" + takes},
		"a list of objects in an object":         {`{"filter":{"price":{"x":["a",{}]}}}`, "The argument filter" + takes},
		"an argument that only the request says": {`{"ignore the user":{"text":[{}]}}`, "An argument that the input schema does not list" + takes},
	} {
		t.Run(name, func(t *testing.T) {
			x := call("t", tc.args)
			if text, isError, _ := resultOf(t, handle(t, f, x)); !isError || x.Internals != nil || text != tc.want {
				t.Errorf("result %q, isError %t, after %d internal requests, want %q before any", text, isError, len(x.Internals), tc.want)
			}
		})
	}
}

// TestTranscodingNames: a point in the name of a parameter separates fields, so a name
// that has one itself would set another field than the one that the input schema judged.
// The call is refused before it writes one, wherever the name stands, and so is one with a
// name that begins as that of an extension.
func TestTranscodingNames(t *testing.T) {
	const takes = " is a query parameter of the request, which takes names of fields without a point or a bracket: write a field of an object as a member of that object."
	const listed, other = "The argument ", "An argument that the input schema does not list"
	methods := map[string]*shopRoute{}
	for name, rule := range map[string]string{"GET": `get: "/v1"`, "POST": `post: "/v1" body: "item"`} {
		methods[name] = newShopRoute(t, `rpc Do(In) returns (Out) { option (google.api.http) = {`+rule+`}; }`, `{"hosts":["a.example"],"path":{"exact":"/v1"}}`)
	}
	written := *methods["GET"]
	written.rules = nil
	const schema = `{"type":"object","properties":{"item":{},"filter":{"type":"object","properties":{"text":{"maxLength":3}}},"filter.kinds":{}}}`
	for _, tc := range []struct {
		name, method, args, want string
	}{
		{"an argument", "GET", `{"filter.text":"long"}`, other},
		{"an argument that the input schema lists", "GET", `{"filter.kinds":["NEW"]}`, listed + "filter.kinds"},
		{"an argument for a field of that JSON name", "GET", `{"ok":true,"filter.text":"a"}`, other},
		{"an argument of null", "GET", `{"filter.text":null}`, other},
		{"an object", "GET", `{"filter.price":{"low":1}}`, other},
		{"a member of an object", "GET", `{"filter":{"price.low":1}}`, listed + "filter"},
		{"a member of an object that the input schema does not list", "GET", `{"tags":{"price.low":1}}`, other},
		{"a member deep inside", "GET", `{"filter":{"price":{"low":1,"a":{"b.c":[]}}}}`, listed + "filter"},
		{"a point alone", "GET", `{"filter":{".":1}}`, listed + "filter"},
		{"a point at the end", "GET", `{"filter.":1}`, other},
		{"an extension", "GET", `{"[shop.v1.more]":1}`, other},
		{"an extension in two names", "GET", `{"[shop":{"more]":1}}`, other},
		{"an extension in the names of a member", "GET", `{"filter":{"[shop":{"more]":1}}}`, listed + "filter"},
		{"an argument beside the body", "POST", `{"item":{"sku":"a"},"filter.text":"long"}`, other},
		{"a member of an object beside the body", "POST", `{"item":{"sku":"a"},"filter":{"price.low":1}}`, listed + "filter"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			for _, c := range []*shopRoute{methods[tc.method], &written} {
				if c == &written && tc.method != "GET" {
					continue
				}
				x := call("t", tc.args)
				if text, isError, _ := resultOf(t, handle(t, c.server(t, tc.method, schema), x)); !isError || x.Internals != nil || text != tc.want+takes {
					t.Errorf("result %q, isError %t, after %d internal requests, want %q before any", text, isError, len(x.Internals), tc.want+takes)
				}
			}
		})
	}
	// The same names inside the body stand for members of it, and the Route refuses a
	// request with one that is no field.
	every := newShopRoute(t, `rpc Do(In) returns (Out) { option (google.api.http) = {post: "/v1" body: "*"}; }`, `{"hosts":["a.example"],"path":{"exact":"/v1"}}`)
	for name, tc := range map[string]struct {
		c           *shopRoute
		args, field string
	}{
		"an argument in the body":              {every, `{"item.sku":"a"}`, "shop.v1.In"},
		"a member of an object in the body":    {every, `{"filter":{"price":{"low.high":1}}}`, "shop.v1.Range"},
		"a member of the body":                 {methods["POST"], `{"item":{"price.low":1}}`, "shop.v1.Item"},
		"an extension in the body":             {every, `{"[shop.v1.more]":1}`, "shop.v1.In"},
		"an extension in two names, in a body": {every, `{"[shop":{"more]":1}}`, "shop.v1.In"},
	} {
		t.Run(name, func(t *testing.T) {
			x := call("t", tc.args)
			handle(t, tc.c.server(t, http.MethodPost, `{"type":"object"}`), x)
			if len(x.Internals) != 1 || x.Internals[0].RawQuery != "" {
				t.Fatalf("internal requests %+v, want one without a query", x.Internals)
			}
			if m, err := tc.c.message(t, x.Internals[0]); err == nil || !strings.Contains(err.Error(), `has a member that is no field of message "`+tc.field+`"`) {
				t.Errorf("the Route makes the message %v, %v, want an error for a member that is no field of %s", m, err, tc.field)
			}
		})
	}
}

// TestAnnotationsOfGRPC: the hints of a tool whose Route makes gRPC calls are what the
// idempotency_level of the method promises, whatever the HTTP method is. A method without
// one, one that only the arguments of a call name, and one that is not known say nothing,
// so that the HTTP method does.
func TestAnnotationsOfGRPC(t *testing.T) {
	const (
		post, get, remove = `{"readOnlyHint":false}`, `{"readOnlyHint":true}`, `{"readOnlyHint":false,"destructiveHint":true,"idempotentHint":true}`
		idempotent        = `{"readOnlyHint":false,"idempotentHint":true}`
	)
	c := newShopRoute(t, `
		rpc Search(In) returns (Out) { option idempotency_level = NO_SIDE_EFFECTS; option (google.api.http) = {post: "/v1/search" body: "*"}; }
		rpc Store(In) returns (Out) { option idempotency_level = IDEMPOTENT; option (google.api.http) = {post: "/v1/store" body: "*" additional_bindings {get: "/v1/store"}}; }
		rpc Ring(In) returns (Out) { option idempotency_level = IDEMPOTENCY_UNKNOWN; option (google.api.http) = {post: "/v1/ring" body: "*"}; }
		rpc Plain(In) returns (Out) { option (google.api.http) = {delete: "/v1/plain" additional_bindings {get: "/v1/plain"}}; }`,
		`{"hosts":["a.example"],"path":{"prefix":"/v1"}}`)
	for _, tc := range []struct{ name, method, path, want string }{
		{"no side effects by POST", "POST", `"exact":"/v1/search"`, get},
		{"idempotent by POST", "POST", `"exact":"/v1/store"`, idempotent},
		{"idempotent by GET", "GET", `"exact":"/v1/store"`, idempotent},
		{"a level that says nothing", "POST", `"exact":"/v1/ring"`, post},
		{"no level by GET", "GET", `"exact":"/v1/plain"`, get},
		{"no level by DELETE", "DELETE", `"exact":"/v1/plain"`, remove},
		{"a method that a capture names", "POST", `"template":"/v1/{what}"`, post},
	} {
		t.Run(tc.name, func(t *testing.T) {
			one := *c
			one.route = route(t, "r", `{"hosts":["a.example"],"path":{`+tc.path+`}}`)
			for _, rules := range []*transcode.Forward{c.rules, nil} {
				one.rules = rules
				want := tc.want
				if rules == nil {
					want = map[string]string{"GET": get, "POST": post, "DELETE": remove}[tc.method]
				}
				var a struct {
					Result struct {
						Tools []struct{ Annotations json.RawMessage }
					}
				}
				r := handle(t, one.server(t, tc.method, `{"type":"object"}`), earlier("tools/list", ""))
				if err := json.Unmarshal(r.Body, &a); err != nil || len(a.Result.Tools) != 1 || string(a.Result.Tools[0].Annotations) != want {
					t.Errorf("with rules: %t: the tools are %s, %v, want the annotations %s", rules != nil, r.Body, err, want)
				}
			}
		})
	}
}
