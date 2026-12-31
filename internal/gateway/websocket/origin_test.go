// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package websocket

import (
	"net"
	"net/http"
	"testing"

	"github.com/ravindu-rev/ruralz/internal/errcode"
	"github.com/ravindu-rev/ruralz/internal/filter"
	"github.com/ravindu-rev/ruralz/internal/filter/filtertest"
	"github.com/ravindu-rev/ruralz/internal/gateway/snapshot"
)

// TestReadable covers which pages may read an answer, as the CORS check of the Fetch
// standard has it: the origin by its name, or any for a request without credentials;
// and with some only where the answer allows those too.
func TestReadable(t *testing.T) {
	const page = "https://app.example"
	allow := func(origin string, credentials ...string) http.Header {
		h := http.Header{fieldAllowOrigin: {origin}}
		if len(credentials) > 0 {
			h[fieldAllowCredentials] = credentials
		}
		return h
	}
	for _, tt := range []struct {
		name string
		// from has the lines of Origin in the handshake, that of page when nil, and
		// credentials says that it has those of a user. answer has the fields of the 101.
		from        []string
		credentials bool
		answer      http.Header
		want        bool
	}{
		{name: "no field", answer: http.Header{}},
		{name: "its name", answer: allow(page), want: true},
		{name: "another name", answer: allow("https://www.example")},
		{name: "its name in capitals", answer: allow("https://App.example")},
		{name: "its name with a port", answer: allow(page + ":443")},
		{name: "every page", answer: allow("*"), want: true},
		{name: "a list", answer: allow(page + ", https://www.example")},
		{name: "two lines", answer: http.Header{fieldAllowOrigin: {page, page}}},

		{name: "credentials, no field", credentials: true, answer: http.Header{}},
		{name: "credentials without an origin", credentials: true, answer: http.Header{fieldAllowCredentials: {"true"}}},
		{name: "credentials, every page", credentials: true, answer: allow("*")},
		{name: "credentials, every page with credentials", credentials: true, answer: allow("*", "true")},
		{name: "credentials, its name", credentials: true, answer: allow(page)},
		{name: "credentials, its name with credentials", credentials: true, answer: allow(page, "true"), want: true},
		{name: "credentials, another name with credentials", credentials: true, answer: allow("https://www.example", "true")},
		{name: "credentials, in capitals", credentials: true, answer: allow(page, "TRUE")},
		{name: "credentials, none allowed", credentials: true, answer: allow(page, "false")},
		{name: "credentials, allowed twice", credentials: true, answer: allow(page, "true", "true")},

		{name: "null", from: []string{"null"}, answer: http.Header{}},
		{name: "null by its name", from: []string{"null"}, answer: allow("null"), want: true},
		{name: "null, every page", from: []string{"null"}, answer: allow("*"), want: true},
		{name: "null with credentials, every page", from: []string{"null"}, credentials: true, answer: allow("*")},
		{name: "two origins, every page", from: []string{page, page}, answer: allow("*")},
		{name: "an empty origin, every page", from: []string{""}, answer: allow("*")},
		{name: "an empty origin by its name", from: []string{""}, answer: allow("")},
	} {
		x, r := &filtertest.Exchange{ReceivedV: filter.Received{Upgrade: true, Credentials: tt.credentials}}, opening(t)
		if r.Header[fieldOrigin] = tt.from; tt.from == nil {
			r.Header[fieldOrigin] = []string{page}
		}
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
			v.x.ReceivedV.Credentials = true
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
