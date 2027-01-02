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
	"regexp"
	"slices"
	"strings"
	"testing"
	"time"

	"golang.org/x/net/http2"

	"github.com/ravindu-rev/ruralz/internal/milestone"
	"github.com/ravindu-rev/ruralz/internal/pluginhost/pluginhosttest"
	"github.com/ravindu-rev/ruralz/internal/testkit/topology"
	"github.com/ravindu-rev/ruralz/internal/testkit/wspeer"
)

// webSocketDoc is the document of the WebSocket rules.
const webSocketDoc = "docs/architecture/07-multi-protocol.md#websocket"

// webSockets returns the item whose release serves WebSocket sessions.
func webSockets() milestone.Item {
	return milestone.Item{Milestone: 3, Track: milestone.WebSocketSSE}
}

const (
	// messageLimit is limits.maxChunkBytes of the WebSocket Bundle.
	messageLimit = 64 << 10
	// sessionWrites is the writeTimeout of its Upstream slow.
	sessionWrites = 20 * time.Second
	// sessionLimit is how many sessions its Rate Limit and its Quota admit.
	sessionLimit = 2
	// pageOrigin is the origin of a page whose script opens a session.
	pageOrigin = "https://app.conformance.test"
)

// messagesGuest returns the Plugin of the WebSocket cases. It reads and
// replaces every message, of up to 500 bytes: it puts in front of it the
// direction it is told, 0 for a message of the client and 1 for one of the
// Upstream, and a colon. It ends the session behind a message that ends in
// "stop", and traps on one that ends in "trap".
func messagesGuest() []byte {
	// n is the local that holds the length of the message.
	const n = 0
	const mark, message, direction = pluginhosttest.Scratch, pluginhosttest.Scratch + 2, pluginhosttest.Scratch - 8
	g := pluginhosttest.NewGuest("chunk_read", "chunk_replace")
	endsIn := func(word string) []byte {
		return pluginhosttest.Code(
			pluginhosttest.LocalGet(n), pluginhosttest.I32Load(message-4),
			g.Str(word), pluginhosttest.Op(pluginhosttest.OpDrop), pluginhosttest.I32Load(0),
			pluginhosttest.Op(pluginhosttest.OpI32Eq))
	}
	g.Phase("rz_on_chunk", []pluginhosttest.Locals{{N: 1, Type: pluginhosttest.I32}},
		g.Call("chunk_read", pluginhosttest.Addr(message), pluginhosttest.I32Const(500), pluginhosttest.Addr(direction)), pluginhosttest.LocalSet(n),
		endsIn("trap"), pluginhosttest.If(pluginhosttest.BlockEmpty), pluginhosttest.Op(pluginhosttest.OpUnreachable), pluginhosttest.End(),
		pluginhosttest.Addr(mark), pluginhosttest.Addr(direction), pluginhosttest.I32Load(0), pluginhosttest.I32Const('0'),
		pluginhosttest.Op(pluginhosttest.OpI32Add), pluginhosttest.I32Store8(0),
		pluginhosttest.Addr(mark+1), pluginhosttest.I32Const(':'), pluginhosttest.I32Store8(0),
		pluginhosttest.Check(g.Call("chunk_replace", pluginhosttest.Addr(mark),
			pluginhosttest.LocalGet(n), pluginhosttest.I32Const(2), pluginhosttest.Op(pluginhosttest.OpI32Add)), 0),
		// The result is 2, the end of the stream, behind a "stop".
		endsIn("stop"), pluginhosttest.I32Const(1), pluginhosttest.Op(pluginhosttest.OpI32Shl))
	return g.Encode()
}

// sessionsBundle renders the Bundle of the WebSocket cases: the listeners web
// and secure; the origin as the websocket Upstreams
//
//   - ws in cleartext and wss over TLS, without retries;
//   - brittle, which is ws with one retry;
//   - deflated, which is ws with compression;
//   - slow, which is ws with a writeTimeout of sessionWrites;
//   - nobody, where nothing listens;
//
// and the Routes
//
//   - /copied/<Upstream>/ to each of them, whose messages no Policy reads;
//   - /marked/<ws, wss or deflated>/ with the Policy mark, whose Plugin of
//     image runs on every message under failureMode closed;
//   - /open/ with the same Plugin under failureMode open;
//   - /headers/ to wss, with a Policy that sets a field of the request and one
//     of the response;
//   - /rewritten/ with the Policy rewrite, a transform.request that moves the
//     request to a path below /rooms and gives it another query string and a field;
//   - /pages/<ws or wss>/ with the Policy app-pages, a cors Policy for the pages of
//     pageOrigin, /members/<ws or wss>/ with app-members, which allows them credentials
//     too, and /forms/<ws or wss>/ with app-forms, which allows them POST alone;
//   - /signed/<ws or wss>/ with app-pages, behind an auth.api-key Policy that the key
//     apiKey passes;
//   - /limited/ and /quota/, whose Policy admits sessionLimit sessions, the
//     latter those of the Consumer that has apiKey;
//   - /brief/ with a timeout of briefTimeout.
//
// percent is limits.maxLongLivedPercent, its default when 0, and note a label
// that tells two Revisions apart.
func sessionsBundle(o *origin, image, apiKey string, percent int, note string) []byte {
	var b strings.Builder
	fmt.Fprintf(&b, `apiVersion: ruralz/v1beta1
kind: Gateway
metadata:
  name: sessions
  labels: {note: "%s"}
spec:
  admin:
    port: 9901
  listeners:
    - name: web
      protocol: http
      port: 8080
    - name: secure
      protocol: https
      port: 8443
      tls:
        certificates:
          - name: main
            certificate: {secretRef: {provider: file, name: /etc/ruralz/tls/main.crt}}
            privateKey: {secretRef: {provider: file, name: /etc/ruralz/tls/main.key}}%s
  limits:
    maxChunkBytes: 64Ki
`, note, http3Lines())
	if percent > 0 {
		fmt.Fprintf(&b, "    maxLongLivedPercent: %d\n", percent)
	}
	fmt.Fprintf(&b, `---
apiVersion: ruralz/v1beta1
kind: Plugin
metadata: {name: messages}
spec:
  image: "%[1]s"
  abi: ruralz.plugin.v1
  phases: [onChunk]
  capabilities: [stream.read, stream.write]
---
apiVersion: ruralz/v1beta1
kind: Policy
metadata: {name: mark}
spec: {type: plugin, plugin: messages, failureMode: closed, config: {}}
---
apiVersion: ruralz/v1beta1
kind: Policy
metadata: {name: mark-open}
spec: {type: plugin, plugin: messages, failureMode: open, config: {}}
---
apiVersion: ruralz/v1beta1
kind: Policy
metadata: {name: fields}
spec:
  type: headers
  config:
    request:
      set: [{name: x-route-request, value: applied}]
    response:
      set: [{name: x-route-response, value: applied}]
---
apiVersion: ruralz/v1beta1
kind: Policy
metadata: {name: rewrite}
spec:
  type: transform.request
  config:
    set:
      - {target: path, valueExpression: "'/rooms' + request.path"}
      - {target: query, name: tenant, valueExpression: "request.headers['x-tenant']"}
      - {target: header, name: x-route-request, valueExpression: "'rewritten'"}
    remove: [{target: query, name: token}]
---
apiVersion: ruralz/v1beta1
kind: Policy
metadata: {name: app-pages}
spec: {type: cors, config: {allowOrigins: ["%[4]s"], allowMethods: [GET]}}
---
apiVersion: ruralz/v1beta1
kind: Policy
metadata: {name: app-members}
spec: {type: cors, config: {allowOrigins: ["%[4]s"], allowMethods: [GET], allowCredentials: true}}
---
apiVersion: ruralz/v1beta1
kind: Policy
metadata: {name: app-forms}
spec: {type: cors, config: {allowOrigins: ["%[4]s"], allowMethods: [POST]}}
---
apiVersion: ruralz/v1beta1
kind: Policy
metadata: {name: few}
spec: {type: ratelimit, config: {limits: [{requests: %[2]d, window: 24h}]}}
---
apiVersion: ruralz/v1beta1
kind: Consumer
metadata: {name: alice}
spec:
  credentials:
    apiKeys: [{name: primary, hash: "%[3]s"}]
  quotas: [{name: daily, unit: requests, limit: %[2]d, window: 24h}]
---
apiVersion: ruralz/v1beta1
kind: Policy
metadata: {name: api-key}
spec: {type: auth.api-key, config: {header: x-api-key}}
---
apiVersion: ruralz/v1beta1
kind: Policy
metadata: {name: daily}
spec: {type: quota, config: {consumerQuota: daily}}
`, image, sessionLimit, apiKeyHash(apiKey), pageOrigin)
	route := func(name, prefix, to, policies string, timeout time.Duration) {
		fmt.Fprintf(&b, `---
apiVersion: ruralz/v1beta1
kind: Route
metadata: {name: %s}
spec:
  match: {path: {prefix: %s}}
  timeout: %s
  policies: [%s]
  upstreams: [{name: %s}]
`, name, prefix, timeout, policies, to)
	}
	for _, u := range []struct {
		name, address string
		attempts      int
		more          string
	}{
		{name: "ws", address: o.addr(upH1)},
		{name: "wss", address: o.addr(upH1TLS), more: "  tls: {}\n"},
		{name: "brittle", address: o.addr(upH1), attempts: 1},
		{name: "deflated", address: o.addr(upH1), more: "  websocket: {compression: true}\n"},
		{name: "slow", address: o.addr(upH1), more: "  websocket: {writeTimeout: " + sessionWrites.String() + "}\n"},
		{name: "nobody", address: "127.0.0.1:1"},
	} {
		fmt.Fprintf(&b, `---
apiVersion: ruralz/v1beta1
kind: Upstream
metadata: {name: %s}
spec:
  protocol: websocket
  connectTimeout: %s
  endpoints: [{address: "%s"}]
  retries: {attempts: %d}
%s`, u.name, originConnectTimeout, u.address, u.attempts, u.more)
		route("copied-"+u.name, "/copied/"+u.name+"/", u.name, "", liveTimeout)
	}
	for _, name := range []string{"ws", "wss", "deflated"} {
		route("marked-"+name, "/marked/"+name+"/", name, "{name: mark}", liveTimeout)
	}
	for _, name := range []string{"ws", "wss"} {
		for _, rule := range []string{"pages", "members", "forms"} {
			route(rule+"-"+name, "/"+rule+"/"+name+"/", name, "{name: app-"+rule+"}", liveTimeout)
		}
		route("signed-"+name, "/signed/"+name+"/", name, "{name: app-pages}, {name: api-key}", liveTimeout)
	}
	route("open", "/open/", "ws", "{name: mark-open}", liveTimeout)
	route("headers", "/headers/", "wss", "{name: fields}", liveTimeout)
	route("rewritten", "/rewritten/", "ws", "{name: rewrite}", liveTimeout)
	route("limited", "/limited/", "ws", "{name: few}", liveTimeout)
	route("quota", "/quota/", "ws", "{name: api-key}, {name: daily}", liveTimeout)
	route("brief", "/brief/", "ws", "", briefTimeout)
	return []byte(b.String())
}

// sessions is a gateway on the WebSocket Bundle.
type sessions struct {
	*gateway
	// apiKey is the key of the Consumer.
	apiKey string
	// bundle renders the Bundle, a Revision of its own for each note.
	bundle func(note string) []byte
	// trust has the Node trust the registry of the Plugin.
	trust []string
}

// startSessions starts one Node on the WebSocket Bundle with the origin behind
// it, or skips the test on a release that serves no sessions.
func startSessions(t *testing.T, percent int) *sessions {
	t.Helper()
	g := newSessions(t, percent)
	g.start(t)
	return g
}

// newSessions returns what startSessions starts its Node on, for a test whose Node
// takes more than the WebSocket Bundle.
func newSessions(t *testing.T, percent int) *sessions {
	t.Helper()
	node.NeedServed(t, webSockets())
	top := newTopology(t)
	g := &sessions{gateway: &gateway{top: top, origin: startOrigin(t, top), tls: top.ClientTLS()}, apiKey: top.Canary()}
	image, trust := pushPlugin(t, top, messagesGuest())
	g.trust = trust
	g.bundle = func(note string) []byte { return sessionsBundle(g.origin, image, g.apiKey, percent, note) }
	return g
}

// start starts the Node.
func (g *sessions) start(t *testing.T) {
	t.Helper()
	cert, key, err := g.top.ServerCertificate()
	if err != nil {
		t.Fatal(err)
	}
	nodes, err := g.top.AddNodes(t.Context(), 1, topology.NodeOptions{
		Bundle:  g.bundle("first"),
		Secrets: map[string][]byte{refMainCert: cert, refMainKey: key},
		Env:     g.trust,
	})
	if err != nil {
		t.Fatal(err)
	}
	g.node = nodes[0]
}

// session is a WebSocket session through the Node, whose two peers the case
// plays.
type session struct {
	t testing.TB
	g *gateway

	client, upstream *wspeer.Peer
	// header is that of the 101 the client got, id the case under which the
	// origin recorded the handshakes, and trace the trace of the session.
	header    http.Header
	id, trace string
	// marked says that a Policy with the Plugin of messagesGuest reads the
	// messages.
	marked bool
}

// begin sends an opening handshake for target over p, with the fields of header,
// which the origin answers with a 101 that has those of answer. It returns the
// session, or without one nil and the answer the client got, whose body the
// caller reads and closes.
func (g *gateway) begin(t testing.TB, p proto, target string, header, answer http.Header) (*session, *http.Response) {
	t.Helper()
	s := g.newSession(t)
	s.marked = strings.HasPrefix(target, "/marked/")
	servers := g.origin.expectSessions(t, s.id, answer)
	res := s.ask(p, target, header)
	if s.client == nil {
		return nil, res
	}
	select {
	case s.upstream = <-servers:
	case <-guard(t, exchangeGuard).Done():
		t.Fatalf("GET %s over %v: the client got a 101 that the Upstream did not send", target, p)
	}
	return s, res
}

// newSession returns a session that is yet to begin.
func (g *gateway) newSession(t testing.TB) *session {
	t.Helper()
	return &session{t: t, g: g, id: g.origin.newCase(), trace: newTraceID(t)}
}

// ask sends the opening handshake of the session for target over p, with the
// fields of header, and returns the answer. Without a 101 there is no client, and
// the caller reads and closes the body of the answer.
func (s *session) ask(p proto, target string, header http.Header) *http.Response {
	s.t.Helper()
	h := http.Header{caseHeader: {s.id}, "Traceparent": {"00-" + s.trace + "-00f067aa0ba902b7-01"}}
	maps.Copy(h, header)
	conn := s.g.dial(s.t, p, "http/1.1")
	s.t.Cleanup(func() { _ = conn.Close() })
	client, res := wspeer.Open(s.t, conn, target, h)
	if client != nil {
		_ = res.Body.Close()
		s.client, s.header = client, res.Header
	}
	return res
}

// open opens a session as begin does, which has to come about.
func (g *gateway) open(t testing.TB, p proto, target string, header, answer http.Header) *session {
	t.Helper()
	s, res := g.begin(t, p, target, header, answer)
	if s == nil {
		body, _ := io.ReadAll(res.Body)
		_ = res.Body.Close()
		t.Fatalf("GET %s over %v opens no session: %d %q", target, p, res.StatusCode, body)
	}
	return s
}

// refused checks that the handshake of the session gets 403 RZ-RT-008, as that of a page
// which may not have the session, and that it is no session in the access record.
func (s *session) refused(p proto, target string, header http.Header) {
	s.t.Helper()
	res := s.ask(p, target, header)
	if s.client != nil {
		s.t.Fatalf("a page with the fields %v has a session", header)
	}
	body, err := io.ReadAll(res.Body)
	_ = res.Body.Close()
	if err != nil {
		s.t.Fatal(err)
	}
	wantProblem(s.t, &response{Proto: res.Proto, Status: res.StatusCode, Header: res.Header, Body: body}, http.StatusForbidden, "RZ-RT-008")
	if rec := s.g.record(s.t, s.trace); rec["status"] != float64(http.StatusForbidden) || rec["code"] != "RZ-RT-008" || rec["messages_in"] != nil {
		s.t.Errorf("access record %v, want that of a request that was refused", rec)
	}
}

// fromClient and fromUpstream are what the Plugin of messagesGuest makes of a
// message in each direction.
func fromClient(message string) string   { return "0:" + message }
func fromUpstream(message string) string { return "1:" + message }

// passes checks that a text message goes from from to to, as want.
func (s *session) passes(from, to *wspeer.Peer, message, want string) {
	s.t.Helper()
	from.Send(wspeer.Fin|wspeer.Text, message)
	to.Want(wspeer.Fin|wspeer.Text, want)
}

// works checks that a message passes in each direction.
func (s *session) works() {
	s.t.Helper()
	in, out := "to the Upstream", "to the client"
	if s.marked {
		s.passes(s.client, s.upstream, in, fromClient(in))
		s.passes(s.upstream, s.client, out, fromUpstream(out))
		return
	}
	s.passes(s.client, s.upstream, in, in)
	s.passes(s.upstream, s.client, out, out)
}

// ways returns both directions of the session, each as who sends and who
// receives.
func (s *session) ways() [][2]*wspeer.Peer {
	return [][2]*wspeer.Peer{{s.client, s.upstream}, {s.upstream, s.client}}
}

// end is how a session ends: the close codes its peers get and what is recorded.
type end struct {
	client, upstream int
	status           int
	code             string
}

// both returns the end of a session that is recorded with the code both peers
// get, and with the RZ code rz.
func both(code int, rz string) end {
	return end{client: code, upstream: code, status: code, code: rz}
}

// wantEnd reads the end of the session on both hops, on which each peer answers
// the close frame it gets, checks it and the access record, and returns that.
func (s *session) wantEnd(want end) map[string]any {
	s.t.Helper()
	s.client.WantGoodbye(want.client, "")
	s.upstream.WantGoodbye(want.upstream, "")
	return s.wantRecord(want.status, want.code)
}

// wantRecord waits for the access record of the session, checks how the session
// ended in it, and returns it.
func (s *session) wantRecord(status int, code string) map[string]any {
	s.t.Helper()
	rec := s.g.record(s.t, s.trace)
	got, _ := rec["code"].(string)
	if rec["status"] != float64(status) || got != code || rec["protocol"] != "websocket" {
		s.t.Errorf("access record %v, want that of a websocket session which ended with %d %q", rec, status, code)
	}
	return rec
}

// wantMessages checks how many messages an access record counts.
func wantMessages(t testing.TB, rec map[string]any, in, out int) {
	t.Helper()
	if rec["messages_in"] != float64(in) || rec["messages_out"] != float64(out) {
		t.Errorf("access record %v, want %d messages in and %d out", rec, in, out)
	}
}

// record waits for the access record of trace and returns it.
func (g *gateway) record(t testing.TB, trace string) map[string]any {
	t.Helper()
	// A Node writes thousands of lines in a test, all of which a wait goes through: a
	// pattern that begins with what is unique to one line costs little on the others.
	// The time and the level of the record stand before it.
	re := regexp.MustCompile(`"msg":"access","trace_id":"` + trace + `".*\n`)
	line, err := g.node.Process().WaitOutput(guard(t, exchangeGuard), re)
	if err != nil {
		t.Fatalf("no access record of trace %s: %v", trace, err)
	}
	var rec map[string]any
	if err := json.Unmarshal([]byte("{"+line[0]), &rec); err != nil {
		t.Fatalf("access record %q: %v", line[0], err)
	}
	return rec
}

// eachHop runs f for every pairing of a client protocol that opens sessions
// with a transport to the Upstream.
func eachHop(t *testing.T, f func(t *testing.T, p proto, upstream string)) {
	t.Helper()
	for _, p := range h1Protos() {
		for _, u := range []string{"ws", "wss"} {
			t.Run(p.String()+"-to-"+u, func(t *testing.T) { f(t, p, u) })
		}
	}
}

// TestWebSockets checks the opening handshake and the messages of a WebSocket
// session, against one Node whose clock only passes the backoff of a retry. How a
// session ends is in TestWebSocketEnds and the tests behind it.
func TestWebSockets(t *testing.T) {
	t.Parallel()
	g := startSessions(t, 0)
	for _, c := range []struct {
		rule string
		run  func(t *testing.T, g *sessions)
	}{
		{"the opening handshake", caseHandshake},
		{"a transform.request runs on the upgrade", caseRewritten},
		{"the pages of other origins", casePages},
		{"the credential of a page", casePageCredential},
		{"a request that opens no session", caseNoHandshake},
		{"extended CONNECT", caseExtendedConnect},
		{"an Upstream that opens no session", caseNoSession},
		{"a dial is a leg", caseDial},
		{"messages of every kind", caseMessages},
		{"control frames stay on their hop", caseControl},
		{"a burst larger than any buffer", caseBurst},
		{"compression", caseCompression},
		{"onChunk runs per message", caseMarked},
		{"sessions are admitted, not messages", caseAdmission},
	} {
		t.Run(c.rule, func(t *testing.T) {
			t.Logf("rule: %s, %s", webSocketDoc, c.rule)
			c.run(t, g)
		})
	}
	wantNoPins(t, g.gateway)
}

// caseHandshake checks the two opening handshakes of a session. The Upstream
// gets one of the Node's own, with the subprotocols and the Origin of the
// client's and what the Policies set; the client a 101 that names the
// subprotocol the Upstream chose, with what the Upstream and the Policies put in
// it. An extension is the matter of one hop, and dropped.
func caseHandshake(t *testing.T, g *sessions) {
	fields := func(t *testing.T, what string, got http.Header, want map[string]string) {
		t.Helper()
		for name, value := range want {
			if got.Get(name) != value {
				t.Errorf("%s has %s %q, want %q", what, name, got.Get(name), value)
			}
		}
	}
	eachProto(t, h1Protos(), func(t *testing.T, p proto) {
		const target = "/headers/" + bSession + "?room=7"
		s := g.open(t, p, target, http.Header{
			"Origin":                   {pageOrigin},
			"Sec-Websocket-Protocol":   {"chat.v1, chat.v2"},
			"Sec-Websocket-Extensions": {"permessage-deflate, x-conformance"},
		}, http.Header{"Sec-Websocket-Protocol": {"chat.v2"}, "X-Origin-Field": {"kept"}})
		fields(t, "the 101 of the client", s.header, map[string]string{
			"Upgrade": "websocket", "Connection": "Upgrade",
			"Sec-Websocket-Protocol": "chat.v2", "Sec-Websocket-Extensions": "",
			"X-Origin-Field": "kept", "X-Route-Response": "applied", originHeader: upH1TLS.String(),
			"Content-Length": "", "Transfer-Encoding": "",
		})
		if s.header.Get("Date") == "" {
			t.Error("the 101 of the client has no Date")
		}
		up := g.origin.only(t, s.id)
		fields(t, "the handshake of the Upstream", up.Header, map[string]string{
			"Upgrade": "websocket", "Connection": "Upgrade", "Sec-Websocket-Version": "13",
			"Sec-Websocket-Protocol": "chat.v1, chat.v2", "Sec-Websocket-Extensions": "",
			"Origin": pageOrigin, "X-Route-Request": "applied", "Via": p.via(),
		})
		if key := up.Header.Get("Sec-Websocket-Key"); len(key) != len(wspeer.UpgradeKey) || key == wspeer.UpgradeKey {
			t.Errorf("the Upstream gets the key %q, want one of the Node's own", key)
		}
		if up.Method != http.MethodGet || up.RequestURI != target || up.Proto != "HTTP/1.1" || up.ALPN != "http/1.1" {
			t.Errorf("the Upstream gets %s %s over %s, ALPN %q, want GET %s over HTTP/1.1", up.Method, up.RequestURI, up.Proto, up.ALPN, target)
		}
		s.works()
	})
}

// caseRewritten checks a Route whose transform.request sets the path, the query and a
// field of the request: the handshake that the Upstream gets has them, beside what the
// client sent, and the session works as any other. One that cannot decide refuses the
// session, and no Upstream hears of it.
func caseRewritten(t *testing.T, g *sessions) {
	eachProto(t, h1Protos(), func(t *testing.T, p proto) {
		s := g.open(t, p, "/rewritten/"+bSession+"?token=secret&room=7", http.Header{"X-Tenant": {"acme"}, "Origin": {pageOrigin}}, nil)
		up := g.origin.only(t, s.id)
		if want := "/rooms/rewritten/" + bSession + "?room=7&tenant=acme"; up.RequestURI != want {
			t.Errorf("the handshake of the Upstream is for %s, want %s", up.RequestURI, want)
		}
		if got := up.Header.Get("X-Route-Request"); got != "rewritten" || up.Header.Get("Origin") != pageOrigin {
			t.Errorf("the handshake of the Upstream has %v, want the client's with X-Route-Request: rewritten", up.Header)
		}
		s.works()

		id := g.origin.newCase()
		wantProblem(t, g.do(t, p, request{Target: "/rewritten/" + bSession, Header: withCase(id, handshakeFields(wspeer.UpgradeKey, "13")...)}),
			http.StatusServiceUnavailable, "RZ-RT-011")
		if n := len(g.origin.requests(id)); n != 0 {
			t.Errorf("the Upstream saw %d requests of a client that the Policy refused, want none", n)
		}
	})
}

// casePages checks which pages have a session with an Upstream that answers their
// handshake itself. It gets the Origin of every page to judge that by, but for those that
// a cors Policy of the Route does not allow: they get 403 RZ-RT-008 in the place of the
// 101, and the Upstream hears nothing of them. The Policy allows a page what a browser
// would of any other GET: its origin is listed, GET is, and a cookie or a user of the
// browser needs allowCredentials. A page of the origin that the client asked needs no
// permission.
func casePages(t *testing.T, g *sessions) {
	const stranger = "https://evil.conformance.test"
	eachHop(t, func(t *testing.T, p proto, upstream string) {
		// The client asks for this host (wspeer.Open).
		own, other := "http://api.example", "https://api.example"
		if p.isTLS() {
			own, other = other, own
		}
		from := func(origin string) http.Header { return http.Header{"Origin": {origin}} }
		known := func(origins ...string) http.Header { return http.Header{"Cookie": {"session=1"}, "Origin": origins} }
		for _, tt := range []struct {
			name, route string
			header      http.Header
			allowed     string
		}{
			{"any page where no Policy runs", "copied", known(stranger), ""},
			{"no page", "pages", http.Header{"Cookie": {"session=1"}}, ""},
			{"a page that the Policy names", "pages", from(pageOrigin), pageOrigin},
			{"a page with a cookie, which the Policy allows", "members", known(pageOrigin), pageOrigin},
			{"a page of its own origin", "pages", known(own), ""},
			{"a page of its own origin, for another method", "forms", known(own), ""},
		} {
			t.Log(tt.name)
			s := g.open(t, p, "/"+tt.route+"/"+upstream+"/"+bSession, tt.header, nil)
			if got, want := g.origin.only(t, s.id).Header["Origin"], tt.header["Origin"]; !slices.Equal(got, want) {
				t.Errorf("the Upstream gets the Origin %q, want %q", got, want)
			}
			if got := s.header.Get("Access-Control-Allow-Origin"); got != tt.allowed {
				t.Errorf("the 101 of the page allows the origin %q, want %q", got, tt.allowed)
			}
			s.works()
		}
		for _, tt := range []struct {
			name, route string
			header      http.Header
		}{
			{"a page that the Policy does not name", "pages", from(stranger)},
			{"a page with a cookie, which the Policy does not allow", "pages", known(pageOrigin)},
			{"a page with a user, whom the Policy does not allow", "pages", http.Header{"Authorization": {"Basic YTpi"}, "Origin": {pageOrigin}}},
			{"a page that the Policy names for another method", "forms", from(pageOrigin)},
			{"a page of the other scheme", "members", known(other)},
			{"a page without an origin", "members", known("null")},
			{"two origins", "members", known(pageOrigin, own)},
		} {
			t.Log(tt.name)
			s := g.newSession(t)
			s.refused(p, "/"+tt.route+"/"+upstream+"/"+bSession, tt.header)
			if got := g.origin.requests(s.id); len(got) != 0 {
				t.Errorf("the Upstream got %+v", got)
			}
		}
	})
}

// casePageCredential checks the session of a page that sends the key of a Consumer as a
// subprotocol, since its script can set no header field
// (docs/architecture/08-security-and-identity.md "Credentials of a page that opens a
// WebSocket"). The session is that Consumer's, the Upstream is offered the other
// subprotocol alone, and the page needs no more of the cors Policy than one without a
// credential. Without one, or with one that nobody holds, the page gets 401 in the place of
// the 101, and the Upstream hears nothing of it.
func casePageCredential(t *testing.T, g *sessions) {
	offers := func(key string) http.Header {
		return http.Header{"Origin": {pageOrigin}, "Sec-Websocket-Protocol": {"ruralz.credential." + base64.RawURLEncoding.EncodeToString([]byte(key)) + ", chat.v2"}}
	}
	eachHop(t, func(t *testing.T, p proto, upstream string) {
		target := "/signed/" + upstream + "/" + bSession
		s := g.open(t, p, target, offers(g.apiKey), http.Header{"Sec-Websocket-Protocol": {"chat.v2"}})
		if got := g.origin.only(t, s.id).Header["Sec-Websocket-Protocol"]; !slices.Equal(got, []string{"chat.v2"}) {
			t.Errorf("the Upstream is offered the subprotocols %q, want chat.v2 alone", got)
		}
		if got := s.header.Get("Sec-Websocket-Protocol"); got != "chat.v2" || s.header.Get("Access-Control-Allow-Origin") != pageOrigin {
			t.Errorf("the 101 of the page has %v, want one for it that selects chat.v2", s.header)
		}
		s.works()
		s.client.Bye(1000, "")
		if rec := s.wantEnd(both(1000, "")); rec["consumer"] != "alice" {
			t.Errorf("access record %v, want that of a session of alice", rec)
		}
		for _, tt := range []struct {
			name, code string
			header     http.Header
		}{
			{"none", "RZ-AUTH-001", http.Header{"Origin": {pageOrigin}, "Sec-Websocket-Protocol": {"chat.v2"}}},
			{"one that nobody holds", "RZ-AUTH-002", offers("guess-0123456789abcdefghijklmnop")},
		} {
			t.Log(tt.name)
			s := g.newSession(t)
			res := s.ask(p, target, tt.header)
			if s.client != nil {
				t.Fatal("the page has a session")
			}
			body, err := io.ReadAll(res.Body)
			_ = res.Body.Close()
			if err != nil {
				t.Fatal(err)
			}
			wantProblem(t, &response{Proto: res.Proto, Status: res.StatusCode, Header: res.Header, Body: body}, http.StatusUnauthorized, tt.code)
			if got := g.origin.requests(s.id); len(got) != 0 {
				t.Errorf("the Upstream got %+v", got)
			}
		}
	})
}

// handshakeFields returns the fields of an opening handshake with the key and
// the version given, none for "".
func handshakeFields(key, version string) [][2]string {
	h := [][2]string{{"Connection", "Upgrade"}, {"Upgrade", "websocket"}}
	if key != "" {
		h = append(h, [2]string{"Sec-WebSocket-Key", key})
	}
	if version != "" {
		h = append(h, [2]string{"Sec-WebSocket-Version", version})
	}
	return h
}

// caseNoHandshake checks what a websocket Upstream is not asked for: a request
// that is no opening handshake, or none of this protocol. It is refused before
// onRequestHeaders, and gets the response Phases as any generated response.
func caseNoHandshake(t *testing.T, g *sessions) {
	const key = wspeer.UpgradeKey
	for _, tt := range []struct {
		name   string
		protos []proto
		req    request
		status int
		code   string
		// fields are those of the refusal over HTTP/1.1, the one version that
		// has an upgrade.
		fields map[string]string
	}{
		{"a plain request", protos(), request{}, http.StatusUpgradeRequired, "RZ-RT-030", map[string]string{"Upgrade": "websocket", "Connection": "Upgrade"}},
		{"a handshake over HTTP/1.0", h1Protos(), request{HTTP10: true, Header: handshakeFields(key, "13")}, http.StatusUpgradeRequired, "RZ-RT-030", nil},
		{"another version", h1Protos(), request{Header: handshakeFields(key, "8")}, http.StatusUpgradeRequired, "RZ-RT-030", map[string]string{"Sec-Websocket-Version": "13"}},
		{"no version", h1Protos(), request{Header: handshakeFields(key, "")}, http.StatusUpgradeRequired, "RZ-RT-030", map[string]string{"Sec-Websocket-Version": "13"}},
		{"no key", h1Protos(), request{Header: handshakeFields("", "13")}, http.StatusBadRequest, "RZ-RT-017", nil},
		{"a key that is none", h1Protos(), request{Header: handshakeFields("c2hvcnQ=", "13")}, http.StatusBadRequest, "RZ-RT-017", nil},
		{"another method", h1Protos(), request{Method: http.MethodPost, Header: handshakeFields(key, "13")}, http.StatusBadRequest, "RZ-RT-017", nil},
		{"content", h1Protos(), request{Header: handshakeFields(key, "13"), Body: []byte("content")}, http.StatusBadRequest, "RZ-RT-017", nil},
	} {
		t.Run(tt.name, func(t *testing.T) {
			eachProto(t, tt.protos, func(t *testing.T, p proto) {
				req, id := tt.req, g.origin.newCase()
				req.Target, req.Header = "/headers/"+bSession, withCase(id, req.Header...)
				r := g.do(t, p, req)
				wantProblem(t, r, tt.status, tt.code)
				if r.Header.Get("X-Route-Response") != "applied" {
					t.Errorf("the response Phases did not run on the refusal: %v", r.Header)
				}
				for name, want := range tt.fields {
					if !p.isH1() {
						want = ""
					}
					if got := r.Header.Get(name); got != want {
						t.Errorf("the refusal has %s %q, want %q", name, got, want)
					}
				}
				if n := len(g.origin.requests(id)); n != 0 {
					t.Errorf("the Upstream saw %d requests, want none", n)
				}
			})
		})
	}
}

// caseExtendedConnect checks that no session begins on a stream. Over HTTP/2
// (RFC 8441) the Node does not offer it, and a client that asks for one all the
// same breaks the protocol. Over HTTP/3 (RFC 9220) the request matches no Route,
// as any CONNECT.
func caseExtendedConnect(t *testing.T, g *sessions) {
	eachProto(t, h2Protos(), func(t *testing.T, p proto) {
		c, id := g.dialH2(t, p), g.origin.newCase()
		if v, ok := c.settings[http2.SettingEnableConnectProtocol]; ok {
			t.Errorf("the Node sends SETTINGS_ENABLE_CONNECT_PROTOCOL %d, want none", v)
		}
		r := c.roundTrip(guard(t, exchangeGuard), p, request{
			Pseudo: [][2]string{
				{":method", http.MethodConnect},
				{":protocol", "websocket"},
				{":scheme", p.scheme()},
				{":authority", g.addr(p)},
				{":path", "/copied/ws/" + bSession},
			},
			Header: withCase(id, [2]string{"Sec-WebSocket-Version", "13"}),
		})
		if !r.WasReset || r.Reset != http2.ErrCodeProtocol || r.Status != 0 {
			t.Errorf("an extended CONNECT gets %v, want RST_STREAM PROTOCOL_ERROR", r)
		}
		if n := len(g.origin.requests(id)); n != 0 {
			t.Errorf("the Upstream saw %d requests, want none", n)
		}
	})
	eachProto(t, []proto{h3}, func(t *testing.T, p proto) {
		id := g.origin.newCase()
		wantProblem(t, g.do(t, p, request{Header: withCase(id, [2]string{"Sec-WebSocket-Version", "13"}), Pseudo: [][2]string{
			{":method", http.MethodConnect},
			{":protocol", "websocket"},
			{":scheme", p.scheme()},
			{":authority", g.addr(p)},
			{":path", "/copied/ws/" + bSession},
		}}), http.StatusNotFound, "RZ-RT-001")
		if n := len(g.origin.requests(id)); n != 0 {
			t.Errorf("the Upstream saw %d requests, want none", n)
		}
	})
}

// caseNoSession checks an Upstream that answers the handshake otherwise than
// with a 101: its answer is the client's, as that to any request, and so is the
// access record.
func caseNoSession(t *testing.T, g *sessions) {
	eachHop(t, func(t *testing.T, p proto, u string) {
		trace, id := newTraceID(t), g.origin.newCase()
		h := append(handshakeFields(wspeer.UpgradeKey, "13"), [2]string{"Traceparent", "00-" + trace + "-00f067aa0ba902b7-01"})
		r := g.do(t, p, request{Target: "/copied/" + u + "/" + bVia, Header: withCase(id, h...)})
		wantOK(t, r)
		if string(r.Body) != "ok" || r.Header.Get("Via") != "1.1 origin-proxy" || r.Header.Get("Upgrade") != "" {
			t.Errorf("the client gets %v with %v, want the answer of the Upstream", r, r.Header)
		}
		rec := g.record(t, trace)
		if _, counted := rec["messages_in"]; rec["status"] != float64(http.StatusOK) || rec["protocol"] != "http1" || counted {
			t.Errorf("access record %v, want that of an ordinary request", rec)
		}
		g.origin.only(t, id)
	})
}

// caseDial checks that the handshake with an Upstream is a leg of the Route: an
// attempt that fails is retried, with a key of its own, and an Endpoint where
// nobody answers is the problem document of any leg.
func caseDial(t *testing.T, g *sessions) {
	eachProto(t, h1Protos(), func(t *testing.T, p proto) {
		var s *session
		if err := advancing(guard(t, exchangeGuard), g.top, func() error {
			s = g.open(t, p, "/copied/brittle/"+bFlakySession, nil, nil)
			return nil
		}); err != nil {
			t.Fatal(err)
		}
		s.works()
		attempts := g.origin.requests(s.id)
		if len(attempts) != 2 {
			t.Fatalf("the Upstream saw %d attempts, want the 503 and its retry", len(attempts))
		}
		if key := attempts[0].Header.Get("Sec-Websocket-Key"); key == attempts[1].Header.Get("Sec-Websocket-Key") {
			t.Errorf("both attempts have the key %q", key)
		}
		wantProblem(t, g.do(t, p, request{Target: "/copied/nobody/" + bSession, Header: handshakeFields(wspeer.UpgradeKey, "13")}),
			http.StatusBadGateway, "RZ-UP-001")
	})
}

// caseMessages checks that messages of text and of bytes, of every length that a
// frame says in another way and longer than any buffer, pass in both directions
// as they are, and that a fragment goes on before the next one comes.
func caseMessages(t *testing.T, g *sessions) {
	type message struct {
		op      byte
		payload string
	}
	var messages []message
	for _, s := range []string{
		"", "h\u00e9llo, \u4e16\u754c \U0001f44b", strings.Repeat("a", 125), strings.Repeat("b", 126),
		strings.Repeat("\u20ac", 0xffff/3), strings.Repeat("c", 0x10000), strings.Repeat("d", 1<<20),
	} {
		messages = append(messages, message{wspeer.Text, s}, message{wspeer.Binary, s}, message{wspeer.Binary, "\xff\x00" + s})
	}
	eachHop(t, func(t *testing.T, p proto, u string) {
		s := g.open(t, p, "/copied/"+u+"/"+bSession, nil, nil)
		for _, way := range s.ways() {
			from, to := way[0], way[1]
			for _, m := range messages {
				from.Feed(from.Encode(wspeer.Fin|m.op, m.payload))
				if op, payload, _ := to.Message(); op != m.op || string(payload) != m.payload {
					t.Errorf("%v gets a message with the opcode %#x: %s, want %#x: %s", to, op, brief(payload), m.op, brief([]byte(m.payload)))
				}
			}
			from.Send(wspeer.Text, "in ")
			to.Want(wspeer.Text, "in ")
			from.Send(wspeer.Continuation, "")
			from.Send(wspeer.Continuation, "three ")
			to.Want(wspeer.Continuation, "three ")
			from.Send(wspeer.Fin|wspeer.Continuation, "parts")
			to.Want(wspeer.Fin|wspeer.Continuation, "parts")
		}
		s.client.Bye(1000, "")
		wantMessages(t, s.wantEnd(both(1000, "")), len(messages)+1, len(messages)+1)
	})
}

// caseControl checks that pings, pongs and what they carry stay on their hop,
// also between two fragments of a message, which they do not hold up.
func caseControl(t *testing.T, g *sessions) {
	eachHop(t, func(t *testing.T, p proto, u string) {
		s := g.open(t, p, "/copied/"+u+"/"+bSession, nil, nil)
		for _, way := range s.ways() {
			from, to := way[0], way[1]
			from.Send(wspeer.Fin|wspeer.Ping, "between messages")
			from.Want(wspeer.Fin|wspeer.Pong, "between messages")
			from.Send(wspeer.Fin|wspeer.Pong, "unsolicited")
			from.Send(wspeer.Text, "one ")
			to.Want(wspeer.Text, "one ")
			from.Send(wspeer.Fin|wspeer.Ping, "within one")
			from.Want(wspeer.Fin|wspeer.Pong, "within one")
			from.Send(wspeer.Fin|wspeer.Continuation, "message")
			to.Want(wspeer.Fin|wspeer.Continuation, "message")
		}
	})
}

// caseBurst checks two messages, one in each direction at once, that no buffer
// on their way holds and nobody reads at first.
func caseBurst(t *testing.T, g *sessions) {
	const size = 32 << 20
	eachHop(t, func(t *testing.T, p proto, u string) {
		s := g.open(t, p, "/copied/"+u+"/"+bSession, nil, nil)
		var messages [2][]byte
		for i, way := range s.ways() {
			messages[i] = bytes.Repeat([]byte{byte(i), 1, 2, 3, 4, 5, 6}, size/7)
			way[0].Feed(wspeer.Encode(wspeer.Fin|wspeer.Binary, messages[i], way[0].Client()))
		}
		for i, way := range s.ways() {
			if op, got, _ := way[1].Message(); op != wspeer.Binary || !bytes.Equal(got, messages[i]) {
				t.Errorf("%v gets %d bytes with the opcode %#x, want the message of %d bytes that was sent", way[1], len(got), op, len(messages[i]))
			}
		}
	})
}

const (
	// extensionsField is the field two peers agree on extensions with.
	extensionsField = "Sec-Websocket-Extensions"
	// deflateOffer is what a client offers that lets the other side choose.
	deflateOffer = "permessage-deflate; client_max_window_bits"
	// deflateAgreed is what the Node agrees on: neither side keeps anything
	// between two messages.
	deflateAgreed = "permessage-deflate; server_no_context_takeover; client_no_context_takeover"
	// deflatedHello is "Hello", compressed (RFC 7692 section 7.2.3.1).
	deflatedHello = "\xf2\x48\xcd\xc9\xc9\x07\x00"
)

// deflated returns b compressed, as the payload of a message.
func deflated(t testing.TB, b []byte) string {
	t.Helper()
	var out bytes.Buffer
	w, err := flate.NewWriter(&out, flate.BestCompression)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := w.Write(b); err != nil {
		t.Fatal(err)
	}
	if err := w.Flush(); err != nil {
		t.Fatal(err)
	}
	return strings.TrimSuffix(out.String(), "\x00\x00\xff\xff")
}

// caseCompression checks permessage-deflate, on which each hop agrees for
// itself. With an Upstream whose compression is set both do, a message worth it
// goes out compressed, and the cap of a message counts what it decompresses to.
// Without the setting nothing is compressed, whatever the client offers.
func caseCompression(t *testing.T, g *sessions) {
	offer, agreed := http.Header{extensionsField: {"x-conformance, " + deflateOffer}}, http.Header{extensionsField: {deflateAgreed}}
	long := strings.Repeat("a message that repeats itself, ", 1<<10)
	eachProto(t, h1Protos(), func(t *testing.T, p proto) {
		s := g.open(t, p, "/copied/deflated/"+bSession, offer, agreed)
		if got := s.header.Get(extensionsField); got != deflateAgreed {
			t.Errorf("the client is answered the extensions %q, want %q", got, deflateAgreed)
		}
		const offered = "permessage-deflate; client_no_context_takeover; server_no_context_takeover; client_max_window_bits"
		if got := g.origin.only(t, s.id).Header.Get(extensionsField); got != offered {
			t.Errorf("the Upstream is offered the extensions %q, want %q", got, offered)
		}
		for _, way := range s.ways() {
			from, to := way[0], way[1]
			from.Send(wspeer.Fin|wspeer.Compressed|wspeer.Text, deflatedHello)
			to.Want(wspeer.Fin|wspeer.Text, "Hello")
			from.Send(wspeer.Fin|wspeer.Text, long)
			if f := to.Next(); f.First != wspeer.Fin|wspeer.Compressed|wspeer.Text || len(f.Payload) > len(long)/10 {
				t.Errorf("%v gets the frame %v for a message of %d bytes that repeats itself, want it compressed", to, f, len(long))
			}
		}

		plain := g.open(t, p, "/copied/ws/"+bSession, offer, nil)
		if got, ok := plain.header[extensionsField]; ok {
			t.Errorf("the client is answered the extensions %q without compression", got)
		}
		plain.passes(plain.upstream, plain.client, long, long)

		bomb := g.open(t, p, "/marked/deflated/"+bSession, offer, agreed)
		bomb.client.Send(wspeer.Fin|wspeer.Compressed|wspeer.Binary, deflated(t, make([]byte, messageLimit+1)))
		bomb.wantEnd(both(1009, "RZ-RT-013"))
	})
}

// caseMarked checks the messages of a Route whose Plugin reads and replaces
// them, in both directions: whole and one at a time, empty and binary ones as
// well, and a compressed one as what it decompresses to. Under failureMode open a
// message the Plugin traps on goes on as it came.
func caseMarked(t *testing.T, g *sessions) {
	eachHop(t, func(t *testing.T, p proto, u string) {
		s := g.open(t, p, "/marked/"+u+"/"+bSession, nil, nil)
		s.works()
		s.passes(s.client, s.upstream, "", fromClient(""))
		s.client.Send(wspeer.Text, "in ")
		s.client.Send(wspeer.Fin|wspeer.Ping, "")
		s.client.Want(wspeer.Fin|wspeer.Pong, "")
		s.client.Send(wspeer.Fin|wspeer.Continuation, "parts")
		s.upstream.Want(wspeer.Fin|wspeer.Text, fromClient("in parts"))
		s.upstream.Send(wspeer.Fin|wspeer.Binary, "\xff")
		s.client.Want(wspeer.Fin|wspeer.Binary, fromUpstream("\xff"))
		s.client.Bye(1000, "")
		wantMessages(t, s.wantEnd(both(1000, "")), 3, 2)
	})
	eachProto(t, h1Protos(), func(t *testing.T, p proto) {
		s := g.open(t, p, "/marked/deflated/"+bSession, http.Header{extensionsField: {deflateOffer}}, http.Header{extensionsField: {deflateAgreed}})
		s.client.Send(wspeer.Fin|wspeer.Compressed|wspeer.Text, deflatedHello)
		s.upstream.Want(wspeer.Fin|wspeer.Text, fromClient("Hello"))

		s = g.open(t, p, "/open/"+bSession, nil, nil)
		s.passes(s.client, s.upstream, "one", fromClient("one"))
		s.passes(s.client, s.upstream, "trap", "trap")
		s.passes(s.upstream, s.client, "trap", "trap")
		s.passes(s.upstream, s.client, "two", fromUpstream("two"))
		s.client.Bye(1000, "")
		wantMessages(t, s.wantEnd(both(1000, "")), 2, 2)
	})
}

// caseAdmission checks that a Rate Limit and a Quota count a session once, at its
// handshake, whatever passes in it; the one past the limit is refused before the
// Upstream is dialed.
func caseAdmission(t *testing.T, g *sessions) {
	for _, tt := range []struct{ route, code, apiKey string }{
		{"/limited/", "RZ-RL-001", ""},
		{"/quota/", "RZ-RL-003", g.apiKey},
	} {
		t.Run(strings.Trim(tt.route, "/"), func(t *testing.T) {
			for range sessionLimit {
				s := g.open(t, h1, tt.route+bSession, http.Header{"X-Api-Key": {tt.apiKey}}, nil)
				for range 2 * sessionLimit {
					s.works()
				}
			}
			id := g.origin.newCase()
			h := append(handshakeFields(wspeer.UpgradeKey, "13"), [2]string{"X-Api-Key", tt.apiKey})
			wantProblem(t, g.do(t, h1, request{Target: tt.route + bSession, Header: withCase(id, h...)}), http.StatusTooManyRequests, tt.code)
			if n := len(g.origin.requests(id)); n != 0 {
				t.Errorf("the Upstream saw %d handshakes of a refused session, want none", n)
			}
		})
	}
}
