// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

//go:build integration

package protocol

import (
	"bytes"
	"compress/flate"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"io"
	"maps"
	"net/http"
	"reflect"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/ravindu-rev/ruralz/internal/testkit/mockidp"
	"github.com/ravindu-rev/ruralz/internal/testkit/wspeer"
)

// multiplexDoc is the document of the sessions that share a connection.
const multiplexDoc = "docs/architecture/07-multi-protocol.md#multiplexing"

const (
	// envelopeLimit is the length of the longest envelope of the WebSocket Bundle:
	// six times messageLimit and 32 KiB, a multiple of 8 KiB.
	envelopeLimit = 6*messageLimit + 32<<10
	// patientWrites is the writeTimeout of the Upstream shared-patient, longer than
	// a connection waits for another session.
	patientWrites = 10 * time.Minute
	// endpointField is a field the origin puts in its 101 to the handshake of a
	// connection that sessions share, and upstreamField one that a Policy of the
	// Upstream adds. No client sees either.
	endpointField, upstreamField = "X-Endpoint-Field", "X-Upstream-Response"
	// hubPath is the path that a Policy of the Upstream shared-moved gives the
	// handshake.
	hubPath = "/hub"
	// chosenProtocol is the subprotocol with which a Policy of the Route
	// shared-fields answers a client.
	chosenProtocol = "chat.v2"
)

// sharedRoute is a Route to a websocket Upstream in multiplex mode.
type sharedRoute struct {
	// name is what stands behind /shared/ in its prefix and behind shared- in its
	// metadata.name, and upstream the latter for its Upstream.
	name, upstream string
	policies       string
	timeout        time.Duration
}

// sharedRoutes returns the Routes of the multiplexer cases:
//
//   - one to each Upstream of sharedUpstreams, by its name;
//   - marked-ws and marked-wss with the Policy mark, whose Plugin runs on every
//     message, and open with the same Plugin under failureMode open;
//   - fields with Policies that set a field of the request and one of the
//     response, and the subprotocol, and spoken-fields with the same ones to an
//     Upstream for which the Node speaks subprotocols;
//   - rewritten with the Policy rewrite, which sets the path and the query;
//   - pages-ws and pages-wss with a cors Policy for the pages of pageOrigin, with
//     credentials;
//   - brief with a timeout of briefTimeout.
//
// The one to known asks a client for a token.
func sharedRoutes() []sharedRoute {
	return []sharedRoute{
		{name: "ws", upstream: "ws"},
		{name: "wss", upstream: "wss"},
		{name: "brittle", upstream: "brittle"},
		{name: "deflated", upstream: "deflated"},
		{name: "slow", upstream: "slow"},
		{name: "patient", upstream: "patient"},
		{name: "known", upstream: "known", policies: "{name: jwt}"},
		{name: "moved", upstream: "moved"},
		{name: "nobody", upstream: "nobody"},
		{name: "spoken", upstream: "spoken"},
		{name: "marked-ws", upstream: "ws", policies: "{name: mark}"},
		{name: "marked-wss", upstream: "wss", policies: "{name: mark}"},
		{name: "open", upstream: "ws", policies: "{name: mark-open}"},
		{name: "fields", upstream: "ws", policies: "{name: fields}, {name: answer}"},
		{name: "spoken-fields", upstream: "spoken", policies: "{name: fields}, {name: answer}"},
		{name: "rewritten", upstream: "ws", policies: "{name: rewrite}"},
		{name: "pages-ws", upstream: "ws", policies: "{name: pages}"},
		{name: "pages-wss", upstream: "wss", policies: "{name: pages}"},
		{name: "brief", upstream: "ws", timeout: briefTimeout},
	}
}

// sharedUpstream is an Upstream in multiplex mode.
type sharedUpstream struct {
	// name is what stands behind shared- in its metadata.name.
	name, address string
	attempts      int
	// websocket has its settings beside the mode, policies its Policies beside the
	// one of its handshake, and more the other lines of its spec.
	websocket, policies, more string
}

// sharedUpstreams returns the origin as the Upstreams of sharedRoutes:
//
//   - ws in cleartext and wss over TLS, without retries;
//   - brittle, which is ws with one retry;
//   - deflated, which is ws with compression;
//   - slow, which is ws with a writeTimeout of sessionWrites, and patient with one
//     of patientWrites;
//   - known, which is ws and gets claims of a client's token;
//   - moved, which is ws with a Policy that sets the path of the handshake;
//   - spoken, which is ws with the subprotocols that the Node speaks for it;
//   - nobody, where nothing listens.
func sharedUpstreams(o *origin) []sharedUpstream {
	return []sharedUpstream{
		{name: "ws", address: o.addr(upH1)},
		{name: "wss", address: o.addr(upH1TLS), more: "  tls: {}\n"},
		{name: "brittle", address: o.addr(upH1), attempts: 1},
		{name: "deflated", address: o.addr(upH1), websocket: ", compression: true"},
		{name: "slow", address: o.addr(upH1), websocket: ", writeTimeout: " + sessionWrites.String()},
		{name: "patient", address: o.addr(upH1), websocket: ", writeTimeout: " + patientWrites.String()},
		{name: "known", address: o.addr(upH1), websocket: ", claims: [sub, team, level, absent]"},
		{name: "moved", address: o.addr(upH1), policies: ", {name: hub}"},
		{name: "spoken", address: o.addr(upH1), websocket: ", subprotocols: [chat.v3, chat.v2, chat.v1]"},
		{name: "nobody", address: "127.0.0.1:1"},
	}
}

// sharedDocs renders what the multiplexer cases add to the WebSocket Bundle: the
// Routes and Upstreams above, the Policies they name, and a Consumer whose tokens
// come from idp. The handshake of a connection has nothing of a client, so a Policy
// of its Upstream gives it the case under which the origin knows it: the
// metadata.name of the Upstream.
func sharedDocs(o *origin, idp *mockidp.Server) string {
	var b strings.Builder
	fmt.Fprintf(&b, `---
apiVersion: ruralz/v1alpha1
kind: Consumer
metadata: {name: bob}
spec: {credentials: {jwt: [{issuer: "%[1]s", subject: bob}]}}
---
apiVersion: ruralz/v1alpha1
kind: Policy
metadata: {name: jwt}
spec:
  type: auth.jwt
  config:
    issuers: [{issuer: "%[1]s", jwksUrl: "%[2]s", audiences: [conformance]}]
---
apiVersion: ruralz/v1alpha1
kind: Policy
metadata: {name: answer}
spec: {type: headers, config: {response: {set: [{name: sec-websocket-protocol, value: %[3]s}]}}}
---
apiVersion: ruralz/v1alpha1
kind: Policy
metadata: {name: hub}
spec: {type: transform.request, config: {set: [{target: path, valueExpression: '"%[4]s"'}]}}
---
apiVersion: ruralz/v1alpha1
kind: Policy
metadata: {name: pages}
spec: {type: cors, config: {allowOrigins: ["%[5]s"], allowMethods: [GET], allowCredentials: true}}
`, idp.Issuer(), idp.JWKSURL(), chosenProtocol, hubPath, pageOrigin)
	for _, u := range sharedUpstreams(o) {
		fmt.Fprintf(&b, `---
apiVersion: ruralz/v1alpha1
kind: Policy
metadata: {name: handshake-%[1]s}
spec:
  type: headers
  config:
    request: {set: [{name: %[2]s, value: shared-%[1]s}]}
    response: {set: [{name: %[3]s, value: applied}]}
---
apiVersion: ruralz/v1alpha1
kind: Upstream
metadata: {name: shared-%[1]s}
spec:
  protocol: websocket
  connectTimeout: %[4]s
  endpoints: [{address: "%[5]s"}]
  retries: {attempts: %[6]d}
  websocket: {mode: multiplex%[7]s}
  policies: [{name: handshake-%[1]s}%[8]s]
%[9]s`, u.name, strings.ToLower(caseHeader), strings.ToLower(upstreamField), originConnectTimeout, u.address, u.attempts, u.websocket, u.policies, u.more)
	}
	for _, r := range sharedRoutes() {
		timeout := liveTimeout
		if r.timeout > 0 {
			timeout = r.timeout
		}
		fmt.Fprintf(&b, `---
apiVersion: ruralz/v1alpha1
kind: Route
metadata: {name: shared-%[1]s}
spec:
  match: {path: {prefix: /shared/%[1]s/}}
  timeout: %[2]s
  policies: [%[3]s]
  upstreams: [{name: shared-%[4]s}]
`, r.name, timeout, r.policies, r.upstream)
	}
	return b.String()
}

// multiplexer is a gateway on the WebSocket Bundle with what sharedDocs adds.
type multiplexer struct {
	*sessions
	idp *mockidp.Server
}

// startMultiplexer starts one Node on that Bundle, or skips the test on a release
// that serves no sessions. percent is limits.maxLongLivedPercent, its default when 0,
// and limits what the Bundle has for limits.maxChunkBytes, in lines of YAML:
// messageLimit when "".
func startMultiplexer(t *testing.T, percent int, limits string) *multiplexer {
	t.Helper()
	g := &multiplexer{sessions: newSessions(t, percent)}
	var err error
	if g.idp, err = g.top.StartIDP(mockidp.Config{}); err != nil {
		t.Fatal(err)
	}
	const chunks = "    maxChunkBytes: 64Ki\n"
	direct, docs := g.bundle, sharedDocs(g.origin, g.idp)
	g.bundle = func(note string) []byte {
		b := direct(note)
		if limits != "" {
			b = bytes.Replace(b, []byte(chunks), []byte(limits), 1)
		}
		return append(b, docs...)
	}
	g.start(t)
	return g
}

// line is a connection of the Route route to its Upstream, whose server the test
// plays, for the sessions of many clients.
type line struct {
	wspeer.Mux
	t     testing.TB
	g     *multiplexer
	route string
}

// member is a session on a line.
type member struct {
	*session
	on *line
	// open is the envelope that opened it.
	open wspeer.Envelope
}

// sharedTarget is the request target of a session on the Route route.
func sharedTarget(route string) string { return "/shared/" + route + "/" + bSession + "?room=7" }

// sharedCase returns the case under which the origin knows the handshakes of the
// Route route.
func sharedCase(route string) string {
	i := slices.IndexFunc(sharedRoutes(), func(r sharedRoute) bool { return r.name == route })
	return "shared-" + sharedRoutes()[i].upstream
}

// expect has the origin refuse as many handshakes for a connection of the Route
// route as refusals has statuses, and accept those that follow. It returns the
// channel their servers come on.
func (g *multiplexer) expect(t testing.TB, route string, refusals ...int) <-chan *wspeer.Peer {
	t.Helper()
	answer := http.Header{"Sec-Websocket-Protocol": {wspeer.Multiplexed}, endpointField: {"dropped"}}
	if route == "deflated" {
		answer[extensionsField] = []string{deflateAgreed}
	}
	return g.origin.expectSessions(t, sharedCase(route), answer, refusals...)
}

// connect begins a session on the Route route over p, whose handshake has the fields
// of header, where there is no connection yet, and returns the one that it opens. The
// connection ends with the test t.
func (g *multiplexer) connect(t testing.TB, p proto, route string, header http.Header) (*line, *member) {
	t.Helper()
	servers := g.expect(t, route)
	s := g.enter(t, p, route, header)
	l := g.line(t, route, servers)
	return l, l.member(s)
}

// line returns the connection of the Route route whose server comes on servers.
func (g *multiplexer) line(t testing.TB, route string, servers <-chan *wspeer.Peer) *line {
	t.Helper()
	l := &line{t: t, g: g, route: route}
	select {
	case server := <-servers:
		l.Mux = wspeer.Mux{Peer: server}
	case <-guard(t, exchangeGuard).Done():
		t.Fatalf("no connection to the Upstream of the Route shared-%s was opened", route)
	}
	t.Cleanup(func() {
		// The next session on the Route would come on a connection that a case left,
		// whose server ends with it.
		_, _ = l.Conn().Write(l.Encode(wspeer.Fin|wspeer.Close, string(wspeer.ClosePayload(1000, ""))))
		for {
			if f, err := l.Read(); err != nil || f.First&wspeer.Opcode == wspeer.Close {
				return
			}
		}
	})
	return l
}

// enter begins a session on the Route route over p, whose handshake has the fields of
// header.
func (g *multiplexer) enter(t testing.TB, p proto, route string, header http.Header) *session {
	t.Helper()
	s := g.newSession(t)
	s.marked = strings.HasPrefix(route, "marked-")
	if res := s.ask(p, sharedTarget(route), header); s.client == nil {
		body, _ := io.ReadAll(res.Body)
		_ = res.Body.Close()
		t.Fatalf("GET %s over %v opens no session: %d %q", sharedTarget(route), p, res.StatusCode, body)
	}
	return s
}

// join begins another session on the connection over p, whose handshake has the
// fields of header.
func (l *line) join(p proto, header http.Header) *member {
	l.t.Helper()
	return l.member(l.g.enter(l.t, p, l.route, header))
}

// member returns the session s, whose open envelope is the next one on l.
func (l *line) member(s *session) *member {
	l.t.Helper()
	return &member{session: s, on: l, open: l.WantOpen()}
}

// handshakes returns the handshakes that the origin saw for connections of the Route
// route behind the first n.
func (g *multiplexer) handshakes(route string, n int) []seen {
	return g.origin.requests(sharedCase(route))[n:]
}

// heard is what the client gets of a text message of the Upstream, and said what the
// Upstream gets of one of the client.
func (s *member) heard(message string) string {
	if s.marked {
		return fromUpstream(message)
	}
	return message
}

func (s *member) said(message string) string {
	if s.marked {
		return fromClient(message)
	}
	return message
}

// gets checks that the next message the client gets is the text message of the
// Upstream.
func (s *member) gets(message string) {
	s.t.Helper()
	if op, got, _ := s.client.Message(); op != wspeer.Text || string(got) != s.heard(message) {
		s.t.Errorf("the client gets a message with the opcode %#x: %s, want the text %s", op, brief(got), brief([]byte(s.heard(message))))
	}
}

// hears checks that a text message of the Upstream reaches the client.
func (s *member) hears(message string) {
	s.t.Helper()
	s.on.Say(s.open.Session, message)
	s.gets(message)
}

// says checks that a text message of the client reaches the Upstream.
func (s *member) says(message string) {
	s.t.Helper()
	s.client.Send(wspeer.Fin|wspeer.Text, message)
	s.on.WantText(s.open.Session, s.said(message))
}

// works checks that a message of its own passes in each direction.
func (s *member) works() {
	s.t.Helper()
	s.says("to the Upstream in " + s.trace)
	s.hears("to the client in " + s.trace)
}

// theOther returns the protocol that opens sessions beside p: the clients of one
// connection may come over any.
func theOther(p proto) proto {
	if p == h1 {
		return h1TLS
	}
	return h1
}

// TestMultiplexer checks the sessions of clients that share a connection to their
// Upstream, against one Node whose clock only passes the backoff of a retry. How
// they and the connection end is in TestMultiplexerEnds and the tests behind it.
func TestMultiplexer(t *testing.T) {
	t.Parallel()
	g := startMultiplexer(t, 0, "")
	for _, c := range []struct {
		rule string
		run  func(t *testing.T, g *multiplexer)
	}{
		{"one connection for every client", caseSharedHandshake},
		{"the pages of other origins", caseSharedPages},
		{"the clients that come at once", caseSharedCrowd},
		{"the Policies of the Upstream run once", caseSharedPolicies},
		{"the subprotocols of a client", caseSharedProtocols},
		{"the dial is a leg", caseSharedDial},
		{"the identity of a client", caseSharedIdentity},
		{"messages of every kind", caseSharedMessages},
		{"what an Upstream may write", caseSharedSpelling},
		{"control frames stay on their hop", caseSharedControl},
		{"compression", caseSharedCompression},
		{"onChunk runs per message", caseSharedMarked},
		{"a slow client beside a fast one", caseSharedSlow},
	} {
		t.Run(c.rule, func(t *testing.T) {
			t.Logf("rule: %s, %s", multiplexDoc, c.rule)
			c.run(t, g)
		})
	}
	wantNoPins(t, g.gateway)
}

// caseSharedHandshake checks two clients on one connection. Its handshake is one of
// the Node's own, with nothing of the client that came first, and no client learns
// what the Endpoint said to it. The Upstream learns of each client in an envelope,
// each message reaches the session it is of, and one session ends without the other.
func caseSharedHandshake(t *testing.T, g *multiplexer) {
	eachHop(t, func(t *testing.T, p proto, upstream string) {
		route := "pages-" + upstream
		before := len(g.handshakes(route, 0))
		l, one := g.connect(t, p, route, http.Header{
			"Origin": {pageOrigin}, "Cookie": {"session=1"}, "Authorization": {"Bearer none"}, "X-Client-Field": {"dropped"},
			"X-Forwarded-For": {"203.0.113.9"}, extensionsField: {deflateOffer},
		})
		two := l.join(theOther(p), nil)

		all := g.handshakes(route, before)
		if len(all) != 1 {
			t.Fatalf("the Upstream saw %d handshakes for two sessions, want one", len(all))
		}
		up := all[0]
		if up.Method != http.MethodGet || up.RequestURI != "/" || up.Proto != "HTTP/1.1" || up.Host != g.origin.addr(up.Upstream) {
			t.Errorf("the Upstream gets %s %s over %s for the host %s, want GET / over HTTP/1.1 for %s", up.Method, up.RequestURI, up.Proto, up.Host, g.origin.addr(up.Upstream))
		}
		want := []string{"Connection", "Sec-Websocket-Key", "Sec-Websocket-Protocol", "Sec-Websocket-Version", "Traceparent", "Upgrade", caseHeader}
		if names := slices.Sorted(maps.Keys(up.Header)); !slices.Equal(names, want) {
			t.Errorf("the handshake of the connection has the fields %q, want %q", names, want)
		}
		if got := up.Header.Get("Sec-WebSocket-Protocol"); got != wspeer.Multiplexed {
			t.Errorf("the Upstream is offered the subprotocols %q, want %q", got, wspeer.Multiplexed)
		}
		if got := up.Header.Get("Traceparent"); strings.Contains(got, one.trace) {
			t.Errorf("the handshake of the connection is part of the trace of a client: %q", got)
		}

		ids := regexp.MustCompile(`^[0-7][0-9A-HJKMNP-TV-Z]{25}$`)
		for _, s := range []*member{one, two} {
			for _, name := range []string{endpointField, upstreamField, originHeader, "Sec-Websocket-Protocol", extensionsField} {
				if v, ok := s.header[name]; ok {
					t.Errorf("the 101 of a client has %s %q, want nothing of the connection", name, v)
				}
			}
			if s.header.Get("Date") == "" {
				t.Error("the 101 of a client has no Date")
			}
			want := wspeer.Envelope{Type: wspeer.OpenEnvelope, Session: s.open.Session, Route: "shared-" + route, Claims: map[string]any{}, Path: sharedTarget(route)}
			if !reflect.DeepEqual(s.open, want) || !ids.MatchString(s.open.Session) {
				t.Errorf("the open envelope is %+v, want %+v with a ULID", s.open, want)
			}
		}
		if one.open.Session == two.open.Session {
			t.Errorf("two sessions have the ID %s", one.open.Session)
		}

		for _, s := range []*member{one, two, one} {
			s.works()
		}
		one.client.Bye(1000, "")
		wantSession(t, one.wantOver(alike(1000, "")), route, 2, 2)
		two.works()
		two.client.Bye(1000, "")
		wantSession(t, two.wantOver(alike(1000, "")), route, 2, 2)
		if n := len(g.handshakes(route, before)); n != 1 {
			t.Errorf("the Upstream saw %d handshakes for two sessions, want one", n)
		}
	})
}

// caseSharedPages checks which pages have a session on a shared connection, where nobody
// behind the Node learns of the page: one of the origin that the client asked, and one of
// another origin that a cors Policy lets read the 101, a cookie included. Any other gets
// 403 RZ-RT-008 in the place of the 101, and the Upstream hears nothing of it: no
// connection is opened for the page, and no session begins on one that is open.
func caseSharedPages(t *testing.T, g *multiplexer) {
	eachHop(t, func(t *testing.T, p proto, upstream string) {
		// The client asks for this host (wspeer.Open).
		own := "http://api.example"
		if p.isTLS() {
			own = "https://api.example"
		}
		from := func(origin string) http.Header { return http.Header{"Cookie": {"session=1"}, "Origin": {origin}} }
		for _, tt := range []struct{ name, route, may, mayNot, allowed string }{
			{"no Policy for pages", upstream, own, pageOrigin, ""},
			{"a cors Policy", "pages-" + upstream, pageOrigin, "https://evil.conformance.test", pageOrigin},
		} {
			t.Log(tt.name)
			before := len(g.handshakes(tt.route, 0))
			refused := func() { g.newSession(t).refused(p, sharedTarget(tt.route)+"&refused", from(tt.mayNot)) }
			refused()
			if n := len(g.handshakes(tt.route, before)); n != 0 {
				t.Errorf("the Upstream saw %d handshakes for a page that has no session, want none", n)
			}
			l, one := g.connect(t, p, tt.route, from(tt.may))
			if got := one.header.Get("Access-Control-Allow-Origin"); got != tt.allowed {
				t.Errorf("the 101 of the page allows the origin %q, want %q", got, tt.allowed)
			}
			refused()
			two := l.join(theOther(p), nil)
			for _, s := range []*member{one, two} {
				if s.open.Path != sharedTarget(tt.route) {
					t.Errorf("the open envelope is %+v, want one of a page that has a session", s.open)
				}
				s.works()
			}
			if n := len(g.handshakes(tt.route, before)); n != 1 {
				t.Errorf("the Upstream saw %d handshakes, want one", n)
			}
		}
	})
}

// wantSession checks what the access record rec has of a session on the Route route,
// with as many messages as in and out: it is one request to the Upstream, whether it
// opened its connection or not.
func wantSession(t testing.TB, rec map[string]any, route string, in, out int) {
	t.Helper()
	wantMessages(t, rec, in, out)
	if rec["route"] != "shared-"+route || rec["upstream"] != sharedCase(route) || rec["attempts"] != float64(1) {
		t.Errorf("access record %v, want one attempt on the Route shared-%s with the Upstream %s", rec, route, sharedCase(route))
	}
}

// caseSharedCrowd checks clients that come at once where there is no connection: one
// of them opens it, and the others wait for that.
func caseSharedCrowd(t *testing.T, g *multiplexer) {
	const clients = 16
	before, servers := len(g.handshakes("ws", 0)), g.expect(t, "ws")
	came := make(map[string]*session, clients)
	var wg sync.WaitGroup
	for i := range clients {
		s, target := g.newSession(t), "/shared/ws/"+strconv.Itoa(i)
		came[target] = s
		wg.Go(func() {
			if res := s.ask(h1Protos()[i%len(h1Protos())], target, nil); s.client == nil {
				_ = res.Body.Close()
				t.Errorf("GET %s opens no session: %d", target, res.StatusCode)
			}
		})
	}
	wg.Wait()
	if t.Failed() {
		return
	}
	l := g.line(t, "ws", servers)
	var on []*member
	for range clients {
		open := l.WantOpen()
		if came[open.Path] == nil {
			t.Fatalf("the open envelope is %+v, want one session for each client", open)
		}
		on = append(on, &member{session: came[open.Path], on: l, open: open})
		delete(came, open.Path)
	}
	for _, s := range on {
		s.works()
	}
	if n := len(g.handshakes("ws", before)); n != 1 {
		t.Errorf("the Upstream saw %d handshakes for %d clients, want one", n, clients)
	}
}

// caseSharedPolicies checks where the Policies run. Those of the Upstream run once,
// on the handshake of the connection, whose path and fields they set, and no client
// has anything of that. Those of the Route run for each client, on its request, whose
// path and query the Upstream then learns in the open envelope, and on its answer, and
// never on that handshake.
func caseSharedPolicies(t *testing.T, g *multiplexer) {
	t.Run("of the Upstream", func(t *testing.T) {
		before := len(g.handshakes("moved", 0))
		l, one := g.connect(t, h1, "moved", nil)
		two := l.join(h1TLS, nil)
		if all := g.handshakes("moved", before); len(all) != 1 || all[0].RequestURI != hubPath {
			t.Errorf("the Upstream saw the handshakes %+v, want one for %s", all, hubPath)
		}
		for _, s := range []*member{one, two} {
			if got := s.header.Get(upstreamField); got != "" || s.open.Path != sharedTarget("moved") {
				t.Errorf("a client gets %s %q and its session has the path %q, want none and that of its request", upstreamField, got, s.open.Path)
			}
			s.works()
		}
	})
	t.Run("of the Route", func(t *testing.T) {
		before := len(g.handshakes("fields", 0))
		l, one := g.connect(t, h1, "fields", nil)
		two := l.join(h1TLS, nil)
		if all := g.handshakes("fields", before); len(all) != 1 || all[0].RequestURI != "/" || all[0].Header.Get("X-Route-Request") != "" {
			t.Errorf("the Upstream saw the handshakes %+v, want one that no Policy of the Route changed", all)
		}
		for _, s := range []*member{one, two} {
			if got := s.header.Get("X-Route-Response"); got != "applied" {
				t.Errorf("a client gets X-Route-Response %q, want what the Policy set", got)
			}
			s.works()
		}
	})
	t.Run("a transform.request of the Route", func(t *testing.T) {
		before := len(g.handshakes("rewritten", 0))
		l, one := g.connect(t, h1, "rewritten", http.Header{"X-Tenant": {"acme"}})
		two := l.join(h1TLS, http.Header{"X-Tenant": {"initech"}})
		if all := g.handshakes("rewritten", before); len(all) != 1 || all[0].RequestURI != "/" || all[0].Header.Get("X-Route-Request") != "" {
			t.Errorf("the Upstream saw the handshakes %+v, want one that no Policy of the Route changed", all)
		}
		for i, s := range []*member{one, two} {
			if want := "/rooms" + sharedTarget("rewritten") + "&tenant=" + []string{"acme", "initech"}[i]; s.open.Path != want {
				t.Errorf("a session has the path %q, want %q", s.open.Path, want)
			}
			s.works()
		}
	})
}

// caseSharedProtocols checks the subprotocols of a client, of which the handshake of the
// connection has none: the Node selects the first one that the Upstream's list has, unless
// a Policy sets one of them, and leaves them unanswered without either. The Upstream learns
// in the open envelope which one the client has, if any.
func caseSharedProtocols(t *testing.T, g *multiplexer) {
	const offered = "chat.v1, " + chosenProtocol
	for _, tt := range []struct{ name, route, offer, want string }{
		{"no list and no Policy", "ws", offered, ""},
		{"a Policy that sets one of them", "fields", offered, chosenProtocol},
		{"a Policy that sets another one", "fields", "chat.v1", ""},
		{"none offered", "fields", "", ""},
		{"two of a list", "spoken", offered, "chat.v1"},
		{"the second one is of a list", "spoken", "chat.v9, chat.v3", "chat.v3"},
		{"none is of a list", "spoken", "chat.v9, CHAT.V1", ""},
		{"none offered for a list", "spoken", "", ""},
		{"a Policy beside a list", "spoken-fields", offered, chosenProtocol},
	} {
		t.Run(tt.name, func(t *testing.T) {
			eachProto(t, h1Protos(), func(t *testing.T, p proto) {
				h := http.Header{}
				if tt.offer != "" {
					h["Sec-Websocket-Protocol"] = []string{tt.offer}
				}
				before := len(g.handshakes(tt.route, 0))
				l, s := g.connect(t, p, tt.route, h)
				if got := s.header.Get("Sec-WebSocket-Protocol"); got != tt.want {
					t.Errorf("a client that offers %q is answered %q, want %q", tt.offer, got, tt.want)
				}
				l.WantSubprotocol(s.open, tt.want)
				for _, up := range g.handshakes(tt.route, before) {
					if got := up.Header.Get("Sec-WebSocket-Protocol"); got != wspeer.Multiplexed {
						t.Errorf("the Upstream is offered %q, want %q", got, wspeer.Multiplexed)
					}
				}
			})
		})
	}
}

// caseSharedDial checks that the handshake of a connection is a leg of the Route. One
// that fails is retried with a key of its own; whatever answer makes no connection is
// a problem document of the Node, with nothing of what the Endpoint said; and the next
// session opens the connection.
func caseSharedDial(t *testing.T, g *multiplexer) {
	eachProto(t, h1Protos(), func(t *testing.T, p proto) {
		t.Run("a retry", func(t *testing.T) {
			before, servers := len(g.handshakes("brittle", 0)), g.expect(t, "brittle", http.StatusServiceUnavailable)
			var s *session
			if err := advancing(guard(t, exchangeGuard), g.top, func() error {
				s = g.enter(t, p, "brittle", nil)
				return nil
			}); err != nil {
				t.Fatal(err)
			}
			g.line(t, "brittle", servers).member(s).works()
			all := g.handshakes("brittle", before)
			if len(all) != 2 {
				t.Fatalf("the Upstream saw %d handshakes, want the 503 and its retry", len(all))
			}
			if key := all[0].Header.Get("Sec-WebSocket-Key"); key == all[1].Header.Get("Sec-WebSocket-Key") {
				t.Errorf("both attempts have the key %q", key)
			}
		})
		for _, tt := range []struct {
			name, route string
			refusals    []int
			// answer is the 101 that the Endpoint sends behind them, if any.
			answer http.Header
			code   string
		}{
			{name: "nobody listens", route: "nobody", code: "RZ-UP-001"},
			{name: "a refusal", route: "ws", refusals: []int{http.StatusForbidden}, code: "RZ-UP-004"},
			{name: "a refusal behind another", route: "brittle", refusals: []int{http.StatusServiceUnavailable, http.StatusServiceUnavailable}, code: "RZ-UP-007"},
			{name: "a 101 without the subprotocol", route: "ws", answer: http.Header{}, code: "RZ-UP-004"},
			{name: "a 101 with another subprotocol", route: "ws", answer: http.Header{"Sec-Websocket-Protocol": {"chat.v1"}}, code: "RZ-UP-004"},
		} {
			t.Run(tt.name, func(t *testing.T) {
				servers := g.expect(t, tt.route, tt.refusals...)
				if tt.answer != nil {
					servers = g.origin.expectSessions(t, sharedCase(tt.route), tt.answer)
				}
				var r *response
				if err := advancing(guard(t, exchangeGuard), g.top, func() error {
					r = g.do(t, p, request{Target: sharedTarget(tt.route), Header: handshakeFields(wspeer.UpgradeKey, "13")})
					return nil
				}); err != nil {
					t.Fatal(err)
				}
				wantProblem(t, r, http.StatusBadGateway, tt.code)
				if got := r.Header.Get(originHeader); got != "" {
					t.Errorf("the client sees the field %s %q of the Endpoint", originHeader, got)
				}
				if tt.answer != nil {
					(<-servers).WantEnd()
				}
				if tt.route != "nobody" {
					_, s := g.connect(t, p, tt.route, nil)
					s.works()
				}
			})
		}
	})
}

// caseSharedIdentity checks what the Upstream learns of a client whose token names a
// Consumer, and of one whose token names none, on one connection: the name or null,
// and of the claims those that the Upstream is to get and the client has, each as the
// token has it. A client without a token has no session.
func caseSharedIdentity(t *testing.T, g *multiplexer) {
	bearer := func(claims map[string]any) http.Header {
		claims["aud"] = "conformance"
		return http.Header{"Authorization": {"Bearer " + token(t, g.top, g.idp, claims)}}
	}
	eachProto(t, h1Protos(), func(t *testing.T, p proto) {
		before := len(g.handshakes("known", 0))
		l, bob := g.connect(t, p, "known", bearer(map[string]any{
			"sub": "bob", "team": map[string]any{"name": "caf\u00e9 \"blue\"", "seats": []any{1, 2.5, nil, true}}, "level": 3, "secret": "kept back",
		}))
		if c := bob.open.Consumer; c == nil || *c != "bob" {
			t.Errorf("the open envelope has the Consumer %v, want bob", c)
		}
		want := map[string]any{"sub": "bob", "team": map[string]any{"name": "caf\u00e9 \"blue\"", "seats": []any{1.0, 2.5, nil, true}}, "level": 3.0}
		if !reflect.DeepEqual(bob.open.Claims, want) {
			t.Errorf("the open envelope has the claims %v, want %v", bob.open.Claims, want)
		}
		wantProblem(t, g.do(t, p, request{Target: sharedTarget("known"), Header: handshakeFields(wspeer.UpgradeKey, "13")}), http.StatusUnauthorized, "RZ-AUTH-001")
		other := l.join(p, bearer(map[string]any{"sub": "mallory"}))
		if other.open.Consumer != nil || !reflect.DeepEqual(other.open.Claims, map[string]any{"sub": "mallory"}) {
			t.Errorf("the open envelope is %+v, want no Consumer and the one claim of the client", other.open)
		}
		bob.works()
		other.works()
		for _, up := range g.handshakes("known", before) {
			if got := up.Header.Get("Authorization"); got != "" {
				t.Errorf("the handshake of the connection has the token of a client: %q", got)
			}
		}
	})
}

// sharedMessage is a message of a session.
type sharedMessage struct {
	op      byte
	payload string
}

// sharedMessages returns messages of text and of bytes of every length that a frame
// says in another way, up to messageLimit, with every kind of character that a JSON
// string has to escape.
func sharedMessages() []sharedMessage {
	var all []sharedMessage
	for _, s := range []string{
		"", "h\u00e9llo, \u4e16\u754c \U0001f44b", "\"\\/\b\f\n\r\t\x00\x1f\x7f\u0085\u2028\u2029\ufffd</script>",
		strings.Repeat("a", 125), strings.Repeat("b", 126), strings.Repeat("\u20ac", messageLimit/3), strings.Repeat("\x01", messageLimit), strings.Repeat("c", messageLimit),
	} {
		all = append(all, sharedMessage{wspeer.Text, s}, sharedMessage{wspeer.Binary, s}, sharedMessage{wspeer.Binary, "\xff\x00" + s[:min(len(s), messageLimit-2)]})
	}
	return all
}

// says has the client send m, and checks the envelope that the Upstream gets.
func (m sharedMessage) says(s *member) {
	s.t.Helper()
	s.client.Feed(s.client.Encode(wspeer.Fin|m.op, m.payload))
	e := s.on.Envelope()
	got := []byte(e.Data)
	if e.Binary {
		var err error
		if got, err = base64.StdEncoding.Strict().DecodeString(e.Data); err != nil {
			s.t.Errorf("the Upstream gets binary data that is no base64: %v", err)
		}
	}
	if e.Type != wspeer.MessageEnvelope || e.Session != s.open.Session || e.Binary != (m.op == wspeer.Binary) || string(got) != m.payload {
		s.t.Errorf("the Upstream gets %s of %s (binary %t): %s, want the message %s with the opcode %#x", e.Type, e.Session, e.Binary, brief(got), brief([]byte(m.payload)), m.op)
	}
}

// hears has the Upstream send m in an envelope, and checks what the client gets.
func (m sharedMessage) hears(s *member) {
	s.t.Helper()
	if m.op == wspeer.Text {
		s.on.Say(s.open.Session, m.payload)
	} else {
		s.on.SayBytes(s.open.Session, []byte(m.payload))
	}
	if op, got, _ := s.client.Message(); op != m.op || string(got) != m.payload {
		s.t.Errorf("the client gets a message with the opcode %#x: %s, want %#x: %s", op, brief(got), m.op, brief([]byte(m.payload)))
	}
}

// caseSharedMessages checks that messages of text and of bytes, of every length up to
// limits.maxChunkBytes, pass in both directions as they are, and that the Node puts a
// message in fragments together, since it wraps each whole.
func caseSharedMessages(t *testing.T, g *multiplexer) {
	eachHop(t, func(t *testing.T, p proto, route string) {
		l, s := g.connect(t, p, route, nil)
		for _, m := range sharedMessages() {
			m.says(s)
			m.hears(s)
		}
		s.client.Send(wspeer.Text, "in ")
		s.client.Send(wspeer.Continuation, "")
		s.client.Send(wspeer.Continuation, "three ")
		s.client.Send(wspeer.Fin|wspeer.Continuation, "parts")
		l.WantText(s.open.Session, "in three parts")
		envelope := `{"type":"message","session":"` + s.open.Session + `","data":"in three parts"}`
		l.Send(wspeer.Text, envelope[:7])
		l.Send(wspeer.Continuation, envelope[7:50])
		l.Send(wspeer.Fin|wspeer.Continuation, envelope[50:])
		s.gets("in three parts")
		s.client.Bye(1000, "")
		n := len(sharedMessages()) + 1
		wantMessages(t, s.wantOver(alike(1000, "")), n, n)
	})
}

// caseSharedSpelling checks how much of its own an Upstream may put into an envelope,
// whose serializer is not the Node's: the order of the members, whitespace, escape
// sequences, and the members that say nothing. What is for a session that is over or
// never was goes nowhere, and neither is a fault.
func caseSharedSpelling(t *testing.T, g *multiplexer) {
	eachProto(t, h1Protos(), func(t *testing.T, p proto) {
		l, s := g.connect(t, p, "ws", nil)
		gone := l.join(p, nil)
		gone.client.Bye(1000, "")
		gone.wantOver(alike(1000, ""))
		id := s.open.Session
		for _, tt := range []struct{ name, envelope, want string }{
			{"another order", `{"data":"a","session":"` + id + `","type":"message"}`, "a"},
			{"whitespace", " {\r\n\t\"type\" : \"message\" , \"session\" : \"" + id + "\" , \"data\" : \"a b\" }\n", "a b"},
			{"binary that is false", `{"type":"message","session":"` + id + `","data":"YQ==","binary":false}`, "YQ=="},
			{"every character escaped", `{"type":"message","session":"` + id + `","data":"` + strings.Repeat(`\u0061`, messageLimit) + `"}`, strings.Repeat("a", messageLimit)},
			{"escaped names and values", `{"\u0074ype":"m\u0065ssage","session":"` + id + `","data":"\/\ud83d\udc4b"}`, "/\U0001f44b"},
			{"half a surrogate pair", `{"type":"message","session":"` + id + `","data":"cut in \ud83d"}`, "cut in \ufffd"},
		} {
			l.Post(tt.envelope)
			if op, got, _ := s.client.Message(); op != wspeer.Text || string(got) != tt.want {
				t.Errorf("%s: the client gets a message with the opcode %#x: %s, want the text %s", tt.name, op, brief(got), brief([]byte(tt.want)))
			}
		}
		for _, nobody := range []string{gone.open.Session, "01K5ZQ8M2V3T9B7C4D6E8F0G1H", "", "somebody else"} {
			l.Say(nobody, "for nobody")
			l.SayBytes(nobody, []byte("for nobody"))
			l.HangUp(nobody, 1000, "nobody")
		}
		s.works()
		l.Post(`{"code":4000,"type":"close","session":"` + id + `"}`)
		s.client.WantGoodbye(4000, "")
		s.wantRecord(4000, "")
	})
}

// caseSharedControl checks that pings and pongs stay on their hop, also between two
// fragments of a message or of an envelope.
func caseSharedControl(t *testing.T, g *multiplexer) {
	eachHop(t, func(t *testing.T, p proto, route string) {
		l, s := g.connect(t, p, route, nil)
		for _, from := range []*wspeer.Peer{s.client, l.Peer} {
			from.Send(wspeer.Fin|wspeer.Ping, "between messages")
			from.Want(wspeer.Fin|wspeer.Pong, "between messages")
			from.Send(wspeer.Fin|wspeer.Pong, "unsolicited")
		}
		s.client.Send(wspeer.Text, "one ")
		s.client.Send(wspeer.Fin|wspeer.Ping, "within one")
		s.client.Want(wspeer.Fin|wspeer.Pong, "within one")
		s.client.Send(wspeer.Fin|wspeer.Continuation, "message")
		l.WantText(s.open.Session, "one message")
		l.Send(wspeer.Text, `{"type":"message","session":"`)
		l.Send(wspeer.Fin|wspeer.Ping, "within one")
		l.Want(wspeer.Fin|wspeer.Pong, "within one")
		l.Send(wspeer.Fin|wspeer.Continuation, s.open.Session+`","data":"one message"}`)
		s.gets("one message")
	})
}

// inflated returns what the payload p of a message was compressed from.
func inflated(t testing.TB, p []byte) []byte {
	t.Helper()
	// The end that a sender leaves out (RFC 7692 section 7.2.1), and the last block
	// of a stream.
	b, err := io.ReadAll(flate.NewReader(io.MultiReader(bytes.NewReader(p), strings.NewReader("\x00\x00\xff\xff\x01\x00\x00\xff\xff"))))
	if err != nil {
		t.Fatalf("a message that is compressed in another way: %v", err)
	}
	return b
}

// caseSharedCompression checks permessage-deflate, on which the connection and each
// client agree for themselves. An envelope worth it goes out compressed, and what
// counts of a message and of an envelope is what it decompresses to: one over its
// limit ends the session it is of and no other.
func caseSharedCompression(t *testing.T, g *multiplexer) {
	long := strings.Repeat("a message that repeats itself, ", 1<<10)
	eachProto(t, h1Protos(), func(t *testing.T, p proto) {
		before := len(g.handshakes("deflated", 0))
		l, plain := g.connect(t, p, "deflated", nil)
		if got := g.handshakes("deflated", before)[0].Header.Get(extensionsField); !strings.HasPrefix(got, "permessage-deflate") {
			t.Errorf("the Upstream is offered the extensions %q, want compression", got)
		}
		if got, ok := plain.header[extensionsField]; ok {
			t.Errorf("a client that offers no extension is answered %q", got)
		}
		deflating := func() *member {
			s := l.join(p, http.Header{extensionsField: {deflateOffer}})
			if got := s.header.Get(extensionsField); got != deflateAgreed {
				t.Errorf("a client that offers compression is answered %q, want %q", got, deflateAgreed)
			}
			return s
		}
		s := deflating()
		s.client.Send(wspeer.Fin|wspeer.Compressed|wspeer.Text, deflatedHello)
		l.WantText(s.open.Session, "Hello")
		plain.client.Send(wspeer.Fin|wspeer.Text, long)
		f := l.Next()
		if f.First != wspeer.Fin|wspeer.Compressed|wspeer.Text || len(f.Payload) > len(long)/10 {
			t.Fatalf("the Upstream gets the frame %v for a message of %d bytes that repeats itself, want it compressed", f, len(long))
		}
		var e wspeer.Envelope
		if err := json.Unmarshal(inflated(t, f.Payload), &e); err != nil || e.Session != plain.open.Session || e.Data != long {
			t.Errorf("the Upstream gets %s of %s (%v), want the message of %d bytes", brief([]byte(e.Data)), e.Session, err, len(long))
		}

		say := func(s *member, data string) {
			l.Send(wspeer.Fin|wspeer.Compressed|wspeer.Text, deflated(t, []byte(`{"type":"message","session":"`+s.open.Session+`","data":"`+data+`"}`)))
		}
		say(s, long)
		if f := s.client.Next(); f.First != wspeer.Fin|wspeer.Compressed|wspeer.Text || string(inflated(t, f.Payload)) != long {
			t.Errorf("the client gets the frame %v, want the message of %d bytes compressed", f, len(long))
		}
		say(plain, long)
		plain.client.Want(wspeer.Fin|wspeer.Text, long)

		say(s, strings.Repeat("a", 4*envelopeLimit))
		s.wantOver(alike(1009, "RZ-RT-013"))
		bomb := deflating()
		bomb.client.Send(wspeer.Fin|wspeer.Compressed|wspeer.Binary, deflated(t, make([]byte, messageLimit+1)))
		bomb.wantOver(alike(1009, "RZ-RT-013"))
		say(plain, "go on")
		plain.gets("go on")
	})
}

// caseSharedMarked checks the messages of a Route whose Plugin reads and replaces
// them, in both directions: it gets what is in the envelopes, whole and one at a time,
// empty and binary ones as well. Under failureMode open a message that the Plugin
// traps on goes on as it came.
func caseSharedMarked(t *testing.T, g *multiplexer) {
	eachHop(t, func(t *testing.T, p proto, route string) {
		l, s := g.connect(t, p, "marked-"+route, nil)
		other := l.join(theOther(p), nil)
		s.works()
		other.works()
		s.says("")
		s.client.Send(wspeer.Text, "in ")
		s.client.Send(wspeer.Fin|wspeer.Continuation, "\"parts\"")
		l.WantText(s.open.Session, fromClient("in \"parts\""))
		l.SayBytes(s.open.Session, []byte("\xff"))
		s.client.Want(wspeer.Fin|wspeer.Binary, fromUpstream("\xff"))
		s.client.Send(wspeer.Fin|wspeer.Binary, "\xff")
		l.WantBytes(s.open.Session, []byte(fromClient("\xff")))
		s.client.Bye(1000, "")
		wantMessages(t, s.wantOver(alike(1000, "")), 4, 2)
		other.works()
	})
	eachProto(t, h1Protos(), func(t *testing.T, p proto) {
		l, s := g.connect(t, p, "open", nil)
		id := s.open.Session
		for _, m := range []struct{ message, in, out string }{{"one", fromClient("one"), fromUpstream("one")}, {"trap", "trap", "trap"}, {"two", fromClient("two"), fromUpstream("two")}} {
			s.client.Send(wspeer.Fin|wspeer.Text, m.message)
			l.WantText(id, m.in)
			l.Say(id, m.message)
			s.client.Want(wspeer.Fin|wspeer.Text, m.out)
		}
	})
}

// overrun has the Upstream send messages of floodMessage bytes to s, whose client takes
// none, and run between behind each, until the session ends for that. It returns how
// many went out.
func (l *line) overrun(s *member, between func()) int {
	l.t.Helper()
	over := make(chan wspeer.Frame, 1)
	go func() {
		if f, err := l.Read(); err == nil {
			over <- f
		}
	}()
	message := strings.Repeat("a", floodMessage)
	for n := 1; ; n++ {
		if n*floodMessage > floodLimit {
			l.t.Fatalf("the Node takes %d messages of %d bytes for a client that reads none", n, floodMessage)
		}
		l.Say(s.open.Session, message)
		between()
		select {
		case f := <-over:
			var e wspeer.Envelope
			want := wspeer.Envelope{Type: wspeer.CloseEnvelope, Session: s.open.Session, Code: 1013, Reason: "RZ-RT-013"}
			if err := json.Unmarshal(f.Payload, &e); err != nil || !reflect.DeepEqual(e, want) {
				l.t.Errorf("the Upstream gets %s (%v), want %+v", brief(f.Payload), err, want)
			}
			return n
		default:
		}
	}
}

// caseSharedSlow checks a client that takes nothing beside one that does: the messages
// of the latter wait for nobody, and once more wait for the former than its queue
// takes, its session ends and the other goes on. What went out to the client before
// is still there for it.
func caseSharedSlow(t *testing.T, g *multiplexer) {
	eachHop(t, func(t *testing.T, p proto, route string) {
		l, fast := g.connect(t, p, route, nil)
		slow := l.join(p, nil)
		sent := l.overrun(slow, func() { fast.hears("beside a slow client") })
		fast.works()
		got := 0
		for f := slow.client.Next(); ; f = slow.client.Next() {
			if f.First == wspeer.Fin|wspeer.Close {
				if code, _ := wspeer.ReadClose(f.Payload); code != 1013 {
					t.Errorf("the slow client gets a close frame with %d, want 1013", code)
				}
				break
			}
			if f.First != wspeer.Fin|wspeer.Text || len(f.Payload) != floodMessage {
				t.Fatalf("the slow client gets the frame %v, want the messages of %d bytes as they were sent", f, floodMessage)
			}
			got++
		}
		if got == 0 || got >= sent {
			t.Errorf("the slow client gets %d messages of %d, want those that were on their way to it", got, sent)
		}
		slow.client.Bye(1013, "")
		wantMessages(t, slow.wantRecord(1013, "RZ-RT-013"), 0, got)
	})
}
