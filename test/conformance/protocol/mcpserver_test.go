// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

//go:build integration

package protocol

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"maps"
	"net/http"
	"path"
	"reflect"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/ravindu-rev/ruralz/internal/testkit/mcpclient"
	"github.com/ravindu-rev/ruralz/internal/testkit/mockidp"
	"github.com/ravindu-rev/ruralz/internal/testkit/topology"
)

const (
	// toolHost is the host of the Routes that the tools of toolsBundle call.
	toolHost = "tools.conformance.test"
	// toolBodyLimit is limits.maxRequestBodyBytes and
	// limits.maxResponseBodyBytes of toolsBundle.
	toolBodyLimit = 64 << 10
	// holdTimeout is the timeout of the Route hold, below that of the MCP Route.
	holdTimeout = 5 * time.Second
)

// callee is a tool of toolsBundle and the Route it calls.
type callee struct {
	// name is the name of both.
	name, method string
	// path is what the path of the Route has behind /tools/{case}/.
	path string
	// input are the properties of the input schema beside case.
	input string
	// policies are those of the Route beside case-name, and spec its further
	// fields in the place of an Upstream.
	policies []string
	spec     string
}

// callees returns the tools of toolsBundle in the order of tools/list.
func callees() []callee {
	const toH1 = "  upstreams: [{name: h1}]\n"
	return []callee{
		{name: "find", method: "GET", path: "find/ok", input: "q: {type: string}, tags: {type: array, items: {type: string}}, limit: {type: integer, x-mcp-header: Limit}", spec: toH1},
		{name: "add", method: "POST", path: "add/ok", input: "sku: {type: string}, quantity: {type: integer, minimum: 1}", spec: toH1},
		{name: "replace", method: "PUT", path: "replace/ok", input: "sku: {type: string}", spec: toH1},
		{name: "remove", method: "DELETE", path: "remove/ok", input: "force: {type: boolean}", spec: toH1},
		{name: "keyed", method: "GET", path: "keyed/ok", policies: []string{"tool-key"}, spec: toH1},
		{name: "owned", method: "GET", path: "owned/ok", policies: []string{"jwt"}, spec: "  upstreams: [{name: h2}]\n"},
		{name: "again", method: "GET", path: "again/" + bFlaky, spec: "  upstreams: [{name: again}]\n"},
		{name: "both", method: "GET", path: "both", spec: `  composition:
    mode: aggregate
    steps:
      - {name: one, upstream: h1, path: /one/json, group: one}
      - {name: two, upstream: h2, path: /two/json, group: two}
`},
		{name: "mirrored", method: "GET", path: "mirrored/ok", spec: toH1 + "  mirrors: [{upstream: h2}]\n"},
		{name: "denied", method: "GET", path: "denied/ok", policies: []string{"nobody"}, spec: toH1},
		{name: "once", method: "GET", path: "once/ok", policies: []string{"once"}, spec: toH1},
		{name: "big", method: "GET", path: bBig, input: "size: {type: integer}", spec: toH1},
		{name: "events", method: "GET", path: "events/" + bFlakyEvents, spec: "  upstreams: [{name: again}]\n"},
		{name: "hold", method: "GET", path: bHold, spec: toH1 + "  timeout: " + holdTimeout.String() + "\n"},
	}
}

// toolsBundle renders the Bundle of the MCP Server cases: the listeners web and
// secure, the second with http3; the origin transports h1 and h2, and h1 with a retry as again; the
// Route of each of callees, whose Policy case-name gives the origin the argument
// case as the ID of the case; the Route export, which takes one path away from
// the Route find; and the MCP Routes /mcp and /mcp-listed behind auth.api-key,
// the second also behind an allow list of tools. The server offers callees
// without those of leave.
func toolsBundle(o *origin, c *credentials, leave ...string) []byte {
	var b strings.Builder
	fmt.Fprintf(&b, `apiVersion: ruralz/v1alpha1
kind: Gateway
metadata:
  name: tools
spec:
  admin:
    port: 9901
  listeners:
    - name: web
      protocol: http
      port: 8080
    - name: secure
      protocol: https
      port: 8443%s
      tls:
        certificates:
          - name: main
            certificate: {secretRef: {provider: file, name: /etc/ruralz/tls/main.crt}}
            privateKey: {secretRef: {provider: file, name: /etc/ruralz/tls/main.key}}
  limits:
    maxRequestHeaderBytes: 16Ki
    maxRequestBodyBytes: 64Ki
    maxResponseBodyBytes: 64Ki
---
apiVersion: ruralz/v1alpha1
kind: Consumer
metadata: {name: alice}
spec:
  credentials:
    apiKeys: [{name: primary, hash: "%s"}]
---
apiVersion: ruralz/v1alpha1
kind: Policy
metadata: {name: mcp-key}
spec: {type: auth.api-key, config: {header: x-api-key}}
---
apiVersion: ruralz/v1alpha1
kind: Policy
metadata: {name: tool-key}
spec: {type: auth.api-key, config: {header: x-tool-key}}
---
apiVersion: ruralz/v1alpha1
kind: Policy
metadata: {name: jwt}
spec:
  type: auth.jwt
  config:
    issuers: [{issuer: "%s", jwksUrl: "%s", audiences: [conformance]}]
---
apiVersion: ruralz/v1alpha1
kind: Policy
metadata: {name: case-name}
spec:
  type: headers
  config:
    request:
      set: [{name: x-conformance-case, valueExpression: request.pathParams.case}]
---
apiVersion: ruralz/v1alpha1
kind: Policy
metadata: {name: nobody}
spec: {type: authz.cel, config: {rule: 'false'}}
---
apiVersion: ruralz/v1alpha1
kind: Policy
metadata: {name: once}
spec: {type: ratelimit, config: {key: '"all"', limits: [{requests: 1, window: 1h}], localOnly: true}}
---
apiVersion: ruralz/v1alpha1
kind: Policy
metadata: {name: listed}
spec: {type: authz.cel, config: {rule: 'request.body.method != "tools/call" || request.body.params.name == "find"'}}
`, http3Lines(), apiKeyHash(c.apiKey), c.idp.Issuer(), c.idp.JWKSURL())
	for _, u := range []struct{ name, spec, retries string }{
		{"h1", `endpoints: [{address: "` + o.addr(upH1) + `"}]`, "retries: {attempts: 0}"},
		{"h2", `endpoints: [{address: "` + o.addr(upH2) + `"}]` + "\n  tls: {}", "retries: {attempts: 0}"},
		{"again", `endpoints: [{address: "` + o.addr(upH1) + `"}]`, "retries: {attempts: 1}"},
	} {
		fmt.Fprintf(&b, "---\napiVersion: ruralz/v1alpha1\nkind: Upstream\nmetadata: {name: %s}\nspec:\n  protocol: http\n  connectTimeout: %s\n  %s\n  %s\n", u.name, originConnectTimeout, u.spec, u.retries)
	}
	var tools strings.Builder
	for _, c := range callees() {
		fmt.Fprintf(&b, "---\napiVersion: ruralz/v1alpha1\nkind: Route\nmetadata: {name: %s}\nspec:\n  match:\n    hosts: [%s]\n    path: {template: \"/tools/{case}/%s\"}\n    methods: [%s]\n  policies:\n    - name: case-name\n", c.name, toolHost, c.path, c.method)
		for _, p := range c.policies {
			fmt.Fprintf(&b, "    - name: %s\n", p)
		}
		b.WriteString(c.spec)
		if slices.Contains(leave, c.name) {
			continue
		}
		input := "case: {type: string, x-mcp-header: Case}"
		if c.input != "" {
			input += ", " + c.input
		}
		fmt.Fprintf(&tools, "      - name: %s\n        route: %s\n        description: Calls %s.\n        inputSchema: {type: object, required: [case], properties: {%s}}\n", c.name, c.name, c.name, input)
	}
	fmt.Fprintf(&b, `---
apiVersion: ruralz/v1alpha1
kind: Route
metadata: {name: export}
spec:
  match:
    hosts: [%s]
    path: {exact: /tools/export/find/ok}
  upstreams: [{name: h1}]
---
apiVersion: ruralz/v1alpha1
kind: Policy
metadata: {name: tools}
spec:
  type: ai.mcp
  config:
    serverName: conformance
    instructions: Call find first.
    allowOrigins: ["%s"]
    tools:
%s---
apiVersion: ruralz/v1alpha1
kind: Route
metadata: {name: mcp}
spec:
  match:
    path: {exact: /mcp}
  policies: [{name: mcp-key}, {name: tools}]
---
apiVersion: ruralz/v1alpha1
kind: Route
metadata: {name: mcp-listed}
spec:
  match:
    path: {exact: /mcp-listed}
  policies: [{name: mcp-key}, {name: listed}, {name: tools}]
`, toolHost, corsOrigin, tools.String())
	return []byte(b.String())
}

// TestMCPServer checks the MCP Server that an ai.mcp Policy makes of a Route,
// against one Node: what it answers to each message on every client protocol, and
// what the origin gets of a tool call.
func TestMCPServer(t *testing.T) {
	t.Parallel()
	node.NeedServed(t, agentTraffic())
	t.Logf("rule: %s", mcpServerDoc)
	g := startTools(t, newTopology(t), "")
	t.Run("a conversation in each version", func(t *testing.T) { caseConversations(t, g) })
	t.Run("what the server refuses", func(t *testing.T) { caseServerRefusals(t, g) })
	t.Run("a call is a request of the Node", func(t *testing.T) { caseToolRequests(t, g) })
	t.Run("nothing of the client crosses but the arguments", func(t *testing.T) { caseToolFields(t, g) })
	t.Run("arguments stay in their place", func(t *testing.T) { caseToolArguments(t, g) })
	t.Run("the refusals of the target", func(t *testing.T) { caseToolRefusals(t, g) })
	t.Run("the allow list before the server", func(t *testing.T) { caseListedTools(t, g) })
	t.Run("a client that leaves", func(t *testing.T) { caseToolClientLeaves(t, g) })
	t.Run("a target that takes too long", func(t *testing.T) { caseToolTimeout(t, g) })
	// The last two change the Bundle.
	t.Run("a client behind a proxy", func(t *testing.T) { caseToolBehindProxy(t, g) })
	t.Run("a Revision with other tools", func(t *testing.T) { caseToolRevision(t, g) })
}

// startTools starts one Node on toolsBundle, with the lines telemetry in its
// Gateway, and the origin and the issuer of tokens behind it.
func startTools(t testing.TB, top *topology.Topology, telemetry string) *gateway {
	t.Helper()
	o := startOrigin(t, top)
	c := &credentials{apiKey: top.Canary()}
	var err error
	if c.idp, err = top.StartIDP(mockidp.Config{}); err != nil {
		t.Fatal(err)
	}
	cert, key, err := top.ServerCertificate()
	if err != nil {
		t.Fatal(err)
	}
	const fields = "spec:\n  admin:\n"
	bundle := bytes.Replace(toolsBundle(o, c), []byte(fields), []byte("spec:\n"+telemetry+"  admin:\n"), 1)
	nodes, err := top.AddNodes(t.Context(), 1, topology.NodeOptions{
		Bundle: bundle, Secrets: map[string][]byte{refMainCert: cert, refMainKey: key},
	})
	if err != nil {
		t.Fatal(err)
	}
	return &gateway{top: top, node: nodes[0], origin: o, tls: top.ClientTLS(), creds: c}
}

// caller returns the header section of the Consumer of the MCP Route.
func (g *gateway) caller() http.Header { return http.Header{"X-Api-Key": {g.creds.apiKey}} }

// tools returns a client of the MCP Route in version that lists the tools, which
// it needs for the header fields of a call.
func (g *gateway) tools(ctx context.Context, t testing.TB, p proto, version string, header http.Header) *mcpclient.Client {
	t.Helper()
	c := g.mcp(t, p, "", "/mcp", version, header) //nolint:contextcheck // the client dials on the test's context.
	if _, err := c.Connect(ctx); err != nil {
		t.Fatal(err)
	}
	if _, err := c.Tools(ctx); err != nil {
		t.Fatal(err)
	}
	return c
}

// mcpVersions are the versions the server speaks.
func mcpVersions() []string {
	return []string{mcpclient.Stateless, mcpclient.November, mcpclient.June}
}

func caseConversations(t *testing.T, g *gateway) {
	eachProto(t, protos(), func(t *testing.T, p proto) {
		for _, version := range mcpVersions() {
			t.Run(version, func(t *testing.T) {
				ctx := guard(t, exchangeGuard)
				c := g.mcp(t, p, "", "/mcp", version, g.caller())
				s, err := c.Connect(ctx)
				if err != nil {
					t.Fatal(err)
				}
				if s.Name != "conformance" || s.Version != topology.DisplayRevision(g.node.TestDigest()) || s.Instructions != "Call find first." || s.Protocol != version {
					t.Errorf("the server is %+v, want conformance of Revision %s in %s", s, topology.DisplayRevision(g.node.TestDigest()), version)
				}
				if _, ok := s.Capabilities["tools"]; !ok || len(s.Capabilities) != 1 {
					t.Errorf("the server can do %v, want tools alone", s.Capabilities)
				}
				if c.Session() != "" {
					t.Errorf("the server opened the session %q, and it keeps none", c.Session())
				}
				tools, err := c.Tools(ctx)
				if err != nil {
					t.Fatal(err)
				}
				var got, want []string
				for _, tl := range tools {
					got = append(got, tl.Name)
				}
				for _, cl := range callees() {
					want = append(want, cl.name)
				}
				if !slices.Equal(got, want) {
					t.Fatalf("tools/list = %q, want %q in this order", got, want)
				}
				// What HTTP promises of the method of each tool.
				hints := map[string]string{
					"GET": `{"readOnlyHint":true}`, "POST": `{"readOnlyHint":false}`, "PUT": `{"readOnlyHint":false,"idempotentHint":true}`,
					"DELETE": `{"readOnlyHint":false,"destructiveHint":true,"idempotentHint":true}`,
				}
				for i, cl := range callees() {
					if got := string(tools[i].Annotations); got != hints[cl.method] {
						t.Errorf("the annotations of the %s tool %s are %s, want %s", cl.method, cl.name, got, hints[cl.method])
					}
				}
				id := g.origin.newCase()
				if r, err := c.Call(ctx, "find", map[string]any{"case": id, "limit": 3}); err != nil || r.IsError || r.Text() != "ok" {
					t.Errorf("tools/call = %+v, %v, want the origin's ok", r, err)
				}
				if got := g.origin.only(t, id); got.RequestURI != "/tools/"+id+"/find/ok?limit=3" {
					t.Errorf("the origin got %s", got.RequestURI)
				}
				if err := c.Notify(ctx, "notifications/cancelled", map[string]any{"requestId": 1}); err != nil { //nolint:misspell // the word of MCP.
					t.Errorf("a notification = %v, want 202", err)
				}
				// The other version's methods are unknown in this one.
				other, status := "server/discover", http.StatusOK
				if version == mcpclient.Stateless {
					other, status = "ping", http.StatusNotFound
				} else if err := c.Ping(ctx); err != nil {
					t.Errorf("ping = %v", err)
				}
				for _, method := range []string{other, "resources/list", "prompts/list", "completion/complete"} {
					_, err := c.Request(ctx, method, nil)
					var e *mcpclient.RPCError
					if !errors.As(err, &e) || e.Code != -32601 || e.Status != status {
						t.Errorf("%s = %v, want JSON-RPC error -32601 with status %d", method, err, status)
					}
				}
			})
		}
	})
}

// rpcError is what the cases read of a JSON-RPC error.
type rpcError struct {
	ID    json.RawMessage `json:"id"`
	Error struct {
		Code int `json:"code"`
		Data struct {
			Code      string   `json:"code"`
			Supported []string `json:"supported"`
			Requested string   `json:"requested"`
		} `json:"data"`
	} `json:"error"`
}

// caseServerRefusals sends what the table of checks refuses, on every client
// protocol: a problem document for what no message can come with, else a JSON-RPC
// error, both with RZ-AI-002.
func caseServerRefusals(t *testing.T, g *gateway) {
	const (
		jsonType  = "application/json"
		meta      = `"_meta":{"io.modelcontextprotocol/protocolVersion":"2026-07-28","io.modelcontextprotocol/clientCapabilities":{}}`
		list      = `{"jsonrpc":"2.0","id":7,"method":"tools/list"}`
		stateless = `{"jsonrpc":"2.0","id":7,"method":"tools/list","params":{` + meta + `}}`
		call      = `{"jsonrpc":"2.0","id":7,"method":"tools/call","params":{` + meta + `,"name":"find","arguments":{"case":"none","limit":3}}}`
	)
	november := [2]string{"MCP-Protocol-Version", mcpclient.November}
	july := [2]string{"MCP-Protocol-Version", mcpclient.Stateless}
	fields := func(f ...[2]string) [][2]string { return append([][2]string{{"Content-Type", jsonType}}, f...) }
	for _, tc := range []struct {
		name   string
		method string
		header [][2]string
		body   string
		status int
		// rpc is the code of the JSON-RPC error, 0 for a problem document.
		rpc int
		// id is the id of the error, "" for none.
		id string
	}{
		{name: "GET", method: http.MethodGet, header: [][2]string{november, {"Accept", eventStreamType}}, status: 405},
		{name: "DELETE", method: http.MethodDelete, header: [][2]string{november, {"Mcp-Session-Id", "1"}}, status: 405},
		{name: "HEAD", method: http.MethodHead, header: [][2]string{november}, status: 405},
		{name: "OPTIONS", method: http.MethodOptions, header: [][2]string{november}, status: 405},
		{name: "PUT with a message", method: http.MethodPut, header: fields(november), body: list, status: 405},
		{name: "another origin", header: fields(november, [2]string{"Origin", "https://evil.example"}), body: list, status: 403},
		{name: "the origin null", header: fields(november, [2]string{"Origin", "null"}), body: list, status: 403},
		{name: "another origin beside an allowed one", header: fields(november, [2]string{"Origin", corsOrigin}, [2]string{"Origin", "https://evil.example"}), body: list, status: 403},

		{name: "no media type", header: [][2]string{november}, body: list, status: 400, rpc: -32600},
		{name: "a form", header: [][2]string{november, {"Content-Type", "application/x-www-form-urlencoded"}}, body: list, status: 400, rpc: -32600},
		{name: "no JSON", header: fields(november), body: `{"jsonrpc":"2.0","id":7,"method":"tools/list"`, status: 400, rpc: -32700},
		{name: "a repeated member", header: fields(november), body: `{"jsonrpc":"2.0","id":7,"method":"tools/list","meth\u006fd":"tools/call"}`, status: 400, rpc: -32700},
		{name: "a batch", header: fields(november), body: "[" + list + "]", status: 400, rpc: -32600},
		{name: "a client response", header: fields(november), body: `{"jsonrpc":"2.0","id":7,"result":{}}`, status: 400, rpc: -32600},
		{name: "a member in another case", header: fields(november), body: `{"jsonrpc":"2.0","id":7,"method":"tools/list","Method":"tools/call"}`, status: 400, rpc: -32600},
		{name: "a call without an id", header: fields(november), body: `{"jsonrpc":"2.0","method":"tools/call","params":{"name":"find","arguments":{"case":"none"}}}`, status: 400, rpc: -32600},

		{name: "no version", header: fields(), body: list, status: 400, rpc: -32020, id: "7"},
		{name: "two versions", header: fields(november, july), body: list, status: 400, rpc: -32020, id: "7"},
		{name: "a version the server does not speak", header: fields([2]string{"MCP-Protocol-Version", "2025-03-26"}), body: list, status: 400, rpc: -32022, id: "7"},
		{name: "no Mcp-Method", header: fields(july), body: stateless, status: 400, rpc: -32020, id: "7"},
		{name: "another Mcp-Method", header: fields(july, [2]string{"Mcp-Method", "tools/call"}), body: stateless, status: 400, rpc: -32020, id: "7"},
		{name: "another Mcp-Name", header: fields(july, [2]string{"Mcp-Method", "tools/call"}, [2]string{"Mcp-Name", "add"}, [2]string{"Mcp-Param-Case", "none"}, [2]string{"Mcp-Param-Limit", "3"}), body: call, status: 400, rpc: -32020, id: "7"},
		{name: "no Mcp-Param", header: fields(july, [2]string{"Mcp-Method", "tools/call"}, [2]string{"Mcp-Name", "find"}, [2]string{"Mcp-Param-Case", "none"}), body: call, status: 400, rpc: -32020, id: "7"},
		{name: "another Mcp-Param", header: fields(july, [2]string{"Mcp-Method", "tools/call"}, [2]string{"Mcp-Name", "find"}, [2]string{"Mcp-Param-Case", "none"}, [2]string{"Mcp-Param-Limit", "4"}), body: call, status: 400, rpc: -32020, id: "7"},
		{name: "no _meta", header: fields(july, [2]string{"Mcp-Method", "tools/list"}), body: list, status: 400, rpc: -32602, id: "7"},
		{name: "a tool the server does not have", header: fields(november), body: `{"jsonrpc":"2.0","id":"a","method":"tools/call","params":{"name":"export"}}`, status: 200, rpc: -32602, id: `"a"`},
		{name: "a cursor", header: fields(november), body: `{"jsonrpc":"2.0","id":7,"method":"tools/list","params":{"cursor":"2"}}`, status: 200, rpc: -32602, id: "7"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			for _, p := range servedProtos() {
				req := request{Method: tc.method, Target: "/mcp", Header: append(slices.Clone(tc.header), [2]string{"X-Api-Key", g.creds.apiKey})}
				if req.Method == "" {
					req.Method = http.MethodPost
				}
				if tc.body != "" {
					req.Body = []byte(tc.body)
				}
				r := g.do(t, p, req)
				if tc.rpc == 0 {
					wantProblem(t, r, tc.status, "RZ-AI-002")
					if allow := r.Header.Get("Allow"); (allow == http.MethodPost) != (tc.status == http.StatusMethodNotAllowed) {
						t.Errorf("over %v: Allow %q with status %d", p, allow, tc.status)
					}
					continue
				}
				var e rpcError
				if err := json.Unmarshal(r.Body, &e); err != nil || r.Status != tc.status || r.Header.Get("Content-Type") != jsonType {
					t.Fatalf("over %v: %v with %q, want a JSON-RPC error with status %d", p, r, r.Header.Get("Content-Type"), tc.status)
				}
				if e.Error.Code != tc.rpc || e.Error.Data.Code != "RZ-AI-002" || string(e.ID) != tc.id {
					t.Errorf("over %v: %s, want error %d of request %s with RZ-AI-002", p, r.Body, tc.rpc, tc.id)
				}
				if tc.rpc == -32022 && (!slices.Equal(e.Error.Data.Supported, mcpVersions()) || e.Error.Data.Requested != "2025-03-26") {
					t.Errorf("over %v: %s, want the versions the server speaks", p, r.Body)
				}
			}
		})
	}
	if got := g.origin.requests("none"); len(got) != 0 {
		t.Errorf("the origin got %d requests of refused calls", len(got))
	}
	// An allowed origin is served, and the server needs a key like any Route.
	eachProto(t, protos(), func(t *testing.T, p proto) {
		if r := g.do(t, p, request{Method: http.MethodPost, Target: "/mcp", Header: fields(november, [2]string{"Origin", corsOrigin}, [2]string{"X-Api-Key", g.creds.apiKey}), Body: []byte(list)}); r.Status != http.StatusOK {
			t.Errorf("a request of an allowed origin = %v, want 200", r)
		}
		wantProblem(t, g.do(t, p, request{Method: http.MethodPost, Target: "/mcp", Header: fields(november), Body: []byte(list)}), http.StatusUnauthorized, "RZ-AUTH-001")
	})
}

// caseToolRequests compares the requests that calls become.
func caseToolRequests(t *testing.T, g *gateway) {
	eachProto(t, protos(), func(t *testing.T, p proto) {
		ctx := guard(t, exchangeGuard)
		c := g.tools(ctx, t, p, mcpclient.Stateless, g.caller())
		for _, tc := range []struct {
			tool string
			args map[string]any
			// line and body are the request that the origin gets, "CASE" standing
			// for the ID of the case.
			line, body string
		}{
			{"find", map[string]any{"q": "a b&c=d/é", "tags": []any{"x", "y"}, "limit": json.Number("10")}, "GET /tools/CASE/find/ok?limit=10&q=a%20b%26c%3Dd%2F%C3%A9&tags=x&tags=y", ""},
			{"add", map[string]any{"sku": "A-1", "quantity": 2}, "POST /tools/CASE/add/ok", `{"quantity":2,"sku":"A-1"}`},
			{"add", nil, "POST /tools/CASE/add/ok", "{}"},
			{"replace", map[string]any{"sku": "A-2"}, "PUT /tools/CASE/replace/ok", `{"sku":"A-2"}`},
			{"remove", map[string]any{"force": true}, "DELETE /tools/CASE/remove/ok?force=true", ""},
			{"events", nil, "GET /tools/CASE/events/flaky-events", ""},
		} {
			id := g.origin.newCase()
			args := map[string]any{"case": id}
			maps.Copy(args, tc.args)
			var r *mcpclient.CallResult
			err := advancing(ctx, g.top, func() (err error) {
				r, err = c.Call(ctx, tc.tool, args)
				return err
			})
			want := "ok"
			if tc.tool == "events" {
				// The Node reads an event stream whole for the result.
				want = "data: one\n\ndata: two\n\n"
			}
			if err != nil || r.IsError || r.Text() != want {
				t.Fatalf("%s = %+v, %v, want %q", tc.tool, r, err, want)
			}
			got, media := g.origin.requests(id), ""
			if tc.body != "" {
				media = "application/json"
			}
			for _, s := range got {
				if line := s.Method + " " + s.RequestURI; line != strings.ReplaceAll(tc.line, "CASE", id) || string(s.Body) != tc.body || s.Header.Get("Content-Type") != media {
					t.Errorf("%s: the origin got %s with %q %q, want %s with %q", tc.tool, line, s.Header.Get("Content-Type"), s.Body, tc.line, tc.body)
				}
			}
		}
	})
}

// caseToolFields has a client send every credential that a target Route reads,
// and fields that a server might trust. The origin gets none of them, whatever
// Policies the target has, on no leg of the call.
func caseToolFields(t *testing.T, g *gateway) {
	header := g.caller()
	for name, v := range map[string]string{
		"X-Tool-Key": g.creds.apiKey, "Authorization": "Bearer " + token(t, g.top, g.creds.idp, map[string]any{"sub": "alice", "aud": "conformance"}),
		"Cookie": "session=1", "Proxy-Authorization": "Basic x", "X-Consumer": "root", "X-Forwarded-User": "root", "X-Forwarded-Host": "admin.example",
		"X-Http-Method-Override": "DELETE", "X-Original-Url": "/admin", "Range": "bytes=0-0", "If-None-Match": `"1"`, "Baggage": "a=b",
		"Mcp-Session-Id": "1", "Last-Event-Id": "1", "Referer": "https://a.example/", caseHeader: "another",
	} {
		header.Set(name, v)
	}
	eachProto(t, protos(), func(t *testing.T, p proto) {
		ctx := guard(t, exchangeGuard)
		c := g.tools(ctx, t, p, mcpclient.November, header)
		for tool, legs := range map[string]int{"find": 1, "add": 1, "keyed": 1, "owned": 1, "again": 2, "both": 2, "mirrored": 2} {
			id := g.origin.newCase()
			args := map[string]any{"case": id}
			if tool == "add" {
				args["quantity"] = 1
			}
			if r := g.call(ctx, t, c, tool, args); r.IsError {
				t.Errorf("%s = %s, want a result", tool, r.Text())
				continue
			}
			got, err := g.origin.waitRequests(ctx, id, legs)
			if err != nil || len(got) != legs {
				t.Errorf("%s: %d requests, %v, want %d", tool, len(got), err, legs)
			}
			for _, s := range got {
				want := http.Header{
					"Accept-Encoding": {"identity"}, "Traceparent": s.Header["Traceparent"], "Via": {p.via()}, caseHeader: {id},
					"X-Forwarded-For": {"127.0.0.1"}, "X-Forwarded-Host": {toolHost}, "X-Forwarded-Proto": {p.scheme()},
				}
				if tool == "add" {
					want["Content-Type"], want["Content-Length"] = []string{"application/json"}, []string{strconv.Itoa(len(s.Body))}
				}
				if !maps.EqualFunc(s.Header, want, slices.Equal) || len(s.Trailer) != 0 {
					t.Errorf("%s: %v got the fields %q, want only %q", tool, s.Upstream, s.Header, want)
				}
			}
		}
	})
	if got := g.origin.requests("another"); len(got) != 0 {
		t.Errorf("%d requests carry the client's %s", len(got), caseHeader)
	}
}

// call calls tool, while the timers of the Node run, and returns the result.
func (g *gateway) call(ctx context.Context, t testing.TB, c *mcpclient.Client, tool string, args map[string]any) *mcpclient.CallResult {
	t.Helper()
	var r *mcpclient.CallResult
	if err := advancing(ctx, g.top, func() (err error) {
		r, err = c.Call(ctx, tool, args)
		return err
	}); err != nil {
		t.Fatalf("%s: %v", tool, err)
	}
	return r
}

// wantRefusedCall fails t unless r is the error result of a call that the Node
// refused with status and code: the status line, for a 429 the line of its
// Retry-After, and the problem document of the request to the Route of the tool.
// It returns the value of the Retry-After.
func wantRefusedCall(t testing.TB, r *mcpclient.CallResult, status int, code string) string {
	t.Helper()
	head, body, _ := strings.Cut(r.Text(), "\n\n")
	line, field, _ := strings.Cut(head, "\n")
	after, named := strings.CutPrefix(field, "Retry-After: ")
	var doc problem
	if err := json.Unmarshal([]byte(body), &doc); err != nil || !r.IsError || line != fmt.Sprintf("HTTP %d %s", status, http.StatusText(status)) ||
		named != (status == http.StatusTooManyRequests) || !named && field != "" ||
		doc.Status != status || doc.Code != code || len(doc.RequestID) != 32 {
		t.Errorf("the result is %q (error: %t), want a %d problem document with %s, and a Retry-After for a 429 alone", r.Text(), r.IsError, status, code)
	}
	return after
}

// caseToolBehindProxy has the client behind a proxy that the Gateway trusts, which
// ended its TLS session or began one of its own toward the Node. Of a call the origin
// learns what it learns of a request of the client's own to the same Route, on every
// leg: who the client is, and with which scheme it came.
func caseToolBehindProxy(t *testing.T, g *gateway) {
	g.reload(t, bytes.Replace(toolsBundle(g.origin, g.creds), []byte("\n  admin:\n"), []byte("\n  trustedProxies: [\"127.0.0.0/8\"]\n  admin:\n"), 1))
	const client = "203.0.113.9"
	eachProto(t, protos(), func(t *testing.T, p proto) {
		ctx := guard(t, exchangeGuard)
		for _, tc := range []struct {
			name string
			// sent is what the proxy sends beside the message of the client.
			sent [][2]string
			// scheme is that of the client.
			scheme string
		}{
			{"it ended TLS", [][2]string{{"X-Forwarded-For", client}, {"X-Forwarded-Proto", "https"}}, "https"},
			{"it began TLS", [][2]string{{"X-Forwarded-For", client}, {"X-Forwarded-Proto", "http"}}, "http"},
			{"it does not say", [][2]string{{"X-Forwarded-For", client}}, p.scheme()},
			{"it says it in Forwarded", [][2]string{{"Forwarded", "for=" + client + ";proto=https"}}, "https"},
		} {
			header := g.caller()
			for _, f := range tc.sent {
				header.Set(f[0], f[1])
			}
			c := g.tools(ctx, t, p, mcpclient.Stateless, header)
			want := http.Header{"X-Forwarded-For": {client + ", 127.0.0.1"}, "X-Forwarded-Host": {toolHost}, "X-Forwarded-Proto": {tc.scheme}}
			for tool, legs := range map[string]int{"find": 1, "again": 2, "both": 2, "mirrored": 2} {
				id := g.origin.newCase()
				if r := g.call(ctx, t, c, tool, map[string]any{"case": id}); r.IsError {
					t.Errorf("%s: %s = %s, want a result", tc.name, tool, r.Text())
					continue
				}
				got, err := g.origin.waitRequests(ctx, id, legs)
				if err != nil || len(got) != legs {
					t.Errorf("%s: %s: %d requests, %v, want %d", tc.name, tool, len(got), err, legs)
				}
				for _, s := range got {
					if f := forwardingFields(s.Header); !maps.EqualFunc(f, want, slices.Equal) {
						t.Errorf("%s: %s: %v got the forwarding fields %q, want %q", tc.name, tool, s.Upstream, f, want)
					}
				}
			}
			if tc.sent[0][0] == "Forwarded" {
				// The proxy's own field goes on with a request of the client's own.
				continue
			}
			id := g.origin.newCase()
			wantOK(t, g.do(t, p, request{Target: "/tools/" + id + "/find/ok", Host: toolHost, Header: tc.sent}))
			if f := forwardingFields(g.origin.only(t, id).Header); !maps.EqualFunc(f, want, slices.Equal) {
				t.Errorf("%s: a request of the client's own had the forwarding fields %q, want %q", tc.name, f, want)
			}
		}
	})
}

// forwardingFields returns the fields of h that say where a request came from.
func forwardingFields(h http.Header) http.Header {
	out := http.Header{}
	for _, name := range []string{"Forwarded", "X-Forwarded-For", "X-Forwarded-Host", "X-Forwarded-Proto"} {
		if v, ok := h[name]; ok {
			out[name] = v
		}
	}
	return out
}

// caseToolArguments has arguments name another path, Route, host or method than
// those of the tool. Each stays the text of one segment, one query parameter or
// one member of the body, or the call makes no request.
func caseToolArguments(t *testing.T, g *gateway) {
	eachProto(t, protos(), func(t *testing.T, p proto) {
		ctx := guard(t, exchangeGuard)
		c := g.tools(ctx, t, p, mcpclient.November, g.caller())
		for _, tc := range []struct {
			name, tool string
			// segment follows the ID of the case in the argument case, and args
			// are the others.
			segment string
			args    map[string]any
			// line is the request that the origin gets, "CASE" standing for the
			// ID of the case, "" for none.
			line, body string
		}{
			{name: "a path in a segment", tool: "find", segment: "/../../admin", line: "GET /tools/CASE%2F..%2F..%2Fadmin/find/ok"},
			{name: "an escaped path in a segment", tool: "find", segment: "%2F..%2fadmin", line: "GET /tools/CASE%252F..%252fadmin/find/ok"},
			{name: "a query in a segment", tool: "find", segment: "?limit=9&q=1#x", line: "GET /tools/CASE%3Flimit%3D9%26q%3D1%23x/find/ok"},
			{name: "parameters in a segment", tool: "find", segment: ";a=1:80@b+c", line: "GET /tools/CASE%3Ba%3D1%3A80%40b%2Bc/find/ok"},
			{name: "a query in a parameter", tool: "find", args: map[string]any{"q": "a&limit=9#x"}, line: "GET /tools/CASE/find/ok?q=a%26limit%3D9%23x"},
			{name: "a line in a parameter", tool: "find", args: map[string]any{"q": "a\r\nX-Admin: 1"}, line: "GET /tools/CASE/find/ok?q=a%0D%0AX-Admin%3A%201"},
			{
				name: "names that no schema lists", tool: "find", args: map[string]any{"path": "/admin", "host": "admin.example", "method": "DELETE", "a&b=c": true},
				line: "GET /tools/CASE/find/ok?a%26b%3Dc=true&host=admin.example&method=DELETE&path=%2Fadmin",
			},
			{
				name: "the same in a body", tool: "add", args: map[string]any{"path": "/admin", "host": "admin.example", "method": "DELETE", "headers": map[string]any{"x-admin": "1"}},
				line: "POST /tools/CASE/add/ok", body: `{"headers":{"x-admin":"1"},"host":"admin.example","method":"DELETE","path":"/admin"}`,
			},
			{name: "a backslash in a segment", tool: "find", segment: `\..\admin`},
			{name: "a line in a segment", tool: "find", segment: "\r\nX-Admin: 1"},
			{name: "a zero byte in a segment", tool: "find", segment: "\x00"},
			{name: "a list as a segment", tool: "find", args: map[string]any{"case": []any{"a", "b"}}},
			{name: "another type than the schema has", tool: "find", args: map[string]any{"limit": "10"}},
			{name: "less than the schema allows", tool: "add", args: map[string]any{"quantity": 0}},
			{name: "an object as a parameter", tool: "find", args: map[string]any{"filter": map[string]any{"a": 1}}},
		} {
			id := g.origin.newCase()
			args := map[string]any{"case": id + tc.segment}
			maps.Copy(args, tc.args)
			r := g.call(ctx, t, c, tc.tool, args)
			got := g.origin.requests(id + tc.segment)
			if tc.line == "" {
				if !r.IsError || strings.Contains(r.Text(), "HTTP ") || len(got) != 0 {
					t.Errorf("%s: %q (error: %t) and %d requests, want an error of the arguments and none", tc.name, r.Text(), r.IsError, len(got))
				}
				continue
			}
			if r.IsError || len(got) != 1 {
				t.Errorf("%s: %q (error: %t) and %d requests, want a result of one", tc.name, r.Text(), r.IsError, len(got))
				continue
			}
			if line := got[0].Method + " " + got[0].RequestURI; line != strings.ReplaceAll(tc.line, "CASE", id) || string(got[0].Body) != tc.body || got[0].Header.Get("X-Forwarded-Host") != toolHost {
				t.Errorf("%s: the origin got %s %q for %s, want %s %q for %s", tc.name, line, got[0].Body, got[0].Header.Get("X-Forwarded-Host"), tc.line, tc.body, toolHost)
			}
		}
		// Segments that are no segment of a path, or no argument at all.
		for _, segment := range []any{"", ".", "..", nil} {
			if r := g.call(ctx, t, c, "find", map[string]any{"case": segment}); !r.IsError || strings.Contains(r.Text(), "HTTP ") {
				t.Errorf("the segment %v: %q (error: %t), want an error of the arguments", segment, r.Text(), r.IsError)
			}
		}
		// The path is that of a Route which is no tool: the client may call it,
		// the tool may not.
		wantRefusedCall(t, g.call(ctx, t, c, "find", map[string]any{"case": "export"}), http.StatusNotFound, "RZ-RT-001")
		if got := g.origin.requests(""); len(got) != 0 {
			t.Errorf("the tool reached another Route: %s", got[0].RequestURI)
		}
		id := g.origin.newCase()
		wantOK(t, g.do(t, p, request{Target: "/tools/export/find/ok", Host: toolHost, Header: withCase(id)}))
	})
}

// caseToolRefusals has the Route of a tool refuse the caller, or answer more than
// a result may hold. The client gets the answer as an error result, with the code
// that a request of its own would get, and the origin gets nothing it would not.
func caseToolRefusals(t *testing.T, g *gateway) {
	mint := func(claims map[string]any) string { return "Bearer " + token(t, g.top, g.creds.idp, claims) }
	eachProto(t, protos(), func(t *testing.T, p proto) {
		for _, tc := range []struct {
			name, tool string
			header     [2]string
			args       map[string]any
			status     int
			code       string
			// legs is how many requests the origin gets.
			legs int
		}{
			{name: "a Policy denies", tool: "denied", status: http.StatusForbidden, code: "RZ-AUTH-010"},
			{name: "no key for the target", tool: "keyed", status: http.StatusUnauthorized, code: "RZ-AUTH-001"},
			{name: "another key for the target", tool: "keyed", header: [2]string{"X-Tool-Key", "another"}, status: http.StatusUnauthorized, code: "RZ-AUTH-002"},
			{name: "no token for the target", tool: "owned", status: http.StatusUnauthorized, code: "RZ-AUTH-001"},
			{name: "a token for another service", tool: "owned", header: [2]string{"Authorization", mint(map[string]any{"sub": "alice", "aud": "billing"})}, status: http.StatusUnauthorized, code: "RZ-AUTH-003"},
			{name: "a request target over the limit", tool: "find", args: map[string]any{"q": strings.Repeat("a", 17<<10)}, status: http.StatusRequestHeaderFieldsTooLarge, code: "RZ-RT-002"},
			{name: "an answer over the limit", tool: "big", args: map[string]any{"size": toolBodyLimit + 1}, status: http.StatusBadGateway, code: "RZ-UP-010", legs: 1},
		} {
			ctx := guard(t, exchangeGuard)
			header := g.caller()
			if tc.header[0] != "" {
				header.Set(tc.header[0], tc.header[1])
			}
			id := g.origin.newCase()
			args := map[string]any{"case": id}
			maps.Copy(args, tc.args)
			t.Run(tc.name, func(t *testing.T) {
				wantRefusedCall(t, g.call(ctx, t, g.tools(ctx, t, p, mcpclient.Stateless, header), tc.tool, args), tc.status, tc.code)
				if got := g.origin.requests(id); len(got) != tc.legs {
					t.Errorf("the origin got %d requests, want %d", len(got), tc.legs)
				}
			})
		}
	})
	ctx := guard(t, exchangeGuard)
	c := g.tools(ctx, t, h2TLS, mcpclient.Stateless, g.caller())
	if r := g.call(ctx, t, c, "big", map[string]any{"case": g.origin.newCase(), "size": toolBodyLimit}); r.IsError || len(r.Text()) != toolBodyLimit {
		t.Errorf("an answer of the limit has %d bytes (error: %t), want %d", len(r.Text()), r.IsError, toolBodyLimit)
	}
	// The rate limit counts a call as it counts a request of the caller's own, and
	// the model reads how long to wait, as the caller does.
	if r := g.call(ctx, t, c, "once", map[string]any{"case": g.origin.newCase()}); r.IsError {
		t.Errorf("the first call in the hour = %q, want a result", r.Text())
	}
	after := wantRefusedCall(t, g.call(ctx, t, c, "once", map[string]any{"case": g.origin.newCase()}), http.StatusTooManyRequests, "RZ-RL-001")
	own := g.do(t, h2TLS, request{Target: "/tools/direct/once/ok", Host: toolHost})
	wantProblem(t, own, http.StatusTooManyRequests, "RZ-RL-001")
	called, err := strconv.Atoi(after)
	direct, directErr := strconv.Atoi(own.Header.Get("Retry-After"))
	if err != nil || directErr != nil || direct < 1 || called < direct || called > int(time.Hour/time.Second) {
		t.Errorf("Retry-After of the call = %q and of the request behind it %q, want the seconds to the end of the hour", after, own.Header.Get("Retry-After"))
	}
	// An Upstream says it too, for a 503 and in either form.
	for _, after := range []string{"120", "Fri, 31 Dec 1999 23:59:59 GMT"} {
		id := g.origin.newCase()
		g.origin.answers(id, given{status: http.StatusServiceUnavailable, header: http.Header{"Retry-After": {after}, "Content-Type": {"text/plain"}}, body: "closed"})
		if r := g.call(ctx, t, c, "find", map[string]any{"case": id}); !r.IsError || r.Text() != "HTTP 503 Service Unavailable\nRetry-After: "+after+"\n\nclosed" {
			t.Errorf("a 503 with Retry-After %q = %q (error: %t), want its time in the text", after, r.Text(), r.IsError)
		}
	}
}

// caseListedTools puts an allow list of the tool find before the server, as
// before a server behind the Node. The two readers of the body are in one
// process, and they too must read the same.
func caseListedTools(t *testing.T, g *gateway) {
	const before = `{"jsonrpc":"2.0","id":1,"method":"tools/call","params":`
	for _, tc := range []struct {
		name, media, body string
		status            int
		// code is that of a problem document, "" for an answer of the server.
		code string
		// rpc is the code of the server's error, 0 for a result.
		rpc int
	}{
		{name: "the allowed tool", body: before + `{"name":"find","arguments":{"case":"listed"}}}`, status: http.StatusOK},
		{name: "its name with an escape", body: before + `{"n\u0061me":"f\u0069nd","arguments":{"case":"listed"}}}`, status: http.StatusOK},
		{name: "the list of the tools", body: `{"jsonrpc":"2.0","id":1,"method":"tools/list"}`, status: http.StatusOK},
		{name: "another tool", body: before + `{"name":"add","arguments":{"case":"unlisted"}}}`, status: http.StatusForbidden, code: "RZ-AUTH-010"},
		{name: "another tool with an escape", body: before + `{"name":"\u0061dd","arguments":{"case":"unlisted"}}}`, status: http.StatusForbidden, code: "RZ-AUTH-010"},
		{name: "no name", body: before + `{"arguments":{"case":"unlisted"}}}`, status: http.StatusForbidden, code: "RZ-AUTH-015"},
		{name: "a repeated name", body: before + `{"name":"find","name":"add","arguments":{"case":"unlisted"}}}`, status: http.StatusBadRequest, code: "RZ-RT-028"},
		{name: "a body cut short", body: before + `{"name":"add","arguments":{"case":"unlisted"}}`, status: http.StatusBadRequest, code: "RZ-RT-028"},
		{name: "a batch", body: "[" + before + `{"name":"add","arguments":{"case":"unlisted"}}}]`, status: http.StatusForbidden, code: "RZ-AUTH-015"},
		{name: "another media type", media: "text/plain", body: before + `{"name":"add","arguments":{"case":"unlisted"}}}`, status: http.StatusForbidden, code: "RZ-AUTH-015"},
		{name: "a method in another case beside it", body: `{"jsonrpc":"2.0","id":1,"method":"tools/list","METHOD":"tools/call","params":{"name":"add","arguments":{"case":"unlisted"}}}`, status: http.StatusBadRequest, rpc: -32600},
		{name: "a name in another case beside it", body: before + `{"name":"find","Name":"add","arguments":{"case":"unlisted"}}}`, status: http.StatusBadRequest, rpc: -32600},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if tc.media == "" {
				tc.media = "application/json"
			}
			for _, p := range servedProtos() {
				r := g.do(t, p, request{
					Method: http.MethodPost, Target: "/mcp-listed", Body: []byte(tc.body),
					Header: [][2]string{{"Content-Type", tc.media}, {"MCP-Protocol-Version", mcpclient.November}, {"X-Api-Key", g.creds.apiKey}},
				})
				if tc.code != "" {
					wantProblem(t, r, tc.status, tc.code)
					continue
				}
				var e rpcError
				if err := json.Unmarshal(r.Body, &e); err != nil || r.Status != tc.status || e.Error.Code != tc.rpc {
					t.Errorf("over %v: %v, %v, want %d with JSON-RPC error %d", p, r, err, tc.status, tc.rpc)
				}
			}
		})
	}
	if got := len(g.origin.requests("listed")); got != 2*len(servedProtos()) {
		t.Errorf("the origin got %d calls of the allowed tool, want %d", got, 2*len(servedProtos()))
	}
	if got := g.origin.requests("unlisted"); len(got) != 0 {
		t.Errorf("the origin got %d calls of another tool", len(got))
	}
}

// caseToolClientLeaves has a client go while the origin works on its call: the
// request to the origin ends with that of the client.
func caseToolClientLeaves(t *testing.T, g *gateway) {
	eachProto(t, protos(), func(t *testing.T, p proto) {
		ctx := guard(t, exchangeGuard)
		c := g.tools(ctx, t, p, mcpclient.Stateless, g.caller())
		id := g.origin.newCase()
		stays, leave := context.WithCancel(ctx)
		defer leave()
		left := make(chan error, 1)
		go func() {
			_, err := c.Call(stays, "hold", map[string]any{"case": id})
			left <- err
		}()
		if err := g.origin.waitHeld(ctx, id, 1); err != nil {
			t.Fatal(err)
		}
		leave()
		if err := <-left; !errors.Is(err, context.Canceled) {
			t.Errorf("the call ends with %v, want the client's own end", err)
		}
		if err := g.origin.waitHeld(ctx, id, 0); err != nil {
			t.Errorf("the client left: %v", err)
		}
	})
}

// caseToolTimeout lets the timeout of the target Route pass, which the client
// learns in the result.
func caseToolTimeout(t *testing.T, g *gateway) {
	needsTestClock(t)
	eachProto(t, protos(), func(t *testing.T, p proto) {
		ctx := guard(t, exchangeGuard)
		c := g.tools(ctx, t, p, mcpclient.Stateless, g.caller())
		id := g.origin.newCase()
		type outcome struct {
			r   *mcpclient.CallResult
			err error
		}
		done := make(chan outcome, 1)
		go func() {
			r, err := c.Call(ctx, "hold", map[string]any{"case": id})
			done <- outcome{r, err}
		}()
		if err := g.origin.waitHeld(ctx, id, 1); err != nil {
			t.Fatal(err)
		}
		if err := g.top.Advance(ctx, holdTimeout); err != nil {
			t.Fatal(err)
		}
		o := <-done
		if o.err != nil {
			t.Fatal(o.err)
		}
		wantRefusedCall(t, o.r, http.StatusGatewayTimeout, "RZ-UP-003")
	})
}

// caseToolRevision gives the Node a Bundle without some of the tools while a
// call of one of them is under way. That call ends on its own Revision; what
// follows sees the new list, and nothing else of a tool that stayed.
func caseToolRevision(t *testing.T, g *gateway) {
	ctx := guard(t, exchangeGuard)
	c := g.mcp(t, h2TLS, "", "/mcp", mcpclient.November, g.caller())
	before, err := c.Connect(ctx)
	if err != nil {
		t.Fatal(err)
	}
	old, err := c.Tools(ctx)
	if err != nil {
		t.Fatal(err)
	}
	id := g.origin.newCase()
	done := make(chan string, 1)
	go func() {
		r, err := c.Call(ctx, "hold", map[string]any{"case": id})
		if err != nil {
			done <- err.Error()
			return
		}
		done <- r.Text()
	}()
	if err := g.origin.waitHeld(ctx, id, 1); err != nil {
		t.Fatal(err)
	}
	g.reload(t, toolsBundle(g.origin, g.creds, "add", "hold"))
	g.origin.releaseCase(id)
	if got := <-done; got != "released" {
		t.Errorf("the call of the Revision before = %q, want the origin's answer", got)
	}
	tools, err := c.Tools(ctx)
	if err != nil {
		t.Fatal(err)
	}
	want := slices.DeleteFunc(slices.Clone(old), func(tl mcpclient.Tool) bool { return tl.Name == "add" || tl.Name == "hold" })
	if !reflect.DeepEqual(tools, want) || len(tools) != len(old)-2 {
		t.Errorf("tools/list = %+v, want the list before without add and hold", tools)
	}
	var e *mcpclient.RPCError
	if _, err := c.Call(ctx, "add", map[string]any{"case": g.origin.newCase()}); !errors.As(err, &e) || e.Code != -32602 {
		t.Errorf("a call of a tool that is gone = %v, want JSON-RPC error -32602", err)
	}
	after, err := g.mcp(t, h2TLS, "", "/mcp", mcpclient.November, g.caller()).Connect(ctx)
	if err != nil || after.Version == before.Version || after.Version != topology.DisplayRevision(g.node.TestDigest()) {
		t.Errorf("the server is %+v, %v, want Revision %s", after, err, topology.DisplayRevision(g.node.TestDigest()))
	}
}

// TestMCPServerExample runs the example Bundle of an MCP Server
// (examples/mcp-server-bundle) with the orders service behind it.
func TestMCPServerExample(t *testing.T) {
	t.Parallel()
	node.NeedServed(t, agentTraffic())
	t.Logf("rule: %s", mcpServerDoc)
	top := newTopology(t)
	idp, err := top.StartIDP(mockidp.Config{})
	if err != nil {
		t.Fatal(err)
	}
	orders := startPeer(t, func(w http.ResponseWriter, r *http.Request, _ []byte) {
		w.Header().Set("Content-Type", "application/json")
		if r.Method == http.MethodPost {
			w.WriteHeader(http.StatusCreated)
			_, _ = io.WriteString(w, `{"id":"o-2","status":"new"}`)
			return
		}
		_, _ = io.WriteString(w, `{"id":"`+path.Base(r.URL.Path)+`","status":"shipped"}`) //nolint:gosec // G705: an origin that no browser asks.
	})
	const metadata = `{"resource":"https://api.shop.example/mcp","authorization_servers":["https://auth.shop.example"]}`
	files := startPeer(t, func(w http.ResponseWriter, _ *http.Request, _ []byte) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, metadata)
	})
	g := startExample(t, top, exampleBundle(t, "mcp-server-bundle",
		"orders.shop.svc:8080", orders.addr, "static.shop.svc:8080", files.addr,
		"jwksUrl: https://auth.shop.example/.well-known/jwks.json", "jwksUrl: "+idp.JWKSURL(),
		"issuer: https://auth.shop.example", "issuer: "+idp.Issuer(),
	))
	const host, audience = "api.shop.example", "https://api.shop.example/mcp"
	caller := func(claims map[string]any) http.Header {
		return http.Header{"Authorization": {"Bearer " + token(t, top, idp, claims)}}
	}
	buyer := caller(map[string]any{"sub": "agent-7", "aud": audience, "scope": "orders:read orders:write"})
	reader := caller(map[string]any{"sub": "agent-8", "aud": audience, "scope": "orders:read"})
	eachProto(t, tlsProtos(), func(t *testing.T, p proto) {
		// What a client without a token has to know to get one.
		r := g.do(t, p, request{Method: http.MethodPost, Target: "/mcp", Host: host, Header: [][2]string{{"Content-Type", "application/json"}}, Body: []byte("{}")})
		wantProblem(t, r, http.StatusUnauthorized, "RZ-AUTH-001")
		challenge := `Bearer realm="ruralz", resource_metadata="https://api.shop.example/.well-known/oauth-protected-resource/mcp", scope="orders:read orders:write"`
		if v := r.Header.Values("WWW-Authenticate"); !slices.Equal(v, []string{challenge}) {
			t.Errorf("the challenge is %q, want %q", v, challenge)
		}
		if r := g.do(t, p, request{Target: "/.well-known/oauth-protected-resource/mcp", Host: host}); r.Status != http.StatusOK || string(r.Body) != metadata {
			t.Errorf("the metadata of the server = %v, want the document of the file server", r)
		}
		for _, version := range mcpVersions() {
			t.Run(version, func(t *testing.T) {
				ctx := guard(t, exchangeGuard)
				c := g.mcp(t, p, host, "/mcp", version, buyer)
				s, err := c.Connect(ctx)
				if err != nil || s.Name != "shop" || s.Instructions != "Read an order before you answer a question about it." {
					t.Fatalf("Connect = %+v, %v, want the server shop", s, err)
				}
				tools, err := c.Tools(ctx)
				if err != nil {
					t.Fatal(err)
				}
				schemas := map[string]string{}
				for _, tl := range tools {
					schemas[tl.Name] = string(tl.InputSchema)
				}
				// The first is that of the path, the second that of the body.
				if want := map[string]string{
					"get_order":    `{"properties":{"orderId":{"type":"string"}},"required":["orderId"],"type":"object"}`,
					"create_order": `{"additionalProperties":false,"properties":{"quantity":{"maximum":100,"minimum":1,"type":"integer"},"sku":{"description":"Article number","type":"string"}},"required":["sku","quantity"],"type":"object"}`,
				}; !maps.Equal(schemas, want) {
					t.Errorf("the input schemas are %q, want %q", schemas, want)
				}
				r, err := c.Call(ctx, "get_order", map[string]any{"orderId": "o-1"})
				if err != nil || r.IsError || string(r.Structured) != `{"id":"o-1","status":"shipped"}` || r.Text() != string(r.Structured) {
					t.Errorf("get_order = %+v, %v, want the order o-1", r, err)
				}
				read := orders.last(t)
				r, err = c.Call(ctx, "create_order", map[string]any{"sku": "A-1", "quantity": 2})
				if err != nil || r.IsError || r.Text() != `{"id":"o-2","status":"new"}` {
					t.Errorf("create_order = %+v, %v, want the order o-2", r, err)
				}
				placed := orders.last(t)
				if read.Method+" "+read.RequestURI != "GET /v1/orders/o-1" || placed.Method+" "+placed.RequestURI != "POST /v1/orders" || string(placed.Body) != `{"quantity":2,"sku":"A-1"}` {
					t.Errorf("the service got %s %s and %s %s %q", read.Method, read.RequestURI, placed.Method, placed.RequestURI, placed.Body)
				}
				for _, s := range []seen{read, placed} {
					if v := s.Header["X-Caller"]; !slices.Equal(v, []string{"agent-7"}) || s.Header["Authorization"] != nil {
						t.Errorf("the service got X-Caller %q and %d lines of Authorization, want agent-7 and none", v, len(s.Header["Authorization"]))
					}
				}

				r, err = c.Call(ctx, "create_order", map[string]any{"sku": "A-1", "quantity": 101})
				if err != nil || !r.IsError || !strings.Contains(r.Text(), "/properties/quantity/maximum") {
					t.Errorf("a quantity over the schema's = %+v, %v, want an error that names the keyword", r, err)
				}
				other := g.mcp(t, p, host, "/mcp", version, reader)
				if _, err := other.Connect(ctx); err != nil {
					t.Fatal(err)
				}
				if r, err = other.Call(ctx, "get_order", map[string]any{"orderId": "o-3"}); err != nil || r.IsError || orders.last(t).Header.Get("X-Caller") != "agent-8" {
					t.Errorf("get_order of a reader = %+v, %v, want the order in the name of agent-8", r, err)
				}
				if r, err = other.Call(ctx, "create_order", map[string]any{"sku": "A-1", "quantity": 2}); err != nil {
					t.Fatal(err)
				}
				wantRefusedCall(t, r, http.StatusForbidden, "RZ-AUTH-010")
				for code, h := range map[string]http.Header{"RZ-AUTH-001": nil, "RZ-AUTH-003": caller(map[string]any{"sub": "agent-7", "aud": "https://billing.shop.example"})} {
					if _, err := g.mcp(t, p, host, "/mcp", version, h).Connect(ctx); !refusedWith(err, http.StatusUnauthorized, code) {
						t.Errorf("a client that the Route does not know = %v, want 401 with %s", err, code)
					}
				}
				if got := orders.take(); len(got) != 0 {
					t.Errorf("the service got %d requests of refused calls", len(got))
				}
			})
		}
	})
}
