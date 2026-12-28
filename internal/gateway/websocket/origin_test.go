// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package websocket

import (
	"crypto/tls"
	"crypto/x509"
	"maps"
	"net"
	"net/http"
	"net/netip"
	"slices"
	"strings"
	"testing"

	"github.com/ravindu-rev/ruralz/internal/errcode"
	"github.com/ravindu-rev/ruralz/internal/filter"
	"github.com/ravindu-rev/ruralz/internal/filter/filtertest"
	"github.com/ravindu-rev/ruralz/internal/gateway/snapshot"
)

// TestForeign covers which handshakes come from a page of another origin than the one
// that the client sent them to: scheme, host and port, of which a default port says
// nothing, and all of it as a trusted proxy got it from the client.
func TestForeign(t *testing.T) {
	outside := http.Header{"X-Forwarded-Proto": {"https"}, "X-Forwarded-Host": {"shop.example"}}
	for _, tt := range []struct {
		name string
		// at is what the Node got the handshake for, and origin the lines of its
		// Origin field.
		at     string
		origin []string
		// proxy has the forwarding fields, which came from a trusted peer or not.
		proxy   http.Header
		trusted bool
		want    bool
	}{
		{name: "no Origin", at: "https://shop.example"},
		{name: "the same over http", at: "http://shop.example", origin: []string{"http://shop.example"}},
		{name: "the same over https", at: "https://shop.example", origin: []string{"https://shop.example"}},
		{name: "the default port of http in Host", at: "http://shop.example:80", origin: []string{"http://shop.example"}},
		{name: "the default port of https in Host", at: "https://shop.example:443", origin: []string{"https://shop.example"}},
		{name: "the default port in Origin", at: "https://shop.example", origin: []string{"https://shop.example:443"}},
		{name: "the same port", at: "https://shop.example:8443", origin: []string{"https://shop.example:8443"}},
		{name: "in capitals", at: "https://Shop.Example", origin: []string{"HTTPS://shop.example"}},
		{name: "an address", at: "http://[2001:db8::1]:8080", origin: []string{"http://[2001:db8::1]:8080"}},
		{name: "http for https", at: "https://shop.example", origin: []string{"http://shop.example"}, want: true},
		{name: "https for http", at: "http://shop.example", origin: []string{"https://shop.example"}, want: true},
		{name: "https for http on the port of https", at: "http://shop.example:443", origin: []string{"https://shop.example"}, want: true},
		{name: "another host", at: "https://shop.example", origin: []string{"https://evil.example"}, want: true},
		{name: "a host below it", at: "https://shop.example", origin: []string{"https://blog.shop.example"}, want: true},
		{name: "the host above it", at: "https://api.shop.example", origin: []string{"https://shop.example"}, want: true},
		{name: "a host that begins like it", at: "https://shop.example", origin: []string{"https://shop.example.evil.example"}, want: true},
		{name: "a user before another host", at: "https://shop.example", origin: []string{"https://shop.example@evil.example"}, want: true},
		{name: "another port", at: "https://shop.example", origin: []string{"https://shop.example:8443"}, want: true},
		{name: "the default port of the other scheme", at: "https://shop.example", origin: []string{"https://shop.example:80"}, want: true},
		{name: "a path behind it", at: "https://shop.example", origin: []string{"https://shop.example/"}, want: true},
		{name: "the page of an extension", at: "https://shop.example", origin: []string{"chrome-extension://shop.example"}, want: true},
		{name: "null", at: "https://shop.example", origin: []string{"null"}, want: true},
		{name: "an empty Origin", at: "https://shop.example", origin: []string{""}, want: true},
		{name: "two lines", at: "https://shop.example", origin: []string{"https://shop.example", "https://evil.example"}, want: true},
		{name: "the same on two lines", at: "https://shop.example", origin: []string{"https://shop.example", "https://shop.example"}, want: true},
		{name: "two on one line", at: "https://shop.example", origin: []string{"https://shop.example https://evil.example"}, want: true},

		{name: "behind a trusted proxy that ends TLS", at: "http://10.0.0.7:8080", origin: []string{"https://shop.example"}, proxy: outside, trusted: true},
		{
			name: "behind one that says so in Forwarded", at: "http://10.0.0.7:8080", origin: []string{"https://shop.example"}, trusted: true,
			proxy: http.Header{"Forwarded": {"for=203.0.113.9;proto=https;host=shop.example"}},
		},
		{name: "another page behind it", at: "http://10.0.0.7:8080", origin: []string{"https://evil.example"}, proxy: outside, trusted: true, want: true},
		{name: "the address of the Node behind it", at: "http://10.0.0.7:8080", origin: []string{"http://10.0.0.7:8080"}, proxy: outside, trusted: true, want: true},
		{name: "the word of a peer that is not trusted", at: "http://10.0.0.7:8080", origin: []string{"https://shop.example"}, proxy: outside, want: true},
	} {
		r := opening(t)
		scheme, host, _ := strings.Cut(tt.at, "://")
		r.Host = host
		if maps.Copy(r.Header, tt.proxy); tt.origin != nil {
			r.Header[fieldOrigin] = tt.origin
		}
		c := &call{exchange: &filtertest.Exchange{SchemeV: scheme, SourceV: filter.Source{IP: netip.MustParseAddr("203.0.113.9"), PeerTrusted: tt.trusted}}}
		if got := foreign(c, r); got != tt.want {
			t.Errorf("%s: a page of %q at %s is one of another origin: %t, want %t", tt.name, tt.origin, tt.at, got, tt.want)
		}
	}
}

// TestReadable covers which pages may read an answer, as the CORS check of the Fetch
// standard has it: the origin by its name, or any for a request without credentials;
// and with a cookie, an Authorization field or a client certificate only where the
// answer allows those too.
func TestReadable(t *testing.T) {
	const page = "https://app.example"
	from := func(fields ...string) http.Header {
		h := http.Header{fieldOrigin: {page}}
		for field := range slices.Chunk(fields, 2) {
			h.Add(field[0], field[1])
		}
		return h
	}
	allow := func(origin string, credentials ...string) http.Header {
		h := http.Header{fieldAllowOrigin: {origin}}
		if len(credentials) > 0 {
			h[fieldAllowCredentials] = credentials
		}
		return h
	}
	cookie, authorization := from("Cookie", "session=1"), from("Authorization", "Basic YTpi")
	for _, tt := range []struct {
		name string
		// asks has the fields of the handshake, which came on a connection with a
		// client certificate where certificate is set, and answer those of the 101.
		asks        http.Header
		certificate bool
		answer      http.Header
		want        bool
	}{
		{name: "no field", asks: from(), answer: http.Header{}},
		{name: "its name", asks: from(), answer: allow(page), want: true},
		{name: "another name", asks: from(), answer: allow("https://www.example")},
		{name: "its name in capitals", asks: from(), answer: allow("https://App.example")},
		{name: "its name with a port", asks: from(), answer: allow(page + ":443")},
		{name: "every page", asks: from(), answer: allow("*"), want: true},
		{name: "a list", asks: from(), answer: allow(page + ", https://www.example")},
		{name: "two lines", asks: from(), answer: http.Header{fieldAllowOrigin: {page, page}}},
		{name: "credentials without an origin", asks: cookie, answer: http.Header{fieldAllowCredentials: {"true"}}},

		{name: "a cookie, every page", asks: cookie, answer: allow("*")},
		{name: "a cookie, every page with credentials", asks: cookie, answer: allow("*", "true")},
		{name: "a cookie, its name", asks: cookie, answer: allow(page)},
		{name: "a cookie, its name with credentials", asks: cookie, answer: allow(page, "true"), want: true},
		{name: "a cookie, another name with credentials", asks: cookie, answer: allow("https://www.example", "true")},
		{name: "a cookie, credentials in capitals", asks: cookie, answer: allow(page, "TRUE")},
		{name: "a cookie, no credentials", asks: cookie, answer: allow(page, "false")},
		{name: "a cookie, credentials twice", asks: cookie, answer: allow(page, "true", "true")},
		{name: "a user, every page", asks: authorization, answer: allow("*")},
		{name: "a user, its name", asks: authorization, answer: allow(page)},
		{name: "a user, its name with credentials", asks: authorization, answer: allow(page, "true"), want: true},
		{name: "a certificate, every page", asks: from(), certificate: true, answer: allow("*")},
		{name: "a certificate, its name", asks: from(), certificate: true, answer: allow(page)},
		{name: "a certificate, its name with credentials", asks: from(), certificate: true, answer: allow(page, "true"), want: true},

		{name: "null", asks: http.Header{fieldOrigin: {"null"}}, answer: http.Header{}},
		{name: "null by its name", asks: http.Header{fieldOrigin: {"null"}}, answer: allow("null"), want: true},
		{name: "null, every page", asks: http.Header{fieldOrigin: {"null"}}, answer: allow("*"), want: true},
		{name: "null with a cookie, every page", asks: http.Header{fieldOrigin: {"null"}, "Cookie": {"session=1"}}, answer: allow("*")},
		{name: "two origins, every page", asks: http.Header{fieldOrigin: {page, page}}, answer: allow("*")},
		{name: "an empty origin, every page", asks: http.Header{fieldOrigin: {""}}, answer: allow("*")},
		{name: "an empty origin by its name", asks: http.Header{fieldOrigin: {""}}, answer: allow("")},
	} {
		x := &filtertest.Exchange{TLSV: &filter.ConnTLS{State: &tls.ConnectionState{}}}
		if tt.certificate {
			x.TLSV.State.PeerCertificates = []*x509.Certificate{{}}
		}
		r := opening(t)
		maps.Copy(r.Header, tt.asks)
		if got := readable(&call{exchange: x}, r, tt.answer); got != tt.want {
			t.Errorf("%s: the page may read the answer: %t, want %t", tt.name, got, tt.want)
		}
	}
}

// pageOf has a session asked for by a page of origin.
func pageOf(origin string) func(*visit) {
	return func(v *visit) { v.r.Header[fieldOrigin] = []string{origin} }
}

// answers has the response Phases leave a in the place of a 101.
func answers(a snapshot.Reply) func(*visit) { return func(v *visit) { v.answer = &a } }

// TestPageOfAnotherOrigin checks the handshake of a page of another origin, for a
// session that shares its connection to the Upstream: where the 101 as the response
// Phases leave it lets the page read it, the session begins with it, and otherwise the
// client is refused before anything is done for it, no dial and no place on a
// connection.
func TestPageOfAnotherOrigin(t *testing.T) {
	const page = "https://app.example"
	allowed := snapshot.Reply{Status: http.StatusSwitchingProtocols, Header: http.Header{fieldAllowOrigin: {page}}}
	for _, tt := range []struct {
		name string
		mods []func(*visit)
		// code is what the client is refused with; answered says that it got an
		// answer at all.
		code     string
		answered bool
	}{
		{name: "nothing allows it", code: codeOrigin, answered: true},
		{name: "another page is allowed", mods: []func(*visit){answers(snapshot.Reply{
			Status: http.StatusSwitchingProtocols, Header: http.Header{fieldAllowOrigin: {"https://www.example"}},
		})}, code: codeOrigin, answered: true},
		{name: "it is allowed without credentials", mods: []func(*visit){answers(allowed), func(v *visit) {
			v.r.Header["Cookie"] = []string{"session=1"}
		}}, code: codeOrigin, answered: true},
		{name: "a Policy answers", mods: []func(*visit){answers(snapshot.Reply{Status: http.StatusBadGateway, Generated: true})}, answered: true},
		{name: "a Policy takes the 101 back", mods: []func(*visit){answers(snapshot.Reply{Status: http.StatusOK})}, answered: true},
		{name: "nobody waits any more", mods: []func(*visit){func(v *visit) { v.gone = true }}},
	} {
		t.Run(tt.name, func(t *testing.T) {
			l := newLobby(t)
			refused := func(sessions int64) {
				t.Helper()
				g := l.arrive(append(tt.mods, pageOf(page))...)
				await(t, g.done, "answer to the client")
				if code, _ := errcode.CodeOf(g.failed); code != tt.code || g.answered != tt.answered || g.w.status != 0 || g.status != 0 {
					t.Errorf("the client got an answer (%t) for %v, want one (%t) with %q", g.answered, g.failed, tt.answered, tt.code)
				}
				if len(g.asked) != 1 || g.asked[0].Upstream != "chat" || g.asked[0].Endpoint != "10.0.0.1:80" || !g.asked[0].Live {
					t.Errorf("the response Phases ran on %+v, want the 101 of the place alone", g.asked)
				}
				if n, bytes := l.ep.sessions.Load(), l.budget.Used(); n != sessions || bytes != sessions*32*kib {
					t.Errorf("%d sessions are counted with %d KiB, want %d", n, bytes/kib, sessions)
				}
			}
			refused(0)
			if n := l.dials.Load(); n != 0 || l.wire.peak() != 0 {
				t.Errorf("%d connections were opened with %d bytes, want none", n, l.wire.peak())
			}
			u, other := l.first()
			refused(1)
			u.wantWorks(other)
		})
	}

	t.Run("it is allowed", func(t *testing.T) {
		l := newLobby(t)
		u, g := l.first(answers(allowed), pageOf(page))
		u.wantWorks(g)
		if got := g.w.header[fieldAllowOrigin]; len(got) != 1 || got[0] != page {
			t.Errorf("the 101 has %q in %s, want the page", got, fieldAllowOrigin)
		}
		again := l.enter(u, answers(allowed), pageOf(page))
		u.wantWorks(again)
		if n := l.dials.Load(); n != 1 {
			t.Errorf("%d connections were opened, want one", n)
		}
		again.leave(u)
		g.leave(u)
	})

	t.Run("a page of the origin", func(t *testing.T) {
		l := newLobby(t)
		u, g := l.first(pageOf("http://node.example"), func(v *visit) { v.x.SchemeV = "http" })
		u.wantWorks(g)
		g.leave(u)
		if len(g.asked) != 1 {
			t.Errorf("the response Phases ran %d times, want once", len(g.asked))
		}
	})
}

// TestUpstreamJudgesPages checks a session in direct mode for the page of another
// origin: the Upstream has seen where it is from and has let it in, so the Node does.
func TestUpstreamJudgesPages(t *testing.T) {
	l := newLobby(t)
	near, far := net.Pipe()
	direct := newPeer(t, far, false)
	l.server = l.e.NewServer(Config{Route: "chat-route", MaxMessage: l.o.maxChunk, Upstreams: map[string]Settings{"plain": pipeSettings()}, Forward: &legs{
		res: &snapshot.UpstreamResponse{Status: http.StatusSwitchingProtocols, Header: http.Header{}, Body: &pipeSwitch{Conn: near}, Upstream: "plain"},
	}})
	g := l.arrive(func(v *visit) { v.bare = true }, pageOf("https://evil.example"))
	g.Send(fin|text, "hello")
	direct.Want(fin|text, "hello")
	g.bye(CodeNormal, "")
	direct.wantGoodbye(Close{Code: CodeNormal})
	g.wantGoodbye(Close{Code: CodeNormal})
	g.wantOver(CodeNormal, "")
}
