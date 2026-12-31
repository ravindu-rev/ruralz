// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package handler

import (
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"testing"

	gql "github.com/ravindu-rev/ruralz/internal/graphql"
	"github.com/ravindu-rev/ruralz/internal/testkit/mockgraph"
	"github.com/ravindu-rev/ruralz/pkg/config/v1alpha1"
)

// What the Policies of a Route with a supergraph hold its operations to, and what they
// change of them, in the chain of a served Node
// (docs/architecture/07-multi-protocol.md "Depth, complexity and persisted queries").

// op is an operation of a client, with the JSON object of its variables, "" for
// none.
type op struct{ document, variables string }

// body returns the request body of a.
func (a op) body() string {
	if a.variables == "" {
		return operation(a.document, "")
	}
	return operation(a.document, `,"variables":`+a.variables)
}

// target returns the target of a GET of a on the Route library.
func (a op) target() string {
	target := "/library?query=" + url.QueryEscape(a.document)
	if a.variables != "" {
		target += "&variables=" + url.QueryEscape(a.variables)
	}
	return target
}

// versions returns a query for the field version, which every subgraph has, under n
// aliases.
func versions(n int) string {
	var b strings.Builder
	for i := range n {
		b.WriteString(" a" + strconv.Itoa(i) + ":version")
	}
	return "{version" + b.String() + "}"
}

// TestFederatedLimits covers the limits of the operations on a supergraph: the defaults
// without a Policy, those of a Policy on the Route or on the Gateway, and of both. An
// operation at a limit runs, one past it is refused with RZ-RT-033 before any subgraph
// is asked, in a POST as in a GET.
func TestFederatedLimits(t *testing.T) {
	// Loans and their borrowers in turn, for eleven levels.
	const nest = "{overdue{borrower{loans{borrower{loans{borrower{loans{borrower{loans{borrower{loans{%s}}}}}}}}}}}}"
	levels := func(rest string) op { return op{strings.Replace(nest, "%s", rest, 1), ""} }
	take := func(n string) op { return op{"query($n:Int){books(take:$n){title}}", `{"n":` + n + `}`} }
	for _, tt := range []struct {
		name string
		// gateway and route are the configs of a Policy there, "" for none, and lines
		// further spec lines of the one of the Route.
		gateway, route, lines string
		at, over              op
		text                  string
	}{
		{name: "the complexity by default", at: op{"{books(take:4999){title}}", ""}, over: op{"{books(take:5000){title}}", ""}, text: "costs 5001 points, over the limit of 5000"},
		{name: "the depth by default", route: `{defaultListSize: 1}`, at: levels("id"), over: levels("borrower{id}"), text: "13 levels deep, over the limit of 12"},
		{name: "the aliases by default", at: op{versions(30), ""}, over: op{versions(31), ""}, text: "31 aliases, over the limit of 30"},
		{name: "a list by a number in the document", route: `{maxComplexity: 11}`, at: op{"{books(take:10){title}}", ""}, over: op{"{books(take:11){title}}", ""}, text: "12 points, over the limit of 11"},
		{name: "a list by the value of a variable", route: `{maxComplexity: 11}`, at: take("10"), over: take("11"), text: "12 points"},
		{name: "a list by the default of a variable", route: `{maxComplexity: 11}`, at: op{"query($n:Int=10){books(take:$n){title}}", ""}, over: op{"query($n:Int=11){books(take:$n){title}}", ""}, text: "12 points"},
		{name: "a list by the default of its argument", route: `{maxComplexity: 11}`, at: op{"{books{title}}", ""}, over: op{"{books{title isbn}}", ""}, text: "21 points"},
		{name: "a list by a number below 1", route: `{maxComplexity: 11}`, at: take("0"), over: op{"{books(take:-1){title isbn}}", ""}, text: "21 points"},
		{name: "a list without a size", route: `{maxComplexity: 11}`, at: op{"{overdue{id}}", ""}, over: op{"{overdue{id due}}", ""}, text: "21 points"},
		{name: "a list without a size under defaultListSize", route: `{maxComplexity: 5, defaultListSize: 2}`, at: op{"{overdue{id due}}", ""}, over: op{"{overdue{id due book{isbn}}}", ""}, text: "9 points"},
		{name: "lists in each other", route: `{maxComplexity: 11, defaultListSize: 2}`, at: op{"{overdue{borrower{loans{id}}}}", ""}, over: op{"{overdue{borrower{loans{id due}}}}", ""}, text: "13 points"},
		{
			name: "a fragment in each place that spreads it", route: `{maxComplexity: 4}`,
			at:   op{`{a:book(isbn:"1"){...F}b:book(isbn:"2"){...F}}fragment F on Book{title}`, ""},
			over: op{`{a:book(isbn:"1"){...F}b:book(isbn:"2"){...F}}fragment F on Book{title isbn}`, ""}, text: "6 points",
		},
		{name: "what client tools read a schema with", at: op{mockgraph.Introspection(9), ""}},
		{name: "the points beside introspection", route: `{maxComplexity: 1}`, at: op{"{__schema{types{name fields{name}}}}", ""}, over: op{"{__schema{types{name}}version}", ""}, text: "2 points, over the limit of 1"},
		{name: "the depth beside introspection", route: `{maxDepth: 1}`, at: op{"{__schema{types{fields{name}}}version}", ""}, over: op{"{__schema{types{name}}me{name}}", ""}, text: "2 levels deep, over the limit of 1"},
		{name: "the aliases of introspection", route: `{maxAliases: 1}`, at: op{"{__schema{t:types{name}}}", ""}, over: op{"{__schema{t:types{n:name}}}", ""}, text: "2 aliases, over the limit of 1"},
		{name: "the lists of introspection by default", at: op{typesOfTypes(2), ""}, over: op{typesOfTypes(3), ""}, text: "3 deep, over the limit of 2"},
		{name: "the lists of introspection, which no Policy lets in", route: `{maxDepth: 100, maxComplexity: 100000}`, at: op{typesOfTypes(2), ""}, over: op{typesOfTypes(3), ""}, text: "3 deep, over the limit of 2"},
		{name: "introspection off", route: `{introspection: false}`, at: op{"{__typename}", ""}, over: op{"{__type(name:\"Book\"){name}}", ""}, text: "introspection is off"},
		{name: "maxFields, which prices nothing here", route: `{maxFields: 1}`, at: op{"{version again:version}", ""}},
		{name: "a limit that the Policy does not set", route: `{maxDepth: 3}`, at: op{"{books(take:4999){title}}", ""}, over: op{"{books(take:5000){title}}", ""}, text: "over the limit of 5000"},
		{name: "a limit of the Gateway", gateway: `{maxComplexity: 2}`, at: op{`{book(isbn:"1"){title}}`, ""}, over: op{`{book(isbn:"1"){title isbn}}`, ""}, text: "3 points, over the limit of 2"},
		{name: "the lower limit of the Gateway", gateway: `{maxComplexity: 2}`, route: `{maxComplexity: 3}`, lines: "  slot: own\n", at: op{`{book(isbn:"1"){title}}`, ""}, over: op{`{book(isbn:"1"){title isbn}}`, ""}, text: "over the limit of 2"},
		{name: "the lower limit of the Route", gateway: `{maxComplexity: 3}`, route: `{maxComplexity: 2}`, lines: "  slot: own\n", at: op{`{book(isbn:"1"){title}}`, ""}, over: op{`{book(isbn:"1"){title isbn}}`, ""}, text: "over the limit of 2"},
		{name: "the defaults where no Policy applies", route: `{maxComplexity: 2}`, lines: "  when: \"'x-partner' in request.headers\"\n", at: op{"{books(take:4999){title}}", ""}, over: op{"{books(take:5000){title}}", ""}, text: "over the limit of 5000"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			l := newLibrary(t, nil)
			b := bundle{supergraph: version2}
			if tt.gateway != "" {
				b.edge, b.docs = attached("of-gateway"), append(b.docs, operationRules("of-gateway", tt.gateway, ""))
			}
			if tt.route != "" {
				b.route, b.docs = attached("of-route"), append(b.docs, operationRules("of-route", tt.route, tt.lines))
			}
			l.serve(b)
			wantResult(t, l.ask("/library", tt.at.body()))
			wantResult(t, l.get(tt.at.target()))
			l.ups.take()
			if tt.over.document == "" {
				return
			}
			for how, res := range map[string]result{"POST": l.ask("/library", tt.over.body()), "GET": l.get(tt.over.target())} {
				if message := l.wantRefused(res, http.StatusBadRequest, "RZ-RT-033"); !strings.Contains(message, tt.text) {
					t.Errorf("a %s past the limit is refused with %q, want %q in it", how, message, tt.text)
				}
			}
			if last := l.last(); last.Route != "library" || last.Code != "RZ-RT-033" || last.Upstream != "" || last.Attempts != 0 {
				t.Errorf("the access record has Route %s, code %s and %d attempts at %q", last.Route, last.Code, last.Attempts, last.Upstream)
			}
			l.wantIdle()
		})
	}
}

// TestFederatedRefusals covers the operations that do not fit the supergraph as its
// clients see it, and the requests that carry none: each is refused before any subgraph
// is asked, and what is @inaccessible is refused in the words for what there is not.
func TestFederatedRefusals(t *testing.T) {
	const noField, noValue = "selects a field that its type does not have", "is none of its enum"
	l := newLibrary(t, nil)
	l.serve(bundle{supergraph: version2})
	for _, tt := range []struct {
		name string
		ask  op
		text string
	}{
		{"a field that there is not", op{`{ shelves }`, ""}, noField},
		{"a hidden field", op{`{ audit }`, ""}, noField},
		{"a hidden field of an object", op{`{ me { phone } }`, ""}, noField},
		{"a field that only the subgraphs have", op{`{ _service { sdl } }`, ""}, noField},
		{"a field of one of several types", op{`{ search(text: "n") { title } }`, ""}, noField},
		{"a value that there is not", op{`{ books(by: PRICE) { title } }`, ""}, noValue},
		{"a hidden value", op{`{ books(by: STAFF) { title } }`, ""}, noValue},
		{"a hidden value in a variable", op{`query($by: Order) { books(by: $by) { title } }`, `{"by":"STAFF"}`}, "a value that its type does not take"},
		{"an argument that there is not", op{`{ books(skip: 1) { title } }`, ""}, "an argument that the schema does not have"},
		{"no argument where one is required", op{`{ book { title } }`, ""}, "leaves out an argument"},
		{"an argument of another type", op{`{ books(take: "2") { title } }`, ""}, "is no Int"},
		{"a variable with a value of another type", op{`query($n: Int) { books(take: $n) { title } }`, `{"n":"2"}`}, "a value that its type does not take"},
		{"a variable without its value", op{`query($i: ID!) { book(isbn: $i) { title } }`, ""}, "has no value"},
		{"a variable that is not declared", op{`{ book(isbn: $i) { title } }`, ""}, "does not declare"},
		{"an object without its fields", op{`{ me }`, ""}, "without fields of them"},
		{"fields of what is no object", op{`{ version { major } }`, ""}, "returns no objects"},
		{"two fields under one name", op{`{ book(isbn: "1") { title title: rating } }`, ""}, "under one name"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			for how, res := range map[string]result{"POST": l.ask("/library", tt.ask.body()), "GET": l.get(tt.ask.target())} {
				if message := l.wantRefused(res, http.StatusBadRequest, "RZ-RT-033"); !strings.Contains(message, tt.text) {
					t.Errorf("a %s is refused with %q, want %q in it", how, message, tt.text)
				}
				if !strings.Contains(res.Body.String(), `"locations":[{"line":1,`) {
					t.Errorf("a %s is refused without its place: %s", how, res.Body)
				}
			}
		})
	}
	for _, tt := range []struct {
		name, body, code, text string
	}{
		{"a subscription", operation(`subscription { lent { id } }`, ""), "RZ-RT-033", "subscription"},
		{"a batch", `[` + operation(`{ version }`, "") + `]`, "RZ-RT-033", "list"},
		{"no document", `{"variables":{}}`, "RZ-RT-033", "neither a document"},
		{"a document that does not parse", operation(`{ version`, ""), "RZ-RT-033", ""},
		{"no JSON", `{ version }`, "RZ-RT-028", "strict JSON"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			if message := l.wantRefused(l.ask("/library", tt.body), http.StatusBadRequest, tt.code); !strings.Contains(message, tt.text) {
				t.Errorf("refused with %q, want %q in it", message, tt.text)
			}
		})
	}
	l.wantRefused(l.get("/library?query="+url.QueryEscape(`mutation { lend(isbn: "2", to: "p1") { id } }`)), http.StatusBadRequest, "RZ-RT-033")
	l.wantIdle()
}

// lends returns a mutation of n fields, each a request to a subgraph of its own.
func lends(n int) string {
	var b strings.Builder
	for i := range n {
		b.WriteString(" a" + strconv.Itoa(i) + `:lend(isbn:"1" to:"p1"){id}`)
	}
	return "mutation{" + b.String() + "}"
}

// TestFederatedPlanBounds covers an operation that is within the limits and still takes
// more requests to the subgraphs than a plan may have: it is refused, and once more
// without another plan.
func TestFederatedPlanBounds(t *testing.T) {
	l := newLibrary(t, nil)
	l.serve(bundle{supergraph: version2, route: attached("wide"), docs: []string{operationRules("wide", `{maxAliases: 200}`, "")}})
	wantResult(t, l.ask("/library", operation(lends(100), "")))
	if got := len(l.ups.take()); got != 100 {
		t.Errorf("a mutation of 100 fields sent %d requests", got)
	}
	for range 2 {
		if message := l.wantRefused(l.ask("/library", operation(lends(101), "")), http.StatusBadRequest, "RZ-RT-033"); !strings.Contains(message, "more requests to subgraphs than one may") {
			t.Errorf("a mutation of 101 fields is refused with %q", message)
		}
	}
	l.wantIdle()
}

// TestFederatedPolicyChanges covers what the Policies of the Route make of an operation:
// what runs is the operation as they have left it, checked and planned once more. The
// query string goes to no subgraph, whatever they have made of it.
func TestFederatedPolicyChanges(t *testing.T) {
	const document = `{ book(isbn: "1") { title } }`
	set := func(target, name, expression string) string {
		return `{"set":[{"target":"` + target + `","name":"` + name + `","valueExpression":` + jsonOf(expression) + `}]}`
	}
	for _, tt := range []struct {
		name, transform string
		ask             op
		// want is the data of the result, or else text is in the refusal.
		want, text string
	}{
		{name: "another document", transform: set("body", "query", `"{ book(isbn: \"2\") { title } }"`), ask: op{document, ""}, want: `{"book":{"title":"Compilers"}}`},
		{
			name: "another value of a variable", transform: set("body", "variables", `{"i": "3"}`),
			ask: op{`query($i: ID!) { book(isbn: $i) { title } }`, `{"i":"1"}`}, want: `{"book":{"title":"Tales"}}`,
		},
		{name: "a document past a limit", transform: set("body", "query", `"{ books(take: 6000) { title } }"`), ask: op{document, ""}, text: "over the limit of 5000"},
		{
			name: "a value past a limit", transform: set("body", "variables", `{"n": 6000}`),
			ask: op{`query($n: Int) { books(take: $n) { title } }`, `{"n":1}`}, text: "over the limit of 5000",
		},
		{name: "a document that does not fit the supergraph", transform: set("body", "query", `"{ audit }"`), ask: op{document, ""}, text: "a field that its type does not have"},
		{name: "a subscription", transform: set("body", "query", `"subscription { lent { id } }"`), ask: op{document, ""}, text: "subscription"},
		{name: "a parameter beside the request", transform: set("query", "tenant", `"acme"`), ask: op{document, ""}, want: `{"book":{"title":"Notes"}}`},
	} {
		t.Run(tt.name, func(t *testing.T) {
			l := newLibrary(t, nil)
			l.serve(bundle{
				supergraph: version2, route: attached("change"), upstreams: map[string]string{mockgraph.Books: attached("tell")},
				docs: []string{
					policy("change", v1alpha1.PolicyTypeTransformRequest, tt.transform, ""),
					policy("tell", v1alpha1.PolicyTypeTransformRequest, set("header", "X-Parameters", `string(request.query.size())`), ""),
				},
			})
			for how, res := range map[string]result{"POST": l.ask("/library?tenant=evil", tt.ask.body()), "GET": l.get(tt.ask.target() + "&tenant=evil")} {
				if tt.text != "" {
					if message := l.wantRefused(res, http.StatusBadRequest, "RZ-RT-033"); !strings.Contains(message, tt.text) {
						t.Errorf("a %s is refused with %q, want %q in it", how, message, tt.text)
					}
					continue
				}
				if got := wantResult(t, res); got != tt.want {
					t.Errorf("the data of a %s is %s, want %s", how, got, tt.want)
				}
			}
			for _, s := range l.ups.take() {
				if n := s.header.Get("X-Parameters"); s.uri != "/graphql" || n != "0" {
					t.Errorf("a subgraph got a request for %s, whose Upstream saw %s parameters, want /graphql and none", s.uri, n)
				}
			}
			l.wantIdle()
		})
	}
}

// TestFederatedQueryRewrite covers a Policy that changes a part of the GraphQL request
// where no reader looks any more, in the query string: the request is refused.
func TestFederatedQueryRewrite(t *testing.T) {
	l := newLibrary(t, nil)
	l.serve(bundle{supergraph: version2, route: attached("change"), docs: []string{
		policy("change", v1alpha1.PolicyTypeTransformRequest, `{"set":[{"target":"query","name":"query","valueExpression":"\"{ version }\""}]}`, ""),
	}})
	one := op{`{ book(isbn: "1") { title } }`, ""}
	for how, res := range map[string]result{"POST": l.ask("/library", one.body()), "GET": l.get(one.target())} {
		if message := l.wantRefused(res, http.StatusBadRequest, "RZ-RT-033"); !strings.Contains(message, "query string") {
			t.Errorf("a %s is refused with %q", how, message)
		}
	}
	l.wantIdle()
}

// TestFederatedTrustedDocuments covers a Route with a supergraph whose Policy pins the
// documents that run, each by its hash or by its text. Any other is refused before it is
// held to the supergraph, of which its sender learns nothing.
func TestFederatedTrustedDocuments(t *testing.T) {
	const get, want = "query Get($i: ID!) {\n  book(isbn: $i) { title rating }\n}", `{"book":{"title":"Notes","rating":4.5}}`
	const variables = `"variables":{"i":"1"}`
	l := newLibrary(t, nil)
	files, config := pinnedDocuments(t, get)
	l.serve(bundle{supergraph: version2, route: attached("pinned", "rename"), files: files, docs: []string{
		operationRules("pinned", config, ""),
		policy("rename", v1alpha1.PolicyTypeTransformRequest, `{set: [{target: body, name: query, valueExpression: "\"{version}\""}]}`, "  when: \"'x-rename' in request.headers\"\n"),
	}})
	hash := strings.TrimPrefix(persisted(get), `"extensions":`)
	for how, res := range map[string]result{
		"its hash":          l.ask("/library", `{`+persisted(get)+`,`+variables+`}`),
		"its text":          l.ask("/library", operation(get, `,`+variables)),
		"both":              l.ask("/library", operation(get, `,`+variables+`,`+persisted(get))),
		"its hash in a GET": l.get("/library?variables=" + url.QueryEscape(`{"i":"1"}`) + "&extensions=" + url.QueryEscape(hash)),
	} {
		if got := wantResult(t, res); got != want {
			t.Errorf("a trusted document by %s has the data %s, want %s", how, got, want)
		}
	}
	l.ups.take()
	refused := map[string]bool{}
	for _, document := range []string{"{ version }", "{ audit }", "{ shelves }", "{ books(take: 6000) { title } }"} {
		refused[l.wantRefused(l.ask("/library", operation(document, "")), http.StatusBadRequest, "RZ-RT-033")] = true
	}
	if len(refused) != 1 {
		t.Errorf("documents that are not trusted are refused with the messages %v, want one that tells them apart from none", refused)
	}
	l.wantRefused(l.ask("/library", operation(get, `,`+variables), "X-Rename", "1"), http.StatusBadRequest, "RZ-RT-033")
	l.wantIdle()
}

// TestFederatedPersistedQueries covers the documents that clients leave on a Node with
// an operation on a supergraph: each registers once the operation has a plan, and never
// when it does not fit the supergraph, is past a limit or has no plan. It then runs by
// its hash on every Route that takes one, under the checks of that.
func TestFederatedPersistedQueries(t *testing.T) {
	const document, want = "{ books(take: 2) { title } }", `{"books":[{"title":"Tales"},{"title":"Compilers"}]}`
	l := newLibrary(t, nil)
	sdl := supergraph(t, version2)
	l.serve(bundle{supergraph: version2, route: attached("wide"), docs: []string{
		operationRules("wide", `{maxAliases: 200}`, ""), operationRules("small", `{maxComplexity: 2}`, ""), operationRules("off", `{automaticPersistedQueries: false}`, ""),
		libraryRoute("small", "/small", sdl, attached("small")), libraryRoute("off", "/off", sdl, attached("off")),
	}})
	unknown := func(document string) {
		t.Helper()
		if message := l.wantRefused(l.ask("/library", `{`+persisted(document)+`}`), http.StatusOK, gql.CodeQueryNotFound); message != "PersistedQueryNotFound" {
			t.Errorf("the message is %q", message)
		}
	}
	unknown(document)
	for _, bad := range []string{"{ audit }", "{ books(take: 6000) { title } }", lends(101)} {
		l.wantRefused(l.ask("/library", operation(bad, `,`+persisted(bad))), http.StatusBadRequest, "RZ-RT-033")
		unknown(bad)
	}
	// A Route that registers none.
	wantResult(t, l.ask("/off", operation(document, `,`+persisted(document))))
	l.ups.take()
	unknown(document)

	if got := wantResult(t, l.ask("/library", operation(document, `,`+persisted(document)))); got != want {
		t.Fatalf("the document with its hash has the data %s, want %s", got, want)
	}
	for how, res := range map[string]result{
		"the hash alone":          l.ask("/library", `{`+persisted(document)+`}`),
		"the hash alone in a GET": l.get("/library?extensions=" + url.QueryEscape(strings.TrimPrefix(persisted(document), `"extensions":`))),
	} {
		if got := wantResult(t, res); got != want {
			t.Errorf("%s has the data %s, want %s", how, got, want)
		}
	}
	l.ups.take()
	if message := l.wantRefused(l.ask("/small", `{`+persisted(document)+`}`), http.StatusBadRequest, "RZ-RT-033"); !strings.Contains(message, "over the limit of 2") {
		t.Errorf("a Route with a lower limit refuses it with %q", message)
	}
	if message := l.wantRefused(l.ask("/off", `{`+persisted(document)+`}`), http.StatusOK, gql.CodeQueryNotSupported); message != "PersistedQueryNotSupported" {
		t.Errorf("a Route that registers none answers %q", message)
	}
	l.wantIdle()
}
