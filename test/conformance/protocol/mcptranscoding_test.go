// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

//go:build integration

package protocol

import (
	"encoding/json"
	"fmt"
	"maps"
	"net/http"
	"reflect"
	"slices"
	"strings"
	"testing"

	"google.golang.org/grpc/codes"

	"github.com/ravindu-rev/ruralz/internal/grpc/descriptor/descriptortest"
	"github.com/ravindu-rev/ruralz/internal/testkit/mcpclient"
)

// Hosts of the Routes behind the tools of callingBundle, beside toolHost.
const (
	// keyedHost asks for a key of its own, and lostHost has the shop end each call with
	// NOT_FOUND.
	keyedHost = "keyed.conformance.test"
	lostHost  = "lost.conformance.test"
)

// toolSet returns the descriptors of the service Tools of the shop, whose methods have
// paths of the Routes behind the tools. The message Size has the field more too.
func toolSet(t testing.TB, more string) []byte {
	t.Helper()
	return descriptortest.Compile(t, descriptortest.Source{Name: "tools.proto", Text: `
		syntax = "proto3";
		package ` + shopPackage + `;
		import "google/api/annotations.proto";
		import "google/protobuf/wrappers.proto";
		message Item {
			string name = 1;
			int64 count = 2;
			bytes blob = 3;
			repeated string tags = 4;
			repeated Item parts = 5;
			Size size = 6;
			string shelf_mark = 7 [json_name = "size.unit"];
		}
		message Size {
			int32 width = 1;
			string unit = 2;
			` + more + `
		}
		service Tools {
			rpc ` + mGet + `(Item) returns (Item) {
				option idempotency_level = NO_SIDE_EFFECTS;
				option (google.api.http) = {get: "/tools/{name}/item"};
			}
			rpc ` + mPut + `(Item) returns (Item) {
				option idempotency_level = IDEMPOTENT;
				option (google.api.http) = {
					put: "/tools/{name}/item" body: "*"
					additional_bindings {post: "/tools/{name}/parts" body: "parts"}
				};
			}
			rpc Drop(Item) returns (Item) { option (google.api.http) = {delete: "/tools/{name}/item"}; }
		}`})
}

// callingTool is a tool whose Route makes a gRPC call of its request.
type callingTool struct {
	name string
	// route is the Route of the tool, "" for one of its own with the name of the tool,
	// the host, the path and the policies behind case-name.
	route, host, path string
	policies          []string
	method            string
	// schema is the input schema that the tool has of its own, "" for that of its Route.
	schema string
	// hints are its annotations in tools/list, and arguments what its schema lists.
	hints     string
	arguments []string
}

// callingTools returns the tools of callingBundle in the order of tools/list.
func callingTools() []callingTool {
	const (
		item  = "/tools/{name}/item"
		reads = `{"readOnlyHint":true}`
		again = `{"readOnlyHint":false,"idempotentHint":true}`
	)
	// A query has no place for the list of messages.
	query := []string{"blob", "count", "name", "shelf_mark", "size", "tags"}
	every := []string{"blob", "count", "name", "parts", "shelf_mark", "size", "tags"}
	return []callingTool{
		{name: "get", method: http.MethodGet, host: toolHost, path: item, hints: reads, arguments: query},
		{
			name: "search", route: "get", method: http.MethodGet, hints: reads, arguments: []string{"name", "size"},
			schema: "{type: object, required: [name], properties: {name: {type: string}, size: {type: object, properties: {width: {type: integer, maximum: 10}}}}}",
		},
		{name: "put", method: http.MethodPut, host: toolHost, path: item, hints: again, arguments: every},
		{name: "parts", method: http.MethodPost, host: toolHost, path: "/tools/{name}/parts", hints: again, arguments: every},
		{name: "drop", method: http.MethodDelete, host: toolHost, path: item, hints: `{"readOnlyHint":false,"destructiveHint":true,"idempotentHint":true}`, arguments: query},
		{name: "keyed", method: http.MethodGet, host: keyedHost, path: item, policies: []string{"tool-key"}, hints: reads, arguments: query},
		{name: "lost", method: http.MethodGet, host: lostHost, path: item, policies: []string{"fail"}, hints: reads, arguments: query},
	}
}

// callingBundle renders the Bundle of an MCP Server whose tools are gRPC methods:
// callGateway, the Upstream shop with the descriptors set in the file file, the Route of
// each of callingTools, whose Policy case-name gives the shop the argument name as the ID
// of the case, and the MCP Route /mcp behind auth.api-key.
func (g *callNode) callingBundle(file string, set []byte) []byte {
	var b, tools strings.Builder
	b.WriteString(callGateway(""))
	document := func(kind, name, spec string) {
		fmt.Fprintf(&b, "---\napiVersion: ruralz/v1alpha1\nkind: %s\nmetadata: {name: %s}\nspec:\n%s", kind, name, spec)
	}
	document("Upstream", "shop", fmt.Sprintf("  protocol: grpc\n  connectTimeout: %s\n  endpoints: [{address: %q}]\n%s  circuitBreaker: {failureWhen: 'false'}\n  retries: {attempts: 0}\n",
		originConnectTimeout, g.shop.addr(shopPlain), describedBy(file, set)))
	document("Consumer", "alice", fmt.Sprintf("  credentials: {apiKeys: [{name: primary, hash: %q}]}\n", apiKeyHash(g.apiKey)))
	for _, p := range [][3]string{
		{"mcp-key", "auth.api-key", "{header: x-api-key}"},
		{"tool-key", "auth.api-key", "{header: x-tool-key}"},
		{"case-name", "headers", "{request: {set: [{name: x-conformance-case, valueExpression: request.pathParams.name}]}}"},
		{"fail", "headers", fmt.Sprintf("{request: {set: [{name: %s, value: %s%d}]}}", doHeader, doEnd, codes.NotFound)},
	} {
		document("Policy", p[0], "  type: "+p[1]+"\n  config: "+p[2]+"\n")
	}
	for _, c := range callingTools() {
		route, schema := c.route, "inputSchema: "+c.schema
		if c.schema == "" {
			schema = "inputSchemaFrom: openapi"
		}
		if route == "" {
			route = c.name
			document("Route", route, fmt.Sprintf("  match:\n    hosts: [%s]\n    path: {template: %q}\n    methods: [%s]\n  timeout: %s\n  policies: [{name: %s}]\n  upstreams: [{name: shop}]\n",
				c.host, c.path, c.method, callTimeout, strings.Join(append([]string{"case-name"}, c.policies...), "}, {name: ")))
		}
		fmt.Fprintf(&tools, "      - name: %s\n        route: %s\n        description: Calls %s.\n        %s\n", c.name, route, c.name, schema)
	}
	document("Policy", "tools", "  type: ai.mcp\n  config:\n    serverName: shop\n    tools:\n"+tools.String())
	document("Route", "mcp", "  match: {path: {exact: /mcp}}\n  policies: [{name: mcp-key}, {name: tools}]\n")
	return []byte(b.String())
}

// TestMCPServerTranscoding checks tools whose Routes make gRPC calls of their requests,
// against one Node: what tools/list says of a method, the call that the shop gets of the
// arguments, and what no call comes of.
func TestMCPServerTranscoding(t *testing.T) {
	t.Parallel()
	node.NeedServed(t, agentTraffic())
	node.NeedServed(t, grpcRoutes())
	t.Logf("rule: %s, %s", mcpServerDoc, httpRulesDoc)
	set, next := toolSet(t, ""), toolSet(t, "int32 depth = 3;")
	g := startCallNode(t, pinned{shopFile: set, nextFile: next}, func(g *callNode) []byte {
		g.creds = &credentials{apiKey: g.apiKey}
		return g.callingBundle(shopFile, set)
	})
	t.Run("what the list says of a method", func(t *testing.T) { caseCallingTools(t, g) })
	t.Run("the arguments are the message of the call", func(t *testing.T) { caseToolMessages(t, g) })
	t.Run("nothing of the client crosses but the arguments", func(t *testing.T) { caseToolMetadata(t, g) })
	t.Run("arguments that make no call", func(t *testing.T) { caseToolMisfits(t, g) })
	t.Run("what the Route refuses", func(t *testing.T) { caseToolCallRefusals(t, g) })
	// The last one changes the Bundle.
	t.Run("a Revision with other descriptors", func(t *testing.T) { caseToolDescriptors(t, g, next) })
	wantNoPins(t, g.gateway)
}

// sizeSchema is the schema of a Size.
const sizeSchema = `{"type":"object","additionalProperties":false,"properties":{"width":{"type":"integer","minimum":-2147483648,"maximum":2147483647},"unit":{"type":"string"}}}`

// readSchema is the schema of the arguments that make a call of the method mGet.
const readSchema = `{"type":"object","additionalProperties":false,"required":["name"],"properties":{
	"name":{"type":"string"},"count":{"type":["integer","string"],"pattern":"^-?[0-9]+$"},"blob":{"type":"string","contentEncoding":"base64"},
	"tags":{"type":"array","items":{"type":"string"}},"size":` + sizeSchema + `,"shelf_mark":{"type":"string"}}}`

// sameJSON reports whether two JSON texts have the same value.
func sameJSON(t testing.TB, a, b string) bool {
	t.Helper()
	var values [2]any
	for i, text := range []string{a, b} {
		if err := json.Unmarshal([]byte(text), &values[i]); err != nil {
			t.Errorf("%s is no JSON: %v", brief([]byte(text)), err)
			return false
		}
	}
	return reflect.DeepEqual(values[0], values[1])
}

// caseCallingTools checks tools/list: a tool without a schema of its own has that of the
// message that its Route makes, without the fields that no request of the rule sets and
// with those names that a parameter may have, and its hints are what the
// idempotency_level of the method promises, or its HTTP method for one that has none.
func caseCallingTools(t *testing.T, g *callNode) {
	eachProto(t, protos(), func(t *testing.T, p proto) {
		for _, version := range mcpVersions() {
			ctx := guard(t, exchangeGuard)
			c := g.mcp(t, p, "", "/mcp", version, g.caller())
			if _, err := c.Connect(ctx); err != nil {
				t.Fatal(err)
			}
			tools, err := c.Tools(ctx)
			if err != nil {
				t.Fatal(err)
			}
			if len(tools) != len(callingTools()) {
				t.Fatalf("%s: %d tools, want %d", version, len(tools), len(callingTools()))
			}
			for i, want := range callingTools() {
				var schema struct {
					Properties map[string]any `json:"properties"`
				}
				if err := json.Unmarshal(tools[i].InputSchema, &schema); err != nil {
					t.Fatal(err)
				}
				if got := slices.Sorted(maps.Keys(schema.Properties)); tools[i].Name != want.name || !slices.Equal(got, want.arguments) || string(tools[i].Annotations) != want.hints {
					t.Errorf("%s: the tool %s has the arguments %q and the hints %s, want %s with %q and %s", version, tools[i].Name, got, tools[i].Annotations, want.name, want.arguments, want.hints)
				}
			}
			if got := string(tools[0].InputSchema); !sameJSON(t, got, readSchema) {
				t.Errorf("%s: the schema of the tool get is\n%s\nwant\n%s", version, got, readSchema)
			}
		}
	})
}

// caseToolMessages calls each tool: the shop gets one call of the method with the message
// that the arguments describe, wherever the rule has them in the request, and the result
// is its reply in JSON, which holds the message.
func caseToolMessages(t *testing.T, g *callNode) {
	eachProto(t, protos(), func(t *testing.T, p proto) {
		ctx := guard(t, exchangeGuard)
		c := g.tools(ctx, t, p, mcpclient.Stateless, g.caller())
		for _, tc := range []struct {
			name, tool string
			args       map[string]any
			// method is the one that the shop gets, and reply the members of its reply
			// beside the name.
			method, reply string
		}{
			{"the path alone", "get", nil, mGet, `"tags":["Get"]`},
			{
				"a query", "get",
				map[string]any{"count": 2, "tags": []any{"red ink", "\u00fc&=."}, "blob": "AP8=", "size": map[string]any{"width": -3, "unit": "cm"}, "shelf_mark": "B.7"},
				mGet,
				`"count":"2","tags":["red ink","\u00fc&=.","Get"],"blob":"AP8=","size":{"width":-3,"unit":"cm"},"size.unit":"B.7"`,
			},
			{"a query by a schema of the tool", "search", map[string]any{"size": map[string]any{"width": 9}, "count": "7"}, mGet, `"count":"7","size":{"width":9},"tags":["Get"]`},
			{
				"a body", "put",
				map[string]any{"count": "9007199254740993", "parts": []any{map[string]any{"name": "cap", "size": map[string]any{"unit": "mm"}}, map[string]any{}}, "shelf_mark": "A"},
				mPut,
				`"count":"9007199254740993","parts":[{"name":"cap","size":{"unit":"mm"}},{}],"size.unit":"A","tags":["Put"]`,
			},
			{"a body of nothing", "put", nil, mPut, `"tags":["Put"]`},
			{"a body of one argument", "parts", map[string]any{"parts": []any{map[string]any{"count": 1}}, "size": map[string]any{"width": 1}}, mPut, `"parts":[{"count":"1"}],"size":{"width":1},"tags":["Put"]`},
			{"no argument for the body", "parts", map[string]any{"count": 3}, mPut, `"count":"3","tags":["Put"]`},
			{"DELETE", "drop", map[string]any{"count": 1}, "Drop", `"count":"1","tags":["Drop"]`},
		} {
			id := g.shop.newCase()
			args := map[string]any{"name": id}
			maps.Copy(args, tc.args)
			r := g.call(ctx, t, c, tc.tool, args)
			if r.IsError || !sameJSON(t, r.Text(), `{"name":"`+id+`",`+tc.reply+`}`) {
				t.Errorf("%s: the result is %q (error: %t), want the name with %s", tc.name, r.Text(), r.IsError, tc.reply)
				continue
			}
			v := g.shop.only(t, id)
			if msgs, whole := v.got(); v.Procedure != "/"+shopPackage+".Tools/"+tc.method || len(msgs) != 1 || !whole {
				t.Errorf("%s: the shop got %s with %d messages (whole: %t), want one of %s", tc.name, v.Procedure, len(msgs), whole, tc.method)
			}
		}
	})
}

// caseToolMetadata has a client send the credentials that the Routes read, metadata of
// gRPC and fields that a server might trust. The shop gets none of them, whatever Policies
// the Route has.
func caseToolMetadata(t *testing.T, g *callNode) {
	header := g.caller()
	for name, v := range map[string]string{
		"X-Tool-Key": g.apiKey, "Authorization": "Bearer x", "Cookie": "session=1", "Proxy-Authorization": "Basic x", "X-Consumer": "root", "X-Forwarded-User": "root",
		"X-Forwarded-Host": "admin.example", "Grpc-Timeout": "1n", "Grpc-Encoding": "gzip", "X-Raw-Bin": "AP8", "Baggage": "a=b", "Mcp-Session-Id": "1", caseHeader: "another", doHeader: doFail,
	} {
		header.Set(name, v)
	}
	eachProto(t, protos(), func(t *testing.T, p proto) {
		ctx := guard(t, exchangeGuard)
		c := g.tools(ctx, t, p, mcpclient.November, header)
		for _, tool := range []string{"get", "put", "parts", "drop", "keyed"} {
			id := g.shop.newCase()
			if r := g.call(ctx, t, c, tool, map[string]any{"name": id, "count": 1}); r.IsError {
				t.Errorf("%s = %s, want a result", tool, r.Text())
				continue
			}
			host := toolHost
			if tool == "keyed" {
				host = keyedHost
			}
			v := g.shop.only(t, id)
			want := map[string][]string{
				"content-type": {"application/grpc+proto"}, "traceparent": v.Metadata["traceparent"], "via": {p.via()}, strings.ToLower(caseHeader): {id},
				"x-forwarded-for": {"127.0.0.1"}, "x-forwarded-host": {host}, "x-forwarded-proto": {p.scheme()},
				// What the library adds with which the Node calls.
				":authority": {g.shop.addr(shopPlain)}, "grpc-accept-encoding": {"gzip"}, "user-agent": v.Metadata["user-agent"],
			}
			if agent := strings.Join(v.Metadata["user-agent"], ","); !maps.EqualFunc(v.Metadata, want, slices.Equal) || !strings.HasPrefix(agent, "grpc-go/") {
				t.Errorf("%s: the shop got the metadata %q, want only %q", tool, v.Metadata, want)
			}
		}
	})
	if got := g.shop.calls("another"); len(got) != 0 {
		t.Errorf("%d calls carry the client's %s", len(got), caseHeader)
	}
}

// caseToolMisfits calls with arguments that the schema refuses, or that have no place in a
// request: the text says why, and the shop gets no call.
func caseToolMisfits(t *testing.T, g *callNode) {
	const (
		schema = "The arguments do not conform to the input schema of the tool, at "
		names  = " is a query parameter of the request, which takes names of fields without a point or a bracket"
		other  = "An argument that the input schema does not list"
	)
	eachProto(t, protos(), func(t *testing.T, p proto) {
		ctx := guard(t, exchangeGuard)
		c := g.tools(ctx, t, p, mcpclient.Stateless, g.caller())
		for _, tc := range []struct {
			name, tool string
			args       map[string]any
			text       string
		}{
			{"another type", "get", map[string]any{"count": "two"}, schema + "/properties/count"},
			{"a number out of its range", "put", map[string]any{"size": map[string]any{"width": 1 << 31}}, schema},
			{"an unknown argument", "get", map[string]any{"color": "red"}, schema},
			{"a list of messages in a query", "drop", map[string]any{"parts": []any{}}, schema},
			{"a name with a point", "get", map[string]any{"size.unit": "cm"}, schema},
			// The schema of the tool lets any other name pass, and has a bound for the width.
			{"more than the schema allows", "search", map[string]any{"size": map[string]any{"width": 11}}, schema + "/properties/size/properties/width/maximum"},
			{"the same field by a name with a point", "search", map[string]any{"size.width": 11}, other + names},
			{"a member with a point", "search", map[string]any{"size": map[string]any{"unit.x": "cm"}}, "The argument size" + names},
			{"a list of objects", "search", map[string]any{"parts": []any{map[string]any{"name": "cap"}}}, other + " is a query parameter of the request, which takes a string,"},
		} {
			id := g.shop.newCase()
			args := map[string]any{"name": id}
			maps.Copy(args, tc.args)
			r := g.call(ctx, t, c, tc.tool, args)
			if got := g.shop.calls(id); !r.IsError || !strings.HasPrefix(r.Text(), tc.text) || len(got) != 0 {
				t.Errorf("%s: %q (error: %t) after %d calls, want %q before any", tc.name, r.Text(), r.IsError, len(got), tc.text)
			}
		}
	})
}

// caseToolCallRefusals has the Route of a tool refuse the caller or the request, and the
// shop end a call with an error. The client gets the answer that a request of its own
// would get, as an error result.
func caseToolCallRefusals(t *testing.T, g *callNode) {
	eachProto(t, protos(), func(t *testing.T, p proto) {
		for _, tc := range []struct {
			name, tool, key string
			args            map[string]any
			status          int
			code            string
		}{
			{name: "no key for the target", tool: "keyed", status: http.StatusUnauthorized, code: "RZ-AUTH-001"},
			{name: "another key for the target", tool: "keyed", key: "another", status: http.StatusUnauthorized, code: "RZ-AUTH-002"},
			{name: "a field that the message does not have", tool: "search", args: map[string]any{"color": "red"}, status: http.StatusBadRequest, code: "RZ-RT-029"},
			{name: "a value that the field does not take", tool: "search", args: map[string]any{"count": "two"}, status: http.StatusBadRequest, code: "RZ-RT-029"},
		} {
			ctx := guard(t, exchangeGuard)
			header := g.caller()
			if tc.key != "" {
				header.Set("X-Tool-Key", tc.key)
			}
			id := g.shop.newCase()
			args := map[string]any{"name": id}
			maps.Copy(args, tc.args)
			t.Run(tc.name, func(t *testing.T) {
				wantRefusedCall(t, g.call(ctx, t, g.tools(ctx, t, p, mcpclient.Stateless, header), tc.tool, args), tc.status, tc.code)
				if got := g.shop.calls(id); len(got) != 0 {
					t.Errorf("the shop got %d calls, want none", len(got))
				}
			})
		}
		ctx, id := guard(t, exchangeGuard), g.shop.newCase()
		r := g.call(ctx, t, g.tools(ctx, t, p, mcpclient.Stateless, g.caller()), "lost", map[string]any{"name": id})
		if want := "HTTP 404 Not Found\n\n" + statusJSON(codes.NotFound); !r.IsError || r.Text() != want {
			t.Errorf("a call that ends with NOT_FOUND = %q (error: %t), want %q", r.Text(), r.IsError, want)
		}
		g.shop.only(t, id)
	})
}

// caseToolDescriptors gives the Node a Bundle with the descriptors next, in which Size has
// one field more: the list has it, and a call sets it.
func caseToolDescriptors(t *testing.T, g *callNode, next []byte) {
	g.reload(t, g.callingBundle(nextFile, next))
	eachProto(t, protos(), func(t *testing.T, p proto) {
		ctx := guard(t, exchangeGuard)
		c := g.tools(ctx, t, p, mcpclient.November, g.caller())
		tools, err := c.Tools(ctx)
		if err != nil {
			t.Fatal(err)
		}
		const before = `"unit":{"type":"string"}`
		want := strings.Replace(readSchema, before, before+`,"depth":{"type":"integer","minimum":-2147483648,"maximum":2147483647}`, 1)
		if got := string(tools[0].InputSchema); !sameJSON(t, got, want) {
			t.Errorf("the schema of the tool get is\n%s\nwant\n%s", got, want)
		}
		id := g.shop.newCase()
		if r := g.call(ctx, t, c, "get", map[string]any{"name": id, "size": map[string]any{"depth": 5}}); r.IsError || !sameJSON(t, r.Text(), `{"name":"`+id+`","size":{"depth":5},"tags":["Get"]}`) {
			t.Errorf("a call with the new field = %q (error: %t), want its reply", r.Text(), r.IsError)
		}
	})
}
