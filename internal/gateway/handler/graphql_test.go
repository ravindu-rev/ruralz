// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package handler

import (
	"context"
	"encoding/json"
	"errors"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"

	"github.com/ravindu-rev/ruralz/internal/filter"
	"github.com/ravindu-rev/ruralz/internal/gateway/handler/handlertest"
	gql "github.com/ravindu-rev/ruralz/internal/graphql"
	"github.com/ravindu-rev/ruralz/internal/httpfield"
	"github.com/ravindu-rev/ruralz/internal/phase"
	"github.com/ravindu-rev/ruralz/internal/telemetry/emit"
	"github.com/ravindu-rev/ruralz/internal/testkit/wspeer"
	"github.com/ravindu-rev/ruralz/pkg/config/v1alpha1"
)

// Routes to graphql Upstreams as a Node serves them
// (docs/architecture/07-multi-protocol.md "GraphQL"): the Bundle compiled, the
// Filters of the release in their chain, and what the leg sends.

// graphUpstream returns the graphql Upstream name with the spec lines extra.
func graphUpstream(name, extra string) string {
	return resource("Upstream", name, "  protocol: graphql\n  endpoints:\n    - address: \""+name+".example:4000\"\n"+extra)
}

// graphRoute returns the Route name on path /name to the graphql Upstream shop,
// with the spec lines extra.
func graphRoute(name, extra string) string {
	return resource("Route", name, "  match:\n    path:\n      exact: /"+name+"\n  upstreams:\n    - name: shop\n"+extra)
}

// operation is the request body of the operation document, with the further
// members rest.
func operation(document, rest string) string {
	b, _ := json.Marshal(document)
	return `{"query":` + string(b) + rest + `}`
}

// ask sends the GraphQL request body to target, with the header fields given as
// name and value.
func (n *served) ask(target, body string, fields ...string) result {
	n.t.Helper()
	r := httptest.NewRequestWithContext(n.t.Context(), http.MethodPost, target, strings.NewReader(body))
	r.Header.Set("Content-Type", "application/json")
	for i := 0; i+1 < len(fields); i += 2 {
		r.Header.Set(fields[i], fields[i+1])
	}
	return n.do(r)
}

// answered is the Upstream of a Node whose operations all have one result.
func answered(sent) reply { return jsonReply(`{"data":{"me":{"id":"1"}}}`) }

// wantRefused checks that res is a GraphQL result with one error of code, and
// that the access record of the last request has the code. It returns the message.
func (n *served) wantRefused(res result, status int, code string) string {
	n.t.Helper()
	var body struct {
		Data   any
		Errors []struct {
			Message    string
			Extensions struct{ Code string }
		}
	}
	if err := json.Unmarshal(res.Body.Bytes(), &body); err != nil || res.Code != status || len(body.Errors) != 1 || body.Errors[0].Extensions.Code != code {
		n.t.Fatalf("answered %d %q, want a GraphQL error %d %s", res.Code, res.Body.String(), status, code)
	}
	if ct := res.Header().Get("Content-Type"); ct != gql.MediaTypeJSON {
		n.t.Errorf("Content-Type = %q, want %s", ct, gql.MediaTypeJSON)
	}
	if got := n.ups.take(); len(got) != 0 {
		n.t.Errorf("a refused request reached the Upstream: %+v", got)
	}
	return body.Errors[0].Message
}

// writerFactory builds Filters that change the request with edit in each request
// Phase that they run in.
type writerFactory func(filter.Message)

// Build implements filter.Factory.
func (f writerFactory) Build(context.Context, filter.BuildEnv) (filter.Filter, error) {
	return filterFunc(func(_ context.Context, p phase.Phase, x filter.Exchange) filter.Result {
		if !p.IsResponse() {
			f(x.Message())
		}
		return filter.Next()
	}), nil
}

// TestGraphQLQueryString covers what goes to the Upstream beside the normalized
// request (docs/architecture/07-multi-protocol.md "Reading a document"), for a
// GET and for a POST through a served Route: every parameter that a Policy wrote,
// with the value that it wrote, whatever the client sent, and none that only the
// client sent.
func TestGraphQLQueryString(t *testing.T) {
	const document = "query{me{id}}"
	set := func(name, value string) string {
		return `{"set":[{"target":"query","name":"` + name + `","valueExpression":"\"` + value + `\""}]}`
	}
	for _, tt := range []struct {
		name string
		// transform is the config of a transform.request Policy, and write what
		// another Policy does; "" and nil for none.
		transform string
		write     writerFactory
		// client is what the client sends beside the request, and want what the
		// Upstream gets there.
		client, want string
	}{
		{"set to the value that the client sent", set("tenant", "acme"), nil, "tenant=acme", "tenant=acme"},
		{"set to another value", set("tenant", "acme"), nil, "tenant=evil", "tenant=acme"},
		{"set to one of the values that the client sent", set("tenant", "acme"), nil, "tenant=evil&tenant=acme", "tenant=acme"},
		{"set where the client sent another parameter", set("tenant", "acme"), nil, "debug=1", "tenant=acme"},
		{"set by the client's own value", `{"set":[{"target":"query","name":"page","valueExpression":"request.query[\"page\"]"}]}`, nil, "page=2&debug=1", "page=2"},
		{
			"added beside the client's value of the same name", "",
			func(m filter.Message) { m.EditQuery(httpfield.AddParam("tenant", "acme")) }, "tenant=acme&tenant=evil", "tenant=acme",
		},
		{"removed", `{"remove":[{"target":"query","name":"tenant"}]}`, nil, "tenant=evil&debug=1", ""},
		{
			"set and removed", "",
			func(m filter.Message) {
				m.EditQuery(httpfield.SetParam("tenant", "acme"), httpfield.SetParam("page", "1"), httpfield.RemoveParam("tenant"))
			}, "tenant=acme", "page=1",
		},
		{
			"a query string that a Policy replaces whole", "",
			func(m filter.Message) { m.SetRawQuery(m.RawQuery() + "&tenant=acme") }, "debug=1", "debug=1&tenant=acme",
		},
		{"a parameter that nobody touched", "", nil, "tenant=evil&debug=1", ""},
	} {
		t.Run(tt.name, func(t *testing.T) {
			policies, docs := []string{}, []string{edge(""), graphUpstream("shop", "")}
			if tt.transform != "" {
				policies = append(policies, "transform")
				docs = append(docs, policy("transform", v1alpha1.PolicyTypeTransformRequest, tt.transform, ""))
			}
			if tt.write != nil {
				policies = append(policies, "writer")
				docs = append(docs, policy("writer", v1alpha1.PolicyTypeHeaders, `{"request":{"remove":["x-none"]}}`, ""))
			}
			extra := ""
			if len(policies) > 0 {
				extra = attached(policies...)
			}
			n := newServed(t, map[v1alpha1.PolicyType]filter.Factory{v1alpha1.PolicyTypeHeaders: tt.write}, answered)
			n.apply(nil, append(docs, graphRoute("graphql", extra))...)

			if res := n.ask("/graphql?"+tt.client, operation(document, "")); res.Code != http.StatusOK {
				t.Fatalf("POST answered %d %s", res.Code, res.Body)
			}
			want := "/graphql"
			if tt.want != "" {
				want += "?" + tt.want
			}
			if got := n.one(); got.uri != want || got.body != operation(document, "") {
				t.Errorf("a POST with %q went on as %s with %s, want %s", tt.client, got.uri, got.body, want)
			}

			query := "query=" + url.QueryEscape(document)
			if res := n.get("/graphql?" + query + "&" + tt.client); res.Code != http.StatusOK {
				t.Fatalf("GET answered %d %s", res.Code, res.Body)
			}
			want = "/graphql?" + query
			if tt.want != "" {
				want += "&" + tt.want
			}
			if got := n.one(); got.uri != want || got.body != "" {
				t.Errorf("a GET with %q went on as %s with body %q, want %s", tt.client, got.uri, got.body, want)
			}
		})
	}
}

// TestGraphQLProtocol covers the protocol that a request of a GraphQL Route counts
// under (docs/architecture/10-observability.md "Naming and label rules"), in the
// access record and in ruralz_http_listener_requests_total: graphql for every one
// that its client sends an operation with, over any HTTP version and whatever comes
// of it. One that no Route was found for counts under its HTTP version, as one of
// a fixed operation does, whose client speaks plain HTTP and gets no session there.
func TestGraphQLProtocol(t *testing.T) {
	ask := func(path, body string) *http.Request {
		r := httptest.NewRequestWithContext(t.Context(), http.MethodPost, path, strings.NewReader(body))
		r.Header.Set("Content-Type", "application/json")
		return r
	}
	query, version, one := operation("query{me{id}}", ""), operation("{version}", ""), jsonReply(`{"data":{"version":"1"}}`)
	upgrade := func(path, key string) *http.Request {
		r := httptest.NewRequestWithContext(t.Context(), http.MethodGet, path, http.NoBody)
		r.Header = http.Header{"Connection": {"Upgrade"}, "Upgrade": {"websocket"}, "Sec-Websocket-Version": {"13"}, "Sec-Websocket-Key": {key}}
		return r
	}
	for _, tt := range []struct {
		name    string
		request *http.Request
		answer  reply
		status  int
		code    string
		// protocol and origin are the labels, altSvc the field that the client gets.
		protocol, origin int
		altSvc           string
	}{
		{"an operation over HTTP/1.1", ask("/graphql", query), jsonReply(`{"data":{}}`), http.StatusOK, "", emit.ProtoGraphQL, emit.OriginUpstream, `h3=":443"`},
		{"an operation over HTTP/2", overVersion(ask("/graphql", query), 2, 0), jsonReply(`{"data":{}}`), http.StatusOK, "", emit.ProtoGraphQL, emit.OriginUpstream, `h3=":443"`},
		{"an operation over HTTP/3", overVersion(ask("/graphql", query), 3, 0), jsonReply(`{"data":{}}`), http.StatusOK, "", emit.ProtoGraphQL, emit.OriginUpstream, ""},
		{"an operation that the checks refuse", ask("/graphql", operation("{me{", "")), reply{}, http.StatusBadRequest, "RZ-RT-033", emit.ProtoGraphQL, emit.OriginNode, `h3=":443"`},
		{"an Upstream that fails", ask("/graphql", query), reply{err: errors.New("reset")}, http.StatusBadGateway, "RZ-UP-007", emit.ProtoGraphQL, emit.OriginDependency, `h3=":443"`},
		{"a handshake without a key", upgrade("/graphql", ""), reply{}, http.StatusBadRequest, "RZ-RT-017", emit.ProtoGraphQL, emit.OriginNode, `h3=":443"`},
		{
			"a result that is an event stream", overVersion(ask("/graphql", query), 3, 0),
			reply{status: http.StatusOK, header: http.Header{"Content-Type": {"text/event-stream"}}, body: "event: complete\ndata:\n\n"},
			http.StatusOK, "", emit.ProtoSSE, emit.OriginUpstream, "",
		},
		{"a fixed operation", ask("/products/7", ""), jsonReply(`{"data":{}}`), http.StatusOK, "", emit.ProtoHTTP1, emit.OriginUpstream, `h3=":443"`},
		{"an operation on a supergraph", ask("/library", version), one, http.StatusOK, "", emit.ProtoGraphQL, emit.OriginUpstream, `h3=":443"`},
		{"one over HTTP/3", overVersion(ask("/library", version), 3, 0), one, http.StatusOK, "", emit.ProtoGraphQL, emit.OriginUpstream, ""},
		{"one whose subgraph fails", ask("/library", version), reply{err: errors.New("reset")}, http.StatusOK, "", emit.ProtoGraphQL, emit.OriginUpstream, `h3=":443"`},
		{"one that the checks refuse", ask("/library", operation("{audit}", "")), reply{}, http.StatusBadRequest, "RZ-RT-033", emit.ProtoGraphQL, emit.OriginNode, `h3=":443"`},
		{"a handshake without a key on its Route", upgrade("/library", ""), reply{}, http.StatusBadRequest, "RZ-RT-017", emit.ProtoGraphQL, emit.OriginNode, `h3=":443"`},
		{"an upgrade on the Route of a fixed operation", upgrade("/products/7", wspeer.UpgradeKey), reply{}, http.StatusBadRequest, "RZ-RT-023", emit.ProtoHTTP1, emit.OriginNode, `h3=":443"`},
		{"a fixed operation on a supergraph", ask("/rest", ""), one, http.StatusOK, "", emit.ProtoHTTP1, emit.OriginUpstream, `h3=":443"`},
		{"no Route", ask("/none", query), reply{}, http.StatusNotFound, "RZ-RT-001", emit.ProtoHTTP1, emit.OriginNode, `h3=":443"`},
		{"a request refused before a Route is found", ask("/selected", operation("{me{", "")), reply{}, http.StatusBadRequest, "RZ-RT-033", emit.ProtoHTTP1, emit.OriginNode, `h3=":443"`},
	} {
		t.Run(tt.name, func(t *testing.T) {
			n := newServed(t, nil, func(sent) reply { return tt.answer })
			sdl := supergraph(t, version2)
			s := n.apply(map[string]string{graphFile: sdl}, edge(""), graphUpstream("shop", ""), graphRoute("graphql", ""), fixedRoute(byID(), "", ""),
				graphUpstream("books", ""), graphUpstream("loans", ""), graphUpstream("people", ""),
				libraryRoute("library", "/library", sdl, ""), strings.Replace(fixedLibrary(t, "{ version }", nil, "", ""), "name: rest\n", "name: rest-library\n", 1),
				resource("Route", "selected", "  match:\n    path:\n      exact: /selected\n    graphql:\n      operationName: Me\n  upstreams:\n    - name: shop\n"))
			m := handlertest.NewListener()
			l := s.Listeners[0]
			l.Metrics, l.HTTP3, l.AltSvc = m.M, true, []string{`h3=":443"`}

			res := n.do(tt.request)
			rec := n.last()
			if res.Code != tt.status || rec.Code != tt.code {
				t.Fatalf("answered %d %s, want %d %s: %s", res.Code, rec.Code, tt.status, tt.code, res.Body)
			}
			if want := protoLabel(tt.protocol); rec.Protocol != want {
				t.Errorf("the access record's protocol is %q, want %q", rec.Protocol, want)
			}
			if got, want := m.Requests.Events(), (handlertest.ListenerRequest{Protocol: tt.protocol, Status: tt.status, Origin: tt.origin}); len(got) != 1 || got[0] != want {
				t.Errorf("counted %+v, want %+v", got, want)
			}
			if got := res.Header().Get("Alt-Svc"); got != tt.altSvc {
				t.Errorf("Alt-Svc = %q, want %q", got, tt.altSvc)
			}
		})
	}
}

// TestGraphQLRequestForms covers the requests on a GraphQL Route that carry no
// operation or not one alone, or carry it in a form that the Upstream could read
// otherwise than the Node: the Route answers each itself, whatever stands in it.
func TestGraphQLRequestForms(t *testing.T) {
	const typed, value = "Content-Type", "application/json"
	query := operation("{me{id}}", "")
	n := newServed(t, nil, answered)
	n.apply(nil, edge("  limits:\n    maxRequestBodyBytes: 1024\n"), graphUpstream("shop", ""), graphRoute("graphql", ""))
	for _, tt := range []struct {
		name string
		r    *http.Request
		code string
		text string
	}{
		{"a PUT", n.request("PUT", "/graphql", query, typed, value), "RZ-RT-033", "is a GET or a POST"},
		{"an OPTIONS", n.request("OPTIONS", "/graphql", "", "Origin", "https://shop.example"), "RZ-RT-033", "is a GET or a POST"},
		{"no operation", n.request("GET", "/graphql", ""), "RZ-RT-033", "neither a document"},
		{"a form", n.request("POST", "/graphql", "query={me{id}}", typed, "application/x-www-form-urlencoded"), "RZ-RT-033", "JSON media type"},
		{"an upload", n.request("POST", "/graphql", "--b\r\n\r\nx\r\n--b--", typed, "multipart/form-data; boundary=b"), "RZ-RT-033", "JSON media type"},
		{"a document alone", n.request("POST", "/graphql", "{me{id}}", typed, "application/graphql"), "RZ-RT-033", "JSON media type"},
		{"no media type", n.request("POST", "/graphql", query), "RZ-RT-033", "JSON media type"},
		{"two media types", n.request("POST", "/graphql", query, typed, value, typed, "text/plain"), "RZ-RT-033", "JSON media type"},
		{"UTF-16", n.request("POST", "/graphql", query, typed, value+"; charset=utf-16"), "RZ-RT-033", "another charset"},
		{"a charset in the form of RFC 8187", n.request("POST", "/graphql", query, typed, value+"; charset*=UTF-8''utf-7"), "RZ-RT-033", "another charset"},
		{"a charset in the form of RFC 2231", n.request("POST", "/graphql", query, typed, value+"; CharSet*0=utf-7"), "RZ-RT-033", "another charset"},
		{"a second charset", n.request("POST", "/graphql", query, typed, value+"; charset=utf-8; charset=utf-7"), "RZ-RT-033", "another charset"},
		{"a content coding", n.request("POST", "/graphql", query, typed, value, "Content-Encoding", "gzip"), "RZ-RT-033", "content coding"},
		{"a member twice", n.request("POST", "/graphql", `{"query":"{a}","query":"{b}"}`, typed, value), "RZ-RT-028", "strict JSON"},
		{"a member in other letters beside it", n.request("POST", "/graphql", `{"query":"{a}","Query":"{b}"}`, typed, value), "RZ-RT-033", "other letters"},
		{"one operation as JSON and one in the query string", n.request("POST", "/graphql?query={b}", query, typed, value), "RZ-RT-033", "query string of a POST"},
		{"variables in the query string of a POST", n.request("POST", "/graphql?variables={}", query, typed, value), "RZ-RT-033", "query string of a POST"},
		{"an operation as JSON in a GET", n.request("GET", "/graphql?query={b}", query, typed, value), "RZ-RT-033", "has a body too"},
		{"a parameter twice in a GET", n.request("GET", "/graphql?query={a}&query={b}", ""), "RZ-RT-033", "twice"},
		{"a mutation in a GET", n.request("GET", "/graphql?query=mutation{pay}", ""), "RZ-RT-033", "runs no mutation"},
		{"a subscription", n.request("POST", "/graphql", operation("subscription{s}", ""), typed, value), "RZ-RT-033", "subscription"},
		{"a batch", n.request("POST", "/graphql", "["+query+"]", typed, value), "RZ-RT-033", "list"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			if message := n.wantRefused(n.do(tt.r), http.StatusBadRequest, tt.code); !strings.Contains(message, tt.text) {
				t.Errorf("the message is %q, want %q in it", message, tt.text)
			}
			if route, code := n.lastRoute(); route != "graphql" || code != tt.code {
				t.Errorf("the access record has Route %s and code %s, want graphql and %s", route, code, tt.code)
			}
		})
	}
	// A HEAD is answered without a body, and what says nothing about an operation in
	// a problem document.
	if res := n.do(n.request("HEAD", "/graphql?query={me{id}}", "")); res.Code != http.StatusBadRequest || res.Body.Len() != 0 || n.last().Code != "RZ-RT-033" {
		t.Errorf("a HEAD answered %d %q with %s", res.Code, res.Body, n.last().Code)
	}
	long := operation("query($x:String){me(x:$x)}", `,"variables":{"x":"`+strings.Repeat("x", 1024)+`"}`)
	wantProblem(t, n.ask("/graphql", long), http.StatusRequestEntityTooLarge, "RZ-RT-003")
	if got := n.ups.take(); len(got) != 0 {
		t.Errorf("a refused request reached the Upstream: %+v", got)
	}
	if used := n.budget.Used(); used != 0 {
		t.Errorf("%d bytes stay reserved after the requests", used)
	}
}

// TestGraphQLRetries covers what the leg of an operation sends again
// (docs/architecture/09-traffic-management-and-resilience.md "Retries"): by default
// a query that a reset or a 503 ended, by GET and by POST, since it changes nothing, and
// what no Upstream received, whatever its operation is; with a retryOn of the Upstream
// what that says alone. Every attempt sends the same request.
func TestGraphQLRetries(t *testing.T) {
	const query, mutation = "{ me { id } }", "mutation { pay { id } }"
	texts := map[string]string{query: "query{me{id}}", mutation: "mutation{pay{id}}"}
	reset, unreached := reply{err: errors.New("reset")}, reply{err: &net.OpError{Op: "dial", Err: errors.New("refused")}}
	busy := reply{status: http.StatusServiceUnavailable}
	for _, tt := range []struct {
		name, method, document string
		first                  reply
		upstream               string
		sent, status           int
	}{
		{"a query by GET that a reset ended", "GET", query, reset, "", 2, http.StatusOK},
		{"a query by GET with a 503", "GET", query, busy, "", 2, http.StatusOK},
		{"a query by POST that a reset ended", "POST", query, reset, "", 2, http.StatusOK},
		{"a query by POST with a 503", "POST", query, busy, "", 2, http.StatusOK},
		{"a query by POST that no Upstream received", "POST", query, unreached, "", 2, http.StatusOK},
		{"a mutation that a reset ended", "POST", mutation, reset, "", 1, http.StatusBadGateway},
		{"a mutation with a 503", "POST", mutation, busy, "", 1, http.StatusServiceUnavailable},
		{"a mutation that no Upstream received", "POST", mutation, unreached, "", 2, http.StatusOK},
		{"a mutation with a 503 that the Upstream retries on", "POST", mutation, busy, "  retries:\n    retryOn: response.status == 503\n", 2, http.StatusOK},
		{"a query by POST at an Upstream that retries a GET alone", "POST", query, busy, "  retries:\n    retryOn: response.status == 503 && request.method == 'GET'\n", 1, http.StatusServiceUnavailable},
		{"a query by GET that the Upstream never retries", "GET", query, busy, "  retries:\n    attempts: 0\n", 1, http.StatusServiceUnavailable},
		{"a query by POST that the Upstream never retries", "POST", query, busy, "  retries:\n    attempts: 0\n", 1, http.StatusServiceUnavailable},
	} {
		t.Run(tt.name, func(t *testing.T) {
			attempts := 0
			n := newServed(t, nil, func(sent) reply {
				if attempts++; attempts == 1 {
					return tt.first
				}
				return jsonReply(`{"data":{}}`)
			})
			n.apply(nil, edge(""), graphUpstream("shop", tt.upstream), graphRoute("graphql", ""))
			ask := n.request("POST", "/graphql", operation(tt.document, ""), "Content-Type", "application/json")
			want := sent{method: "POST", uri: "/graphql", body: operation(texts[tt.document], "")}
			if tt.method == "GET" {
				ask = n.request("GET", "/graphql?query="+url.QueryEscape(tt.document), "")
				want = sent{method: "GET", uri: "/graphql?query=" + url.QueryEscape(texts[tt.document])}
			}
			res := n.do(ask)
			got := n.ups.take()
			if res.Code != tt.status || len(got) != tt.sent {
				t.Fatalf("answered %d %s after %d attempts, want %d after %d", res.Code, res.Body, len(got), tt.status, tt.sent)
			}
			for i, s := range got {
				if s.method != want.method || s.uri != want.uri || s.body != want.body {
					t.Errorf("attempt %d sent %s %s %s, want %+v", i+1, s.method, s.uri, s.body, want)
				}
			}
		})
	}
}

// TestGraphQLUpstreamPolicies covers the Policies of the Upstream: they read the
// request that its leg sends, the normalized one, and what they make of it goes to
// the Upstream, after the checks, which are for what clients send.
func TestGraphQLUpstreamPolicies(t *testing.T) {
	n := newServed(t, nil, answered)
	n.apply(nil, edge(""), graphUpstream("shop", attached("sign")), graphRoute("graphql", attached("rules")), operationRules("rules", `{maxDepth: 2}`, ""),
		policy("sign", v1alpha1.PolicyTypeTransformRequest, `{"set":[`+
			`{"target":"path","valueExpression":"\"/api\" + request.path"},`+
			`{"target":"query","name":"tenant","valueExpression":"\"acme\""},`+
			`{"target":"header","name":"X-Method","valueExpression":"request.method"},`+
			`{"target":"body","name":"extensions","valueExpression":"{\"read\": request.body.query}"}]}`, ""))
	res := n.ask("/graphql?debug=1", operation("{ me { id } }", ""))
	if res.Code != http.StatusOK {
		t.Fatalf("answered %d %s", res.Code, res.Body)
	}
	got := n.one()
	if want := operation("query{me{id}}", `,"extensions":{"read":"query{me{id}}"}`); got.uri != "/api/graphql?tenant=acme" || got.body != want || got.header.Get("X-Method") != "POST" {
		t.Errorf("sent %s %s with %v, want /api/graphql?tenant=acme %s", got.uri, got.body, got.header, want)
	}
}

// TestGraphQLAnswers covers the answer of the Upstream, which is the client's as it
// stands, whatever its status, its media type and its text are.
func TestGraphQLAnswers(t *testing.T) {
	for _, tt := range []struct {
		name   string
		answer reply
	}{
		{"a result", jsonReply(`{ "data" : { "me" : null }, "errors": [ {"message": "none"} ] }`)},
		{"a refusal", reply{status: http.StatusBadRequest, header: http.Header{"Content-Type": {gql.MediaTypeResult}}, body: `{"errors":[{"message":"no such field"}]}`}},
		{"no result", reply{status: http.StatusInternalServerError, header: http.Header{"Content-Type": {"text/html"}}, body: "<p>down</p>"}},
		{"nothing", reply{status: http.StatusNoContent}},
	} {
		t.Run(tt.name, func(t *testing.T) {
			tt.answer.header = tt.answer.header.Clone()
			n := newServed(t, nil, func(sent) reply { return tt.answer })
			n.apply(nil, edge(""), graphUpstream("shop", ""), graphRoute("graphql", ""))
			res := n.ask("/graphql", operation("{me{id}}", ""), "Accept", gql.MediaTypeResult)
			if res.Code != tt.answer.status || res.Body.String() != tt.answer.body || res.Header().Get("Content-Type") != tt.answer.header.Get("Content-Type") {
				t.Errorf("answered %d %s %q, want %+v", res.Code, res.Header().Get("Content-Type"), res.Body, tt.answer)
			}
			if got := n.one(); got.header.Get("Accept") != gql.MediaTypeResult || got.header.Get("Content-Type") != gql.MediaTypeJSON {
				t.Errorf("the Upstream got the fields %v", got.header)
			}
		})
	}
}
