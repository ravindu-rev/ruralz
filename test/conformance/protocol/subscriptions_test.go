// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

//go:build integration

package protocol

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"maps"
	"net/http"
	"net/url"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/ravindu-rev/ruralz/internal/pluginhost/pluginhosttest"
	"github.com/ravindu-rev/ruralz/internal/telemetry/catalog"
	"github.com/ravindu-rev/ruralz/internal/testkit/wspeer"
)

// Documents of the rules of subscriptions.
const (
	subscriptionDoc = "docs/architecture/07-multi-protocol.md#subscriptions"
	eventsAloneDoc  = "docs/architecture/07-multi-protocol.md#clients-of-events-alone"
	silenceDoc      = "docs/architecture/07-multi-protocol.md#silence-toward-a-client"
	sessionWordsDoc = "docs/architecture/07-multi-protocol.md#messages-of-a-session"
	pagesDoc        = "docs/architecture/07-multi-protocol.md#pages-of-other-origins"
)

// The subprotocols of a session of operations. A Node speaks both with a client, and the
// first one, which is the newer one, with a service.
const (
	modernProtocol = "graphql-transport-ws"
	legacyProtocol = "graphql-ws"
)

const (
	// admitted is how many operations the Rate Limit and the Quota of the subscription
	// Bundle admit, a session among them.
	admitted = 3
	// boundedDepth and boundedOperations are the bounds of its Policy bounds.
	boundedDepth      = 2
	boundedOperations = 2
)

// way is how a Node gets the events of a subscription from a service.
type way struct {
	// events says that it asks for an event stream, and not for a connection of
	// graphql-transport-ws.
	events bool
	over   upstream
}

// ways returns every way to a service: a connection on the transports of HTTP/1.1, over
// which its handshake goes, and an event stream on all of them.
func ways() []way {
	var all []way
	for _, u := range upstreams() {
		if u.isH1() {
			all = append(all, way{over: u})
		}
		all = append(all, way{events: true, over: u})
	}
	return all
}

// String names the way; it is also the metadata.name of the Upstream and of the Route
// that has it.
func (w way) String() string {
	if w.events {
		return "events-" + w.over.String()
	}
	return "sockets-" + w.over.String()
}

// spec returns the lines of an Upstream's spec that choose the way.
func (w way) spec() string {
	if w.events {
		return w.over.spec() + "\n  graphql: {subscriptions: sse}"
	}
	return w.over.spec()
}

// eachWay runs f as a subtest for each way that the Node under test has.
func eachWay(t *testing.T, f func(t *testing.T, w way)) {
	t.Helper()
	for _, w := range ways() {
		t.Run(w.String(), func(t *testing.T) {
			w.over.need(t)
			f(t, w)
		})
	}
}

// eventsGuest returns the Plugin of the subscription cases. It reads every result, and
// goes by the last word of its last string: "mark" becomes "seen", behind "stop" the
// subscription ends, and on "trap" the Plugin traps.
func eventsGuest() []byte {
	// n is the local that holds the length of the result, whose last word ends before the
	// three bytes with which the test closes the objects around it.
	const n, message, word = 0, pluginhosttest.Scratch, pluginhosttest.Scratch - uint32(len(eventTail)) - 4
	g := pluginhosttest.NewGuest("chunk_read", "chunk_replace")
	letters := func(s string) []byte {
		return pluginhosttest.Code(g.Str(s), pluginhosttest.Op(pluginhosttest.OpDrop), pluginhosttest.I32Load(0))
	}
	ends := func(s string) []byte {
		return pluginhosttest.Code(pluginhosttest.LocalGet(n), pluginhosttest.I32Load(word), letters(s), pluginhosttest.Op(pluginhosttest.OpI32Eq))
	}
	g.Phase("rz_on_chunk", []pluginhosttest.Locals{{N: 1, Type: pluginhosttest.I32}},
		g.Call("chunk_read", pluginhosttest.Addr(message), pluginhosttest.I32Const(500), pluginhosttest.Addr(message-8)), pluginhosttest.LocalSet(n),
		ends("trap"), pluginhosttest.If(pluginhosttest.BlockEmpty), pluginhosttest.Op(pluginhosttest.OpUnreachable), pluginhosttest.End(),
		ends("mark"), pluginhosttest.If(pluginhosttest.BlockEmpty),
		pluginhosttest.LocalGet(n), letters("seen"), pluginhosttest.I32Store(word),
		pluginhosttest.Check(g.Call("chunk_replace", pluginhosttest.Addr(message), pluginhosttest.LocalGet(n)), 0),
		pluginhosttest.End(),
		// The result is 2, the end of the stream, behind a "stop".
		ends("stop"), pluginhosttest.I32Const(1), pluginhosttest.Op(pluginhosttest.OpI32Shl))
	return g.Encode()
}

// broadcast is a Node on the subscription Bundle.
type broadcast struct {
	*operationNode
	// image is the Plugin of eventsGuest, and apiKey the key of the Consumer.
	image, apiKey string
	// percent is limits.maxLongLivedPercent, its default when 0.
	percent int
	// quiet has the Node say nothing to a client in a silence.
	quiet bool
}

// newBroadcast returns the Node, which has not started, and what its environment has to
// have, or skips the test on a release that serves no GraphQL Routes.
func newBroadcast(t *testing.T) (n *broadcast, env []string) {
	t.Helper()
	node.NeedServed(t, graphQLRoutes())
	n = &broadcast{operationNode: &operationNode{pins: pinned{graphFile(version2): supergraphText(t, version2)}}}
	n.gateway = &gateway{top: newTopology(t, n.pins)}
	n.image, env = pushPlugin(t, n.top, eventsGuest())
	n.apiKey = n.top.Canary()
	return n, env
}

// startBroadcast starts one Node on the subscription Bundle with the origin behind it.
func startBroadcast(t *testing.T) *broadcast {
	t.Helper()
	n, env := newBroadcast(t)
	n.begin(t, env...)
	return n
}

// startQuiet is startBroadcast for a test in which a long time passes at once: nothing but
// what the test is about goes to a client then.
func startQuiet(t *testing.T) *broadcast {
	t.Helper()
	n, env := newBroadcast(t)
	n.quiet = true
	n.begin(t, env...)
	return n
}

// begin starts the Node.
func (n *broadcast) begin(t *testing.T, env ...string) {
	t.Helper()
	n.start(t, n.top, func() []byte { return n.programs("first") }, env...)
}

// behind has the subgraph loans of a Route behind another Upstream.
func behind(lines, upstream string) string {
	return regexp.MustCompile(`upstream: loans-\w+`).ReplaceAllString(lines, "upstream: "+upstream)
}

// programs renders the subscription Bundle: the listeners web and secure; an Upstream for
// each way to a service, by its name, and one for each way to the subgraph loans; and
// the Routes that the cases address, which end in /graphql for the service of the origin:
//
//   - /<way>/graphql passes operations through on each way, and /graph/<way> runs them on
//     the supergraph of version 2, whose subgraph loans has that way;
//   - /limited/ and /quota/ have a Policy that admits as many operations as admitted
//     says, the latter those of the Consumer that has apiKey, and /bounds/ one with the
//     bounds boundedDepth and boundedOperations;
//   - /marked/<way>/ has the Plugin of image under failureMode closed, and /open/<way>/
//     under open;
//   - /pages/ has a cors Policy for the pages of pageOrigin, with credentials;
//   - /masked/<place>/ and /masked/graph/<place> hide what a client may not see: a
//     transform.response Policy on the Route, on the Route under failureMode open, or on
//     the Upstream;
//   - /brief/<way>/ has a timeout of briefTimeout, /mirrored/<way>/ a mirror, /nobody/ an
//     Upstream that nobody answers for, and /held/hold a service that holds each query.
//
// note tells two Revisions apart.
func (n *broadcast) programs(note string) []byte {
	var b graphQLBundle
	limits := fmt.Sprintf("maxChunkBytes: %d", messageLimit)
	if n.percent > 0 {
		limits += fmt.Sprintf(", maxLongLivedPercent: %d", n.percent)
	}
	policies := ""
	if n.quiet {
		policies = "  policies: [{name: quiet}]\n"
	}
	b.gateway("subscriptions\n  labels: {note: "+note+"}", "  limits: {"+limits+"}\n"+policies+n.telemetry)
	fmt.Fprintf(&b.text, `---
apiVersion: ruralz/v1alpha1
kind: Plugin
metadata: {name: results}
spec: {image: %q, abi: ruralz.plugin.v1, phases: [onChunk], capabilities: [stream.read, stream.write]}
---
apiVersion: ruralz/v1alpha1
kind: Policy
metadata: {name: mark}
spec: {type: plugin, plugin: results, failureMode: closed, config: {}}
---
apiVersion: ruralz/v1alpha1
kind: Policy
metadata: {name: mark-open}
spec: {type: plugin, plugin: results, failureMode: open, config: {}}
---
apiVersion: ruralz/v1alpha1
kind: Consumer
metadata: {name: alice}
spec:
  credentials:
    apiKeys: [{name: primary, hash: %q}]
  quotas: [{name: daily, unit: requests, limit: %d, window: 24h}]
`, n.image, apiKeyHash(n.apiKey), admitted)
	b.policy("few", "ratelimit", fmt.Sprintf("{limits: [{requests: %d, window: 24h}]}", admitted))
	b.policy("quiet", "validation.graphql", "{keepAlive: 0s}")
	b.policy("api-key", "auth.api-key", "{header: x-api-key}")
	b.policy("daily", "quota", "{consumerQuota: daily}")
	b.policy("bounds", "validation.graphql", fmt.Sprintf("{maxDepth: %d, maxSessionOperations: %d}", boundedDepth, boundedOperations))
	b.policy("pages", "cors", "{allowOrigins: ["+pageOrigin+"], allowMethods: [GET, POST], allowCredentials: true}")
	const names, dues = `{replace: [{path: data.product.name, pattern: ".*", replacement: hidden}]}`, `{replace: [{path: "data.overdue.*.due", pattern: ".*", replacement: hidden}]}`
	b.policy("names", "transform.response", names)
	b.policy("names-open", "transform.response", names+"\n  failureMode: open")
	b.policy("dues", "transform.response", dues)
	b.policy("dues-open", "transform.response", dues+"\n  failureMode: open")

	for name := range n.origin.library {
		b.upstream(name+"-h1", "graphql", n.origin.addr(upH1), once)
	}
	graph := n.onGraph(graphFile(version2), upH1, "")
	service := func(w way) string { return "path: {exact: /" + w.String() + "/graphql}" }
	for _, w := range ways() {
		if !w.over.served() {
			continue
		}
		b.upstream(w.String(), "graphql", n.origin.addr(w.over), once+w.spec())
		b.upstream("loans-"+w.String(), "graphql", n.origin.addr(w.over), once+w.spec())
		b.route(w.String(), service(w), toUpstream(w.String()))
		b.route("graph-"+w.String(), "path: {exact: /graph/"+w.String()+"}", behind(graph, "loans-"+w.String()))
	}
	for _, w := range []way{{over: upH1}, {events: true, over: upH1}} {
		b.route("marked-"+w.String(), "path: {exact: /marked/"+w.String()+"/graphql}", toUpstream(w.String()), "mark")
		b.route("open-"+w.String(), "path: {exact: /open/"+w.String()+"/graphql}", toUpstream(w.String()), "mark-open")
		b.route("brief-"+w.String(), "path: {exact: /brief/"+w.String()+"/graphql}", toUpstream(w.String())+"  timeout: "+briefTimeout.String()+"\n")
		b.route("mirrored-"+w.String(), "path: {exact: /mirrored/"+w.String()+"/graphql}", toUpstream(w.String())+mirroredTo("events-h2"))
	}
	for name, policies := range map[string][]string{"limited": {"few"}, "quota": {"api-key", "daily"}, "bounds": {"bounds"}, "pages": {"pages"}} {
		b.route(name, "path: {exact: /"+name+"/graphql}", toUpstream("sockets-h1"), policies...)
	}
	b.upstream("nobody", "graphql", nobodyAddress, once)
	b.route("nobody", "path: {exact: /nobody/graphql}", toUpstream("nobody"))
	b.route("held", "path: {exact: /held/"+bHold+"}", toUpstream("sockets-h1"))

	b.upstream("masked", "graphql", n.origin.addr(upH1), once+"\n  policies: [{name: names}]")
	b.upstream("loans-masked", "graphql", n.origin.addr(upH1), once+"\n  policies: [{name: dues}]")
	b.route("masked-route", "path: {exact: /masked/route/graphql}", toUpstream("sockets-h1"), "names")
	b.route("masked-open", "path: {exact: /masked/open/graphql}", toUpstream("sockets-h1"), "names-open")
	b.route("masked-upstream", "path: {exact: /masked/upstream/graphql}", toUpstream("masked"))
	b.route("masked-graph-route", "path: {exact: /masked/graph/route}", graph, "dues")
	b.route("masked-graph-open", "path: {exact: /masked/graph/open}", graph, "dues-open")
	b.route("masked-graph-upstream", "path: {exact: /masked/graph/upstream}", behind(graph, "loans-masked"))
	return []byte(b.text.String())
}

// The subscription of the cases, which a client sends with a comment and an operation
// beside it, as a service gets it.
const (
	newsText = "# as it comes\nsubscription News($of: ID!) {\n  news(of: $of) { id, title }\n}\nquery Other { a }"
	newsSent = "subscription News($of:ID!){news(of:$of){id title}}"
)

// eventTail closes the objects of a result of newsOf behind its last string.
const eventTail = `"}}}`

// asksNews returns the request for the news of a topic with the document given.
func asksNews(document, of string) string {
	return operationBody(document, `"operationName":"News"`, `"variables":{"of":`+quoted(of)+`}`)
}

// newsOf returns a result of that request with this title.
func newsOf(title string) string { return `{"data":{"news":{"id":"1","title":"` + title + eventTail }

// newsLines is one with line breaks between its tokens.
const newsLines = "{\"data\":\n{\"news\":\r\n{\"id\":\"2\",\"title\":\"on many lines\"}}}"

// reads returns newsLines as the Node has it of a service: the lines of data of an event
// are one text with one line feed between them.
func (w way) reads() string {
	if w.events {
		return strings.ReplaceAll(newsLines, "\r\n", "\n")
	}
	return newsLines
}

// services are the services that a Node asks for the subscriptions of one case, each of
// which the test plays.
type services struct {
	t  testing.TB
	o  *origin
	id string
	// sockets has the server of each subscription that comes over a connection, and taken
	// counts the subscriptions that services have.
	sockets <-chan *wspeer.Peer
	taken   int
}

// newServices returns the services of case id.
func (n *operationNode) newServices(t testing.TB, id string) *services {
	t.Helper()
	return &services{t: t, o: n.origin, id: id, sockets: n.origin.expectSessions(t, id, http.Header{"Sec-Websocket-Protocol": {modernProtocol}})}
}

// publisher is the service of one subscription.
type publisher struct {
	of *services
	// peer is its end of the connection, nil for an event stream.
	peer *wspeer.Peer
	// request is what opened the subscription, and operation the request for it.
	request   seen
	operation string
}

// take has a service take the next subscription, which comes the way w: it opens the
// event stream, or it acknowledges the connection and reads the operation.
func (s *services) take(w way) *publisher {
	s.t.Helper()
	p := s.reached(w)
	if !w.events {
		p.accepts()
	}
	return p
}

// reached waits for the service that the next subscription reaches: it has opened the
// event stream, or it has read the first message on the connection.
func (s *services) reached(w way) *publisher {
	s.t.Helper()
	ctx := guard(s.t, exchangeGuard)
	var all []seen
	if err := s.o.wait(ctx, func() bool {
		all = slices.DeleteFunc(slices.Clone(s.o.seen[s.id]), func(r seen) bool { return !r.subscribes() })
		return len(all) > s.taken
	}); err != nil {
		s.t.Fatalf("the services got %d subscriptions of %s, want another one: %v", s.taken, s.id, err)
	}
	p := &publisher{of: s, request: all[s.taken]}
	s.taken++
	if w.events {
		p.operation = string(p.request.Body)
		return p
	}
	select {
	case p.peer = <-s.sockets:
	case <-ctx.Done():
		s.t.Fatalf("the subscription of %s has no connection: %+v", s.id, p.request)
	}
	p.peer.Want(wspeer.Fin|wspeer.Text, said("connection_init", "", ""))
	return p
}

// accepts has the service acknowledge the connection and read the operation.
func (p *publisher) accepts() {
	p.of.t.Helper()
	p.says(said("connection_ack", "", ""))
	f := p.peer.Next()
	operation, ok := strings.CutPrefix(string(f.Payload), `{"id":"1","type":"subscribe","payload":`)
	if !ok || f.First != wspeer.Fin|wspeer.Text {
		p.of.t.Fatalf("the service got the frame %v, want the operation", f)
	}
	p.operation = strings.TrimSuffix(operation, "}")
}

// says sends a message on the connection.
func (p *publisher) says(message string) {
	p.of.t.Helper()
	p.peer.Send(wspeer.Fin|wspeer.Text, message)
}

// does has the event stream go on with this piece.
func (p *publisher) does(next piece) {
	p.of.t.Helper()
	if err := p.of.o.send(guard(p.of.t, exchangeGuard), p.of.id, next); err != nil {
		p.of.t.Fatal(err)
	}
}

// gives sends an event.
func (p *publisher) gives(result string) {
	p.of.t.Helper()
	if p.peer != nil {
		p.says(said("next", "1", result))
		return
	}
	p.does(piece{text: eventOf(result)})
}

// completes ends the subscription in good order.
func (p *publisher) completes() {
	p.of.t.Helper()
	if p.peer != nil {
		p.says(said("complete", "1", ""))
		p.peer.WantGoodbye(1000, "")
		return
	}
	p.does(piece{text: lastResult, end: true})
}

// breaks has the connection or the stream end in the middle.
func (p *publisher) breaks() {
	p.of.t.Helper()
	if p.peer != nil {
		p.peer.Leave()
		return
	}
	p.does(piece{cut: true})
}

// released waits until the service knows that nobody waits for its events any more.
func (p *publisher) released() {
	p.of.t.Helper()
	if p.peer != nil {
		p.peer.Want(wspeer.Fin|wspeer.Text, said("complete", "1", ""))
		p.peer.WantGoodbye(1000, "")
		return
	}
	if err := p.of.o.waitHeld(guard(p.of.t, exchangeGuard), p.of.id, 0); err != nil {
		p.of.t.Errorf("the request for the events goes on: %v", err)
	}
}

// said returns the message of a session with the type typ, for the operation id and with
// the payload, "" for a message without one. Everybody writes the members in this order.
func said(typ, id, payload string) string {
	out := "{"
	if id != "" {
		out += `"id":` + quoted(id) + `,`
	}
	out += `"type":` + quoted(typ)
	if payload != "" {
		out += `,"payload":` + payload
	}
	return out + "}"
}

// eventOf returns the event of an event stream that has a result, with a line of data for
// each line of it, and lastResult is the one that ends the operation.
func eventOf(result string) string {
	return "event: next\ndata: " + strings.Join(regexp.MustCompile("\r\n|\r|\n").Split(result, -1), "\ndata: ") + "\n\n"
}

const lastResult = "event: complete\ndata:\n\n"

// guest is the client of a session of operations, whose part the test plays.
type guest struct {
	*session
	// speaks is its subprotocol, "" for none.
	speaks string
	// told and heard are how many messages passed in each direction, and services has
	// those of its subscriptions.
	told, heard int
	services    *services
}

// arrive has a client open a session on target over p, which offers the subprotocols given
// and has the fields of header in its handshake.
func (n *operationNode) arrive(t testing.TB, p proto, offers, target string, header http.Header) *guest {
	t.Helper()
	g := &guest{session: n.newSession(t), speaks: offers}
	g.services = n.newServices(t, g.id)
	h := maps.Clone(header)
	if h == nil {
		h = http.Header{}
	}
	if offers != "" {
		h["Sec-Websocket-Protocol"] = []string{offers}
	}
	if res := g.ask(p, target, h); g.client == nil {
		body, _ := io.ReadAll(res.Body)
		_ = res.Body.Close()
		t.Fatalf("GET %s over %v opens no session: %d %q", target, p, res.StatusCode, body)
	}
	return g
}

// meet is arrive for a client whose connection is acknowledged.
func (n *operationNode) meet(t testing.TB, p proto, speaks, target string, header http.Header) *guest {
	t.Helper()
	g := n.arrive(t, p, speaks, target, header)
	g.tells(said("connection_init", "", ""))
	g.hears(said("connection_ack", "", ""))
	return g
}

// tells sends a message.
func (g *guest) tells(message string) {
	g.t.Helper()
	g.client.Send(wspeer.Fin|wspeer.Text, message)
	g.told++
}

// next returns the next message that the client gets.
func (g *guest) next() string {
	g.t.Helper()
	op, text, _ := g.client.Message()
	if op != wspeer.Text {
		g.t.Fatalf("the client gets a message with the opcode %#x: %s, want text", op, brief(text))
	}
	g.heard++
	return string(text)
}

// hears checks the next message.
func (g *guest) hears(message string) {
	g.t.Helper()
	if got := g.next(); got != message {
		g.t.Fatalf("the client gets %s, want %s", brief([]byte(got)), brief([]byte(message)))
	}
}

// word returns the type of a message in the protocol of the session.
func (g *guest) word(modern, legacy string) string {
	if g.speaks == legacyProtocol {
		return legacy
	}
	return modern
}

// begins asks for the operation id with the request given, and drops lets go of it.
func (g *guest) begins(id, request string) {
	g.t.Helper()
	g.tells(said(g.word("subscribe", "start"), id, request))
}

func (g *guest) drops(id string) {
	g.t.Helper()
	g.tells(said(g.word("complete", "stop"), id, ""))
}

// gets checks that the next message is a result of the operation id, and completes that
// it says that this is over.
func (g *guest) gets(id, result string) {
	g.t.Helper()
	g.hears(said(g.word("next", "data"), id, result))
}

func (g *guest) completes(id string) {
	g.t.Helper()
	g.hears(said("complete", id, ""))
}

// denied checks that the next message ends the operation id with one error that has this
// code, and returns the message of that.
func (g *guest) denied(id, code string) string {
	g.t.Helper()
	text := g.next()
	var (
		m struct {
			ID, Type string
			Payload  json.RawMessage
		}
		list = make([]struct {
			Message    string
			Extensions struct{ Code string }
		}, 1)
	)
	err := json.Unmarshal([]byte(text), &m)
	if err == nil {
		if g.speaks == legacyProtocol {
			err = json.Unmarshal(m.Payload, &list[0])
		} else {
			err = json.Unmarshal(m.Payload, &list)
		}
	}
	if err != nil || m.ID != id || m.Type != "error" || len(list) != 1 || list[0].Extensions.Code != code || list[0].Message == "" {
		g.t.Fatalf("the client gets %s (%v), want the error %s of the operation %s", text, err, code, id)
	}
	return list[0].Message
}

// leaves ends the session in good order, and returns its access record.
func (g *guest) leaves() map[string]any {
	g.t.Helper()
	g.client.Bye(1000, "")
	return g.ends(1000, "", "")
}

// ends checks that the Node closes the session with the close code and the reason, and
// that the access record has both that and the RZ code rz.
func (g *guest) ends(code int, reason, rz string) map[string]any {
	g.t.Helper()
	g.client.WantGoodbye(code, reason)
	g.client.WantEnd()
	return g.recorded(code, rz)
}

// recorded waits for the access record of the session, checks it, and returns it.
func (g *guest) recorded(status int, rz string) map[string]any {
	g.t.Helper()
	rec := g.g.record(g.t, g.trace)
	got, _ := rec["code"].(string)
	if rec["status"] != float64(status) || got != rz || rec["protocol"] != "graphql" {
		g.t.Errorf("access record %v, want that of a session of operations which ended with %d %q", rec, status, rz)
	}
	wantMessages(g.t, rec, g.told, g.heard)
	return rec
}

// subscriber is the client of a subscription over Server-Sent Events.
type subscriber struct {
	*eventStream
	// ctx bounds what it waits for.
	ctx      func() context.Context
	trace    string
	services *services
}

// follow has a client ask for a subscription with r over p.
func (n *operationNode) follow(t testing.TB, p proto, r request) *subscriber {
	t.Helper()
	s := &subscriber{trace: newTraceID(t), ctx: func() context.Context { return guard(t, exchangeGuard) }}
	id := n.origin.newCase()
	s.services = n.newServices(t, id)
	r.Header = withCase(id, append(slices.Clone(r.Header), [2]string{"Traceparent", "00-" + s.trace + "-00f067aa0ba902b7-01"})...)
	s.eventStream = n.startStream(s.ctx(), t, p, r)
	s.id = id
	return s
}

// posted and got are the requests for a subscription over Server-Sent Events: a POST with
// the operation as JSON, and a GET with it in the query string.
func posted(target, body string, header ...[2]string) request {
	return request{Method: http.MethodPost, Target: target, Header: append([][2]string{{"Content-Type", jsonType}, {"Accept", eventStreamType}}, header...), Body: []byte(body)}
}

func queried(target, document, name, variables string, header ...[2]string) request {
	q := url.Values{"query": {document}, "operationName": {name}, "variables": {variables}}
	return request{Target: target + "?" + q.Encode(), Header: append([][2]string{{"Accept", eventStreamType + ", */*;q=0.1"}}, header...)}
}

// opens waits for the header section of the response, which is the Node's own.
func (s *subscriber) opens() {
	s.t.Helper()
	s.begun(s.ctx())
	h := s.header
	if s.status != http.StatusOK || h.Get("Content-Type") != eventStreamType || h.Get("Cache-Control") != "no-store" || h.Get("Vary") != "Accept" ||
		h.Get(originHeader) != "" || h["Content-Length"] != nil {
		s.t.Fatalf("%v: %d %v %s, want an event stream of the Node", s, s.status, h, s.rest(s.ctx()))
	}
}

// gets checks that the next event has this result.
func (s *subscriber) gets(result string) {
	s.t.Helper()
	s.want(s.ctx(), eventOf(result))
}

// completes checks that the next event says that the operation is over and that nothing
// comes behind it, and returns the access record. The response ends once the service of
// the operation has said its goodbye.
func (s *subscriber) completes(results int) map[string]any {
	s.t.Helper()
	s.wantEnd(s.ctx(), lastResult)
	return s.recorded(results)
}

// fails checks that the stream ends with an error event that has this code, as completes
// does.
func (s *subscriber) fails(code string, results int) {
	s.t.Helper()
	s.wantError(s.ctx(), code)
	if rec := s.recorded(results); rec["code"] != code {
		s.t.Errorf("access record %v, want the code %s", rec, code)
	}
}

// recorded waits for the access record of the stream, checks it, and returns it.
func (s *subscriber) recorded(results int) map[string]any {
	s.t.Helper()
	rec := s.g.record(s.t, s.trace)
	if rec["status"] != float64(http.StatusOK) || rec["protocol"] != "sse" || rec["messages_out"] != float64(results) {
		s.t.Errorf("access record %v, want that of an event stream with %d results", rec, results)
	}
	return rec
}

// TestSubscriptions checks the subscriptions of clients, over sessions and over event
// streams, on Routes to one graphql Upstream and on Routes with a supergraph
// (docs/architecture/07-multi-protocol.md "Subscriptions"), against one Node whose clock
// stands still but for the cases that say so. How a subscription and a session end is in
// TestSubscriptionEnds and the tests behind it.
func TestSubscriptions(t *testing.T) {
	t.Parallel()
	n := startBroadcast(t)
	for _, c := range []struct {
		rule, doc string
		run       func(t *testing.T, n *broadcast)
	}{
		{"operations on a session", subscriptionDoc, caseSessionOperations},
		{"a subscription over Server-Sent Events", subscriptionDoc, caseServerSentSubscription},
		{"other operations over Server-Sent Events", eventsAloneDoc, caseServerSentAnswers},
		{"an event for several subgraphs", subscriptionDoc, caseFederatedSubscription},
		{"clients with the same subscription", subscriptionDoc, caseSubscribersApart},
		{"the messages of graphql-transport-ws", sessionWordsDoc, caseModernWords},
		{"the messages of graphql-ws", sessionWordsDoc, caseLegacyWords},
		{"a silence toward a client", silenceDoc, caseSilence},
		{"an operation that is refused", subscriptionDoc, caseOperationDenied},
		{"the Rate Limit and the Quota of an operation", subscriptionDoc, caseOperationAdmission},
		{"the bounds of a session", subscriptionDoc, caseSessionBounds},
		{"the cap of an event", subscriptionDoc, caseEventCap},
		{"onChunk runs per result", subscriptionDoc, caseResultsMarked},
		{"a field that a Policy hides", subscriptionDoc, caseMaskedAnswers},
		{"mirrors of the operations on a session", routesDoc + "#mirroring", caseMirroredSession},
		{"the pages of other origins", pagesDoc, caseOtherPages},
	} {
		t.Run(c.rule, func(t *testing.T) {
			t.Logf("rule: %s, %s", c.doc, c.rule)
			c.run(t, n)
		})
	}
	n.wantNothingHeld(t)
}

// wantNothingHeld checks that the Node is through with every request: it holds no
// snapshot and no buffer for one.
func (n *operationNode) wantNothingHeld(t *testing.T) {
	t.Helper()
	wantNoPins(t, n.gateway)
	if held, err := n.metrics(guard(t, exchangeGuard), t).Value(catalog.NodeBufferedBytes, nil); err != nil || held != 0 {
		t.Errorf("the Node still holds %v bytes of its buffers, %v", held, err)
	}
}

// eachSession runs f as a subtest for each client protocol that opens sessions, each
// subprotocol, and each way to a service.
func eachSession(t *testing.T, f func(t *testing.T, p proto, speaks string, w way)) {
	t.Helper()
	eachProto(t, h1Protos(), func(t *testing.T, p proto) {
		for _, speaks := range []string{modernProtocol, legacyProtocol} {
			t.Run(speaks, func(t *testing.T) {
				eachWay(t, func(t *testing.T, w way) { f(t, p, speaks, w) })
			})
		}
	})
}

// caseSessionOperations follows a session on each hop: the Node answers the handshake
// itself, in the protocol that the client offers. A query goes on as a POST of its own
// with the fields of the handshake, and has one result. A subscription opens a connection
// or an event stream of its own, with the one operation that runs, in the canonical text;
// its events pass as they are, until either side ends it. The access record has the
// session, with the messages in each direction.
func caseSessionOperations(t *testing.T, n *broadcast) {
	eachSession(t, func(t *testing.T, p proto, speaks string, w way) {
		target := "/" + w.String() + "/" + bGraphQL
		g := n.meet(t, p, speaks, target+"?debug=1", http.Header{"X-Tenant": {"acme"}})
		if got := g.header.Get("Sec-Websocket-Protocol"); got != speaks || g.header.Get(originHeader) != "" {
			t.Errorf("the 101 of the client has the fields %v, want one of the Node for %s", g.header, speaks)
		}
		const query = "query Get($id: ID!) { product(id: $id) { id, name } } query Other { a }"
		want := operationSeen{Query: "query Get($id:ID!){product(id:$id){id name}}", OperationName: "Get", Variables: json.RawMessage(`{"id":"7"}`)}
		g.begins("a", operationBody(query, `"operationName":"Get"`, `"variables":{ "id" : "7" }`))
		g.gets("a", want.result())
		g.completes("a")
		s := n.origin.only(t, g.id)
		if sent := operationBody(want.Query, `"operationName":"Get"`, `"variables":{"id":"7"}`); s.Upstream != w.over || s.Method != http.MethodPost || s.RequestURI != target || string(s.Body) != sent ||
			s.Header.Get("Content-Type") != jsonType || s.Header.Get("X-Tenant") != "acme" || s.Header.Get("Sec-Websocket-Key") != "" || s.Header.Get("Sec-Websocket-Protocol") != "" {
			t.Errorf("the service got %s %s over %v with %s and the fields %v, want a POST of %s", s.Method, s.RequestURI, s.Upstream, s.Body, s.Header, sent)
		}

		g.begins("b", asksNews(newsText, "tea"))
		news := g.services.take(w)
		if r := news.request; news.operation != asksNews(newsSent, "tea") || r.Upstream != w.over || r.RequestURI != target || r.Header.Get("X-Tenant") != "acme" {
			t.Errorf("the service got %s %s over %v with %s and the fields %v, want the subscription", r.Method, r.RequestURI, r.Upstream, news.operation, r.Header)
		}
		news.gives(newsOf("one"))
		g.gets("b", newsOf("one"))
		news.gives(newsLines)
		g.gets("b", w.reads())
		news.completes()
		g.completes("b")

		g.begins("b", asksNews(newsText, "coffee"))
		news = g.services.take(w)
		news.gives(newsOf("two"))
		g.gets("b", newsOf("two"))
		g.drops("b")
		news.released()
		g.begins("b", operationBody("{ me }"))
		g.gets("b", operationSeen{Query: "query{me}"}.result())
		g.completes("b")
		if rec := g.leaves(); rec["route"] != w.String() || rec["upstream"] != w.String() {
			t.Errorf("access record %v, want one with the Upstream of the last operation", rec)
		}
	})
}

// caseServerSentSubscription checks a subscription over Server-Sent Events, in a POST and
// in a GET, on each client protocol and way: the client gets a header section of the
// Node's, each result as an event of one line, and the event that ends the operation.
// Where the client goes, so does the request to the service.
func caseServerSentSubscription(t *testing.T, n *broadcast) {
	eachProto(t, protos(), func(t *testing.T, p proto) {
		eachWay(t, func(t *testing.T, w way) {
			target := "/" + w.String() + "/" + bGraphQL
			for how, r := range map[string]request{
				"POST": posted(target, asksNews(newsText, "tea"), [2]string{"X-Tenant", "acme"}),
				"GET":  queried(target, newsText, "News", `{ "of" : "tea" }`, [2]string{"X-Tenant", "acme"}),
			} {
				t.Log(how)
				c := n.follow(t, p, r)
				news := c.services.take(w)
				if r := news.request; news.operation != asksNews(newsSent, "tea") || r.Upstream != w.over || r.RequestURI != target || r.Header.Get("X-Tenant") != "acme" {
					t.Errorf("the service got %s %s over %v with %s and the fields %v, want the subscription", r.Method, r.RequestURI, r.Upstream, news.operation, r.Header)
				}
				c.opens()
				news.gives(newsOf("one"))
				c.gets(newsOf("one"))
				news.gives(newsLines)
				c.gets(strings.NewReplacer("\r", " ", "\n", " ").Replace(w.reads()))
				if how == "POST" {
					news.completes()
					if rec := c.completes(2); rec["route"] != w.String() || rec["upstream"] != w.String() || rec["endpoint"] != n.origin.addr(w.over) {
						t.Errorf("access record %v, want one with the Upstream", rec)
					}
					continue
				}
				c.leave()
				news.released()
				c.recorded(2)
			}
		})
	})
}

// caseServerSentAnswers checks a client that takes nothing but an event stream and asks for
// something else than a subscription, on a Route to one Upstream and on a supergraph. What
// GraphQL answers, the result of a query or a mutation or a refusal, is what a client of JSON
// gets, as one event with status 200. The service is asked for JSON. What a Policy denies,
// and a leg that fails, is the response of any other client.
func caseServerSentAnswers(t *testing.T, n *broadcast) {
	const (
		service, graph, bounds = "/sockets-h1/" + bGraphQL, "/graph/sockets-h1", "/bounds/" + bGraphQL
		accept                 = resultType + ", " + jsonType + ";q=0.9"
	)
	eachProto(t, protos(), func(t *testing.T, p proto) {
		for _, c := range []struct{ what, target, document string }{
			{"a query", service, "query { me }"},
			{"a mutation", service, "mutation { pay }"},
			{"a query on a supergraph", graph, "{ overdue { id due } }"},
			{"a mutation on a supergraph", graph, `mutation { lend(isbn: "2", to: "p1") { id } }`},
		} {
			t.Log(c.what)
			plain := n.ask(t, p, c.target, operationBody(c.document))
			if plain.Status != http.StatusOK || !json.Valid(plain.Body) || !bytes.Contains(plain.Body, []byte(`"data"`)) {
				t.Fatalf("response %v, want a result", plain)
			}
			requests := []request{posted(c.target, operationBody(c.document))}
			if !strings.HasPrefix(c.document, "mutation") {
				requests = append(requests, request{Target: c.target + "?query=" + url.QueryEscape(c.document), Header: [][2]string{{"Accept", eventStreamType}}})
			}
			for _, r := range requests {
				s := n.follow(t, p, r)
				s.begun(s.ctx())
				// The fields for caches are those of the result, the age of an answer taken off.
				if h := s.header; s.status != http.StatusOK || h.Get("Content-Type") != eventStreamType || h.Get("Vary") != "Accept" || !strings.HasPrefix(h.Get("Cache-Control"), "max-age=") || h["Content-Length"] != nil {
					t.Fatalf("%v: %d %v %s, want an event stream", s, s.status, h, s.rest(s.ctx()))
				}
				s.gets(string(plain.Body))
				s.completes(1)
				for _, asked := range n.origin.requests(s.id) {
					if got := asked.Header.Get("Accept"); got != accept {
						t.Errorf("the service is asked for %q, want %q", got, accept)
					}
				}
			}
		}

		for _, r := range []struct{ what, target, body, code string }{
			{"a document that does not parse", service, operationBody("{me"), "RZ-RT-033"},
			{"a body that is no JSON", service, "{me}", "RZ-RT-028"},
			{"a bound of the Policy", bounds, operationBody("{a{a{a}}}"), "RZ-RT-033"},
			{"a hash that nobody knows", service, "{" + persistedBy(hashOf("{nobody}")) + "}", "PERSISTED_QUERY_NOT_FOUND"},
			{"a field that there is not", graph, operationBody("{ shelves }"), "RZ-RT-033"},
			{"a value past the limit", graph, operationBody("query($n: Int) { books(take: $n) { title } }", `"variables":{"n":5000}`), "RZ-RT-033"},
		} {
			t.Log(r.what)
			id := n.origin.newCase()
			wantErrorEvents(t, n.do(t, p, posted(r.target, r.body, [2]string{caseHeader, id})), r.code)
			if got := n.origin.requests(id); len(got) != 0 {
				t.Errorf("a service got %+v", got)
			}
		}
		wantProblem(t, n.do(t, p, posted("/nobody/"+bGraphQL, operationBody("{me}"))), http.StatusBadGateway, "RZ-UP-001")
	})
}

// caseFederatedSubscription checks a subscription on a supergraph, over sessions and over
// event streams: the subgraph that has it is asked for the events, and for each of them
// the others add what they have. Where one of these is down, the event has null and an
// error in the place of that, and the next one is whole again.
func caseFederatedSubscription(t *testing.T, n *broadcast) {
	const (
		document = "subscription Lent { lent { id book { title } borrower { name } } }"
		event    = `{"data":{"lent":{"id":"l1","book":{"__typename":"Book","isbn":"1"},"borrower":{"__typename":"Person","id":"p2"}}}}`
		whole    = `{"data":{"lent":{"id":"l1","book":{"title":"Notes"},"borrower":{"name":"Grace"}}}}`
		partly   = `{"errors":[{"message":"a subgraph answered with an error","path":["lent","borrower"],"extensions":{"code":"RZ-UP-011"}}],"data":{"lent":{"id":"l1","book":{"title":"Notes"},"borrower":{"name":null}}}}`
	)
	fails := [2]string{subgraphField, "people=" + serviceFlaky}
	// asked checks what the services got: the events of loans, and one request to each of the
	// others for each event.
	asked := func(t *testing.T, id string, news *publisher) {
		t.Helper()
		if r := news.request; r.RequestURI != "/library/loans" || strings.Contains(news.operation, "title") || strings.Contains(news.operation, "name}") {
			t.Errorf("loans got %s with %s, want a subscription to what it has", r.RequestURI, news.operation)
		}
		got := strings.Fields(n.asked(id))
		slices.Sort(got[1:])
		if want := []string{"loans", "books", "books", "people", "people"}; !slices.Equal(got, want) {
			t.Errorf("asked %q, want %q", got, want)
		}
	}
	eachWay(t, func(t *testing.T, w way) {
		target := "/graph/" + w.String()
		for _, speaks := range []string{modernProtocol, legacyProtocol} {
			g := n.meet(t, h1, speaks, target, http.Header{fails[0]: {fails[1]}})
			g.begins("a", operationBody(document))
			news := g.services.take(w)
			news.gives(event)
			g.gets("a", partly)
			news.gives(event)
			g.gets("a", whole)
			news.completes()
			g.completes("a")
			asked(t, g.id, news)
			g.begins("b", operationBody(`{ book(isbn: "1") { title rating } }`))
			g.gets("b", `{"data":{"book":{"title":"Notes","rating":4.5}}}`)
			g.completes("b")
			g.leaves()
		}
		eachProto(t, protos(), func(t *testing.T, p proto) {
			c := n.follow(t, p, posted(target, operationBody(document), fails))
			news := c.services.take(w)
			c.opens()
			news.gives(event)
			c.gets(partly)
			news.gives(event)
			c.gets(whole)
			news.completes()
			c.completes(2)
			asked(t, c.id, news)
		})
	})
}

// caseSubscribersApart checks clients that ask for the same subscription at the same
// time, over sessions, over event streams, and twice on one session: each has a
// connection or an event stream of its own at the service, and its own events alone.
func caseSubscribersApart(t *testing.T, n *broadcast) {
	body := asksNews(newsText, "tea")
	eachWay(t, func(t *testing.T, w way) {
		target := "/" + w.String() + "/" + bGraphQL
		one, two := n.meet(t, h1, modernProtocol, target, nil), n.meet(t, h1TLS, legacyProtocol, target, nil)
		three := n.follow(t, servedProtos()[len(servedProtos())-1], posted(target, body))
		one.begins("a", body)
		two.begins("a", body)
		of := []*publisher{one.services.take(w), two.services.take(w), three.services.take(w)}
		three.opens()
		for i := range 3 {
			for j, news := range of {
				news.gives(newsOf(fmt.Sprintf("%d of %d", i, j)))
			}
		}
		for i := range 3 {
			one.gets("a", newsOf(fmt.Sprintf("%d of 0", i)))
			two.gets("a", newsOf(fmt.Sprintf("%d of 1", i)))
			three.gets(newsOf(fmt.Sprintf("%d of 2", i)))
		}
		of[0].completes()
		one.completes("a")
		of[1].gives(newsOf("alone"))
		two.gets("a", newsOf("alone"))
		of[2].gives(newsOf("alone"))
		three.gets(newsOf("alone"))
		two.drops("a")
		of[1].released()
		of[2].completes()
		three.completes(4)
		if w.events {
			return
		}
		one.begins("b", body)
		first := one.services.take(w)
		one.begins("c", body)
		second := one.services.take(w)
		second.gives(newsOf("of c"))
		one.gets("c", newsOf("of c"))
		first.gives(newsOf("of b"))
		one.gets("b", newsOf("of b"))
		first.completes()
		one.completes("b")
		second.completes()
		one.completes("c")
	})
}

// firstWay is that of the cases that depend on no other one.
func firstWay() way { return way{over: upH1} }

// caseModernWords checks what a client of graphql-transport-ws may say beside its
// operations, and the close code for each thing that it may not. What it says of itself
// in connection_init goes to nobody.
func caseModernWords(t *testing.T, n *broadcast) {
	const target = "/sockets-h1/" + bGraphQL
	eachProto(t, h1Protos(), func(t *testing.T, p proto) {
		g := n.arrive(t, p, "chat, "+modernProtocol+", "+legacyProtocol, target, nil)
		if got := g.header.Get("Sec-Websocket-Protocol"); got != modernProtocol {
			t.Fatalf("the Node speaks %q, want %s, which the client names first of the two", got, modernProtocol)
		}
		g.tells(said("ping", "", `{"at":1}`))
		g.hears(said("pong", "", `{"at":1}`))
		value := n.top.Canary()
		g.tells(said("connection_init", "", `{"authorization":`+quoted(value)+`}`))
		g.hears(said("connection_ack", "", ""))
		g.tells(said("pong", "", ""))
		g.client.Send(wspeer.Fin|wspeer.Ping, "between messages")
		g.client.Want(wspeer.Fin|wspeer.Pong, "between messages")
		g.drops("nobody")
		g.begins("a", asksNews(newsText, "tea"))
		news := g.services.take(firstWay())
		if b, err := json.Marshal(news.request.Header); err != nil || strings.Contains(string(b), value) {
			t.Errorf("the service got what the client said of itself: %s, %v", b, err)
		}
		news.gives(newsOf("one"))
		g.gets("a", newsOf("one"))
		g.drops("a")
		news.released()
		g.leaves()

		begun := []string{said("connection_init", "", "")}
		for _, c := range []struct {
			name   string
			says   []string
			code   int
			reason string
		}{
			{"no JSON", []string{"ping"}, 4400, "the message is not strict JSON"},
			{"a member twice", []string{`{"type":"ping","type":"pong"}`}, 4400, "the message is not strict JSON"},
			{"a member of an operation twice", append(begun, said("subscribe", "a", `{"query":"{me}","query":"{all}"}`)), 4400, "the message is not strict JSON"},
			{"a type that there is not", append(begun, said("hello", "", "")), 4400, "a client sends no message of this type"},
			{"a message of the older protocol", append(begun, said("start", "a", operationBody("{me}"))), 4400, "a client sends no message of this type"},
			{"an operation without an id", append(begun, said("subscribe", "", operationBody("{me}"))), 4400, "the message has no id of an operation"},
			{"an operation without a payload", append(begun, said("subscribe", "a", "")), 4400, "the payload of the message is no object"},
			{"an operation before the connection is acknowledged", []string{said("subscribe", "a", operationBody("{me}"))}, 4401, "Unauthorized"},
			{"connection_init again", append(begun, begun...), 4429, "Too many initialisation requests"},
			{"the id of an operation that goes on", append(begun, said("subscribe", "a", asksNews(newsText, "tea")), said("subscribe", "a", operationBody("{me}"))), 4409, "Subscriber for a already exists"},
		} {
			t.Log(c.name)
			g := n.arrive(t, p, modernProtocol, target, nil)
			var news *publisher
			for i, m := range c.says {
				g.tells(m)
				switch {
				case i == 0 && m == begun[0]:
					g.hears(said("connection_ack", "", ""))
				case i == 1 && len(c.says) > 2:
					news = g.services.take(firstWay())
				}
			}
			g.client.WantGoodbye(c.code, c.reason)
			if news != nil {
				news.released()
			}
			g.client.WantEnd()
			g.recorded(c.code, "")
		}
	})
	eachProto(t, h1Protos(), func(t *testing.T, p proto) {
		for _, offers := range []string{"", "chat"} {
			g := n.arrive(t, p, offers, target, nil)
			if got, ok := g.header["Sec-Websocket-Protocol"]; ok {
				t.Errorf("a client that offers %q gets the subprotocol %q", offers, got)
			}
			g.ends(4406, "Subprotocol not acceptable", "")
		}
	})
	t.Run("no connection_init in time", func(t *testing.T) {
		needsTestClock(t)
		late, older := n.arrive(t, h1, modernProtocol, target, nil), n.arrive(t, h1TLS, legacyProtocol, target, nil)
		// The Node counts the time once it answers a client.
		late.tells(said("ping", "", ""))
		late.hears(said("pong", "", ""))
		if err := n.top.Advance(guard(t, exchangeGuard), initWait); err != nil {
			t.Fatal(err)
		}
		late.ends(4408, "Connection initialisation timeout", "")
		older.begins("a", operationBody("{me}"))
		older.gets("a", operationSeen{Query: "query{me}"}.result())
		older.completes("a")
		older.leaves()
	})
}

// initWait is how long a client of graphql-transport-ws has for its connection_init.
const initWait = 3 * time.Second

// caseLegacyWords checks what a client of graphql-ws may say: an operation needs no
// connection_init, one with the id of another one takes its place, and what the protocol
// does not know gets an error and leaves the session.
func caseLegacyWords(t *testing.T, n *broadcast) {
	const target = "/sockets-h1/" + bGraphQL
	mistake := func(text string) string { return `{"message":` + quoted(text) + `}` }
	eachProto(t, h1Protos(), func(t *testing.T, p proto) {
		g := n.arrive(t, p, legacyProtocol+", "+modernProtocol, target, nil)
		if got := g.header.Get("Sec-Websocket-Protocol"); got != legacyProtocol {
			t.Fatalf("the Node speaks %q, want %s, which the client names first", got, legacyProtocol)
		}
		g.speaks = legacyProtocol
		g.begins("a", asksNews(newsText, "tea"))
		first := g.services.take(firstWay())
		first.gives(newsOf("one"))
		g.gets("a", newsOf("one"))
		for range 2 {
			g.tells(said("connection_init", "", `{"token":"x"}`))
			g.hears(said("connection_ack", "", ""))
		}
		for _, c := range []struct{ says, hears string }{
			{"start", said("connection_error", "", mistake("the message is not strict JSON"))},
			{said("ping", "", ""), said("connection_error", "", mistake("a client sends no message of this type"))},
			{said("subscribe", "b", operationBody("{me}")), said("error", "b", mistake("a client sends no message of this type"))},
			{said("start", "", operationBody("{me}")), said("connection_error", "", mistake("the message has no id of an operation"))},
			{said("start", "b", ""), said("error", "b", mistake("the payload of the message is no object"))},
		} {
			g.tells(c.says)
			g.hears(c.hears)
		}
		g.begins("a", asksNews(newsText, "coffee"))
		first.released()
		second := g.services.take(firstWay())
		if want := asksNews(newsSent, "coffee"); second.operation != want {
			t.Errorf("the service got %s, want %s", second.operation, want)
		}
		second.gives(newsOf("two"))
		g.gets("a", newsOf("two"))
		g.tells(said("connection_terminate", "", ""))
		second.released()
		g.ends(1000, "", "")
	})
}

// caseSilence checks clients of subscriptions without an event for a while, on a Route to
// one Upstream and on a supergraph: 15 seconds behind the last message that it got, a session
// of graphql-transport-ws gets a ping, whose pong is no operation, and an event stream a
// comment. A session of graphql-ws gets a ka then, and from there on one in each interval.
func caseSilence(t *testing.T, n *broadcast) {
	needsTestClock(t)
	const every = 15 * time.Second
	for _, r := range []struct{ of, target, operation, event string }{
		{"one Upstream", "/sockets-h1/" + bGraphQL, asksNews(newsText, "tea"), newsOf("one")},
		{"a supergraph", "/graph/sockets-h1", operationBody("subscription { lent { id } }"), `{"data":{"lent":{"id":"l1"}}}`},
	} {
		t.Run(r.of, func(t *testing.T) {
			var (
				guests    []*guest
				followers []*subscriber
				services  []*publisher
			)
			for _, p := range h1Protos() {
				for _, speaks := range []string{modernProtocol, legacyProtocol} {
					g := n.meet(t, p, speaks, r.target, nil)
					g.begins("a", r.operation)
					guests, services = append(guests, g), append(services, g.services.take(firstWay()))
				}
			}
			for _, p := range servedProtos() {
				c := n.follow(t, p, posted(r.target, r.operation))
				followers, services = append(followers, c), append(services, c.services.take(firstWay()))
				c.opens()
			}
			event := func() {
				for _, s := range services {
					s.gives(r.event)
				}
				for _, g := range guests {
					g.gets("a", r.event)
				}
				for _, c := range followers {
					c.gets(r.event)
				}
			}
			passes := func(d time.Duration) {
				if err := n.top.Advance(guard(t, exchangeGuard), d); err != nil {
					t.Fatal(err)
				}
			}
			silent := func() {
				for _, g := range guests {
					g.hears(said(g.word("ping", "ka"), "", ""))
					if g.speaks == modernProtocol {
						g.tells(said("pong", "", ""))
					}
				}
				for _, c := range followers {
					c.want(c.ctx(), ":\n\n")
				}
			}
			event()
			passes(every)
			silent()
			passes(every - 5*time.Second)
			event()
			passes(5 * time.Second)
			for _, g := range guests {
				if g.speaks == legacyProtocol {
					g.hears(said("ka", "", ""))
				}
			}
			event()
			passes(every)
			silent()
			for _, s := range services {
				s.completes()
			}
			for _, g := range guests {
				g.completes("a")
				g.leaves()
			}
			for _, c := range followers {
				c.completes(3)
			}
		})
	}
}

// caseOperationDenied checks operations that a check of the Route refuses: each ends with
// an error of its own, which says why, and no service gets anything of it, while a
// subscription on the same session goes on. Over Server-Sent Events a refused subscription
// is one event with the error, and for a client that takes a result as well the 400 of any
// operation.
func caseOperationDenied(t *testing.T, n *broadcast) {
	const target = "/bounds/" + bGraphQL
	deep := "{" + strings.Repeat("a{", boundedDepth) + "a" + strings.Repeat("}", boundedDepth) + "}"
	eachProto(t, h1Protos(), func(t *testing.T, p proto) {
		for _, speaks := range []string{modernProtocol, legacyProtocol} {
			g := n.meet(t, p, speaks, target, nil)
			g.begins("a", asksNews(newsText, "tea"))
			news := g.services.take(firstWay())
			for id, c := range map[string]struct{ request, code string }{
				"a query past the depth":          {operationBody(deep), "RZ-RT-033"},
				"a subscription past the depth":   {operationBody("subscription " + deep), "RZ-RT-033"},
				"a document that does not parse":  {operationBody("{me"), "RZ-RT-033"},
				"a request without an operation":  {"{}", "RZ-RT-033"},
				"two operations without a choice": {operationBody("query A{a}query B{b}"), "RZ-RT-033"},
			} {
				g.begins(id, c.request)
				g.denied(id, c.code)
				news.gives(newsOf("beside " + id))
				g.gets("a", newsOf("beside "+id))
			}
			news.completes()
			g.completes("a")
			if got := n.origin.requests(g.id); len(got) != 1 {
				t.Errorf("the service got %d requests, want the subscription alone", len(got))
			}
			g.leaves()
		}
	})
	eachProto(t, protos(), func(t *testing.T, p proto) {
		id := n.origin.newCase()
		r := posted(target, operationBody("subscription "+deep), [2]string{caseHeader, id})
		wantErrorEvents(t, n.do(t, p, r), "RZ-RT-033")
		for _, document := range []string{"subscription " + deep, "mutation{pay}"} {
			r = queried(target, document, "", "{}", [2]string{caseHeader, id})
			wantOperationError(t, n.do(t, p, r), http.StatusBadRequest, "RZ-RT-033", jsonType)
		}
		if got := n.origin.requests(id); len(got) != 0 {
			t.Errorf("the service got %+v", got)
		}
	})
}

// caseOperationAdmission checks that the Rate Limit and the Quota of a Route count each
// operation of a session, beside the session itself: the one past the limit gets the error
// of a refused request, and a subscription that is there goes on. What a Quota charges for
// an operation that another check refuses, it gives back.
func caseOperationAdmission(t *testing.T, n *broadcast) {
	for _, c := range []struct {
		route, code, apiKey string
		refunds             bool
	}{
		{"limited", "RZ-RL-001", "", false},
		{"quota", "RZ-RL-003", n.apiKey, true},
	} {
		t.Run(c.route, func(t *testing.T) {
			target := "/" + c.route + "/" + bGraphQL
			g := n.meet(t, h1, modernProtocol, target, http.Header{"X-Api-Key": {c.apiKey}})
			g.begins("a", asksNews(newsText, "tea"))
			news := g.services.take(firstWay())
			if c.refunds {
				g.begins("refused", operationBody("{me"))
				g.denied("refused", "RZ-RT-033")
			}
			// The session and the subscription are the first two.
			for i := 2; i < admitted; i++ {
				g.begins("b", operationBody("{me}"))
				g.gets("b", operationSeen{Query: "query{me}"}.result())
				g.completes("b")
			}
			for _, request := range []string{operationBody("{me}"), asksNews(newsText, "coffee")} {
				g.begins("c", request)
				g.denied("c", c.code)
			}
			news.gives(newsOf("one"))
			g.gets("a", newsOf("one"))
			if got := n.origin.requests(g.id); len(got) != admitted-1 {
				t.Errorf("the service got %d requests, want %d", len(got), admitted-1)
			}
			r := n.do(t, h1, posted(target, asksNews(newsText, "tea"), [2]string{"X-Api-Key", c.apiKey}))
			wantProblem(t, r, http.StatusTooManyRequests, c.code)
			news.completes()
			g.completes("a")
			g.leaves()
		})
	}
}

// caseSessionBounds checks what a client may have on one session: 20 operations at once
// and 10 new ones in a second, or what a Policy says. One past a bound gets an error, and
// the others go on; once one is over, or the second is, the next one may begin.
func caseSessionBounds(t *testing.T, n *broadcast) {
	needsTestClock(t)
	const inSecond, atOnce = 10, 20
	g := n.meet(t, h1, modernProtocol, "/sockets-h1/"+bGraphQL, nil)
	news := map[string]*publisher{}
	begin := func(id string) {
		g.begins(id, asksNews(newsText, id))
		news[id] = g.services.take(firstWay())
	}
	refused := func(want string) {
		t.Helper()
		g.begins("more", asksNews(newsText, "more"))
		if got := g.denied("more", "RZ-RT-033"); !strings.Contains(got, want) {
			t.Errorf("the operation past the bound gets the error %q, want one that says %q", got, want)
		}
	}
	for i := range atOnce {
		if i == inSecond {
			refused(strconv.Itoa(inSecond) + " operations in a second")
			if err := n.top.Advance(guard(t, exchangeGuard), time.Second); err != nil {
				t.Fatal(err)
			}
		}
		begin(strconv.Itoa(i))
	}
	if err := n.top.Advance(guard(t, exchangeGuard), time.Second); err != nil {
		t.Fatal(err)
	}
	refused(strconv.Itoa(atOnce) + " operations")
	for id, s := range news {
		s.gives(newsOf("for " + id))
		g.gets(id, newsOf("for "+id))
	}
	news["0"].completes()
	g.completes("0")
	delete(news, "0")
	begin("more")
	g.client.Bye(1000, "")
	for _, s := range news {
		s.released()
	}
	g.ends(1000, "", "")

	g = n.meet(t, h1TLS, legacyProtocol, "/bounds/"+bGraphQL, nil)
	news = map[string]*publisher{}
	for i := range boundedOperations {
		begin(strconv.Itoa(i))
	}
	refused(strconv.Itoa(boundedOperations) + " operations")
	g.drops("0")
	begin("more")
	g.client.Bye(1000, "")
	for _, s := range news {
		s.released()
	}
	g.ends(1000, "", "")
}

// caseEventCap checks how long an event may be on each way: one of limits.maxChunkBytes
// passes, and one with a byte more ends the operation with RZ-RT-013, on a session, which
// goes on, and as the error event of a stream.
func caseEventCap(t *testing.T, n *broadcast) {
	eachWay(t, func(t *testing.T, w way) {
		empty := said("next", "1", newsOf(""))
		if w.events {
			empty = eventOf(newsOf(""))
		}
		title := strings.Repeat("x", messageLimit-len(empty))
		target := "/" + w.String() + "/" + bGraphQL
		over := func(news *publisher) {
			news.gives(newsOf(title + "x"))
			if w.events {
				news.released()
				return
			}
			news.peer.WantGoodbye(1009, "")
		}
		for _, speaks := range []string{modernProtocol, legacyProtocol} {
			g := n.meet(t, h1, speaks, target, nil)
			g.begins("a", asksNews(newsText, "tea"))
			news := g.services.take(w)
			news.gives(newsOf(title))
			g.gets("a", newsOf(title))
			over(news)
			g.denied("a", "RZ-RT-013")
			g.begins("a", operationBody("{me}"))
			g.gets("a", operationSeen{Query: "query{me}"}.result())
			g.completes("a")
			g.leaves()
		}
		eachProto(t, protos(), func(t *testing.T, p proto) {
			c := n.follow(t, p, posted(target, asksNews(newsText, "tea")))
			news := c.services.take(w)
			c.opens()
			news.gives(newsOf(title))
			c.gets(newsOf(title))
			over(news)
			c.fails("RZ-RT-013", 1)
		})
	})
}

// caseResultsMarked checks a Plugin in onChunk: it gets each event of a subscription and
// the one result of a query, whole and alone, and the client what it leaves. It ends a
// subscription as if its service had completed it. One that traps ends the operation under
// failureMode closed, and passes the result as it came under open.
func caseResultsMarked(t *testing.T, n *broadcast) {
	for _, w := range []way{firstWay(), {events: true, over: upH1}} {
		t.Run(w.String(), func(t *testing.T) {
			marked, open := "/marked/"+w.String()+"/"+bGraphQL, "/open/"+w.String()+"/"+bGraphQL
			for _, speaks := range []string{modernProtocol, legacyProtocol} {
				g := n.meet(t, h1, speaks, marked, nil)
				g.begins("a", operationBody("query Remark{me}", `"operationName":"Remark"`))
				g.gets("a", strings.Replace(operationSeen{Query: "query Remark{me}", OperationName: "Remark"}.result(), `"operationName":"Remark"`, `"operationName":"Reseen"`, 1))
				g.completes("a")
				for _, last := range []string{"stop", "trap"} {
					g.begins("a", asksNews(newsText, "tea"))
					news := g.services.take(w)
					for range 2 {
						news.gives(newsOf("one mark"))
						g.gets("a", newsOf("one seen"))
					}
					news.gives(newsOf("a " + last))
					if last == "stop" {
						g.gets("a", newsOf("a stop"))
						g.completes("a")
					} else {
						g.denied("a", "RZ-PLG-001")
					}
					news.released()
				}
				g.leaves()

				g = n.meet(t, h1, speaks, open, nil)
				g.begins("a", asksNews(newsText, "tea"))
				news := g.services.take(w)
				news.gives(newsOf("a trap"))
				g.gets("a", newsOf("a trap"))
				news.gives(newsOf("a mark"))
				g.gets("a", newsOf("a seen"))
				news.completes()
				g.completes("a")
				g.leaves()
			}
			eachProto(t, protos(), func(t *testing.T, p proto) {
				for _, last := range []string{"stop", "trap"} {
					c := n.follow(t, p, posted(marked, asksNews(newsText, "tea")))
					news := c.services.take(w)
					c.opens()
					news.gives(newsOf("one mark"))
					c.gets(newsOf("one seen"))
					news.gives(newsOf("a " + last))
					if last == "stop" {
						c.gets(newsOf("a stop"))
						news.released()
						c.completes(2)
					} else {
						// The record counts the event that the Policy got, too.
						news.released()
						c.fails("RZ-PLG-001", 2)
					}
				}
			})
		})
	}
}

// caseMaskedAnswers checks Policies that hide a field of an answer, on the Route and on
// the Upstream, of one service and of a subgraph: no form in which a client can ask has the
// field. Over HTTP and on a session a query gets the word in its place. A subscription has
// no response body for such a Policy, so it is refused before a service hears of it, with
// the error of a Policy that cannot decide. Under failureMode open it goes on without the
// Policy, as any request does.
func caseMaskedAnswers(t *testing.T, n *broadcast) {
	for _, c := range []struct {
		// routes are the targets, each with whether the Policy fails open.
		routes                      map[string]bool
		query, secret, subscription string
	}{
		{
			map[string]bool{"/masked/route/" + bGraphQL: false, "/masked/open/" + bGraphQL: true, "/masked/upstream/" + bGraphQL: false},
			"query All{product{name}}", "Tea", newsText,
		},
		{
			map[string]bool{"/masked/graph/route": false, "/masked/graph/open": true, "/masked/graph/upstream": false},
			"query All{overdue{id due}}", "2026-10-01", "subscription News{lent{id due}}",
		},
	} {
		hidden := func(t *testing.T, how, answer string) {
			t.Helper()
			if strings.Contains(answer, c.secret) || !strings.Contains(answer, `"hidden"`) {
				t.Errorf("%s: the client gets %s, want the word in the place of the field", how, answer)
			}
		}
		by := persistedBy(hashOf(c.query))
		forms := map[string]string{"the document": operationBody(c.query), "the document with its hash": operationBody(c.query, by), "the hash alone": "{" + by + "}"}
		for target, open := range c.routes {
			t.Run(strings.Trim(target, "/"), func(t *testing.T) {
				eachProto(t, protos(), func(t *testing.T, p proto) {
					for _, how := range []string{"the document", "the document with its hash", "the hash alone"} {
						for _, accept := range []string{jsonType, resultType, eventStreamType} {
							r := n.ask(t, p, target, forms[how], [2]string{"Accept", accept})
							if r.Status != http.StatusOK {
								t.Fatalf("%s for %s: response %v", how, accept, r)
							}
							hidden(t, how+" for "+accept, string(r.Body))
						}
					}
					r := n.do(t, p, request{Target: target + "?query=" + url.QueryEscape(c.query)})
					hidden(t, "a GET", string(r.Body))
				})
				for _, speaks := range []string{modernProtocol, legacyProtocol} {
					g := n.meet(t, h1, speaks, target, nil)
					for how, request := range forms {
						g.begins(how, request)
						hidden(t, how+" on a session of "+speaks, g.next())
						g.completes(how)
					}
					if g.leaves(); open {
						continue
					}
					g = n.meet(t, h1, speaks, target, nil)
					g.begins("a", operationBody(c.subscription, `"operationName":"News"`))
					g.denied("a", "RZ-RT-012")
					g.leaves()
					if got := n.origin.requests(g.id); len(got) != 0 {
						t.Errorf("a service got %+v for a subscription that is refused", got)
					}
				}
				if open {
					g := n.meet(t, h1, modernProtocol, target, nil)
					g.begins("a", operationBody(c.subscription, `"operationName":"News"`))
					news := g.services.take(firstWay())
					news.completes()
					g.completes("a")
					g.leaves()
					return
				}
				eachProto(t, protos(), func(t *testing.T, p proto) {
					id := n.origin.newCase()
					for _, r := range []request{
						posted(target, operationBody(c.subscription, `"operationName":"News"`), [2]string{caseHeader, id}),
						queried(target, c.subscription, "News", "{}", [2]string{caseHeader, id}),
					} {
						wantProblem(t, n.do(t, p, r), http.StatusBadGateway, "RZ-RT-012")
					}
					if got := n.origin.requests(id); len(got) != 0 {
						t.Errorf("a service got %+v for a subscription that is refused", got)
					}
				})
			})
		}
	}
}

// caseOtherPages checks which pages open a session of operations, for which the Node
// answers the handshake itself: those of the origin that the client asked, and of another
// one those that a cors Policy lets read the answer, a cookie included. A page that may
// not have one gets 403 RZ-RT-008 in the place of the 101, and nothing of it goes on.
func caseOtherPages(t *testing.T, n *broadcast) {
	const (
		plain, pages = "/sockets-h1/" + bGraphQL, "/pages/" + bGraphQL
		stranger     = "https://evil.conformance.test"
	)
	cookie := http.Header{"Cookie": {"session=1"}}
	from := func(origins ...string) http.Header {
		h := maps.Clone(cookie)
		h["Origin"] = origins
		return h
	}
	eachProto(t, h1Protos(), func(t *testing.T, p proto) {
		// The client asks for this host (wspeer.Open).
		const host = "://api.example"
		own, other := "http"+host, "https"+host
		if p.isTLS() {
			own, other = other, own
		}
		for _, c := range []struct {
			name, target string
			header       http.Header
		}{
			{"no page", plain, cookie},
			{"a page of its own origin", plain, from(own)},
			{"a page that the Policy names", pages, from(pageOrigin)},
			{"a page of its own origin beside that", pages, from(own)},
		} {
			t.Log(c.name)
			g := n.meet(t, p, modernProtocol, c.target, c.header)
			g.begins("a", operationBody("{me}"))
			g.gets("a", operationSeen{Query: "query{me}"}.result())
			g.completes("a")
			g.leaves()
		}
		for _, c := range []struct {
			name, target string
			header       http.Header
		}{
			{"a page of another origin", plain, from(pageOrigin)},
			{"a page that the Policy does not name", pages, from(stranger)},
			{"a page of the other scheme", plain, from(other)},
			{"a page without an origin", pages, from("null")},
			{"two origins", pages, from(pageOrigin, own)},
		} {
			t.Log(c.name)
			s := n.newSession(t)
			h := maps.Clone(c.header)
			h["Sec-Websocket-Protocol"] = []string{modernProtocol}
			s.refused(p, c.target, h)
			if got := n.origin.requests(s.id); len(got) != 0 {
				t.Errorf("the service got %+v", got)
			}
		}
	})
}
