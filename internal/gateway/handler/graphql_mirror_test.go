// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package handler

import (
	"maps"
	"net/http"
	"net/url"
	"slices"
	"testing"

	"github.com/ravindu-rev/ruralz/pkg/config/v1alpha1"
)

// The mirrors of Routes to graphql Upstreams as a Node serves them
// (docs/architecture/09-traffic-management-and-resilience.md "Mirroring").

// mirrorHost is the authority of the mirror's Endpoint.
const mirrorHost = "shadow.example:4000"

// shadowed returns a Node with the Routes graphql and rest to the Upstream shop, which has a
// Policy and the spec lines extra. The mirror of both answers with a result of its own.
func shadowed(t *testing.T, extra string) *served {
	t.Helper()
	var n *served
	n = newServed(t, nil, func(s sent) reply {
		switch {
		case s.host == mirrorHost:
			return jsonReply(`{"data":{"me":{"id":"2"}}}`)
		case s.header.Get("Upgrade") != "":
			return n.ups.opens(s)
		default:
			return answered(s)
		}
	}, func(o *kitOptions) { o.start, o.mirrors = beyondDeadlines(), true })
	const mirrors = "  mirrors:\n    - upstream: shadow\n"
	n.apply(nil, edge(""), graphUpstream("shop", extra+attached("tenant")), graphUpstream("shadow", ""),
		graphRoute("graphql", mirrors), fixedRoute(byID(), "", mirrors),
		policy("tenant", v1alpha1.PolicyTypeTransformRequest, `{"set":[{"target":"query","name":"tenant","valueExpression":"\"acme\""}]}`, ""))
	return n
}

// apart waits for the end of the copies on their way and returns what shop got since the
// last call, and what the mirror got.
func (n *served) apart() (attempts, copies []sent) {
	n.t.Helper()
	for _, rt := range n.active.Routes {
		for _, m := range rt.Mirrors {
			// An attempt has its place among the copies before it is sent.
			waitUntil(n.t, "the end of the copies", func() bool { return m.InFlight.Load() == 0 })
		}
	}
	for _, s := range n.ups.take() {
		if s.host == mirrorHost {
			copies = append(copies, s)
		} else {
			attempts = append(attempts, s)
		}
	}
	return attempts, copies
}

// wantCopied checks that shop got one request with this method, URI and body, and the
// mirror the same one.
func (n *served) wantCopied(method, uri, body string) {
	n.t.Helper()
	attempts, copies := n.apart()
	if len(attempts) != 1 || len(copies) != 1 {
		n.t.Fatalf("shop got %d requests and the mirror %d, want one each: %+v, %+v", len(attempts), len(copies), attempts, copies)
	}
	a, c := attempts[0], copies[0]
	if a.method != method || a.uri != uri || a.body != body {
		n.t.Errorf("shop got %s %s %s, want %s %s %s", a.method, a.uri, a.body, method, uri, body)
	}
	if c.method != a.method || c.uri != a.uri || c.body != a.body || c.length != a.length || !maps.EqualFunc(c.header, a.header, slices.Equal[[]string]) {
		n.t.Errorf("the mirror got\n%+v, want what shop got\n%+v", c, a)
	}
}

// wantUncopied checks that shop got one request, and the mirror none.
func (n *served) wantUncopied() {
	n.t.Helper()
	if attempts, copies := n.apart(); len(attempts) != 1 || len(copies) != 0 {
		n.t.Errorf("shop got %d requests and the mirror %+v, want one and none", len(attempts), copies)
	}
}

// TestGraphQLMirrors: the mirror of a Route to graphql Upstreams gets the request of a
// query, of a mutation and of a fixed operation as the attempt sends it, after the Policies
// of its Upstream, a GET as a GET. The client has the answer of the Upstream. An operation
// that the Node refuses goes to neither.
func TestGraphQLMirrors(t *testing.T) {
	const query, mutation, rest = "query{me{id}}", "mutation{pay}", "/products/7"
	n := shadowed(t, "")
	defer n.resting()()
	inQuery := "query=" + url.QueryEscape(query)
	for _, tt := range []struct {
		name              string
		r                 *http.Request
		answer            string
		method, uri, body string
	}{
		{"a query", n.request("POST", "/graphql?debug=1", operation("{ me { id } }", ""), "Content-Type", "application/json", "X-Client", "web"), mine, "POST", "/graphql?tenant=acme", operation(query, "")},
		{"a query in a GET", n.request("GET", "/graphql?"+inQuery, "", "X-Client", "web"), mine, "GET", "/graphql?" + inQuery + "&tenant=acme", ""},
		{"a mutation", n.request("POST", "/graphql", operation(mutation, ""), "Content-Type", "application/json"), mine, "POST", "/graphql?tenant=acme", operation(mutation, "")},
		{"a fixed operation", n.request("GET", rest, ""), `{"me":{"id":"1"}}`, "POST", "/graphql?tenant=acme", productRequest(`{"id":"7"}`)},
	} {
		if res := n.do(tt.r); res.Code != http.StatusOK || res.Body.String() != tt.answer {
			t.Errorf("%s is answered with %d %s, want 200 %s", tt.name, res.Code, res.Body, tt.answer)
		}
		n.wantCopied(tt.method, tt.uri, tt.body)
	}
	n.wantRefused(n.ask("/graphql", operation("{me{", "")), http.StatusBadRequest, "RZ-RT-033")
}

// TestGraphQLMirrorsOfSubscriptions: no mirror gets a subscription over Server-Sent Events,
// whichever way it goes to its service.
func TestGraphQLMirrorsOfSubscriptions(t *testing.T) {
	for transport, lines := range transports() {
		t.Run(transport, func(t *testing.T) {
			n := shadowed(t, lines)
			defer n.resting()()
			n.streaming()
			c := n.follow("/graphql", watch)
			p := n.provider()
			c.began()
			n.wantUncopied()
			p.gives(news)
			if got := c.next(); got != eventOf(news) {
				t.Errorf("the client got %q, want the event", got)
			}
			p.completes()
			n.wantEvents(c, 1, eventOf(news)+lastEvent)
		})
	}
}

// TestSessionMirrors: the mirror gets each query and each mutation of a session, which is a
// request of its own, also while others run, and neither the session nor a subscription.
func TestSessionMirrors(t *testing.T) {
	for transport, lines := range transports() {
		t.Run(transport, func(t *testing.T) {
			n := shadowed(t, lines)
			defer n.resting()()
			n.streaming()
			g := n.meet("X-Client", "web")
			if attempts, copies := n.apart(); len(attempts)+len(copies) != 0 {
				t.Errorf("the session went to shop as %+v and to the mirror as %+v", attempts, copies)
			}
			g.tells(begins("w", watch))
			p := n.provider()
			p.gives(news)
			g.hears(gets("w", news))
			n.wantUncopied()
			for _, document := range []string{me, "mutation{pay}"} {
				g.tells(begins("a", document))
				g.hears(gets("a", mine), ended("a"))
				n.wantCopied("POST", "/graphql?tenant=acme", operation(document, ""))
			}
			p.completes()
			g.hears(ended("w"))
			g.leaves()
			g.wantRecord(1000, "")
		})
	}
}
