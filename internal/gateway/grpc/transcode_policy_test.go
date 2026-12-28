// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package grpc_test

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"net/http"
	"slices"
	"strings"
	"testing"

	"github.com/ravindu-rev/ruralz/internal/filter"
	"github.com/ravindu-rev/ruralz/internal/phase"
	"github.com/ravindu-rev/ruralz/internal/testkit/mockgrpc"
)

// looks returns a hook that notes in saw what message each Phase of the Policy who has.
func looks(saw *notes, who string) hook {
	return func(ctx context.Context, ph phase.Phase, x filter.Exchange) filter.Result {
		m := x.Message()
		body := "no body"
		switch b, err := m.Body(ctx); {
		case err == nil:
			body = string(b)
		case !errors.Is(err, filter.ErrNotAvailable):
			return filter.Undecided("", err)
		}
		line := m.Path()
		if m.Status() != 0 {
			line = fmt.Sprint(m.Status())
		}
		saw.add(fmt.Sprintf("%s %v: %s, %s, %s", who, ph, line, m.Header().Get("Content-Type"), body))
		return filter.Next()
	}
}

// TestTranscodedPhases: the Policies of the Gateway and the Route have the HTTP messages
// of the client, and those of the Upstream the messages of the call in their JSON form.
// The Phases are those of a request with one response, so nothing is a chunk
// (docs/architecture/07-multi-protocol.md "HTTP/JSON transcoding and reflection").
func TestTranscodedPhases(t *testing.T) {
	var saw notes
	s := serve(t, mockgrpc.Unary(func(_ *mockgrpc.Call, m []byte) ([]byte, error) { return []byte(string(m) + item("", 9)), nil }))
	b := rest(t, attached("route"), s.Addr())
	b.docs[0] = upstreamDoc("shop", described(storeOf(t, storeProto))+attached("leg"), s.Addr())
	b.gateway = attached("gateway")
	client := []phase.Phase{phase.OnRequestHeaders, phase.OnRequestBody, phase.OnRoute, phase.OnChunk, phase.OnResponse}
	b = b.hooked("gateway", "", looks(&saw, "gateway"), client...).hooked("route", "", looks(&saw, "route"), client...)
	b = b.hooked("leg", "", looks(&saw, "leg"), phase.OnUpstreamRequest, phase.OnUpstreamResponseHeaders, phase.OnUpstreamResponseBody, phase.OnChunk)
	n := newNode(t, b)
	for _, w := range n.wires() {
		t.Run(w.name, func(t *testing.T) {
			a := w.content(t, http.MethodPut, "/v1/items/pen", mediaJSON, `{"count": 7}`)
			if want := `{"count":"9","name":"pen"}`; a.status != http.StatusOK || a.body != want {
				t.Fatalf("the answer is %+v, want 200 with %s", a, want)
			}
			want := []string{
				`gateway onRequestHeaders: /v1/items/pen, application/json, no body`,
				`route onRequestHeaders: /v1/items/pen, application/json, no body`,
				`gateway onRequestBody: /v1/items/pen, application/json, {"count": 7}`,
				`route onRequestBody: /v1/items/pen, application/json, {"count": 7}`,
				`gateway onRoute: /v1/items/pen, application/json, {"count": 7}`,
				`route onRoute: /v1/items/pen, application/json, {"count": 7}`,
				`leg onUpstreamRequest: /shop.v1.Store/Set, application/json, {"count":"7","name":"pen"}`,
				`leg onUpstreamResponseHeaders: 200, application/grpc+proto, no body`,
				`leg onUpstreamResponseBody: 200, application/json, {"count":"9","name":"pen"}`,
				`route onResponse: 200, application/json, {"count":"9","name":"pen"}`,
				`gateway onResponse: 200, application/json, {"count":"9","name":"pen"}`,
			}
			if g := saw.take(); !slices.Equal(g, want) {
				t.Errorf("the Policies saw\n%s\nwant\n%s", strings.Join(g, "\n"), strings.Join(want, "\n"))
			}
		})
	}
}

// TestTranscodedFields: a header field that a Policy sets in any Phase before an attempt
// goes to the Upstream, in both directions, since the leg takes the header section that
// onRoute leaves (docs/architecture/07-multi-protocol.md "HTTP/JSON transcoding and
// reflection").
func TestTranscodedFields(t *testing.T) {
	before := []phase.Phase{phase.OnRequestHeaders, phase.OnRequestBody, phase.OnRoute}
	want := []string{"client", "onRequestHeaders", "onRequestBody", "onRoute", "onUpstreamRequest"}
	sets := func(_ context.Context, ph phase.Phase, x filter.Exchange) filter.Result {
		x.Message().Header().Add("X-Set", ph.String())
		return filter.Next()
	}
	of := func(b bundle, upstream string) bundle {
		b.docs[0] = upstream
		return b.hooked("route", "", sets, before...).hooked("leg", "", sets, phase.OnUpstreamRequest)
	}
	more := described(storeOf(t, storeProto)) + attached("leg")
	fields := http.Header{"X-Set": {"client"}, "Content-Type": {mediaJSON}}
	t.Run("a request that becomes a call", func(t *testing.T) {
		var got notes
		s := serve(t, mockgrpc.Unary(func(c *mockgrpc.Call, m []byte) ([]byte, error) {
			got.add(c.Metadata["x-set"]...)
			return m, nil
		}))
		n := newNode(t, of(rest(t, attached("route"), s.Addr()), upstreamDoc("shop", more, s.Addr())))
		a := n.plain(1).send(t, http.MethodPut, "/v1/items/pen", strings.NewReader("{}"), fields)
		if set := got.take(); a.status != http.StatusOK || !slices.Equal(set, want) {
			t.Errorf("the answer is %+v, and the Upstream got x-set: %q, want 200 and %q", a, set, want)
		}
	})
	t.Run("a call that becomes a request", func(t *testing.T) {
		var got notes
		addr := api(t, func(w http.ResponseWriter, r *http.Request) {
			got.add(r.Header["X-Set"]...)
			answers(http.StatusOK, http.Header{"Content-Type": {mediaJSON}}, "{}")(w, r)
		})
		n := newNode(t, of(calls(t, attached("route"), addr), apiDoc("api", more, addr)))
		for _, p := range n.pairs() {
			r := p.w.client(p.p).call(within(t), storeSet, unaryKind, http.Header{"X-Set": {"client"}}, item("pen", 7))
			if set := got.take(); r.err != nil || !slices.Equal(set, want) {
				t.Errorf("the call in %s ended with %v, and the API got X-Set: %q, want a reply and %q", p, r, set, want)
			}
		}
	})
}

// TestTranscodedTransforms: what a Policy of the Route makes of a request, its path and
// its query included, is what the HTTP rules read, and it changes a response as the
// client gets it. A Policy of the Upstream changes the message of the call and that of
// the reply.
func TestTranscodedTransforms(t *testing.T) {
	var got notes
	s := serve(t, mockgrpc.Unary(func(c *mockgrpc.Call, m []byte) ([]byte, error) {
		got.add(c.Procedure, string(m))
		if c.Procedure == storeRead {
			return []byte(httpBody("text/plain", "a pen")), nil
		}
		return m, nil
	}))
	for _, tc := range []struct {
		name string
		// route and upstream are the type and the config of the Policy of the Route and
		// of the Upstream.
		route, upstream      [2]string
		method, target, body string
		procedure, message   string
		want                 string
	}{
		{
			name: "the path", route: [2]string{"transform.request", `{set: [{target: path, valueExpression: '"/v1/stock/" + request.headers["x-item"] + "/7"'}]}`},
			method: http.MethodGet, target: "/v1/items/pen", procedure: storeGet, message: item("ink", 7), want: `{"name":"ink","count":"7"}`,
		},
		{
			name: "the query", route: [2]string{"transform.request", `{set: [{target: query, name: count, valueExpression: '"7"'}], remove: [{target: query, name: utm}]}`},
			method: http.MethodGet, target: "/v1/items/pen?utm=a&count=1&tags=b", procedure: storeGet, message: item("pen", 7) + "\x22\x01b", want: `{"name":"pen","count":"7","tags":["b"]}`,
		},
		{
			name: "the body", route: [2]string{"transform.request", `{body: '{"name": request.body.name + "s"}'}`},
			method: http.MethodPost, target: "/v1/items", body: `{"name":"pen","count":1}`, procedure: storeAdd, message: item("pens", 0), want: `{"name":"pens"}`,
		},
		{
			name: "a part of the body", route: [2]string{"transform.request", `{set: [{target: body, name: count, valueExpression: '"7"'}], remove: [{target: body, name: tags}]}`},
			method: http.MethodPut, target: "/v1/items/pen", body: `{"tags":["a"]}`, procedure: storeSet, message: item("", 7) + item("pen", 0), want: `{"count":"7","name":"pen"}`,
		},
		{
			name: "the message", upstream: [2]string{"transform.request", `{body: '{"name": request.body.name + "s", "count": size(request.path)}'}`},
			method: http.MethodPut, target: "/v1/items/pen", body: `{"count":1}`, procedure: storeSet, message: item("", int64(len(storeSet))) + item("pens", 0), want: `{"count":"18","name":"pens"}`,
		},
		{
			name: "the procedure", upstream: [2]string{"transform.request", `{set: [{target: path, valueExpression: '"` + storeTry + `"'}]}`},
			method: http.MethodGet, target: "/v1/items/pen", procedure: storeTry, message: item("pen", 0), want: `{"name":"pen"}`,
		},
		{
			name: "the response", route: [2]string{"transform.response", `{set: [{target: body, name: color, valueExpression: '"red " + response.body.name'}]}`},
			method: http.MethodGet, target: "/v1/items/pen", procedure: storeGet, message: item("pen", 0), want: `{"name":"pen","color":"red pen"}`,
		},
		{
			name: "the reply", upstream: [2]string{"transform.response", `{set: [{target: body, name: count, valueExpression: '"8"'}]}`},
			method: http.MethodGet, target: "/v1/items/pen", procedure: storeGet, message: item("pen", 0), want: `{"name":"pen","count":"8"}`,
		},
		{
			name: "a reply that is a file", upstream: [2]string{"transform.response", `{body: '{"contentType": "a/b", "data": response.body.data}'}`},
			method: http.MethodGet, target: "/v1/files/a", procedure: storeRead, message: item("a", 0), want: "a pen",
		},
		{
			name: "both", route: [2]string{"transform.response", `{body: '{"is": response.body.name}'}`}, upstream: [2]string{"transform.response", `{body: '{"name": response.body.name + "s"}'}`},
			method: http.MethodGet, target: "/v1/items/pen", procedure: storeGet, message: item("pen", 0), want: `{"is":"pens"}`,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			b := rest(t, "", s.Addr())
			if p := tc.route; p[0] != "" {
				b.docs[1] = restRoute("rest", "{path: {prefix: /v1}}", "shop", attached("route"))
				b = b.with(policyDoc("route", p[0], p[1], ""))
			}
			if p := tc.upstream; p[0] != "" {
				b.docs[0] = upstreamDoc("shop", described(storeOf(t, storeProto))+attached("leg"), s.Addr())
				b = b.with(policyDoc("leg", p[0], p[1], ""))
			}
			n := newNode(t, b)
			h := http.Header{"X-Item": {"ink"}}
			if tc.body != "" {
				h.Set("Content-Type", mediaJSON)
			}
			a := n.plain(1).send(t, tc.method, tc.target, strings.NewReader(tc.body), h)
			if a.status != http.StatusOK || a.body != tc.want {
				t.Errorf("the answer is %+v, want 200 with %s", a, tc.want)
			}
			if g := got.take(); !slices.Equal(g, []string{tc.procedure, tc.message}) {
				t.Errorf("the Upstream got %q, want %s with %q", g, tc.procedure, tc.message)
			}
		})
	}
}

// TestTranscodedChecks: a check of the Route has the request of the client, with the
// parameters of the Route's own path and the client's body, and its refusal is a problem
// document.
func TestTranscodedChecks(t *testing.T) {
	s := serve(t, mockgrpc.Echo)
	for _, tc := range []struct {
		name, typ, config string
		status            int
		code              string
	}{
		{name: "a rule", typ: "authz.cel", config: `{rule: 'request.method == "PUT" && request.path == "/v1/items/pen" && request.pathParams.id == "pen" && request.query.a == "b" && request.body.count == 7'}`, status: 200},
		{name: "a rule that refuses", typ: "authz.cel", config: `{rule: 'request.path == "/shop.v1.Store/Set"'}`, status: 403, code: "RZ-AUTH-010"},
		{name: "a schema", typ: "validation.json-schema", config: `{schema: {type: object, properties: {count: {type: integer}}, additionalProperties: false}}`, status: 200},
		{name: "a schema that refuses", typ: "validation.json-schema", config: `{schema: {type: object, properties: {count: {type: string}}}}`, status: 400, code: "RZ-RT-009"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			b := rest(t, "", s.Addr()).with(policyDoc("check", tc.typ, tc.config, ""), policyDoc("strip", "transform.request", `{remove: [{target: query, name: a}]}`, ""))
			b.docs[1] = restRoute("rest", `{path: {template: "/v1/items/{id}"}}`, "shop", attached("check", "strip"))
			before := s.Calls()
			a := newNode(t, b).plain(1).content(t, http.MethodPut, "/v1/items/pen?a=b", mediaJSON, `{"count": 7}`)
			if a.status != tc.status {
				t.Errorf("the answer is %+v, want %d", a, tc.status)
			}
			if tc.code == "" {
				if want := `{"count":"7","name":"pen"}`; a.body != want {
					t.Errorf("the answer is %s, want %s", a.body, want)
				}
				return
			}
			if d := a.problem(t); d.Code != tc.code || s.Calls() != before {
				t.Errorf("the answer is %s after %d calls of the Upstream, want %s and none", d.Code, s.Calls()-before, tc.code)
			}
		})
	}
}

// TestTranscodedPolicyAnswers: a Policy of the Route that answers a request itself does
// it as on any Route with HTTP criteria. One of the Upstream answers the call: its
// success has the JSON form of the reply as body and becomes the response that the reply
// has, and a grpc-status is the status of the call. Any other answer stands
// (docs/architecture/07-multi-protocol.md "Policies on calls").
func TestTranscodedPolicyAnswers(t *testing.T) {
	s := serve(t, mockgrpc.Echo)
	header := func(more ...string) http.Header {
		h := http.Header{"X-Policy": {"hook"}}
		for pair := range slices.Chunk(more, 2) {
			h.Set(pair[0], pair[1])
		}
		return h
	}
	for _, tc := range []struct {
		name, target string
		res          filter.Response
		// route and upstream are what the client gets when the Policy is attached there:
		// the status, the content type and the body.
		route, upstream [3]string
		// code is that of the answer that the Node puts in the place of one that is no
		// reply.
		code string
	}{
		{
			name: "a message", target: "/v1/items/pen", res: filter.Response{Status: 200, Header: header("Content-Type", mediaJSON), Body: []byte(` {"name": "ink", "count": 3}`)},
			route: [3]string{"200", mediaJSON, ` {"name": "ink", "count": 3}`}, upstream: [3]string{"200", mediaJSON, `{"name":"ink","count":"3"}`},
		},
		{
			name: "another success", target: "/v1/items/pen", res: filter.Response{Status: 201, Header: header(), Body: []byte(`{}`)},
			route: [3]string{"201", "", `{}`}, upstream: [3]string{"201", mediaJSON, `{}`},
		},
		{
			name: "no body", target: "/v1/items/pen", res: filter.Response{Status: 200, Header: header(), Body: []byte{}},
			route: [3]string{"200", "", ""}, upstream: [3]string{"200", mediaJSON, `{}`},
		},
		{
			name: "a file", target: "/v1/files/a", res: filter.Response{Status: 200, Header: header("Content-Type", mediaJSON), Body: []byte(`{"contentType": "text/plain", "data": "YSBwZW4="}`)},
			route: [3]string{"200", mediaJSON, `{"contentType": "text/plain", "data": "YSBwZW4="}`}, upstream: [3]string{"200", "text/plain", "a pen"},
		},
		{
			name: "another body", target: "/v1/items/pen", res: filter.Response{Status: 200, Header: header("Content-Type", "text/html"), Body: []byte("<html>")},
			route: [3]string{"200", "text/html", "<html>"}, upstream: [3]string{"503", "application/problem+json", ""}, code: "RZ-RT-011",
		},
		{
			name: "a status of gRPC", target: "/v1/items/pen", res: filter.Response{Status: 200, Header: header("Grpc-Status", "11", "Grpc-Message", "too%20far"), Body: []byte{}},
			route: [3]string{"200", "", ""}, upstream: [3]string{"400", mediaJSON, `{"code":11,"message":"too far"}`},
		},
		{
			name: "a refusal", target: "/v1/items/pen", res: filter.Response{Status: 409, Header: header("Content-Type", "text/plain"), Body: []byte("no")},
			route: [3]string{"409", "text/plain", "no"}, upstream: [3]string{"409", "text/plain", "no"},
		},
		{
			name: "a choice", target: "/v1/items/pen", res: filter.Response{Status: 300, Header: header("Location", "/a"), Body: []byte{}},
			route: [3]string{"300", "", ""}, upstream: [3]string{"300", "", ""},
		},
		{
			name: "a code", target: "/v1/items/pen", res: filter.Response{Status: 429, Code: "RZ-RL-001", Header: header()},
			route: [3]string{"429", "application/problem+json", ""}, upstream: [3]string{"429", "application/problem+json", ""}, code: "RZ-RL-001",
		},
	} {
		for _, scope := range []struct {
			name string
			want [3]string
		}{{"the Route", tc.route}, {"the Upstream", tc.upstream}} {
			t.Run(tc.name+" of "+scope.name, func(t *testing.T) {
				b, ph := rest(t, attached("hook"), s.Addr()), phase.OnRequestHeaders
				if scope.name == "the Upstream" {
					b, ph = rest(t, "", s.Addr()), phase.OnUpstreamRequest
					b.docs[0] = upstreamDoc("shop", described(storeOf(t, storeProto))+attached("hook"), s.Addr())
				}
				n := newNode(t, b.hooked("hook", "", func(context.Context, phase.Phase, filter.Exchange) filter.Result {
					res := tc.res
					res.Header = maps.Clone(res.Header)
					return filter.Reply(&res)
				}, ph))
				for _, method := range []string{http.MethodGet, http.MethodHead} {
					a := n.plain(1).send(t, method, tc.target, nil, http.Header{})
					got := [3]string{fmt.Sprint(a.status), a.header.Get("Content-Type"), a.body}
					want := scope.want
					if method == http.MethodHead {
						want[2] = ""
					} else if want[1] == "application/problem+json" {
						if d := a.problem(t); d.Code != tc.code {
							t.Errorf("the answer is %s, want %s", d.Code, tc.code)
						}
						got[2] = ""
					}
					if got != want {
						t.Errorf("the answer to a %s is %q, want %q", method, got, want)
					}
					if replaced := scope.want[0] == "503"; (a.header.Get("X-Policy") == "hook") == replaced {
						t.Errorf("the header section is %v", a.header)
					}
					if a.header.Get("Grpc-Status") != "" && scope.name == "the Upstream" {
						t.Errorf("the header section %v holds the status of the call", a.header)
					}
				}
				if used := n.budget.Used(); used != 0 {
					t.Errorf("%d bytes are charged after the requests", used)
				}
			})
		}
	}
	if s.Calls() > 0 {
		t.Errorf("the Upstream got %d calls, want none", s.Calls())
	}
}
