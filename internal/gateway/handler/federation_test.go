// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package handler

import (
	"context"
	"encoding/json"
	"errors"
	"maps"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/ravindu-rev/ruralz/internal/config/revision"
	"github.com/ravindu-rev/ruralz/internal/filter"
	"github.com/ravindu-rev/ruralz/internal/gateway/body"
	"github.com/ravindu-rev/ruralz/internal/gateway/snapshot"
	gql "github.com/ravindu-rev/ruralz/internal/graphql"
	"github.com/ravindu-rev/ruralz/internal/phase"
	"github.com/ravindu-rev/ruralz/internal/testkit/mockgraph"
	"github.com/ravindu-rev/ruralz/pkg/config/v1alpha1"
)

// Routes with a supergraph as a Node serves them
// (docs/architecture/07-multi-protocol.md "GraphQL"): the Bundle compiled, the Filters
// of the release in their chain, the engine behind them, and what the legs of the
// subgraphs send.

// The supergraphs of the library, one for each version of federation.
const (
	version1 = "v1-three"
	version2 = "v2-three"
)

// supergraph returns the text of a supergraph of the library.
func supergraph(t testing.TB, name string) string {
	t.Helper()
	b, err := os.ReadFile(filepath.Join("..", "..", "graphql", "supergraph", "testdata", name+".graphql")) //nolint:gosec // The path is one of that package's testdata.
	if err != nil {
		t.Fatal(err)
	}
	return string(b)
}

// library is a Node with the Route library on /library, whose subgraphs are the
// services of a mockgraph.Library, each behind an Upstream of its name.
type library struct {
	*served
	services mockgraph.Library
	// instead answers in the place of a service, by the name of that.
	instead map[string]func(sent) reply
}

// newLibrary returns a library whose Policies of the types in replace are built by the
// Factories there, on a kit that mods change. It serves nothing yet.
func newLibrary(t *testing.T, replace map[v1alpha1.PolicyType]filter.Factory, mods ...func(*kitOptions)) *library {
	t.Helper()
	l := &library{services: mockgraph.NewLibrary(), instead: map[string]func(sent) reply{}}
	l.served = newServed(t, replace, func(s sent) reply {
		answer := l.instead[s.subgraph()]
		switch {
		case answer != nil:
			return answer(s)
		case s.header.Get("Upgrade") != "":
			return l.ups.opens(s)
		default:
			return l.answer(s)
		}
	}, mods...)
	return l
}

// subgraph returns the name of the subgraph that s goes to.
func (s sent) subgraph() string {
	name, _, _ := strings.Cut(s.host, ".")
	return name
}

// answer returns the answer of the service that s goes to.
func (l *library) answer(s sent) reply {
	return jsonReply(string(l.services[s.subgraph()].Answer(s.header, []byte(s.body))))
}

// saying returns the answers of the services under the Cache-Control cacheControl.
func (l *library) saying(cacheControl string) func(sent) reply {
	return func(s sent) reply {
		r := l.answer(s)
		r.header.Set("Cache-Control", cacheControl)
		return r
	}
}

// bundle is what the Bundle of a library consists of.
type bundle struct {
	// supergraph is the name of the supergraph.
	supergraph string
	// edge and route are further spec lines of the Gateway and of the Route library,
	// and upstreams those of the Upstreams by their names.
	edge, route string
	upstreams   map[string]string
	// docs are further resources, and files what these pin.
	docs  []string
	files map[string]string
}

// serve has the Node serve b.
func (l *library) serve(b bundle) *snapshot.Snapshot {
	l.t.Helper()
	sdl := supergraph(l.t, b.supergraph)
	files := map[string]string{graphFile: sdl}
	maps.Copy(files, b.files)
	docs := []string{edge(b.edge), libraryRoute("library", "/library", sdl, b.route)}
	for _, name := range slices.Sorted(maps.Keys(l.services)) {
		docs = append(docs, graphUpstream(name, b.upstreams[name]))
	}
	return l.apply(files, append(docs, b.docs...)...)
}

// graphFile is where the Bundle of a library has its supergraph.
const graphFile = "graphs/library.graphql"

// libraryRoute returns the Route name on path with the supergraph sdl in graphFile, and
// the spec lines extra.
func libraryRoute(name, path, sdl, extra string) string {
	return resource("Route", name, "  match:\n    path:\n      exact: "+path+"\n  graphql:\n    supergraph:\n      file: "+graphFile+"\n      digest: \""+
		revision.Sum([]byte(sdl)).String()+"\"\n    subgraphs:\n"+
		"      - name: books\n        upstream: books\n      - name: loans\n        upstream: loans\n      - name: people\n        upstream: people\n"+extra)
}

// asked returns the names of the subgraphs that got a request since the last call, in
// the order of these.
func (l *library) asked() string {
	var names []string
	for _, s := range l.ups.take() {
		names = append(names, s.subgraph())
	}
	return strings.Join(names, " ")
}

// alphabetic returns the words of s in the order of the alphabet: the order of
// requests that run at one time says nothing.
func alphabetic(s string) string {
	words := strings.Fields(s)
	slices.Sort(words)
	return strings.Join(words, " ")
}

// wantIdle checks that nothing of a request is left: no memory and no in-flight unit.
func (l *library) wantIdle() {
	l.t.Helper()
	if used, units := l.budget.Used(), l.units.InUse(); used != 0 || units != 0 {
		l.t.Errorf("%d bytes and %d in-flight units stay taken after the requests", used, units)
	}
}

// TestFederatedResults covers the result of an operation on the two versions of a
// supergraph, and which subgraphs are asked for it: a POST and a GET alike.
func TestFederatedResults(t *testing.T) {
	const both = ""
	for _, tt := range []struct {
		name string
		// version is the supergraph, both for each of the two.
		version, document, variables, result string
		// asked are the subgraphs that get a request, in the order of the alphabet.
		asked string
	}{
		{
			"an entity over three subgraphs", both, `{ book(isbn: "1") { title loans { borrower { name email } } } }`, "",
			`{"book":{"title":"Notes","loans":[{"borrower":{"name":"Grace","email":"grace@library.example"}}]}}`, "books loans people",
		},
		{
			"a list of entities", both, `{ overdue { id book { title } borrower { name } } }`, "",
			`{"overdue":[{"id":"l1","book":{"title":"Notes"},"borrower":{"name":"Grace"}}]}`, "books loans people",
		},
		{
			"@requires", version1, `{ book(isbn: "1") { postage } }`, "",
			`{"book":{"postage":400}}`, "books loans",
		},
		{
			"@requires with a field of an object", version2, `{ book(isbn: "1") { postage } }`, "",
			`{"book":{"postage":600}}`, "books loans",
		},
		{
			"@requires beside an argument", version2, `query($e: Boolean) { book(isbn: "2") { postage(express: $e) } }`, `{"e":true}`,
			`{"book":{"postage":2280}}`, "books loans",
		},
		{
			"@requires of a field that is null", version2, `{ book(isbn: "3") { title postage } }`, "",
			`{"book":{"title":"Tales","postage":null}}`, "books loans",
		},
		{
			"@provides", both, `{ book(isbn: "1") { author { name } } }`, "",
			`{"book":{"author":{"name":"Ada"}}}`, "books",
		},
		{
			"a field beside what @provides gives", both, `{ book(isbn: "1") { author { name email } } }`, "",
			`{"book":{"author":{"name":"Ada","email":"ada@library.example"}}}`, "books people",
		},
		{
			"@override", version2, `{ book(isbn: "1") { rating } }`, "",
			`{"book":{"rating":4.5}}`, "books loans",
		},
		{
			"an interface", version2, `{ book(isbn: "1") { ... on Item { title } } }`, "",
			`{"book":{"title":"Notes"}}`, "books",
		},
		{
			"a union", version2, `{ search(text: "n") { __typename ... on Book { title rating } ... on Person { name email } } }`, "",
			`{"search":[{"__typename":"Book","title":"Notes","rating":4.5},{"__typename":"Person","name":"Grace","email":"grace@library.example"}]}`, "books loans people",
		},
		{
			"a list by the value of a variable", version2, `query($n: Int) { books(take: $n) { title } }`, `{"n":2}`,
			`{"books":[{"title":"Tales"},{"title":"Compilers"}]}`, "books",
		},
		{
			"a field of every subgraph", version2, `{ version }`, "",
			`{"version":"1"}`, "books",
		},
		{
			"one field twice", both, `{ a: book(isbn: "1") { ...F } b: book(isbn: "2") { ...F } } fragment F on Book { t: title loans { id } }`, "",
			`{"a":{"t":"Notes","loans":[{"id":"l1"}]},"b":{"t":"Compilers","loans":[{"id":"l2"}]}}`, "books loans loans",
		},
		{
			"a part that a variable leaves out", both, `query($l: Boolean!) { book(isbn: "1") { title loans @include(if: $l) { id } } }`, `{"l":false}`,
			`{"book":{"title":"Notes"}}`, "books",
		},
		{
			"an entity that there is not", both, `{ book(isbn: "7") { title loans { id } } }`, "",
			`{"book":null}`, "books",
		},
		{
			"introspection", both, `{ __typename __type(name: "Place") { name fields { name } } }`, "",
			`{"__typename":"Query","__type":{"name":"Place","fields":[{"name":"hall"},{"name":"shelf"}]}}`, "",
		},
		{
			"introspection past what is @inaccessible", version2,
			`{ person: __type(name: "Person") { fields { name } } wear: __type(name: "Wear") { enumValues { name } } __schema { queryType { fields { name } } } }`, "",
			`{"person":{"fields":[{"name":"id"},{"name":"name"},{"name":"email"},{"name":"loans"}]},"wear":{"enumValues":[{"name":"NEW"},{"name":"USED"}]},` +
				`"__schema":{"queryType":{"fields":[{"name":"book"},{"name":"books"},{"name":"search"},{"name":"overdue"},{"name":"me"},{"name":"version"}]}}}`, "",
		},
	} {
		versions := []string{tt.version}
		if tt.version == both {
			versions = []string{version1, version2}
		}
		for _, version := range versions {
			t.Run(tt.name+" of "+version, func(t *testing.T) {
				l := newLibrary(t, nil)
				l.serve(bundle{supergraph: version})
				rest, query := "", []string{"query", tt.document}
				if tt.variables != "" {
					rest, query = `,"variables":`+tt.variables, append(query, "variables", tt.variables)
				}
				get := inQuery(query...)
				for how, res := range map[string]result{
					"POST": l.ask("/library", operation(tt.document, rest)), "GET": l.get("/library" + strings.TrimPrefix(get, "/graphql")),
				} {
					if want := `{"data":` + tt.result + `}`; res.Code != http.StatusOK || res.Body.String() != want {
						t.Fatalf("a %s is answered %d %s, want 200 %s", how, res.Code, res.Body, want)
					}
					h := res.Header()
					if h.Get("Content-Type") != gql.MediaTypeJSON || h.Get("Content-Length") != strconv.Itoa(res.Body.Len()) || h.Get("Vary") != "Accept" {
						t.Errorf("a %s is answered with the header fields %v", how, h)
					}
				}
				if got, want := alphabetic(l.asked()), alphabetic(tt.asked+" "+tt.asked); got != want {
					t.Errorf("both requests asked %q, want %q", got, want)
				}
				l.wantIdle()
			})
		}
	}
}

// wantResult checks that res is a GraphQL result with these errors, each as "<path>
// <code> <message>" without what it lacks, and returns its data.
func wantResult(t *testing.T, res result, want ...string) string {
	t.Helper()
	var body struct {
		Data   json.RawMessage
		Errors []struct {
			Message    string
			Path       []any
			Extensions map[string]any
		}
	}
	if err := json.Unmarshal(res.Body.Bytes(), &body); err != nil || res.Code != http.StatusOK {
		t.Fatalf("answered %d %s, want 200 and a GraphQL result", res.Code, res.Body)
	}
	got := make([]string, len(body.Errors))
	for i, e := range body.Errors {
		path := make([]string, len(e.Path))
		for i, p := range e.Path {
			path[i] = strings.Trim(jsonOf(p), `"`)
		}
		code, _ := e.Extensions["code"].(string)
		got[i] = strings.Join(strings.Fields(strings.Join(path, ".")+" "+code+" "+e.Message), " ")
	}
	if !slices.Equal(got, want) {
		t.Fatalf("the errors of the result are\n%s\nwant\n%s", strings.Join(got, "\n"), strings.Join(want, "\n"))
	}
	return string(body.Data)
}

// jsonOf returns v as JSON.
func jsonOf(v any) string {
	b, _ := json.Marshal(v)
	return string(b)
}

// TestFederatedMutation covers the fields of a mutation: one runs after the other, each
// with all that other subgraphs add to it, and also after one that failed.
func TestFederatedMutation(t *testing.T) {
	for _, tt := range []struct {
		name, document, result string
		errors                 []string
		// asked are the subgraphs, in the order in which they get the requests.
		asked string
	}{
		{
			"two fields of two subgraphs", `mutation { add: addBook(book: {isbn: "1", title: "New"}) { title loans { id } } lend(isbn: "2", to: "p1") { id borrower { name } } }`,
			`{"add":{"title":"New","loans":[{"id":"l1"}]},"lend":{"id":"l3","borrower":{"name":"Ada"}}}`, nil, "books loans loans people",
		},
		{
			"two fields the other way round", `mutation { lend(isbn: "2", to: "p1") { id borrower { name } } add: addBook(book: {isbn: "1", title: "New"}) { title loans { id } } }`,
			`{"lend":{"id":"l3","borrower":{"name":"Ada"}},"add":{"title":"New","loans":[{"id":"l1"}]}}`, nil, "loans people books loans",
		},
		{
			"two fields of one subgraph", `mutation { a: addBook(book: {isbn: "8", title: "A"}) { title } b: addBook(book: {isbn: "9", title: "B"}) { title } }`,
			`{"a":{"title":"A"},"b":{"title":"B"}}`, nil, "books books",
		},
		{
			"a field after one that failed", `mutation { addBook(book: {isbn: "8", title: ""}) { title } lend(isbn: "2", to: "p1") { id } }`,
			`{"addBook":null,"lend":{"id":"l3"}}`,
			[]string{"addBook NO_TITLE a book has a title"},
			"books loans",
		},
	} {
		for _, version := range []string{version1, version2} {
			t.Run(tt.name+" of "+version, func(t *testing.T) {
				l := newLibrary(t, nil)
				l.serve(bundle{supergraph: version})
				if got := wantResult(t, l.ask("/library", operation(tt.document, "")), tt.errors...); got != tt.result {
					t.Errorf("the data is %s, want %s", got, tt.result)
				}
				if got := l.asked(); got != tt.asked {
					t.Errorf("asked %q, want %q", got, tt.asked)
				}
				l.wantIdle()
			})
		}
	}
}

// TestSubgraphRequest covers what a subgraph gets: a POST to the path of its url in the
// supergraph, on the Endpoint of its Upstream, with the header fields of the client but
// for those about its body, a range or a response that it has, and with nothing of its
// query string, its body or its trailers.
func TestSubgraphRequest(t *testing.T) {
	l := newLibrary(t, nil)
	l.serve(bundle{supergraph: version2})
	r := l.request(http.MethodPost, "/library?tenant=evil&debug=1", operation(`{ book(isbn: "secret") { title rating } }`, ""),
		"Content-Type", "application/json; charset=utf-8", "Accept", "text/html", "Accept-Encoding", "gzip", "Accept-Language", "de", "Authorization", "Bearer p1",
		"Cookie", "a=b", "X-Tenant", "acme", "Content-Language", "de", "Content-Digest", "sha-256=:x:", "Repr-Digest", "sha-256=:x:", "Digest", "sha-256=x",
		"If-None-Match", `"v1"`, "If-Modified-Since", "Thu, 01 Oct 2026 12:00:00 GMT", "If-Match", "*", "If-Range", `"v1"`, "Range", "bytes=0-1",
		"Connection", "X-Hop", "X-Hop", "1", "Trailer", "X-Sum", "User-Agent", "app")
	r.Trailer = http.Header{"X-Sum": {"7"}}
	l.instead[mockgraph.Books] = func(sent) reply {
		return jsonReply(`{"data":{"book":{"__typename":"Book","title":"Notes","isbn":"1"}}}`)
	}
	if got, want := wantResult(t, l.do(r)), `{"book":{"title":"Notes","rating":4.5}}`; got != want {
		t.Fatalf("the data is %s, want %s", got, want)
	}
	got := l.ups.take()
	if len(got) != 2 {
		t.Fatalf("the subgraphs got %d requests, want 2: %+v", len(got), got)
	}
	want := http.Header{
		"Accept": {"application/graphql-response+json, application/json;q=0.9"}, "Accept-Encoding": {"identity"}, "Accept-Language": {"de"},
		"Authorization": {"Bearer p1"}, "Content-Type": {"application/json"}, "Cookie": {"a=b"}, "Traceparent": {firstTrace}, "User-Agent": {"app"},
		"Via": {"1.1 ruralz"}, "X-Forwarded-For": {"192.0.2.10"}, "X-Forwarded-Host": {"example.com"}, "X-Forwarded-Proto": {"http"}, "X-Tenant": {"acme"},
	}
	for i, tt := range []struct{ host, path, variables string }{
		{"books.example:4000", "/graphql", `{"v1":"secret"}`},
		{"loans.example:4000", "/v1/graph", `{"representations":[{"__typename":"Book","isbn":"1"}]}`},
	} {
		s := got[i]
		if s.method != http.MethodPost || s.host != tt.host || s.uri != tt.path {
			t.Errorf("request %d is a %s of %s to %s, want a POST of %s to %s", i, s.method, s.uri, s.host, tt.path, tt.host)
		}
		want["Content-Length"] = []string{strconv.Itoa(len(s.body))}
		if !maps.EqualFunc(s.header, want, slices.Equal[[]string]) || s.length != int64(len(s.body)) {
			t.Errorf("request %d has the header fields\n%v and the length %d, want\n%v", i, s.header, s.length, want)
		}
		var body map[string]json.RawMessage
		if err := json.Unmarshal([]byte(s.body), &body); err != nil || len(body) != 2 || body["query"] == nil || string(body["variables"]) != tt.variables {
			t.Errorf("request %d has the body %s, want a query with the variables %s alone", i, s.body, tt.variables)
		}
	}
	rec := l.last()
	if rec.Upstream != mockgraph.Loans || rec.Endpoint != "loans.example:4000" || rec.Attempts != 1 || rec.Code != "" || rec.Status != http.StatusOK {
		t.Errorf("the access record names %q at %q after %d attempts, with %d %q", rec.Upstream, rec.Endpoint, rec.Attempts, rec.Status, rec.Code)
	}
	l.wantIdle()
}

// TestSubgraphUpstreamPolicies covers the Policies of a subgraph's Upstream: they see
// the request that the plan has for it, and what they make of that goes to it alone.
func TestSubgraphUpstreamPolicies(t *testing.T) {
	l := newLibrary(t, nil)
	l.serve(bundle{
		supergraph: version2,
		upstreams:  map[string]string{mockgraph.Loans: attached("sign")},
		docs: []string{policy("sign", v1alpha1.PolicyTypeTransformRequest, `{"set":[`+
			`{"target":"path","valueExpression":"\"/api\" + request.path"},`+
			`{"target":"query","name":"tenant","valueExpression":"\"acme\""},`+
			`{"target":"query","name":"client","valueExpression":"string(request.query.size())"},`+
			`{"target":"header","name":"X-Method","valueExpression":"request.method"},`+
			`{"target":"body","name":"extensions","valueExpression":"{\"of\": request.body.variables.representations[0].isbn}"}]}`, "")},
	})
	if got, want := wantResult(t, l.ask("/library?debug=1", operation(`{ book(isbn: "1") { title rating } }`, ""))), `{"book":{"title":"Notes","rating":4.5}}`; got != want {
		t.Fatalf("the data is %s, want %s", got, want)
	}
	got := l.ups.take()
	if len(got) != 2 {
		t.Fatalf("the subgraphs got %d requests, want 2: %+v", len(got), got)
	}
	if s := got[0]; s.uri != "/graphql" || s.header.Get("X-Method") != "" || strings.Contains(s.body, "extensions") {
		t.Errorf("the Policy of another Upstream changed the request %+v", s)
	}
	if s := got[1]; s.uri != "/api/v1/graph?tenant=acme&client=0" || s.header.Get("X-Method") != http.MethodPost || !strings.HasSuffix(s.body, `,"extensions":{"of":"1"}}`) {
		t.Errorf("the subgraph got %s %s with %v", s.uri, s.body, s.header)
	}
}

// TestSubgraphFails covers a subgraph that fails: the client gets what the others gave,
// null in the place of what this one had to give, and one error for it, in the words of
// the Node unless the subgraph had some of its own. More than that is for the log.
func TestSubgraphFails(t *testing.T) {
	const silent, status, noResult = "a subgraph did not answer", "a subgraph answered with an error", "a subgraph answered with no GraphQL result"
	always := func(r reply) func(*library) func(sent) reply {
		return func(*library) func(sent) reply { return func(sent) reply { return r } }
	}
	typed := func(status int, contentType, body string) reply {
		return reply{status: status, header: http.Header{"Content-Type": {contentType}}, body: body}
	}
	for _, tt := range []struct {
		name   string
		answer func(l *library) func(sent) reply
		// upstream has the spec lines of the subgraph's Upstream.
		upstream string
		// want is the error of the result, and cause what the log has of it.
		want, cause string
		// attempts are those of the leg.
		attempts int
	}{
		{"a connection that is reset", always(reply{err: errors.New("reset")}), "  retries:\n    attempts: 0\n", "book RZ-UP-004 " + silent, "RZ-UP-004", 1},
		{"a connection that is reset after a retry", always(reply{err: errors.New("reset")}), "", "book RZ-UP-007 " + silent, "RZ-UP-007", 2},
		{"no connection", always(reply{err: &net.OpError{Op: "dial", Err: errors.New("refused")}}), "  retries:\n    attempts: 0\n", "book RZ-UP-001 " + silent, "refused", 1},
		{"no connection after a retry", always(reply{err: &net.OpError{Op: "dial", Err: errors.New("refused")}}), "", "book RZ-UP-007 " + silent, "refused", 2},
		{
			"a timeout of the Upstream", func(l *library) func(sent) reply {
				return func(s sent) reply {
					l.clk.Advance(2 * time.Second)
					<-s.gone
					return reply{err: context.Canceled}
				}
			}, "  timeout: 2s\n", "book RZ-UP-003 " + silent, "RZ-UP-003", 1,
		},
		{"a Policy of the Upstream that cannot decide", always(reply{}), attached("region"), "book RZ-RT-011 " + silent, "RZ-RT-011", 0},
		{"a status without a result", always(typed(503, "text/plain", "busy")), "", "book RZ-UP-011 " + status, "the status 503", 2},
		{"a redirect", always(reply{status: 302, header: http.Header{"Location": {"/other"}}}), "", "book RZ-UP-011 " + status, "the status 302", 1},
		{"nothing", always(reply{status: 204}), "", "book RZ-RT-015 " + noResult, "no GraphQL result", 1},
		{"a page", always(typed(200, "text/html", "<p>down</p>")), "", "book RZ-RT-015 " + noResult, "no GraphQL result", 1},
		{"broken JSON", always(jsonReply(`{"data":{"_entities":[{"rating":4.5}`)), "", "book RZ-RT-015 " + noResult, "no GraphQL result", 1},
		{"a name twice", always(jsonReply(`{"data":{"_entities":[{"rating":4.5}]},"data":null}`)), "", "book RZ-RT-015 " + noResult, "no GraphQL result", 1},
		{"JSON that is no result", always(jsonReply(`{"rating":4.5}`)), "", "book RZ-RT-015 " + noResult, "no GraphQL result", 1},
		{"no entry for the entity", always(jsonReply(`{"data":{"_entities":[]}}`)), "", "book RZ-RT-015 " + noResult, "", 1},
		{
			"an error of its own", always(jsonReply(`{"errors":[{"message":"no rating today","path":["_entities",0,"rating"],"locations":[{"line":1,"column":7}],` +
				`"extensions":{"code":"LATER","service":"loans-7","stacktrace":["at loans.go:7"]},"at":"loans-7"}],"data":{"_entities":[{"rating":null}]}}`)), "",
			"book.rating LATER no rating today", "has sent 1 errors", 1,
		},
		{
			"an error of its own under a status", always(typed(500, "application/json", `{"errors":[{"message":"no rating today"}],"data":null}`)), "",
			"book no rating today", "has sent 1 errors", 1,
		},
	} {
		t.Run(tt.name, func(t *testing.T) {
			l := newLibrary(t, nil)
			l.instead[mockgraph.Loans] = tt.answer(l)
			l.serve(bundle{
				supergraph: version2, upstreams: map[string]string{mockgraph.Loans: tt.upstream},
				docs: []string{policy("region", v1alpha1.PolicyTypeTransformRequest, `{"set":[{"target":"header","name":"X-Region","valueExpression":"request.headers[\"x-region\"]"}]}`, "")},
			})
			res := l.ask("/library", operation(`{ book(isbn: "1") { title rating } }`, ""))
			if got, want := wantResult(t, res, tt.want), `{"book":{"title":"Notes","rating":null}}`; got != want {
				t.Errorf("the data is %s, want %s", got, want)
			}
			for _, word := range []string{"loans", "locations", "stacktrace"} {
				if strings.Contains(res.Body.String(), word) {
					t.Errorf("the client reads %q in %s", word, res.Body)
				}
			}
			if got := res.Header().Get("Cache-Control"); got != noStore {
				t.Errorf("a result with errors has Cache-Control %q", got)
			}
			if !l.logs.has(`DEBUG a GraphQL result has errors resource_kind=Route resource_name=library error=subgraph "loans"`) || !l.logs.has(tt.cause) {
				t.Errorf("the log has no line of the subgraph with %q", tt.cause)
			}
			if rec := l.last(); rec.Status != http.StatusOK || rec.Code != "" || rec.Upstream != mockgraph.Loans || rec.Attempts != tt.attempts {
				t.Errorf("the access record has %d %q of the Upstream %q after %d attempts, want 200 of loans after %d", rec.Status, rec.Code, rec.Upstream, rec.Attempts, tt.attempts)
			}
			l.wantIdle()
		})
	}
}

// TestSubgraphPolicyAnswers covers a Policy of a subgraph's Upstream that answers in the
// place of the subgraph: its body is the answer, whatever its status is, and a denial
// with a code is a subgraph that did not answer for that.
func TestSubgraphPolicyAnswers(t *testing.T) {
	const rated, unrated = `{"book":{"title":"Notes","rating":1.5}}`, `{"book":{"title":"Notes","rating":null}}`
	for _, tt := range []struct {
		name string
		made *filter.Response
		data string
		// errors are those of the result, as wantResult has them.
		errors []string
	}{
		{"a result", &filter.Response{Status: http.StatusOK, Body: []byte(`{"data":{"_entities":[{"rating":1.5}]}}`)}, rated, nil},
		{"a result under another status", &filter.Response{Status: http.StatusTeapot, Body: []byte(`{"data":{"_entities":[{"rating":1.5}]}}`)}, rated, nil},
		{"no result", &filter.Response{Status: http.StatusServiceUnavailable, Body: []byte("busy")}, unrated, []string{"book RZ-RT-015 a subgraph answered with no GraphQL result"}},
		{"nothing", &filter.Response{Status: http.StatusNoContent}, unrated, []string{"book RZ-RT-015 a subgraph answered with no GraphQL result"}},
		{"a denial", &filter.Response{Status: http.StatusForbidden, Code: "RZ-AUTH-010"}, unrated, []string{"book RZ-AUTH-010 a subgraph did not answer"}},
	} {
		t.Run(tt.name, func(t *testing.T) {
			l := newLibrary(t, map[v1alpha1.PolicyType]filter.Factory{v1alpha1.PolicyTypeHeaders: answers{tt.made}})
			l.serve(bundle{
				supergraph: version2, upstreams: map[string]string{mockgraph.Loans: attached("answers")},
				docs: []string{policy("answers", v1alpha1.PolicyTypeHeaders, `{"request":{"remove":["x-none"]}}`, "")},
			})
			if got := wantResult(t, l.ask("/library", operation(`{ book(isbn: "1") { title rating } }`, "")), tt.errors...); got != tt.data {
				t.Errorf("the data is %s, want %s", got, tt.data)
			}
			if got := l.asked(); got != mockgraph.Books {
				t.Errorf("asked %q, want books alone", got)
			}
			l.wantIdle()
		})
	}
}

// answers builds Filters that answer each attempt of a leg in the place of its Upstream.
type answers struct{ with *filter.Response }

// Build implements filter.Factory.
func (f answers) Build(context.Context, filter.BuildEnv) (filter.Filter, error) {
	return filterFunc(func(_ context.Context, p phase.Phase, _ filter.Exchange) filter.Result {
		if p != phase.OnUpstreamRequest {
			return filter.Next()
		}
		return filter.Reply(f.with)
	}), nil
}

// TestSubgraphPanics covers a fault of the Node in a request to a subgraph: it is the
// failure of this one request, and the log has its type and its stack, and never its
// text, which may hold data of the client.
func TestSubgraphPanics(t *testing.T) {
	const secret = "of the client"
	l := newLibrary(t, nil)
	l.serve(bundle{supergraph: version2})
	l.instead[mockgraph.Loans] = func(sent) reply { panic(secret) }
	document := operation(`{ book(isbn: "1") { title rating } }`, "")
	res := l.ask("/library", document)
	if got, want := wantResult(t, res, "book RZ-RT-015 a subgraph did not answer"), `{"book":{"title":"Notes","rating":null}}`; got != want {
		t.Errorf("the data is %s, want %s", got, want)
	}
	if !l.logs.has("ERROR subgraph request panic recovered resource_kind=Route resource_name=library upstream=loans panic_type=string stack=") {
		t.Error("the log has no line of the fault")
	}
	if l.logs.has(secret) {
		t.Error("the log has the text of the panic")
	}
	l.wantIdle()
	delete(l.instead, mockgraph.Loans)
	wantResult(t, l.ask("/library", document))
}

// TestHiddenValueOfASubgraph covers a value that is @inaccessible and that a subgraph
// returns all the same: the client gets null, and an error that does not name it.
func TestHiddenValueOfASubgraph(t *testing.T) {
	l := newLibrary(t, nil)
	l.serve(bundle{supergraph: version2})
	l.instead[mockgraph.Loans] = func(sent) reply {
		return jsonReply(`{"data":{"_entities":[{"__typename":"Book","wear":"LOST"}]}}`)
	}
	res := l.ask("/library", operation(`{ book(isbn: "1") { title wear } }`, ""))
	if got, want := wantResult(t, res, "book.wear RZ-RT-015 a value from a subgraph does not fit its field"), `{"book":{"title":"Notes","wear":null}}`; got != want {
		t.Errorf("the data is %s, want %s", got, want)
	}
	if strings.Contains(res.Body.String(), "LOST") {
		t.Errorf("the client reads the hidden value in %s", res.Body)
	}
}

// TestFederatedAccept covers the media type of what the Node writes itself, a result and
// a refusal: that of GraphQL over HTTP for a client whose Accept names it, and
// application/json for any other.
func TestFederatedAccept(t *testing.T) {
	l := newLibrary(t, nil)
	l.serve(bundle{supergraph: version2})
	for _, tt := range []struct{ name, accept, want string }{
		{"the media type of GraphQL over HTTP", "application/json;q=0.9, application/graphql-response+json", gql.MediaTypeResult},
		{"the older one", "application/json", gql.MediaTypeJSON},
		{"any", "*/*", gql.MediaTypeJSON},
	} {
		for document, status := range map[string]int{"{ version }": http.StatusOK, "{ audit }": http.StatusBadRequest} {
			res := l.ask("/library", operation(document, ""), "Accept", tt.accept)
			if got := res.Header().Get("Content-Type"); res.Code != status || got != tt.want {
				t.Errorf("%s: %s is answered with %d of %q, want %d of %s", tt.name, document, res.Code, got, status, tt.want)
			}
		}
	}
}

// spend takes all of the buffer budget that gates may take, and returns what gives it
// back.
func (n *served) spend() func() {
	var taken body.Account
	taken.Bind(n.budget, body.Gate, 0)
	for taken.Reserve(body.Increment) == nil { //nolint:revive // the loop spends what gates may take
	}
	return taken.ReleaseAll
}

// TestFederatedOperationEnds covers an operation that ends without a result: the client
// gets the reason and no part of the result, no subgraph is asked any more, and nothing
// stays reserved.
func TestFederatedOperationEnds(t *testing.T) {
	const limited = "  limits:\n    maxResponseBodyBytes: 1024\n"
	padded := func(n int) func(*library) func(sent) reply {
		return func(l *library) func(sent) reply {
			return func(s sent) reply {
				r := l.answer(s)
				r.body = strings.Repeat(" ", n-len(r.body)) + r.body
				return r
			}
		}
	}
	for _, tt := range []struct {
		name, edge, route string
		// books and loans answer in the place of the services, nil for the services.
		books, loans func(*library) func(sent) reply
		status       int
		code         string
		// problem is set for an answer that says nothing of GraphQL.
		problem bool
	}{
		{name: "answers at the limit together", edge: limited, books: padded(512), loans: padded(512), status: http.StatusOK},
		{name: "answers over the limit together", edge: limited, books: padded(512), loans: padded(513), status: http.StatusBadGateway, code: "RZ-RT-015"},
		{name: "one answer over the limit", edge: limited, loans: padded(1025), status: http.StatusBadGateway, code: "RZ-RT-015"},
		{
			name: "no memory for an answer", loans: func(l *library) func(sent) reply {
				return func(s sent) reply {
					l.t.Cleanup(l.spend())
					r := l.answer(s)
					r.body += strings.Repeat(" ", 1<<20)
					return r
				}
			}, status: http.StatusServiceUnavailable, code: "RZ-RT-004", problem: true,
		},
		{
			name: "the time of the Route over during a request", route: "  timeout: 2s\n", loans: func(l *library) func(sent) reply {
				return func(s sent) reply {
					l.clk.Advance(3 * time.Second)
					<-s.gone
					return reply{err: context.Canceled}
				}
			}, status: http.StatusGatewayTimeout, code: "RZ-UP-003", problem: true,
		},
		{
			name: "the time of the Route over with the last answer", route: "  timeout: 2s\n", loans: func(l *library) func(sent) reply {
				return func(s sent) reply {
					l.clk.Advance(2 * time.Second)
					return l.answer(s)
				}
			}, status: http.StatusGatewayTimeout, code: "RZ-UP-003", problem: true,
		},
	} {
		t.Run(tt.name, func(t *testing.T) {
			l := newLibrary(t, nil)
			for name, answer := range map[string]func(*library) func(sent) reply{mockgraph.Books: tt.books, mockgraph.Loans: tt.loans} {
				if answer != nil {
					l.instead[name] = answer(l)
				}
			}
			l.serve(bundle{supergraph: version2, edge: tt.edge, route: tt.route})
			held := l.budget.Used()
			res := l.ask("/library", operation(`{ book(isbn: "1") { title loans { id } } more: __typename }`, ""))
			rec, asked := l.last(), l.asked()
			switch {
			case tt.code == "":
				if got, want := wantResult(t, res), `{"book":{"title":"Notes","loans":[{"id":"l1"}]},"more":"Query"}`; got != want {
					t.Errorf("the data is %s, want %s", got, want)
				}
			case tt.problem:
				wantProblem(t, res, tt.status, tt.code)
			default:
				l.wantRefused(res, tt.status, tt.code)
			}
			if rec.Status != tt.status || rec.Code != tt.code || rec.Upstream != mockgraph.Loans || rec.Endpoint != "loans.example:4000" {
				t.Errorf("the access record has %d %s of %s at %s, want %d %s of loans", rec.Status, rec.Code, rec.Upstream, rec.Endpoint, tt.status, tt.code)
			}
			if asked != "books loans" {
				t.Errorf("asked %q, want no request after the end", asked)
			}
			if units := l.units.InUse(); units != 0 {
				t.Errorf("%d in-flight units stay taken", units)
			}
			if name := "no memory for an answer"; tt.name != name && l.budget.Used() != held {
				t.Errorf("%d bytes of the budget stay taken", l.budget.Used()-held)
			}
		})
	}
}

// TestSubgraphUnits covers the in-flight units of an operation: one for the client's
// request and one for each request to a subgraph while it runs. A request that finds the
// ceiling full fails as one that has no answer, and the rest of the operation goes on.
func TestSubgraphUnits(t *testing.T) {
	l := newLibrary(t, nil)
	l.serve(bundle{supergraph: version2})
	var during []int64
	for _, name := range []string{mockgraph.Books, mockgraph.Loans} {
		l.instead[name] = func(s sent) reply {
			during = append(during, l.units.InUse())
			return l.answer(s)
		}
	}
	document := operation(`{ book(isbn: "1") { title rating } }`, "")
	wantResult(t, l.ask("/library", document))
	if !slices.Equal(during, []int64{2, 2}) {
		t.Errorf("the Node had %v units in use during the requests, want 2 each time", during)
	}
	l.wantIdle()

	l.instead[mockgraph.Books] = func(s sent) reply {
		if err := l.units.Acquire(l.units.Ceiling() - 2); err != nil {
			t.Error(err)
		}
		return l.answer(s)
	}
	l.ups.take()
	// The unit of the request to books, given back by then, is the only one left, and
	// that of loans takes it.
	if got, want := wantResult(t, l.ask("/library", document)), `{"book":{"title":"Notes","rating":4.5}}`; got != want {
		t.Errorf("with one unit left the data is %s, want %s", got, want)
	}
	l.units.Release(l.units.Ceiling() - 2)
	delete(l.instead, mockgraph.Books)
	if err := l.units.Acquire(l.units.Ceiling() - 1); err != nil {
		t.Fatal(err)
	}
	l.ups.take()
	if got, want := wantResult(t, l.ask("/library", document), "book RZ-RT-005 a subgraph did not answer"), `{"book":null}`; got != want {
		t.Errorf("without a unit the data is %s, want %s", got, want)
	}
	if got := l.asked(); got != "" {
		t.Errorf("a full Node asked %q", got)
	}
	l.units.Release(l.units.Ceiling() - 1)
	l.wantIdle()
}

// TestSubgraphBreaker covers the circuit breaker of a subgraph's Upstream: once it is
// open no operation asks that subgraph, and each goes on without it.
func TestSubgraphBreaker(t *testing.T) {
	l := newLibrary(t, nil)
	l.serve(bundle{supergraph: version2})
	l.instead[mockgraph.Loans] = func(sent) reply { return reply{status: http.StatusServiceUnavailable} }
	document := operation(`{ book(isbn: "1") { title rating } }`, "")
	const data = `{"book":{"title":"Notes","rating":null}}`
	// As many failed legs as a breaker needs to open.
	for range 20 {
		if got := wantResult(t, l.ask("/library", document), "book RZ-UP-011 a subgraph answered with an error"); got != data {
			t.Fatalf("the data is %s, want %s", got, data)
		}
	}
	l.ups.take()
	if got := wantResult(t, l.ask("/library", document), "book RZ-UP-005 a subgraph did not answer"); got != data {
		t.Errorf("the data is %s, want %s", got, data)
	}
	if got := l.asked(); got != "books" {
		t.Errorf("asked %q while the breaker is open, want books alone", got)
	}
	l.wantIdle()
}

// TestSubgraphRetries covers what a request to a subgraph is sent again for, the same
// request each time (docs/architecture/09-traffic-management-and-resilience.md "Retries").
// It is a POST whatever the client sent, so what it runs decides: by default one that only
// reads is repeated after a 503, for the result of a mutation too, and one that runs a field
// of a mutation only where no subgraph received it. The retryOn of an Upstream decides alone.
func TestSubgraphRetries(t *testing.T) {
	busy, unreached := reply{status: http.StatusServiceUnavailable}, reply{err: &net.OpError{Op: "dial", Err: errors.New("refused")}}
	const query, mutation = `{book(isbn:"1"){rating}}`, `mutation{lend(isbn:"2",to:"p1"){id borrower{name}}}`
	const byPost, byGet = "  retries:\n    retryOn: 'request.method == \"POST\" && response.status == 503'\n", "  retries:\n    retryOn: 'request.method == \"GET\"'\n"
	const failed = " RZ-UP-011 a subgraph answered with an error"
	for _, tt := range []struct {
		name, document string
		// fails is the subgraph that answers with first at first, and upstream has the
		// lines of its Upstream.
		fails, upstream string
		first           reply
		attempts        int
		errors          []string
	}{
		{"a query without a connection", query, mockgraph.Loans, "", unreached, 2, nil},
		{"a query with a 503", query, mockgraph.Loans, "", busy, 2, nil},
		{"a query with a 503 where the Upstream repeats a GET alone", query, mockgraph.Loans, byGet, busy, 1, []string{"book" + failed}},
		{"a mutation without a connection", mutation, mockgraph.Loans, "", unreached, 2, nil},
		{"a mutation with a 503", mutation, mockgraph.Loans, "", busy, 1, []string{"lend" + failed}},
		{"a mutation with a 503 where the Upstream repeats a POST", mutation, mockgraph.Loans, byPost, busy, 2, nil},
		{"the result of a mutation with a 503", mutation, mockgraph.People, "", busy, 2, nil},
	} {
		t.Run(tt.name, func(t *testing.T) {
			l := newLibrary(t, nil)
			l.serve(bundle{supergraph: version2, upstreams: map[string]string{tt.fails: tt.upstream}})
			attempts := 0
			l.instead[tt.fails] = func(s sent) reply {
				if attempts++; attempts == 1 {
					return tt.first
				}
				return l.answer(s)
			}
			if tt.document == query {
				wantResult(t, l.get("/library?query="+url.QueryEscape(query)), tt.errors...)
			} else {
				wantResult(t, l.ask("/library", operation(mutation, "")), tt.errors...)
			}
			all := l.ups.take()
			got := slices.DeleteFunc(slices.Clone(all), func(s sent) bool { return s.subgraph() != tt.fails })
			if len(got) != tt.attempts {
				t.Fatalf("%s got %d requests, want %d", tt.fails, len(got), tt.attempts)
			}
			for _, s := range got {
				if s.method != http.MethodPost || s.body != got[0].body {
					t.Errorf("an attempt sent %s %s, want the POST of %s", s.method, s.body, got[0].body)
				}
			}
			if all[len(all)-1].subgraph() == tt.fails && l.last().Attempts != tt.attempts {
				t.Errorf("the access record has %d attempts, want %d", l.last().Attempts, tt.attempts)
			}
			l.wantIdle()
		})
	}
}

// begin serves the request r in a goroutine of its own, and returns where its response
// comes.
func (l *library) begin(r *http.Request) <-chan result {
	done := make(chan result, 1)
	go func() { done <- l.do(r) }()
	return done
}

// post returns the request of a client that runs document on the Route library, with
// further header fields.
func (l *library) post(document string, fields ...string) *http.Request {
	return l.request(http.MethodPost, "/library", operation(document, ""), append([]string{"Content-Type", "application/json"}, fields...)...)
}

// TestSlowSubgraph covers a subgraph that does not answer for long: only the operations
// that ask it wait, however many they are.
func TestSlowSubgraph(t *testing.T) {
	const waiting = 100
	l := newLibrary(t, nil)
	sdl := supergraph(t, version2)
	l.serve(bundle{supergraph: version2, docs: []string{libraryRoute("other", "/other", sdl, "")}})
	var stuck atomic.Int64
	release := make(chan struct{})
	l.instead[mockgraph.Loans] = func(s sent) reply {
		stuck.Add(1)
		<-release
		return l.answer(s)
	}
	slow := make([]<-chan result, waiting)
	for i := range slow {
		slow[i] = l.begin(l.post(`{ overdue { id } }`))
	}
	waitUntil(t, "the operations that ask loans", func() bool { return stuck.Load() == waiting })
	for _, path := range []string{"/library", "/other"} {
		if got, want := wantResult(t, l.ask(path, operation(`{ book(isbn: "1") { title } me { name } }`, ""), "Authorization", "Bearer p1")), `{"book":{"title":"Notes"},"me":{"name":"Ada"}}`; got != want {
			t.Errorf("beside %d operations that wait, the data on %s is %s, want %s", waiting, path, got, want)
		}
	}
	close(release)
	for _, done := range slow {
		if got, want := wantResult(t, <-done), `{"overdue":[{"id":"l1"}]}`; got != want {
			t.Errorf("the data of an operation that waited is %s, want %s", got, want)
		}
	}
	l.wantIdle()
}

// TestClientsShareNothing covers two clients that send one operation at the same time:
// each has requests of its own to the subgraphs, with its own credentials, and its own
// result.
func TestClientsShareNothing(t *testing.T) {
	l := newLibrary(t, nil)
	l.serve(bundle{supergraph: version2})
	var arrived atomic.Int64
	both := make(chan struct{})
	l.instead[mockgraph.People] = func(s sent) reply {
		if arrived.Add(1) == 2 {
			close(both)
		}
		select {
		case <-both:
		case <-time.After(10 * time.Second):
			t.Error("people got no request of the other client")
		}
		return l.answer(s)
	}
	const document = `{ me { name loans { id } } }`
	ada, grace := l.begin(l.post(document, "Authorization", "Bearer p1")), l.begin(l.post(document, "Authorization", "Bearer p2"))
	if got, want := wantResult(t, <-ada), `{"me":{"name":"Ada","loans":[{"id":"l2"}]}}`; got != want {
		t.Errorf("the data of the first client is %s, want %s", got, want)
	}
	if got, want := wantResult(t, <-grace), `{"me":{"name":"Grace","loans":[{"id":"l1"}]}}`; got != want {
		t.Errorf("the data of the second client is %s, want %s", got, want)
	}
	seen := map[string]int{}
	for _, s := range l.ups.take() {
		seen[s.subgraph()+" "+s.header.Get("Authorization")]++
	}
	if want := map[string]int{"people Bearer p1": 1, "people Bearer p2": 1, "loans Bearer p1": 1, "loans Bearer p2": 1}; !maps.Equal(seen, want) {
		t.Errorf("the subgraphs got the requests %v, want %v", seen, want)
	}
	l.wantIdle()
}

// TestClientLeaves covers a client that is gone while subgraphs are asked: the requests
// that run are given up, no other begins, and nothing stays taken.
func TestClientLeaves(t *testing.T) {
	l := newLibrary(t, nil)
	l.serve(bundle{supergraph: version2})
	ctx, leave := context.WithCancel(t.Context())
	defer leave()
	var running atomic.Int64
	for _, name := range []string{mockgraph.Books, mockgraph.People} {
		l.instead[name] = func(s sent) reply {
			if running.Add(1) == 2 {
				leave()
			}
			select {
			case <-s.gone:
			case <-time.After(10 * time.Second):
				t.Error("the request to a subgraph goes on without the client")
			}
			return reply{err: context.Canceled}
		}
	}
	l.do(l.post(`{ book(isbn: "1") { title rating } me { name loans { id } } }`).WithContext(ctx))
	if got := alphabetic(l.asked()); got != "books people" {
		t.Errorf("asked %q, want no request after the client is gone", got)
	}
	l.wantIdle()
}

// slowWriter is the connection of a client that takes nothing before it is told to.
type slowWriter struct {
	*httptest.ResponseRecorder
	// reached is closed with the first byte for the client, which waits for take.
	reached, take chan struct{}
	once          sync.Once
}

// Write implements io.Writer.
func (w *slowWriter) Write(p []byte) (int, error) {
	w.once.Do(func() { close(w.reached) })
	<-w.take
	return w.ResponseRecorder.Write(p)
}

// TestFederatedMemory covers what an operation holds of the buffer budget: the answers
// of the subgraphs until its result is made, and only this while the client takes it.
func TestFederatedMemory(t *testing.T) {
	const padding = 1 << 20
	l := newLibrary(t, nil)
	l.serve(bundle{supergraph: version2})
	var during int64
	l.instead[mockgraph.Books] = func(s sent) reply {
		r := l.answer(s)
		r.body += strings.Repeat(" ", padding)
		return r
	}
	l.instead[mockgraph.Loans] = func(s sent) reply {
		during = l.budget.Used()
		return l.answer(s)
	}
	w := &slowWriter{ResponseRecorder: httptest.NewRecorder(), reached: make(chan struct{}), take: make(chan struct{})}
	done := make(chan struct{})
	go func() {
		defer close(done)
		l.h.ServeHTTP(w, l.post(`{ book(isbn: "1") { title rating } }`))
	}()
	<-w.reached
	if during < padding {
		t.Errorf("%d bytes were reserved beside an answer of %d", during, padding)
	}
	// One increment for the result, one for the body of the request and one for what the
	// Node knows of its document.
	if used := l.budget.Used(); used == 0 || used > 3*body.Increment {
		t.Errorf("%d bytes are reserved while the client takes the result, want its own increments alone", used)
	}
	if units := l.units.InUse(); units != 1 {
		t.Errorf("%d in-flight units are taken while the client takes the result, want that of its request", units)
	}
	close(w.take)
	<-done
	if got, want := w.Body.String(), `{"data":{"book":{"title":"Notes","rating":4.5}}}`; got != want {
		t.Errorf("the client got %s, want %s", got, want)
	}
	l.wantIdle()
}

// TestSupergraphReload covers a Hot Reload to another supergraph while clients run
// operations: each one runs on the supergraph that it began with, whole.
func TestSupergraphReload(t *testing.T) {
	const clients = 8
	l := newLibrary(t, nil)
	l.serve(bundle{supergraph: version1})
	stop := make(chan struct{})
	var all sync.WaitGroup
	var olds, news atomic.Int64
	for range clients {
		all.Go(func() {
			for {
				select {
				case <-stop:
					return
				default:
				}
				// The size of the book counts in the second version alone.
				switch res := l.do(l.post(`{ book(isbn: "1") { title postage loans { borrower { name } } } }`)); res.Body.String() {
				case `{"data":{"book":{"title":"Notes","postage":400,"loans":[{"borrower":{"name":"Grace"}}]}}}`:
					olds.Add(1)
				case `{"data":{"book":{"title":"Notes","postage":600,"loans":[{"borrower":{"name":"Grace"}}]}}}`:
					news.Add(1)
				default:
					t.Errorf("answered %d %s, a result of neither supergraph", res.Code, res.Body)
					return
				}
			}
		})
	}
	waitUntil(t, "results of the first supergraph", func() bool { return olds.Load() > clients })
	for i := range 6 {
		l.serve(bundle{supergraph: []string{version2, version1}[i%2]})
	}
	l.serve(bundle{supergraph: version2})
	seen := news.Load()
	waitUntil(t, "results of the second supergraph", func() bool { return news.Load() > seen+clients })
	close(stop)
	all.Wait()
	before := olds.Load()
	if got, want := wantResult(t, l.do(l.post(`{ book(isbn: "1") { title postage } }`))), `{"book":{"title":"Notes","postage":600}}`; got != want || olds.Load() != before {
		t.Errorf("after the Hot Reload the data is %s, want %s", got, want)
	}
	l.wantIdle()
}
