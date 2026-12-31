// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

//go:build integration

package protocol

import (
	"encoding/json"
	"fmt"
	"maps"
	"net/http"
	"slices"
	"strconv"
	"strings"
	"testing"

	"github.com/ravindu-rev/ruralz/internal/testkit/mcpclient"
)

// graphTool is a tool whose Route runs a GraphQL operation of the Bundle.
type graphTool struct {
	// name is the name of both, and path what the path of the Route has behind
	// /graph/{case}/.
	name, method, path string
	// federated has the supergraph of the library run the operation, and not the service
	// of the Upstream shop.
	federated bool
	// document, variables and target are its operation.
	document, variables, target string
	// policies are those of the Route beside case-name.
	policies []string
	// hints are the annotations of the tool in tools/list, and schema its input schema.
	hints, schema string
}

// graphTools returns the tools of the Bundle toolGraph in the order of tools/list. The
// method of a tool says nothing of its operation: pay changes something for a GET, and
// quote reads for a POST.
func graphTools() []graphTool {
	const (
		reads  = `{"readOnlyHint":true}`
		writes = `{"readOnlyHint":false}`
		text   = `{"type":"string"}`
		number = `{"type":"integer"}`
		id     = `{"type":["string","integer"]}`
	)
	// takes returns the schema of the arguments of a tool, beside the one of its case.
	takes := func(required, properties string) string {
		return `{"type":"object","additionalProperties":false,"required":["case"` + required + `],"properties":{"case":` + text + properties + `}}`
	}
	return []graphTool{
		{
			name: "product", method: http.MethodGet, path: "products/{id}", hints: reads,
			document:  "query Product($id: ID!, $first: Int, $sort: String) { product(id: $id, first: $first, sort: $sort) { id name } }",
			variables: `{id: request.pathParams.id, first: 'has(request.query.first) ? int(request.query.first) : 3', sort: request.query.sort}`,
			target:    "product",
			schema:    takes(`,"id","sort"`, `,"id":`+text+`,"first":`+number+`,"sort":`+text),
		},
		{
			name: "quote", method: http.MethodPost, path: "quote", hints: reads, policies: []string{"region"},
			document:  "query Quote($id: ID!, $count: Int!, $tags: [String!], $region: String!) { product(id: $id, count: $count, tags: $tags, region: $region) { id name } }",
			variables: `{id: request.body.item.id, count: int(request.query.count), tags: 'has(request.body.tags) ? request.body.tags : null', region: 'request.headers["x-region"]'}`,
			target:    "product",
			schema: takes(`,"count","item"`, `,"count":`+number+
				`,"item":{"type":"object","required":["id"],"properties":{"id":`+id+`}},"tags":{"type":["array","null"],"items":`+text+`}`),
		},
		{
			name: "pay", method: http.MethodGet, path: "pay", hints: writes,
			document:  "mutation Pay($id: ID!, $amount: Int!) { product(id: $id, amount: $amount) { id name } }",
			variables: `{id: request.pathParams.case, amount: int(request.query.amount)}`,
			target:    "product",
			schema:    takes(`,"amount"`, `,"amount":`+number),
		},
		{
			name: "change", method: http.MethodPut, path: "change", hints: writes,
			document:  "mutation Change($id: ID!, $name: String!) { product(id: $id, name: $name) { id name } }",
			variables: `{id: request.body.id, name: request.body.name}`,
			target:    "product",
			schema:    takes(`,"id","name"`, `,"id":`+id+`,"name":`+text),
		},
		{
			name: "drop", method: http.MethodDelete, path: "drop", hints: writes,
			document:  "mutation Drop($id: ID!, $force: Boolean) { product(id: $id, force: $force) { id name } }",
			variables: `{id: request.query.id, force: 'has(request.query.force) && bool(request.query.force)'}`,
			target:    "product",
			schema:    takes(`,"id"`, `,"id":`+text+`,"force":{"type":"boolean"}`),
		},
		{
			// The body schema of the Route says what no expression does.
			name: "order", method: http.MethodPost, path: "order", hints: writes, policies: []string{"order"},
			document:  "mutation Order($id: ID!, $input: NewOrder!) { product(id: $id, input: $input) { id name } }",
			variables: `{id: request.pathParams.case, input: request.body}`,
			target:    "product",
			schema:    `{"type":"object","required":["case","sku"],"properties":{"case":` + text + `,"sku":` + text + `,"quantity":{"type":"integer","minimum":1}}}`,
		},
		{
			name: "keyed", method: http.MethodGet, path: "keyed", hints: reads, policies: []string{"tool-key"},
			document:  "query Keyed($id: ID!) { product(id: $id) { id name } }",
			variables: `{id: request.pathParams.case}`,
			target:    "product",
			schema:    takes("", ""),
		},
		{
			name: "book", method: http.MethodGet, path: "books/{isbn}", hints: reads, federated: true,
			document:  "query Book($isbn: ID!) { book(isbn: $isbn) { title rating } }",
			variables: `{isbn: request.pathParams.isbn}`,
			target:    "book",
			schema:    takes(`,"isbn"`, `,"isbn":`+text),
		},
		{
			name: "shelf", method: http.MethodGet, path: "shelf", hints: reads, federated: true,
			document:  "query Shelf($take: Int!, $by: Order!) { books(take: $take, by: $by) { title } }",
			variables: `{take: int(request.query.take), by: request.query.by}`,
			target:    "books.*.title",
			schema:    takes(`,"by","take"`, `,"by":`+text+`,"take":`+number),
		},
		{
			name: "lend", method: http.MethodPost, path: "loans", hints: writes, federated: true,
			document:  "mutation Lend($isbn: ID!, $to: ID!) { lend(isbn: $isbn, to: $to) { id borrower { name } } }",
			variables: `{isbn: request.body.isbn, to: request.body.to}`,
			target:    "lend",
			schema:    takes(`,"isbn","to"`, `,"isbn":`+id+`,"to":`+id),
		},
	}
}

// toolGraph renders the Bundle of an MCP Server whose tools are GraphQL operations: the
// listeners web and secure, the Upstream shop, which may send a request twice, those of
// the library, the Route of each of graphTools, whose Policy case-name gives the origin
// the argument case as the ID of the case, and the MCP Route /mcp behind auth.api-key.
func (n *operationNode) toolGraph() []byte {
	var b graphQLBundle
	var tools strings.Builder
	b.gateway("graph-tools", "")
	fmt.Fprintf(&b.text, "---\napiVersion: ruralz/v1alpha1\nkind: Consumer\nmetadata: {name: alice}\nspec:\n  credentials: {apiKeys: [{name: primary, hash: %q}]}\n", apiKeyHash(n.creds.apiKey))
	b.policy("mcp-key", "auth.api-key", "{header: x-api-key}")
	b.policy("tool-key", "auth.api-key", "{header: x-tool-key}")
	b.policy("case-name", "headers", "{request: {set: [{name: x-conformance-case, valueExpression: request.pathParams.case}]}}")
	b.policy("region", "headers", "{request: {set: [{name: x-region, value: north}]}}")
	b.policy("order", "validation.json-schema", "{schema: {type: object, required: [sku], properties: {sku: {type: string}, quantity: {type: integer, minimum: 1}}}}")
	b.upstream("shop", "graphql", n.origin.addr(upH1), "\n  retries: {attempts: 1}")
	for name := range n.origin.library {
		b.upstream(name+"-"+upH1.String(), "graphql", n.origin.addr(upH1), once)
	}
	for _, tool := range graphTools() {
		operation := fmt.Sprintf("    operation:\n      document: '%s'\n      variables: %s\n      target: %q\n", tool.document, tool.variables, tool.target)
		lines := toUpstream("shop") + "  graphql:\n" + operation
		if tool.federated {
			lines = n.onGraph(graphFile(version2), upH1, operation)
		}
		b.route(tool.name, fmt.Sprintf("hosts: [%s], path: {template: \"/graph/{case}/%s\"}, methods: [%s]", toolHost, tool.path, tool.method), lines, append([]string{"case-name"}, tool.policies...)...)
		fmt.Fprintf(&tools, "\n      - {name: %s, route: %s, description: Runs %s., inputSchemaFrom: openapi}", tool.name, tool.name, tool.name)
	}
	b.policy("tools", "ai.mcp", "\n    serverName: shop\n    tools:"+tools.String())
	b.route("mcp", "path: {exact: /mcp}", "", "mcp-key", "tools")
	return []byte(b.text.String())
}

// TestMCPServerGraphQL checks tools whose Routes run GraphQL operations of the Bundle,
// against one Node: what tools/list says of an operation, the request that a service gets
// of the arguments, and what comes of its answer.
func TestMCPServerGraphQL(t *testing.T) {
	t.Parallel()
	node.NeedServed(t, agentTraffic())
	node.NeedServed(t, graphQLRoutes())
	t.Logf("rule: %s, %s", mcpServerDoc, graphQLFixed)
	n := &operationNode{pins: pinned{graphFile(version2): supergraphText(t, version2)}}
	top := newTopology(t, n.pins)
	n.start(t, top, func() []byte {
		n.creds = &credentials{apiKey: top.Canary()}
		return n.toolGraph()
	})
	t.Run("what the list says of an operation", func(t *testing.T) { caseGraphTools(t, n) })
	t.Run("the arguments are what the variables read", func(t *testing.T) { caseToolVariables(t, n) })
	t.Run("nothing of the client crosses but the arguments", func(t *testing.T) { caseToolOperationFields(t, n) })
	t.Run("arguments that make no request", func(t *testing.T) { caseToolMisreads(t, n) })
	t.Run("what the operation comes to", func(t *testing.T) { caseToolResults(t, n) })
	t.Run("a mutation is sent once", func(t *testing.T) { caseToolMutationOnce(t, n) })
}

// caseGraphTools checks tools/list: a tool has the schema of what the variables of its
// operation read, or of the body schema of its Route, and its hints are what the type of
// the operation promises, whatever its HTTP method is.
func caseGraphTools(t *testing.T, n *operationNode) {
	eachProto(t, protos(), func(t *testing.T, p proto) {
		for _, version := range mcpVersions() {
			ctx := guard(t, exchangeGuard)
			c := n.mcp(t, p, "", "/mcp", version, n.caller())
			if _, err := c.Connect(ctx); err != nil {
				t.Fatal(err)
			}
			tools, err := c.Tools(ctx)
			if err != nil {
				t.Fatal(err)
			}
			if len(tools) != len(graphTools()) {
				t.Fatalf("%s: %d tools, want %d", version, len(tools), len(graphTools()))
			}
			for i, want := range graphTools() {
				if got := tools[i]; got.Name != want.name || string(got.Annotations) != want.hints || !sameJSON(t, string(got.InputSchema), want.schema) {
					t.Errorf("%s: the tool %s has the hints %s and the schema\n%s\nwant %s with %s and\n%s", version, got.Name, got.Annotations, got.InputSchema, want.name, want.hints, want.schema)
				}
			}
		}
	})
}

// caseToolVariables calls each tool: the variables of its operation have the arguments,
// wherever the expressions read them in the request, and the result is what the operation
// has at its target.
func caseToolVariables(t *testing.T, n *operationNode) {
	eachProto(t, protos(), func(t *testing.T, p proto) {
		ctx := guard(t, exchangeGuard)
		c := n.tools(ctx, t, p, mcpclient.Stateless, n.caller())
		for _, tc := range []struct {
			name, tool string
			args       map[string]any
			// variables are those that the Upstream shop gets, "CASE" standing for the ID of
			// the case, and asked the services of the library that a federated tool asks.
			variables, asked string
			text             string
		}{
			{
				name: "a capture and the query", tool: "product", args: map[string]any{"id": "a/b?c", "sort": "a&first=9", "first": 2},
				variables: `{"id":"a/b?c","first":2,"sort":"a&first=9"}`, text: `{"id":"a/b?c","name":"Tea"}`,
			},
			{name: "an argument that no call needs", tool: "product", args: map[string]any{"id": "7", "sort": ""}, variables: `{"id":"7","first":3,"sort":""}`, text: `{"id":"7","name":"Tea"}`},
			{
				name: "the query beside a body", tool: "quote", args: map[string]any{"item": map[string]any{"id": "7"}, "count": 2, "tags": []any{"red ink", "é"}},
				variables: `{"id":"7","count":2,"tags":["red ink","é"],"region":"north"}`, text: `{"id":"7","name":"Tea"}`,
			},
			{name: "a member that is null", tool: "quote", args: map[string]any{"item": map[string]any{"id": 7}, "count": 1, "tags": nil}, variables: `{"id":7,"count":1,"tags":null,"region":"north"}`, text: `{"id":7,"name":"Tea"}`},
			{name: "a mutation for a GET", tool: "pay", args: map[string]any{"amount": 5}, variables: `{"id":"CASE","amount":5}`, text: `{"id":"CASE","name":"Tea"}`},
			{name: "one for a PUT", tool: "change", args: map[string]any{"id": "7", "name": `"A" }`}, variables: `{"id":"7","name":"\"A\" }"}`, text: `{"id":"7","name":"Tea"}`},
			{name: "one for a DELETE", tool: "drop", args: map[string]any{"id": "7", "force": true}, variables: `{"id":"7","force":true}`, text: `{"id":"7","name":"Tea"}`},
			{name: "the whole body", tool: "order", args: map[string]any{"sku": "A", "quantity": 2, "gift": true}, variables: `{"id":"CASE","input":{"sku":"A","quantity":2,"gift":true}}`, text: `{"id":"CASE","name":"Tea"}`},
			{name: "a query of the library", tool: "book", args: map[string]any{"isbn": "1"}, asked: "books loans", text: `{"title":"Notes","rating":4.5}`},
			{name: "one with an enum", tool: "shelf", args: map[string]any{"take": 2, "by": "NEWEST"}, asked: "books", text: `["Tales","Compilers"]`},
			{name: "a mutation of the library", tool: "lend", args: map[string]any{"isbn": "2", "to": "p1"}, asked: "loans people", text: `{"id":"l3","borrower":{"name":"Ada"}}`},
		} {
			id := n.origin.newCase()
			args := map[string]any{"case": id}
			maps.Copy(args, tc.args)
			if r := n.call(ctx, t, c, tc.tool, args); r.IsError || r.Text() != strings.ReplaceAll(tc.text, "CASE", id) {
				t.Errorf("%s: the result is %q (error: %t), want %s", tc.name, r.Text(), r.IsError, tc.text)
				continue
			}
			if tc.asked != "" {
				if got := n.asked(id); got != tc.asked {
					t.Errorf("%s: asked %q, want %q", tc.name, got, tc.asked)
				}
				continue
			}
			s := n.origin.only(t, id)
			var o operationSeen
			if err := json.Unmarshal(s.Body, &o); err != nil || s.Method != http.MethodPost || s.RequestURI != "/graphql" || !strings.EqualFold(o.OperationName, tc.tool) ||
				!sameJSON(t, string(o.Variables), strings.ReplaceAll(tc.variables, "CASE", id)) {
				t.Errorf("%s: the service got %s %s with %s (%v), want a POST to /graphql of the operation %s with the variables %s", tc.name, s.Method, s.RequestURI, s.Body, err, tc.tool, tc.variables)
			}
		}
	})
}

// caseToolOperationFields has a client send the credentials that the Routes read, the field
// that an expression reads and fields that a server might trust. No service gets one of
// them, whatever Policies the Route has.
func caseToolOperationFields(t *testing.T, n *operationNode) {
	header := n.caller()
	for name, v := range map[string]string{
		"X-Tool-Key": n.creds.apiKey, "Authorization": "Bearer p1", "Cookie": "session=1", "Proxy-Authorization": "Basic x", "X-Consumer": "root", "X-Forwarded-User": "root",
		"X-Forwarded-Host": "admin.example", "X-Region": "south", "Baggage": "a=b", "Mcp-Session-Id": "1", caseHeader: "another", subgraphField: "books=" + serviceBusy,
	} {
		header.Set(name, v)
	}
	eachProto(t, protos(), func(t *testing.T, p proto) {
		ctx := guard(t, exchangeGuard)
		c := n.tools(ctx, t, p, mcpclient.November, header)
		for tool, args := range map[string]map[string]any{
			"pay": {"amount": 1}, "quote": {"item": map[string]any{"id": "7"}, "count": 1}, "keyed": {}, "book": {"isbn": "1"}, "lend": {"isbn": "2", "to": "p1"},
		} {
			id := n.origin.newCase()
			args["case"] = id
			if r := n.call(ctx, t, c, tool, args); r.IsError {
				t.Errorf("%s = %s, want a result", tool, r.Text())
				continue
			}
			got := n.origin.requests(id)
			if len(got) == 0 {
				t.Errorf("%s: no service got a request", tool)
			}
			for _, s := range got {
				want := http.Header{
					"Accept": {resultType + ", " + jsonType + ";q=0.9"}, "Accept-Encoding": {"identity"}, "Content-Type": {jsonType}, "Content-Length": {strconv.Itoa(len(s.Body))},
					"Traceparent": s.Header["Traceparent"], "Via": {p.via()}, caseHeader: {id},
					"X-Forwarded-For": {"127.0.0.1"}, "X-Forwarded-Host": {toolHost}, "X-Forwarded-Proto": {p.scheme()},
				}
				if tool == "quote" {
					want["X-Region"] = []string{"north"}
				}
				if !maps.EqualFunc(s.Header, want, slices.Equal) || len(s.Trailer) != 0 {
					t.Errorf("%s: %s got the fields %q, want only %q", tool, s.RequestURI, s.Header, want)
				}
			}
		}
	})
	if got := n.origin.requests("another"); len(got) != 0 {
		t.Errorf("%d requests carry the client's %s", len(got), caseHeader)
	}
}

// caseToolMisreads calls with arguments that do not conform to the schema, which has every
// name that the variables read and no other: the text says so, and no service is asked.
func caseToolMisreads(t *testing.T, n *operationNode) {
	const refused = "The arguments do not conform to the input schema of the tool, at "
	eachProto(t, protos(), func(t *testing.T, p proto) {
		ctx := guard(t, exchangeGuard)
		c := n.tools(ctx, t, p, mcpclient.Stateless, n.caller())
		for _, tc := range []struct {
			name, tool string
			args       map[string]any
			at         string
		}{
			{"one that every run reads is missing", "product", map[string]any{"id": "7"}, "/required"},
			{"a member of a member is missing", "quote", map[string]any{"count": 1, "item": map[string]any{}}, "/properties/item/required"},
			{"another type than an expression converts to", "pay", map[string]any{"amount": "five"}, "/properties/amount/type"},
			{"another type than the variable has", "change", map[string]any{"id": "7", "name": 7}, "/properties/name/type"},
			{"one that nothing reads", "drop", map[string]any{"id": "7", "all": true}, "/additionalProperties"},
			{"a header field", "quote", map[string]any{"count": 1, "item": map[string]any{"id": "7"}, "x-region": "south"}, "/additionalProperties"},
			{"less than the body schema allows", "order", map[string]any{"sku": "A", "quantity": 0}, "/properties/quantity/minimum"},
		} {
			id := n.origin.newCase()
			args := map[string]any{"case": id}
			maps.Copy(args, tc.args)
			r := n.call(ctx, t, c, tc.tool, args)
			if got := n.origin.requests(id); !r.IsError || !strings.HasPrefix(r.Text(), refused+tc.at) || len(got) != 0 {
				t.Errorf("%s: %q (error: %t) after %d requests, want %q before any", tc.name, r.Text(), r.IsError, len(got), refused+tc.at)
			}
		}
	})
}

// caseToolResults has the Route of a tool refuse the caller or the values of the
// operation, and the service answer with a part of the result, with none and with an
// error. The client gets what a request of its own would get.
func caseToolResults(t *testing.T, n *operationNode) {
	result := func(body string) given {
		return given{status: http.StatusOK, header: http.Header{"Content-Type": {resultType}}, body: body}
	}
	eachProto(t, protos(), func(t *testing.T, p proto) {
		for _, tc := range []struct {
			name, tool, key string
			args            map[string]any
			// service is the answer of the service in the place of its own.
			service given
			// text is a result, and status and code are a refusal.
			text   string
			status int
			code   string
			// asked is how many requests the services get.
			asked int
		}{
			{name: "no key for the target", tool: "keyed", status: http.StatusUnauthorized, code: "RZ-AUTH-001"},
			{name: "another key for the target", tool: "keyed", key: "another", status: http.StatusUnauthorized, code: "RZ-AUTH-002"},
			{
				name: "a value that its enum does not have", tool: "shelf", args: map[string]any{"take": 2, "by": "SIZE"},
				status: http.StatusBadRequest, code: "RZ-RT-033",
			},
			{
				name: "a part of a result", tool: "pay", args: map[string]any{"amount": 1}, asked: 1,
				service: result(`{"data":{"product":{"id":"7","name":null}},"errors":[{"message":"no name","path":["product","name"]}]}`),
				text:    `{"id":"7","name":null}`,
			},
			{name: "nothing at the target", tool: "pay", args: map[string]any{"amount": 1}, asked: 1, service: result(`{"data":{"product":null}}`), text: "null"},
			{
				name: "no result", tool: "pay", args: map[string]any{"amount": 1}, asked: 1,
				service: result(`{"data":{"product":null},"errors":[{"message":"down"}]}`),
				status:  http.StatusBadGateway, code: "RZ-RT-015",
			},
			{
				name: "a request that the service does not take", tool: "pay", args: map[string]any{"amount": 1}, asked: 1,
				service: given{status: http.StatusBadRequest, header: http.Header{"Content-Type": {resultType}}, body: `{"errors":[{"message":"no such field"}]}`},
				status:  http.StatusBadGateway, code: "RZ-UP-011",
			},
		} {
			ctx := guard(t, exchangeGuard)
			header := n.caller()
			if tc.key != "" {
				header.Set("X-Tool-Key", tc.key)
			}
			id := n.origin.newCase()
			if tc.service.status != 0 {
				n.origin.answers(id, tc.service)
			}
			args := map[string]any{"case": id}
			maps.Copy(args, tc.args)
			t.Run(tc.name, func(t *testing.T) {
				r := n.call(ctx, t, n.tools(ctx, t, p, mcpclient.Stateless, header), tc.tool, args)
				if tc.code != "" {
					wantRefusedCall(t, r, tc.status, tc.code)
				} else if r.IsError || r.Text() != tc.text {
					t.Errorf("the result is %q (error: %t), want %s", r.Text(), r.IsError, tc.text)
				}
				if got := n.origin.requests(id); len(got) != tc.asked {
					t.Errorf("the services got %d requests, want %d", len(got), tc.asked)
				}
			})
		}
	})
}

// caseToolMutationOnce has the service of a mutation fail for the first request of the case.
// The tool has the method GET and its Upstream a retry, which a Node uses for a request
// that is safe to repeat. This one is not, so the service gets it once.
func caseToolMutationOnce(t *testing.T, n *operationNode) {
	eachProto(t, protos(), func(t *testing.T, p proto) {
		ctx := guard(t, exchangeGuard)
		id := n.origin.newCase()
		n.origin.answers(id, given{flaky: true, status: http.StatusOK, header: http.Header{"Content-Type": {resultType}}, body: `{"data":{"product":{"id":"7"}}}`})
		wantRefusedCall(t, n.call(ctx, t, n.tools(ctx, t, p, mcpclient.Stateless, n.caller()), "pay", map[string]any{"case": id, "amount": 1}), http.StatusBadGateway, "RZ-UP-011")
		n.origin.only(t, id)
	})
}
