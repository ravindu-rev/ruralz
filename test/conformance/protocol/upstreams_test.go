// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

//go:build integration

package protocol

import (
	"net/http"
	"testing"
	"time"
)

// versionsDoc is the document of the HTTP version of an Upstream's
// connections.
const versionsDoc = "docs/architecture/07-multi-protocol.md#upstream-http-versions"

// TestUpstreamVersions checks that httpVersion alone decides the HTTP version
// between the Node and an Upstream (docs/architecture/07-multi-protocol.md
// "Upstream HTTP versions"): what each value gives, that an Endpoint which
// speaks another version fails the attempt instead of a fallback, what a
// server silent over UDP costs, and that a Hot Reload between the versions
// drops no request.
func TestUpstreamVersions(t *testing.T) {
	t.Parallel()
	node.NeedServed(t, http3Item())
	for _, c := range []struct {
		rule string
		run  func(t *testing.T)
	}{
		{"the version each httpVersion gives", caseVersions},
		{"no fallback to another version", caseNoFallback},
		{"a server silent over UDP", caseSilentUDP},
		{"Hot Reload between the versions", caseReloadVersions},
	} {
		t.Run(c.rule, func(t *testing.T) {
			t.Logf("rule: %s, %s", versionsDoc, c.rule)
			c.run(t)
		})
	}
}

// wantVersion checks the protocol and the ALPN result of s, a request the
// origin saw.
func wantVersion(t testing.TB, s seen, proto, alpn string) {
	t.Helper()
	if s.Proto != proto || s.ALPN != alpn {
		t.Errorf("the request came over %s with ALPN %q, want %s with %q", s.Proto, s.ALPN, proto, alpn)
	}
}

// caseVersions checks the table of the section: under auto HTTP/1.1 in
// cleartext and, over TLS, HTTP/2 when ALPN agrees on it, else HTTP/1.1;
// HTTP/2 without TLS under h2c, though the server speaks HTTP/1.1 too; and
// HTTP/3 under http3, though it serves the others over TCP.
func caseVersions(t *testing.T) {
	g := startGateway(t, bundleOptions{})
	for u, want := range map[upstream]struct{ proto, alpn string }{
		upH1:    {"HTTP/1.1", ""},
		upH1TLS: {"HTTP/1.1", "http/1.1"},
		upH2:    {"HTTP/2.0", "h2"},
		upH2C:   {"HTTP/2.0", ""},
		upH3:    {"HTTP/3.0", "h3"},
	} {
		t.Run(u.String(), func(t *testing.T) {
			id := g.origin.newCase()
			wantOK(t, g.do(t, h1, request{Target: u.path(bOK), Header: withCase(id)}))
			wantVersion(t, g.origin.only(t, id), want.proto, want.alpn)
		})
	}
}

// caseNoFallback checks an Endpoint that speaks another version: under h2c a
// server of HTTP/1.1 alone resets the attempt, 502 RZ-UP-004, and under http3
// one without UDP fails the connection, 502 RZ-UP-001. Neither gets the
// request over a version it does speak.
func caseNoFallback(t *testing.T) {
	top := newTopology(t)
	o := startOrigin(t, top)
	g := startNode(t, top, o, smallBundle(nil,
		smallUpstream{name: "h2c", address: o.addr(upH1), httpVersion: "h2c"},
		smallUpstream{name: "http3", address: o.addr(upH2), httpVersion: "http3", tls: true},
	))
	for name, code := range map[string]string{"h2c": "RZ-UP-004", "http3": "RZ-UP-001"} {
		t.Run(name, func(t *testing.T) {
			id := o.newCase()
			var r *response
			// Should the closed port not answer, the connectTimeout ends the
			// attempt.
			_ = advancing(guard(t, exchangeGuard), top, func() error {
				r = g.do(t, h1, request{Target: "/up/" + name + "/" + bOK, Header: withCase(id)})
				return nil
			})
			wantProblem(t, r, http.StatusBadGateway, code)
			if n := len(o.requests(id)); n != 0 {
				t.Errorf("the origin saw %d requests, want none", n)
			}
		})
	}
}

// caseSilentUDP checks an http3 Upstream whose datagrams nobody answers, as
// behind a firewall that drops UDP: the attempt ends with the connectTimeout
// on the Node's clock, 502 RZ-UP-001, error kind connect, not with the Route
// timeout.
func caseSilentUDP(t *testing.T) {
	top := newTopology(t)
	ln, pc := listenBoth(t)
	defer func() { _, _ = ln.Close(), pc.Close() }()
	g := startNode(t, top, startOrigin(t, top), smallBundle(nil,
		smallUpstream{name: "silent", address: pc.LocalAddr().String(), httpVersion: "http3", tls: true},
	))
	began := top.Now()
	var r *response
	_ = advancing(guard(t, exchangeGuard), top, func() error {
		r = g.do(t, h1, request{Target: "/up/silent/" + bOK})
		return nil
	})
	wantProblem(t, r, http.StatusBadGateway, "RZ-UP-001")
	if took := top.Now().Sub(began); took < smallConnectTimeout {
		t.Errorf("the attempt ended after %v, before the connectTimeout of %v", took, smallConnectTimeout)
	}
	// What arrived is the start of a QUIC handshake, whose datagrams a client
	// pads to 1,200 bytes (RFC 9000 section 14.1).
	_ = pc.SetReadDeadline(time.Now().Add(exchangeGuard))
	if n, _, err := pc.ReadFrom(make([]byte, 64<<10)); err != nil || n < 1200 {
		t.Errorf("the server got a datagram of %d bytes (%v), want a QUIC Initial of 1,200 or more", n, err)
	}
}

// caseReloadVersions moves an Upstream in cleartext between auto and h2c, and
// one over TLS between auto and http3, and back: each new request takes the
// version of the active Bundle, and one under way at the reload completes on
// the connection it has.
func caseReloadVersions(t *testing.T) {
	top := newTopology(t)
	o := startOrigin(t, top)
	type version struct{ httpVersion, proto, alpn string }
	bundle := func(step map[string]version) []byte {
		return smallBundle(nil,
			smallUpstream{name: "plain", address: o.addr(upH2C), httpVersion: step["plain"].httpVersion},
			smallUpstream{name: "secure", address: o.addr(upH3), httpVersion: step["secure"].httpVersion, tls: true},
		)
	}
	steps := []map[string]version{
		{"plain": {"auto", "HTTP/1.1", ""}, "secure": {"auto", "HTTP/2.0", "h2"}},
		{"plain": {"h2c", "HTTP/2.0", ""}, "secure": {"http3", "HTTP/3.0", "h3"}},
		{"plain": {"auto", "HTTP/1.1", ""}, "secure": {"auto", "HTTP/2.0", "h2"}},
	}
	g := startNode(t, top, o, bundle(steps[0]))
	// held are the requests of the step before, which answer after the reload.
	type held struct {
		id string
		c  *h1Conn
	}
	ctx := guard(t, holdWait)
	var under []held
	for i, step := range steps {
		if i > 0 {
			g.reload(t, bundle(step))
		}
		for _, h := range under {
			o.releaseCase(h.id)
			if r := h.c.read(ctx, http.MethodGet); r.Status != http.StatusOK || string(r.Body) != "released" {
				t.Errorf("step %d: the request under way at the reload got %v, want its answer", i, r)
			}
		}
		under = under[:0]
		for name, want := range step {
			id := o.newCase()
			wantOK(t, g.do(t, h1, request{Target: "/up/" + name + "/" + bOK, Header: withCase(id)}))
			wantVersion(t, o.only(t, id), want.proto, want.alpn)
			h := held{id: o.newCase(), c: g.dialH1(t, h1)}
			t.Cleanup(h.c.close)
			h.c.write(request{Target: "/up/" + name + "/" + bHold, Header: withCase(h.id)}.h1Bytes(g.addr(h1)))
			if err := o.waitHeld(ctx, h.id, 1); err != nil {
				t.Fatal(err)
			}
			under = append(under, h)
		}
	}
	for _, h := range under {
		o.releaseCase(h.id)
		wantOK(t, h.c.read(ctx, http.MethodGet))
	}
}
