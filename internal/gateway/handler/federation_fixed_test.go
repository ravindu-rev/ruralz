// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package handler

import (
	"context"
	"maps"
	"net/http"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/ravindu-rev/ruralz/internal/gateway/snapshot"
	"github.com/ravindu-rev/ruralz/internal/testkit/mockgraph"
	"github.com/ravindu-rev/ruralz/pkg/config/v1alpha1"
)

// Fixed operations on a supergraph, for clients that know nothing of GraphQL
// (docs/architecture/07-multi-protocol.md "Fixed operations").

// fixedLibrary returns the Route rest on path /rest, which runs document on the
// supergraph of the library with these variables, for the value at target, and the spec
// lines extra.
func fixedLibrary(t *testing.T, document string, variables map[string]string, target, extra string) string {
	t.Helper()
	out := "    operation:\n      document: " + jsonOf(document) + "\n"
	if len(variables) > 0 {
		out += "      variables:\n"
	}
	for _, name := range slices.Sorted(maps.Keys(variables)) {
		out += "        " + name + ": " + jsonOf(variables[name]) + "\n"
	}
	if target != "" {
		out += "      target: \"" + target + "\"\n"
	}
	return libraryRoute("rest", "/rest", supergraph(t, version2), out+extra)
}

// serveFixed has the Node serve the Route rest beside docs.
func (l *library) serveFixed(rest, edge string, docs ...string) *snapshot.Snapshot {
	l.t.Helper()
	return l.serve(bundle{supergraph: version2, edge: edge, docs: append(docs, rest)})
}

// rated is an operation that asks two subgraphs for a book, and byISBN the variable that
// says which.
const rated = "query($isbn: ID!) { book(isbn: $isbn) { title rating } }"

func byISBN() map[string]string { return map[string]string{"isbn": `request.query["isbn"]`} }

// TestFixedOperationOnASupergraph covers what a fixed operation is for its client and
// for the subgraphs: these get the requests of its plan, with the client's header fields
// as those of any federated operation do, and the client gets the value at target under
// the header fields of a merged response, whatever its method and its body are.
func TestFixedOperationOnASupergraph(t *testing.T) {
	l := newLibrary(t, nil)
	for name, h := range map[string]http.Header{
		mockgraph.Books: {"Cache-Control": {"max-age=60, stale-while-revalidate=5"}, "Vary": {"Accept-Language"}, "Etag": {`"v1"`}, "Set-Cookie": {"a=b"}},
		mockgraph.Loans: {"Cache-Control": {"max-age=30"}, "X-Internal": {"1"}},
	} {
		l.instead[name] = func(s sent) reply {
			r := l.answer(s)
			maps.Copy(r.header, h)
			return r
		}
	}
	l.serveFixed(fixedLibrary(t, rated, byISBN(), "book", ""), "")
	for _, tt := range []struct{ method, body, answer string }{
		{http.MethodGet, "", `{"title":"Notes","rating":4.5}`},
		{http.MethodHead, "", ""},
		{http.MethodPost, "the client's own", `{"title":"Notes","rating":4.5}`},
	} {
		t.Run(tt.method, func(t *testing.T) {
			res := l.do(l.request(tt.method, "/rest?isbn=1&query={version}", tt.body, "Accept", "text/html", "Content-Type", "text/plain", "If-None-Match", `"v1"`, "X-Tenant", "acme"))
			if res.Code != http.StatusOK || res.Body.String() != tt.answer {
				t.Fatalf("answered %d %q, want 200 %q", res.Code, res.Body, tt.answer)
			}
			want := http.Header{"Content-Type": {"application/json"}, "Content-Length": {"30"}, "Cache-Control": {"private, max-age=30"}, "Vary": {"Accept-Language"}}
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
			got := l.ups.take()
			if len(got) != 2 {
				t.Fatalf("the subgraphs got %d requests, want 2: %+v", len(got), got)
			}
			for i, path := range []string{"/graphql", "/v1/graph"} {
				if s := got[i]; s.method != http.MethodPost || s.uri != path || s.header.Get("Content-Type") != "application/json" || s.header.Get("X-Tenant") != "acme" || s.header.Get("If-None-Match") != "" {
					t.Errorf("request %d is a %s of %s with the header fields %v", i, s.method, s.uri, s.header)
				}
			}
			if rec := l.last(); rec.Route != "rest" || rec.Upstream != mockgraph.Loans || rec.Attempts != 1 || rec.Protocol != "http1" {
				t.Errorf("the access record has the Route %s, %d attempts at %q and the protocol %s", rec.Route, rec.Attempts, rec.Upstream, rec.Protocol)
			}
			l.wantIdle()
		})
	}
}

// TestFixedOperationResultsOnASupergraph covers the answer for each result: the value at
// target, also in part and then marked so, and 502 RZ-RT-015 where errors are all that
// there is. No cache may keep a value in part, nor what a mutation answers.
func TestFixedOperationResultsOnASupergraph(t *testing.T) {
	down := func(sent) reply { return reply{status: http.StatusServiceUnavailable} }
	for _, tt := range []struct {
		name, document, target string
		down                   []string
		want                   string
		partial, failed        bool
	}{
		{name: "all of data", document: `{ book(isbn: "1") { title } }`, want: `{"book":{"title":"Notes"}}`},
		{name: "a value", document: `{ book(isbn: "1") { title rating } }`, target: "book.rating", want: `4.5`},
		{name: "a list", document: `{ overdue { id borrower { name } } }`, target: "overdue.*.borrower.name", want: `["Grace"]`},
		{name: "null", document: `{ book(isbn: "7") { title } }`, target: "book", want: `null`},
		{name: "a value without a subgraph that failed", document: `{ book(isbn: "1") { title rating } }`, target: "book", down: []string{mockgraph.Loans}, want: `{"title":"Notes","rating":null}`, partial: true},
		{name: "a value beside what failed", document: `{ book(isbn: "1") { title rating } }`, target: "book.title", down: []string{mockgraph.Loans}, want: `"Notes"`, partial: true},
		{name: "nothing but what failed", document: `{ book(isbn: "1") { title rating } }`, target: "book.rating", down: []string{mockgraph.Loans}, failed: true},
		{name: "no value at all", document: `{ book(isbn: "1") { title rating } }`, target: "book", down: []string{mockgraph.Books}, failed: true},
		{name: "null in all of data", document: `{ me { name } }`, down: []string{mockgraph.People}, want: `{"me":null}`, partial: true},
		{name: "a mutation", document: `mutation { lend(isbn: "2", to: "p1") { id borrower { name } } }`, target: "lend", want: `{"id":"l3","borrower":{"name":"Ada"}}`},
	} {
		t.Run(tt.name, func(t *testing.T) {
			l := newLibrary(t, nil)
			for name := range l.services {
				l.instead[name] = l.saying("max-age=60")
			}
			for _, name := range tt.down {
				l.instead[name] = down
			}
			l.serveFixed(fixedLibrary(t, tt.document, nil, tt.target, ""), "")
			res := l.get("/rest")
			if tt.failed {
				wantProblem(t, res, http.StatusBadGateway, "RZ-RT-015")
			} else {
				if res.Code != http.StatusOK || res.Body.String() != tt.want {
					t.Errorf("answered %d %s, want 200 %s", res.Code, res.Body, tt.want)
				}
				if got := res.Header().Get("Ruralz-Partial"); (got == "true") != tt.partial {
					t.Errorf("Ruralz-Partial = %q, want it set: %t", got, tt.partial)
				}
				never := tt.partial || strings.HasPrefix(tt.document, "mutation")
				if got, want := res.Header().Get("Cache-Control"), map[bool]string{true: noStore, false: "max-age=60"}[never]; got != want {
					t.Errorf("Cache-Control = %q, want %q", got, want)
				}
			}
			l.wantIdle()
		})
	}
}

// TestFixedOperationValuesOnASupergraph covers what the values of a request make of a
// fixed operation: one that the type of its variable does not take, or that makes the
// operation cost more than the Policies of the Route let it, is a fault of the client's,
// 400 RZ-RT-033 in a problem document, and one that there is not is 502 RZ-RT-015. No
// subgraph is asked.
func TestFixedOperationValuesOnASupergraph(t *testing.T) {
	const list = "query($n: Int = 2) { books(take: $n) { title } }"
	size := map[string]string{"n": `request.query["n"].matches("^-?[0-9]+$") ? dyn(int(request.query["n"])) : dyn(request.query["n"])`}
	for _, tt := range []struct {
		name, target string
		// rules is the config of a validation.graphql Policy, "" for none, and lines
		// further spec lines of it.
		rules, lines string
		want         string
		status       int
		code         string
	}{
		{name: "a value", target: "/rest?n=2", want: `{"books":[{"title":"Tales"},{"title":"Compilers"}]}`},
		{name: "a value of another type", target: "/rest?n=two", status: 400, code: "RZ-RT-033"},
		{name: "a number that no Int holds", target: "/rest?n=2147483648", status: 400, code: "RZ-RT-033"},
		{name: "no value", target: "/rest", status: 502, code: "RZ-RT-015"},
		{name: "a value at the default limit", target: "/rest?n=4999", want: `{"books":[{"title":"Tales"},{"title":"Compilers"},{"title":"Notes"}]}`},
		{name: "a value past it", target: "/rest?n=5000", status: 400, code: "RZ-RT-033"},
		{name: "a value at the limit of a Policy", target: "/rest?n=3", rules: `{maxComplexity: 4}`, want: `{"books":[{"title":"Tales"},{"title":"Compilers"},{"title":"Notes"}]}`},
		{name: "a value past that", target: "/rest?n=4", rules: `{maxComplexity: 4}`, status: 400, code: "RZ-RT-033"},
		{name: "a value past the limit of a Policy that does not apply", target: "/rest?n=4", rules: `{maxComplexity: 4}`, lines: "  when: \"'x-partner' in request.headers\"\n", want: `{"books":[{"title":"Tales"},{"title":"Compilers"},{"title":"Notes"}]}`},
		{name: "a value past the default limit where no Policy applies", target: "/rest?n=5000", rules: `{maxComplexity: 9000}`, lines: "  when: \"'x-partner' in request.headers\"\n", status: 400, code: "RZ-RT-033"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			l := newLibrary(t, nil)
			extra, docs := "", []string(nil)
			if tt.rules != "" {
				extra, docs = attached("rules"), append(docs, operationRules("rules", tt.rules, tt.lines))
			}
			l.serveFixed(fixedLibrary(t, list, size, "", extra), "", docs...)
			res := l.get(tt.target)
			if tt.code == "" {
				if res.Code != http.StatusOK || res.Body.String() != tt.want {
					t.Errorf("answered %d %s, want 200 %s", res.Code, res.Body, tt.want)
				}
			} else {
				wantProblem(t, res, tt.status, tt.code)
				if got := l.asked(); got != "" {
					t.Errorf("asked %q", got)
				}
			}
			l.wantIdle()
		})
	}
}

// TestFixedOperationEndsOnASupergraph covers a fixed operation without a result: the
// client gets the problem document of any other Route.
func TestFixedOperationEndsOnASupergraph(t *testing.T) {
	for _, tt := range []struct {
		name, edge, route string
		books             func(*library) func(sent) reply
		status            int
		code              string
	}{
		{
			name: "answers over the limit", edge: "  limits:\n    maxResponseBodyBytes: 1024\n", books: func(l *library) func(sent) reply {
				return func(s sent) reply {
					r := l.answer(s)
					r.body += strings.Repeat(" ", 1024)
					return r
				}
			}, status: http.StatusBadGateway, code: "RZ-RT-015",
		},
		{
			name: "the time of the Route over", route: "  timeout: 2s\n", books: func(l *library) func(sent) reply {
				return func(s sent) reply {
					l.clk.Advance(3 * time.Second)
					<-s.gone
					return reply{err: context.Canceled}
				}
			}, status: http.StatusGatewayTimeout, code: "RZ-UP-003",
		},
		{
			name: "no memory for an answer", books: func(l *library) func(sent) reply {
				return func(s sent) reply {
					l.t.Cleanup(l.spend())
					r := l.answer(s)
					r.body += strings.Repeat(" ", 1<<20)
					return r
				}
			}, status: http.StatusServiceUnavailable, code: "RZ-RT-004",
		},
	} {
		t.Run(tt.name, func(t *testing.T) {
			l := newLibrary(t, nil)
			l.instead[mockgraph.Books] = tt.books(l)
			l.serveFixed(fixedLibrary(t, rated, byISBN(), "book", tt.route), tt.edge)
			wantProblem(t, l.get("/rest?isbn=1"), tt.status, tt.code)
			if rec := l.last(); rec.Code != tt.code || rec.Upstream != mockgraph.Books || rec.Attempts != 1 {
				t.Errorf("the access record has %s after %d attempts at %q", rec.Code, rec.Attempts, rec.Upstream)
			}
			if got := l.asked(); got != mockgraph.Books {
				t.Errorf("asked %q, want no request after the end", got)
			}
			if units := l.units.InUse(); units != 0 {
				t.Errorf("%d in-flight units stay taken", units)
			}
		})
	}
}

// TestFixedOperationsShareNoValues covers one fixed operation that many clients run at
// one time, each with its own value.
func TestFixedOperationsShareNoValues(t *testing.T) {
	l := newLibrary(t, nil)
	l.serveFixed(fixedLibrary(t, rated, byISBN(), "book.title", attached("rules")), "", operationRules("rules", `{maxComplexity: 10}`, ""))
	want := map[string]string{"1": `"Notes"`, "2": `"Compilers"`, "3": `"Tales"`, "7": `null`}
	type asked struct {
		isbn string
		res  <-chan result
	}
	var all []asked
	for range 16 {
		for isbn := range want {
			all = append(all, asked{isbn, l.begin(l.request(http.MethodGet, "/rest?isbn="+isbn, ""))})
		}
	}
	for _, a := range all {
		if res := <-a.res; res.Code != http.StatusOK || res.Body.String() != want[a.isbn] {
			t.Errorf("the book %s is answered with %d %s, want %s", a.isbn, res.Code, res.Body, want[a.isbn])
		}
	}
	l.wantIdle()
}

// TestFixedOperationBodyOnASupergraph covers a variable that reads the client's body, as
// the Policies of the Route have left it.
func TestFixedOperationBodyOnASupergraph(t *testing.T) {
	l := newLibrary(t, nil)
	s := l.serveFixed(fixedLibrary(t, `mutation($b: NewBook!) { addBook(book: $b) { title } }`, map[string]string{"b": "request.body"}, "addBook.title", attached("name")), "",
		policy("name", v1alpha1.PolicyTypeTransformRequest, `{"set":[{"target":"body","name":"isbn","valueExpression":"\"9\""}]}`, ""))
	i := slices.IndexFunc(s.Routes, func(r *snapshot.Route) bool { return r.Name == "rest" })
	if needs := s.Routes[i].Body; !needs.RequestGate || !needs.StrictJSON {
		t.Errorf("a Route with a variable that reads the body needs %+v of it", needs)
	}
	for _, tt := range []struct {
		body, want string
		status     int
		code       string
	}{
		{`{"title":"New"}`, `"New"`, 200, ""},
		{`{"title":"New","pages":7}`, "", 400, "RZ-RT-033"},
		{`{"title":"New","title":"Old"}`, "", 400, "RZ-RT-028"},
	} {
		res := l.do(l.request(http.MethodPost, "/rest", tt.body, "Content-Type", "application/json"))
		if tt.code != "" {
			wantProblem(t, res, tt.status, tt.code)
		} else if res.Code != tt.status || res.Body.String() != tt.want {
			t.Errorf("the body %s is answered with %d %s, want %s", tt.body, res.Code, res.Body, tt.want)
		}
	}
	l.wantIdle()
}
