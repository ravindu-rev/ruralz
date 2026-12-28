// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package handler

import (
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"testing"
	"time"

	gql "github.com/ravindu-rev/ruralz/internal/graphql"
	"github.com/ravindu-rev/ruralz/internal/telemetry/emit"
	"github.com/ravindu-rev/ruralz/internal/testkit/mockgraph"
	"github.com/ravindu-rev/ruralz/pkg/config/v1alpha1"
)

// The Response Cache on Routes with a supergraph
// (docs/architecture/07-multi-protocol.md "Results").

// kept returns the target of a GET on the Route library that names document by its
// hash too: a request that the Response Cache is for.
func kept(document string) string {
	return "/library?query=" + url.QueryEscape(document) + "&extensions=" + url.QueryEscape(strings.TrimPrefix(persisted(document), `"extensions":`))
}

// serveKept has the Node serve b with the Policies of these names on the Route library,
// and a cache Policy beside them. It returns the revalidations of the Route.
func (l *library) serveKept(b bundle, policies ...string) *revalidations {
	l.t.Helper()
	b.route += attached(append(policies, "keep")...)
	b.docs = append(b.docs, policy("keep", v1alpha1.PolicyTypeCache, `{}`, ""))
	return revalidationsOf(l.serve(b).Routes[0])
}

// TestCachedFederation covers which results the Response Cache keeps: that of a GET
// that names its document by a hash, when all subgraphs that it is made of let it, for
// the media type that the client asked for. One with errors is of its moment.
func TestCachedFederation(t *testing.T) {
	const document, result = `{ book(isbn: "1") { title rating } }`, `{"data":{"book":{"title":"Notes","rating":4.5}}}`
	const miss, hit, bypass = "miss", "hit", "bypass"
	l := newLibrary(t, nil)
	l.serveKept(bundle{supergraph: version2})
	say := func(books, loans string) {
		l.instead[mockgraph.Books], l.instead[mockgraph.Loans] = l.saying(books), l.saying(loans)
	}
	say("max-age=60", "max-age=90")
	for _, tt := range []struct {
		name   string
		target string
		accept string
		// cache is the result that the access record has, and asked are the subgraphs
		// that get a request.
		cache, asked string
	}{
		{"the first request", kept(document), "", miss, "books loans"},
		{"the same once more", kept(document), "", hit, ""},
		{"another media type", kept(document), gql.MediaTypeResult, miss, "books loans"},
		{"that once more", kept(document), gql.MediaTypeResult, hit, ""},
		{"the first once more", kept(document), "", hit, ""},
		{"a GET without a hash", "/library?query=" + url.QueryEscape(document), "", bypass, "books loans"},
	} {
		fields := []string(nil)
		media := gql.MediaTypeJSON
		if tt.accept != "" {
			fields, media = []string{"Accept", tt.accept}, tt.accept
		}
		res := l.do(l.request(http.MethodGet, tt.target, "", fields...))
		if res.Code != http.StatusOK || res.Body.String() != result || res.Header().Get("Content-Type") != media {
			t.Fatalf("%s: answered %d %s of %s, want 200 %s of %s", tt.name, res.Code, res.Body, res.Header().Get("Content-Type"), result, media)
		}
		if cache, asked := l.last().Cache, l.asked(); cache != tt.cache || asked != tt.asked {
			t.Errorf("%s: the cache result is %q and %q were asked, want %q and %q", tt.name, cache, asked, tt.cache, tt.asked)
		}
		if tt.cache == miss {
			waitUntil(t, "the store", func() bool {
				return l.do(l.request(http.MethodGet, tt.target, "", append(fields, "Cache-Control", "only-if-cached")...)).Code == http.StatusOK
			})
			// Past the second in which the Response Cache stores one answer to a URI.
			l.clk.Advance(2 * time.Second)
		}
	}

	// Each of these asks the subgraphs again, whatever they answered before.
	for _, tt := range []struct {
		name, document, books, loans string
		down                         bool
	}{
		{name: "a subgraph that forbids it", document: `{ book(isbn: "2") { title rating } }`, books: "max-age=60", loans: "no-store"},
		{name: "a subgraph that says nothing", document: `{ book(isbn: "2") { title rating isbn } }`, books: "max-age=60"},
		{name: "a subgraph whose answer is for one client", document: `{ book(isbn: "2") { rating title } }`, books: "max-age=60", loans: "private, max-age=60"},
		{name: "a result with errors", document: `{ book(isbn: "2") { isbn title rating } }`, books: "max-age=60", down: true},
	} {
		say(tt.books, tt.loans)
		if tt.down {
			l.instead[mockgraph.Loans] = func(sent) reply { return reply{status: http.StatusServiceUnavailable} }
		}
		for range 2 {
			if res := l.get(kept(tt.document)); res.Code != http.StatusOK || strings.Contains(res.Header().Get("Cache-Status"), "stored") {
				t.Errorf("%s: answered %d with Cache-Status %q", tt.name, res.Code, res.Header().Get("Cache-Status"))
			}
			if got := l.asked(); got != "books loans" {
				t.Errorf("%s: asked %q, want both", tt.name, got)
			}
		}
	}
	l.wantIdle()
}

// TestCachedFederationOfAClient covers the result for a client with credentials, of
// which each subgraph says for its own answer alone whether others may have it: only
// when all do, a second client gets what the first one was given. Whether a request has
// credentials is told by the request as it came.
func TestCachedFederationOfAClient(t *testing.T) {
	const document = `{ me { name loans { id } } }`
	const ada, grace = `{"data":{"me":{"name":"Ada","loans":[{"id":"l2"}]}}}`, `{"data":{"me":{"name":"Grace","loans":[{"id":"l1"}]}}}`
	for _, tt := range []struct {
		name string
		// people and loans are what the subgraphs say in Cache-Control, want what the
		// result says, and shared is set where the second client gets that of the first.
		people, loans, want string
		shared              bool
		// moved has a Policy of the Route take the token out of Authorization.
		moved bool
	}{
		{name: "one of two lets others have it", people: "max-age=60", loans: "max-age=300, s-maxage=300", want: "private, max-age=60, s-maxage=60"},
		{name: "the other one does", people: "s-maxage=300", loans: "max-age=60", want: "private, max-age=0, s-maxage=60"},
		{name: "none does", people: "max-age=60", loans: "max-age=60", want: "private, max-age=60"},
		{name: "one of two, with the token moved", people: "max-age=60", loans: "s-maxage=300", want: "private, max-age=0, s-maxage=60", moved: true},
		{name: "both do", people: "public, max-age=60", loans: "s-maxage=300", want: "max-age=0, s-maxage=60", shared: true},
		{name: "both do, with the token moved", people: "public, max-age=60", loans: "public, max-age=300", want: "public, max-age=60", shared: true, moved: true},
	} {
		t.Run(tt.name, func(t *testing.T) {
			l := newLibrary(t, nil)
			var policies []string
			if tt.moved {
				policies = []string{"move"}
			}
			l.serveKept(bundle{supergraph: version2, docs: []string{policy("move", v1alpha1.PolicyTypeTransformRequest,
				`{"set":[{"target":"header","name":"X-Token","valueExpression":"request.headers[\"authorization\"]"}],"remove":[{"target":"header","name":"authorization"}]}`, "")}}, policies...)
			l.instead[mockgraph.Loans] = l.saying(tt.loans)
			l.instead[mockgraph.People] = func(s sent) reply {
				if token := s.header.Get("X-Token"); token != "" {
					s.header.Set("Authorization", token)
				} else if tt.moved {
					t.Errorf("people got no token: %v", s.header)
				}
				return l.saying(tt.people)(s)
			}
			ask := func(token string) result {
				return l.do(l.request(http.MethodGet, kept(document), "", "Authorization", "Bearer "+token))
			}
			first := ask("p1")
			if got := first.Header().Get("Cache-Control"); first.Body.String() != ada || got != tt.want {
				t.Fatalf("the first client got %s under Cache-Control %q, want %s under %q", first.Body, got, ada, tt.want)
			}
			l.ups.take()
			want := grace
			if tt.shared {
				want = ada
				waitUntil(t, "the store", func() bool {
					return l.do(l.request(http.MethodGet, kept(document), "", "Authorization", "Bearer p1", "Cache-Control", "only-if-cached")).Code == http.StatusOK
				})
			} else if status := first.Header().Get("Cache-Status"); strings.Contains(status, "stored") {
				t.Errorf("Cache-Status = %q, want the result not stored", status)
			}
			if second := ask("p2"); second.Body.String() != want {
				t.Errorf("the second client got %s, want %s", second.Body, want)
			}
			if asked := l.asked(); (asked == "") != tt.shared {
				t.Errorf("the second client had %q asked", asked)
			}
			l.wantIdle()
		})
	}
}

// TestCachedFederationRechecked covers the refresh of a stored result: the Node runs the
// operation once more, held to the rules and to the supergraph of that day. Where these
// refuse it no subgraph is asked, and the stale result stays until it is too old.
func TestCachedFederationRechecked(t *testing.T) {
	const document = `{ search(text: "n") { ... on Book { title } } }`
	answers := func(i int) string { return `{"data":{"search":[{"title":"` + strconv.Itoa(i) + `"}]}}` }
	for _, tt := range []struct {
		name string
		// before and after are the configs of the validation.graphql Policy, "" for a
		// Route without one, and then is the later supergraph.
		before, after, then string
		// down is set for a subgraph that fails by then.
		down   bool
		result int
	}{
		{name: "no Policy", then: version2, result: emit.RevalidationRefreshed},
		{name: "a limit that the operation keeps", before: `{maxComplexity: 11}`, after: `{maxComplexity: 11}`, then: version2, result: emit.RevalidationRefreshed},
		{name: "a limit that is lower now", before: `{maxComplexity: 11}`, after: `{maxComplexity: 10}`, then: version2, result: emit.RevalidationKept},
		{name: "a supergraph without the field", then: version1, result: emit.RevalidationKept},
		{name: "a subgraph that fails", then: version2, down: true, result: emit.RevalidationEnded},
	} {
		t.Run(tt.name, func(t *testing.T) {
			l := newLibrary(t, nil)
			requests := 0
			l.instead[mockgraph.Books] = func(sent) reply {
				requests++
				r := jsonReply(`{"data":{"search":[{"__typename":"Book","title":"` + strconv.Itoa(requests) + `"}]}}`)
				r.header.Set("Cache-Control", fresh)
				return r
			}
			serve := func(version, config string) *revalidations {
				if config == "" {
					return l.serveKept(bundle{supergraph: version})
				}
				return l.serveKept(bundle{supergraph: version, docs: []string{operationRules("rules", config, "")}}, "rules")
			}
			serve(version2, tt.before)
			target := kept(document)
			if res := l.get(target); res.Code != http.StatusOK || res.Body.String() != answers(1) {
				t.Fatalf("answered %d %s, want 200 %s", res.Code, res.Body, answers(1))
			}
			first := l.one()
			l.stored(target)

			jobs := serve(tt.then, tt.after)
			if tt.down {
				l.instead[mockgraph.Books] = func(sent) reply { return reply{status: http.StatusServiceUnavailable} }
			}
			l.staleHit(target, answers(1))
			jobs.one(t, tt.result)
			l.clk.Advance(2 * time.Second)
			if tt.result == emit.RevalidationKept {
				if got := l.asked(); got != "" {
					t.Errorf("asked %q, which the rules forbid", got)
				}
				if res := l.get(target); res.Code != http.StatusOK || res.Body.String() != answers(1) {
					t.Errorf("answered %d %s, want the stale %s", res.Code, res.Body, answers(1))
				}
				return
			}
			if again := l.one(); again.method != first.method || again.uri != first.uri || again.body != first.body {
				t.Errorf("refreshed with %s %s %s, want %s %s %s", again.method, again.uri, again.body, first.method, first.uri, first.body)
			}
			if tt.result == emit.RevalidationRefreshed {
				if res := l.get(target); res.Code != http.StatusOK || res.Body.String() != answers(2) || l.asked() != "" {
					t.Errorf("answered %d %s after the refresh, want %s from the cache", res.Code, res.Body, answers(2))
				}
			}
			waitUntil(t, "the end of the refresh", func() bool { return l.units.InUse() == 0 })
			l.wantIdle()
		})
	}
}
