// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package handler

import (
	"encoding/json"
	"maps"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"testing"

	"github.com/ravindu-rev/ruralz/internal/gateway/body"
	"github.com/ravindu-rev/ruralz/pkg/config/v1alpha1"
)

// Routes with a fixed operation as a Node serves them
// (docs/architecture/07-multi-protocol.md "Fixed operations").

// product is the operation of the Routes in this file, and productText its
// canonical text.
const (
	product     = "query GetProduct($id: ID!, $x: X) { product(id: $id, x: $x) { id name } }"
	productText = `query GetProduct($id:ID!$x:X){product(id:$id x:$x){id name}}`
)

// fixedRoute returns the Route rest on path /products/{id}, which runs product on
// the Upstream shop with these variables, for the value at target, and the spec
// lines extra.
func fixedRoute(variables map[string]string, target, extra string) string {
	out := "  match:\n    path:\n      template: \"/products/{id}\"\n  upstreams:\n    - name: shop\n  graphql:\n    operation:\n      document: \"" + product + "\"\n      variables:\n"
	for _, name := range slices.Sorted(maps.Keys(variables)) {
		text, _ := json.Marshal(variables[name])
		out += "        " + name + ": " + string(text) + "\n"
	}
	if target != "" {
		out += "      target: \"" + target + "\"\n"
	}
	return resource("Route", "rest", out+extra)
}

// byID is the variables of an operation that asks for the product in the path.
func byID() map[string]string { return map[string]string{"id": "request.pathParams.id"} }

// productRequest returns the body of the request that runs product with the
// variables.
func productRequest(variables string) string {
	return `{"query":"` + productText + `","operationName":"GetProduct","variables":` + variables + `}`
}

// TestFixedOperation covers the request that a fixed operation makes of a client's,
// and the response that the client gets: a POST to /graphql with the operation of
// the Bundle and nothing of the client's but the variables and the header fields
// that do not speak of its body or of a response, and the value at target under
// the header fields of a merged response.
func TestFixedOperation(t *testing.T) {
	n := newServed(t, nil, func(sent) reply {
		r := jsonReply(`{"data":{"product":{"id":"7","name":"Chair"}},"extensions":{"cost":1}}`)
		maps.Copy(r.header, http.Header{
			"Cache-Control": {"max-age=60, stale-while-revalidate=5"}, "Vary": {"Accept-Language"}, "Etag": {`"v1"`}, "Set-Cookie": {"a=b"}, "X-Internal": {"1"},
		})
		return r
	})
	n.apply(nil, edge(""), graphUpstream("shop", ""), fixedRoute(byID(), "product", ""))
	for _, tt := range []struct {
		method, body, answer string
	}{
		{http.MethodGet, "", `{"id":"7","name":"Chair"}`},
		{http.MethodHead, "", ""},
		{http.MethodPost, "the client's own", `{"id":"7","name":"Chair"}`},
		{http.MethodDelete, "", `{"id":"7","name":"Chair"}`},
	} {
		t.Run(tt.method, func(t *testing.T) {
			r := n.request(tt.method, "/products/a%20%22b?tenant=evil&query={secret}", tt.body,
				"Accept", "text/html", "Accept-Encoding", "gzip", "Accept-Language", "de", "Authorization", "Bearer t",
				"Content-Type", "text/plain", "Content-Language", "de", "Content-Digest", "sha-256=:x:", "Digest", "sha-256=x",
				"If-None-Match", `"v1"`, "If-Modified-Since", "Thu, 01 Oct 2026 12:00:00 GMT", "If-Match", "*", "Range", "bytes=0-1")
			res := n.do(r)
			if res.Code != http.StatusOK || res.Body.String() != tt.answer {
				t.Fatalf("answered %d %q, want 200 %q", res.Code, res.Body, tt.answer)
			}
			want := http.Header{
				"Content-Type": {"application/json"}, "Content-Length": {"25"},
				"Cache-Control": {"private, max-age=60, stale-while-revalidate=5"}, "Vary": {"Accept-Language"},
			}
			for name, vs := range want {
				if got := res.Header()[name]; !slices.Equal(got, vs) {
					t.Errorf("%s = %q, want %q", name, got, vs)
				}
			}
			for _, name := range []string{"Etag", "Set-Cookie", "X-Internal", "Ruralz-Partial"} {
				if got := res.Header()[name]; got != nil {
					t.Errorf("%s = %q, want none", name, got)
				}
			}

			got := n.one()
			if got.method != http.MethodPost || got.host != "shop.example:4000" || got.uri != "/graphql" {
				t.Errorf("sent %s %s to %s, want POST /graphql", got.method, got.uri, got.host)
			}
			if want := productRequest(`{"id":"a \"b"}`); got.body != want || got.length != int64(len(want)) {
				t.Errorf("sent %q of length %d, want %q", got.body, got.length, want)
			}
			for name, want := range map[string]string{
				"Content-Type": "application/json", "Accept": "application/graphql-response+json, application/json;q=0.9",
				"Accept-Encoding": "identity", "Accept-Language": "de", "Authorization": "Bearer t",
			} {
				if vs := got.header[name]; len(vs) != 1 || vs[0] != want {
					t.Errorf("sent %s = %q, want %q", name, vs, want)
				}
			}
			for _, name := range []string{"Content-Language", "Content-Digest", "Digest", "If-None-Match", "If-Modified-Since", "If-Match", "Range"} {
				if vs := got.header[name]; vs != nil {
					t.Errorf("sent the client's %s = %q", name, vs)
				}
			}
			if rec := n.last(); rec.Upstream != "shop" || rec.Endpoint != "shop.example:4000" || rec.Attempts != 1 {
				t.Errorf("the access record names %q at %q after %d attempts", rec.Upstream, rec.Endpoint, rec.Attempts)
			}
		})
	}
}

// TestFixedOperationVariables covers the variables of a fixed operation: each value
// goes on as the JSON that it is, and a request without a value for one is 502
// RZ-RT-015 before anything is sent.
func TestFixedOperationVariables(t *testing.T) {
	for _, tt := range []struct {
		name, expression string
		body             string
		want             string
	}{
		{"a string", `request.query["q"]`, "", `"a\"b"`},
		{"a number", `7`, "", `7`},
		{"a fraction", `2.5`, "", `2.5`},
		{"a truth value", `request.method == "POST"`, "", `true`},
		{"null", `null`, "", `null`},
		{"a list", `[1, "a", null]`, "", `[1,"a",null]`},
		{"an object", `{"b": 1, "a": {"c": request.host}}`, "", `{"a":{"c":"example.com"},"b":1}`},
		{"bytes", `b"\x00\xff"`, "", `"AP8="`},
		{"a duration", `duration("90s")`, "", `"90s"`},
		{"a time", `timestamp("2026-10-30T01:02:03Z")`, "", `"2026-10-30T01:02:03Z"`},
		{"a header field", `request.headers["x-region"]`, "", `"eu"`},
		{"the Consumer", `consumer == null`, "", `true`},
		{"the body", `request.body`, `{"b":1.50E+02,"a":["x"]}`, `{"a":["x"],"b":1.50E+02}`},
		{"a member of the body", `request.body.name`, `{"name":"Ada"}`, `"Ada"`},
		{"a body that is not JSON", `request.body`, "", `null`},

		{"a missing header field", `request.headers["x-none"]`, "", ""},
		{"a missing member", `request.body.none`, `{"name":"Ada"}`, ""},
		{"an infinity", `1.0 / 0.0`, "", ""},
		{"no number", `[0.0 / 0.0]`, "", ""},
		{"a type", `type(1)`, "", ""},
	} {
		t.Run(tt.name, func(t *testing.T) {
			n := newServed(t, nil, func(sent) reply { return jsonReply(`{"data":{"product":1}}`) })
			n.apply(nil, edge(""), graphUpstream("shop", ""), fixedRoute(map[string]string{"id": "request.pathParams.id", "x": tt.expression}, "product", ""))
			res := n.do(n.request(http.MethodPost, "/products/7?q=a%22b", tt.body, "Content-Type", "application/json", "X-Region", "eu"))
			if tt.want == "" {
				wantProblem(t, res, http.StatusBadGateway, "RZ-RT-015")
				if got := n.ups.take(); len(got) != 0 {
					t.Errorf("sent %+v", got)
				}
				return
			}
			if res.Code != http.StatusOK || res.Body.String() != "1" {
				t.Fatalf("answered %d %q", res.Code, res.Body)
			}
			if got, want := n.one().body, productRequest(`{"id":"7","x":`+tt.want+`}`); got != want {
				t.Errorf("sent %s, want %s", got, want)
			}
		})
	}
}

// TestFixedOperationBody covers the client's body of a fixed operation: read whole
// and held to strict JSON where a variable reads it, as the Policies have left it,
// and let alone where none does.
func TestFixedOperationBody(t *testing.T) {
	ok := func(sent) reply { return jsonReply(`{"data":{}}`) }
	reading := map[string]string{"id": "request.body.id"}

	n := newServed(t, nil, ok)
	s := n.apply(nil, edge(""), graphUpstream("shop", ""), fixedRoute(byID(), "", ""))
	if needs := s.Routes[0].Body; needs.RequestGate || needs.StrictJSON {
		t.Errorf("a Route whose variables leave the body alone needs %+v of it", needs)
	}
	if res := n.do(n.request(http.MethodPost, "/products/7", `{"id":1,"id":2}`, "Content-Type", "application/json")); res.Code != http.StatusOK {
		t.Errorf("a body that nobody reads is answered %d %s", res.Code, res.Body)
	}
	n.one()

	s = n.apply(nil, edge("  limits:\n    maxRequestBodyBytes: 64\n"), graphUpstream("shop", ""), fixedRoute(reading, "", ""))
	if needs := s.Routes[0].Body; !needs.RequestGate || !needs.StrictJSON {
		t.Errorf("a Route with a variable that reads the body needs %+v of it", needs)
	}
	for _, tt := range []struct {
		name, body string
		status     int
		code       string
	}{
		{"a name twice", `{"id":1,"id":2}`, http.StatusBadRequest, "RZ-RT-028"},
		{"no JSON", `{"id":`, http.StatusBadRequest, "RZ-RT-028"},
		{"over the limit", `{"id":"` + strings.Repeat("7", 64) + `"}`, http.StatusRequestEntityTooLarge, "RZ-RT-003"},
	} {
		wantProblem(t, n.do(n.request(http.MethodPost, "/products/7", tt.body, "Content-Type", "application/json")), tt.status, tt.code)
		if got := n.ups.take(); len(got) != 0 {
			t.Errorf("%s: sent %+v", tt.name, got)
		}
	}

	n.apply(nil, edge(""), graphUpstream("shop", ""),
		policy("rewrite", v1alpha1.PolicyTypeTransformRequest, `{"set":[{"target":"body","name":"id","valueExpression":"\"of the Policy\""}]}`, ""),
		fixedRoute(reading, "", attached("rewrite")))
	if res := n.do(n.request(http.MethodPost, "/products/7", `{"id":"of the client"}`, "Content-Type", "application/json")); res.Code != http.StatusOK {
		t.Fatalf("answered %d %s", res.Code, res.Body)
	}
	if got, want := n.one().body, productRequest(`{"id":"of the Policy"}`); got != want {
		t.Errorf("sent %s, want %s", got, want)
	}
}

// TestFixedOperationLongVariables covers what the variables of one request may
// take: a value many times as long as what the request brings is written as far as
// four times limits.maxRequestBodyBytes and no further, and the memory of each
// request goes back.
func TestFixedOperationLongVariables(t *testing.T) {
	n := newServed(t, nil, func(sent) reply { return jsonReply(`{"data":{}}`) })
	const limit = 32 << 10
	n.apply(nil, edge("  limits:\n    maxRequestBodyBytes: 32768\n"), graphUpstream("shop", ""),
		fixedRoute(map[string]string{"id": "1", "x": "request.body.at.map(i, request.body.note)"}, "", ""))
	ask := func(times, size int) (result, string) {
		note := strings.Repeat("n", size)
		at := strings.TrimSuffix(strings.Repeat("0,", times), ",")
		return n.do(n.request(http.MethodPost, "/products/7", `{"note":"`+note+`","at":[`+at+`]}`, "Content-Type", "application/json")), note
	}
	free := n.budget.Used()

	res, note := ask(3, 30<<10)
	if res.Code != http.StatusOK {
		t.Fatalf("answered %d %s", res.Code, res.Body)
	}
	if got, want := n.one().body, productRequest(`{"id":1,"x":["`+note+`","`+note+`","`+note+`"]}`); got != want {
		t.Errorf("sent %d bytes, want %d", len(got), len(want))
	}
	// Both values together are 1 byte under the bound here, on it, and 1 byte over it:
	// id takes what the eight notes and their marks leave.
	const (
		times = 8
		size  = 16380
		rest  = 4*limit - times*(size+len(`"",`)) - len(`[]`) + 1
	)
	for over, status := range map[int]int{-1: http.StatusOK, 0: http.StatusOK, 1: http.StatusRequestEntityTooLarge} {
		n.apply(nil, edge("  limits:\n    maxRequestBodyBytes: 32768\n"), graphUpstream("shop", ""),
			fixedRoute(map[string]string{"id": strings.Repeat("1", rest+over), "x": "request.body.at.map(i, request.body.note)"}, "", ""))
		res, _ := ask(times, size)
		if res.Code != status {
			t.Errorf("variables %d bytes over the bound are answered %d %s, want %d", over, res.Code, res.Body, status)
		}
		if status != http.StatusOK {
			wantProblem(t, res, status, "RZ-RT-003")
		}
		if got := len(n.ups.take()); (got == 1) != (status == http.StatusOK) {
			t.Errorf("%d bytes over the bound: %d requests sent", over, got)
		}
	}
	res, _ = ask(1000, 30<<10)
	wantProblem(t, res, http.StatusRequestEntityTooLarge, "RZ-RT-003")
	if used := n.budget.Used(); used != free {
		t.Errorf("%d bytes of the budget are taken after the requests, want %d", used, free)
	}
}

// TestFixedOperationResults covers the answer for each result of the operation.
func TestFixedOperationResults(t *testing.T) {
	respond := func(status int, contentType, body string) reply {
		r := reply{status: status, header: http.Header{}, body: body}
		if contentType != "" {
			r.header.Set("Content-Type", contentType)
		}
		return r
	}
	ok := jsonReply
	for _, tt := range []struct {
		name, target string
		answer       reply
		want         string
		partial      bool
		code         string
	}{
		{"all of data", "", ok(`{"data":{"product":{"id":"7"}}}`), `{"product":{"id":"7"}}`, false, ""},
		{"the media type of GraphQL over HTTP", "product.id", respond(200, "application/graphql-response+json; charset=utf-8", `{"data":{"product":{"id":"7"}}}`), `"7"`, false, ""},
		{"another 2xx", "product.id", respond(203, "application/json", `{"data":{"product":{"id":"7"}}}`), `"7"`, false, ""},
		{"a list", "product.*.id", ok(`{"data":{"product":[{"id":1},{"id":2}]}}`), `[1,2]`, false, ""},
		{"an element of a list", "product.1.id", ok(`{"data":{"product":[{"id":1},{"id":2}]}}`), `2`, false, ""},
		{"null", "product", ok(`{"data":{"product":null}}`), `null`, false, ""},
		{"nothing", "product", ok(`{"data":{}}`), `null`, false, ""},
		{"nothing in a value", "product.name", ok(`{"data":{"product":{"id":"7"}}}`), `null`, false, ""},
		{"no errors", "product", ok(`{"data":{"product":1},"errors":[]}`), `1`, false, ""},
		{"a value beside errors", "product", ok(`{"data":{"product":{"id":"7","name":null}},"errors":[{"message":"no name"}]}`), `{"id":"7","name":null}`, true, ""},
		{"a list beside errors", "product.*", ok(`{"data":{"product":[1,null]},"errors":[{"message":"x"}]}`), `[1,null]`, true, ""},

		{"null beside errors", "product", ok(`{"data":{"product":null},"errors":[{"message":"x"}]}`), "", false, "RZ-RT-015"},
		{"errors alone", "", ok(`{"errors":[{"message":"x"}]}`), "", false, "RZ-RT-015"},
		{"no GraphQL result", "", ok(`{"product":1}`), "", false, "RZ-RT-015"},
		{"a list for a result", "", ok(`[1]`), "", false, "RZ-RT-015"},
		{"a name twice", "", ok(`{"data":1,"data":2}`), "", false, "RZ-RT-015"},
		{"broken JSON", "", ok(`{"data":1`), "", false, "RZ-RT-015"},
		{"nothing at all", "", ok(``), "", false, "RZ-RT-015"},
		{"no content", "", respond(204, "", ""), "", false, "RZ-RT-015"},
		{"another media type", "", respond(200, "text/html", `{"data":1}`), "", false, "RZ-RT-015"},
		{"no media type", "", respond(200, "", `{"data":1}`), "", false, "RZ-RT-015"},
		{"over the limit", "", ok(`{"data":"` + strings.Repeat("d", 1024) + `"}`), "", false, "RZ-RT-015"},
		{"a refusal of the Upstream", "", respond(400, "application/graphql-response+json", `{"errors":[{"message":"x"}]}`), "", false, "RZ-UP-011"},
		{"a redirect", "", respond(302, "", ""), "", false, "RZ-UP-011"},
		{"not modified", "", respond(304, "", ""), "", false, "RZ-UP-011"},
		{"a failure of the Upstream", "", respond(500, "application/json", `{"data":1}`), "", false, "RZ-UP-011"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			n := newServed(t, nil, func(sent) reply { return tt.answer })
			n.apply(nil, edge("  limits:\n    maxResponseBodyBytes: 1024\n"), graphUpstream("shop", ""), fixedRoute(byID(), tt.target, ""))
			free := n.budget.Used()
			res := n.get("/products/7")
			if tt.code != "" {
				wantProblem(t, res, http.StatusBadGateway, tt.code)
			} else {
				if res.Code != http.StatusOK || res.Body.String() != tt.want || res.Header().Get("Content-Type") != "application/json" {
					t.Errorf("answered %d %q of %q, want 200 %q", res.Code, res.Body, res.Header().Get("Content-Type"), tt.want)
				}
				if got := res.Header().Get("Ruralz-Partial"); (got == "true") != tt.partial {
					t.Errorf("Ruralz-Partial = %q, want it set: %t", got, tt.partial)
				}
			}
			if used := n.budget.Used(); used != free {
				t.Errorf("%d bytes of the budget are taken after the request, want %d", used, free)
			}
		})
	}
}

// TestFixedOperationRetries covers what is sent again, the same bytes each time
// (docs/architecture/09-traffic-management-and-resilience.md "Retries"). What goes out is
// a POST whatever the client's method is, and the operation decides: by default a query is
// repeated after a 503, and a mutation is not, for a client whose own method may be
// repeated as well. The retryOn of an Upstream reads the method of what goes out.
func TestFixedOperationRetries(t *testing.T) {
	query, queryText := fixedRoute(byID(), "", ""), productRequest(`{"id":"7"}`)
	mutation, mutationText := strings.Replace(query, "query GetProduct", "mutation GetProduct", 1), strings.Replace(queryText, "query GetProduct", "mutation GetProduct", 1)
	const byPost, byGet = "  retries:\n    retryOn: 'request.method == \"POST\" && response.status == 503'\n", "  retries:\n    retryOn: 'request.method == \"GET\"'\n"
	for _, tt := range []struct {
		name, route, text, method, upstream string
		sent, status                        int
	}{
		{"a query for a GET", query, queryText, http.MethodGet, "", 2, http.StatusOK},
		{"a query for a POST", query, queryText, http.MethodPost, "", 2, http.StatusOK},
		{"a mutation for a GET", mutation, mutationText, http.MethodGet, "", 1, http.StatusBadGateway},
		{"a mutation for a POST", mutation, mutationText, http.MethodPost, "", 1, http.StatusBadGateway},
		{"a mutation where the Upstream repeats a POST", mutation, mutationText, http.MethodGet, byPost, 2, http.StatusOK},
		{"a query where the Upstream repeats a GET alone", query, queryText, http.MethodGet, byGet, 1, http.StatusBadGateway},
	} {
		t.Run(tt.name, func(t *testing.T) {
			attempts := 0
			n := newServed(t, nil, func(sent) reply {
				if attempts++; attempts == 1 {
					return reply{status: http.StatusServiceUnavailable}
				}
				return jsonReply(`{"data":{}}`)
			})
			n.apply(nil, edge(""), graphUpstream("shop", tt.upstream), tt.route)
			res := n.do(n.request(tt.method, "/products/7", ""))
			got := n.ups.take()
			if res.Code != tt.status || len(got) != tt.sent {
				t.Fatalf("answered %d %s after %d requests, want %d after %d", res.Code, res.Body, len(got), tt.status, tt.sent)
			}
			for _, s := range got {
				if s.method != http.MethodPost || s.body != tt.text {
					t.Errorf("sent %s %q, want the POST of %q", s.method, s.body, tt.text)
				}
			}
		})
	}
}

// TestFixedOperationUpstreamPolicies covers the Policies of the Upstream: they see
// the request that the Node has worded and none of the client's, change its path and
// its body, and their refusal is the answer.
func TestFixedOperationUpstreamPolicies(t *testing.T) {
	n := newServed(t, nil, func(sent) reply { return jsonReply(`{"data":{"product":1}}`) })
	route := fixedRoute(map[string]string{"id": "request.body.id"}, "product", "")
	move := policy("move", v1alpha1.PolicyTypeTransformRequest,
		`{"set":[{"target":"path","valueExpression":"\"/api\" + request.path"},{"target":"body","name":"extensions","valueExpression":"{\"method\": request.method, \"operation\": request.body.operationName, \"tenant\": request.query.size()}"},{"target":"query","name":"tenant","valueExpression":"\"acme\""}]}`, "")
	n.apply(nil, edge(""), graphUpstream("shop", attached("move")), move, route)
	ask := func() result {
		return n.do(n.request(http.MethodPost, "/products/7?q=1", `{"id":5}`, "Content-Type", "application/json"))
	}
	if res := ask(); res.Code != http.StatusOK || res.Body.String() != "1" {
		t.Fatalf("answered %d %s", res.Code, res.Body)
	}
	got := n.one()
	want := strings.TrimSuffix(productRequest(`{"id":5}`), "}") + `,"extensions":{"method":"POST","operation":"GetProduct","tenant":0}}`
	if got.uri != "/api/graphql?tenant=acme" || got.body != want {
		t.Errorf("sent %s %s, want /api/graphql?tenant=acme %s", got.uri, got.body, want)
	}

	n.apply(nil, edge(""), graphUpstream("shop", attached("move", "region")), move, route,
		policy("region", v1alpha1.PolicyTypeTransformRequest, `{"set":[{"target":"header","name":"X-Region","valueExpression":"request.headers[\"x-region\"]"}]}`, ""))
	wantProblem(t, ask(), http.StatusServiceUnavailable, "RZ-RT-011")
	if got := n.ups.take(); len(got) != 0 {
		t.Errorf("a refused leg sent %+v", got)
	}
}

// TestFixedOperationWithoutBudget covers a Node without memory for the variables:
// 503 RZ-RT-004.
func TestFixedOperationWithoutBudget(t *testing.T) {
	n := newServed(t, nil, func(sent) reply { return jsonReply(`{"data":{}}`) })
	n.apply(nil, edge(""), graphUpstream("shop", ""), fixedRoute(byID(), "", ""))
	var taken body.Account
	taken.Bind(n.budget, body.Gate, 0)
	for taken.Reserve(body.Increment) == nil { //nolint:revive // the loop spends what gates may take
	}
	wantProblem(t, n.get("/products/7"), http.StatusServiceUnavailable, "RZ-RT-004")
	if got := n.ups.take(); len(got) != 0 {
		t.Errorf("sent %+v", got)
	}
	taken.ReleaseAll()
	if res := n.get("/products/7"); res.Code != http.StatusOK {
		t.Errorf("answered %d %s once there is memory", res.Code, res.Body)
	}
}

// TestFixedOperationUpgrade covers a WebSocket upgrade on a Route with a fixed
// operation, which has no session to give: 400 RZ-RT-023.
func TestFixedOperationUpgrade(t *testing.T) {
	n := newServed(t, nil, answered)
	n.apply(nil, edge(""), graphUpstream("shop", ""), fixedRoute(byID(), "", ""))
	r := httptest.NewRequestWithContext(t.Context(), http.MethodGet, "/products/7", http.NoBody)
	r.Header = http.Header{"Connection": {"Upgrade"}, "Upgrade": {"websocket"}, "Sec-Websocket-Version": {"13"}, "Sec-Websocket-Key": {"dGhlIHNhbXBsZSBub25jZQ=="}}
	wantProblem(t, n.do(r), http.StatusBadRequest, "RZ-RT-023")
	if got := n.ups.take(); len(got) != 0 {
		t.Errorf("sent %+v", got)
	}
}

// TestFixedOperationAsATool: a tool of an MCP Server runs a fixed operation with the
// arguments of its call, on an Upstream or on a supergraph. The token of the client is
// for the Policies of the Route alone, so no service gets it.
func TestFixedOperationAsATool(t *testing.T) {
	// The Route of a tool names a host, and this one lets in who has the token.
	named := func(route string) string {
		return strings.Replace(route, "  match:\n", "  match:\n    hosts: [api.example]\n", 1)
	}
	bearers := policy("bearers", v1alpha1.PolicyTypeAuthzCEL, `{"rule":"request.headers[\"authorization\"] == \"Bearer t\""}`, "")
	server := func(tool string) []string {
		return []string{
			bearers, resource("Route", "mcp", "  match:\n    path:\n      exact: /mcp\n"+attached("tools")),
			policy("tools", v1alpha1.PolicyTypeAIMCP, `{"serverName":"shop","tools":[`+tool+`]}`, ""),
		}
	}
	call := func(n *served, arguments, want string, sent ...string) {
		t.Helper()
		res := n.do(n.request(http.MethodPost, "/mcp", `{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"name":"get","arguments":`+arguments+`}}`,
			"Content-Type", "application/json", "Accept", "application/json, text/event-stream", "Mcp-Protocol-Version", "2025-06-18", "Authorization", "Bearer t"))
		text, _ := json.Marshal(want)
		if want := `{"jsonrpc":"2.0","id":1,"result":{"content":[{"type":"text","text":` + string(text) + `}],"isError":false}}`; res.Code != http.StatusOK || res.Body.String() != want {
			t.Errorf("a call with %s is answered %d %s, want %s", arguments, res.Code, res.Body, want)
		}
		got := n.ups.take()
		if len(got) != len(sent) {
			t.Fatalf("a call with %s sends %d requests, want %d: %+v", arguments, len(got), len(sent), got)
		}
		for i, s := range got {
			if !strings.Contains(s.body, sent[i]) || s.header["Authorization"] != nil {
				t.Errorf("a call with %s sends %s with the header fields %v, want one with %s and without the client's token", arguments, s.body, s.header, sent[i])
			}
		}
	}

	t.Run("on an Upstream", func(t *testing.T) {
		n := newServed(t, nil, func(sent) reply { return jsonReply(`{"data":{"product":{"id":"7"}}}`) })
		variables := byID()
		variables["x"] = "request.query.x"
		n.apply(nil, append(server(`{"name":"get","route":"rest","method":"POST","description":"One.","inputSchemaFrom":"openapi"}`),
			edge(""), graphUpstream("shop", ""), named(fixedRoute(variables, "product", attached("bearers"))))...)
		call(n, `{"id":"a/b","x":"y&z=1"}`, `{"id":"7"}`, productRequest(`{"id":"a/b","x":"y&z=1"}`))
	})
	t.Run("on a supergraph", func(t *testing.T) {
		l := newLibrary(t, nil)
		l.serveFixed(named(fixedLibrary(t, rated, byISBN(), "book", attached("bearers"))), "",
			server(`{"name":"get","route":"rest","method":"GET","description":"One.","inputSchemaFrom":"openapi"}`)...)
		call(l.served, `{"isbn":"1"}`, `{"title":"Notes","rating":4.5}`, `"variables":{"isbn":"1"}`, `"variables":{"representations":[{"__typename":"Book","isbn":"1"}]}`)
	})
}

// TestFixedOperationLabel covers the protocol of a request in the metrics: the
// client speaks HTTP, whatever its Route does with the request.
func TestFixedOperationLabel(t *testing.T) {
	n := newServed(t, nil, func(sent) reply { return jsonReply(`{"data":{}}`) })
	n.apply(nil, edge(""), graphUpstream("shop", ""), fixedRoute(byID(), "", ""))
	if res := n.get("/products/7"); res.Code != http.StatusOK {
		t.Fatalf("answered %d %s", res.Code, res.Body)
	}
	if got := n.last().Protocol; got != "http1" {
		t.Errorf("the access record's protocol is %q, want http1", got)
	}
}
