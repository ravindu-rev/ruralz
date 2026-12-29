// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package handler

import (
	"net/http"
	"slices"
	"testing"

	"github.com/ravindu-rev/ruralz/internal/telemetry/emit"
	"github.com/ravindu-rev/ruralz/internal/testkit/wspeer"
	"github.com/ravindu-rev/ruralz/pkg/config/v1alpha1"
)

// Tests for docs/architecture/07-multi-protocol.md "Pages of other origins", with the
// Filters of the release.

const (
	// homePage is the origin of a page of the Node that a test asks, and shopPage and
	// evilPage those of pages of other sites.
	homePage, shopPage, evilPage = "http://example.com", "https://shop.example", "https://evil.example"
	// sharedChat is the spec of a websocket Upstream whose sessions share their
	// connection to each Endpoint, before its Endpoints.
	sharedChat = "  protocol: websocket\n  websocket:\n    mode: multiplex\n  endpoints:\n"
)

// ruled is a Policy of a test: its name and its document.
type ruled struct{ name, doc string }

// corsRule returns a cors Policy with the spec lines extra.
func corsRule(config, extra string) ruled {
	return ruled{"origins", policy("origins", v1alpha1.PolicyTypeCORS, config, extra)}
}

// fieldRule returns a headers Policy.
func fieldRule(name, config string) ruled {
	return ruled{name, policy(name, v1alpha1.PolicyTypeHeaders, config, "")}
}

// host is a Route whose sessions the Node answers itself.
type host struct {
	name string
	// target and offers are those of a handshake.
	target, offers string
	// protocol and upstream are those in the record of a handshake that was refused.
	protocol, upstream string
	// serve goes through the session of g.
	serve func(n *served, g *guest)
}

// hosts are the Routes of welcoming, one for each Server that answers a handshake
// itself: one for sessions of GraphQL operations, and one for sessions that share their
// connection to the Upstream.
func hosts() []host {
	return []host{
		{name: "a session of operations", target: "/graphql?room=7", offers: modern, protocol: protoLabel(emit.ProtoGraphQL), serve: func(_ *served, g *guest) {
			g.tells(sayInit)
			g.hears(sayAck)
			g.leaves()
		}},
		{name: "a session on a shared connection", target: "/chat?room=7", protocol: protoLabel(emit.ProtoHTTP1), upstream: "chat", serve: func(n *served, g *guest) {
			n.t.Helper()
			s := n.socket()
			u := wspeer.Mux{Peer: s.Peer}
			open := u.WantOpen()
			if h := s.asked.header; open.Path != "/chat?room=7" || open.Route != "chat" || len(h["Origin"]) != 0 || len(h["Cookie"]) != 0 {
				n.t.Errorf("the Upstream got the session %+v on a connection with %v, want the target alone of the client's handshake", open, h)
			}
			g.Send(inText, "hello")
			u.WantText(open.Session, "hello")
			g.leaves()
			u.WantClosed(open.Session, 1000, "")
			s.Leave()
		}},
	}
}

// welcoming returns a Node with the Routes of hosts and with /direct, whose sessions have
// connections of their own to the Upstream, on which the Policies rules run in this order,
// behind one that adds a field to every response. gateway has the spec lines of its
// Gateway.
func welcoming(t *testing.T, gateway string, rules ...ruled) *served {
	t.Helper()
	served := fieldRule("served", `{response: {add: [{name: X-Served, value: once}]}}`)
	var names, docs []string
	for _, r := range append(slices.Clone(rules), served) {
		names, docs = append(names, r.name), append(docs, r.doc)
	}
	return talks{edge: gateway, route: attached(names...), docs: append(docs,
		resource("Upstream", "chat", sharedChat+"    - address: \"chat.example:9000\"\n"),
		resource("Route", "chat", "  match:\n    path:\n      exact: /chat\n  upstreams:\n    - name: chat\n"+attached(names...)),
		resource("Upstream", "direct", "  protocol: websocket\n  endpoints:\n    - address: \"direct.example:9000\"\n"),
		resource("Route", "direct", "  match:\n    path:\n      exact: /direct\n  upstreams:\n    - name: direct\n"+attached(names...)),
	)}.open(t)
}

// refusedPage checks that the handshake of g was refused as that of a page which may not
// have the session, without a word to an Upstream. Where the cors Policy of the Route
// refuses the page there was not even a leg, so the record names no Upstream.
func (h host) refusedPage(n *served, g *guest) {
	n.t.Helper()
	<-g.over
	wantProblem(n.t, result{ResponseRecorder: g.w.ResponseRecorder}, http.StatusForbidden, "RZ-RT-008")
	if got := g.w.Header()["X-Served"]; !slices.Equal(got, []string{"once"}) {
		n.t.Errorf("the refusal has X-Served %q, want what the response Phases left, once", got)
	}
	if got := n.ups.take(); len(got) != 0 {
		n.t.Errorf("an Upstream got %+v", got)
	}
	rec := n.last()
	if rec.Protocol != h.protocol || rec.Status != http.StatusForbidden || rec.Code != "RZ-RT-008" || rec.Messages || rec.Upstream != h.upstream || rec.Endpoint != "" || rec.Attempts != 0 {
		n.t.Errorf("record = %+v, want a request of %s that ended with 403 RZ-RT-008 and without an attempt", rec, h.protocol)
	}
}

// admitted checks that the session of g begins, with a 101 on which the response Phases
// ran once, and goes through it.
func (h host) admitted(n *served, g *guest) {
	n.t.Helper()
	h.serve(n, g)
	if got := g.w.Header()["X-Served"]; g.w.Code != http.StatusSwitchingProtocols || !slices.Equal(got, []string{"once"}) {
		n.t.Errorf("the handshake is answered with %d and X-Served %q, want a 101 that the response Phases ran on once", g.w.Code, got)
	}
	n.ups.take()
}

// TestPagesOfOtherOrigins covers which page may open a session that the Node itself
// answers: one of the origin that the client sent the handshake to, and one of another
// origin where a browser would let it read the answer to that same request, whichever
// Policy says so. Everybody else is refused before anything is done for the session, by
// the cors Policy of the Route where there is one, and a client that is no page needs no
// permission.
func TestPagesOfOtherOrigins(t *testing.T) {
	const cookie, session = "Cookie", "session=1"
	const byName = `{allowOrigins: ["https://shop.example"], allowMethods: [GET]}`
	const withCookies = `{allowOrigins: ["https://shop.example"], allowMethods: [GET], allowCredentials: true}`
	const everyPage = `{allowOrigins: ["*"], allowMethods: [GET]}`
	const embedded = "  when: \"'x-embedded' in request.headers\"\n"
	for _, tt := range []struct {
		name   string
		rules  []ruled
		fields []string
		// refused says that the page gets no session, and ruled that the cors Policy is
		// who refuses it.
		refused, ruled bool
	}{
		{name: "no page"},
		{name: "a page of the origin", fields: []string{"Origin", homePage, cookie, session}},
		{name: "a page of the origin, with its port", fields: []string{"Origin", homePage + ":80"}},
		{name: "a page of the origin over https", fields: []string{"Origin", "https://example.com"}, refused: true},
		{name: "another page", fields: []string{"Origin", shopPage}, refused: true},
		{name: "a page without an origin", fields: []string{"Origin", "null"}, refused: true},
		{name: "allowed by name", rules: []ruled{corsRule(byName, "")}, fields: []string{"Origin", shopPage}},
		{name: "no page, where one is allowed", rules: []ruled{corsRule(byName, "")}},
		{name: "a page of the origin, where another one is allowed", rules: []ruled{corsRule(byName, "")}, fields: []string{"Origin", homePage, cookie, session}},
		{name: "another one is allowed", rules: []ruled{corsRule(byName, "")}, fields: []string{"Origin", evilPage}, refused: true, ruled: true},
		{name: "the page and another one", rules: []ruled{corsRule(everyPage, "")}, fields: []string{"Origin", shopPage, "Origin", evilPage}, refused: true, ruled: true},
		{
			name: "allowed by a headers Policy, not by the cors Policy", fields: []string{"Origin", evilPage}, refused: true, ruled: true,
			rules: []ruled{corsRule(byName, ""), fieldRule("open", `{response: {set: [{name: Access-Control-Allow-Origin, value: "https://evil.example"}]}}`)},
		},
		{name: "allowed for another method", rules: []ruled{corsRule(`{allowOrigins: ["https://shop.example"], allowMethods: [POST]}`, "")}, fields: []string{"Origin", shopPage}, refused: true, ruled: true},
		{name: "every page", rules: []ruled{corsRule(everyPage, "")}, fields: []string{"Origin", shopPage}},
		{name: "every page, with a cookie", rules: []ruled{corsRule(everyPage, "")}, fields: []string{"Origin", shopPage, cookie, session}, refused: true, ruled: true},
		{name: "every page, with a user", rules: []ruled{corsRule(everyPage, "")}, fields: []string{"Origin", shopPage, "Authorization", "Basic YTpi"}, refused: true, ruled: true},
		{
			name: "every page, with a cookie that a Policy takes off", fields: []string{"Origin", shopPage, cookie, session}, refused: true, ruled: true,
			rules: []ruled{corsRule(everyPage, ""), fieldRule("bare", `{request: {remove: [Cookie]}}`)},
		},
		{name: "by name, with a cookie", rules: []ruled{corsRule(byName, "")}, fields: []string{"Origin", shopPage, cookie, session}, refused: true, ruled: true},
		{
			name: "by name, credentials by a headers Policy, with a cookie", fields: []string{"Origin", shopPage, cookie, session}, refused: true, ruled: true,
			rules: []ruled{corsRule(byName, ""), fieldRule("open", `{response: {set: [{name: Access-Control-Allow-Credentials, value: "true"}]}}`)},
		},
		{name: "by name with credentials, with a cookie", rules: []ruled{corsRule(withCookies, "")}, fields: []string{"Origin", shopPage, cookie, session}},
		{name: "null by name", rules: []ruled{corsRule(`{allowOrigins: ["null"], allowMethods: [GET]}`, "")}, fields: []string{"Origin", "null"}},
		{name: "a cors Policy for others", rules: []ruled{corsRule(byName, embedded)}, fields: []string{"Origin", shopPage}, refused: true},
		{name: "a cors Policy for this one", rules: []ruled{corsRule(byName, embedded)}, fields: []string{"Origin", shopPage, "X-Embedded", "1"}},
		{
			name: "allowed by a headers Policy", fields: []string{"Origin", shopPage},
			rules: []ruled{fieldRule("open", `{response: {set: [{name: Access-Control-Allow-Origin, valueExpression: "request.headers['origin']"}]}}`)},
		},
		{
			name: "by a headers Policy, with a cookie", fields: []string{"Origin", shopPage, cookie, session}, refused: true,
			rules: []ruled{fieldRule("open", `{response: {set: [{name: Access-Control-Allow-Origin, value: "https://shop.example"}]}}`)},
		},
		{
			name: "by a headers Policy with credentials, with a cookie", fields: []string{"Origin", shopPage, cookie, session},
			rules: []ruled{fieldRule("open", `{response: {set: [{name: Access-Control-Allow-Origin, value: "https://shop.example"}, {name: Access-Control-Allow-Credentials, value: "true"}]}}`)},
		},
	} {
		for _, h := range hosts() {
			t.Run(h.name+"/"+tt.name, func(t *testing.T) {
				n := welcoming(t, "", tt.rules...)
				timers := n.clk.Pending()
				g := n.join(h.target, h.offers, tt.fields...)
				if tt.refused {
					if tt.ruled {
						h.upstream = ""
					}
					h.refusedPage(n, g)
				} else {
					h.admitted(n, g)
				}
				waitUntil(t, "the end of everything about the session", func() bool {
					return n.units.InUse() == 0 && n.units.LongLived() == 0 && pins(n.active) == 0 && n.budget.Used() == 0 && n.clk.Pending() == timers
				})
			})
		}
	}
}

// TestPageBehindAProxy checks that the origin of a page is held against the scheme and
// the host that the client used, which a trusted proxy in front of the Node reports: the
// one that ends TLS there is reached over https, and the Node over http. Nobody else's
// word counts.
func TestPageBehindAProxy(t *testing.T) {
	outside := []string{"X-Forwarded-For", "203.0.113.9", "X-Forwarded-Proto", "https", "X-Forwarded-Host", "shop.example"}
	for _, tt := range []struct {
		name, trusted, origin string
		refused               bool
	}{
		{name: "the page of the site", trusted: "192.0.2.0/24", origin: shopPage},
		{name: "another page", trusted: "192.0.2.0/24", origin: evilPage, refused: true},
		{name: "a page of the host that the proxy asked for", trusted: "192.0.2.0/24", origin: homePage, refused: true},
		{name: "a proxy that nobody trusts", trusted: "198.51.100.0/24", origin: shopPage, refused: true},
	} {
		for _, h := range hosts() {
			t.Run(h.name+"/"+tt.name, func(t *testing.T) {
				n := welcoming(t, "  trustedProxies: [\""+tt.trusted+"\"]\n")
				g := n.join(h.target, h.offers, append(outside, "Origin", tt.origin)...)
				if tt.refused {
					h.refusedPage(n, g)
				} else {
					h.admitted(n, g)
				}
			})
		}
	}
}

// TestPagesOnADirectRoute covers which page may open a session whose handshake an
// Upstream answers. The cors Policy of the Route refuses the pages that it refuses where
// the Node answers it: that of an origin that it does not allow, one where it does not
// allow GET, and one with credentials where it does not allow these. It does so before
// anybody asks for a credential or an Upstream. Every other handshake goes on with its
// Origin to the Upstream, which judges the page by whatever it likes, and alone where no
// Policy runs.
func TestPagesOnADirectRoute(t *testing.T) {
	const byName = `{allowOrigins: ["https://shop.example"], allowMethods: [GET]}`
	const withCookies = `{allowOrigins: ["https://shop.example"], allowMethods: [GET], allowCredentials: true}`
	const everyPage = `{allowOrigins: ["*"], allowMethods: [GET]}`
	const proxy = "  trustedProxies: [\"192.0.2.0/24\"]\n"
	keys := ruled{"keys", policy("keys", v1alpha1.PolicyTypeAuthAPIKey, `{header: x-api-key}`, "")}
	outside := []string{"X-Forwarded-For", "203.0.113.9", "X-Forwarded-Proto", "https", "X-Forwarded-Host", "www.example"}
	for _, tt := range []struct {
		name, gateway string
		rules         []ruled
		fields        []string
		// status and code are those of a refusal. Without a code the client has a
		// session, and allowed is the origin that its 101 allows.
		status        int
		code, allowed string
	}{
		{name: "no Policy", fields: []string{"Origin", evilPage, "Cookie", "session=1"}},
		{name: "a Policy for others", rules: []ruled{corsRule(byName, "  when: \"'x-embedded' in request.headers\"\n")}, fields: []string{"Origin", evilPage, "Cookie", "session=1"}},
		{name: "no page", rules: []ruled{corsRule(byName, "")}, fields: []string{"Cookie", "session=1"}},
		{name: "allowed by name", rules: []ruled{corsRule(byName, "")}, fields: []string{"Origin", shopPage}, allowed: shopPage},
		{name: "allowed by name with credentials, with a cookie", rules: []ruled{corsRule(withCookies, "")}, fields: []string{"Origin", shopPage, "Cookie", "session=1"}, allowed: shopPage},
		{name: "every page", rules: []ruled{corsRule(everyPage, "")}, fields: []string{"Origin", evilPage}, allowed: "*"},
		{name: "a page of the origin, with a cookie", rules: []ruled{corsRule(byName, "")}, fields: []string{"Origin", homePage, "Cookie", "session=1"}},
		{name: "a page of the site behind a proxy", gateway: proxy, rules: []ruled{corsRule(byName, "")}, fields: append([]string{"Origin", "https://www.example"}, outside...)},
		{name: "allowed, without a credential", rules: []ruled{corsRule(byName, ""), keys}, fields: []string{"Origin", shopPage}, status: http.StatusUnauthorized, code: "RZ-AUTH-001"},

		{name: "another page", rules: []ruled{corsRule(byName, "")}, fields: []string{"Origin", evilPage}, status: http.StatusForbidden, code: "RZ-RT-008"},
		{name: "another page, without a credential", rules: []ruled{corsRule(byName, ""), keys}, fields: []string{"Origin", evilPage}, status: http.StatusForbidden, code: "RZ-RT-008"},
		{name: "allowed by name, with a cookie", rules: []ruled{corsRule(byName, "")}, fields: []string{"Origin", shopPage, "Cookie", "session=1"}, status: http.StatusForbidden, code: "RZ-RT-008"},
		{name: "allowed by name, with a user", rules: []ruled{corsRule(byName, "")}, fields: []string{"Origin", shopPage, "Authorization", "Basic YTpi"}, status: http.StatusForbidden, code: "RZ-RT-008"},
		{
			name: "allowed by name, with a cookie that a Policy takes off", fields: []string{"Origin", shopPage, "Cookie", "session=1"}, status: http.StatusForbidden, code: "RZ-RT-008",
			rules: []ruled{corsRule(byName, ""), fieldRule("bare", `{request: {remove: [Cookie]}}`)},
		},
		{name: "allowed for another method", rules: []ruled{corsRule(`{allowOrigins: ["https://shop.example"], allowMethods: [POST]}`, "")}, fields: []string{"Origin", shopPage}, status: http.StatusForbidden, code: "RZ-RT-008"},
		{name: "every page, with a cookie", rules: []ruled{corsRule(everyPage, "")}, fields: []string{"Origin", evilPage, "Cookie", "session=1"}, status: http.StatusForbidden, code: "RZ-RT-008"},
		{name: "a page without an origin", rules: []ruled{corsRule(byName, "")}, fields: []string{"Origin", "null"}, status: http.StatusForbidden, code: "RZ-RT-008"},
		{name: "the page and another one", rules: []ruled{corsRule(byName, "")}, fields: []string{"Origin", shopPage, "Origin", evilPage}, status: http.StatusForbidden, code: "RZ-RT-008"},
		{name: "a page of the origin over https", rules: []ruled{corsRule(byName, "")}, fields: []string{"Origin", "https://example.com"}, status: http.StatusForbidden, code: "RZ-RT-008"},
		{name: "another page behind a proxy", gateway: proxy, rules: []ruled{corsRule(byName, "")}, fields: append([]string{"Origin", evilPage}, outside...), status: http.StatusForbidden, code: "RZ-RT-008"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			n := welcoming(t, tt.gateway, tt.rules...)
			defer n.resting()()
			g := n.join("/direct?room=7", "", tt.fields...)
			if tt.code == "" {
				s := n.socket()
				if want := n.request(http.MethodGet, "/direct", "", tt.fields...).Header["Origin"]; !slices.Equal(s.asked.header["Origin"], want) {
					t.Errorf("the Upstream got the Origin %q, want %q of the client", s.asked.header["Origin"], want)
				}
				g.Send(inText, "hello")
				s.Want(inText, "hello")
				g.Bye(1000, "")
				s.WantGoodbye(1000, "")
				g.ends(1000, "")
				if got := g.w.Header().Get("Access-Control-Allow-Origin"); g.w.Code != http.StatusSwitchingProtocols || got != tt.allowed {
					t.Errorf("the handshake is answered with %d for the page %q, want a 101 for %q", g.w.Code, got, tt.allowed)
				}
				n.ups.take()
				return
			}
			<-g.over
			wantProblem(t, result{ResponseRecorder: g.w.ResponseRecorder}, tt.status, tt.code)
			if got := g.w.Header()["X-Served"]; !slices.Equal(got, []string{"once"}) {
				t.Errorf("the refusal has X-Served %q, want what the response Phases left, once", got)
			}
			if got := n.ups.take(); len(got) != 0 {
				t.Errorf("an Upstream got %+v", got)
			}
			if rec := n.last(); rec.Protocol != protoLabel(emit.ProtoHTTP1) || rec.Status != tt.status || rec.Code != tt.code || rec.Messages || rec.Upstream != "" || rec.Attempts != 0 {
				t.Errorf("record = %+v, want a request that ended with %d %s and without a leg", rec, tt.status, tt.code)
			}
		})
	}
}

// TestPageOnAMixedRoute checks a Route whose sessions share a connection at one Upstream
// and have one of their own at another, for a page of another origin that a Policy
// allows. Where the first Upstream has no room for a connection, the leg goes on to the
// second one, whose answer is its own and passes the response Phases like any other.
// A page that may not have the session gets it from neither, whether the cors Policy
// refuses it or there is none that allows it.
func TestPageOnAMixedRoute(t *testing.T) {
	for _, tt := range []struct {
		name, page string
		policies   []string
		// refused says that the page gets no session, whose record then names upstream.
		refused  bool
		upstream string
	}{
		{name: "allowed", page: shopPage, policies: []string{"origins", "served"}},
		{name: "refused by the Policy", page: evilPage, policies: []string{"origins", "served"}, refused: true},
		{name: "no Policy", page: shopPage, policies: []string{"served"}, refused: true, upstream: "many"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			n := talks{docs: []string{
				resource("Upstream", "many", sharedChat+"    - address: \"many-1.example:9000\"\n    - address: \"many-2.example:9000\"\n  circuitBreaker:\n    maxConnections: 1\n    maxPendingRequests: 0\n"),
				resource("Upstream", "one", "  protocol: websocket\n  endpoints:\n    - address: \"one.example:9000\"\n"),
				resource("Route", "chat", "  match:\n    path:\n      exact: /chat\n  upstreams:\n    - name: many\n      weight: 1\n    - name: one\n      weight: 0\n"+attached(tt.policies...)),
				corsRule(`{allowOrigins: ["https://shop.example"], allowMethods: [GET]}`, "").doc,
				fieldRule("served", `{response: {add: [{name: X-Served, value: once}]}}`).doc,
			}}.open(t)
			first := n.join("/chat", "")
			u := wspeer.Mux{Peer: n.socket().Peer}
			id := u.WantOpen().Session
			n.ups.take()

			g := n.join("/chat", "", "Origin", tt.page)
			if tt.refused {
				host{protocol: protoLabel(emit.ProtoHTTP1), upstream: tt.upstream}.refusedPage(n, g)
			} else {
				s := n.socket()
				if s.asked.host != "one.example:9000" || !slices.Equal(s.asked.header["Origin"], []string{tt.page}) {
					t.Errorf("the session of the page went to %s with the Origin %q, want one with the page", s.asked.host, s.asked.header["Origin"])
				}
				g.Send(inText, "hello")
				s.Want(inText, "hello")
				g.Bye(1000, "")
				s.WantGoodbye(1000, "")
				g.ends(1000, "")
				if got := g.w.Header()["X-Served"]; !slices.Equal(got, []string{"once"}) || g.w.Header().Get("Access-Control-Allow-Origin") != tt.page {
					t.Errorf("the 101 of the Upstream has %v, want what the response Phases give it", g.w.Header())
				}
				if rec := n.last(); rec.Upstream != "one" || rec.Attempts != 1 || rec.Status != 1000 {
					t.Errorf("record = %+v, want a session with the second Upstream", rec)
				}
			}
			works(first.Peer, u, id)
			first.Bye(1000, "")
			first.ends(1000, "")
			u.WantClosed(id, 1000, "")
			u.Leave()
		})
	}
}
