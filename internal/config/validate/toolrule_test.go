// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package validate

import (
	"fmt"
	"slices"
	"strings"
	"testing"

	"github.com/ravindu-rev/ruralz/internal/config/hub"
	"github.com/ravindu-rev/ruralz/internal/grpc/argschema"
	"github.com/ravindu-rev/ruralz/internal/grpc/descriptor/descriptortest"
	"github.com/ravindu-rev/ruralz/internal/grpc/transcode"
)

// toolServices are the descriptor sets that the Upstreams of the tools of the tests pin,
// each a service shop.v1.Carts by its methods.
func toolServices(t *testing.T) map[string]*transcode.Shared {
	t.Helper()
	var many strings.Builder
	for i := range 4000 {
		fmt.Fprintf(&many, "string field_with_a_name_long_enough_to_pass_the_limit_of_a_schema_%04d = %d;\n", i, i+1)
	}
	out := map[string]*transcode.Shared{}
	for name, methods := range map[string]string{
		"carts": `
			rpc Get(Cart) returns (Cart) { option (google.api.http) = {get: "/v1/carts/{id}"}; }
			rpc Add(Cart) returns (Cart) { option (google.api.http) = {post: "/v1/carts", body: "*"}; }
			rpc Put(PutRequest) returns (Cart) { option (google.api.http) = {put: "/v1/carts/{cart.id}/lines/{line}", body: "cart"}; }
			rpc Watch(Cart) returns (stream Cart) { option (google.api.http) = {post: "/v1/carts/{id}"}; }
			rpc Cancel(Cart) returns (Cart) { option (google.api.http) = {delete: "/v1/carts/{id}:cancel"}; }`,
		"streaming": `
			rpc Get(Cart) returns (stream Cart) { option (google.api.http) = {get: "/v1/carts/{id}"}; }
			rpc Put(PutRequest) returns (Cart);
			rpc Cancel(Cart) returns (Cart);`,
		"bodies": `
			rpc At(google.protobuf.Timestamp) returns (Cart) { option (google.api.http) = {post: "/v1/at", body: "*"}; }
			rpc Upload(google.api.HttpBody) returns (Cart) { option (google.api.http) = {post: "/v1/files", body: "*"}; }
			rpc Many(Many) returns (Cart) { option (google.api.http) = {post: "/v1/many", body: "*"}; }`,
		"kinds": `
			rpc Any(Cart) returns (Cart) { option (google.api.http) = {get: "/v1/kinds/{id}"}; }
			rpc One(Cart) returns (Cart) {
				option (google.api.http) = {get: "/v1/kinds/special", additional_bindings {post: "/v1/kinds/special"}};
			}`,
		"broken": `
			rpc Get(Cart) returns (Cart) { option (google.api.http) = {get: "/v1/carts/{number}"}; }`,
	} {
		out[name] = transcode.Share(descriptortest.Parse(t, descriptortest.Source{Name: name + ".proto", Text: `
			syntax = "proto3";
			package shop.v1;
			import "google/api/annotations.proto";
			import "google/api/httpbody.proto";
			import "google/protobuf/timestamp.proto";
			message Cart { string id = 1; string name = 2; }
			message PutRequest { Cart cart = 1; int32 line = 2; bool dry_run = 3; }
			message Many { ` + many.String() + ` }
			service Carts {` + methods + "}"}))
	}
	return out
}

// cartTool returns the ai.mcp Policy tools with the tool cart, which calls the Route r and
// has the fields fields, on line 9.
func cartTool(fields string) string {
	return "apiVersion: ruralz/v1alpha1\nkind: Policy\nmetadata: {name: tools}\nspec:\n  type: ai.mcp\n  config:\n    serverName: shop\n    tools:\n" +
		"      - {name: cart, route: r, description: A tool., " + fields + "}\n"
}

// imaged returns pinning(name, "grpc", set) with the set as an image.
func imaged(name, set string) string {
	return strings.Replace(pinning(name, "grpc", set), "{file: "+set+".binpb, digest: \""+setDigest(set)+"\"}", "{image: \"registry.example/"+set+"@"+setDigest(set)+"\"}", 1)
}

// loadCartTool loads the base Bundle with docs and the tool cart with the fields fields,
// the sets sets at hand.
func loadCartTool(t *testing.T, sets map[string]*transcode.Shared, fields string, docs ...string) (*hub.Bundle, map[string]string) {
	t.Helper()
	files := readDirs(t, baseDir)
	files["extra.yaml"] = strings.TrimPrefix(strings.Join(docs, ""), "---\n")
	files["tools.yaml"] = cartTool(fields)
	b, _ := loadFiles(t, files)
	return b.WithPinned(pinnedSets(b, sets)), files
}

// TestTranscodingTools covers the findings about a tool whose Route makes gRPC calls of
// its requests (docs/architecture/06-ai-llm-gateway.md "MCP Server"). A Route that serves
// no call of the tool is RZ-CFG-060. One that gives no input schema is RZ-CFG-005, and
// serves a tool with an inputSchema. What the Route, an Upstream or the tool has a finding
// for already gets no second one.
func TestTranscodingTools(t *testing.T) {
	const (
		cart  = "[{name: cart}]"
		carts = "[{name: cart}, {name: other}]"
		byID  = `path: {template: "/v1/carts/{id}"}`
		lines = `path: {template: "/v1/carts/{id}/lines/{line}"}`
		start = `tools.yaml:9:29 error RZ-CFG-060 Policy/tools spec.config.tools[name=cart].route: Route "r" cannot serve a tool: `
		from  = `RZ-CFG-005 Policy/tools spec.config.tools[name=cart].inputSchemaFrom: `
	)
	on := func(rest string) string { return "{hosts: [api.shop.example], " + rest + "}" }
	built := []string{}
	for _, tc := range []struct {
		name string
		docs []string
		// method is the method of the tool, "" for none.
		method string
		want   []string // with inputSchemaFrom: the findings, or built for a schema
		own    []string // with inputSchema, want for nil
	}{
		{"a unary method", []string{pinning("cart", "grpc", "carts"), routeTo(on("methods: [GET], "+byID), cart, "")}, "", built, nil},
		{"a unary method of one HTTP method", []string{pinning("cart", "grpc", "carts"), routeTo(on("methods: [GET, POST], "+byID), cart, "")}, "GET", built, nil},
		{"a unary method of every Upstream", []string{pinning("cart", "grpc", "carts"), pinning("other", "grpc", "streaming"), routeTo(on(lines), carts, "")}, "PUT", built, nil},
		{"a rule for all captures but one", []string{pinning("cart", "grpc", "kinds"), routeTo(on(`methods: [GET], path: {template: "/v1/kinds/{kind}"}`), cart, "")}, "", built, nil},
		{
			"an HTTP method without a rule",
			[]string{pinning("cart", "grpc", "carts"), routeTo(on("methods: [GET, PATCH], "+byID), cart, "")},
			"PATCH",
			[]string{start + `no google.api.http rule of its Upstreams takes "PATCH /v1/carts/{id}" (match the path of a rule, and give the tool its HTTP method) (declared in extra.yaml:13:67)`},
			nil,
		},
		{
			"a rule with a custom verb, whose colon no argument is",
			[]string{pinning("cart", "grpc", "carts"), routeTo(on("methods: [DELETE], "+byID), cart, "")},
			"",
			[]string{start + `no google.api.http rule of its Upstreams takes "DELETE /v1/carts/{id}" (match the path of a rule, and give the tool its HTTP method) (declared in extra.yaml:13:63)`},
			nil,
		},
		{
			"a method that streams",
			[]string{pinning("cart", "grpc", "carts"), routeTo(on("methods: [GET, POST], "+byID), cart, "")},
			"POST",
			[]string{start + `its requests are calls of method "shop.v1.Carts.Watch", which streams (declared in extra.yaml:13:66)`},
			nil,
		},
		{
			"a method that streams elsewhere",
			[]string{pinning("cart", "grpc", "carts"), pinning("other", "grpc", "streaming"), routeTo(on("methods: [GET, DELETE], "+byID), carts, "")},
			"GET",
			[]string{start + `its requests are calls of method "shop.v1.Carts.Get", which not every Upstream has as a unary one (declared in extra.yaml:21:68)`},
			nil,
		},
		{
			"a body that is no object",
			[]string{pinning("cart", "grpc", "bodies"), routeTo(on("methods: [POST], path: {exact: /v1/at}"), cart, "")},
			"",
			[]string{start + `the body of its requests is a google.protobuf.Timestamp, and the arguments of a tool are an object (declared in extra.yaml:13:61)`},
			nil,
		},
		{
			"a body of any content",
			[]string{pinning("cart", "grpc", "bodies"), routeTo(on("methods: [POST], path: {exact: /v1/files}"), cart, "")},
			"",
			[]string{from + `method "shop.v1.Carts.Upload" gives no input schema: its body is a google.api.HttpBody, which takes any content (write the tool's inputSchema) (declared in extra.yaml:7:23)`},
			[]string{},
		},
		{
			"a request message whose schema is too large",
			[]string{pinning("cart", "grpc", "bodies"), routeTo(on("methods: [POST], path: {exact: /v1/many}"), cart, "")},
			"",
			[]string{from + `method "shop.v1.Carts.Many" gives no input schema: the schema of its request message has more than 262144 bytes (write the tool's inputSchema) (declared in extra.yaml:7:23)`},
			[]string{},
		},
		{
			"a capture with the name of another field",
			[]string{pinning("cart", "grpc", "carts"), routeTo(on(`methods: [GET], path: {template: "/v1/carts/{name}"}`), cart, "")},
			"",
			[]string{from + `method "shop.v1.Carts.Get" gives no input schema: a field of its request message is named like the capture "name" of match.path, which does not set it (give the capture another name, or write the tool's inputSchema) (declared in extra.yaml:7:23)`},
			[]string{},
		},
		{
			"a rule that a capture says",
			[]string{pinning("cart", "grpc", "kinds"), routeTo(on(`methods: [POST], path: {template: "/v1/kinds/{kind}"}`), cart, "")},
			"",
			[]string{from + `Route "r" gives no input schema: which google.api.http rule a request has depends on the captures of match.path (write the tool's inputSchema) (declared in extra.yaml:13:61)`},
			[]string{},
		},
		{
			"a path that a Policy writes",
			[]string{pinning("cart", "grpc", "carts"), rewriting("p", "path"), routeTo(on("methods: [GET], path: {exact: /cart}"), cart, "  policies: [{name: p}]\n")},
			"",
			[]string{from + `Route "r" gives no input schema: a transform.request Policy writes the path of its requests, which says what method they call (write the tool's inputSchema) (declared in extra.yaml:20:3)`},
			[]string{},
		},
		{
			"descriptors of an image",
			[]string{pinning("cart", "grpc", "carts"), imaged("other", "carts"), routeTo(on("methods: [GET], "+byID), carts, "")},
			"",
			[]string{from + `Route "r" gives no input schema: the descriptors of Upstream "other" are an image, which is not at hand where the schema takes its place in the canonical form (pin them as a file, or write the tool's inputSchema) (declared in extra.yaml:15:23)`},
			[]string{},
		},
		{
			"no descriptors, a finding of the Route",
			[]string{pinning("cart", "grpc", ""), routeTo(on("methods: [PATCH], "+byID), cart, "")},
			"",
			[]string{`extra.yaml:13:15 error RZ-CFG-061 Route/r spec.upstreams[name=cart]: Upstream "cart" pins no grpc.descriptors, whose google.api.http rules say which call an HTTP request is (pin a FileDescriptorSet of the services as grpc.descriptors) (declared in extra.yaml:1:1)`},
			nil,
		},
		{
			"a broken rule, a finding of the Route",
			[]string{pinning("cart", "grpc", "broken"), routeTo(on("methods: [PATCH], "+byID), cart, "")},
			"",
			[]string{`extra.yaml:14:15 error RZ-CFG-061 Route/r spec.upstreams[name=cart]: the google.api.http rule of method "shop.v1.Carts.Get" binds the field "number" in the path, and message "shop.v1.Cart" has no field "number" (descriptors pinned in extra.yaml:7:23)`},
			nil,
		},
		{
			"no call for any request, a finding of the Route",
			[]string{pinning("cart", "grpc", "carts"), routeTo(on("methods: [PATCH], "+byID), cart, "")},
			"",
			[]string{`extra.yaml:14:14 error RZ-CFG-061 Route/r spec.upstreams: no google.api.http rule of the descriptors takes a request that the Route matches (match the requests of a rule, such as GET /v1/carts/{id} of method "shop.v1.Carts.Get") (descriptors pinned in extra.yaml:7:23)`},
			nil,
		},
		{"descriptors that are not at hand", []string{pinning("cart", "grpc", "unread"), routeTo(on("methods: [PATCH], "+byID), cart, "")}, "", nil, nil},
		{
			"an unknown Upstream, a finding of the Route",
			[]string{pinning("cart", "grpc", "carts"), routeTo(on("methods: [GET], "+byID), carts, "")},
			"",
			[]string{`extra.yaml:14:36 error RZ-CFG-009 Route/r spec.upstreams[name=other].name: Upstream "other" not found`},
			nil,
		},
		{
			"a path that is not valid, a finding of the Route",
			[]string{pinning("cart", "grpc", "carts"), routeTo(on(`methods: [GET], path: {template: "/v1/{"}`), cart, "")},
			"",
			[]string{`extra.yaml:13:71 error RZ-CFG-005 Route/r spec.match.path.template: path template "/v1/{": segment 2 "{" has a brace outside a whole-segment {name} parameter`},
			nil,
		},
		{
			"a path that is a prefix, a finding of its own",
			[]string{pinning("cart", "grpc", "carts"), routeTo(on("methods: [GET], path: {prefix: /v1}"), cart, "")},
			"",
			[]string{start + `match.path is neither exact nor a template, and a call has one path (match the Route with path.exact or path.template) (declared in extra.yaml:13:60)`},
			nil,
		},
		{
			"no HTTP method, a finding of the tool",
			[]string{pinning("cart", "grpc", "carts"), routeTo(on("methods: [GET, PATCH], "+byID), cart, "")},
			"",
			[]string{`tools.yaml:9:9 error RZ-CFG-005 Policy/tools spec.config.tools[name=cart].method: tool "cart" needs a method, since Route "r" lists 2 methods in match.methods (the default is the only method of the Route) (declared in extra.yaml:13:47)`},
			nil,
		},
	} {
		v, sets := newValidator(t, nil), toolServices(t)
		for _, own := range []bool{false, true} {
			name, want, fields := tc.name, tc.want, "inputSchemaFrom: openapi"
			if own {
				fields = "inputSchema: {type: object, properties: {id: {}, name: {}, line: {}, kind: {}}, required: [id, name, line, kind]}"
				if name += ", with a schema of its own"; tc.own != nil {
					want = tc.own
				}
			}
			if tc.method != "" {
				fields = "method: " + tc.method + ", " + fields
			}
			t.Run(name, func(t *testing.T) {
				b, files := loadCartTool(t, sets, fields, tc.docs...)
				_, table := loadFiles(t, files)
				res, ds := stageH(t, v, b, table, 2)
				var got []string
				for _, line := range strings.SplitAfter(diagText(t, ds), "\n") {
					if line = strings.TrimSuffix(line, "\n"); line != "" {
						got = append(got, line)
					}
				}
				if !slices.EqualFunc(got, want, func(got, want string) bool {
					return got == want || strings.HasPrefix(want, from) && strings.HasSuffix(got, " error "+want)
				}) {
					t.Errorf("stage H:\n%s\nwant\n%s", strings.Join(got, "\n"), strings.Join(want, "\n"))
				}
				if n := len(res.ToolSchemas); n > 0 && own || n == 0 && !own && tc.want != nil && len(want) == 0 {
					t.Errorf("%d schemas", n)
				}
			})
		}
	}
}

// TestTranscodingToolSchemas: inputSchemaFrom of a tool whose Route makes gRPC calls of its
// requests stands for the arguments that make one: the captures of the path with the types
// of the fields they set, the fields of the body in it, and the others of the query. The
// HTTP method of the tool says which call, and with it which arguments.
func TestTranscodingToolSchemas(t *testing.T) {
	const (
		text = `{"type":"string"}`
		line = `{"maximum":2147483647,"minimum":-2147483648,"type":"integer"}`
	)
	sets := toolServices(t)
	for _, tc := range []struct{ name, match, method, want string }{
		{
			"the query", `methods: [GET], path: {template: "/v1/carts/{id}"}`, "",
			`{"additionalProperties":false,"properties":{"id":` + text + `,"name":` + text + `},"required":["id"],"type":"object"}`,
		},
		{
			"the whole message in the body", "methods: [POST], path: {exact: /v1/carts}", "",
			`{"additionalProperties":false,"properties":{"id":` + text + `,"name":` + text + `},"type":"object"}`,
		},
		{
			"a field in the body, another in the query and two in the path", `path: {template: "/v1/carts/{cart_id}/lines/{line}"}`, "PUT",
			`{"additionalProperties":false,"properties":{"cart":{"additionalProperties":false,"properties":{"name":` + text + `},"type":"object"},"cart_id":` + text +
				`,"dryRun":{"type":"boolean"},"line":` + line + `},"required":["cart_id","line"],"type":"object"}`,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			fields := "inputSchemaFrom: openapi"
			if tc.method != "" {
				fields += ", method: " + tc.method
			}
			b, _ := loadCartTool(t, sets, fields, pinning("cart", "grpc", "carts"), routeTo("{hosts: [api.shop.example], "+tc.match+"}", "[{name: cart}]", ""))
			res, ds := stageH(t, newValidator(t, nil), b, nil, 2)
			if len(ds) > 0 || len(res.ToolSchemas) != 1 {
				t.Fatalf("%d schemas, findings\n%s", len(res.ToolSchemas), diagText(t, ds))
			}
			if got := jsonOf(t, res.ToolSchemas[0].Schema); got != tc.want {
				t.Errorf("schema\n%s\nwant\n%s", got, tc.want)
			}
		})
	}
}

// TestTranscodingToolSchemaCompiled: a request message whose schema no Node compiles, such
// as one with too many fields, gives a tool no schema.
func TestTranscodingToolSchemaCompiled(t *testing.T) {
	b, files := loadCartTool(t, toolServices(t), "inputSchemaFrom: openapi",
		pinning("cart", "grpc", "carts"), routeTo("{hosts: [api.shop.example], methods: [POST], path: {exact: /v1/carts}}", "[{name: cart}]", ""))
	_, table := loadFiles(t, files)
	v := newValidator(t, func(o *Options) {
		o.ConfigSchemas = compiler{refuse: func(doc map[string]any) string {
			if p, _ := doc["properties"].(map[string]any); len(p) == 2 {
				return "it has too many properties"
			}
			return ""
		}}
	})
	res, ds := stageH(t, v, b, table, 1)
	const want = `tools.yaml:9:71 error RZ-CFG-005 Policy/tools spec.config.tools[name=cart].inputSchemaFrom: method "shop.v1.Carts.Add" gives no input schema: ` +
		"that of its request message does not compile: it has too many properties (write the tool's inputSchema) (declared in extra.yaml:7:23)\n"
	if got := diagText(t, ds); got != want || len(res.ToolSchemas) > 0 {
		t.Errorf("%d schemas, findings\n%swant none and\n%s", len(res.ToolSchemas), got, want)
	}
}

// TestTranscodingToolSchemaLimit: the schemas of request messages count toward the size of
// the canonical form, each by its own HTTP method, and one that is too large for any tool
// as the most that one may have.
func TestTranscodingToolSchemaLimit(t *testing.T) {
	tool := func(name, route, method string) string {
		return "      - {name: " + name + ", route: " + route + ", method: " + method + ", description: A tool., inputSchemaFrom: openapi}\n"
	}
	route := func(name, path, up string) string {
		return strings.Replace(routeTo("{hosts: ["+name+".shop.example], path: "+path+"}", "[{name: "+up+"}]", ""), "{name: r}", "{name: "+name+"}", 1)
	}
	files := readDirs(t, baseDir)
	files["extra.yaml"] = strings.TrimPrefix(pinning("cart", "grpc", "carts"), "---\n") + pinning("file", "grpc", "bodies") +
		route("lines", `{template: "/v1/carts/{id}/lines/{line}"}`, "cart") + route("cart", `{template: "/v1/carts/{id}"}`, "cart") + route("many", "{exact: /v1/many}", "file")
	files["tools.yaml"] = strings.SplitAfter(cartTool(""), "tools:\n")[0] +
		tool("put", "lines", "PUT") + tool("get", "cart", "GET") + tool("get-again", "cart", "GET") + tool("many", "many", "POST")
	b, table := loadFiles(t, files)
	b = b.WithPinned(pinnedSets(b, toolServices(t)))

	res, _ := stageH(t, newValidator(t, nil), b, table, 1)
	if len(res.ToolSchemas) != 3 {
		t.Fatalf("%d schemas, want 3", len(res.ToolSchemas))
	}
	put, get := len(jsonOf(t, res.ToolSchemas[0].Schema)), len(jsonOf(t, res.ToolSchemas[1].Schema))
	for _, tc := range []struct {
		name         string
		limit, built int
		code, tool   string
		bytes        int
	}{
		{"every schema fits, one that is too large for a tool as well", put + 2*get + argschema.MaxBytes, 3, CodeSchema, "many", 0},
		{"that one passes it", put + 2*get + argschema.MaxBytes - 1, 3, CodeLimit, "many", put + 2*get + argschema.MaxBytes},
		{"the second tool of a Route passes it", put + 2*get - 1, 2, CodeLimit, "get-again", put + 2*get},
		{"the first tool passes it", put - 1, 0, CodeLimit, "put", put},
	} {
		t.Run(tc.name, func(t *testing.T) {
			v := newValidator(t, func(o *Options) { o.MaxContentBytes = int64(tc.limit) })
			res, ds := stageH(t, v, b, table, 3)
			if len(res.ToolSchemas) != tc.built {
				t.Errorf("%d schemas, want %d", len(res.ToolSchemas), tc.built)
			}
			if len(ds) != 1 || ds[0].Code != tc.code || ds[0].Path.String() != "spec.config.tools[name="+tc.tool+"].inputSchemaFrom" ||
				tc.bytes > 0 && !strings.Contains(ds[0].Message, fmt.Sprintf(" have %d bytes, which passes the limit of %d bytes", tc.bytes, tc.limit)) {
				t.Errorf("findings\n%swant %s for tool %s and %d bytes", diagText(t, ds), tc.code, tc.tool, tc.bytes)
			}
		})
	}
}
