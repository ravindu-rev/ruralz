// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package handler

import (
	"encoding/json"
	"net/http"
	"net/url"
	"slices"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/ravindu-rev/ruralz/internal/config/revision"
	"github.com/ravindu-rev/ruralz/internal/gateway/snapshot"
	gql "github.com/ravindu-rev/ruralz/internal/graphql"
	"github.com/ravindu-rev/ruralz/internal/telemetry/emit"
	"github.com/ravindu-rev/ruralz/pkg/config/v1alpha1"
)

// The Response Cache on the Routes of a served Node
// (docs/architecture/09-traffic-management-and-resilience.md "Response caching").

// fresh is what an Upstream says of an answer that the Response Cache keeps for a
// minute and then refreshes behind a client's back.
const fresh = "max-age=60, stale-while-revalidate=600"

// numbered returns an Upstream whose answers are JSON objects with their number.
func numbered(object func(i int) string) func(sent) reply {
	i := 0
	return func(sent) reply {
		i++
		r := jsonReply(object(i))
		r.header.Set("Cache-Control", fresh)
		return r
	}
}

// stored waits until the Response Cache has the answer that a client got for target.
// No request goes on to an Upstream meanwhile.
func (n *served) stored(target string) {
	n.t.Helper()
	waitUntil(n.t, "the store", func() bool {
		return n.do(n.request(http.MethodGet, target, "", "Cache-Control", "only-if-cached")).Code == http.StatusOK
	})
}

// revalidations are the background revalidations of a Route by their result.
type revalidations [emit.NumRevalidationResults]atomic.Int64

// revalidationsOf has the Route count its revalidations for the test, from now on.
func revalidationsOf(rt *snapshot.Route) *revalidations {
	r := &revalidations{}
	for i := range r {
		rt.Metrics.Revalidations[i] = added{&r[i]}
	}
	return r
}

// added is a counter that a test reads.
type added struct{ n *atomic.Int64 }

// Add implements emit.Counter.
func (c added) Add(_ emit.Stripe, n uint64) { c.n.Add(int64(n)) } //nolint:gosec // G115: a handful of requests.

// one waits until one revalidation is over, and checks its result.
func (r *revalidations) one(t *testing.T, result int) {
	t.Helper()
	over := func() (all int64) {
		for i := range r {
			all += r[i].Load()
		}
		return all
	}
	waitUntil(t, "a background revalidation", func() bool { return over() > 0 })
	if r[result].Swap(0) != 1 || over() != 0 {
		t.Fatalf("the revalidation is none of result %d, or not the only one", result)
	}
}

// staleHit has the answer to target go stale, and checks that the next client gets
// it at once all the same.
func (n *served) staleHit(target, body string) {
	n.t.Helper()
	n.clk.Advance(61 * time.Second)
	res := n.get(target)
	if status := res.Header().Get("Cache-Status"); res.Code != http.StatusOK || res.Body.String() != body || !strings.HasPrefix(status, "ruralz;hit;ttl=-") {
		n.t.Fatalf("answered %d %s (Cache-Status %q), want the stale %s", res.Code, res.Body, status, body)
	}
}

// TestRevalidatedInTheBackground covers what a Node sends to refresh a stored answer
// after it has served it stale: the request that brought the answer, as the Policies
// of the Route had left it, with all that the expressions of its legs read of it. The
// entry then holds the new answer.
func TestRevalidatedInTheBackground(t *testing.T) {
	number := func(i int) string { return `{"n":` + strconv.Itoa(i) + `}` }
	keep := policy("keep", v1alpha1.PolicyTypeCache, `{}`, "")
	web := func(extra string) string {
		return resource("Upstream", "web", "  protocol: http\n  endpoints:\n    - address: \"web.example:80\"\n"+extra)
	}
	template := "  match:\n    path:\n      template: \"/items/{id}\"\n"
	for _, tt := range []struct {
		name, target string
		docs         []string
		answer       func(i int) string
		// want are the requests, as "<method> <uri> <X-Id> <body>".
		want  []string
		first string
		then  string
	}{
		{
			name: "one Upstream", target: "/items/a%2Fb?q=1", answer: number,
			docs: []string{
				web(attached("tell")), policy("tell", v1alpha1.PolicyTypeHeaders, `{"request":{"set":[{"name":"X-Id","valueExpression":"request.pathParams.id + \" \" + request.rawPathParams.id"}]}}`, ""),
				resource("Route", "items", template+"  upstreams:\n    - name: web\n"+attached("keep")),
			},
			want: []string{`GET /items/a%2Fb?q=1 a/b a%2Fb `}, first: `{"n":1}`, then: `{"n":2}`,
		},
		{
			name: "a path that a Policy rewrote", target: "/items/7?q=1&drop=1", answer: number,
			docs: []string{
				web(attached("tell")), policy("tell", v1alpha1.PolicyTypeHeaders, `{"request":{"set":[{"name":"X-Id","valueExpression":"request.pathParams.id"}]}}`, ""),
				policy("move", v1alpha1.PolicyTypeTransformRequest, `{"set":[{"target":"path","valueExpression":"\"/items/of/\" + request.pathParams.id"},{"target":"query","name":"by","valueExpression":"\"node\""}],"remove":[{"target":"query","name":"drop"}]}`, ""),
				resource("Route", "items", template+"  upstreams:\n    - name: web\n"+attached("keep", "move")),
			},
			want: []string{`GET /items/of/7?q=1&by=node 7 `}, first: `{"n":1}`, then: `{"n":2}`,
		},
		{
			name: "a composition that merges", target: "/items/7", answer: number,
			docs: []string{
				web(""),
				resource("Route", "items", template+"  composition:\n    mode: aggregate\n    steps:\n      - name: one\n        upstream: web\n        pathExpression: '\"/one/\" + request.pathParams.id'\n"+attached("keep")),
			},
			want: []string{`GET /one/7  `}, first: `{"n":1}`, then: `{"n":2}`,
		},
		{
			name: "a composition whose last step streams", target: "/items/7", answer: number,
			docs: []string{
				web(""),
				resource("Route", "items", template+"  composition:\n    mode: sequential\n    steps:\n      - name: one\n        upstream: web\n        pathExpression: '\"/one/\" + request.pathParams.id'\n      - name: two\n        upstream: web\n        pathExpression: '\"/two/\" + string(int(steps.one.body.n))'\n"+attached("keep")),
			},
			want: []string{`GET /one/7  `, `GET /two/1  `}, first: `{"n":2}`, then: `{"n":4}`,
		},
		{
			name: "a fixed operation", target: "/products/7", answer: func(i int) string { return `{"data":` + number(i) + `}` },
			docs: []string{graphUpstream("shop", ""), fixedRoute(byID(), "", attached("keep"))},
			want: []string{`POST /graphql  ` + productRequest(`{"id":"7"}`)}, first: `{"n":1}`, then: `{"n":2}`,
		},
		{
			name: "a fixed operation on a supergraph", target: "/rest", answer: func(i int) string { return `{"data":{"version":"` + strconv.Itoa(i) + `"}}` },
			docs: []string{graphUpstream("books", ""), graphUpstream("loans", ""), graphUpstream("people", ""), fixedLibrary(t, "{ version }", nil, "", attached("keep"))},
			want: []string{`POST /graphql  {"query":"{version}"}`}, first: `{"version":"1"}`, then: `{"version":"2"}`,
		},
	} {
		t.Run(tt.name, func(t *testing.T) {
			n := newServed(t, nil, numbered(tt.answer))
			s := n.apply(map[string]string{graphFile: supergraph(t, version2)}, append([]string{edge(""), keep}, tt.docs...)...)
			jobs := revalidationsOf(s.Routes[0])
			said := func() []string {
				var out []string
				for _, s := range n.ups.take() {
					out = append(out, s.method+" "+s.uri+" "+s.header.Get("X-Id")+" "+s.body)
				}
				return out
			}
			if res := n.get(tt.target); res.Code != http.StatusOK || res.Body.String() != tt.first {
				t.Fatalf("answered %d %s, want 200 %s", res.Code, res.Body, tt.first)
			}
			if got := said(); strings.Join(got, "\n") != strings.Join(tt.want, "\n") {
				t.Fatalf("sent %q, want %q", got, tt.want)
			}
			n.stored(tt.target)

			n.staleHit(tt.target, tt.first)
			jobs.one(t, emit.RevalidationRefreshed)
			got := said()
			for i := range got {
				got[i] = strings.Replace(got[i], "GET /two/3", "GET /two/1", 1)
			}
			if strings.Join(got, "\n") != strings.Join(tt.want, "\n") {
				t.Errorf("refreshed with %q, want %q", got, tt.want)
			}
			// Past the time for which the Node keeps an entry that it has just read.
			n.clk.Advance(2 * time.Second)
			if res := n.get(tt.target); res.Code != http.StatusOK || res.Body.String() != tt.then || len(n.ups.take()) != 0 {
				t.Errorf("answered %d %s after the refresh, want %s from the cache", res.Code, res.Body, tt.then)
			}
		})
	}
}

// TestCachedMutation covers a Route whose fixed operation is a mutation
// (docs/architecture/07-multi-protocol.md "Fixed operations"). Every request runs it,
// whatever its method and its Cache-Control are: no answer stands in for that, neither one
// that another Route at the address has left in the Response Cache nor one of a query that
// the Route ran before a Hot Reload, and none is kept. A success ends what the cache has at
// the address, and a failure does not. The last two hold for a Route without a cache
// Policy too. No cache in front of the Node keeps an answer either, whatever the services
// say of it: each has no-store and no other field on caching.
func TestCachedMutation(t *testing.T) {
	const run = "X-Run"
	one := func(extra string) (query, mutation string) {
		query = fixedRoute(byID(), "product.id", extra)
		return query, strings.Replace(query, "query GetProduct", "mutation GetProduct", 1)
	}
	graph := func(extra string) (query, mutation string) {
		return fixedLibrary(t, "{ version }", nil, "version", extra), fixedLibrary(t, `mutation { lend(isbn: "2", to: "p1") { id } }`, nil, "lend.id", extra)
	}
	for _, tt := range []struct {
		name, target, path string
		// rest returns the Route rest with a query, and with a mutation.
		rest   func(extra string) (query, mutation string)
		cached bool
	}{
		{"one Upstream", "/products/7", `template: "/products/{id}"`, one, true},
		{"one Upstream, without a Policy", "/products/7", `template: "/products/{id}"`, one, false},
		{"a supergraph", "/rest", "exact: /rest", graph, true},
		{"a supergraph, without a Policy", "/rest", "exact: /rest", graph, false},
	} {
		t.Run(tt.name, func(t *testing.T) {
			// Each answer has its number, at the target of whatever operation.
			answer, down := numbered(func(i int) string {
				return strings.ReplaceAll(`{"data":{"product":{"id":"N"},"version":"N","lend":{"id":"N"}}}`, "N", strconv.Itoa(i))
			}), false
			n := newServed(t, nil, func(s sent) reply {
				if down {
					return reply{status: http.StatusServiceUnavailable}
				}
				r := answer(s)
				r.header.Set("Cache-Control", "max-age=86400")
				r.header.Set("Cdn-Cache-Control", "max-age=60")
				r.header.Set("Surrogate-Control", "max-age=60")
				return r
			})
			extra := ""
			if tt.cached {
				extra = attached("keep")
			}
			query, mutation := tt.rest(extra)
			// The Route rest gets the requests with X-Run, and the Route pages all others.
			serve := func(rest string) {
				t.Helper()
				n.apply(map[string]string{graphFile: supergraph(t, version2)},
					edge(""), policy("keep", v1alpha1.PolicyTypeCache, `{}`, ""),
					graphUpstream("shop", ""), graphUpstream("books", ""), graphUpstream("loans", ""), graphUpstream("people", ""),
					resource("Upstream", "web", "  protocol: http\n  endpoints:\n    - address: \"web.example:80\"\n"),
					resource("Route", "pages", "  match:\n    path:\n      "+tt.path+"\n  upstreams:\n    - name: web\n"+attached("keep")),
					strings.Replace(rest, "  match:\n", "  match:\n    headers: [{name: "+run+", present: true}]\n", 1))
			}
			// runs checks that a request on the Route rest runs the mutation once.
			runs := func(method string, status int, fields ...string) {
				t.Helper()
				res := n.do(n.request(method, tt.target, "", append(fields, run, "1")...))
				sent := n.ups.take()
				if len(sent) != 1 || !strings.Contains(sent[0].body, `{"query":"mutation`) || res.Code != status {
					t.Fatalf("%s: answered %d %s after %+v; want %d for one mutation", method, res.Code, res.Body, sent, status)
				}
				if rec := n.last(); rec.Route != "rest" || rec.Cache != "" || res.Header()["Cache-Status"] != nil {
					t.Errorf("%s: the Route %s has the cache result %q and Cache-Status %q, want none on the Route rest", method, rec.Route, rec.Cache, res.Header()["Cache-Status"])
				}
				if h := res.Header(); !slices.Equal(h["Cache-Control"], []string{"no-store"}) || h["Cdn-Cache-Control"] != nil || h["Surrogate-Control"] != nil {
					t.Errorf("%s: a cache in front of the Node gets %v, want no-store alone", method, h)
				}
			}
			// kept reports whether the cache has an answer for a client with these header
			// fields, past the time for which the Node keeps what it has just read of it.
			kept := func(fields ...string) bool {
				n.clk.Advance(2 * time.Second)
				res := n.do(n.request(http.MethodGet, tt.target, "", append(fields, "Cache-Control", "only-if-cached")...))
				return res.Code == http.StatusOK
			}

			serve(mutation)
			for _, method := range []string{http.MethodGet, http.MethodHead, http.MethodPost, http.MethodOptions} {
				if res := n.get(tt.target); res.Code != http.StatusOK || len(n.ups.take()) != 1 {
					t.Fatalf("the Route pages answered %d %s, want an answer that its Upstream gave", res.Code, res.Body)
				}
				waitUntil(t, "the store", func() bool { return kept() })
				down = true
				runs(method, http.StatusBadGateway)
				down = false
				if !kept() {
					t.Fatalf("%s: a mutation that failed has ended the entry of the address", method)
				}
				runs(method, http.StatusOK, "Cache-Control", "only-if-cached")
				waitUntil(t, "the end of the entry after a "+method, func() bool { return !kept() })
			}
			if !tt.cached {
				return
			}

			serve(query)
			res := n.do(n.request(http.MethodGet, tt.target, "", run, "1"))
			if res.Code != http.StatusOK || len(n.ups.take()) != 1 {
				t.Fatalf("the query answered %d %s, want an answer of its Upstream", res.Code, res.Body)
			}
			if h := res.Header(); h.Get("Cache-Control") != "max-age=86400" || h.Get("Cdn-Cache-Control") != "max-age=60" || h.Get("Surrogate-Control") != "max-age=60" {
				t.Errorf("a cache in front of the Node gets %v for the query, want what the service says", h)
			}
			waitUntil(t, "the store", func() bool { return kept(run, "1") })
			serve(mutation)
			runs(http.MethodGet, http.StatusOK)
			serve(query)
			waitUntil(t, "the end of the answer to the query", func() bool { return !kept(run, "1") })
		})
	}
}

// inQuery returns the target of a GET on /graphql with the parameters given as name
// and value.
func inQuery(pairs ...string) string {
	q := "/graphql"
	for i, sep := 0, "?"; i+1 < len(pairs); i, sep = i+2, "&" {
		q += sep + pairs[i] + "=" + url.QueryEscape(pairs[i+1])
	}
	return q
}

// numberedID is the result of an operation that asks for an id.
func numberedID(i int) string { return `{"data":{"me":{"id":"` + strconv.Itoa(i) + `"}}}` }

// TestCachedOperations covers which requests of a Route to a graphql Upstream the
// Response Cache is for (docs/architecture/07-multi-protocol.md "GraphQL"): a GET
// that names its document by a hash, each with its variables. Every other request
// goes past it, and has the answers of the Upstream, or a refusal, as without it.
func TestCachedOperations(t *testing.T) {
	const document = "query Me($id: ID) { me(id: $id) { id } }"
	hash := strings.TrimPrefix(persisted(document), `"extensions":`)
	one := []string{"variables", `{"id":"1"}`}
	both := inQuery(append(one, "query", document, "extensions", hash)...)
	alone := inQuery(append(one, "extensions", hash)...)
	n := newServed(t, nil, numbered(numberedID))
	n.apply(nil, edge(""), graphUpstream("shop", ""), policy("keep", v1alpha1.PolicyTypeCache, `{}`, ""), graphRoute("graphql", attached("keep")))

	const status, miss, hit, bypass = "Cache-Status", "miss", "hit", "bypass"
	for _, tt := range []struct {
		name, method, target, body string
		fields                     []string
		// cache is the result that the access record has, "" for none, and result what
		// the answer holds: the number of the Upstream's result, or the code of an error.
		cache, result string
		status        int
		// sent is set for a request that the Upstream answers.
		sent bool
	}{
		{"a hash that nobody knows", http.MethodGet, alone, "", nil, miss, "PERSISTED_QUERY_NOT_FOUND", 200, false},
		{"a document with its hash", http.MethodGet, both, "", nil, miss, "1", 200, true},
		{"the same once more", http.MethodGet, both, "", nil, hit, "1", 200, false},
		{"the hash alone", http.MethodGet, alone, "", nil, miss, "2", 200, true},
		{"the hash alone once more", http.MethodGet, alone, "", nil, hit, "2", 200, false},
		{"other variables", http.MethodGet, inQuery("variables", `{"id":"2"}`, "extensions", hash), "", nil, miss, "3", 200, true},
		{"a document without its hash", http.MethodGet, inQuery("query", document), "", nil, bypass, "4", 200, true},
		{"a document without its hash once more", http.MethodGet, inQuery("query", document), "", nil, bypass, "5", 200, true},
		{"a document without its hash, from the cache only", http.MethodGet, inQuery("query", document), "", []string{"Cache-Control", "only-if-cached"}, bypass, "RZ-RT-018", 504, false},
		{"other extensions", http.MethodGet, inQuery("query", document, "extensions", `{"trace":1}`), "", nil, bypass, "6", 200, true},
		{"a POST with a hash", http.MethodPost, "/graphql", operation(document, ","+persisted(document)), []string{"Content-Type", "application/json"}, "", "7", 200, true},
		{"a POST with a hash once more", http.MethodPost, "/graphql", operation(document, ","+persisted(document)), []string{"Content-Type", "application/json"}, "", "8", 200, true},
		{"the first request after the POSTs", http.MethodGet, both, "", nil, hit, "1", 200, false},
		{"a hash of another document", http.MethodGet, inQuery("query", "{me{id}}", "extensions", hash), "", nil, miss, "RZ-RT-033", 400, false},
		{"a hash that is none", http.MethodGet, inQuery("query", document, "extensions", `{"persistedQuery":1}`), "", nil, bypass, "RZ-RT-033", 400, false},
		{"no request", http.MethodGet, "/graphql", "", nil, bypass, "RZ-RT-033", 400, false},
		{"a HEAD", http.MethodHead, both, "", nil, bypass, "", 400, false},
	} {
		res := n.do(n.request(tt.method, tt.target, tt.body, tt.fields...))
		if got := n.last().Cache; res.Code != tt.status || got != tt.cache || tt.result != "" && !strings.Contains(res.Body.String(), `"`+tt.result+`"`) {
			t.Fatalf("%s: answered %d %s with the cache result %q, want %d, %q in it and %q", tt.name, res.Code, res.Body, got, tt.status, tt.result, tt.cache)
		}
		if got := len(n.ups.take()); got > 1 || (got == 1) != tt.sent {
			t.Fatalf("%s: the Upstream got %d requests", tt.name, got)
		}
		if tt.cache == miss && tt.sent {
			if got := res.Header().Get(status); got != "ruralz;fwd=uri-miss;stored" {
				t.Errorf("%s: %s = %q, want the answer stored", tt.name, status, got)
			}
			n.stored(tt.target)
		}
		if tt.cache == bypass && tt.sent && res.Header().Get(status) != "ruralz;fwd=bypass" {
			t.Errorf("%s: %s = %q, want a bypass", tt.name, status, res.Header().Get(status))
		}
	}
}

// TestCachedOperationRechecked covers the refresh of a stored answer to an operation:
// the Node sends the request that it had made of the client's, but only while the
// rules of the Route, which a Hot Reload may have changed, let the operation run. One
// that they refuse does not go to the Upstream again, and its answer stays until it
// is too old to serve.
func TestCachedOperationRechecked(t *testing.T) {
	const document = "query Me($id: ID) { me(id: $id) { id } }"
	files := map[string]string{}
	trusting := func(name string, documents ...string) string {
		set := map[string]string{}
		for _, d := range documents {
			set[gql.Hash(d)] = d
		}
		list, err := json.Marshal(set)
		if err != nil {
			t.Fatal(err)
		}
		files[name] = string(list)
		return `{trustedDocuments: {file: ` + name + `, digest: "` + revision.Sum(list).String() + `"}}`
	}
	known, others := trusting("known.documents", "{me{id}}", document), trusting("others.documents", "{me{id}}")
	for _, tt := range []struct {
		name string
		// before and after are the configs of the validation.graphql Policy, "" for a
		// Route without one, and extra has the spec lines of the later one.
		before, after, extra string
		result               int
	}{
		{"no Policy", "", "", "", emit.RevalidationRefreshed},
		{"a limit that the operation keeps", `{maxDepth: 2}`, `{maxDepth: 2}`, "", emit.RevalidationRefreshed},
		{"a limit that is lower now", `{maxDepth: 2}`, `{maxDepth: 1}`, "", emit.RevalidationKept},
		{"a first Policy with a lower limit", "", `{maxDepth: 1}`, "", emit.RevalidationKept},
		{"a lower limit for other clients", `{maxDepth: 2}`, `{maxDepth: 1}`, "  when: \"'x-other' in request.headers\"\n", emit.RevalidationKept},
		{"a trusted document", known, known, "", emit.RevalidationRefreshed},
		{"a document that is trusted now", "", known, "", emit.RevalidationRefreshed},
		{"a document that is trusted no more", known, others, "", emit.RevalidationKept},
	} {
		t.Run(tt.name, func(t *testing.T) {
			n := newServed(t, nil, numbered(numberedID))
			serve := func(config, extra string) *snapshot.Snapshot {
				docs := []string{edge(""), graphUpstream("shop", ""), policy("keep", v1alpha1.PolicyTypeCache, `{}`, "")}
				if config == "" {
					return n.apply(files, append(docs, graphRoute("graphql", attached("keep")))...)
				}
				return n.apply(files, append(docs, policy("rules", v1alpha1.PolicyTypeValidationGraphQL, config, extra), graphRoute("graphql", attached("keep", "rules")))...)
			}
			serve(tt.before, "")
			target := inQuery("query", document, "variables", `{"id":"1"}`, "extensions", strings.TrimPrefix(persisted(document), `"extensions":`), "debug", "1")
			if res := n.get(target); res.Code != http.StatusOK || res.Body.String() != numberedID(1) {
				t.Fatalf("answered %d %s", res.Code, res.Body)
			}
			first := n.one()
			if want := inQuery("query", "query Me($id:ID){me(id:$id){id}}", "operationName", "Me", "variables", `{"id":"1"}`); first.method != http.MethodGet || first.uri != want {
				t.Fatalf("sent %s %s, want GET %s", first.method, first.uri, want)
			}
			n.stored(target)

			jobs := revalidationsOf(serve(tt.after, tt.extra).Routes[0])
			n.staleHit(target, numberedID(1))
			jobs.one(t, tt.result)
			n.clk.Advance(2 * time.Second)
			if tt.result == emit.RevalidationKept {
				if got := n.ups.take(); len(got) != 0 {
					t.Errorf("the Upstream got %+v, which the rules forbid", got)
				}
				if res := n.get(target); res.Code != http.StatusOK || res.Body.String() != numberedID(1) {
					t.Errorf("answered %d %s, want the stale answer", res.Code, res.Body)
				}
				return
			}
			if again := n.one(); again.method != http.MethodGet || again.uri != first.uri || again.body != "" {
				t.Errorf("refreshed with %s %s %s, want GET %s", again.method, again.uri, again.body, first.uri)
			}
			if res := n.get(target); res.Code != http.StatusOK || res.Body.String() != numberedID(2) || len(n.ups.take()) != 0 {
				t.Errorf("answered %d %s after the refresh, want %s from the cache", res.Code, res.Body, numberedID(2))
			}
		})
	}
}
