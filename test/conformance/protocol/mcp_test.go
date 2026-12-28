// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

//go:build integration

package protocol

import (
	"bytes"
	"compress/gzip"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"

	"github.com/ravindu-rev/ruralz/internal/testkit/mcpclient"
)

// toolServer is an MCP server behind the Node. It reads JSON as encoding/json
// does, which takes a member in any case and the last of a repeated one, stops
// behind the first value, and takes a batch and any Content-Type, as some server
// does each. So it stands for the second reader of every message, which an allow
// list must never let run another tool than the Node read.
type toolServer struct {
	*agentPeer
	name string

	mu  sync.Mutex
	ran []string
	// sessions are those it opened, until each ends.
	sessions map[string]bool
	opened   int
}

// toolMessage is a message as a toolServer reads it.
type toolMessage struct {
	ID     json.RawMessage
	Method string
	Params struct {
		Name            string
		Arguments       map[string]any
		ProtocolVersion string
	}
}

// startToolServer starts a toolServer, whose sessions begin with name.
func startToolServer(t testing.TB, name string) *toolServer {
	t.Helper()
	s := &toolServer{name: name, sessions: map[string]bool{}}
	s.agentPeer = startPeer(t, s.answer)
	return s
}

// tools returns the tools the server ran since the last call.
func (s *toolServer) tools() []string {
	s.mu.Lock()
	defer s.mu.Unlock()
	out := s.ran
	s.ran = nil
	return out
}

// answer answers one request.
func (s *toolServer) answer(w http.ResponseWriter, r *http.Request, body []byte) {
	session := r.Header.Get("Mcp-Session-Id")
	s.mu.Lock()
	gone := session != "" && !s.sessions[session]
	if r.Method == http.MethodDelete {
		delete(s.sessions, session)
	}
	s.mu.Unlock()
	switch {
	case gone:
		http.Error(w, "no such session", http.StatusNotFound)
		return
	case r.Method == http.MethodDelete:
		w.WriteHeader(http.StatusNoContent)
		return
	case r.Method == http.MethodGet && r.Header.Get("Accept") == eventStreamType:
		// The stream goes on behind the event the client got last.
		last, _ := strconv.Atoi(r.Header.Get("Last-Event-ID"))
		w.Header().Set("Content-Type", eventStreamType)
		writeEvent(w, strconv.Itoa(last+1), `{"jsonrpc":"2.0","method":"notifications/tools/list_changed"}`)
		<-r.Context().Done()
		return
	}
	if r.Header.Get("Content-Encoding") == "gzip" {
		if zr, err := gzip.NewReader(bytes.NewReader(body)); err == nil {
			body, _ = io.ReadAll(io.LimitReader(zr, 1<<20))
		}
	}
	var batch []toolMessage
	if json.Unmarshal(body, &batch) != nil {
		batch = make([]toolMessage, 1)
		_ = json.NewDecoder(bytes.NewReader(body)).Decode(&batch[0])
	}
	for _, m := range batch {
		s.message(w, r, &m)
	}
}

// message answers one message.
func (s *toolServer) message(w http.ResponseWriter, r *http.Request, m *toolMessage) {
	result := map[string]any{}
	if r.Header.Get("Mcp-Protocol-Version") == mcpclient.Stateless {
		result["resultType"] = "complete"
		result["_meta"] = map[string]any{mcpclient.MetaServerInfo: map[string]any{"name": s.name, "version": "1"}}
	}
	object := map[string]any{"type": "object", "properties": map[string]any{"orderId": map[string]any{"type": "string", "x-mcp-header": "Order"}}}
	switch m.Method {
	case "server/discover":
		result["supportedVersions"], result["capabilities"] = []string{mcpclient.Stateless}, map[string]any{"tools": map[string]any{}}
	case "initialize":
		result["protocolVersion"], result["capabilities"] = m.Params.ProtocolVersion, map[string]any{}
		result["serverInfo"] = map[string]any{"name": s.name, "version": "1"}
		s.mu.Lock()
		s.opened++
		session := s.name + "." + strconv.Itoa(s.opened)
		s.sessions[session] = true
		s.mu.Unlock()
		w.Header().Set("Mcp-Session-Id", session)
	case "tools/list":
		tools := make([]any, 0, 3)
		for _, name := range []string{"get_order", "delete_order", "search_catalog"} {
			tools = append(tools, map[string]any{"name": name, "description": name, "inputSchema": object})
		}
		result["tools"] = tools
	case "tools/call":
		s.mu.Lock()
		s.ran = append(s.ran, m.Params.Name)
		s.mu.Unlock()
		result["content"] = []any{map[string]any{"type": "text", "text": m.Params.Name + " ran on " + s.name}}
	}
	if m.ID == nil {
		w.WriteHeader(http.StatusAccepted)
		return
	}
	text, _ := json.Marshal(map[string]any{"jsonrpc": "2.0", "id": m.ID, "result": result})
	if m.Params.Arguments["stream"] == true {
		w.Header().Set("Content-Type", eventStreamType)
		writeEvent(w, "", `{"jsonrpc":"2.0","method":"notifications/progress","params":{"progress":1}}`)
		writeEvent(w, "", string(text))
		return
	}
	w.Header().Set("Content-Type", "application/json")
	_, _ = w.Write(text)
}

// startStreamServer starts an MCP server of 2024-11-05, whose answers come on
// the stream that a client opens first.
func startStreamServer(t testing.TB) *agentPeer {
	t.Helper()
	var (
		mu sync.Mutex
		// streams holds the answers of each open stream by the number that its
		// client posts to.
		streams = map[string]chan string{}
	)
	return startPeer(t, func(w http.ResponseWriter, r *http.Request, body []byte) {
		if r.Method == http.MethodPost {
			var m toolMessage
			_ = json.Unmarshal(body, &m)
			mu.Lock()
			answers, ok := streams[r.URL.Query().Get("sessionId")]
			mu.Unlock()
			if !ok {
				http.Error(w, "no such session", http.StatusNotFound)
				return
			}
			w.WriteHeader(http.StatusAccepted)
			answers <- `{"jsonrpc":"2.0","id":` + string(m.ID) + `,"result":{"content":[{"type":"text","text":"` + m.Params.Name + `"}]}}`
			return
		}
		answers := make(chan string, 1)
		mu.Lock()
		id := strconv.Itoa(len(streams) + 1)
		streams[id] = answers
		mu.Unlock()
		w.Header().Set("Content-Type", eventStreamType)
		_, _ = io.WriteString(w, "event: endpoint\n")
		writeEvent(w, "", "/messages?sessionId="+id)
		for {
			select {
			case a := <-answers:
				_, _ = io.WriteString(w, "event: message\n")
				writeEvent(w, "", a)
			case <-r.Context().Done():
				return
			}
		}
	})
}

// streamServerRoutes are the Routes before the server of 2024-11-05 at addr,
// beside those of the example Bundle, whose allow list they use.
func streamServerRoutes(addr string) string {
	return `---
apiVersion: ruralz/v1alpha1
kind: Upstream
metadata: {name: stream-mcp}
spec:
  protocol: http
  endpoints: [{address: "` + addr + `"}]
---
apiVersion: ruralz/v1alpha1
kind: Route
metadata: {name: stream-mcp-events}
spec:
  match:
    hosts: ["stream.mcp.shop.example"]
    path: {exact: /sse}
    methods: [GET]
  upstreams: [{name: stream-mcp}]
  timeout: 1h
---
apiVersion: ruralz/v1alpha1
kind: Route
metadata: {name: stream-mcp}
spec:
  match:
    hosts: ["stream.mcp.shop.example"]
    path: {exact: /messages}
    methods: [POST]
  policies: [{name: mcp-tool-allowlist}]
  upstreams: [{name: stream-mcp}]
`
}

// mcpGateway is a Node on the example Bundle of the MCP gateway with the servers
// behind it.
type mcpGateway struct {
	*gateway
	// key is the API key of the Consumer support-agent.
	key     string
	orders  *toolServer
	catalog [2]*toolServer
	// stream is the server of 2024-11-05.
	stream *agentPeer
}

// Hosts of the servers of the example Bundle, and of the server beside them.
const (
	ordersHost  = "orders.mcp.shop.example"
	catalogHost = "catalog.mcp.shop.example"
	streamHost  = "stream.mcp.shop.example"
)

// TestMCPGateway runs the example Bundle of the MCP gateway
// (examples/mcp-gateway-bundle) with MCP servers of each kind behind it.
func TestMCPGateway(t *testing.T) {
	t.Parallel()
	node.NeedServed(t, agentTraffic())
	t.Logf("rule: %s", stanceDoc)
	top := newTopology(t)
	g := &mcpGateway{
		key: top.Canary(), orders: startToolServer(t, "orders"),
		catalog: [2]*toolServer{startToolServer(t, "catalog-0"), startToolServer(t, "catalog-1")}, stream: startStreamServer(t),
	}
	g.gateway = startExample(t, top, append(exampleBundle(t, "mcp-gateway-bundle",
		"orders-mcp.shop.svc:8080", g.orders.addr,
		"catalog-mcp-0.shop.svc:8080", g.catalog[0].addr,
		"catalog-mcp-1.shop.svc:8080", g.catalog[1].addr,
		"sha256:60f58c931dc4812777dc8c65272e136023183e3bb4debdeb1accb9537c774a5d", apiKeyHash(g.key),
	), streamServerRoutes(g.stream.addr)...))
	t.Run("a server without sessions", func(t *testing.T) { caseStatelessServer(t, g) })
	t.Run("the allow list and the server read one message", func(t *testing.T) { caseToolAllowList(t, g) })
	t.Run("a server with sessions", func(t *testing.T) { caseSessionServer(t, g) })
	t.Run("a server that answers on a stream", func(t *testing.T) { caseStreamServer(t, g) })
	t.Run("no request without a key", func(t *testing.T) { caseKeylessAgent(t, g) })
}

// keyHeader is the header section that names the Consumer of the example.
func (g *mcpGateway) keyHeader() http.Header { return http.Header{"X-Api-Key": {g.key}} }

// caseStatelessServer has a client of 2026-07-28 talk to a server through the
// Node, which forwards what it does not know of MCP as it is.
func caseStatelessServer(t *testing.T, g *mcpGateway) {
	eachProto(t, tlsProtos(), func(t *testing.T, p proto) {
		ctx := guard(t, exchangeGuard)
		c := g.mcp(t, p, ordersHost, "/mcp", mcpclient.Stateless, g.keyHeader())
		if s, err := c.Connect(ctx); err != nil || s.Name != "orders" {
			t.Fatalf("Connect = %+v, %v, want the server orders", s, err)
		}
		if tools, err := c.Tools(ctx); err != nil || len(tools) != 3 {
			t.Fatalf("Tools = %+v, %v, want the three of the server", tools, err)
		}
		if r, err := c.Call(ctx, "get_order", map[string]any{"orderId": "o-1"}); err != nil || r.Text() != "get_order ran on orders" {
			t.Fatalf("Call = %+v, %v, want the server's result", r, err)
		}
		got := g.orders.last(t)
		for name, want := range map[string]string{
			"Mcp-Protocol-Version": mcpclient.Stateless, "Mcp-Method": "tools/call", "Mcp-Name": "get_order", "Mcp-Param-Order": "o-1",
			"Accept": "application/json, text/event-stream", "Content-Type": "application/json",
		} {
			if v := got.Header[name]; len(v) != 1 || v[0] != want {
				t.Errorf("the server got %s %q, want %q", name, v, want)
			}
		}
		if v, ok := got.Header["X-Api-Key"]; ok {
			t.Errorf("the server got the agent's key: %d lines", len(v))
		}
		a, err := c.Request(ctx, "tools/call", map[string]any{"name": "get_order", "arguments": map[string]any{"stream": true}})
		if err != nil || !a.Events || len(a.Before) != 1 || a.Before[0].Method != "notifications/progress" {
			t.Errorf("a call answered by an event stream = %+v, %v, want one notifications/progress before the result", a, err)
		}
		_, err = c.Call(ctx, "delete_order", map[string]any{"orderId": "o-1"})
		var refused *mcpclient.StatusError
		if !errors.As(err, &refused) || refused.Status != http.StatusForbidden || !bytes.Contains(refused.Body, []byte("RZ-AUTH-010")) {
			t.Errorf("a call of a tool that is not allowed = %v, want 403 with RZ-AUTH-010", err)
		}
		if ran := g.orders.tools(); !slices.Equal(ran, []string{"get_order", "get_order"}) {
			t.Errorf("the server ran %q, want get_order twice", ran)
		}
	})
}

// gzipped returns b in the gzip coding.
func gzipped(t testing.TB, b string) string {
	t.Helper()
	var out bytes.Buffer
	zw := gzip.NewWriter(&out)
	if _, err := zw.Write([]byte(b)); err != nil {
		t.Fatal(err)
	}
	if err := zw.Close(); err != nil {
		t.Fatal(err)
	}
	return out.String()
}

// caseToolAllowList sends the bodies that two readers could read differently to
// the Route with the allow list of get_order. Whatever the server would make of
// one, it runs no other tool: the Node refuses the body, or both read the same.
func caseToolAllowList(t *testing.T, g *mcpGateway) {
	const (
		before  = `{"jsonrpc":"2.0","id":1,"method":"tools/call","params":`
		allowed = before + `{"name":"get_order","arguments":{}}}`
		denied  = before + `{"name":"delete_order","arguments":{}}}`

		notAllowed, undecided, notStrict = "RZ-AUTH-010", "RZ-AUTH-015", "RZ-RT-028"
	)
	g.orders.take()
	for _, tc := range []struct {
		name   string
		method string
		// header replaces the Content-Type application/json.
		header [][2]string
		body   string
		// code refuses the request, "" for one that the server gets as it is
		// and runs get_order for.
		code string
	}{
		{name: "the allowed tool", body: allowed},
		{name: "its name with an escape", body: before + `{"name":"get_\u006frder"}}`},
		{name: "its member name with an escape", body: before + `{"n\u0061me":"get_order"}}`},
		{name: "white space around it", body: " \r\n\t" + allowed + "\n"},
		{name: "a parameter of its media type", header: [][2]string{{"Content-Type", "Application/JSON; charset=utf-8"}}, body: allowed},
		{name: "another tool in the headers", header: [][2]string{{"Content-Type", "application/json"}, {"Mcp-Method", "tools/list"}, {"Mcp-Name", "delete_order"}}, body: allowed},

		{name: "another tool", body: denied, code: notAllowed},
		{name: "another tool behind an allowed one in the headers", header: [][2]string{{"Content-Type", "application/json"}, {"Mcp-Method", "tools/call"}, {"Mcp-Name", "get_order"}}, body: denied, code: notAllowed},
		{name: "another name with an escape", body: before + `{"name":"delete_\u006frder"}}`, code: notAllowed},
		{name: "the name in another case", body: before + `{"name":"GET_ORDER"}}`, code: notAllowed},
		{name: "the name with a space", body: before + `{"name":"get_order "}}`, code: notAllowed},
		{name: "a list of names", body: before + `{"name":["get_order","delete_order"]}}`, code: notAllowed},
		{name: "no name", body: before + `{"arguments":{}}}`, code: undecided},
		{name: "params that are a list", body: before + `["get_order"]}`, code: notAllowed},
		{name: "params that list the members", body: before + `["name"]}`, code: undecided},

		{name: "a repeated name", body: before + `{"name":"get_order","name":"delete_order"}}`, code: notStrict},
		{name: "a repeated name, one with an escape", body: before + `{"name":"get_order","n\u0061me":"delete_order"}}`, code: notStrict},
		{name: "repeated params", body: before + `{"name":"get_order"},"params":{"name":"delete_order"}}`, code: notStrict},
		{name: "a repeated method", body: `{"jsonrpc":"2.0","id":1,"method":"tools/list","params":{"name":"delete_order"},"method":"tools/call"}`, code: notStrict},
		{name: "a name in another case beside it", body: before + `{"name":"get_order","Name":"delete_order"}}`, code: notAllowed},
		{name: "a name that folds to it", body: before + `{"name":"get_order","NAM\u0045":"delete_order"}}`, code: notAllowed},
		{name: "params in another case beside them", body: before + `{"name":"get_order"},"Params":{"name":"delete_order"}}`, code: notAllowed},
		{name: "params that Unicode folds to them", body: before + `{"name":"get_order"},"param` + "\u017f" + `":{"name":"delete_order"}}`, code: notAllowed},
		{name: "a method in another case beside it", body: `{"jsonrpc":"2.0","id":1,"method":"tools/list","params":{"name":"delete_order"},"METHOD":"tools/call"}`, code: notAllowed},

		{name: "a batch of the allowed tool", body: "[" + allowed + "]", code: notAllowed},
		{name: "a batch with another tool", body: "[" + allowed + "," + denied + "]", code: notAllowed},
		{name: "a batch of nothing", body: "[]", code: undecided},
		{name: "a list of the members", body: `["jsonrpc","id","method","params"]`, code: undecided},
		{name: "a second message behind it", body: allowed + denied, code: notStrict},
		{name: "a second message on the next line", body: allowed + "\n" + denied, code: notStrict},
		{name: "a body cut short in the name", body: before + `{"name":"delete_or`, code: notStrict},
		{name: "a body cut short behind the name", body: before + `{"name":"get_order"`, code: notStrict},
		{name: "a comma too many", body: before + `{"name":"get_order",}}`, code: notStrict},
		{name: "a comment", body: before + `{"name":"get_order"/*,"name":"delete_order"*/}}`, code: notStrict},
		{name: "names without quotes", body: `{jsonrpc:"2.0",id:1,method:"tools/call",params:{name:"delete_order"}}`, code: notStrict},
		{name: "a byte order mark", body: "\ufeff" + denied, code: notStrict},
		{name: "UTF-16", body: strings.ReplaceAll(denied, "", "\x00"), code: notStrict},
		{name: "a name that is not UTF-8", body: before + `{"name":"get_order` + "\xff" + `"}}`, code: notStrict},
		{name: "half of a surrogate pair", body: before + `{"name":"get_order\ud800"}}`, code: notStrict},
		{name: "arguments nested past 64 levels", body: before + `{"name":"get_order","arguments":` + strings.Repeat(`{"a":`, 70) + "1" + strings.Repeat("}", 70) + `}}`, code: notStrict},
		{name: "a gzip body", header: [][2]string{{"Content-Type", "application/json"}, {"Content-Encoding", "gzip"}}, body: gzipped(t, denied), code: notStrict},
		{name: "no body", code: undecided},
		{name: "null", body: "null", code: undecided},

		{name: "no media type", header: [][2]string{{"X-Other", "1"}}, body: denied, code: undecided},
		{name: "another media type", header: [][2]string{{"Content-Type", "text/plain"}}, body: denied, code: undecided},
		{name: "two media types", header: [][2]string{{"Content-Type", "text/plain"}, {"Content-Type", "application/json"}}, body: denied, code: notStrict},
		{name: "a list of media types", header: [][2]string{{"Content-Type", "text/plain, application/json"}}, body: denied, code: notStrict},

		{name: "a method the list does not have", body: `{"jsonrpc":"2.0","id":1,"method":"resources/read","params":{"uri":"file:///etc/passwd"}}`, code: notAllowed},
		{name: "a client response", body: `{"jsonrpc":"2.0","id":1,"result":{"action":"accept"}}`, code: notAllowed},
		{name: "no JSON-RPC method", body: `{"jsonrpc":"2.0","id":1}`, code: undecided},
		{name: "GET", method: http.MethodGet, header: [][2]string{{"Accept", eventStreamType}}, code: undecided},
		{name: "DELETE", method: http.MethodDelete, header: [][2]string{{"Mcp-Session-Id", "1"}}, code: undecided},
		{name: "GET with a message", method: http.MethodGet, body: denied, code: notAllowed},
	} {
		t.Run(tc.name, func(t *testing.T) {
			for _, p := range tlsProtos() {
				req := request{Method: tc.method, Target: "/mcp", Host: ordersHost, Header: tc.header}
				if req.Method == "" {
					req.Method = http.MethodPost
				}
				if req.Header == nil {
					req.Header = [][2]string{{"Content-Type", "application/json"}}
				}
				req.Header = append(slices.Clone(req.Header), [2]string{"X-Api-Key", g.key})
				if tc.body != "" || req.Method == http.MethodPost {
					req.Body = []byte(tc.body)
				}
				r := g.do(t, p, req)
				got, ran := g.orders.take(), g.orders.tools()
				if tc.code != "" {
					status := http.StatusForbidden
					if tc.code == notStrict {
						status = http.StatusBadRequest
					}
					wantProblem(t, r, status, tc.code)
					if len(got) != 0 {
						t.Errorf("over %v the server got %d requests and ran %q", p, len(got), ran)
					}
					continue
				}
				if r.Status != http.StatusOK || !slices.Equal(ran, []string{"get_order"}) {
					t.Fatalf("over %v: %v, and the server ran %q, want 200 and get_order", p, r, ran)
				}
				if string(got[0].Body) != tc.body {
					t.Errorf("over %v the server got %q, want the bytes of the client", p, got[0].Body)
				}
			}
		})
	}
}

// caseSessionServer has clients open sessions at one of two Endpoints. The
// Upstream's hashKey is the Consumer, so every message of its sessions reaches
// the Endpoint that opened them.
func caseSessionServer(t *testing.T, g *mcpGateway) {
	eachProto(t, tlsProtos(), func(t *testing.T, p proto) {
		ctx := guard(t, exchangeGuard)
		for _, s := range g.catalog {
			s.take()
		}
		var homes []string
		var c *mcpclient.Client
		for _, version := range []string{mcpclient.June, mcpclient.November} {
			c = g.mcp(t, p, catalogHost, "/mcp", version, g.keyHeader())
			if s, err := c.Connect(ctx); err != nil || s.Protocol != version {
				t.Fatalf("Connect = %+v, %v, want a session in %s", s, err, version)
			}
			home, _, _ := strings.Cut(c.Session(), ".")
			for range 3 {
				if err := c.Ping(ctx); err != nil {
					t.Fatal(err)
				}
			}
			if r, err := c.Call(ctx, "search_catalog", nil); err != nil || r.Text() != "search_catalog ran on "+home {
				t.Fatalf("Call = %+v, %v, want the result of %s", r, err, home)
			}
			homes = append(homes, home)
		}
		if homes[0] != homes[1] {
			t.Errorf("two sessions of one Consumer are on %q, want one Endpoint", homes)
		}
		stream, err := c.Listen(ctx, "41")
		if err != nil {
			t.Fatalf("the stream of the session: %v", err)
		}
		if e, err := stream.Next(); err != nil || e.ID != "42" || !strings.Contains(e.Data, "notifications/tools/list_changed") {
			t.Errorf("the stream has %+v, %v, want the event behind 41", e, err)
		}
		_ = stream.Close()

		if _, err := c.Call(ctx, "delete_order", nil); !refusedWith(err, http.StatusForbidden, "RZ-AUTH-010") {
			t.Errorf("a call of a tool that is not allowed = %v, want 403 with RZ-AUTH-010", err)
		}
		// A session that another client ended is gone for this one.
		id := c.Session()
		if err := c.End(ctx); err != nil {
			t.Fatalf("End: %v", err)
		}
		late := g.keyHeader()
		late.Set("Mcp-Session-Id", id)
		if err := g.mcp(t, p, catalogHost, "/mcp", mcpclient.November, late).Ping(ctx); !refusedWith(err, http.StatusNotFound, "no such session") {
			t.Errorf("a message of a session that ended = %v, want the server's 404", err)
		}
		for i, s := range g.catalog {
			if got := s.take(); (s.name == homes[0]) != (len(got) > 0) {
				t.Errorf("Endpoint %d got %d requests, and the sessions are on %s", i, len(got), homes[0])
			}
		}
	})
}

// refusedWith reports whether err is an answer with status that holds text and is
// no message of an MCP server.
func refusedWith(err error, status int, text string) bool {
	var e *mcpclient.StatusError
	return errors.As(err, &e) && e.Status == status && bytes.Contains(e.Body, []byte(text))
}

// caseStreamServer has a client of a server of 2024-11-05 open its stream and
// post to the address the server names there. The allow list reads the posts.
func caseStreamServer(t *testing.T, g *mcpGateway) {
	eachProto(t, tlsProtos(), func(t *testing.T, p proto) {
		ctx := guard(t, exchangeGuard)
		s, err := g.mcp(t, p, streamHost, "/sse", "", g.keyHeader()).Listen(ctx, "")
		if err != nil {
			t.Fatal(err)
		}
		defer func() { _ = s.Close() }()
		e, err := s.Next()
		if err != nil || e.Type != "endpoint" {
			t.Fatalf("the stream begins with %+v, %v, want the endpoint", e, err)
		}
		post := func(tool string) *response {
			return g.do(t, p, request{
				Method: http.MethodPost, Target: e.Data, Host: streamHost, Header: [][2]string{{"Content-Type", "application/json"}, {"X-Api-Key", g.key}},
				Body: []byte(`{"jsonrpc":"2.0","id":7,"method":"tools/call","params":{"name":"` + tool + `"}}`),
			})
		}
		wantProblem(t, post("delete_order"), http.StatusForbidden, "RZ-AUTH-010")
		if r := post("get_order"); r.Status != http.StatusAccepted {
			t.Fatalf("the post is answered with %v, want 202", r)
		}
		if a, err := s.Next(); err != nil || a.Type != "message" || !strings.Contains(a.Data, `"text":"get_order"`) {
			t.Errorf("the stream goes on with %+v, %v, want the result of get_order", a, err)
		}
	})
}

// caseKeylessAgent sends each kind of request without a key: none of them
// reaches a server, since a Route without a message to judge has the agent's
// identity alone to go by.
func caseKeylessAgent(t *testing.T, g *mcpGateway) {
	for _, s := range []*toolServer{g.orders, g.catalog[0], g.catalog[1]} {
		s.take()
	}
	g.stream.take()
	list := []byte(`{"jsonrpc":"2.0","id":1,"method":"tools/list"}`)
	eachProto(t, tlsProtos(), func(t *testing.T, p proto) {
		for _, req := range []request{
			{Method: http.MethodPost, Target: "/mcp", Host: ordersHost, Header: [][2]string{{"Content-Type", "application/json"}}, Body: list},
			{Method: http.MethodPost, Target: "/mcp", Host: catalogHost, Header: [][2]string{{"Content-Type", "application/json"}}, Body: list},
			{Method: http.MethodGet, Target: "/mcp", Host: catalogHost, Header: [][2]string{{"Accept", eventStreamType}, {"Mcp-Session-Id", "catalog-0.1"}}},
			{Method: http.MethodDelete, Target: "/mcp", Host: catalogHost, Header: [][2]string{{"Mcp-Session-Id", "catalog-0.1"}}},
			{Method: http.MethodGet, Target: "/sse", Host: streamHost, Header: [][2]string{{"Accept", eventStreamType}}},
		} {
			wantProblem(t, g.do(t, p, req), http.StatusUnauthorized, "RZ-AUTH-001")
		}
	})
	for _, s := range []*agentPeer{g.orders.agentPeer, g.catalog[0].agentPeer, g.catalog[1].agentPeer, g.stream} {
		if got := s.take(); len(got) != 0 {
			t.Errorf("a server got %d requests", len(got))
		}
	}
}
