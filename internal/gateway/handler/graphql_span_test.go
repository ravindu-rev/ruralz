// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package handler

import (
	"maps"
	"net/http"
	"net/url"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/ravindu-rev/ruralz/internal/gateway/handler/handlertest"
	"github.com/ravindu-rev/ruralz/pkg/config/v1alpha1"
)

// The operation of a request on its server span, and that of a session on the spans of its
// attempts (docs/architecture/10-observability.md "Span model").

// theirTrace is the traceparent of a client but for its last byte, which says whether the
// trace is sampled.
const theirTrace = "00-4bf92f3577b34da6a3ce929d0e0e4736-00f067aa0ba902b7-0"

// sampled is the header field of a request whose trace is sampled.
func sampled() []string { return []string{"Traceparent", theirTrace + "1"} }

// operationAttrs returns the attributes of an operation of the type typ and the name name,
// "" for one that has none.
func operationAttrs(typ, name string) map[string]string {
	attrs := map[string]string{"graphql.operation.type": typ}
	if name != "" {
		attrs["graphql.operation.name"] = name
	}
	return attrs
}

// wantOnSpan checks that the server span of the last request has ended with the attributes
// want of the conventions for GraphQL, nil for none.
func (n *served) wantOnSpan(want map[string]string) {
	n.t.Helper()
	spans := n.tracer.Spans("server")
	if len(spans) == 0 {
		n.t.Fatal("no server span")
	}
	last := spans[len(spans)-1]
	if ended, _, _ := last.Done(); !ended {
		n.t.Fatal("the server span has not ended")
	}
	got := last.Attributes()
	maps.DeleteFunc(got, func(key, _ string) bool { return !strings.HasPrefix(key, "graphql.") })
	if !maps.Equal(got, want) {
		n.t.Errorf("the server span says %v of the operation, want %v", got, want)
	}
}

// saidBy returns the type and the name that s has of an operation, with a space in between,
// and "" for neither.
func saidBy(s *handlertest.Span) string {
	return strings.TrimSpace(s.Attr("graphql.operation.type") + " " + s.Attr("graphql.operation.name"))
}

// wantOnAttempts checks the spans of every attempt at an Upstream so far, each by the name of
// the Upstream and what it says of an operation, in the order of the alphabet. No other span
// says anything.
func (n *served) wantOnAttempts(want ...string) {
	n.t.Helper()
	var got []string
	for _, s := range n.tracer.Spans("") {
		says := saidBy(s)
		if s.Kind == "upstream" {
			got = append(got, strings.TrimSpace(strings.TrimPrefix(s.Name, "ruralz.upstream.")+" "+says))
		} else if says != "" {
			n.t.Errorf("the %s span %s says %q of an operation, want nothing", s.Kind, s.Name, says)
		}
	}
	if slices.Sort(got); !slices.Equal(got, want) {
		n.t.Errorf("the attempts say\n%q, want\n%q", got, want)
	}
}

// TestOperationOnServerSpan covers the type and the name of an operation on the server span
// of its request, on a Route to a graphql Upstream and on one with a supergraph: as the
// client sent them, whoever refuses the request after that and whatever a Policy makes of
// it. A request whose operation the Node cannot read has neither, and no other span has them.
func TestOperationOnServerSpan(t *testing.T) {
	const query, document = "query", "query Mine{me{name}}"
	parameters := func(pairs ...string) string {
		v := url.Values{}
		for i := 0; i+1 < len(pairs); i += 2 {
			v.Set(pairs[i], pairs[i+1])
		}
		return "?" + v.Encode()
	}
	deep := "query Deep" + strings.Repeat("{overdue{borrower", 7) + "{id}" + strings.Repeat("}}", 7)
	for way, of := range ways() {
		n := of.open(
			t, attachments{route: attached("partners", "rename", "limits")},
			policy("partners", v1alpha1.PolicyTypeAuthzCEL, `{rule: "!('x-stranger' in request.headers)"}`, ""),
			policy("rename", v1alpha1.PolicyTypeTransformRequest, `{set: [{target: body, name: query, valueExpression: "\"query Theirs{me{id}}\""}, {target: body, name: operationName, valueExpression: "\"Theirs\""}]}`, "  when: \"'x-rename' in request.headers\"\n"),
			operationRules("limits", `{}`, ""),
		)
		for _, tt := range []struct {
			name string
			// target is the query string of a GET, and body that of a POST.
			target, body string
			field        string
			status       int
			want         map[string]string
		}{
			{name: "a query", body: operation(document, ""), status: http.StatusOK, want: operationAttrs(query, "Mine")},
			{name: "an anonymous query", body: operation("{me{name}}", ""), status: http.StatusOK, want: operationAttrs(query, "")},
			{name: "a mutation", body: operation("mutation Lend{lend(isbn:1,to:1){id}}", ""), status: http.StatusOK, want: operationAttrs("mutation", "Lend")},
			{name: "one of two operations", body: operation(document+"query Yours{overdue{id}}", `,"operationName":"Yours"`), status: http.StatusOK, want: operationAttrs(query, "Yours")},
			{name: "a GET", target: parameters("query", document), status: http.StatusOK, want: operationAttrs(query, "Mine")},
			{name: "a document with its hash", body: operation(document, ","+persisted(document)), status: http.StatusOK, want: operationAttrs(query, "Mine")},
			{name: "the hash alone", body: "{" + persisted(document) + "}", status: http.StatusOK, want: operationAttrs(query, "Mine")},
			{name: "an operation that a Policy changes", body: operation("query Ours{overdue{id}}", ""), field: "X-Rename", status: http.StatusOK, want: operationAttrs(query, "Ours")},
			{name: "one past a limit", body: operation(deep, ""), status: http.StatusBadRequest, want: operationAttrs(query, "Deep")},
			{name: "a subscription for one result", body: operation("subscription News{lent{id}}", ""), status: http.StatusBadRequest, want: operationAttrs("subscription", "News")},

			{name: "a request that a Policy denies before", body: operation(document, ""), field: "X-Stranger", status: http.StatusForbidden},
			{name: "a document that does not parse", body: operation("query Broken{me{", ""), status: http.StatusBadRequest},
			{name: "an operation that is not there", body: operation(document, `,"operationName":"Theirs"`), status: http.StatusBadRequest},
			{name: "a mutation in a GET", target: parameters("query", "mutation Lend{lend(isbn:1,to:1){id}}"), status: http.StatusBadRequest},
			{name: "a hash that nobody knows", body: `{"operationName":"Mine",` + persisted("{nobody}") + "}", status: http.StatusOK},
			{name: "a request without an operation", body: "{}", status: http.StatusBadRequest},
			{name: "a body that is no JSON", body: "query Mine{me{name}}", status: http.StatusBadRequest},
		} {
			fields := sampled()
			if tt.field != "" {
				fields = append(fields, tt.field, "1")
			}
			var res result
			if tt.target != "" {
				res = n.do(n.request(http.MethodGet, of.path+tt.target, "", fields...))
			} else {
				res = n.ask(of.path, tt.body, fields...)
			}
			if res.Code != tt.status {
				t.Errorf("%s, %s: answered %d %s, want %d", way, tt.name, res.Code, res.Body, tt.status)
			}
			t.Logf("%s, %s", way, tt.name)
			n.wantOnSpan(tt.want)
		}

		// The span of a request that is not sampled goes nowhere, and says nothing of it.
		n.ask(of.path, operation(document, ""), "Traceparent", theirTrace+"0")
		n.wantOnSpan(nil)

		n.streaming()
		c := n.follow(of.path, "subscription News{lent{id}}", sampled()...)
		p := n.provider()
		c.began()
		p.completes()
		n.wantEvents(c, 0, lastEvent)
		n.wantOnSpan(operationAttrs("subscription", "News"))
		for _, s := range n.tracer.Spans("") {
			if says := saidBy(s); s.Kind != "server" && says != "" {
				t.Errorf("%s: the %s span %s says %q of an operation, want nothing", way, s.Kind, s.Name, says)
			}
		}
	}
}

// TestSessionOperationOnAttempts covers the operations of a session: the span of each attempt
// at an Upstream has the type and the name of the operation that causes it, as the client sent
// them, while others run beside it. The server span and those of the Policies have neither.
func TestSessionOperationOnAttempts(t *testing.T) {
	for how, extra := range transports() {
		t.Run(how, func(t *testing.T) {
			n := talks{
				route: attached("admits", "rename"), upstream: extra,
				docs: []string{
					policy("admits", v1alpha1.PolicyTypeAuthzCEL, `{rule: "true"}`, ""),
					policy("rename", v1alpha1.PolicyTypeTransformRequest, `{set: [{target: body, name: query, valueExpression: "\"query Theirs{me{id}}\""}, {target: body, name: operationName, valueExpression: "\"Theirs\""}]}`, "  when: \"'x-rename' in request.headers\"\n"),
				},
			}.open(t)
			defer n.resting()()
			n.streaming()
			g := n.meet(sampled()...)
			g.tells(begins("a", "subscription News{news{text}}"))
			one := n.provider()
			g.tells(begins("b", "subscription More{news{text}}"))
			two := n.provider()
			one.gives(news)
			g.hears(gets("a", news))
			for _, document := range []string{"query Mine{me{id}}", "mutation Pay{pay}", me} {
				g.tells(begins("c", document))
				g.hears(gets("c", mine), ended("c"))
			}
			two.gives(news)
			g.hears(gets("b", news))
			one.completes()
			g.hears(ended("a"))
			two.completes()
			g.hears(ended("b"))
			g.leaves()
			want := []string{"shop mutation Pay", "shop query", "shop query Mine", "shop subscription More", "shop subscription News"}
			n.wantOnAttempts(want...)

			g = n.meet(append(sampled(), "X-Rename", "1")...)
			g.tells(begins("a", "query Ours{me{id}}"))
			g.hears(gets("a", mine), ended("a"))
			g.leaves()
			if got := n.ups.take(); !strings.Contains(got[len(got)-1].body, "query Theirs{") {
				t.Errorf("the service got %s, want what the Policy makes of the operation", got[len(got)-1].body)
			}
			n.wantOnAttempts(slices.Insert(want, 3, "shop query Ours")...)
		})
	}
	t.Run("a supergraph", func(t *testing.T) {
		l := reads(t, "")
		defer l.resting()()
		g := l.reader(sampled()...)
		g.tells(begins("s", strings.Replace(lentWhole, "subscription", "subscription Lent", 1)))
		s := l.socket()
		s.takes(t)
		for range 2 {
			s.gives(lentEvent)
			g.hears(gets("s", lentResult))
			g.tells(begins("a", `query Whose{book(isbn:"1"){title loans{borrower{name}}}}`))
			g.hears(gets("a", `{"data":{"book":{"title":"Notes","loans":[{"borrower":{"name":"Grace"}}]}}}`), ended("a"))
		}
		g.tells(begins("a", `mutation Add{addBook(book:{isbn:"8",title:"New"}){title}}`))
		g.hears(gets("a", `{"data":{"addBook":{"title":"New"}}}`), ended("a"))
		s.completes()
		g.hears(ended("s"))
		g.leaves()
		l.wantOnAttempts(
			"books mutation Add", "books query Whose", "books query Whose", "books subscription Lent", "books subscription Lent",
			"loans query Whose", "loans query Whose", "loans subscription Lent",
			"people query Whose", "people query Whose", "people subscription Lent", "people subscription Lent",
		)
	})
}

// TestInvalidOperationOnServerSpan covers an operation that is not valid by the schema of a
// supergraph, which the Node has read all the same.
func TestInvalidOperationOnServerSpan(t *testing.T) {
	l := newLibrary(t, nil)
	l.serve(bundle{supergraph: version2})
	l.wantRefused(l.ask("/library", operation("query Lost{nothing}", ""), sampled()...), http.StatusBadRequest, "RZ-RT-033")
	l.wantOnSpan(operationAttrs("query", "Lost"))
}

// TestNoOperationOnServerSpan covers the requests whose server span says nothing of an
// operation: those of a session, which has many and one span, one that the Response Cache
// answers, whose operation nobody reads, one to an http Upstream behind a Route with
// match.graphql, and those of the clients of a fixed operation, which send none.
func TestNoOperationOnServerSpan(t *testing.T) {
	t.Run("a session", func(t *testing.T) {
		n := talks{}.open(t)
		defer n.resting()()
		g := n.meet(sampled()...)
		g.tells(begins("a", "query Mine{me{id}}"))
		g.hears(gets("a", mine), ended("a"))
		g.leaves()
		g.wantRecord(1000, "")
		n.wantOnSpan(nil)
	})
	t.Run("a stored response", func(t *testing.T) {
		const document = `query Rated{book(isbn:"1"){title}}`
		l := newLibrary(t, nil)
		l.serveKept(bundle{supergraph: version2})
		l.instead["books"] = l.saying("max-age=60")
		if res := l.do(l.request(http.MethodGet, kept(document), "", sampled()...)); res.Code != http.StatusOK || l.last().Cache != "miss" {
			t.Fatalf("answered %d %s with the cache result %q, want a miss", res.Code, res.Body, l.last().Cache)
		}
		l.wantOnSpan(operationAttrs("query", "Rated"))
		waitUntil(t, "the store", func() bool {
			return l.do(l.request(http.MethodGet, kept(document), "", "Cache-Control", "only-if-cached")).Code == http.StatusOK
		})
		l.clk.Advance(2 * time.Second)
		if res := l.do(l.request(http.MethodGet, kept(document), "", sampled()...)); res.Code != http.StatusOK || l.last().Cache != "hit" {
			t.Fatalf("answered %d %s with the cache result %q, want a hit", res.Code, res.Body, l.last().Cache)
		}
		l.wantOnSpan(nil)
	})
	t.Run("an http Upstream", func(t *testing.T) {
		n := newServed(t, nil, answered)
		n.apply(nil, edge(""), webUpstream(), selecting("queries", "{operationType: query}", "web", ""))
		if res := n.ask("/graphql", operation("query Mine{me{id}}", ""), sampled()...); res.Code != http.StatusOK {
			t.Fatalf("answered %d %s, want 200", res.Code, res.Body)
		}
		n.wantOnSpan(nil)
	})
	t.Run("a fixed operation", func(t *testing.T) {
		n := newServed(t, nil, func(sent) reply { return jsonReply(`{"data":{"product":{"id":"7","name":"Chair"}}}`) })
		n.apply(nil, edge(""), graphUpstream("shop", ""), fixedRoute(byID(), "product", ""))
		if res := n.do(n.request(http.MethodGet, "/products/7", "", sampled()...)); res.Code != http.StatusOK {
			t.Fatalf("answered %d %s, want 200", res.Code, res.Body)
		}
		n.wantOnSpan(nil)
	})
}
