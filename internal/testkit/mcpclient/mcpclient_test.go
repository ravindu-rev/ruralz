// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package mcpclient

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"maps"
	"net/http"
	"slices"
	"strings"
	"testing"
)

// reply is one answer of a server.
type reply struct {
	status int
	// media is its Content-Type, "" for an answer without one.
	media string
	// session is its Mcp-Session-Id, "" for none.
	session string
	body    string
}

// answer returns the reply of a server with one JSON message.
func answer(body string) reply { return reply{status: 200, media: "application/json", body: body} }

// server answers the requests of a client in order with replies, and keeps
// each request as one line: its method, its authority unless it is the one of
// the URL, its header fields by name, its body.
type server struct {
	replies []reply
	lines   []string
}

// RoundTrip implements http.RoundTripper.
func (s *server) RoundTrip(r *http.Request) (*http.Response, error) {
	var b strings.Builder
	b.WriteString(r.Method)
	if r.Host != r.URL.Host {
		b.WriteString(" " + r.Host)
	}
	for _, name := range slices.Sorted(maps.Keys(r.Header)) {
		for _, v := range r.Header[name] {
			fmt.Fprintf(&b, " [%s: %s]", name, v)
		}
	}
	if r.Body != nil {
		body, err := io.ReadAll(r.Body)
		if err != nil {
			return nil, err
		}
		b.WriteByte(' ')
		b.Write(body)
	}
	s.lines = append(s.lines, b.String())
	if len(s.replies) == 0 {
		return nil, errors.New("the server has no reply left")
	}
	next := s.replies[0]
	s.replies = s.replies[1:]
	h := http.Header{}
	if next.media != "" {
		h.Set("Content-Type", next.media)
	}
	if next.session != "" {
		h.Set("Mcp-Session-Id", next.session)
	}
	return &http.Response{StatusCode: next.status, Header: h, Body: io.NopCloser(strings.NewReader(next.body)), Request: r}, nil
}

// client returns a client of version whose server answers with replies.
func client(version string, replies ...reply) (*Client, *server) {
	s := &server{replies: replies}
	return New(Options{HTTP: &http.Client{Transport: s}, URL: "http://mcp.example/mcp", Version: version, Header: http.Header{"x-api-key": {"k"}}}), s
}

// connected returns a client of 2025-11-25 behind its handshake, whose server
// goes on with replies.
func connected(t *testing.T, replies ...reply) (*Client, *server) {
	t.Helper()
	c, s := client(November, append([]reply{
		{status: 200, media: "application/json", session: "s-1", body: `{"jsonrpc":"2.0","id":1,"result":{"protocolVersion":"2025-11-25","capabilities":{},"serverInfo":{"name":"shop","version":"1"}}}`},
		{status: 202},
	}, replies...)...)
	if _, err := c.Connect(t.Context()); err != nil {
		t.Fatal(err)
	}
	s.lines = nil
	return c, s
}

// meta is _meta as a client of 2026-07-28 sends it.
const meta = `"_meta":{"io.modelcontextprotocol/clientCapabilities":{},"io.modelcontextprotocol/clientInfo":{"name":"mcpclient","version":"1.0.0"},"io.modelcontextprotocol/protocolVersion":"2026-07-28"}`

// tool returns an entry of tools/list.
func tool(name, inputSchema string) string {
	return `{"name":"` + name + `","description":"d","inputSchema":` + inputSchema + `}`
}

// step is a method of the client under test and what it returns, as text.
type step func(c *Client) (string, error)

func TestConversation(t *testing.T) {
	const post = "POST [Accept: application/json, text/event-stream] [Content-Type: application/json] "
	list := []step{
		func(c *Client) (string, error) {
			tools, err := c.Tools(t.Context())
			names := make([]string, 0, len(tools))
			for _, tl := range tools {
				names = append(names, tl.Name)
			}
			return strings.Join(names, " "), err
		},
		func(c *Client) (string, error) {
			r, err := c.Call(t.Context(), "get_order", map[string]any{"orderId": "o-1"})
			if err != nil {
				return "", err
			}
			return fmt.Sprintf("%s %s %v", r.Text(), string(r.Structured), r.IsError), nil
		},
		func(c *Client) (string, error) {
			return "", c.Notify(t.Context(), "notifications/cancelled", map[string]any{"requestId": 9}) //nolint:misspell // the word of MCP.
		},
	}
	who := func(c *Client) (string, error) {
		s, err := c.Connect(t.Context())
		if err != nil {
			return "", err
		}
		return fmt.Sprintf("%s %s %q %s %v %d", s.Name, s.Version, s.Instructions, s.Protocol, s.Supported, len(s.Capabilities)), nil
	}
	ping := func(c *Client) (string, error) { return "", c.Ping(t.Context()) }
	schema := `{"type":"object","properties":{"orderId":{"type":"string","x-mcp-header":"Order"}}}`
	for _, tc := range []struct {
		name    string
		version string
		replies []reply
		steps   []step
		// want are the results of steps, and lines the requests the server got.
		want, lines []string
	}{
		{
			name: "2026-07-28", version: Stateless,
			replies: []reply{
				answer(`{"jsonrpc":"2.0","id":1,"result":{"resultType":"complete","supportedVersions":["2026-07-28","2025-11-25"],"capabilities":{"tools":{}},"instructions":"Read.","_meta":{"io.modelcontextprotocol/serverInfo":{"name":"shop","version":"7"}}}}`),
				answer(`{"jsonrpc":"2.0","id":2,"result":{"resultType":"complete","tools":[` + tool("get_order", schema) + `],"nextCursor":"p2"}}`),
				answer(`{"jsonrpc":"2.0","id":3,"result":{"resultType":"complete","tools":[` + tool("ping_order", `{"type":"object"}`) + `]}}`),
				answer(`{"jsonrpc":"2.0","id":4,"result":{"resultType":"complete","content":[{"type":"text","text":"a"},{"type":"text","text":"b"}],"structuredContent":{"id":"o-1"},"isError":false}}`),
				{status: 202},
			},
			steps: append([]step{who}, list...),
			want:  []string{`shop 7 "Read." 2026-07-28 [2026-07-28 2025-11-25] 1`, "get_order ping_order", `ab {"id":"o-1"} false`, ""},
			lines: []string{
				post + `[Mcp-Method: server/discover] [Mcp-Protocol-Version: 2026-07-28] [X-Api-Key: k] {"id":1,"jsonrpc":"2.0","method":"server/discover","params":{` + meta + `}}`,
				post + `[Mcp-Method: tools/list] [Mcp-Protocol-Version: 2026-07-28] [X-Api-Key: k] {"id":2,"jsonrpc":"2.0","method":"tools/list","params":{` + meta + `}}`,
				post + `[Mcp-Method: tools/list] [Mcp-Protocol-Version: 2026-07-28] [X-Api-Key: k] {"id":3,"jsonrpc":"2.0","method":"tools/list","params":{` + meta + `,"cursor":"p2"}}`,
				post + `[Mcp-Method: tools/call] [Mcp-Name: get_order] [Mcp-Param-Order: o-1] [Mcp-Protocol-Version: 2026-07-28] [X-Api-Key: k] {"id":4,"jsonrpc":"2.0","method":"tools/call","params":{` + meta + `,"arguments":{"orderId":"o-1"},"name":"get_order"}}`,
				post + `[Mcp-Protocol-Version: 2026-07-28] [X-Api-Key: k] {"jsonrpc":"2.0","method":"notifications/cancelled","params":{` + meta + `,"requestId":9}}`, //nolint:misspell // the word of MCP.
			},
		},
		{
			// The server answers with another version than the client's, which
			// the client speaks as well.
			name: "with a session", version: November,
			replies: []reply{
				{status: 200, media: "application/json", session: "s-1", body: `{"jsonrpc":"2.0","id":1,"result":{"protocolVersion":"2025-06-18","capabilities":{"tools":{}},"serverInfo":{"name":"shop","version":"7"}}}`},
				{status: 202},
				answer(`{"jsonrpc":"2.0","id":2,"result":{}}`),
				answer(`{"jsonrpc":"2.0","id":3,"result":{"tools":[` + tool("get_order", schema) + `]}}`),
				answer(`{"jsonrpc":"2.0","id":4,"result":{"content":[],"isError":true}}`),
				{status: 202},
				{status: 200, media: "text/event-stream", body: "id: 8\ndata: {}\n\n"},
				{status: 204},
				answer(`{"jsonrpc":"2.0","id":5,"result":{}}`),
			},
			steps: append(append([]step{who, ping}, list...),
				func(c *Client) (string, error) {
					s, err := c.Listen(t.Context(), "7")
					if err != nil {
						return "", err
					}
					defer func() { _ = s.Close() }()
					e, err := s.Next()
					return e.ID + " " + e.Data, err
				},
				func(c *Client) (string, error) {
					err := c.End(t.Context())
					return c.Session(), err
				},
				ping,
			),
			want: []string{`shop 7 "" 2025-06-18 [] 1`, "", "get_order", "  true", "", "8 {}", "", ""},
			lines: []string{
				post + `[X-Api-Key: k] {"id":1,"jsonrpc":"2.0","method":"initialize","params":{"capabilities":{},"clientInfo":{"name":"mcpclient","version":"1.0.0"},"protocolVersion":"2025-11-25"}}`,
				post + `[Mcp-Protocol-Version: 2025-06-18] [Mcp-Session-Id: s-1] [X-Api-Key: k] {"jsonrpc":"2.0","method":"notifications/initialized"}`,
				post + `[Mcp-Protocol-Version: 2025-06-18] [Mcp-Session-Id: s-1] [X-Api-Key: k] {"id":2,"jsonrpc":"2.0","method":"ping"}`,
				post + `[Mcp-Protocol-Version: 2025-06-18] [Mcp-Session-Id: s-1] [X-Api-Key: k] {"id":3,"jsonrpc":"2.0","method":"tools/list"}`,
				post + `[Mcp-Protocol-Version: 2025-06-18] [Mcp-Session-Id: s-1] [X-Api-Key: k] {"id":4,"jsonrpc":"2.0","method":"tools/call","params":{"arguments":{"orderId":"o-1"},"name":"get_order"}}`,
				post + `[Mcp-Protocol-Version: 2025-06-18] [Mcp-Session-Id: s-1] [X-Api-Key: k] {"jsonrpc":"2.0","method":"notifications/cancelled","params":{"requestId":9}}`, //nolint:misspell // the word of MCP.
				`GET [Accept: text/event-stream] [Last-Event-Id: 7] [Mcp-Protocol-Version: 2025-06-18] [Mcp-Session-Id: s-1] [X-Api-Key: k]`,
				`DELETE [Mcp-Protocol-Version: 2025-06-18] [Mcp-Session-Id: s-1] [X-Api-Key: k]`,
				post + `[Mcp-Protocol-Version: 2025-06-18] [X-Api-Key: k] {"id":5,"jsonrpc":"2.0","method":"ping"}`,
			},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			c, s := client(tc.version, tc.replies...)
			for i, st := range tc.steps {
				got, err := st(c)
				if err != nil || got != tc.want[i] {
					t.Fatalf("step %d = %q, %v, want %q", i, got, err, tc.want[i])
				}
			}
			if !slices.Equal(s.lines, tc.lines) {
				t.Errorf("the server got\n%s\nwant\n%s", strings.Join(s.lines, "\n"), strings.Join(tc.lines, "\n"))
			}
		})
	}
}

// TestMirroredArguments compares the header fields that repeat the arguments of
// a call.
func TestMirroredArguments(t *testing.T) {
	schema := `{"type":"object","properties":{
		"text":{"type":"string","x-mcp-header":"Text"},
		"count":{"type":"integer","x-mcp-header":"Count"},
		"deep":{"type":"object","properties":{"flag":{"type":"boolean","x-mcp-header":"Flag"}}},
		"plain":{"type":"string"}}}`
	for _, tc := range []struct {
		name string
		args map[string]any
		// want are the Mcp-Param fields, "" for a call that is refused.
		want string
	}{
		{"none", nil, "[]"},
		{"each type", map[string]any{"text": "a b", "count": 7, "deep": map[string]any{"flag": false}, "plain": "p"}, "[Mcp-Param-Count: 7 Mcp-Param-Flag: false Mcp-Param-Text: a b]"},
		{"a number as it is written", map[string]any{"count": json.Number("4.2e1")}, "[Mcp-Param-Count: 4.2e1]"},
		{"null", map[string]any{"text": nil, "deep": nil}, "[]"},
		{"empty", map[string]any{"text": ""}, "[Mcp-Param-Text: ]"},
		{"beyond ASCII", map[string]any{"text": "Zürich"}, "[Mcp-Param-Text: =?base64?WsO8cmljaA==?=]"},
		{"a line end", map[string]any{"text": "a\r\nb"}, "[Mcp-Param-Text: =?base64?YQ0KYg==?=]"},
		{"white space at the end", map[string]any{"text": "a "}, "[Mcp-Param-Text: =?base64?YSA=?=]"},
		{"like an encoded one", map[string]any{"text": "=?base64?YQ==?="}, "[Mcp-Param-Text: =?base64?PT9iYXNlNjQ/WVE9PT89?=]"},
		{"a value without a field form", map[string]any{"text": []any{"a"}}, ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			c, s := client(Stateless,
				answer(`{"jsonrpc":"2.0","id":1,"result":{"resultType":"complete","tools":[`+tool("find", schema)+`]}}`),
				answer(`{"jsonrpc":"2.0","id":2,"result":{"resultType":"complete","content":[]}}`))
			if _, err := c.Tools(t.Context()); err != nil {
				t.Fatal(err)
			}
			_, err := c.Call(t.Context(), "find", tc.args)
			if tc.want == "" {
				if err == nil || len(s.lines) != 1 {
					t.Errorf("Call = %v after %d requests, want an error and no request", err, len(s.lines))
				}
				return
			}
			if err != nil {
				t.Fatal(err)
			}
			var got []string
			head, _, _ := strings.Cut(s.lines[1], "{")
			for f := range strings.SplitSeq(head, "[") {
				if strings.HasPrefix(f, "Mcp-Param-") {
					got = append(got, strings.TrimSuffix(strings.TrimSuffix(f, " "), "]"))
				}
			}
			if fmt.Sprint(got) != tc.want {
				t.Errorf("the call repeats %v, want %s", got, tc.want)
			}
		})
	}
}

// TestAnswers checks what a client makes of an answer: a result, the error of
// the server, an answer that is no message, or a breach of the protocol.
func TestAnswers(t *testing.T) {
	events := func(body string) reply {
		return reply{status: 200, media: "text/event-stream; charset=utf-8", body: body}
	}
	const result = `{"jsonrpc":"2.0","id":2,"result":{"ok":true}}`
	for _, tc := range []struct {
		name  string
		reply reply
		// want is the result, or the error as text, "protocol" for a breach.
		want string
	}{
		{"a result", answer(result), `{"ok":true}`},
		{"a result behind a parameter of the type", reply{status: 200, media: "application/json; charset=utf-8", body: result}, `{"ok":true}`},
		{"a stream with the result alone", events("data: " + result + "\n\n"), `{"ok":true}`},
		{"a stream with messages before", events("id: 1\ndata:\n\n: note\n\nevent: message\r\ndata: {\"jsonrpc\":\"2.0\",\r\ndata: \"method\":\"notifications/progress\"}\r\n\r\ndata: " + result + "\n\n"), `{"ok":true} after notifications/progress`},
		{"an error", reply{status: 404, media: "application/json", body: `{"jsonrpc":"2.0","id":2,"error":{"code":-32601,"message":"no","data":{"a":1}}}`}, `mcpclient: JSON-RPC error -32601 "no", data "{\"a\":1}", with status 404`},
		{"an error without an id", reply{status: 400, media: "application/json", body: `{"jsonrpc":"2.0","error":{"code":-32700,"message":"no"}}`}, `mcpclient: JSON-RPC error -32700 "no", data "", with status 400`},
		{"an error with the id null", reply{status: 400, media: "application/json", body: `{"jsonrpc":"2.0","id":null,"error":{"code":-32700,"message":"no"}}`}, `mcpclient: JSON-RPC error -32700 "no", data "", with status 400`},
		{"another media type", reply{status: 403, media: "application/problem+json", body: "{}"}, `mcpclient: status 403 with body "{}"`},
		{"no media type", reply{status: 502}, `mcpclient: status 502 with body ""`},
		{"no JSON", answer("no"), "protocol"},
		{"a batch", answer("[" + result + "]"), "protocol"},
		{"another version of JSON-RPC", answer(`{"jsonrpc":"1.0","id":2,"result":{}}`), "protocol"},
		{"neither a result nor an error", answer(`{"jsonrpc":"2.0","id":2}`), "protocol"},
		{"both", answer(`{"jsonrpc":"2.0","id":2,"result":{},"error":{"code":1,"message":""}}`), "protocol"},
		{"a request", answer(`{"jsonrpc":"2.0","id":2,"method":"ping","result":{}}`), "protocol"},
		{"the result of another request", answer(`{"jsonrpc":"2.0","id":1,"result":{}}`), "protocol"},
		{"the id as a string", answer(`{"jsonrpc":"2.0","id":"2","result":{}}`), "protocol"},
		{"the error of another request", answer(`{"jsonrpc":"2.0","id":1,"error":{"code":1,"message":""}}`), "protocol"},
		{"a result with a status of failure", reply{status: 500, media: "application/json", body: result}, "protocol"},
		{"a stream without a response", events(""), "protocol"},
		{"a stream that ends with another message", events("data: {\"jsonrpc\":\"2.0\",\"method\":\"notifications/progress\"}\n\n"), "protocol"},
		{"a stream that goes on after the response", events("data: " + result + "\n\ndata: " + result + "\n\n"), "protocol"},
		{"a stream that ends inside an event", events("data: " + result + "\n"), "protocol"},
		{"a stream with another event", events("event: endpoint\ndata: /messages\n\n"), "protocol"},
		{"a stream with other data", events("data: no\n\n"), "protocol"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			c, _ := connected(t, tc.reply)
			a, err := c.Request(t.Context(), "x/y", nil)
			var got string
			switch {
			case errors.Is(err, ErrProtocol):
				got = "protocol"
			case err != nil:
				got = err.Error()
			default:
				got = string(a.Result)
				for _, m := range a.Before {
					got += " after " + m.Method
				}
			}
			if got != tc.want {
				t.Errorf("Request = %s, %v, want %s", got, err, tc.want)
			}
		})
	}
}

// TestRefusals has a server that breaks a rule of one method.
func TestRefusals(t *testing.T) {
	handshake := func(result string) reply { return answer(`{"jsonrpc":"2.0","id":1,"result":` + result + `}`) }
	connect := func(c *Client) error {
		_, err := c.Connect(t.Context())
		return err
	}
	list := func(c *Client) error {
		_, err := c.Tools(t.Context())
		return err
	}
	page := func(id int, more string, tools ...string) reply {
		return answer(fmt.Sprintf(`{"jsonrpc":"2.0","id":%d,"result":{"resultType":"complete","tools":[%s]%s}}`, id, strings.Join(tools, ","), more))
	}
	endless := make([]reply, 0, maxPages)
	for i := range maxPages {
		endless = append(endless, page(i+1, `,"nextCursor":"n"`))
	}
	for _, tc := range []struct {
		name    string
		version string
		replies []reply
		do      func(c *Client) error
		want    string
	}{
		{"a version the client does not speak", November, []reply{handshake(`{"protocolVersion":"2025-03-26","capabilities":{},"serverInfo":{"name":"s"}}`)}, connect, `speaks "2025-03-26"`},
		{"a handshake without serverInfo", June, []reply{handshake(`{"protocolVersion":"2025-06-18","capabilities":{}}`)}, connect, "without serverInfo"},
		{"a refused notifications/initialized", June, []reply{handshake(`{"protocolVersion":"2025-06-18","capabilities":{},"serverInfo":{"name":"s"}}`), {status: 400}}, connect, "status 400"},
		{"a discovery without the version", Stateless, []reply{handshake(`{"resultType":"complete","supportedVersions":["2025-11-25"],"capabilities":{}}`)}, connect, "without naming it"},
		{"a result without its type", Stateless, []reply{handshake(`{"supportedVersions":["2026-07-28"],"capabilities":{}}`)}, connect, "resultType"},
		{"a tool twice", Stateless, []reply{page(1, `,"nextCursor":"2"`, tool("a", `{"type":"object"}`)), page(2, "", tool("a", `{"type":"object"}`))}, list, `a tool "a" twice`},
		{"a tool without an input schema", Stateless, []reply{page(1, "", `{"name":"a"}`)}, list, "input schema"},
		{"a tool whose input is no object", Stateless, []reply{page(1, "", tool("a", `{"type":"string"}`))}, list, "input schema"},
		{"pages without an end", Stateless, endless, list, "pages"},
		{"a result of a call without content", Stateless, []reply{handshake(`{"resultType":"complete"}`)}, func(c *Client) error {
			_, err := c.Call(t.Context(), "a", nil)
			return err
		}, "tools/call"},
		{"an answer to a notification", Stateless, []reply{{status: 202, body: "{}"}}, func(c *Client) error { return c.Notify(t.Context(), "notifications/x", nil) }, "status 202"},
		{"no stream", June, []reply{{status: 405}}, func(c *Client) error {
			_, err := c.Listen(t.Context(), "")
			return err
		}, "status 405"},
		{"a stream of another type", June, []reply{answer("{}")}, func(c *Client) error {
			_, err := c.Listen(t.Context(), "")
			return err
		}, "status 200"},
		{"a session the client cannot end", June, []reply{{status: 405}}, func(c *Client) error { return c.End(t.Context()) }, "status 405"},
		{"an answer without an end", Stateless, []reply{answer(strings.Repeat(" ", maxBody+1))}, list, "more than"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			c, _ := client(tc.version, tc.replies...)
			if err := tc.do(c); err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Errorf("error = %v, want one with %q", err, tc.want)
			}
		})
	}
}

// TestHost sends the requests to the address of URL under another name.
func TestHost(t *testing.T) {
	s := &server{replies: []reply{{status: 202}}}
	c := New(Options{HTTP: &http.Client{Transport: s}, URL: "https://127.0.0.1:8443/mcp", Host: "mcp.example", Version: Stateless})
	if err := c.Notify(t.Context(), "notifications/x", nil); err != nil {
		t.Fatal(err)
	}
	if !strings.HasPrefix(s.lines[0], "POST mcp.example [") {
		t.Errorf("the server got %s, want the authority mcp.example", s.lines[0])
	}
}

// TestStream reads the events of a stream one by one.
func TestStream(t *testing.T) {
	c, _ := connected(t, reply{status: 200, media: "text/event-stream", body: "id: 1\ndata:\n\n: a comment\n\nid: 2\n\nevent: message\r\ndata: a\r\ndata:b\r\n\r\ndata: c"})
	s, err := c.Listen(t.Context(), "")
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = s.Close() }()
	for _, want := range []Event{{ID: "1"}, {Type: "message", Data: "a\nb"}} {
		if got, err := s.Next(); err != nil || got != want {
			t.Fatalf("Next = %+v, %v, want %+v", got, err, want)
		}
	}
	if got, err := s.Next(); !errors.Is(err, io.ErrUnexpectedEOF) {
		t.Errorf("Next = %+v, %v, want io.ErrUnexpectedEOF for an event without an end", got, err)
	}
}
