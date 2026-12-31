// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

//go:build integration

package protocol

import (
	"bytes"
	"net/http"
	"net/url"
	"slices"
	"strings"
	"testing"

	"github.com/ravindu-rev/ruralz/internal/telemetry/catalog"
	"github.com/ravindu-rev/ruralz/internal/testkit/promtext"
)

// mirroredTo returns the lines of a Route with one mirror.
func mirroredTo(upstream string) string { return "  mirrors: [{upstream: " + upstream + "}]\n" }

// wantMirrored waits until the origin has seen so many requests of case id, and checks
// that the last two are the same one: that of the service over upH1, which it returns, and
// that of the mirror over upH2.
func (n *operationNode) wantMirrored(t *testing.T, id string, all int) seen {
	t.Helper()
	got, err := n.origin.waitRequests(guard(t, exchangeGuard), id, all)
	if err != nil {
		t.Fatal(err)
	}
	first, mirror := got[all-2], got[all-1]
	if first.Upstream == upH2 {
		first, mirror = mirror, first
	}
	if len(got) != all || first.Upstream != upH1 || mirror.Upstream != upH2 {
		t.Fatalf("the origin saw %+v, want one request of the service over %v and one of the mirror over %v at the end", got, upH1, upH2)
	}
	if mirror.Method != first.Method || mirror.RequestURI != first.RequestURI || !bytes.Equal(mirror.Body, first.Body) {
		t.Errorf("the mirror got %s %s with %s, want %s %s with %s", mirror.Method, mirror.RequestURI, mirror.Body, first.Method, first.RequestURI, first.Body)
	}
	for _, name := range []string{"Content-Type", "Accept", "Via", "X-Forwarded-For", "Traceparent"} {
		if !slices.Equal(mirror.Header[name], first.Header[name]) {
			t.Errorf("the mirror got %s: %q, want the %q of the service", name, mirror.Header[name], first.Header[name])
		}
	}
	return first
}

// caseMirroredOperations checks the mirror of a Route to a graphql Upstream on each client
// protocol: it gets a query, a mutation and a fixed operation as the service gets them,
// behind the Policies of the Route, and the client has the answer of the service.
func caseMirroredOperations(t *testing.T, n *operationNode) {
	const target = "/mirrored/" + bGraphQL
	json := [][2]string{{"Content-Type", jsonType}}
	eachProto(t, protos(), func(t *testing.T, p proto) {
		for _, c := range []struct {
			name, runs string
			r          request
		}{
			{"a query", "query{me}", request{Method: http.MethodPost, Target: target, Header: json, Body: []byte(operationBody("{ me }"))}},
			{"a query in a GET", "query{me}", request{Method: http.MethodGet, Target: target + "?query=" + url.QueryEscape("{ me }")}},
			{"a mutation", "mutation{pay}", request{Method: http.MethodPost, Target: target, Header: json, Body: []byte(operationBody("mutation { pay }"))}},
		} {
			t.Log(c.name)
			id := n.origin.newCase()
			c.r.Header = withCase(id, c.r.Header...)
			r := n.do(t, p, c.r)
			wantResult(t, r, operationSeen{Query: c.runs})
			if got := r.Header.Get(originHeader); got != upH1.String() {
				t.Errorf("the client has the answer of %q, want that of the service over %v", got, upH1)
			}
			if s := n.wantMirrored(t, id, 2); s.Method != c.r.Method || !strings.HasSuffix(s.RequestURI, "tenant=acme") {
				t.Errorf("the service got %s %s, want a %s with what the Policy wrote", s.Method, s.RequestURI, c.r.Method)
			}
		}
		id := n.origin.newCase()
		if r := n.do(t, p, request{Target: "/mirrored-product/7", Header: withCase(id)}); r.Status != http.StatusOK || string(r.Body) != `{"id":"7","name":"Tea"}` {
			t.Errorf("a fixed operation: response %v, want the product", r)
		}
		n.wantMirrored(t, id, 2)
	})
}

// caseMirroredSession checks the mirror of a Route on which clients have sessions and event
// streams, for each way to its service: the mirror gets each query and each mutation of a
// session as the service gets it, also while a subscription goes on, and never a
// subscription.
func caseMirroredSession(t *testing.T, n *broadcast) {
	const topic = "tea"
	for _, w := range []way{{over: upH1}, {events: true, over: upH1}} {
		t.Run(w.String(), func(t *testing.T) {
			copies, target := 0, "/mirrored/"+w.String()+"/"+bGraphQL
			eachProto(t, h1Protos(), func(t *testing.T, p proto) {
				g := n.meet(t, p, modernProtocol, target, nil)
				g.begins("s", asksNews(newsText, topic))
				news := g.services.take(w)
				news.gives(newsOf("one"))
				g.gets("s", newsOf("one"))
				all := 1
				for _, document := range []string{"query{me}", "mutation{pay}"} {
					g.begins("a", operationBody(document))
					g.gets("a", operationSeen{Query: document}.result())
					g.completes("a")
					all += 2
					if s := n.wantMirrored(t, g.id, all); s.Method != http.MethodPost || string(s.Body) != operationBody(document) {
						t.Errorf("the service got a %s of %s, want a POST of %s", s.Method, s.Body, document)
					}
					copies++
				}
				news.completes()
				g.completes("s")
				g.leaves()
			})
			eachProto(t, protos(), func(t *testing.T, p proto) {
				c := n.follow(t, p, posted(target, asksNews(newsText, topic)))
				news := c.services.take(w)
				c.opens()
				news.gives(newsOf("one"))
				c.gets(newsOf("one"))
				news.completes()
				c.completes(1)
				n.origin.only(t, c.id)
			})
			// Each copy counts once, that of a subscription would too.
			route := promtext.L("route", "mirrored-"+w.String())
			m := n.waitMetric(guard(t, exchangeGuard), t, catalog.UpstreamMirrorsTotal, promtext.L("route", "mirrored-"+w.String(), "result", "sent"), float64(copies))
			if got := m.Sum(catalog.UpstreamMirrorsTotal, route); got != float64(copies) {
				t.Errorf("%s is %v for the Route, want the %d queries and mutations", catalog.UpstreamMirrorsTotal, got, copies)
			}
		})
	}
}
