// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package handler

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"strings"
	"sync"
	"testing"
	"testing/synctest"
	"time"

	"github.com/ravindu-rev/ruralz/internal/config/revision"
	"github.com/ravindu-rev/ruralz/internal/filter"
	"github.com/ravindu-rev/ruralz/internal/gateway/admission"
	"github.com/ravindu-rev/ruralz/internal/gateway/body"
	"github.com/ravindu-rev/ruralz/internal/gateway/handler/handlertest"
	"github.com/ravindu-rev/ruralz/internal/gateway/snapshot"
	gql "github.com/ravindu-rev/ruralz/internal/graphql"
	"github.com/ravindu-rev/ruralz/internal/phase"
	"github.com/ravindu-rev/ruralz/pkg/config/v1alpha1"
)

// Routes that match by the operation of a request
// (docs/architecture/07-multi-protocol.md "Route selection by operation"), as a
// Node serves them.

// selecting returns the Route name on path /graphql to the Upstream up, with the
// match.graphql match, or none for "", and the spec lines extra.
func selecting(name, match, up, extra string) string {
	if match != "" {
		match = "    graphql: " + match + "\n"
	}
	return resource("Route", name, "  match:\n    path:\n      exact: /graphql\n"+match+"  upstreams:\n    - name: "+up+"\n"+extra)
}

// webUpstream returns the http Upstream web.
func webUpstream() string {
	return resource("Upstream", "web", "  protocol: http\n  endpoints:\n    - address: \"web.example:80\"\n")
}

// newSelecting returns a Node with four Routes on one path: checkout for the
// mutation of that name, mutations and queries for the operations of these types,
// and rest, to an http Upstream, for whatever they leave. extra has the spec lines
// of single Routes, and docs are further resources.
func newSelecting(t *testing.T, files, extra map[string]string, docs ...string) *served {
	t.Helper()
	n := newServed(t, nil, answered)
	n.apply(files, append(docs, edge(""), graphUpstream("shop", ""), webUpstream(),
		selecting("checkout", "{operationType: mutation, operationName: Checkout}", "shop", extra["checkout"]),
		selecting("mutations", "{operationType: mutation}", "shop", extra["mutations"]),
		selecting("queries", "{operationType: query}", "shop", extra["queries"]),
		selecting("rest", "", "web", extra["rest"]),
	)...)
	return n
}

// lastRoute returns the Route and the code in the access record of the last
// request.
func (n *served) lastRoute() (route, code string) {
	n.t.Helper()
	last := n.last()
	return last.Route, last.Code
}

// request returns a request with the header fields given as name and value.
func (n *served) request(method, target, body string, fields ...string) *http.Request {
	r := httptest.NewRequestWithContext(n.t.Context(), method, target, strings.NewReader(body))
	for i := 0; i+1 < len(fields); i += 2 {
		r.Header.Add(fields[i], fields[i+1])
	}
	return r
}

// persisted returns the extensions member that names document by its hash.
func persisted(document string) string {
	return `"extensions":{"persistedQuery":{"version":1,"sha256Hash":"` + gql.Hash(document) + `"}}`
}

// TestRouteByOperation covers which of four Routes on one path gets a request:
// that of its operation, by type and name, however the client writes it; and the
// one without match.graphql, whether its path is matched as well or not, for every
// request that carries no operation, such as that of a browser that opens the page, or
// another one.
func TestRouteByOperation(t *testing.T) {
	const typed, value = "Content-Type", "application/json"
	n := newSelecting(t, nil, nil)
	for _, tt := range []struct {
		name  string
		r     *http.Request
		route string
	}{
		{"an anonymous query", n.request("POST", "/graphql", operation("{me{id}}", ""), typed, value), "queries"},
		{"a named query", n.request("POST", "/graphql", operation("query Get{me{id}}", ""), typed, value), "queries"},
		{"a query of the name of a mutation's Route", n.request("POST", "/graphql", operation("query Checkout{me{id}}", ""), typed, value), "queries"},
		{"an anonymous mutation", n.request("POST", "/graphql", operation("mutation{pay}", ""), typed, value), "mutations"},
		{"the mutation of a Route's name", n.request("POST", "/graphql", operation("mutation Checkout{pay}", ""), typed, value), "checkout"},
		{"a mutation of the name in other letters", n.request("POST", "/graphql", operation("mutation checkout{pay}", ""), typed, value), "mutations"},
		{
			"the one of two mutations that operationName names",
			n.request("POST", "/graphql", operation("mutation Refund{a}mutation Checkout{pay}", `,"operationName":"Checkout"`), typed, value), "checkout",
		},
		{
			"the other one, named before the document",
			n.request("POST", "/graphql", `{"operationName":"Refund",`+operation("mutation Refund{a}mutation Checkout{pay}", "")[1:], typed, value), "mutations",
		},
		{"a subscription", n.request("POST", "/graphql", operation("subscription{s}", ""), typed, value), "rest"},
		{"a query of another JSON media type", n.request("POST", "/graphql", operation("{me{id}}", ""), typed, "application/graphql-request+json; charset=utf-8"), "queries"},
		{"a query in a GET", n.request("GET", "/graphql?query="+url.QueryEscape("query Get{me{id}}"), ""), "queries"},

		{"a preflight", n.request("OPTIONS", "/graphql", "", "Origin", "https://shop.example", "Access-Control-Request-Method", "POST"), "rest"},
		{"a HEAD with a query", n.request("HEAD", "/graphql?query={me{id}}", ""), "rest"},
		{"a PUT", n.request("PUT", "/graphql", operation("{me{id}}", ""), typed, value), "rest"},
		{"a form", n.request("POST", "/graphql", "query={me{id}}", typed, "application/x-www-form-urlencoded"), "rest"},
		{"an upload", n.request("POST", "/graphql", "--b\r\n\r\nx\r\n--b--", typed, "multipart/form-data; boundary=b"), "rest"},
		{"a document alone", n.request("POST", "/graphql", "{me{id}}", typed, "application/graphql"), "rest"},
		{"a body without a media type", n.request("POST", "/graphql", operation("{me{id}}", "")), "rest"},
		{"a browser that opens the page", n.request("GET", "/graphql", "", "Accept", "text/html,*/*;q=0.8"), "rest"},
		{"a GET with other parameters", n.request("GET", "/graphql?tenant=1&query_id=7", ""), "rest"},
		{"a GET with empty parts", n.request("GET", "/graphql?query=&operationName=&variables=&extensions=", ""), "rest"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			res := n.do(tt.r)
			route, code := n.lastRoute()
			if res.Code != http.StatusOK || route != tt.route || code != "" {
				t.Errorf("answered %d %s on Route %s with code %q, want 200 on %s", res.Code, res.Body, route, code, tt.route)
			}
			host := map[bool]string{true: "web.example:80", false: "shop.example:4000"}[tt.route == "rest"]
			if got := n.one(); got.host != host {
				t.Errorf("the request went to %s, want %s", got.host, host)
			}
		})
	}
	// A GET may say nothing of its length and have no body still.
	r := n.request("GET", "/graphql?tenant=1", "")
	r.ContentLength = -1
	if res := n.do(r); res.Code != http.StatusOK || n.one().host != "web.example:80" {
		t.Errorf("a GET of an unknown length without a body is answered %d %s, want 200 of the Route rest", res.Code, res.Body)
	}
	// An upgrade is of the Route that its path names, which here serves no session,
	// and its query string says nothing.
	r = n.request("GET", "/graphql?query={me{id}}", "", "Connection", "Upgrade", "Upgrade", "websocket")
	wantProblem(t, n.do(r), http.StatusBadRequest, "RZ-RT-023")
	if route, _ := n.lastRoute(); route != "rest" {
		t.Errorf("an upgrade went to Route %s, want rest", route)
	}
	if used := n.budget.Used(); used != 0 {
		t.Errorf("%d bytes stay reserved after the requests", used)
	}
}

// TestRouteByOperationAlone: a GET that carries no operation reaches no Route on a path
// whose every Route has match.graphql, one that takes any operation included, and gets
// the 404 of any request without a Route. It goes on to a Route of a shorter path.
func TestRouteByOperationAlone(t *testing.T) {
	n := newServed(t, nil, answered)
	docs := []string{edge(""), graphUpstream("shop", ""), webUpstream(), selecting("any", "{}", "shop", ""), selecting("queries", "{operationType: query}", "shop", "")}
	n.apply(nil, docs...)
	wantProblem(t, n.get("/graphql"), http.StatusNotFound, "RZ-RT-001")
	if route, code := n.lastRoute(); route != unmatchedRoute || code != "RZ-RT-001" {
		t.Errorf("the access record has Route %s and code %s, want %s and RZ-RT-001", route, code, unmatchedRoute)
	}
	n.wantRefused(n.get("/graphql?variables={}"), http.StatusBadRequest, "RZ-RT-033")

	n.apply(nil, append(docs, resource("Route", "site", "  match:\n    path:\n      prefix: /\n  upstreams:\n    - name: web\n"))...)
	res := n.get("/graphql")
	if route, _ := n.lastRoute(); res.Code != http.StatusOK || route != "site" || n.one().host != "web.example:80" {
		t.Errorf("answered %d %s on Route %s, want 200 on site", res.Code, res.Body, route)
	}
}

// TestRouteByPersistedOperation covers a request that names its document by the
// hash alone. Its operation is known before its Route is: from what a client of
// the Node registered, on whatever Route and across a Hot Reload, and from the
// trusted documents of every Policy. A document nobody knows is asked for, and
// the Route without match.graphql does not get such a request.
func TestRouteByPersistedOperation(t *testing.T) {
	const registered, trusted, other = "mutation Checkout{pay}", "mutation Refund{pay}", "query Trusted{me{id}}"
	list, err := json.Marshal(map[string]string{gql.Hash(trusted): trusted, gql.Hash(other): other})
	if err != nil {
		t.Fatal(err)
	}
	files := map[string]string{"trusted.documents": string(list)}
	pin := `{trustedDocuments: {file: trusted.documents, digest: "` + revision.Sum(list).String() + `"}}`
	docs := []string{policy("known", v1alpha1.PolicyTypeValidationGraphQL, pin, "")}
	extra := map[string]string{"mutations": attached("known"), "queries": attached("known")}
	n := newSelecting(t, files, extra, docs...)

	hashOnly := func(document string) string { return "{" + persisted(document) + "}" }
	unknown := func(res result, how string) {
		t.Helper()
		if route, code := n.lastRoute(); res.Code != http.StatusOK || !strings.Contains(res.Body.String(), "PersistedQueryNotFound") || route != unmatchedRoute || code != "" {
			t.Fatalf("%s: answered %d %s on Route %s with code %q, want PersistedQueryNotFound without a Route", how, res.Code, res.Body, route, code)
		}
		if got := res.Header().Get("Cache-Control"); got != noStore {
			t.Errorf("%s: Cache-Control = %q, want %s", how, got, noStore)
		}
	}
	routed := func(res result, route, document string) {
		t.Helper()
		got, code := n.lastRoute()
		if res.Code != http.StatusOK || got != route || code != "" {
			t.Fatalf("answered %d %s on Route %s with code %q, want 200 on %s", res.Code, res.Body, got, code, route)
		}
		if s := n.one(); s.body != operation(document, `,"operationName":"`+strings.Fields(strings.ReplaceAll(document, "{", " "))[1]+`"`) {
			t.Errorf("the Upstream got %s, want the document %s", s.body, document)
		}
	}
	unknown(n.ask("/graphql", hashOnly(registered)), "a POST before the document is known")
	unknown(n.get("/graphql?extensions="+url.QueryEscape(strings.TrimPrefix(persisted(registered), `"extensions":`))), "a GET before the document is known")

	routed(n.ask("/graphql", operation(registered, ","+persisted(registered))), "checkout", registered)
	routed(n.ask("/graphql", hashOnly(registered)), "checkout", registered)
	routed(n.ask("/graphql", hashOnly(trusted)), "mutations", trusted)
	routed(n.ask("/graphql", hashOnly(other)), "queries", other)

	// A Hot Reload keeps what clients registered, and with it the Route.
	n.apply(files, append(docs, edge(""), graphUpstream("shop", ""), webUpstream(),
		selecting("payments", "{operationType: mutation, operationName: Checkout}", "shop", ""), selecting("rest", "", "web", ""))...)
	routed(n.ask("/graphql", hashOnly(registered)), "payments", registered)
}

// TestRouteByOperationBody covers what becomes of a body whose beginning chose the
// Route: it is read once, goes on whole, and is as large as the Node allows. A
// graphql Upstream gets the normalized request of it, and an http Upstream the
// bytes that the client sent.
func TestRouteByOperationBody(t *testing.T) {
	n := newSelecting(t, nil, map[string]string{"rest": attached("look")}, policy("look", v1alpha1.PolicyTypeAuthzCEL, `{rule: "!('x-deny' in request.headers)"}`, ""))
	long := strings.Repeat("ab", gql.PrefixBytes)
	variables := `,"variables":{"x":"` + long + `"}`
	for _, declared := range []bool{true, false} {
		for _, tt := range []struct {
			name, document, route string
		}{{"a query", "query($x:String){me(x:$x)}", "queries"}, {"a subscription", "subscription($x:String){s(x:$x)}", "rest"}} {
			sent := operation(tt.document, variables)
			r := n.request("POST", "/graphql", sent, "Content-Type", "application/json")
			if !declared {
				r.ContentLength = -1
			}
			res := n.do(r)
			if route, _ := n.lastRoute(); res.Code != http.StatusOK || route != tt.route {
				t.Fatalf("%s: answered %d on Route %s, want 200 on %s", tt.name, res.Code, route, tt.route)
			}
			if got := n.one(); got.body != sent || got.length != int64(len(sent)) {
				t.Errorf("%s: the Upstream got %d bytes under a length of %d, want the %d that the client sent", tt.name, len(got.body), got.length, len(sent))
			}
			recs := n.alog.Records()
			if got := recs[len(recs)-1].RequestBytes; got != int64(len(sent)) {
				t.Errorf("%s: the access record counts %d request bytes, want %d", tt.name, got, len(sent))
			}
		}
	}
	if used := n.budget.Used(); used != 0 {
		t.Errorf("%d bytes stay reserved after the requests", used)
	}
}

// TestRouteByOperationRefusals covers the requests that get no Route: each whose
// operation does not show in the first 64 KiB of its body, or that has none that
// runs or could be read for another one. None goes to a Route that matches less.
func TestRouteByOperationRefusals(t *testing.T) {
	const typed, value = "Content-Type", "application/json"
	n := newSelecting(t, nil, nil)
	late := `{"variables":{"x":"` + strings.Repeat("x", gql.PrefixBytes) + `"},`
	for _, tt := range []struct {
		name   string
		r      *http.Request
		status int
		code   string
		text   string // of the message
		read   int64  // bytes of the body that were read
	}{
		{"a document after 64 KiB of variables", n.request("POST", "/graphql", late+operation("{me{id}}", "")[1:], typed, value), 413, "RZ-RT-032", "first 64 KiB", gql.PrefixBytes},
		{
			"an operationName after 64 KiB of variables", n.request("POST", "/graphql", operation("mutation Refund{a}mutation Checkout{pay}", "")[:len(operation("mutation Refund{a}mutation Checkout{pay}", ""))-1]+
				","+late[1:]+`"operationName":"Checkout"}`, typed, value), 413, "RZ-RT-032", "first 64 KiB", gql.PrefixBytes,
		},
		{"no document", n.request("POST", "/graphql", `{"variables":{}}`, typed, value), 400, "RZ-RT-033", "neither a document nor", 16},
		{"a batch", n.request("POST", "/graphql", `[`+operation("{a}", "")+`]`, typed, value), 400, "RZ-RT-033", "list", 17},
		{"no JSON", n.request("POST", "/graphql", `{me{id}}`, typed, value), 400, "RZ-RT-028", "strict JSON", 8},
		{"a document that does not parse", n.request("POST", "/graphql", operation("{me{", ""), typed, value), 400, "RZ-RT-033", "", 16},
		{"a mutation in a GET", n.request("GET", "/graphql?query=mutation{pay}", ""), 400, "RZ-RT-033", "runs no mutation", 0},
		{"a GET with a name alone", n.request("GET", "/graphql?operationName=Checkout", ""), 400, "RZ-RT-033", "neither a document nor", 0},
		{"a GET with variables alone", n.request("GET", "/graphql?query=&variables={}", ""), 400, "RZ-RT-033", "neither a document nor", 0},
		{"a GET with a part in another spelling", n.request("GET", "/graphql?Query={me{id}}", ""), 400, "RZ-RT-033", "another spelling", 0},
		{"a GET with a semicolon", n.request("GET", "/graphql?tenant=1;query={me{id}}", ""), 400, "RZ-RT-033", "semicolon", 0},
		{"a body in a GET", n.request("GET", "/graphql?query={me{id}}", operation("mutation{pay}", "")), 400, "RZ-RT-033", "has a body too", 25},
		{"a body alone in a GET", n.request("GET", "/graphql", operation("mutation{pay}", "")), 400, "RZ-RT-033", "has a body too", 25},
		{"a second operation in the query string", n.request("POST", "/graphql?query=mutation{pay}", operation("{me{id}}", ""), typed, value), 400, "RZ-RT-033", "query string of a POST", 0},
		{"an operationName in the query string", n.request("POST", "/graphql?operationName=Checkout", operation("{me{id}}", ""), typed, value), 400, "RZ-RT-033", "query string of a POST", 0},
		{"JSON on a second Content-Type line", n.request("POST", "/graphql", operation("{me{id}}", ""), typed, "text/plain", typed, value), 400, "RZ-RT-033", "JSON media type", 0},
		{"JSON in a list of media types", n.request("POST", "/graphql", operation("{me{id}}", ""), typed, "text/plain, "+value), 400, "RZ-RT-033", "JSON media type", 0},
		{"another charset", n.request("POST", "/graphql", operation("{me{id}}", ""), typed, value+"; charset=utf-7"), 400, "RZ-RT-033", "another charset", 0},
		{"another charset in the form of RFC 8187", n.request("POST", "/graphql", operation("{me{id}}", ""), typed, value+"; charset*=UTF-8''utf-7"), 400, "RZ-RT-033", "another charset", 0},
		{"a content coding", n.request("POST", "/graphql", operation("{me{id}}", ""), typed, value, "Content-Encoding", "gzip"), 400, "RZ-RT-033", "content coding", 0},
	} {
		t.Run(tt.name, func(t *testing.T) {
			res := n.do(tt.r)
			if message := n.wantRefused(res, tt.status, tt.code); !strings.Contains(message, tt.text) {
				t.Errorf("the message is %q, want one with %q", message, tt.text)
			}
			if route, code := n.lastRoute(); route != unmatchedRoute || code != tt.code {
				t.Errorf("the access record has Route %s and code %s, want %s and %s", route, code, unmatchedRoute, tt.code)
			}
			recs := n.alog.Records()
			if got := recs[len(recs)-1].RequestBytes; got != tt.read {
				t.Errorf("%d bytes of the body were read, want %d", got, tt.read)
			}
			span := n.tracer.Spans("match")
			if ended, _, code := span[len(span)-1].Done(); !ended || code != tt.code {
				t.Errorf("the span of the match ended: %t, with code %q, want %s", ended, code, tt.code)
			}
		})
	}
	if used := n.budget.Used(); used != 0 {
		t.Errorf("%d bytes stay reserved after the requests", used)
	}
	// The media type of the answer is the client's, as for any GraphQL result.
	res := n.ask("/graphql", `{}`, "Accept", gql.MediaTypeResult)
	if got := res.Header().Get("Content-Type"); got != gql.MediaTypeResult {
		t.Errorf("Content-Type = %q, want %s", got, gql.MediaTypeResult)
	}
}

// TestRouteByOperationWholeBody covers a body whose rest says something else than
// its beginning, on a Route whose Upstream reads the request itself: it is refused
// once it is there whole, whichever Route the beginning chose, and nothing of it
// goes on.
func TestRouteByOperationWholeBody(t *testing.T) {
	n := newServed(t, nil, answered)
	n.apply(nil, edge(""), webUpstream(),
		selecting("queries", "{operationType: query}", "web", ""), selecting("rest", "", "web", ""))
	fill := `,"variables":{"x":"` + strings.Repeat("x", gql.PrefixBytes) + `"}`
	two := "query A{a}mutation B{b}subscription C{c}"
	for _, tt := range []struct {
		name, body  string
		status      int
		route, code string
	}{
		{"one operation", operation(two, `,"operationName":"A"`+fill), 200, "queries", ""},
		{"one operation for the Route that matches less", operation(two, `,"operationName":"C"`+fill), 200, "rest", ""},
		{"a second operationName", operation(two, `,"operationName":"A"`+fill+`,"operationName":"B"`), 400, "queries", "RZ-RT-028"},
		{"a second operationName for the Route that matches less", operation(two, `,"operationName":"C"`+fill+`,"operationName":"B"`), 400, "rest", "RZ-RT-028"},
		{"a second document in other letters", operation(two, `,"operationName":"C"`+fill+`,"Query":"mutation B{b}"`), 400, "rest", "RZ-RT-033"},
		{"a second object", operation(two, `,"operationName":"A"`+fill) + operation("mutation B{b}", ""), 400, "queries", "RZ-RT-028"},
		{"no end", operation(two, `,"operationName":"A"`+fill+`,"extensions":{`), 400, "queries", "RZ-RT-028"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			res := n.ask("/graphql", tt.body)
			if tt.status != http.StatusOK {
				n.wantRefused(res, tt.status, tt.code)
			} else if got := n.one(); res.Code != http.StatusOK || got.body != tt.body {
				t.Errorf("answered %d, and the Upstream got %d bytes, want 200 and the %d bytes of the body", res.Code, len(got.body), len(tt.body))
			}
			if route, code := n.lastRoute(); route != tt.route || code != tt.code {
				t.Errorf("the access record has Route %s and code %q, want %s and %q", route, code, tt.route, tt.code)
			}
		})
	}
	// What the Router did not look at of a GET: it matched by the type of the only
	// operation that operationName names.
	n.apply(nil, edge(""), webUpstream(), selecting("named", "{operationName: A}", "web", ""))
	if res := n.get("/graphql?operationName=A&query=" + url.QueryEscape("query A{a}")); res.Code != http.StatusOK {
		t.Errorf("a GET answered %d %s", res.Code, res.Body)
	}
	n.ups.take()
	n.wantRefused(n.get("/graphql?operationName=A&query="+url.QueryEscape("mutation A{a}")), http.StatusBadRequest, "RZ-RT-033")
}

// byOperation returns the handlertest Route name on /graphql, for the operations
// of type typ, or without match.graphql for "".
func byOperation(name string, typ v1alpha1.GraphQLOperationType, f snapshot.Forwarder) handlertest.Route {
	m := exact("/graphql")
	if typ != "" {
		m.GraphQL = &v1alpha1.GraphQLMatch{OperationType: typ}
	}
	return handlertest.Route{Name: name, Match: m, Forward: f}
}

// slowClient is a client that sends some of its request body and then nothing. A
// read of the rest ends as that of a socket does, when the read deadline of the
// connection moves into the past.
type slowClient struct {
	*recordingWriter
	sent    io.Reader
	waiting chan struct{}
	cut     chan struct{}
}

func newSlowClient(sent string) *slowClient {
	return &slowClient{recordingWriter: newRecordingWriter(), sent: strings.NewReader(sent), waiting: make(chan struct{}), cut: make(chan struct{})}
}

// SetReadDeadline implements the method http.ResponseController looks for.
func (c *slowClient) SetReadDeadline(t time.Time) error {
	if t.Before(epoch()) {
		close(c.cut)
	}
	return c.recordingWriter.SetReadDeadline(t)
}

// Read implements io.Reader.
func (c *slowClient) Read(p []byte) (int, error) {
	if n, _ := c.sent.Read(p); n > 0 {
		return n, nil
	}
	close(c.waiting)
	<-c.cut
	return 0, os.ErrDeadlineExceeded
}

// Close implements io.Closer.
func (*slowClient) Close() error { return nil }

// serve has the kit serve the POST of c until its body is waited for, and returns
// a channel that closes at its end.
func (c *slowClient) serve(k *kit) (done chan struct{}) {
	r := httptest.NewRequestWithContext(k.t.Context(), http.MethodPost, "/graphql", c)
	r.Header.Set("Content-Type", "application/json")
	r.ContentLength = 500
	done = make(chan struct{})
	go func() {
		defer close(done)
		k.h.ServeHTTP(c, r)
	}()
	<-c.waiting
	return done
}

// TestRouteByOperationSlowBody checks that the beginning of a body that a Route
// depends on has one second to come: 408 then, however many Routes match without
// it. The wait is the client's time, and not the Node's.
func TestRouteByOperationSlowBody(t *testing.T) {
	k := newKit(t)
	s := k.publish(handlertest.Spec{Routes: []handlertest.Route{byOperation("queries", v1alpha1.GraphQLOperationTypeQuery, ok()), byOperation("rest", "", ok())}})
	c := newSlowClient(`{"variables":{},`)
	done := c.serve(k)
	k.clk.Advance(PrefixWindow - time.Nanosecond)
	select {
	case <-c.cut:
		t.Fatal("the read was cut off before a second had passed")
	default:
	}
	k.clk.Advance(time.Nanosecond)
	<-done
	wantProblem(t, result{ResponseRecorder: c.ResponseRecorder}, http.StatusRequestTimeout, "RZ-RT-031")
	if r := k.record(); r.Route != unmatchedRoute || r.Code != "RZ-RT-031" || r.GatewayDuration != 0 {
		t.Errorf("the access record has Route %s, code %s and %v of gateway-added time, want %s, RZ-RT-031 and none", r.Route, r.Code, r.GatewayDuration, unmatchedRoute)
	}
	if n := len(c.reads); !c.reads[n-1].Before(epoch()) || len(c.writes) != 2 || !c.writes[1].Equal(k.clk.Now().Add(admission.PreRoutingWriteTimeout)) {
		t.Errorf("read deadlines %v and write deadlines %v, want the reads to stay cut off and 5 s for the answer", c.reads, c.writes)
	}
	k.idle(s)
}

// TestRouteByOperationUnsentBody checks when a client over HTTP/1.1 gets the answer
// to a request whose body stays out. net/http reads the rest of a short body before
// it sends a response, and the time for this one is over.
func TestRouteByOperationUnsentBody(t *testing.T) {
	for _, tt := range []struct {
		name string
		// after is how long the request waits for its operation, and ends what
		// happens then.
		after  time.Duration
		ends   func(t *testing.T, k *kit)
		status int
		code   string
	}{
		{"it does not come in time", PrefixWindow, func(*testing.T, *kit) {}, http.StatusRequestTimeout, "RZ-RT-031"},
		{"the Node ends the request", PrefixWindow / 2, func(t *testing.T, k *kit) {
			if _, err := k.holder.EndAll(t.Context(), snapshot.EndDrain); err != nil {
				t.Error(err)
			}
		}, http.StatusServiceUnavailable, "RZ-RT-016"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				k := newKit(t, func(o *kitOptions) { o.start = time.Now() })
				k.publish(handlertest.Spec{Routes: []handlertest.Route{byOperation("queries", v1alpha1.GraphQLOperationTypeQuery, ok()), byOperation("rest", "", ok())}})
				client, start := overHTTP1(t, k.h), time.Now()
				_ = client.SetDeadline(start.Add(time.Minute))
				if _, err := io.WriteString(client, "POST /graphql HTTP/1.1\r\nHost: shop.example\r\nContent-Type: application/json\r\nContent-Length: 100\r\n\r\n{"); err != nil {
					t.Fatal(err)
				}
				var ending sync.WaitGroup
				defer ending.Wait()
				ending.Go(func() {
					time.Sleep(tt.after)
					k.clk.Set(time.Now())
					tt.ends(t, k)
				})
				res, err := http.ReadResponse(bufio.NewReader(client), nil)
				if err != nil {
					t.Fatalf("no answer after %v: %v", time.Since(start), err)
				}
				took := time.Since(start)
				text, _ := io.ReadAll(res.Body)
				_ = res.Body.Close()
				if res.StatusCode != tt.status || !strings.Contains(string(text), tt.code) || took != tt.after || !res.Close {
					t.Errorf("the client got %d %s after %v, close %t, want %d %s after %v and the end of the connection", res.StatusCode, text, took, res.Close, tt.status, tt.code, tt.after)
				}
			})
		})
	}
}

// TestRouteByOperationWindowEnds checks that a body whose beginning came in time
// keeps the read deadline of its request: the window of the beginning is over with
// it.
func TestRouteByOperationWindowEnds(t *testing.T) {
	k := newKit(t)
	held := make(chan struct{})
	k.publish(handlertest.Spec{Routes: []handlertest.Route{byOperation("queries", v1alpha1.GraphQLOperationTypeQuery, handlertest.ForwardFunc(
		func(ctx context.Context, o *snapshot.Outbound) (*snapshot.UpstreamResponse, error) {
			close(held)
			<-ctx.Done()
			return ok().Forward(context.WithoutCancel(ctx), o)
		}))}})
	w := newRecordingWriter()
	r := httptest.NewRequestWithContext(t.Context(), http.MethodPost, "/graphql", strings.NewReader(operation("{a}", "")))
	r.Header.Set("Content-Type", "application/json")
	done := make(chan struct{})
	go func() {
		defer close(done)
		k.h.ServeHTTP(w, r)
	}()
	<-held
	k.clk.Advance(PrefixWindow)
	k.clk.Advance(handlertest.DefaultTimeout)
	<-done
	for _, at := range w.reads {
		if at.Before(epoch()) {
			t.Errorf("the read deadline moved to %v after the body was read", at)
		}
	}
}

// TestRouteByOperationReadErrors covers a body that cannot be read for its Route:
// one that is too long by its declared length, of which nothing is read, or by what
// comes, one for whose beginning the buffer budget has no room, one that breaks
// off, and one that the ending protocol cuts off.
func TestRouteByOperationReadErrors(t *testing.T) {
	const limit = 1000
	routes := []handlertest.Route{byOperation("queries", v1alpha1.GraphQLOperationTypeQuery, ok()), byOperation("rest", "", ok())}
	post := func(b io.Reader, declared int64) *http.Request {
		r := httptest.NewRequestWithContext(t.Context(), http.MethodPost, "/graphql", b)
		r.Header.Set("Content-Type", "application/json")
		r.ContentLength = declared
		return r
	}
	k := newKit(t)
	s := k.publish(handlertest.Spec{Routes: routes, Limits: snapshot.Limits{MaxRequestBodyBytes: limit}})
	unread := &errReader{data: []byte("x"), err: io.EOF}
	wantProblem(t, k.do(post(unread, limit+1)), http.StatusRequestEntityTooLarge, "RZ-RT-003")
	if len(unread.data) == 0 {
		t.Error("a body over the limit by its declared length was read")
	}
	wantProblem(t, k.do(post(strings.NewReader(operation("{a}", `,"x":"`+strings.Repeat("x", limit)+`"`)), -1)), http.StatusRequestEntityTooLarge, "RZ-RT-003")
	if res := k.do(post(strings.NewReader(operation("{a}", "")+strings.Repeat(" ", limit-len(operation("{a}", "")))), -1)); res.Code != http.StatusOK {
		t.Errorf("a body at the limit is answered %d %s", res.Code, res.Body)
	}
	if res := k.do(post(&errReader{data: []byte(`{"query":`), err: errors.New("broken")}, -1)); !res.aborted {
		t.Errorf("a body that breaks off is answered %d %s, want the request aborted", res.Code, res.Body)
	}
	k.idle(s)

	k = newKit(t)
	s = k.publish(handlertest.Spec{Routes: routes})
	var taken body.Account
	taken.Bind(k.budget, body.Gate, 0)
	for taken.Reserve(body.Increment) == nil { //nolint:revive // the loop spends what gates may take
	}
	taken.Release(gql.PrefixBytes - body.Increment)
	wantProblem(t, k.do(post(strings.NewReader(operation("{a}", "")), -1)), http.StatusServiceUnavailable, "RZ-RT-004")
	taken.ReleaseAll()
	k.idle(s)

	c := newSlowClient("{")
	done := c.serve(k)
	if _, err := k.holder.EndAll(t.Context(), snapshot.EndDrain); err != nil {
		t.Fatal(err)
	}
	<-done
	wantProblem(t, result{ResponseRecorder: c.ResponseRecorder}, http.StatusServiceUnavailable, "RZ-RT-016")
	if n := len(c.reads); !c.reads[n-1].Before(epoch()) {
		t.Errorf("read deadlines %v, want the last one to stay in the past, where the ending protocol moved it", c.reads)
	}
}

// TestRouteByOperationLimiter checks that an answer that needs no Route is bounded
// as every one before routing: past the Node's limit the request ends without one.
func TestRouteByOperationLimiter(t *testing.T) {
	k := newKit(t, func(o *kitOptions) { o.preRouting = 1 })
	k.publish(handlertest.Spec{Routes: []handlertest.Route{byOperation("queries", v1alpha1.GraphQLOperationTypeQuery, ok())}})
	rc := http.NewResponseController(newRecordingWriter())
	k.pre.Do(rc, func() {
		r := httptest.NewRequestWithContext(t.Context(), http.MethodGet, "/graphql?operationName=Q", nil)
		if res := k.do(r); !res.aborted {
			t.Errorf("answered %d %s past the limit of %d answers at once, want the request aborted", res.Code, res.Body, admission.DefaultPreRouting)
		}
	})
}

// TestRouteByOperationServer checks that a protocol's Server gets a body whose
// beginning was read for the Route from its first byte.
func TestRouteByOperationServer(t *testing.T) {
	k := newKit(t)
	sent := operation("mutation{pay}", `,"variables":{"x":"`+strings.Repeat("x", 2*gql.PrefixBytes)+`"}`)
	rest := byOperation("rest", "", nil)
	rest.Protocol = v1alpha1.UpstreamProtocolGRPC
	rest.Calls = handlertest.ServerFunc(func(ctx context.Context, c snapshot.Call) {
		b, err := io.ReadAll(c.Request(ctx).Body)
		if err != nil || string(b) != sent {
			t.Errorf("the Server read %d bytes (%v), want the %d that the client sent", len(b), err, len(sent))
		}
		c.Refuse(ctx, &filter.Response{Status: http.StatusNoContent})
		c.Answer(ctx)
	})
	s := k.publish(handlertest.Spec{Routes: []handlertest.Route{byOperation("queries", v1alpha1.GraphQLOperationTypeQuery, ok()), rest}})
	r := httptest.NewRequestWithContext(t.Context(), http.MethodPost, "/graphql", strings.NewReader(sent))
	r.Header.Set("Content-Type", "application/json")
	if res := k.do(r); res.Code != http.StatusNoContent {
		t.Fatalf("answered %d %s, want 204", res.Code, res.Body)
	}
	if got := k.record(); got.RequestBytes != int64(len(sent)) || got.Route != "rest" {
		t.Errorf("the access record has %d request bytes on Route %s, want %d on rest", got.RequestBytes, got.Route, len(sent))
	}
	k.idle(s)
}

// TestRouteByOperationInternal checks an internal request to a path where a Route
// matches by the operation: it is read like a client's, and reaches the Route it is
// for alone.
func TestRouteByOperationInternal(t *testing.T) {
	k := newKit(t)
	call := func(document string) filter.InternalRequest {
		return filter.InternalRequest{
			Route: "queries", Method: http.MethodPost, Host: toolHost, Path: "/graphql", ContentType: "application/json", Body: []byte(operation(document, "")),
		}
	}
	d := &dispatcher{reqs: []filter.InternalRequest{call("{a}"), call("mutation{a}"), call("{")}}
	s := k.publish(handlertest.Spec{Routes: []handlertest.Route{
		callerRoute(d, anyone("queries")), byOperation("queries", v1alpha1.GraphQLOperationTypeQuery, ok()), byOperation("rest", "", ok()),
	}})
	k.call()
	if len(d.resps) != 3 || d.errs[0] != nil || d.resps[0].Status != http.StatusOK || string(d.resps[0].Body) != "hello" {
		t.Fatalf("the internal requests got %+v with errors %v, want 200 for the first", d.resps, d.errs)
	}
	problemOf(t, d.resps[1], http.StatusNotFound, "RZ-RT-001")
	if got := d.resps[2]; got.Status != http.StatusBadRequest || got.Code != "RZ-RT-033" || !bytes.Contains(got.Body, []byte(`"errors"`)) {
		t.Errorf("an operation that does not parse gets %d %s %s, want a GraphQL error", got.Status, got.Code, got.Body)
	}
	k.idle(s)
}

// TestRouteWithoutOperation checks that a request is not read before its Route is
// known where no Route that comes next matches by the operation: on another path,
// and behind one that takes the request first. The body still goes on as it comes.
func TestRouteWithoutOperation(t *testing.T) {
	k := newKit(t)
	first := handlertest.Route{Name: "first", Match: exact("/graphql"), Forward: ok(), Policies: []*snapshot.Policy{
		handlertest.Policy("deny", phase.ClassAuthz, v1alpha1.PolicyTypeAuthzCEL, filterFunc(func(context.Context, phase.Phase, filter.Exchange) filter.Result {
			return filter.Deny(http.StatusForbidden, "RZ-AUTH-001", nil)
		}), phase.OnRequestHeaders),
	}}
	first.Match.Methods = []string{http.MethodPost}
	first.Match.Headers = []v1alpha1.HeaderMatch{{Name: "x-first", Exact: "1"}}
	other := first
	other.Name, other.Match = "other", exact("/other")
	byOp := byOperation("queries", v1alpha1.GraphQLOperationTypeQuery, ok())
	k.publish(handlertest.Spec{Routes: []handlertest.Route{byOp, first, other}})
	for path, route := range map[string]string{"/graphql": "first", "/other": "other"} {
		unread := &errReader{data: []byte("x"), err: io.EOF}
		r := httptest.NewRequestWithContext(t.Context(), http.MethodPost, path, unread)
		r.Header.Set("Content-Type", "application/json")
		r.Header.Set("X-First", "1")
		wantProblem(t, k.do(r), http.StatusForbidden, "RZ-AUTH-001")
		if len(unread.data) == 0 {
			t.Errorf("the body of a request to Route %s was read", route)
		}
		recs := k.alog.Records()
		if got := recs[len(recs)-1].Route; got != route {
			t.Errorf("a request to %s went to Route %s, want %s", path, got, route)
		}
	}
}
