// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package grpc_test

import (
	"context"
	"errors"
	"io"
	"maps"
	"net/http"
	"slices"
	"strings"
	"sync/atomic"
	"testing"

	"connectrpc.com/connect"

	"github.com/ravindu-rev/ruralz/internal/filter"
	"github.com/ravindu-rev/ruralz/internal/phase"
)

// TestReversePhases: the Policies of the Gateway and the Route have the messages of the
// call in their JSON form, and those of the Upstream the request and the response of the
// API (docs/architecture/07-multi-protocol.md "Policies on calls").
func TestReversePhases(t *testing.T) {
	var saw notes
	const count = `{"name": "pen", "count": 9, "color": "red"}`
	b := calls(t, attached("route", "sizes"))
	b = b.with(policyDoc("sizes", "transform.response", `{set: [{target: header, name: x-fields, valueExpression: 'string(size(response.body))'}]}`, ""))
	b.docs[0] = apiDoc("api", described(storeOf(t, storeProto))+attached("leg"), api(t, answers(http.StatusCreated, http.Header{"Content-Type": {"application/json; charset=utf-8"}}, count)))
	b.gateway = attached("gateway")
	client := []phase.Phase{phase.OnRequestHeaders, phase.OnRequestBody, phase.OnRoute, phase.OnResponse}
	b = b.hooked("gateway", "", looks(&saw, "gateway"), client...).hooked("route", "", looks(&saw, "route"), client...)
	b = b.hooked("leg", "", looks(&saw, "leg"), phase.OnUpstreamRequest, phase.OnUpstreamResponseHeaders, phase.OnUpstreamResponseBody)
	n := newNode(t, b)
	for _, p := range n.pairs() {
		for _, codec := range []string{"proto", "json"} {
			t.Run(codec+" in "+p.String(), func(t *testing.T) {
				c, msg, want := p.w.client(p.p), item("pen", 7), item("pen", 9)
				if codec == "json" {
					c, msg, want = c.json(), `{"name": "pen", "count": 7}`, `{"name":"pen","count":"9"}`
				}
				if r := c.call(within(t), storeSet, unaryKind, nil, msg); r.err != nil || !slices.Equal(r.msgs, []string{want}) {
					t.Fatalf("the call ended with %v, want %q", r, want)
				}
				g := saw.take()
				// The header section says how the message came, until its body is there.
				media := p.p.media(codec, true)
				if media == "application/grpc+proto" {
					media = "application/grpc"
				}
				phases := []string{
					`gateway onRequestHeaders: /shop.v1.Store/Set, ` + media + `, no body`,
					`route onRequestHeaders: /shop.v1.Store/Set, ` + media + `, no body`,
					`gateway onRequestBody: /shop.v1.Store/Set, application/json, {"name":"pen","count":"7"}`,
					`route onRequestBody: /shop.v1.Store/Set, application/json, {"name":"pen","count":"7"}`,
					`gateway onRoute: /shop.v1.Store/Set, application/json, {"name":"pen","count":"7"}`,
					`route onRoute: /shop.v1.Store/Set, application/json, {"name":"pen","count":"7"}`,
					`leg onUpstreamRequest: /v1/items/pen, application/json, {"count":"7"}`,
					`leg onUpstreamResponseHeaders: 201, application/json; charset=utf-8, no body`,
					`leg onUpstreamResponseBody: 201, application/json; charset=utf-8, ` + count,
					`route onResponse: 200, application/json, {"name":"pen","count":"9"}`,
					`gateway onResponse: 200, application/json, {"name":"pen","count":"9"}`,
				}
				if !slices.Equal(g, phases) {
					t.Errorf("the Policies saw\n%s\nwant\n%s", strings.Join(g, "\n"), strings.Join(phases, "\n"))
				}
			})
		}
	}
}

// TestReverseTransforms: what a Policy of the Route makes of a message is what the HTTP
// rules read, and one that rewrites the path picks the method. A Policy of the Upstream
// changes the request and the response of the API.
func TestReverseTransforms(t *testing.T) {
	var got notes
	address := api(t, func(w http.ResponseWriter, r *http.Request) {
		got.request(t, r)
		w.Header().Set("Content-Type", mediaJSON)
		_, _ = io.WriteString(w, `{"name":"ink","price":3}`)
	})
	for _, tc := range []struct {
		name string
		// route and upstream are the type and the config of the Policy of the Route and
		// of the Upstream.
		route, upstream [2]string
		path, message   string
		line, body      string
		want            string
	}{
		{
			name: "the message", route: [2]string{"transform.request", `{body: '{"name": request.body.name + "s", "count": 8}'}`},
			path: storeSet, message: item("pen", 7), line: "PUT /v1/items/pens", body: `{"count":"8"}`, want: item("ink", 0),
		},
		{
			name: "the method", route: [2]string{"transform.request", `{set: [{target: path, valueExpression: '"` + storeAdd + `"'}]}`},
			path: storeSet, message: item("pen", 7), line: "POST /v1/items", body: `{"name":"pen","count":"7"}`, want: item("ink", 0),
		},
		{
			name: "a method without a rule", route: [2]string{"transform.request", `{set: [{target: path, valueExpression: '"` + storeGet + `"'}]}`},
			path: storeCount, message: item("pen", 7), line: "GET /v1/items/pen?count=7", want: item("ink", 0),
		},
		{
			name: "the request", upstream: [2]string{"transform.request", `{set: [{target: path, valueExpression: '"/v2" + request.path'}, {target: query, name: dry, valueExpression: '"1"'}, {target: body, name: by, valueExpression: 'request.method'}]}`},
			path: storeSet, message: item("pen", 7), line: "PUT /v2/v1/items/pen?dry=1", body: `{"count":"7","by":"PUT"}`, want: item("ink", 0),
		},
		{
			name: "the response", upstream: [2]string{"transform.response", `{set: [{target: body, name: count, valueExpression: 'response.body.price + 1'}]}`},
			path: storeSet, message: item("pen", 7), line: "PUT /v1/items/pen", body: `{"count":"7"}`, want: item("ink", 4),
		},
		{
			name: "the reply", route: [2]string{"transform.response", `{set: [{target: body, name: count, valueExpression: 'size(response.body)'}]}`},
			path: storeSet, message: item("pen", 7), line: "PUT /v1/items/pen", body: `{"count":"7"}`, want: item("ink", 1),
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			b := calls(t, "", address)
			if p := tc.route; p[0] != "" {
				b.docs[1] = restRoute("calls", "{grpc: {service: shop.v1.Store}}", "api", attached("route"))
				b = b.with(policyDoc("route", p[0], p[1], ""))
			}
			if p := tc.upstream; p[0] != "" {
				b.docs[0] = apiDoc("api", described(storeOf(t, storeProto))+attached("leg"), address)
				b = b.with(policyDoc("leg", p[0], p[1], ""))
			}
			n := newNode(t, b)
			for _, p := range every() {
				r := n.plain(2).client(p).call(within(t), tc.path, unaryKind, nil, tc.message)
				if r.err != nil || !slices.Equal(r.msgs, []string{tc.want}) {
					t.Errorf("the call in %s ended with %v, want %q", p, r, tc.want)
				}
				media := ""
				if tc.body != "" {
					media = mediaJSON
				}
				if g, want := got.take(), []string{tc.line, media, tc.body}; !slices.Equal(g, want) {
					t.Errorf("the API got %q in %s, want %q", g, p, want)
				}
			}
		})
	}
}

// TestReverseChecks: a check of the Route has the message of the call, and its refusal is
// the status that ends the call, before the API has a request.
func TestReverseChecks(t *testing.T) {
	var asked atomic.Int64
	address := api(t, func(w http.ResponseWriter, r *http.Request) {
		asked.Add(1)
		answers(http.StatusOK, http.Header{"Content-Type": {mediaJSON}}, `{"name":"ink"}`)(w, r)
	})
	for _, tc := range []struct {
		name, typ, config string
		code              connect.Code
		message           string
	}{
		{name: "a rule", typ: "authz.cel", config: `{rule: 'request.method == "POST" && request.path == "/shop.v1.Store/Set" && request.body.name == "pen" && request.body.count == "7"'}`},
		{name: "a rule that refuses", typ: "authz.cel", config: `{rule: 'request.path == "/v1/items/pen"'}`, code: connect.CodePermissionDenied, message: titled("RZ-AUTH-010")},
		{name: "a schema", typ: "validation.json-schema", config: `{schema: {type: object, properties: {name: {const: pen}, count: {const: "7"}}, additionalProperties: false}}`},
		{
			name: "a schema that refuses", typ: "validation.json-schema", config: `{schema: {type: object, properties: {count: {type: integer}}}}`,
			code: connect.CodeInvalidArgument, message: titled("RZ-RT-009") + ": ",
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			n := newNode(t, calls(t, attached("check"), address).with(policyDoc("check", tc.typ, tc.config, "")))
			for _, p := range n.pairs() {
				before := asked.Load()
				r := p.w.client(p.p).call(within(t), storeSet, unaryKind, nil, item("pen", 7))
				if tc.message == "" {
					if r.err != nil || !slices.Equal(r.msgs, []string{item("ink", 0)}) {
						t.Errorf("the call in %s ended with %v, want %q", p, r, item("ink", 0))
					}
					continue
				}
				if r.code != tc.code || !strings.HasPrefix(r.message, tc.message) || asked.Load() != before {
					t.Errorf("the call in %s ended with %v after %d requests of the API, want %v %q and none", p, r, asked.Load()-before, tc.code, tc.message)
				}
			}
		})
	}
}

// TestReversePolicyAnswers: a Policy of the Route that answers a call itself gives the
// JSON form of the reply. One of the Upstream knows the messages of the API, so its
// success is read as a response of that is. A grpc-status is the status of the call, and
// so is the one of any other HTTP status, whose body the client never gets
// (docs/architecture/07-multi-protocol.md "Policies on calls").
func TestReversePolicyAnswers(t *testing.T) {
	var asked atomic.Int64
	address := api(t, func(w http.ResponseWriter, r *http.Request) {
		asked.Add(1)
		answers(http.StatusOK, http.Header{"Content-Type": {mediaJSON}}, `{}`)(w, r)
	})
	type outcome struct {
		msg     string
		code    connect.Code
		message string
	}
	media := func(of string) http.Header { return http.Header{"Content-Type": {of}} }
	noReply := func(why string) outcome {
		return outcome{code: connect.CodeUnavailable, message: titled("RZ-RT-011") + ": a Policy answers with a body that is no reply of the method" + why}
	}
	for _, tc := range []struct {
		name, path string
		res        filter.Response
		// route and upstream are how the call ends when the Policy is attached there.
		route, upstream outcome
	}{
		{
			name: "a message", path: storeSet, res: filter.Response{Status: 200, Body: []byte(` {"name": "ink", "count": 3}`)},
			route: outcome{msg: item("ink", 3)}, upstream: outcome{msg: item("ink", 3)},
		},
		{
			name: "a member that no descriptor has", path: storeSet, res: filter.Response{Status: 201, Header: media(mediaJSON), Body: []byte(`{"name": "ink", "color": "red"}`)},
			route: noReply(""), upstream: outcome{msg: item("ink", 0)},
		},
		{
			name: "a field of the reply", path: storePack, res: filter.Response{Status: 200, Header: media(mediaJSON), Body: []byte(`[{"name": "lid"}]`)},
			route: noReply(""), upstream: outcome{msg: parts(item("lid", 0))},
		},
		{
			name: "a file", path: storeRead, res: filter.Response{Status: 200, Header: media("text/plain"), Body: []byte("a pen")},
			route: noReply(""), upstream: outcome{msg: httpBody("text/plain", "a pen")},
		},
		{
			name: "the form of a file", path: storeRead, res: filter.Response{Status: 200, Header: media(mediaJSON), Body: []byte(`{"data": "YQ=="}`)},
			route: outcome{msg: httpBody("", "a")}, upstream: outcome{msg: httpBody(mediaJSON, `{"data": "YQ=="}`)},
		},
		{name: "no body", path: storeSet, res: filter.Response{Status: 204, Body: []byte{}}},
		{
			name: "another body", path: storeSet, res: filter.Response{Status: 200, Header: media("text/html"), Body: []byte("<html>")},
			route: noReply(""), upstream: noReply(""),
		},
		{
			name: "a status of gRPC", path: storeSet, res: filter.Response{Status: 200, Header: http.Header{"Grpc-Status": {"11"}, "Grpc-Message": {"too%20far"}}, Body: []byte{}},
			route: outcome{code: connect.CodeOutOfRange, message: "too far"}, upstream: outcome{code: connect.CodeOutOfRange, message: "too far"},
		},
		{
			name: "a refusal", path: storeSet, res: filter.Response{Status: 409, Header: media("text/plain"), Body: []byte("no")},
			route: outcome{code: connect.CodeAborted, message: http.StatusText(http.StatusConflict)}, upstream: outcome{code: connect.CodeAborted, message: http.StatusText(http.StatusConflict)},
		},
		{
			name: "a status in JSON", path: storeSet, res: filter.Response{Status: 404, Header: media(mediaJSON), Body: []byte(`{"code": 5, "message": "no such item"}`)},
			route: outcome{code: connect.CodeNotFound, message: http.StatusText(http.StatusNotFound)}, upstream: outcome{code: connect.CodeNotFound, message: http.StatusText(http.StatusNotFound)},
		},
		{
			name: "a code", path: storeSet, res: filter.Response{Status: 429, Code: "RZ-RL-001"},
			route: outcome{code: connect.CodeResourceExhausted, message: titled("RZ-RL-001")}, upstream: outcome{code: connect.CodeResourceExhausted, message: titled("RZ-RL-001")},
		},
	} {
		for _, scope := range []struct {
			name string
			ph   phase.Phase
			want outcome
		}{
			{"the Route", phase.OnRequestHeaders, tc.route},
			{"the Upstream", phase.OnUpstreamRequest, tc.upstream},
		} {
			t.Run(tc.name+" of "+scope.name, func(t *testing.T) {
				b := calls(t, attached("hook"), address)
				if scope.ph != phase.OnRequestHeaders {
					b = calls(t, "", address)
					b.docs[0] = apiDoc("api", described(storeOf(t, storeProto))+attached("hook"), address)
				}
				n := newNode(t, b.hooked("hook", "", func(context.Context, phase.Phase, filter.Exchange) filter.Result {
					res := tc.res
					res.Header = http.Header{"X-Policy": {"hook"}}
					maps.Copy(res.Header, tc.res.Header)
					return filter.Reply(&res)
				}, scope.ph))
				for _, p := range n.pairs() {
					r := p.w.client(p.p).call(within(t), tc.path, unaryKind, nil, item("pen", 7))
					var msgs []string
					header := r.trailer
					if scope.want.code == 0 {
						msgs, header = []string{scope.want.msg}, r.header
					}
					if r.code != scope.want.code || r.message != scope.want.message || !slices.Equal(r.msgs, msgs) {
						t.Errorf("the call in %s ended with %v, want %q, %v %q", p, r, msgs, scope.want.code, scope.want.message)
					}
					want := []string{"hook"}
					if strings.HasPrefix(scope.want.message, titled("RZ-RT-011")) {
						// The answer is the Node's own.
						want = nil
					}
					if !slices.Equal(header["X-Policy"], want) {
						t.Errorf("the metadata of the answer in %s is %v, want %q of the Policy", p, header, want)
					}
					if rec := n.lastRecord(); rec.Status != int(scope.want.code) {
						t.Errorf("the access record has the status %d, want %d", rec.Status, scope.want.code)
					}
				}
				if used := n.budget.Used(); used != 0 {
					t.Errorf("%d bytes are charged after the calls", used)
				}
			})
		}
	}
	if asked.Load() > 0 {
		t.Errorf("the API got %d requests, want none", asked.Load())
	}
}

// TestReverseEvents: a response of the API that is a stream of events passes the Policies
// of its Upstream event by event, and the reply holds what they leave of it. One of them
// may end the stream, which is then the whole file, or end the call.
func TestReverseEvents(t *testing.T) {
	const events = "data: a\n\ndata: b\n\ndata: c\n\n"
	const media = "text/event-stream"
	address := api(t, answers(http.StatusOK, http.Header{"Content-Type": {media}}, events))
	seen := func(c filter.Chunk) error { return c.Replace([]byte(": seen\n" + string(c.Data()))) }
	for _, tc := range []struct {
		name string
		at   func(c filter.Chunk) error
		want string
		code connect.Code
		text string
	}{
		{name: "changed", at: seen, want: ": seen\ndata: a\n\n: seen\ndata: b\n\n: seen\ndata: c\n\n"},
		{name: "withheld", at: func(c filter.Chunk) error {
			if string(c.Data()) == "data: b\n\n" {
				return c.Replace(nil)
			}
			return nil
		}, want: "data: a\n\ndata: c\n\n"},
		{name: "ended", at: func(c filter.Chunk) error {
			if string(c.Data()) == "data: b\n\n" {
				c.End("")
			}
			return seen(c)
		}, want: ": seen\ndata: a\n\n: seen\ndata: b\n\n"},
		{name: "refused", at: func(c filter.Chunk) error {
			c.End("RZ-RL-001")
			return nil
		}, code: connect.CodeResourceExhausted, text: titled("RZ-RL-001")},
		{name: "undecided", at: func(filter.Chunk) error { return errors.New("no idea") }, code: connect.CodeUnavailable, text: "RZ-PLG-001: Bad Gateway"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			b := calls(t, "")
			b.docs[0] = apiDoc("api", described(storeOf(t, storeProto))+attached("hook"), address)
			n := newNode(t, b.hooked("hook", "  failureMode: closed\n", func(_ context.Context, _ phase.Phase, x filter.Exchange) filter.Result {
				if err := tc.at(x.Chunk()); err != nil {
					return filter.Undecided("", err)
				}
				return filter.Next()
			}, phase.OnChunk))
			for _, p := range n.pairs() {
				r := p.w.client(p.p).call(within(t), storeRead, unaryKind, nil, item("a", 0))
				var msgs []string
				if tc.code == 0 {
					msgs = []string{httpBody(media, tc.want)}
				}
				if r.code != tc.code || r.message != tc.text || !slices.Equal(r.msgs, msgs) {
					t.Errorf("the call in %s ended with %v, want %q, %v %q", p, r, msgs, tc.code, tc.text)
				}
			}
			if used := n.budget.Used(); used != 0 {
				t.Errorf("%d bytes are charged after the calls", used)
			}
		})
	}
}
