// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package mcp

import (
	"net/http"
	"slices"
	"strings"
	"testing"

	"github.com/ravindu-rev/ruralz/internal/filter"
	"github.com/ravindu-rev/ruralz/internal/filter/filtertest"
	"github.com/ravindu-rev/ruralz/internal/phase"
)

// serverInfo is the serverInfo of orders.
const serverInfo = `{"name":"orders","version":"` + revision + `"}`

// listed is the tools member of the answer to tools/list of orders.
const listed = `"tools":[` +
	`{"name":"get_order","description":"Read one order.","inputSchema":{"properties":{"expand":{},"limit":{"maximum":100,"type":"integer"},"orderId":{}},"required":["orderId"],"type":"object"},"annotations":{"readOnlyHint":true}},` +
	`{"name":"create_order","description":"Place an order.","inputSchema":{"properties":{"qty":{"type":"integer"},"sku":{"type":"string"}},"type":"object"},"annotations":{"readOnlyHint":false}},` +
	`{"name":"ship_order","description":"Ship an order.","inputSchema":{"type":"object"},"annotations":{"readOnlyHint":false,"idempotentHint":true}}]`

// TestAdmit: any method but POST is 405 with Allow: POST, since the server has
// no stream to open and no session to end, and a request of a page whose origin
// allowOrigins does not hold is 403 before its body is read; one without an
// Origin passes. Both are problem documents with RZ-AI-002.
func TestAdmit(t *testing.T) {
	f, anyone := server(t, orders), server(t, strings.Replace(orders, `"https://shop.example", `, `"*", `, 1))
	none := server(t, strings.Replace(orders, `"allowOrigins": ["https://shop.example", "http://localhost:8080"],`, "", 1))
	for _, tc := range []struct {
		name, method string
		f            *Filter
		origins      []string
		want         int
	}{
		{"GET, the stream of the server", http.MethodGet, f, nil, http.StatusMethodNotAllowed},
		{"DELETE, the end of a session", http.MethodDelete, f, nil, http.StatusMethodNotAllowed},
		{"PUT", http.MethodPut, f, nil, http.StatusMethodNotAllowed},
		{"HEAD", http.MethodHead, f, nil, http.StatusMethodNotAllowed},
		{"OPTIONS without a cors Policy", http.MethodOptions, f, nil, http.StatusMethodNotAllowed},
		{"a method in lower case", "post", f, nil, http.StatusMethodNotAllowed},
		{"GET of another origin", http.MethodGet, f, []string{"https://evil.example"}, http.StatusMethodNotAllowed},
		{"no origin", http.MethodPost, f, nil, 0},
		{"an origin of the list", http.MethodPost, f, []string{"https://shop.example"}, 0},
		{"another one", http.MethodPost, f, []string{"http://localhost:8080"}, 0},
		{"another port", http.MethodPost, f, []string{"http://localhost:8081"}, http.StatusForbidden},
		{"another scheme", http.MethodPost, f, []string{"http://shop.example"}, http.StatusForbidden},
		{"a subdomain", http.MethodPost, f, []string{"https://a.shop.example"}, http.StatusForbidden},
		{"a longer host", http.MethodPost, f, []string{"https://shop.example.evil.example"}, http.StatusForbidden},
		{"an opaque origin", http.MethodPost, f, []string{"null"}, http.StatusForbidden},
		{"an empty origin", http.MethodPost, f, []string{""}, http.StatusForbidden},
		{"one allowed line of two", http.MethodPost, f, []string{"https://shop.example", "https://evil.example"}, http.StatusForbidden},
		{"any origin", http.MethodPost, anyone, []string{"https://evil.example"}, 0},
		{"no allowOrigins and an origin", http.MethodPost, none, []string{"https://shop.example"}, http.StatusForbidden},
		{"no allowOrigins and none", http.MethodPost, none, nil, 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			x := request("not read")
			x.MethodV = tc.method
			if tc.origins != nil {
				x.Hdr["Origin"] = tc.origins
			}
			x.Msg = &filtertest.Message{Unavailable: true}
			r := tc.f.Handle(t.Context(), phase.OnRequestHeaders, x)
			if tc.want == 0 {
				if r.Outcome != filter.Continue {
					t.Errorf("Handle = %+v, want the request to pass", r)
				}
				return
			}
			if r.Outcome != filter.Respond || r.Response.Status != tc.want || r.Response.Code != "RZ-AI-002" || r.Response.Body != nil {
				t.Fatalf("Handle = %+v %+v, want a problem document %d RZ-AI-002", r, r.Response, tc.want)
			}
			if allow := r.Response.Header["Allow"]; slices.Equal(allow, []string{"POST"}) != (tc.want == http.StatusMethodNotAllowed) {
				t.Errorf("Allow = %q", allow)
			}
		})
	}
	// The Filter takes part in no other Phase.
	for _, p := range []phase.Phase{phase.OnRoute, phase.OnUpstreamRequest, phase.OnResponse, phase.OnLog} {
		if r := f.Handle(t.Context(), p, request("")); r.Outcome != filter.Continue {
			t.Errorf("Handle in %v = %+v, want nothing", p, r)
		}
	}
}

// TestMessages pins the answers that are the same for every client, byte for
// byte: each is one JSON body with status 200, a version before 2026-07-28 has a
// handshake and ping, and 2026-07-28 discovery instead, whose results say that
// they are complete, who answered and, for the two that a client keeps, for how
// long.
func TestMessages(t *testing.T) {
	const end = `,"_meta":{"io.modelcontextprotocol/serverInfo":` + serverInfo + `}}}`
	const handshake = `"capabilities":{"tools":{"listChanged":false}},"serverInfo":` + serverInfo + `,"instructions":"Look an order up before you change it."}}`
	initialize := func(id, v string, fields ...string) *filtertest.Exchange {
		return request(`{"jsonrpc":"2.0","id":`+id+`,"method":"initialize","params":{"protocolVersion":"`+v+`","capabilities":{},"clientInfo":{"name":"c","version":"1"}}}`, fields...)
	}
	f := server(t, orders)
	for _, tc := range []struct {
		name string
		x    *filtertest.Exchange
		want string
	}{
		{"server/discover", stateless("server/discover", ""), `{"jsonrpc":"2.0","id":7,"result":{"resultType":"complete",` +
			`"supportedVersions":["2026-07-28","2025-11-25","2025-06-18"],"capabilities":{"tools":{}},"instructions":"Look an order up before you change it.",` +
			`"ttlMs":60000,"cacheScope":"private"` + end},
		{"tools/list of 2026-07-28", stateless("tools/list", ""), `{"jsonrpc":"2.0","id":7,"result":{"resultType":"complete",` + listed + `,"ttlMs":60000,"cacheScope":"private"` + end},
		{"tools/list of 2025-11-25", earlier("tools/list", ""), `{"jsonrpc":"2.0","id":"a","result":{` + listed + `}}`},
		{"tools/list of 2025-06-18", request(`{"jsonrpc":"2.0","id":"a","method":"tools/list"}`, headerVersion, "2025-06-18"), `{"jsonrpc":"2.0","id":"a","result":{` + listed + `}}`},
		{"tools/list without a cursor", earlier("tools/list", `{"cursor":null}`), `{"jsonrpc":"2.0","id":"a","result":{` + listed + `}}`},
		{"ping", earlier("ping", ""), `{"jsonrpc":"2.0","id":"a","result":{}}`},
		{"initialize", initialize("0", "2025-11-25"), `{"jsonrpc":"2.0","id":0,"result":{"protocolVersion":"2025-11-25",` + handshake},
		{"initialize in 2025-06-18", initialize("-1", "2025-06-18"), `{"jsonrpc":"2.0","id":-1,"result":{"protocolVersion":"2025-06-18",` + handshake},
		{"initialize in a version not served", initialize("1", "2025-03-26"), `{"jsonrpc":"2.0","id":1,"result":{"protocolVersion":"2025-11-25",` + handshake},
		{"initialize in the version without it", initialize("1", "2026-07-28"), `{"jsonrpc":"2.0","id":1,"result":{"protocolVersion":"2025-11-25",` + handshake},
		{"initialize in a later version", initialize("1", "2030-01-01"), `{"jsonrpc":"2.0","id":1,"result":{"protocolVersion":"2025-11-25",` + handshake},
		{"initialize with a version in the header", initialize("1", "2025-06-18", headerVersion, "2025-11-25"), `{"jsonrpc":"2.0","id":1,"result":{"protocolVersion":"2025-06-18",` + handshake},
		{"an id with escapes", request(`{"id":"\u0061\"","jsonrpc":"2.0","method":"\u0070ing"}`, headerVersion, versionLatest), `{"jsonrpc":"2.0","id":"\u0061\"","result":{}}`},
		{"members in another order", request(` {"method":"ping" , "params":{}, "id" : 12345678901234567890 ,"jsonrpc":"2.0","x":[{"method":1}]} `, headerVersion, versionLatest), `{"jsonrpc":"2.0","id":12345678901234567890,"result":{}}`},
		{"a session and an event id, which the server does not keep", request(`{"jsonrpc":"2.0","id":1,"method":"ping"}`, headerVersion, versionLatest, "Mcp-Session-Id", "s", "Last-Event-ID", "1"), `{"jsonrpc":"2.0","id":1,"result":{}}`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			r := handle(t, f, tc.x)
			if r.Status != http.StatusOK || r.Code != "" || string(r.Body) != tc.want {
				t.Errorf("answer %d %q\n%s\nwant 200\n%s", r.Status, r.Code, r.Body, tc.want)
			}
			if h := r.Header; h.Get("Content-Type") != "application/json" || h.Get("Cache-Control") != "no-store" || h.Get("Mcp-Session-Id") != "" {
				t.Errorf("header = %v, want JSON that nobody stores, and no session", h)
			}
			if got := tc.x.Budget.Reserved; got != taken(r.Body) {
				t.Errorf("reserved %d, want what the %d bytes of the answer take", got, len(r.Body))
			}
		})
	}
}

// TestNoInstructions: a server without instructions says nothing of them.
func TestNoInstructions(t *testing.T) {
	f := server(t, strings.Replace(orders, `"instructions": "Look an order up before you change it.",`, "", 1))
	for _, x := range []*filtertest.Exchange{stateless("server/discover", ""), request(`{"jsonrpc":"2.0","id":1,"method":"initialize","params":{"protocolVersion":"2025-11-25"}}`)} {
		if r := handle(t, f, x); r.Status != http.StatusOK || strings.Contains(string(r.Body), "instructions") {
			t.Errorf("answer %d %s, want no instructions", r.Status, r.Body)
		}
	}
}

// TestNotifications: a notification is 202 without a body whatever it says, as
// the server keeps no session to begin and no request to cancel but those whose
// client is still there; one may lack the header fields that MCP asks of
// requests, but not say something else in them.
func TestNotifications(t *testing.T) {
	f := server(t, orders)
	for _, tc := range []struct {
		name, body string
		fields     []string
		want       int
	}{
		{"initialized", `{"jsonrpc":"2.0","method":"notifications/initialized"}`, []string{headerVersion, versionLatest}, 0},
		{"canceled", `{"jsonrpc":"2.0","method":"notifications/cancelled","params":{"requestId":7,"reason":"timeout"}}`, []string{headerVersion, versionJune}, 0}, //nolint:misspell // the word of MCP.
		{"one the server does not know", `{"jsonrpc":"2.0","method":"notifications/x"}`, []string{headerVersion, versionLatest}, 0},
		{"of 2026-07-28 without the other fields", `{"jsonrpc":"2.0","method":"notifications/cancelled"}`, []string{headerVersion, versionStateless}, 0}, //nolint:misspell // the word of MCP.
		{"of 2026-07-28 with its method", `{"jsonrpc":"2.0","method":"notifications/x"}`, []string{headerVersion, versionStateless, headerMethod, "notifications/x"}, 0},
		{"of 2026-07-28 with another method", `{"jsonrpc":"2.0","method":"notifications/x"}`, []string{headerVersion, versionStateless, headerMethod, "tools/call"}, rpcHeaderMismatch},
		{"of 2026-07-28 with another version in the body", `{"jsonrpc":"2.0","method":"notifications/x","params":{"_meta":{"` + metaVersion + `":"2025-11-25"}}}`, []string{headerVersion, versionStateless}, rpcHeaderMismatch},
		{"without a version", `{"jsonrpc":"2.0","method":"notifications/initialized"}`, nil, rpcHeaderMismatch},
		{"of a version not served", `{"jsonrpc":"2.0","method":"notifications/initialized"}`, []string{headerVersion, "2025-03-26"}, rpcUnsupportedVersion},
	} {
		t.Run(tc.name, func(t *testing.T) {
			x := request(tc.body, tc.fields...)
			r := handle(t, f, x)
			if tc.want == 0 {
				if r.Status != http.StatusAccepted || r.Code != "" || r.Body == nil || len(r.Body) != 0 || len(r.Header) != 0 {
					t.Errorf("answer %d %q %v %q, want an empty 202", r.Status, r.Code, r.Header, r.Body)
				}
				return
			}
			if e := errorOf(t, r, http.StatusBadRequest); e.Error.Code != tc.want || e.ID != nil {
				t.Errorf("answer %s, want error %d without an id", r.Body, tc.want)
			}
		})
	}
	// A notification that names a tool runs none.
	x := request(`{"jsonrpc":"2.0","method":"notifications/tools/call","params":{"name":"ship_order"}}`, headerVersion, versionLatest)
	if r := handle(t, f, x); r.Status != http.StatusAccepted || x.Internals != nil {
		t.Errorf("answer %d after %d internal requests", r.Status, len(x.Internals))
	}
}

// TestNoMessage: a body that is not strict JSON is error -32700, wherever it
// ends to be, and one that is no single request or notification is -32600. Each
// has status 400 and no id, and runs no tool, a batch of calls included, which
// is refused before the first of them.
func TestNoMessage(t *testing.T) {
	const call = `"method":"tools/call","params":{"name":"create_order","arguments":{}}`
	long := strings.Repeat("x", 300)
	f := server(t, orders)
	for _, tc := range []struct {
		name, body string
		want       int
	}{
		{"nothing", ``, rpcParse},
		{"spaces", "  \n", rpcParse},
		{"no JSON", `ping`, rpcParse},
		{"a body cut short", `{"jsonrpc":"2.0","id":1,` + call, rpcParse},
		{"a body cut inside a string", `{"jsonrpc":"2.0","id":1,"method":"tools/ca`, rpcParse},
		{"a text behind the message", `{"jsonrpc":"2.0","id":1,` + call + `} x`, rpcParse},
		{"two messages", `{"jsonrpc":"2.0","id":1,` + call + `}{"jsonrpc":"2.0","id":2,` + call + `}`, rpcParse},
		{"a method twice", `{"jsonrpc":"2.0","id":1,"method":"ping",` + call + `}`, rpcParse},
		{"a method twice, once in escapes", `{"jsonrpc":"2.0","id":1,"\u006dethod":"ping",` + call + `}`, rpcParse},
		{"a name twice", `{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"name":"get_order","name":"create_order"}}`, rpcParse},
		{"an argument twice", `{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"name":"get_order","arguments":{"a":{"b":1,"b":2}}}}`, rpcParse},
		{"bytes that are no UTF-8", "{\"jsonrpc\":\"2.0\",\"id\":1,\"method\":\"ping\",\"x\":\"\xff\"}", rpcParse},
		{"half a surrogate pair", `{"jsonrpc":"2.0","id":1,"method":"ping","x":"\ud800"}`, rpcParse},
		{"too many levels", `{"jsonrpc":"2.0","id":1,"method":"ping","x":` + strings.Repeat("[", 64) + strings.Repeat("]", 64) + `}`, rpcParse},
		{"a comment", `{"jsonrpc":"2.0","id":1,"method":"ping"/**/}`, rpcParse},
		{"a batch that is cut short", `[{"jsonrpc":"2.0","id":1,` + call + `}`, rpcParse},
		{"a batch", `[{"jsonrpc":"2.0","id":1,` + call + `},{"jsonrpc":"2.0","id":2,` + call + `}]`, rpcInvalidRequest},
		{"a batch of one", `[{"jsonrpc":"2.0","id":1,` + call + `}]`, rpcInvalidRequest},
		{"an empty batch", `[]`, rpcInvalidRequest},
		{"a string", `"ping"`, rpcInvalidRequest},
		{"null", `null`, rpcInvalidRequest},
		{"no members", `{}`, rpcInvalidRequest},
		{"no jsonrpc", `{"id":1,` + call + `}`, rpcInvalidRequest},
		{"another jsonrpc", `{"jsonrpc":"1.0","id":1,` + call + `}`, rpcInvalidRequest},
		{"jsonrpc as a number", `{"jsonrpc":2.0,"id":1,` + call + `}`, rpcInvalidRequest},
		{"no method", `{"jsonrpc":"2.0","id":1}`, rpcInvalidRequest},
		{"a method that is no string", `{"jsonrpc":"2.0","id":1,"method":["ping"]}`, rpcInvalidRequest},
		{"params in a list", `{"jsonrpc":"2.0","id":1,"method":"tools/call","params":["create_order",{}]}`, rpcInvalidRequest},
		{"params that are null", `{"jsonrpc":"2.0","id":1,"method":"ping","params":null}`, rpcInvalidRequest},
		{"a null id", `{"jsonrpc":"2.0","id":null,` + call + `}`, rpcInvalidRequest},
		{"an id with a fraction", `{"jsonrpc":"2.0","id":1.5,` + call + `}`, rpcInvalidRequest},
		{"an id with an exponent", `{"jsonrpc":"2.0","id":1e3,` + call + `}`, rpcInvalidRequest},
		{"an id that is a list", `{"jsonrpc":"2.0","id":[1],` + call + `}`, rpcInvalidRequest},
		{"a boolean id", `{"jsonrpc":"2.0","id":true,` + call + `}`, rpcInvalidRequest},
		{"a call without an id, whose answer nobody takes", `{"jsonrpc":"2.0",` + call + `}`, rpcInvalidRequest},
		{"ping without an id", `{"jsonrpc":"2.0","method":"ping"}`, rpcInvalidRequest},
		{"a response", `{"jsonrpc":"2.0","id":1,"result":{}}`, rpcInvalidRequest},
		{"an error", `{"jsonrpc":"2.0","id":1,"error":{"code":1,"message":"m"}}`, rpcInvalidRequest},
		{"a request that is a response as well", `{"jsonrpc":"2.0","id":1,` + call + `,"result":{}}`, rpcInvalidRequest},
		{"a request that is an error as well", `{"jsonrpc":"2.0","id":1,` + call + `,"error":null}`, rpcInvalidRequest},
		{"a second method in another case", `{"jsonrpc":"2.0","id":1,"Method":"ping",` + call + `}`, rpcInvalidRequest},
		{"a second method in another case behind the first", `{"jsonrpc":"2.0","id":1,` + call + `,"METHOD":"ping"}`, rpcInvalidRequest},
		{"a second id in another case", `{"jsonrpc":"2.0","id":1,"ID":2,` + call + `}`, rpcInvalidRequest},
		{"jsonrpc in another case", `{"jsonrpc":"2.0","JsonRpc":"2.0","id":1,` + call + `}`, rpcInvalidRequest},
		{"second params in another case", `{"jsonrpc":"2.0","id":1,"Params":{"name":"get_order"},` + call + `}`, rpcInvalidRequest},
		{"params with the long s", `{"jsonrpc":"2.0","id":1,"param\u017f":{"name":"get_order"},` + call + `}`, rpcInvalidRequest},
		{"a second name in another case", `{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"Name":"get_order","name":"create_order"}}`, rpcInvalidRequest},
		{"a second name in escapes and another case", `{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"name":"create_order","\u004eame":"get_order"}}`, rpcInvalidRequest},
		{"second arguments in another case", `{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"name":"create_order","arguments":{},"Arguments":{"qty":2}}}`, rpcInvalidRequest},
		{"a second _meta in another case", `{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"name":"create_order","_META":{}}}`, rpcInvalidRequest},
		{"a cursor in another case", `{"jsonrpc":"2.0","id":1,"method":"tools/list","params":{"Cursor":"x"}}`, rpcInvalidRequest},
		{"a method too long to be one, without an id", `{"jsonrpc":"2.0","method":"notifications/` + strings.Repeat("x", 64<<10) + `"}`, rpcInvalidRequest},
	} {
		t.Run(tc.name, func(t *testing.T) {
			x := request(tc.body, headerVersion, versionLatest)
			if e := errorOf(t, handle(t, f, x), http.StatusBadRequest); e.Error.Code != tc.want || e.ID != nil {
				t.Errorf("error %d with id %s, want %d without one", e.Error.Code, e.ID, tc.want)
			}
			if x.Internals != nil {
				t.Errorf("%d internal requests ran", len(x.Internals))
			}
		})
	}
	// Names that only look like one the server reads change nothing.
	for _, member := range []string{`"methods":1`, `"meth od":1`, `"":1`, `"` + long + `":1`, `"\u006deth":1`, `"parameters":{"Name":1}`, `"x":{"Method":1,"params":1}`} {
		x := request(`{"jsonrpc":"2.0","id":1,`+member+`,"method":"ping"}`, headerVersion, versionLatest)
		if r := handle(t, f, x); r.Status != http.StatusOK {
			t.Errorf("with %.40s: answer %d %s, want the result", member, r.Status, r.Body)
		}
	}
}

// TestContentType: only a body that says it is JSON, once, and in no content
// coding is read as a message, as only such a one is what an allow list saw.
func TestContentType(t *testing.T) {
	const ping = `{"jsonrpc":"2.0","id":1,"method":"ping"}`
	f := server(t, orders)
	for _, tc := range []struct {
		name   string
		types  []string
		coding string
		ok     bool
	}{
		{"JSON", []string{"application/json"}, "", true},
		{"JSON with a charset", []string{"application/json; charset=utf-8"}, "", true},
		{"JSON as it is", []string{"application/json"}, "identity", true},
		{"none", nil, "", false},
		{"text", []string{"text/plain"}, "", false},
		{"a form", []string{"application/x-www-form-urlencoded"}, "", false},
		{"two lines", []string{"application/json", "application/json"}, "", false},
		{"a list", []string{"application/json, text/plain"}, "", false},
		{"a content coding", []string{"application/json"}, "deflate", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			x := request(ping, headerVersion, versionLatest)
			x.Hdr["Content-Type"], x.Hdr["Content-Encoding"] = tc.types, []string{tc.coding}
			r := handle(t, f, x)
			if tc.ok {
				if r.Status != http.StatusOK {
					t.Errorf("answer %d %s, want the result", r.Status, r.Body)
				}
				return
			}
			if e := errorOf(t, r, http.StatusBadRequest); e.Error.Code != rpcInvalidRequest {
				t.Errorf("error %d, want %d", e.Error.Code, rpcInvalidRequest)
			}
		})
	}
}

// TestVersions: every message but initialize says its version, once, and one the
// server speaks; the refusal of another lists those it does and repeats the one
// asked for.
func TestVersions(t *testing.T) {
	const ping = `{"jsonrpc":"2.0","id":1,"method":"ping"}`
	const initialize = `{"jsonrpc":"2.0","id":1,"method":"initialize","params":{"protocolVersion":"2025-11-25"}}`
	f := server(t, orders)
	for _, tc := range []struct {
		name, body string
		versions   []string
		want       int
		requested  string
	}{
		{"none", ping, nil, rpcHeaderMismatch, ""},
		{"none for tools/list", `{"jsonrpc":"2.0","id":1,"method":"tools/list"}`, nil, rpcHeaderMismatch, ""},
		{"two lines of one version", ping, []string{versionLatest, versionLatest}, rpcHeaderMismatch, ""},
		{"two lines for initialize", initialize, []string{versionLatest, versionJune}, rpcHeaderMismatch, ""},
		{"an empty one", ping, []string{""}, rpcUnsupportedVersion, ""},
		{"an earlier one", ping, []string{"2025-03-26"}, rpcUnsupportedVersion, "2025-03-26"},
		{"a later one", ping, []string{"2027-01-01"}, rpcUnsupportedVersion, "2027-01-01"},
		{"one served with a space inside", ping, []string{"2025-11- 25"}, rpcUnsupportedVersion, "2025-11- 25"},
		{"a list", ping, []string{"2025-11-25, 2025-06-18"}, rpcUnsupportedVersion, "2025-11-25, 2025-06-18"},
		{"quotes and bytes that are no UTF-8", ping, []string{"\"\xff\\"}, rpcUnsupportedVersion, "\"\uFFFD\\"},
		{"one that initialize names and the server does not speak", initialize, []string{"2024-11-05"}, rpcUnsupportedVersion, "2024-11-05"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			x := request(tc.body)
			if tc.versions != nil {
				x.Hdr["Mcp-Protocol-Version"] = tc.versions
			}
			e := errorOf(t, handle(t, f, x), http.StatusBadRequest)
			if e.Error.Code != tc.want || string(e.ID) != "1" || e.Error.Data.Requested != tc.requested {
				t.Errorf("error %d for %q, id %s, want %d for %q", e.Error.Code, e.Error.Data.Requested, e.ID, tc.want, tc.requested)
			}
			if got := e.Error.Data.Supported; (tc.want == rpcUnsupportedVersion) != slices.Equal(got, []string{"2026-07-28", "2025-11-25", "2025-06-18"}) {
				t.Errorf("supported = %q", got)
			}
		})
	}
}

// TestUnknownMethods: a method that the version of the message does not have is
// error -32601, with status 404 on 2026-07-28 and 200 before: that of the other
// kind of version, one of the MCP features the server lacks, a notification sent
// as a request, and one in another case.
func TestUnknownMethods(t *testing.T) {
	f := server(t, orders)
	both := []string{"resources/list", "prompts/get", "completion/complete", "logging/setLevel", "subscriptions/listen", "notifications/initialized", "Tools/List", "tools/list ", "", strings.Repeat("x", 300)}
	for version, methods := range map[string][]string{
		versionStateless: append([]string{"initialize", "ping"}, both...),
		versionLatest:    append([]string{"server/discover"}, both...),
		versionJune:      append([]string{"server/discover"}, both...),
	} {
		for _, m := range methods {
			x, status := stateless(m, ""), http.StatusNotFound
			if version != versionStateless {
				x, status = earlier(m, ""), http.StatusOK
				x.Hdr.Set(headerVersion, version)
			}
			if e := errorOf(t, handle(t, f, x), status); e.Error.Code != rpcMethodNotFound || e.ID == nil {
				t.Errorf("%s %.30q: error %d with id %s, want %d", version, m, e.Error.Code, e.ID, rpcMethodNotFound)
			}
		}
	}
}

// TestParams: what a request asks in params the server does not take, error
// -32602 with status 200: a cursor, which this server gives none of, a tool it
// does not have, arguments that are no object, and a handshake without a
// version.
func TestParams(t *testing.T) {
	f := server(t, orders)
	for _, tc := range []struct{ name, method, params string }{
		{"a cursor", "tools/list", `{"cursor":"x"}`},
		{"an empty cursor", "tools/list", `{"cursor":""}`},
		{"a cursor that is no string", "tools/list", `{"cursor":0}`},
		{"no name", "tools/call", `{}`},
		{"no params", "tools/call", ``},
		{"a name that is no string", "tools/call", `{"name":1}`},
		{"an unknown tool", "tools/call", `{"name":"drop_orders","arguments":{}}`},
		{"a tool in another case", "tools/call", `{"name":"Create_order","arguments":{}}`},
		{"a tool with a space", "tools/call", `{"name":"create_order ","arguments":{}}`},
		{"the name of its Route", "tools/call", `{"name":"orders","arguments":{}}`},
		{"a very long name", "tools/call", `{"name":"` + strings.Repeat("x", 128<<10) + `"}`},
		{"arguments in a list", "tools/call", `{"name":"create_order","arguments":[]}`},
		{"arguments that are null", "tools/call", `{"name":"create_order","arguments":null}`},
		{"arguments that are a string", "tools/call", `{"name":"create_order","arguments":"{}"}`},
		{"a handshake without params", "initialize", ``},
		{"a handshake without a version", "initialize", `{"capabilities":{}}`},
		{"a handshake whose version is no string", "initialize", `{"protocolVersion":20251125}`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			x := earlier(tc.method, tc.params)
			if e := errorOf(t, handle(t, f, x), http.StatusOK); e.Error.Code != rpcInvalidParams || string(e.ID) != `"a"` {
				t.Errorf("error %d with id %s, want %d", e.Error.Code, e.ID, rpcInvalidParams)
			}
			if x.Internals != nil {
				t.Errorf("%d internal requests ran", len(x.Internals))
			}
		})
	}
	// On 2026-07-28 too, once the header fields say the same.
	x := stateless("tools/call", `,"name":"drop_orders","arguments":{}`, headerName, "drop_orders")
	if e := errorOf(t, handle(t, f, x), http.StatusOK); e.Error.Code != rpcInvalidParams || e.Error.Message != "Unknown tool" {
		t.Errorf("error %d %q, want an unknown tool", e.Error.Code, e.Error.Message)
	}
}
