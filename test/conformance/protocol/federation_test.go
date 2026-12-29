// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

//go:build integration

package protocol

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/url"
	"os"
	"path"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/ravindu-rev/ruralz/internal/config/revision"
	"github.com/ravindu-rev/ruralz/internal/telemetry/catalog"
	"github.com/ravindu-rev/ruralz/internal/testkit/binaries"
	"github.com/ravindu-rev/ruralz/internal/testkit/mockgraph"
	"github.com/ravindu-rev/ruralz/internal/testkit/otlpsink"
	"github.com/ravindu-rev/ruralz/internal/testkit/promtext"
)

// Documents of the rules of Routes with a supergraph.
const (
	graphDoc      = "docs/architecture/07-multi-protocol.md#supergraph"
	graphPlanning = "docs/architecture/07-multi-protocol.md#planning"
	graphRequests = "docs/architecture/07-multi-protocol.md#subgraph-requests"
	graphResults  = "docs/architecture/07-multi-protocol.md#results"
	graphErrors   = "docs/architecture/07-multi-protocol.md#errors-in-a-result"
)

// The supergraphs of the library, one for each version of federation
// (internal/graphql/supergraph/testdata).
const (
	version1 = "v1-three"
	version2 = "v2-three"
)

// The library Bundle.
const (
	// currentFile is where it pins the supergraph that a Hot Reload changes.
	currentFile = "graphs/current.graphql"
	// resultBytes is what a result, and all that it is made of, may have.
	resultBytes = 64 << 10
	// patience is the timeout of the Upstreams and of the Route that have one.
	patience = time.Second
)

// graphFile returns where the library Bundle pins the supergraph version.
func graphFile(version string) string { return "graphs/" + version + ".graphql" }

// supergraphText returns the text of the supergraph version, whose subgraphs are the
// services of the origin at their paths. A Node uses nothing else of their urls, so
// nobody answers for the rest of them.
func supergraphText(t testing.TB, version string) []byte {
	t.Helper()
	root, err := binaries.RepoRoot(".")
	if err != nil {
		t.Fatal(err)
	}
	b, err := os.ReadFile(filepath.Join(root, "internal", "graphql", "supergraph", "testdata", version+".graphql")) //nolint:gosec // The path is one of the repository's testdata.
	if err != nil {
		t.Fatal(err)
	}
	re := regexp.MustCompile(`(@join__graph\(name: "(\w+)",? url: ")[^"]*`)
	return re.ReplaceAll(b, []byte("${1}https://nobody.example:8443/library/${2}?team=a"))
}

// subgraphField is the field by which the client of a case has a service of the library
// fail, as "<service>=<what>": a Node sends the fields of a client to each subgraph.
const subgraphField = "X-Conformance-Subgraph"

// What a service does in the place of its answer.
const (
	// serviceBusy answers 503 without a result, and serviceFlaky does so for the first
	// request of the case.
	serviceBusy  = "busy"
	serviceFlaky = "flaky"
	// servicePage answers with a page, serviceHalf with the first half of a result, and
	// serviceCut breaks its response off behind that half.
	servicePage = "page"
	serviceHalf = "half"
	serviceCut  = "cut"
	// serviceFails answers with null and an error of its own, which repeats the request.
	serviceFails = "fails"
	// serviceFull fills its answer until no result may have it.
	serviceFull = "full"
	// serviceHolds answers once the case is released.
	serviceHolds = "holds"
)

// subgraph answers a request of case id as the service name of the library, or as the
// client has that fail. A cache may keep its answers.
func (o *origin) subgraph(w http.ResponseWriter, r *http.Request, id, name string, body []byte) {
	h := w.Header()
	h.Set("Content-Type", resultType)
	h.Set("Cache-Control", "max-age=60")
	answer := o.library[name].Answer(r.Header, body)
	what, _ := strings.CutPrefix(r.Header.Get(subgraphField), name+"=")
	if what == serviceFlaky {
		// The origin has seen this request too.
		if earlier := slices.DeleteFunc(o.requests(id), func(s seen) bool { return s.RequestURI != r.RequestURI }); len(earlier) == 1 {
			what = serviceBusy
		}
	}
	switch what {
	case serviceBusy:
		http.Error(w, "busy", http.StatusServiceUnavailable)
		return
	case servicePage:
		h.Set("Content-Type", "text/html")
		answer = []byte("<p>down</p>")
	case serviceHalf:
		answer = answer[:len(answer)/2]
	case serviceCut:
		_, _ = w.Write(answer[:len(answer)/2]) //nolint:gosec // G705: a service that no browser asks.
		_ = http.NewResponseController(w).Flush()
		panic(http.ErrAbortHandler)
	case serviceFails:
		answer = fmt.Appendf(nil, `{"data":{"_entities":[{"rating":null}]},"errors":[{"message":%s,"path":["_entities",0,"rating"],"locations":[{"line":1,"column":7}],`+
			`"extensions":{"code":"LATER","service":%q}}]}`, quoted("not today: "+string(body)), name)
	case serviceFull:
		answer = append(answer, bytes.Repeat([]byte(" "), resultBytes)...)
	case serviceHolds:
		select {
		case <-o.holdChan(id):
		case <-r.Context().Done():
			return
		}
	default:
	}
	_, _ = w.Write(answer) //nolint:gosec // G705: a service that no browser asks.
}

// onGraph returns the lines of a Route with the supergraph in file, whose subgraphs are
// the services of the library on the transport u, each behind the Upstream of its name,
// and further lines of the Route's graphql and spec.
func (n *operationNode) onGraph(file string, u upstream, more string) string {
	return fmt.Sprintf(`  graphql:
    supergraph: {file: %s, digest: %q}
    subgraphs:
      - {name: books, upstream: books-%[3]s}
      - {name: loans, upstream: loans-%[3]s}
      - {name: people, upstream: people-%[3]s}
%[4]s`, file, revision.Sum(n.pins[file]).String(), u, more)
}

// Trusted documents of the library Bundle.
const (
	trustedBook    = "query Book($isbn: ID!) {\n  book(isbn: $isbn) { title rating }\n}"
	trustedOverdue = "{ overdue { id } }"
	trustedMember  = "{ me { name } }"
)

// library renders the library Bundle: the listeners web and secure, an Upstream for each
// service of the library on each transport of the origin, and the Routes that the cases
// address:
//
//   - /<version>/<transport> runs operations on that supergraph over that transport;
//   - /slow/<transport> does so with a timeout for loans, and /unreached with an
//     Upstream for loans that nobody answers for; /patient has a timeout of its own;
//   - /limited has a Policy that allows ten points, /strict one that allows neither
//     introspection nor persisted queries, /trusted one that pins documents, and /cached
//     the Response Cache;
//   - /current has the supergraph that a Hot Reload changes;
//   - /books/{isbn} runs a fixed query, and POST /loans a fixed mutation.
func (n *operationNode) library() []byte {
	var b graphQLBundle
	b.gateway("library", fmt.Sprintf("  limits: {maxResponseBodyBytes: %d}\n%s", resultBytes, n.telemetry))
	b.policy("limited", "validation.graphql", "{maxComplexity: 10}")
	b.policy("strict", "validation.graphql", "{introspection: false, automaticPersistedQueries: false}")
	b.policy("documents", "validation.graphql", n.trustedConfig())
	b.policy("keep", "cache", "{}")
	b.upstream("nobody", "graphql", nobodyAddress, once)
	second := graphFile(version2)
	for _, u := range upstreams() {
		if !u.served() {
			continue
		}
		for name := range n.origin.library {
			b.upstream(name+"-"+u.String(), "graphql", n.origin.addr(u), once+u.spec())
		}
		for _, version := range []string{version1, version2} {
			b.route(version+"-"+u.String(), "path: {exact: /"+version+"/"+u.String()+"}", n.onGraph(graphFile(version), u, ""))
		}
		b.upstream("slow-"+u.String(), "graphql", n.origin.addr(u), once+"\n  timeout: "+patience.String()+u.spec())
		b.route("slow-"+u.String(), "path: {exact: /slow/"+u.String()+"}", behind(n.onGraph(second, u, ""), "slow-"+u.String()))
	}
	b.route("unreached", "path: {exact: /unreached}", behind(n.onGraph(second, upH1, ""), "nobody"))
	b.route("patient", "path: {exact: /patient}", n.onGraph(second, upH1, "  timeout: "+patience.String()+"\n"))
	b.route("limited", "path: {exact: /limited}", n.onGraph(second, upH1, ""), "limited")
	b.route("strict", "path: {exact: /strict}", n.onGraph(second, upH1, ""), "strict")
	b.route("trusted", "path: {exact: /trusted}", n.onGraph(second, upH1, ""), "documents")
	b.route("cached", "path: {exact: /cached}", n.onGraph(second, upH1, ""), "keep")
	b.route("current", "path: {exact: /current}", n.onGraph(currentFile, upH1, ""))
	b.route("book", `path: {template: "/books/{isbn}"}`, n.onGraph(second, upH1, `    operation:
      document: 'query Book($isbn: ID!) { book(isbn: $isbn) { title rating } }'
      variables: {isbn: request.pathParams.isbn}
      target: book
`))
	b.route("lend", "path: {exact: /loans}, methods: [POST]", n.onGraph(second, upH1, `    operation:
      document: 'mutation Lend($isbn: ID!, $to: ID!) { lend(isbn: $isbn, to: $to) { id borrower { name } } }'
      variables: {isbn: request.body.isbn, to: request.body.to}
      target: lend
`))
	return []byte(b.text.String())
}

// newLibrary returns a Node for the library, which has not started, or skips the test on
// a release that serves no GraphQL Routes.
func newLibrary(t *testing.T) *operationNode {
	t.Helper()
	node.NeedServed(t, graphQLRoutes())
	n := &operationNode{pins: pinned{currentFile: supergraphText(t, version1)}}
	for _, version := range []string{version1, version2} {
		n.pins[graphFile(version)] = supergraphText(t, version)
	}
	n.trust(t, trustedBook, trustedOverdue)
	return n
}

// asked returns the names of the services that got a request of case id, in the order of
// these.
func (n *operationNode) asked(id string) string {
	var names []string
	for _, s := range n.origin.requests(id) {
		names = append(names, path.Base(s.RequestURI))
	}
	return strings.Join(names, " ")
}

// wantData fails t unless r is a result of the Node under one of its media types with
// this data and with these errors, each as "<path> <code> <message>" without what it
// lacks. An error has nothing else, and no cache keeps a result that has one.
func wantData(t testing.TB, r *response, data string, want ...string) {
	t.Helper()
	var doc struct {
		Data   json.RawMessage
		Errors []struct {
			Message    string
			Path       []any
			Extensions map[string]string
			Locations  any
		}
	}
	h := r.Header
	if err := json.Unmarshal(r.Body, &doc); err != nil || r.Status != http.StatusOK || string(doc.Data) != data ||
		h.Get(originHeader) != "" || h.Get("Content-Type") != jsonType && h.Get("Content-Type") != resultType || h.Get("Content-Length") != strconv.Itoa(len(r.Body)) {
		t.Fatalf("response %v (%v) with the fields %v, want a result of the Node with the data %s", r, err, h, data)
	}
	var got []string
	for _, e := range doc.Errors {
		at := make([]string, len(e.Path))
		for i, p := range e.Path {
			at[i] = fmt.Sprint(p)
		}
		got = append(got, strings.Join(strings.Fields(strings.Join(at, ".")+" "+e.Extensions["code"]+" "+e.Message), " "))
		if e.Locations != nil || len(e.Extensions) > 1 {
			t.Errorf("an error of the result says more than its message, path and code: %s", r.Body)
		}
	}
	if !slices.Equal(got, want) {
		t.Fatalf("the errors of the result are\n%s\nwant\n%s", strings.Join(got, "\n"), strings.Join(want, "\n"))
	}
	if len(want) > 0 && h.Get("Cache-Control") != "no-store" {
		t.Errorf("a result with errors has Cache-Control %q", h.Get("Cache-Control"))
	}
}

// TestFederation checks the Routes with a supergraph
// (docs/architecture/07-multi-protocol.md "GraphQL") against one Node.
func TestFederation(t *testing.T) {
	t.Parallel()
	n := newLibrary(t)
	n.start(t, newTopology(t, n.pins), n.library)
	for _, c := range []struct {
		rule, doc string
		run       func(t *testing.T, n *operationNode)
	}{
		{"a query over three subgraphs", graphRequests, caseFederatedQuery},
		{"the fields of a mutation", graphDoc, caseFederatedMutation},
		{"what clients see of a supergraph", graphDoc, caseSupergraphSeen},
		{"the requests that go to no subgraph", graphQLRules, caseFederatedRefusals},
		{"an upgrade on a Route that serves no session", graphQLDoc, caseFederatedUpgrade},
		{"a subgraph that fails", graphErrors, caseSubgraphFails},
		{"an operation that ends without a result", graphResults, caseFederatedEnds},
		{"a client that leaves while a subgraph works", graphResults, caseFederatedLeaves},
		{"a subgraph that does not answer for long", graphResults, caseSlowSubgraph},
		{"clients with one operation at once", graphRequests, caseFederatedAtOnce},
		{"fixed operations", graphQLFixed, caseFederatedFixed},
		{"the Response Cache", graphQLDoc, caseFederatedCache},
		{"documents that clients leave on the Node", graphQLRules, caseFederatedPersisted},
		{"trusted documents and their Hot Reload", graphQLRules, caseFederatedTrusted},
		{"a Hot Reload to another supergraph under load", graphDoc, caseSupergraphReload},
	} {
		t.Run(c.rule, func(t *testing.T) {
			t.Logf("rule: %s, %s", c.doc, c.rule)
			c.run(t, n)
		})
	}
}

// caseFederatedQuery checks a query over three subgraphs, each of which needs what the
// one before has found, for each client protocol, transport and version of federation:
// its result, and what the services get, which is a POST with a query of its own to the
// path of the subgraph's url, with the fields of the client and nothing of its request.
func caseFederatedQuery(t *testing.T, n *operationNode) {
	const (
		document  = "# who has it\nquery Lent($isbn: ID!) {\n  book(isbn: $isbn) { title, loans { ...Who } }\n}\nfragment Who on Loan { borrower { name email } }\nquery Other { me { name } }"
		variables = `{ "isbn" : "1" }`
		want      = `{"book":{"title":"Notes","loans":[{"borrower":{"name":"Grace","email":"grace@library.example"}}]}}`
	)
	eachPairing(t, protos(), func(t *testing.T, p proto, u upstream) {
		for _, version := range []string{version1, version2} {
			target := "/" + version + "/" + u.String()
			query := url.Values{"query": {document}, "operationName": {"Lent"}, "variables": {variables}, "debug": {"1"}}
			for how, r := range map[string]request{
				"POST": {
					Method: http.MethodPost, Target: target + "?tenant=evil", Header: [][2]string{{"Content-Type", jsonType}},
					Body: []byte(operationBody(document, `"operationName":"Lent"`, `"variables":`+variables)),
				},
				"GET": {Target: target + "?" + query.Encode()},
			} {
				t.Logf("%s on %s", how, version)
				id := n.origin.newCase()
				r.Header = withCase(id, append(r.Header, [2]string{"Accept", resultType}, [2]string{"X-Tenant", "acme"})...)
				res := n.do(t, p, r)
				wantData(t, res, want)
				// The Node takes the age of an answer from what remains of its max-age.
				if h := res.Header; h.Get("Content-Type") != resultType || h.Get("Vary") != "Accept" || !strings.HasPrefix(h.Get("Cache-Control"), "max-age=") {
					t.Errorf("the result has the fields %v", h)
				}
				if got := n.asked(id); got != "books loans people" {
					t.Errorf("asked %q, want each service once", got)
				}
				for _, s := range n.origin.requests(id) {
					var body map[string]json.RawMessage
					err := json.Unmarshal(s.Body, &body)
					if _, more := body["variables"]; err != nil || body["query"] == nil || len(body) > 2 || len(body) == 2 && !more || bytes.Contains(s.Body, []byte("who has it")) {
						t.Errorf("a service got %s (%v), want a query of its own", s.Body, err)
					}
					if s.Upstream != u || s.Method != http.MethodPost || s.RequestURI != "/library/"+path.Base(s.RequestURI) || s.Header.Get("Content-Type") != jsonType ||
						s.Header.Get("Accept") != resultType+", "+jsonType+";q=0.9" || s.Header.Get("X-Tenant") != "acme" {
						t.Errorf("a service got %s %s over %v with the fields %v", s.Method, s.RequestURI, s.Upstream, s.Header)
					}
				}
			}
		}
	})
}

// caseFederatedMutation checks a mutation with two fields: the second one runs once the
// first has all that other subgraphs add to it, also when the first one failed.
func caseFederatedMutation(t *testing.T, n *operationNode) {
	eachProto(t, protos(), func(t *testing.T, p proto) {
		for _, version := range []string{version1, version2} {
			for _, c := range []struct {
				title, data, asked string
				errs               []string
			}{
				{"New", `{"add":{"title":"New","loans":[{"id":"l1"}]},"lend":{"id":"l3","borrower":{"name":"Ada"}}}`, "books loans loans people", nil},
				{"", `{"add":null,"lend":{"id":"l3","borrower":{"name":"Ada"}}}`, "books loans people", []string{"add NO_TITLE a book has a title"}},
			} {
				id := n.origin.newCase()
				body := operationBody(`mutation { add: addBook(book: {isbn: "1", title: ` + quoted(c.title) + `}) { title loans { id } } lend(isbn: "2", to: "p1") { id borrower { name } } }`)
				wantData(t, n.ask(t, p, "/"+version+"/h1", body, [2]string{caseHeader, id}), c.data, c.errs...)
				if got := n.asked(id); got != c.asked {
					t.Errorf("%s asked %q, want %q in this order", version, got, c.asked)
				}
			}
		}
	})
}

// caseSupergraphSeen checks introspection, which the Node answers itself: it shows the
// supergraph without what is @inaccessible and without what makes it one. The operation
// that the tools of clients send to read all of it runs also on a Route that allows ten
// points, since what stands below __schema has neither points nor levels.
func caseSupergraphSeen(t *testing.T, n *operationNode) {
	type named struct {
		Name   string
		Fields []named
	}
	eachProto(t, protos(), func(t *testing.T, p proto) {
		id := n.origin.newCase()
		document := `{ __schema { queryType { fields { name } } directives { name } } person: __type(name: "Person") { fields { name } } }`
		wantData(t, n.ask(t, p, "/"+version2+"/h1", operationBody(document), [2]string{caseHeader, id}),
			`{"__schema":{"queryType":{"fields":[{"name":"book"},{"name":"books"},{"name":"search"},{"name":"overdue"},{"name":"me"},{"name":"version"}]},`+
				`"directives":[{"name":"include"},{"name":"skip"},{"name":"deprecated"},{"name":"specifiedBy"},{"name":"oneOf"},{"name":"cached"}]},`+
				`"person":{"fields":[{"name":"id"},{"name":"name"},{"name":"email"},{"name":"loans"}]}}`)

		r := n.ask(t, p, "/limited", operationBody(mockgraph.Introspection(9)), [2]string{caseHeader, id})
		var whole struct {
			Data struct {
				Schema struct{ Types []named } `json:"__schema"`
			}
			Errors []any
		}
		if err := json.Unmarshal(r.Body, &whole); err != nil || r.Status != http.StatusOK || len(whole.Errors) != 0 {
			t.Fatalf("the introspection of client tools: response %v (%v), want a result without errors", r, err)
		}
		types := whole.Data.Schema.Types
		if i := slices.IndexFunc(types, func(t named) bool { return t.Name == "Person" }); i < 0 || len(types[i].Fields) != 4 {
			t.Errorf("the introspection of client tools has the types %v, want Person with its four fields", types)
		}
		if got := n.asked(id); got != "" {
			t.Errorf("introspection asked %q", got)
		}
	})
}

// caseFederatedRefusals checks the answer to each request that no plan is run for: a
// GraphQL result with one error, in the media type that the client takes. No service
// gets anything of it.
func caseFederatedRefusals(t *testing.T, n *operationNode) {
	const target = "/" + version2 + "/h1"
	type fields = [][2]string
	post := func(target, body string) request {
		return request{Method: http.MethodPost, Target: target, Header: fields{{"Content-Type", jsonType}}, Body: []byte(body)}
	}
	get := func(target, document string) request {
		return request{Target: target + "?query=" + url.QueryEscape(document)}
	}
	costly := `{ overdue { id due } }`
	eachProto(t, protos(), func(t *testing.T, p proto) {
		for i, c := range []struct {
			name   string
			r      request
			status int
			code   string
		}{
			{"an operation past the limit of the Route", post("/limited", operationBody(costly)), 400, "RZ-RT-033"},
			{"the same in a GET", get("/limited", costly), 400, "RZ-RT-033"},
			{"one past the default limit by a value", post(target, operationBody(`query($n: Int) { books(take: $n) { title } }`, `"variables":{"n":5000}`)), 400, "RZ-RT-033"},
			{"a field that there is not", post(target, operationBody(`{ shelves }`)), 400, "RZ-RT-033"},
			{"a hidden field", post(target, operationBody(`{ audit }`)), 400, "RZ-RT-033"},
			{"a field of the subgraphs alone", get(target, `{ _service { sdl } }`), 400, "RZ-RT-033"},
			{"a value of another type", post(target, operationBody(`query($n: Int) { books(take: $n) { title } }`, `"variables":{"n":"2"}`)), 400, "RZ-RT-033"},
			{"a subscription", post(target, operationBody(`subscription { lent { id } }`)), 400, "RZ-RT-033"},
			{"a mutation in a GET", get(target, `mutation { lend(isbn: "2", to: "p1") { id } }`), 400, "RZ-RT-033"},
			{"a list of requests", post(target, "["+operationBody(`{ version }`)+"]"), 400, "RZ-RT-033"},
			{"no JSON", post(target, `{ version }`), 400, "RZ-RT-028"},
			{"introspection where the Route allows none", post("/strict", operationBody(`{ __schema { types { name } } }`)), 400, "RZ-RT-033"},
			{"introspection that goes on from type to type", get(target, `{ __type(name: "Query") { fields { type { fields { type { fields { name } } } } } } }`), 400, "RZ-RT-033"},
			{"a hash where the Route takes none", post("/strict", "{"+persistedBy(hashOf(`{ version }`))+"}"), 200, "PERSISTED_QUERY_NOT_SUPPORTED"},
			{"a hash that nobody knows", post(target, "{"+persistedBy(hashOf(`{ nobody }`))+"}"), 200, "PERSISTED_QUERY_NOT_FOUND"},
		} {
			id := n.origin.newCase()
			mediaType := jsonType
			c.r.Header = withCase(id, c.r.Header...)
			if i%2 == 1 {
				mediaType = resultType
				c.r.Header = append(c.r.Header, [2]string{"Accept", resultType + ", " + jsonType + ";q=0.9"})
			}
			t.Log(c.name)
			wantOperationError(t, n.do(t, p, c.r), c.status, c.code, mediaType)
			if got := n.asked(id); got != "" {
				t.Errorf("%s: asked %q", c.name, got)
			}
		}
	})
}

// caseFederatedUpgrade checks a WebSocket handshake on a Route that runs a fixed operation
// on a supergraph, which has no session for others: 400 RZ-RT-023, and no request to a
// subgraph.
func caseFederatedUpgrade(t *testing.T, n *operationNode) {
	eachProto(t, h1Protos(), func(t *testing.T, p proto) {
		id := n.origin.newCase()
		wantProblem(t, n.do(t, p, request{Target: "/books/1", Header: withCase(id,
			[2]string{"Connection", "Upgrade"}, [2]string{"Upgrade", "websocket"}, [2]string{"Sec-WebSocket-Version", "13"},
			[2]string{"Sec-WebSocket-Key", "dGhlIHNhbXBsZSBub25jZQ=="}, [2]string{"Sec-WebSocket-Protocol", "graphql-transport-ws"})}), http.StatusBadRequest, "RZ-RT-023")
		if got := n.asked(id); got != "" {
			t.Errorf("a handshake asked %q", got)
		}
	})
}

// caseSubgraphFails checks a subgraph that fails, over each transport: the client gets
// what the other one gave, null for what this one had to give, and one error for it, in
// the words of the Node unless the subgraph had some of its own.
func caseSubgraphFails(t *testing.T, n *operationNode) {
	const (
		silent   = "a subgraph did not answer"
		noResult = "book RZ-RT-015 a subgraph answered with no GraphQL result"
		data     = `{"book":{"title":"Notes","rating":null}}`
	)
	body := operationBody(`{ book(isbn: "1") { title rating } }`)
	for _, u := range upstreams() {
		t.Run(u.String(), func(t *testing.T) {
			u.need(t)
			for _, c := range []struct{ what, want string }{
				{serviceBusy, "book RZ-UP-011 a subgraph answered with an error"},
				{servicePage, noResult},
				{serviceHalf, noResult},
				{serviceCut, "book RZ-UP-004 " + silent},
				{serviceFails, `book.rating LATER not today: {"query":`},
			} {
				t.Log(c.what)
				id := n.origin.newCase()
				r := n.ask(t, h1, "/"+version2+"/"+u.String(), body, [2]string{caseHeader, id}, [2]string{subgraphField, "loans=" + c.what})
				if c.what == serviceFails {
					// The message is that of the subgraph as it is, which repeats its request.
					c.want = "book.rating LATER " + strings.Join(strings.Fields("not today: "+string(n.origin.requests(id)[1].Body)), " ")
				}
				wantData(t, r, data, c.want)
				if got := n.asked(id); got != "books loans" {
					t.Errorf("asked %q, want both once", got)
				}
			}

			t.Log("no answer within the timeout of the Upstream")
			ctx, id := guard(t, exchangeGuard), n.origin.newCase()
			var r *response
			if err := advancing(ctx, n.top, func() error {
				r = n.ask(t, h1, "/slow/"+u.String(), body, [2]string{caseHeader, id}, [2]string{subgraphField, "loans=" + serviceHolds})
				return nil
			}); err != nil {
				t.Fatal(err)
			}
			wantData(t, r, data, "book RZ-UP-003 "+silent)
			if err := n.origin.waitHeld(ctx, id, 0); err != nil {
				t.Errorf("the request to the subgraph goes on: %v", err)
			}
		})
	}
	t.Log("nobody who answers")
	wantData(t, n.ask(t, h1, "/unreached", body), data, "book RZ-UP-001 "+silent)
	t.Log("the subgraph that the others wait for")
	id := n.origin.newCase()
	wantData(t, n.ask(t, h1, "/"+version2+"/h1", body, [2]string{caseHeader, id}, [2]string{subgraphField, "books=" + serviceBusy}),
		`{"book":null}`, "book RZ-UP-011 a subgraph answered with an error")
	if got := n.asked(id); got != "books" {
		t.Errorf("asked %q, want nothing of who depends on the first one", got)
	}
}

// caseFederatedEnds checks an operation that ends without a result, on each client
// protocol: past what a result may be made of, 502 RZ-RT-015 as a GraphQL error, and at
// the timeout of the Route, 504 RZ-UP-003 as on any Route. The client gets no part of
// the result, and what the Node still asks for ends.
func caseFederatedEnds(t *testing.T, n *operationNode) {
	body := operationBody(`{ book(isbn: "1") { title loans { borrower { name } } } }`)
	eachProto(t, protos(), func(t *testing.T, p proto) {
		id := n.origin.newCase()
		wantOperationError(t, n.ask(t, p, "/"+version2+"/h1", body, [2]string{caseHeader, id}, [2]string{subgraphField, "loans=" + serviceFull}),
			http.StatusBadGateway, "RZ-RT-015", jsonType)
		if got := n.asked(id); got != "books loans" {
			t.Errorf("asked %q, want nobody after the end", got)
		}

		ctx := guard(t, exchangeGuard)
		id = n.origin.newCase()
		var r *response
		if err := advancing(ctx, n.top, func() error {
			r = n.ask(t, p, "/patient", body, [2]string{caseHeader, id}, [2]string{subgraphField, "loans=" + serviceHolds})
			return nil
		}); err != nil {
			t.Fatal(err)
		}
		wantProblem(t, r, http.StatusGatewayTimeout, "RZ-UP-003")
		if err := n.origin.waitHeld(ctx, id, 0); err != nil {
			t.Errorf("the request to the subgraph goes on: %v", err)
		}
		if got := n.asked(id); got != "books loans" {
			t.Errorf("asked %q, want nobody after the end", got)
		}
	})
}

// caseFederatedLeaves checks a client that gives its operation up while a subgraph works:
// the request to that one ends, on every pairing of a client protocol with a transport,
// and no other subgraph is asked any more.
func caseFederatedLeaves(t *testing.T, n *operationNode) {
	query := "?query=" + url.QueryEscape(`{ book(isbn: "1") { title loans { borrower { name } } } }`)
	eachPairing(t, protos(), func(t *testing.T, p proto, u upstream) {
		id, trace := n.origin.newCase(), newTraceID(t)
		x := n.openRequest(t, p, request{Target: "/" + version2 + "/" + u.String() + query, Header: withCase(id,
			[2]string{subgraphField, "loans=" + serviceHolds}, [2]string{"Traceparent", "00-" + trace + "-00f067aa0ba902b7-00"})})
		ctx := guard(t, exchangeGuard)
		if _, err := n.origin.waitRequests(ctx, id, 2); err != nil {
			t.Fatal(err)
		}
		x.leave()
		if err := n.origin.waitHeld(ctx, id, 0); err != nil {
			t.Errorf("the request to the subgraph outlived the client: %v", err)
		}
		if rec := n.record(t, trace); rec["upstream"] != "loans-"+u.String() {
			t.Errorf("access record %v, want that of an operation which ended at loans", rec)
		}
		if got := n.asked(id); got != "books loans" {
			t.Errorf("asked %q, want nobody after the client", got)
		}
	})
}

// caseSlowSubgraph checks a subgraph that does not answer for long: many operations wait
// for it, and none that asks other ones waits for these, on their Route or another one.
func caseSlowSubgraph(t *testing.T, n *operationNode) {
	const waiting = 64
	id, base := n.origin.newCase(), "http://"+n.addr(h1)+"/"
	atOnce(t, waiting+1, func(ctx context.Context, c *http.Client, client int) error {
		if client < waiting {
			got, err := postWith(ctx, c, base+version2+"/h1", operationBody(`{ overdue { id } }`), [2]string{caseHeader, id}, [2]string{subgraphField, "loans=" + serviceHolds})
			if want := `{"data":{"overdue":[{"id":"l1"}]}}`; err != nil || got != want {
				return fmt.Errorf("client %d got %s, %w, want %s", client, got, err, want)
			}
			return nil
		}
		defer n.origin.releaseCase(id)
		if err := n.origin.waitHeld(ctx, id, waiting); err != nil {
			return err
		}
		for _, version := range []string{version1, version2} {
			got, err := postWith(ctx, c, base+version+"/h1", operationBody(`{ book(isbn: "1") { title } }`))
			if want := `{"data":{"book":{"title":"Notes"}}}`; err != nil || got != want {
				return fmt.Errorf("beside %d operations that wait, %s answers %s, %w, want %s", waiting, version, got, err, want)
			}
		}
		return nil
	})
}

// caseFederatedAtOnce checks many clients with one operation at the same time: each has
// requests of its own to the subgraphs, with its own credentials, and its own result.
// The memory of all of them is free afterwards.
func caseFederatedAtOnce(t *testing.T, n *operationNode) {
	const clients, rounds = 24, 20
	results := []struct{ token, result string }{
		{"p1", `{"data":{"me":{"name":"Ada","email":"ada@library.example","loans":[{"id":"l2"}]}}}`},
		{"p2", `{"data":{"me":{"name":"Grace","email":"grace@library.example","loans":[{"id":"l1"}]}}}`},
		{"p3", `{"data":{"me":null}}`},
	}
	id := n.origin.newCase()
	atOnce(t, clients, func(ctx context.Context, c *http.Client, client int) error {
		of := results[client%len(results)]
		for range rounds {
			got, err := postWith(ctx, c, "http://"+n.addr(h1)+"/"+version2+"/h2", operationBody(`{ me { name email loans { id } } }`), [2]string{caseHeader, id}, [2]string{"Authorization", "Bearer " + of.token})
			if err != nil || got != of.result {
				return fmt.Errorf("a client with the token %s got %s, %w, want %s", of.token, got, err, of.result)
			}
		}
		return nil
	})
	requests := map[string]int{}
	for _, s := range n.origin.requests(id) {
		requests[path.Base(s.RequestURI)+" for "+mockgraph.Me(s.Header)]++
	}
	const each = clients / 3 * rounds
	for of, want := range map[string]int{"people for p1": each, "people for p2": each, "people for p3": each, "loans for p1": each, "loans for p2": each, "loans for p3": 0} {
		if requests[of] != want {
			t.Errorf("%d requests to %s, want %d, one for each operation", requests[of], of, want)
		}
	}
	if held, err := n.metrics(guard(t, exchangeGuard), t).Value(catalog.NodeBufferedBytes, nil); err != nil || held != 0 {
		t.Errorf("the Node still holds %v bytes of its buffers, %v", held, err)
	}
}

// caseFederatedFixed checks Routes that run an operation of the Bundle on a supergraph
// for clients that speak plain HTTP: a query and a mutation, a part of a result, none at
// all, and a request whose values the operation does not take.
func caseFederatedFixed(t *testing.T, n *operationNode) {
	eachProto(t, protos(), func(t *testing.T, p proto) {
		lend := func(to string) request {
			return request{Method: http.MethodPost, Target: "/loans", Header: [][2]string{{"Content-Type", jsonType}}, Body: []byte(`{"isbn":"2","to":` + to + `}`)}
		}
		for _, c := range []struct {
			name string
			r    request
			// fails has a service fail.
			fails       string
			want, asked string
			partial     string
			status      int
			code        string
		}{
			{name: "a query", r: request{Target: "/books/1?debug=1"}, want: `{"title":"Notes","rating":4.5}`, asked: "books loans"},
			{name: "a mutation", r: lend(`"p1"`), want: `{"id":"l3","borrower":{"name":"Ada"}}`, asked: "loans people"},
			{name: "a part of a result", r: request{Target: "/books/1"}, fails: "loans=" + serviceBusy, want: `{"title":"Notes","rating":null}`, partial: "true", asked: "books loans"},
			{name: "no result", r: request{Target: "/books/1"}, fails: "books=" + serviceBusy, status: http.StatusBadGateway, code: "RZ-RT-015", asked: "books"},
			{name: "a value of another type", r: lend(`{"id":"p1"}`), status: http.StatusBadRequest, code: "RZ-RT-033"},
		} {
			t.Log(c.name)
			id := n.origin.newCase()
			c.r.Header = withCase(id, append(c.r.Header, [2]string{"Accept", "text/html"}, [2]string{subgraphField, c.fails})...)
			r := n.do(t, p, c.r)
			if c.code != "" {
				wantProblem(t, r, c.status, c.code)
			} else if r.Status != http.StatusOK || string(r.Body) != c.want || r.Header.Get("Content-Type") != jsonType || r.Header.Get("Ruralz-Partial") != c.partial {
				t.Errorf("response %v with the fields %v, want %s", r, r.Header, c.want)
			}
			if got := n.asked(id); got != c.asked {
				t.Errorf("asked %q, want %q", got, c.asked)
			}
		}
	})
}

// caseFederatedCache checks the Response Cache on a Route with a supergraph: the result
// for a GET with the hash of its document answers the next one, unless the client has
// credentials, since no service of the library says that others may have its answer.
func caseFederatedCache(t *testing.T, n *operationNode) {
	target := func(document string) string {
		return "/cached?" + url.Values{"query": {document}, "extensions": {strings.TrimPrefix(persistedBy(hashOf(document)), `"extensions":`)}}.Encode()
	}
	const book, me = `{ book(isbn: "1") { title rating } }`, `{ me { name } }`
	// The Node keeps an answer behind its response.
	ctx := guard(t, exchangeGuard)
	for {
		id := n.origin.newCase()
		r := n.do(t, h1, request{Target: target(book), Header: withCase(id)})
		wantData(t, r, `{"book":{"title":"Notes","rating":4.5}}`)
		if strings.Contains(r.Header.Get("Cache-Status"), "hit") {
			if got := n.asked(id); got != "" {
				t.Errorf("asked %q beside a hit", got)
			}
			break
		}
		if got := n.asked(id); got != "books loans" {
			t.Errorf("asked %q beside a miss, want both", got)
		}
		if ctx.Err() != nil {
			t.Fatalf("the result for a GET with a hash is never kept: %q", r.Header.Get("Cache-Status"))
		}
	}
	for range 2 {
		for token, name := range map[string]string{"p1": "Ada", "p2": "Grace"} {
			id := n.origin.newCase()
			r := n.do(t, h1, request{Target: target(me), Header: withCase(id, [2]string{"Authorization", "Bearer " + token})})
			wantData(t, r, `{"me":{"name":"`+name+`"}}`)
			if got := n.asked(id); got != "people" || !strings.HasPrefix(r.Header.Get("Cache-Control"), "private, max-age=") {
				t.Errorf("asked %q for a client with credentials, whose result has Cache-Control %q", got, r.Header.Get("Cache-Control"))
			}
		}
	}
}

// caseFederatedPersisted checks the documents that clients leave on the Node with an
// operation on a supergraph: one that fits it runs by its hash from then on, on a Route
// with another supergraph too, and one that does not fit is never kept.
func caseFederatedPersisted(t *testing.T, n *operationNode) {
	eachProto(t, protos(), func(t *testing.T, p proto) {
		const target, data = "/" + version2 + "/h1", `{"book":{"title":"Notes"}}`
		document := `{ book(isbn: "1") { title } } # over ` + p.String()
		alone := "{" + persistedBy(hashOf(document)) + "}"
		wantOperationError(t, n.ask(t, p, target, alone), http.StatusOK, "PERSISTED_QUERY_NOT_FOUND", jsonType)
		wantData(t, n.ask(t, p, target, operationBody(document, persistedBy(hashOf(document)))), data)
		wantData(t, n.ask(t, p, target, alone), data)
		wantData(t, n.ask(t, p, "/"+version1+"/h1", alone), data)
		wantData(t, n.do(t, p, request{Target: target + "?extensions=" + url.QueryEscape(strings.TrimPrefix(persistedBy(hashOf(document)), `"extensions":`))}), data)

		hidden := `{ audit } # over ` + p.String()
		wantOperationError(t, n.ask(t, p, target, operationBody(hidden, persistedBy(hashOf(hidden)))), http.StatusBadRequest, "RZ-RT-033", jsonType)
		wantOperationError(t, n.ask(t, p, target, "{"+persistedBy(hashOf(hidden))+"}"), http.StatusOK, "PERSISTED_QUERY_NOT_FOUND", jsonType)
	})
}

// caseFederatedTrusted checks a Route with a supergraph that runs the documents of a
// pinned file alone, each by its hash or its exact text, and a Hot Reload that pins
// others.
func caseFederatedTrusted(t *testing.T, n *operationNode) {
	const target, rated = "/trusted", `{"book":{"title":"Notes","rating":4.5}}`
	eachProto(t, protos(), func(t *testing.T, p proto) {
		wantData(t, n.ask(t, p, target, `{"variables":{"isbn":"1"},`+persistedBy(hashOf(trustedBook))+`}`), rated)
		wantData(t, n.ask(t, p, target, operationBody(trustedBook, `"variables":{"isbn":"1"}`)), rated)
		for what, body := range map[string]string{
			"another document":                 operationBody(`{ version }`),
			"the hash of another document":     "{" + persistedBy(hashOf(`{ version }`)) + "}",
			"a trusted one in other blanks":    operationBody(`{overdue{id}}`),
			"one that a later Bundle will pin": operationBody(trustedMember),
		} {
			t.Log(what)
			wantOperationError(t, n.ask(t, p, target, body), http.StatusBadRequest, "RZ-RT-033", jsonType)
		}
	})
	n.trust(t, trustedBook, trustedMember)
	if err := n.node.WritePinned(n.pins); err != nil {
		t.Fatal(err)
	}
	n.reload(t, n.library())
	wantData(t, n.ask(t, h1, target, operationBody(trustedMember), [2]string{"Authorization", "Bearer p1"}), `{"me":{"name":"Ada"}}`)
	wantData(t, n.ask(t, h1, target, `{"variables":{"isbn":"1"},`+persistedBy(hashOf(trustedBook))+`}`), rated)
	wantOperationError(t, n.ask(t, h1, target, operationBody(trustedOverdue)), http.StatusBadRequest, "RZ-RT-033", jsonType)
}

// caseSupergraphReload checks Hot Reloads that change the supergraph of a Route while
// clients run operations on it: each of these gets its whole result, whichever of the
// supergraphs it ran on, and afterwards the Route has the fields of the one it has.
func caseSupergraphReload(t *testing.T, n *operationNode) {
	const clients, rounds = 8, 3
	stop, done := make(chan struct{}), make(chan struct{})
	go func() {
		defer close(done)
		atOnce(t, clients, func(ctx context.Context, c *http.Client, client int) error {
			for {
				select {
				case <-stop:
					return nil
				default:
				}
				got, err := postWith(ctx, c, "http://"+n.addr(h1)+"/current", operationBody(`{ book(isbn: "1") { title loans { borrower { name email } } } }`))
				if want := `{"data":{"book":{"title":"Notes","loans":[{"borrower":{"name":"Grace","email":"grace@library.example"}}]}}}`; err != nil || got != want {
					return fmt.Errorf("client %d got %s, %w, want %s", client, got, err, want)
				}
			}
		})
	}()
	defer func() {
		close(stop)
		<-done
	}()
	later := operationBody(`{ book(isbn: "1") { rating } }`)
	wantOperationError(t, n.ask(t, h1, "/current", later), http.StatusBadRequest, "RZ-RT-033", jsonType)
	for range rounds {
		for _, version := range []string{version2, version1} {
			n.pins[currentFile] = supergraphText(t, version)
			if err := n.node.WritePinned(n.pins); err != nil {
				t.Fatal(err)
			}
			n.reload(t, n.library())
			r := n.ask(t, h1, "/current", later)
			if version == version1 {
				wantOperationError(t, r, http.StatusBadRequest, "RZ-RT-033", jsonType)
				continue
			}
			wantData(t, r, `{"book":{"rating":4.5}}`)
		}
	}
}

// traced renders a Bundle with one Route on the supergraph of version 2, whose effective
// Filter Chain subscribes every Phase, onRoute and onChunk through the Plugin of image.
// The Upstream of loans retries an attempt that is answered with 503.
func (n *operationNode) traced(image string) []byte {
	var b graphQLBundle
	b.gateway("traced", n.telemetry)
	b.policy("edge", "headers", "{request: {set: [{name: x-edge, value: a}]}, response: {set: [{name: x-edge, value: b}]}}")
	b.policy("rules", "validation.graphql", "{}")
	b.policy("leg", "headers", "{request: {set: [{name: x-leg, value: a}]}, response: {set: [{name: x-leg, value: b}]}}")
	b.policy("answer", "transform.response", `{set: [{target: header, name: x-answer, valueExpression: 'string(response.body.size())'}]}`)
	_, _ = fmt.Fprintf(&b.text, `---
apiVersion: ruralz/v1alpha1
kind: Plugin
metadata: {name: guest}
spec: {image: %q, abi: ruralz.plugin.v1, phases: [onRoute, onChunk], capabilities: []}
---
apiVersion: ruralz/v1alpha1
kind: Policy
metadata: {name: guest}
spec: {type: plugin, plugin: guest, config: {}}
`, image)
	const policies = "\n  policies: [{name: leg}, {name: answer}]"
	b.upstream("books-h1", "graphql", n.origin.addr(upH1), once+policies)
	b.upstream("loans-h1", "graphql", n.origin.addr(upH1), "\n  retries: {attempts: 1, retryOn: 'response.status == 503'}"+policies)
	b.upstream("people-h1", "graphql", n.origin.addr(upH1), once+policies)
	b.route("library", "path: {exact: /library}", n.onGraph(graphFile(version2), upH1, "  timeout: 120s\n"), "edge", "rules", "guest")
	return []byte(b.text.String())
}

// TestFederatedTrace checks what the signals of a Node tell of one operation over three
// subgraphs, the second of which has to be asked twice: the GraphQL query column of
// docs/architecture/07-multi-protocol.md "Filter Chain applicability per protocol", for
// which the Policies of the Route run once and those of an Upstream for each request to
// its subgraph; a span for each attempt under that of the client's request, with the name
// of the subgraph; the attempts in the metrics of each Upstream; and one access record
// with the last of them.
func TestFederatedTrace(t *testing.T) {
	t.Parallel()
	n := newLibrary(t)
	t.Logf("rule: %s, column GraphQL query, per subgraph fetch", phasesDoc)
	top := newTopology(t, n.pins)
	sink, err := top.StartOTLPSink(otlpsink.Config{})
	if err != nil {
		t.Fatal(err)
	}
	n.telemetry = fmt.Sprintf("  telemetry:\n    otlp: {endpoint: %q}\n    traceSampling: 1\n", sink.URL())
	image, trust := pushPlugin(t, top, phasesGuest())
	n.start(t, top, func() []byte { return n.traced(image) }, trust...)

	ctx, id, trace := guard(t, spanWait), n.origin.newCase(), newTraceID(t)
	var r *response
	if err := advancing(ctx, top, func() error {
		r = n.ask(t, h1, "/library", operationBody(`{ book(isbn: "1") { title loans { borrower { name email } } } }`),
			[2]string{caseHeader, id}, [2]string{subgraphField, "loans=" + serviceFlaky}, [2]string{"Traceparent", "00-" + trace + "-00f067aa0ba902b7-01"})
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	wantData(t, r, `{"book":{"title":"Notes","loans":[{"borrower":{"name":"Grace","email":"grace@library.example"}}]}}`)
	if got := r.Header.Get("X-Edge") + " " + r.Header.Get("X-Leg") + r.Header.Get("X-Answer"); got != "b " {
		t.Errorf("the client got the fields %v, want those of the Route's Policies alone", r.Header)
	}

	legs := []string{"books #1", "loans #1", "loans #2", "people #1"}
	want := []string{"edge onRequestHeaders", "rules onRequestBody", "guest onRoute"}
	for _, leg := range legs {
		want = append(want, leg+" leg onUpstreamRequest", leg+" leg onUpstreamResponseHeaders")
		if leg != "loans #1" {
			want = append(want, leg+" answer onUpstreamResponseBody")
		}
	}
	want = append(want, "edge onResponse")
	// Beside the spans of the Policies there are one for each attempt, one for the match
	// and that of the request.
	if err := advancing(ctx, top, func() error {
		_, err := sink.WaitSpans(ctx, len(want)+len(legs)+2, func(s otlpsink.Span) bool { return s.TraceID() == trace })
		return err
	}); err != nil {
		t.Fatalf("spans of trace %s: %v\n%s", trace, err, sink.FormatTree(trace))
	}
	spans := sink.Trace(trace)
	attempts, server := map[string]string{}, ""
	for _, s := range spans {
		if s.ParentSpanID() == "00f067aa0ba902b7" {
			server = s.SpanID()
		}
	}
	var gotLegs, got []string
	for _, s := range spans {
		if name, ok := strings.CutPrefix(s.Name(), catalog.SpanUpstreamPrefix); ok {
			step := s.AttrString(catalog.AttrCompStep)
			attempts[s.SpanID()] = step + " #" + s.AttrString(catalog.AttrAttempt)
			gotLegs = append(gotLegs, attempts[s.SpanID()])
			if name != step+"-h1" || s.ParentSpanID() != server {
				t.Errorf("the span %s has the step %q and the parent %s, want the subgraph of its Upstream under the request %s", s.Name(), step, s.ParentSpanID(), server)
			}
		}
	}
	for _, s := range spans {
		if policy, ok := strings.CutPrefix(s.Name(), catalog.SpanFilterPrefix); ok {
			got = append(got, strings.TrimSpace(attempts[s.ParentSpanID()]+" "+policy+" "+s.AttrString(catalog.AttrPhase)))
		}
	}
	if !slices.Equal(gotLegs, legs) || !slices.Equal(got, want) {
		t.Errorf("the attempts are\n  %v\nand the calls of the Policies\n  %s\nwant\n  %v\nand\n  %s", gotLegs, strings.Join(got, "\n  "), legs, strings.Join(want, "\n  "))
	}

	rec := n.record(t, trace)
	if rec["route"] != "library" || rec["upstream"] != "people-h1" || rec["endpoint"] != n.origin.addr(upH1) || rec["attempts"] != float64(1) || rec["status"] != float64(http.StatusOK) || rec["protocol"] != "graphql" {
		t.Errorf("access record %v, want that of a graphql request with the last request to a subgraph", rec)
	}
	measured := n.metrics(ctx, t)
	for _, c := range []struct {
		upstream, class string
		want            float64
	}{{"books-h1", "2xx", 1}, {"loans-h1", "2xx", 1}, {"loans-h1", "5xx", 1}, {"people-h1", "2xx", 1}} {
		if got := measured.Sum(catalog.UpstreamAttemptsTotal, promtext.L("upstream", c.upstream, "status_class", c.class)); got != c.want {
			t.Errorf("%s counts %v attempts with %s of %s, want %v", catalog.UpstreamAttemptsTotal, got, c.class, c.upstream, c.want)
		}
	}
	if got := measured.Sum(catalog.HTTPRequestsTotal, promtext.L("route", "library")); got != 1 {
		t.Errorf("%s counts %v requests, want the client's alone", catalog.HTTPRequestsTotal, got)
	}
}

// TestFederatedText checks that no signal of a Node holds a word of an operation on a
// supergraph but its type and its name: not of its document, of the other names and the
// values in it, or of what a subgraph says of these in an error, which goes to the client.
// All of them are canaries here, as in TestOperationText.
func TestFederatedText(t *testing.T) {
	t.Parallel()
	n := newLibrary(t)
	t.Logf("rules: %s, %s", signalsDoc, spansDoc)
	top := newTopology(t, n.pins)
	sink, err := top.StartOTLPSink(otlpsink.Config{})
	if err != nil {
		t.Fatal(err)
	}
	n.telemetry = fmt.Sprintf("  telemetry:\n    otlp: {endpoint: %q}\n    traceSampling: 1\n", sink.URL())
	n.start(t, top, n.library, "RURALZ_LOG_LEVEL=debug")

	const (
		target = "/" + version2 + "/h1"
		// shown is what the span of a request says that has the operation Shown.
		shown = "query Shown"
	)
	value := top.Canary()
	name := strings.ReplaceAll(value, "-", "_")
	top.Secret("a name in the operation", name)
	document := shown + "($" + name + ":ID!){" + name + ":book(isbn:$" + name + "){title}other:book(isbn:\"1\"){rating}add:search(text:" + quoted(value) + "){__typename}}#" + value
	members := []string{`"operationName":"Shown"`, `"variables":{` + quoted(name) + `:` + quoted(value) + `}`}
	whole := operationBody(document, members...)
	post := func(target, body string, header ...[2]string) request {
		return request{Method: http.MethodPost, Target: target, Header: append([][2]string{{"Content-Type", jsonType}}, header...), Body: []byte(body)}
	}
	fails := func(what string) [2]string { return [2]string{subgraphField, "loans=" + what} }
	var requests []traced
	for _, c := range []struct {
		name   string
		r      request
		status int
		// says is what the server span says of the operation.
		says string
		// repeats says that the answer has names of the client's.
		repeats bool
	}{
		{"a POST", post(target, whole), http.StatusOK, shown, true},
		{"a GET", request{Target: target + "?" + url.Values{"query": {document}, "operationName": {"Shown"}, "variables": {`{` + quoted(name) + `:` + quoted(value) + `}`}, name: {value}}.Encode()}, http.StatusOK, shown, true},
		{"a document that the Node keeps", post(target, operationBody(document, append(members, persistedBy(hashOf(document)))...)), http.StatusOK, shown, true},
		{"a subgraph with an error of its own", post(target, whole, fails(serviceFails)), http.StatusOK, shown, true},
		{"a subgraph that answers with a page", post(target, whole, fails(servicePage)), http.StatusOK, shown, true},
		{"a subgraph that breaks its answer off", post(target, whole, fails(serviceCut)), http.StatusOK, shown, true},
		{"a subgraph that nobody answers for", post("/unreached", whole), http.StatusOK, shown, true},
		{"answers that are too long", post(target, whole, fails(serviceFull)), http.StatusBadGateway, shown, false},
		{"an operation past a limit", post("/limited", whole), http.StatusBadRequest, shown, false},
		{"a field that there is not", post(target, operationBody("{"+name+"(by:"+quoted(value)+")}")), http.StatusBadRequest, "query", false},
		{"a value that is none of its type", post(target, operationBody("{books(by:"+name+"){title}}")), http.StatusBadRequest, "query", false},
		{"a value of a variable that is none of its type", post(target, operationBody("query($"+name+":Int){books(take:$"+name+"){title}}", members[1])), http.StatusBadRequest, "query", false},
		{"a document that the Route does not trust", post("/trusted", whole), http.StatusBadRequest, shown, false},
		{"a fixed operation", request{Target: "/books/1?" + name + "=" + value}, http.StatusOK, "", false},
		{"a value of a fixed operation", post("/loans", `{"isbn":`+quoted(value)+`,"to":"p1"}`), http.StatusOK, "", false},
		{"one that it does not take", post("/loans", `{"isbn":"1","to":{`+quoted(name)+`:`+quoted(value)+`}}`), http.StatusBadRequest, "", false},
	} {
		trace := newTraceID(t)
		c.r.Header = withCase(n.origin.newCase(), append(c.r.Header, [2]string{"Traceparent", "00-" + trace + "-" + theirSpan + "-01"})...)
		conn := n.dialH1(t, h1)
		r := conn.exchange(guard(t, exchangeGuard), c.r.method(), c.r.h1Bytes(n.addr(h1)))
		conn.close()
		if r.Status != c.status {
			t.Errorf("%s: response %v, want %d", c.name, r, c.status)
		}
		if c.repeats {
			if !bytes.Contains(r.Body, []byte(name)) {
				t.Errorf("%s: response %v, want one with the client's own names", c.name, r)
			}
			r.Body = nil
		}
		n.capture(r)
		n.record(t, trace)
		requests = append(requests, traced{name: c.name, trace: trace, says: c.says})
	}
	wantOnSpans(t, top, sink, requests)
}
