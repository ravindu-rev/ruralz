// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

//go:build integration

package protocol

import (
	"fmt"
	"maps"
	"net/http"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/ravindu-rev/ruralz/internal/filter/cache"
	"github.com/ravindu-rev/ruralz/internal/testkit/topology"
)

const (
	// mergeRulesDoc is the document of the rules by which the answer of a composition says
	// for how long somebody may keep it.
	mergeRulesDoc = "docs/architecture/03-data-plane.md#merge-rules"
	// stepsDoc is the document of what the steps of a composition send.
	stepsDoc = "docs/architecture/03-data-plane.md#composition-engine"
)

// compositionRoute renders a Route behind the path of its name with a composition of steps.
func compositionRoute(name, mode, policies string, steps ...string) string {
	return document("Route", name, `
  match:
    path: {exact: /`+name+`}
  policies: [`+policies+`]
  composition:
    mode: `+mode+`
    steps:
      - `+strings.Join(steps, "\n      - "))
}

// cachingBundle renders a Bundle with sequential compositions of two steps, each behind the
// path of its name:
//
//   - alone, whose last step answers by itself, and merged, whose last step merges;
//   - named, as alone, with a headers Policy on the Upstream of the first step that says for
//     how long to keep what that one answers, and single, whose first step never runs;
//   - quick, as alone, whose last step goes to an Upstream over HTTP/3, on a Node that has it;
//   - page and merged-page, with a cache Policy, whose first step says who the user is and
//     whose last one answers with the page of that user.
func cachingBundle(o *origin) []byte {
	type composition struct{ name, policies, first, last string }
	const (
		first  = "{name: first, upstream: plain, path: /first}"
		last   = "{name: last, upstream: plain, path: /last}"
		user   = "{name: user, upstream: plain, path: /user}"
		pageOf = `{name: page, upstream: plain, pathExpression: '"/pages/" + url.pathEscape(steps.user.body.name)'`
	)
	var (
		b         strings.Builder
		upstreams = []smallUpstream{{name: "plain", address: o.addr(upH1)}}
		routes    = []composition{
			{"alone", "", first, last},
			{"merged", "", first, "{name: last, upstream: plain, path: /last, group: last}"},
			{"named", "", "{name: first, upstream: fresh, path: /first}", last},
			{"single", "", "{name: first, upstream: plain, path: /first, when: 'false'}", last},
			{"page", "{name: cache}", user, pageOf + "}"},
			{"merged-page", "{name: cache}", user, pageOf + ", group: page}"},
		}
	)
	if servesHTTP3() {
		upstreams = append(upstreams, smallUpstream{name: "quick", address: o.addr(upH3), httpVersion: "http3", tls: true})
		routes = append(routes, composition{"quick", "", first, "{name: last, upstream: quick, path: /last}"})
	}
	b.Write(smallBundle(&smallListener{http3: servesHTTP3()}, upstreams...))
	b.WriteString(document("Policy", "freshness", `
  type: headers
  config:
    response:
      set: [{name: cache-control, value: "public, max-age=90"}]`))
	b.WriteString(document("Policy", "cache", `
  type: cache
  config: {}`))
	b.WriteString(document("Upstream", "fresh", `
  protocol: http
  endpoints:
    - address: "`+o.addr(upH1)+`"
  policies: [{name: freshness}]`))
	for _, r := range routes {
		b.WriteString(compositionRoute(r.name, "sequential", r.policies, r.first, r.last))
	}
	return []byte(b.String())
}

// TestCompositionCaching checks what the answer of a sequential composition says of its
// caching: nobody may keep it longer, or give it to more clients, than each of the steps
// that answered allows. The Response Cache goes by it as every other cache does.
func TestCompositionCaching(t *testing.T) {
	t.Parallel()
	// A lifetime is that of an answer which no time has passed over.
	needsTestClock(t)
	top := newTopology(t)
	o := startOrigin(t, top)
	g := startNode(t, top, o, cachingBundle(o))
	t.Logf("rule: %s", mergeRulesDoc)
	t.Run("header fields", func(t *testing.T) { caseCachingFields(t, g) })
	t.Run("trailers", func(t *testing.T) { caseCachingTrailers(t, g) })
	for _, route := range []string{"page", "merged-page"} {
		t.Run("the Response Cache, "+route, func(t *testing.T) { caseCachedPages(t, g, route) })
	}
}

// object is an answer of the origin with a JSON object, which says nothing of its age but
// what is in header.
func object(header http.Header, body string) given {
	h := header.Clone()
	if h == nil {
		h = http.Header{}
	}
	h["Date"] = nil
	h.Set("Content-Type", "application/json")
	return given{status: http.StatusOK, header: h, body: body}
}

// expires is a date in Expires that never comes.
const expires = "Fri, 31 Dec 9999 23:59:59 GMT"

// caseCachingFields checks the fields by which a cache goes, on every client protocol.
func caseCachingFields(t *testing.T, g *gateway) {
	says := func(cacheControl string) http.Header { return http.Header{"Cache-Control": {cacheControl}} }
	for _, c := range []struct {
		name, route string
		// first and last are what the steps answer, and want is what the client gets.
		first, last, want http.Header
	}{
		{
			"a private step", "alone",
			http.Header{"Cache-Control": {"private, max-age=600"}, "Vary": {"Cookie"}},
			http.Header{"Cache-Control": {"public, max-age=60"}, "Cdn-Cache-Control": {"public, max-age=3600"}, "Etag": {`"v"`}, "Expires": {expires}, "Vary": {"Accept-Language, cookie"}},
			http.Header{"Cache-Control": {"private, max-age=60"}, "Cdn-Cache-Control": {"private, max-age=600"}, "Etag": {`"v"`}, "Vary": {"Cookie, Accept-Language"}},
		},
		{"a step that nobody may store", "alone", says("no-store"), says("public, max-age=60"), says("no-store")},
		{"a step without a freshness", "alone", nil, says("public, max-age=60"), says("no-store")},
		{"a step whose Upstream has a Policy that names one", "named", nil, says("public, max-age=600"), says("public, max-age=90")},
		{"public steps", "alone", says("public, max-age=60"), says("public, max-age=600"), says("public, max-age=60")},
		{
			"steps that come out of a cache", "alone",
			http.Header{"Cache-Control": {"max-age=100"}, "Age": {"40"}},
			http.Header{"Cache-Control": {"max-age=600"}, "Age": {"10"}},
			http.Header{"Cache-Control": {"max-age=70"}, "Age": {"10"}},
		},
		{
			"a private step before one that merges", "merged",
			http.Header{"Cache-Control": {"private, max-age=600"}, "Vary": {"Cookie"}},
			http.Header{"Cache-Control": {"public, max-age=60"}, "Etag": {`"v"`}},
			http.Header{"Cache-Control": {"private, max-age=60"}, "Vary": {"Cookie"}},
		},
		{
			"a step that one kind of cache may not store", "alone",
			http.Header{"Cache-Control": {"public, max-age=600"}, "Cdn-Cache-Control": {"no-store"}, "X-Accel-Expires": {"off"}},
			says("public, max-age=60"),
			http.Header{"Cache-Control": {"public, max-age=60"}, "Cdn-Cache-Control": {"no-store"}, "X-Accel-Expires": {"0"}},
		},
		{
			"a step that one kind of cache may not store, before one that merges", "merged",
			http.Header{"Cache-Control": {"public, max-age=600"}, "Cdn-Cache-Control": {"private, max-age=30"}, "Surrogate-Control": {"no-store"}},
			says("public, max-age=60"),
			http.Header{"Cache-Control": {"public, max-age=60"}, "Cdn-Cache-Control": {"private, max-age=30"}, "Surrogate-Control": {"no-store"}},
		},
		{
			"a private step before one with fields for some caches", "alone",
			says("private, max-age=600"),
			http.Header{"Cache-Control": {"public, max-age=60"}, "Edge-Control": {"max-age=1d"}, "Surrogate-Control": {"max-age=3600"}, "X-Accel-Expires": {"3600"}},
			http.Header{"Cache-Control": {"private, max-age=60"}, "Edge-Control": {"no-store"}, "Surrogate-Control": {"no-store"}, "X-Accel-Expires": {"0"}},
		},
		{
			"steps that say how long in a sum and in units", "alone",
			http.Header{"Cache-Control": {"public, max-age=600"}, "Edge-Control": {"max-age=1d"}, "Surrogate-Control": {"max-age=60+30"}},
			http.Header{"Cache-Control": {"private, max-age=60"}, "Edge-Control": {"max-age=2h"}, "Surrogate-Control": {"max-age=5m"}},
			http.Header{"Cache-Control": {"private, max-age=60"}, "Edge-Control": {"max-age=7200"}, "Surrogate-Control": {"max-age=60"}},
		},
		{
			"no step before the last one", "single",
			says("no-store"),
			http.Header{"Cache-Control": {"public, max-age=60, immutable"}, "Expires": {expires}, "Surrogate-Control": {"max-age=60+30"}},
			http.Header{"Cache-Control": {"public, max-age=60, immutable"}, "Expires": {expires}, "Surrogate-Control": {"max-age=60+30"}},
		},
	} {
		t.Run(c.name, func(t *testing.T) {
			eachProto(t, servedProtos(), func(t *testing.T, p proto) {
				id := g.origin.newCase()
				g.origin.answersAt(id, "/first", object(c.first, `{"step":"first"}`))
				g.origin.answersAt(id, "/last", object(c.last, `{"step":"last"}`))
				r := g.do(t, p, request{Target: "/" + c.route, Header: withCase(id)})
				if r.Status != http.StatusOK || !strings.Contains(string(r.Body), `{"step":"last"}`) {
					t.Fatalf("%v, want the answer of the last step", r)
				}
				for _, name := range []string{"Age", "Cache-Control", "Cdn-Cache-Control", "Edge-Control", "Etag", "Expires", "Surrogate-Control", "Vary", "X-Accel-Expires"} {
					if got, want := r.Header.Values(name), c.want.Values(name); !slices.Equal(got, want) {
						t.Errorf("%s %q, want %q", name, got, want)
					}
				}
			})
		})
	}
}

// caseCachingTrailers checks the trailer section of a last step that answers by itself, on
// every client protocol. Where it comes after another step, no field there says for how long
// to keep the answer, since the header section has said it. Everything else in it arrives,
// whether the Upstream has declared it or not.
func caseCachingTrailers(t *testing.T, g *gateway) {
	const public = "public, max-age=600"
	var (
		sums = http.Header{"X-Declared-Sum": {"1"}, "X-Late-Sum": {"2"}}
		all  = http.Header{
			"Cache-Control": {public}, "Cdn-Cache-Control": {public}, "Edge-Control": {public}, "Expires": {expires}, "Surrogate-Control": {public},
			"Vary": {"Origin"}, "X-Accel-Expires": {"600"}, "X-Declared-Sum": {"1"}, "X-Late-Sum": {"2"},
		}
		some = http.Header{"Cdn-Cache-Control": {public}, "X-Declared-Sum": {"1"}, "X-Late-Sum": {"2"}}
	)
	for _, c := range []struct {
		name, route string
		// sent is the trailer section of the last step, and want what the client gets.
		sent, want http.Header
	}{
		{"a private step before", "alone", all, sums},
		{"a private step before one over HTTP/3", "quick", all, sums},
		{"no step before", "single", some, some},
	} {
		t.Run(c.name, func(t *testing.T) {
			if c.route == "quick" {
				h3.need(t)
			}
			eachProto(t, servedProtos(), func(t *testing.T, p proto) {
				id := g.origin.newCase()
				g.origin.answersAt(id, "/first", object(http.Header{"Cache-Control": {"private, max-age=600"}}, `{"step":"first"}`))
				last := object(http.Header{"Cache-Control": {public}, "Trailer": {"X-Declared-Sum, Cache-Control, X-Accel-Expires"}}, `{"step":"last"}`)
				if last.trailer = c.sent; c.route == "single" {
					last.header.Set("Trailer", "X-Declared-Sum")
				}
				g.origin.answersAt(id, "/last", last)
				r := g.do(t, p, request{Target: "/" + c.route, Header: withCase(id)})
				if r.Status != http.StatusOK || string(r.Body) != `{"step":"last"}` {
					t.Fatalf("%v, want the answer of the last step", r)
				}
				if !maps.EqualFunc(r.Trailer, c.want, slices.Equal) {
					t.Errorf("the trailer section %v, want %v", r.Trailer, c.want)
				}
				if got := r.Header.Get("Trailer"); !p.isH1() && !strings.EqualFold(got, "X-Declared-Sum") {
					t.Errorf("Trailer announces %q, want X-Declared-Sum", got)
				}
			})
		})
	}
}

// caseCachedPages checks that the Response Cache of the Route gives nobody the page of
// another user: it keeps none that rests on a private step, and one that rests on none.
func caseCachedPages(t *testing.T, g *gateway, route string) {
	// asks requests the page of the user, whom the first step names under cacheControl, and
	// returns how many steps the origin has answered for it.
	asks := func(t *testing.T, user, query, cacheControl string) (r *response, steps int) {
		t.Helper()
		id := g.origin.newCase()
		g.origin.answersAt(id, "/user", object(http.Header{"Cache-Control": {cacheControl}}, `{"name":"`+user+`"}`))
		g.origin.answersAt(id, "/pages/"+user, object(http.Header{"Cache-Control": {"public, max-age=60"}}, `{"page of":"`+user+`"}`))
		r = g.do(t, h1, request{Target: "/" + route + query, Header: withCase(id, [2]string{"Cookie", "user=" + user})})
		if r.Status != http.StatusOK {
			t.Fatalf("the user %s gets %v, want a page", user, r)
		}
		return r, len(g.origin.requests(id))
	}
	const private, public = "private, max-age=60", "public, max-age=60"
	own := func(t *testing.T, user string) {
		t.Helper()
		r, steps := asks(t, user, "", private)
		if !strings.Contains(string(r.Body), `{"page of":"`+user+`"}`) || steps != 2 {
			t.Errorf("the user %s gets %v after %d steps, want a page of their own after 2", user, r, steps)
		}
		if got := r.Header.Get("Cache-Status"); got != "ruralz;fwd=uri-miss" {
			t.Errorf("Cache-Status %q for the user %s, want a miss that is not stored", got, user)
		}
	}
	own(t, "ann")
	// By the time that the page of everybody comes from the cache, one of ann would too.
	ctx := guard(t, holdWait)
	for {
		if r, steps := asks(t, "everybody", "?of=everybody", public); steps == 0 {
			if !strings.Contains(string(r.Body), `{"page of":"everybody"}`) {
				t.Errorf("the cache gives %v, want the page of everybody", r)
			}
			break
		}
		select {
		case <-ctx.Done():
			t.Fatal("the cache never gives a page that rests on no private step")
		case <-time.After(topology.PollInterval):
		}
	}
	own(t, "bob")
	own(t, "ann")
}

// conditionsBundle renders a Bundle with compositions of two steps, each behind the path of
// its name:
//
//   - alone, a sequential one whose last step answers by itself, and short, whose last step
//     never runs;
//   - save, as alone, whose first step reads with GET what the last one changes;
//   - kept, as alone, with a cache Policy, and either, a conditional one with that Policy,
//     whose first step runs for a client and whose last one for a replay, which has none.
func conditionsBundle(o *origin) []byte {
	const (
		first = "{name: first, upstream: plain, path: /first}"
		last  = "{name: last, upstream: plain, path: /last}"
		kept  = "{name: cache}"
	)
	return []byte(string(smallBundle(&smallListener{http3: servesHTTP3()}, smallUpstream{name: "plain", address: o.addr(upH1)})) +
		document("Policy", "cache", `
  type: cache
  config: {}`) +
		compositionRoute("kept", "sequential", kept, first, last) +
		compositionRoute("either", "conditional", kept, `{name: first, upstream: plain, path: /first, when: 'source.ip != ""'}`, last) +
		compositionRoute("alone", "sequential", "", first, last) +
		compositionRoute("short", "sequential", "", first, "{name: last, upstream: plain, path: /last, when: 'false'}") +
		compositionRoute("save", "sequential", "", "{name: first, method: GET, upstream: plain, path: /first}", last))
}

// TestCompositionConditions checks which steps of a composition get the preconditions of a
// request and its Range, and which one the validators of a stored answer. Every Upstream goes
// by those that reach it, so one that gets them where they speak of another answer spoils the
// request, or keeps the wrong answer in the cache.
func TestCompositionConditions(t *testing.T) {
	t.Parallel()
	top := newTopology(t)
	o := startOrigin(t, top)
	g := startNode(t, top, o, conditionsBundle(o))
	t.Logf("rule: %s", stepsDoc)
	t.Run("of the client", func(t *testing.T) { caseClientConditions(t, g) })
	t.Run("of a stored answer", func(t *testing.T) { caseStoredConditions(t, g) })
}

// versioned is an answer of the origin with a JSON object and an entity tag, fresh for a
// minute and then stale for an hour, which goes by the preconditions and the Range of the
// request.
func versioned(tag, body string) given {
	a := object(http.Header{"Cache-Control": {"public, max-age=60, stale-while-revalidate=3600"}, "Etag": {tag}}, body)
	a.conditional = true
	return a
}

// cached is an answer that the Response Cache keeps for case id, at target.
type cached struct {
	g          *gateway
	id, target string
}

// ask asks for the answer with header, and says whether the cache had it and for how many
// seconds it is fresh.
func (c cached) ask(t *testing.T, header ...[2]string) (body string, ttl int, hit bool) {
	t.Helper()
	r := c.g.do(t, h1, request{Target: c.target, Header: withCase(c.id, header...)})
	if r.Status != http.StatusOK {
		t.Fatalf("%v, want 200", r)
	}
	n, hit := strings.CutPrefix(r.Header.Get("Cache-Status"), "ruralz;hit;ttl=")
	ttl, _ = strconv.Atoi(n)
	return string(r.Body), ttl, hit
}

// fresh asks until the cache has a fresh answer that is one of bodies, any without them,
// and returns it. The clock moves on by the time for which the Node may hold what it has
// read before.
func (c cached) fresh(t *testing.T, bodies ...string) string {
	t.Helper()
	ctx := guard(t, holdWait)
	for {
		if body, ttl, hit := c.ask(t); hit && ttl > 0 && (len(bodies) == 0 || slices.Contains(bodies, body)) {
			return body
		}
		if err := c.g.top.Advance(ctx, cache.HotHold); err != nil {
			t.Fatal(err)
		}
		select {
		case <-ctx.Done():
			t.Fatalf("the cache never has a fresh answer %s", bodies)
		case <-time.After(topology.PollInterval):
		}
	}
}

// replayed lets the answer get stale and has a client ask for it, so that the Node asks
// for it again by itself, and returns what the cache has then.
func (c cached) replayed(t *testing.T) string {
	t.Helper()
	if err := c.g.top.Advance(guard(t, exchangeGuard), time.Minute+time.Second); err != nil {
		t.Fatal(err)
	}
	if _, ttl, hit := c.ask(t); !hit || ttl >= 0 {
		t.Fatalf("the client gets no stale answer (hit: %v, ttl %d)", hit, ttl)
	}
	return c.fresh(t)
}

// caseStoredConditions checks the validators of an answer that the Response Cache asks for
// again: they go to the step that gave the answer, whose 304 keeps it, and to no other one,
// whose 304 would speak of another answer. Every step has its answer under the same tag, and
// for each round a new one, so a 304 for the wrong answer shows.
func caseStoredConditions(t *testing.T, g *gateway) {
	needsTestClock(t)
	const tag, noCache = `"v1"`, "no-cache"
	type round struct {
		// directive is the Cache-Control of the client, which has the Node ask at once.
		// Without one the answer gets stale, and a replay asks once the client has it.
		directive string
		// steps has the paths of the steps that run, each with the If-None-Match that it
		// gets, and body is the answer that the client has in the end.
		steps map[string]string
		body  string
	}
	for _, c := range []struct {
		name, route string
		rounds      []round
	}{
		{"the step that gave the answer", "kept", []round{
			{"", map[string]string{"/first": "", "/last": tag}, `{"last":1}`},
			{noCache, map[string]string{"/first": "", "/last": tag}, `{"last":1}`},
		}},
		{"another step", "either", []round{
			{"", map[string]string{"/last": ""}, `{"last":2}`},
			{"", map[string]string{"/last": tag}, `{"last":2}`},
			{noCache, map[string]string{"/first": ""}, `{"first":4}`},
		}},
	} {
		t.Run(c.name, func(t *testing.T) {
			id := g.origin.newCase()
			answer := cached{g: g, id: id, target: "/" + c.route}
			give := func(version int) {
				for _, step := range []string{"first", "last"} {
					g.origin.answersAt(id, "/"+step, versioned(tag, fmt.Sprintf("{%q:%d}", step, version)))
				}
			}
			give(1)
			answer.fresh(t)
			for i, r := range c.rounds {
				give(i + 2)
				seen := len(g.origin.requests(id))
				var body string
				if r.directive != "" {
					body, _, _ = answer.ask(t, [2]string{"Cache-Control", r.directive})
				} else {
					body = answer.replayed(t)
				}
				if body != r.body {
					t.Errorf("round %d: the client has %s, want %s", i+1, body, r.body)
				}
				got := map[string]string{}
				for _, s := range g.origin.requests(id)[seen:] {
					got[s.RequestURI] = s.Header.Get("If-None-Match")
				}
				if !maps.Equal(got, r.steps) {
					t.Errorf("round %d: the steps that ran, and the If-None-Match of each: %q, want %q", i+1, got, r.steps)
				}
			}
		})
	}
}

// caseClientConditions checks those of the client, on every client protocol: of a GET they
// go to the last step of a sequential composition and to no other one, and of a PUT to the
// step that changes something.
func caseClientConditions(t *testing.T, g *gateway) {
	const (
		first, last = `{"step":"first"}`, `{"step":"last"}`
		// Each step knows its own tag only.
		firstTag, lastTag = `"first"`, `"last"`
	)
	for _, c := range []struct {
		name, route, method, field, value string
		status                            int
		body                              string
		// steps has the paths of the steps that run, and whether they get the field.
		steps map[string]bool
	}{
		{"a GET for an answer that the client has", "alone", http.MethodGet, "If-None-Match", firstTag + ", " + lastTag, http.StatusNotModified, "", map[string]bool{"/first": false, "/last": true}},
		{"a GET for a part", "alone", http.MethodGet, "Range", "bytes=2-5", http.StatusPartialContent, "step", map[string]bool{"/first": false, "/last": true}},
		{"a GET whose last step does not run", "short", http.MethodGet, "If-None-Match", firstTag + ", " + lastTag, http.StatusOK, first, map[string]bool{"/first": false}},
		{"a PUT to what the client knows", "save", http.MethodPut, "If-Match", lastTag, http.StatusOK, last, map[string]bool{"/first": false, "/last": true}},
		{"a PUT to what has changed since", "save", http.MethodPut, "If-Match", firstTag, http.StatusPreconditionFailed, "", map[string]bool{"/first": false, "/last": true}},
	} {
		t.Run(c.name, func(t *testing.T) {
			eachProto(t, servedProtos(), func(t *testing.T, p proto) {
				id := g.origin.newCase()
				g.origin.answersAt(id, "/first", versioned(firstTag, first))
				g.origin.answersAt(id, "/last", versioned(lastTag, last))
				req := request{Method: c.method, Target: "/" + c.route, Header: withCase(id, [2]string{c.field, c.value})}
				if c.method == http.MethodPut {
					req.Body = []byte(`{}`)
				}
				if r := g.do(t, p, req); r.Status != c.status || string(r.Body) != c.body {
					t.Errorf("%v, want %d with the body %q", r, c.status, c.body)
				}
				got := map[string]bool{}
				for _, s := range g.origin.requests(id) {
					got[s.RequestURI] = s.Header.Get(c.field) == c.value
				}
				if !maps.Equal(got, c.steps) {
					t.Errorf("the steps that ran, and whether they got %s: %v, want %v", c.field, got, c.steps)
				}
			})
		})
	}
}
