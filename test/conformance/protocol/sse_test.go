// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

//go:build integration

package protocol

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/quic-go/quic-go"
	"github.com/quic-go/quic-go/http3"
	"github.com/quic-go/quic-go/qlog"
	"golang.org/x/net/http2"

	"github.com/ravindu-rev/ruralz/internal/gateway/admin"
	"github.com/ravindu-rev/ruralz/internal/gateway/handler"
	"github.com/ravindu-rev/ruralz/internal/milestone"
	"github.com/ravindu-rev/ruralz/internal/pluginhost/pluginhosttest"
	"github.com/ravindu-rev/ruralz/internal/telemetry/catalog"
	"github.com/ravindu-rev/ruralz/internal/testkit/promtext"
	"github.com/ravindu-rev/ruralz/internal/testkit/topology"
)

// sseDoc is the document of the event stream rules.
const sseDoc = "docs/architecture/07-multi-protocol.md#server-sent-events"

// gatewayTimeDoc is the document of the time that a Node adds to a request.
const gatewayTimeDoc = "docs/architecture/10-observability.md#gateway-added-time"

// eventStreams returns the item whose release serves event streams.
func eventStreams() milestone.Item { return milestone.Item{Milestone: 3, Track: milestone.AI} }

const (
	// eventLimit is limits.maxChunkBytes and limits.maxResponseBodyBytes of
	// the event stream Bundle.
	eventLimit = 64 << 10
	// liveTimeout is the timeout of its Routes, longer than any case.
	liveTimeout = time.Hour
	// briefTimeout is the timeout of its Routes under /brief/, shorter than
	// the window of one write to the client, so that a case which moves the
	// Node clock by it cuts no write still under way.
	briefTimeout = 20 * time.Second
	// collectionWindow is how long the Node reuses one collection of its
	// metrics (docs/architecture/10-observability.md "Observability
	// principles").
	collectionWindow = time.Second
	// eventMark is the line the Policy mark puts in front of each event.
	eventMark = `: {"mark":"1"}` + "\n"
)

// streamsBundle renders the Bundle of the event stream cases: the listeners
// web and secure, the second with http3; the origin transports as Upstreams
// h1, h1tls, h2, h2c and h3, those the Node under test reaches, without
// retries; and the Routes
//
//   - /copied/<transport>/, whose events no Policy reads;
//   - /marked/<transport>/ with the Policy mark, whose Plugin of image runs on
//     every event: it puts eventMark in front of it, and ends the stream
//     behind one whose data ends in "stop";
//   - /gated/ with a response-body gate, which writes "two" for "one";
//   - /brief/copied/ and /brief/marked/, the first two over h1 with a timeout
//     of briefTimeout.
//
// percent is limits.maxLongLivedPercent, its default when 0.
func streamsBundle(o *origin, image string, percent int) []byte {
	var b strings.Builder
	fmt.Fprintf(&b, `apiVersion: ruralz/v1alpha1
kind: Gateway
metadata:
  name: streams
spec:
  admin:
    port: 9901
  listeners:
    - name: web
      protocol: http
      port: 8080
    - name: secure
      protocol: https
      port: 8443%s
      tls:
        certificates:
          - name: main
            certificate: {secretRef: {provider: file, name: /etc/ruralz/tls/main.crt}}
            privateKey: {secretRef: {provider: file, name: /etc/ruralz/tls/main.key}}
  limits:
    maxResponseBodyBytes: 64Ki
    maxChunkBytes: 64Ki
`, http3Lines())
	if percent > 0 {
		fmt.Fprintf(&b, "    maxLongLivedPercent: %d\n", percent)
	}
	fmt.Fprintf(&b, `---
apiVersion: ruralz/v1alpha1
kind: Plugin
metadata: {name: mark}
spec:
  image: "%s"
  abi: ruralz.plugin.v1
  phases: [onChunk]
  capabilities: [stream.read, stream.write]
---
apiVersion: ruralz/v1alpha1
kind: Policy
metadata: {name: mark}
spec:
  type: plugin
  plugin: mark
  failureMode: closed
  config: {mark: "1"}
---
apiVersion: ruralz/v1alpha1
kind: Policy
metadata: {name: gate}
spec:
  type: transform.response
  config:
    replace: [{pattern: one, replacement: two, literal: true}]
`, image)
	route := func(name, prefix string, u upstream, policy string, timeout time.Duration) {
		fmt.Fprintf(&b, "---\napiVersion: ruralz/v1alpha1\nkind: Route\nmetadata:\n  name: %s\nspec:\n  match:\n    path: {prefix: %s}\n  timeout: %s\n", name, prefix, timeout)
		if policy != "" {
			fmt.Fprintf(&b, "  policies:\n    - name: %s\n", policy)
		}
		fmt.Fprintf(&b, "  upstreams:\n    - name: %s\n", u)
	}
	for _, u := range upstreams() {
		if !u.served() {
			continue
		}
		fmt.Fprintf(&b, `---
apiVersion: ruralz/v1alpha1
kind: Upstream
metadata:
  name: %s
spec:
  protocol: http
  connectTimeout: %s
  endpoints:
    - address: "%s"
  retries:
    attempts: 0%s
`, u, originConnectTimeout, o.addr(u), u.spec())
		route("copied-"+u.String(), "/copied/"+u.String()+"/", u, "", liveTimeout)
		route("marked-"+u.String(), "/marked/"+u.String()+"/", u, "mark", liveTimeout)
	}
	route("gated", "/gated/", upH1, "gate", liveTimeout)
	route("brief-copied", "/brief/copied/", upH1, "", briefTimeout)
	route("brief-marked", "/brief/marked/", upH1, "mark", briefTimeout)
	return []byte(b.String())
}

// startStreams starts one Node on the event stream Bundle with the origin
// behind it, or skips the test on a release that serves no event streams.
func startStreams(t *testing.T, percent int) *gateway {
	t.Helper()
	node.NeedServed(t, eventStreams())
	top := newTopology(t)
	o := startOrigin(t, top)
	image, trust := pushPlugin(t, top, pluginhosttest.EventMarker())
	cert, key, err := top.ServerCertificate()
	if err != nil {
		t.Fatal(err)
	}
	nodes, err := top.AddNodes(t.Context(), 1, topology.NodeOptions{
		Bundle:  streamsBundle(o, image, percent),
		Secrets: map[string][]byte{refMainCert: cert, refMainKey: key},
		Env:     trust,
	})
	if err != nil {
		t.Fatal(err)
	}
	return &gateway{top: top, node: nodes[0], origin: o, tls: top.ClientTLS()}
}

// eventStream is an event stream a client reads as it arrives, on a
// connection of its own, and the origin's side of it.
type eventStream struct {
	t testing.TB
	g *gateway
	p proto
	// method and target name the request, and id the case under which the origin
	// feeds the stream, if it does.
	method, target, id string
	status             int
	header             http.Header

	// h1, h2 or h3 is the connection, on the HTTP/2 stream, str the HTTP/3
	// one, and body the body of an HTTP/1.1 response.
	h1   *h1Conn
	h2   *h2Conn
	h3   *h3Conn
	on   uint32
	str  *h3Stream
	body io.Reader
	// got holds what arrived and no check took yet, and end why nothing more
	// does: io.EOF behind a whole response.
	got []byte
	end error
	// goAways are the codes of the GOAWAY frames that arrived on HTTP/2.
	goAways []http2.ErrCode
}

// errReset ends an HTTP/2 or HTTP/3 stream the server reset, and errGone one
// whose connection ended first.
var (
	errReset = errors.New("the server reset the stream")
	errGone  = errors.New("the connection ended")
)

// openEvents sends a GET for target over p, which the origin answers with the
// event stream of a new case, and returns once the header section of the
// response is in.
func (g *gateway) openEvents(ctx context.Context, t testing.TB, p proto, target string, header ...[2]string) *eventStream {
	t.Helper()
	id := g.origin.newCase()
	s := g.openStream(ctx, t, p, request{Target: target, Header: withCase(id, header...)})
	s.id = id
	return s
}

// openStream sends req over p and returns once the header section of the response
// is in, whose content the test reads as it arrives.
func (g *gateway) openStream(ctx context.Context, t testing.TB, p proto, req request) *eventStream {
	t.Helper()
	s := g.startStream(ctx, t, p, req)
	s.begun(ctx)
	return s
}

// startStream sends req over p, for a test that has something to do for the response.
func (g *gateway) startStream(ctx context.Context, t testing.TB, p proto, req request) *eventStream {
	t.Helper()
	s := &eventStream{t: t, g: g, p: p, method: req.method(), target: req.Target}
	switch {
	case p.isH1():
		s.h1 = g.dialH1(t, p) //nolint:contextcheck // the connection is dialed on the test's context.
		t.Cleanup(s.h1.close)
		s.h1.write(req.h1Bytes(g.addr(p)))
	case p.isH2():
		s.h2 = g.dialH2(t, p) //nolint:contextcheck // the connection is dialed on the test's context.
		s.on = s.h2.newStream()
		if err := s.h2.send(ctx, p, s.on, req); err != nil {
			t.Fatalf("%v: %v", s, err)
		}
	default:
		s.h3 = g.dialH3(t) //nolint:contextcheck // the connection is dialed on the test's context.
		s.str = s.h3.mustOpen(ctx)
		s.str.send(req)
	}
	return s
}

// begun waits until the header section of the response is in.
func (s *eventStream) begun(ctx context.Context) {
	s.t.Helper()
	if s.h1 != nil {
		resp, err := s.h1.readOne(ctx, s.method)
		if err != nil {
			s.t.Fatalf("%v: no response: %v", s, err)
		}
		// Closing the body reads on to its end, so the connection goes first.
		s.t.Cleanup(func() { s.h1.close(); _ = resp.Body.Close() })
		s.status, s.header, s.body = resp.StatusCode, resp.Header, resp.Body
		return
	}
	for s.status == 0 && s.end == nil {
		s.read(ctx)
	}
	if s.end != nil {
		s.t.Fatalf("%v: no response: %v", s, s.end)
	}
}

// String names the stream for a failure.
func (s *eventStream) String() string { return s.method + " " + s.target + " over " + s.p.String() }

// read takes what arrives next.
func (s *eventStream) read(ctx context.Context) {
	switch {
	case s.h1 != nil:
		s.readH1(ctx)
	case s.h2 != nil:
		s.readH2(ctx)
	default:
		s.readH3(ctx)
	}
}

func (s *eventStream) readH1(ctx context.Context) {
	if d, ok := ctx.Deadline(); ok {
		_ = s.h1.c.SetReadDeadline(d)
	}
	buf := make([]byte, 32<<10)
	var n int
	n, s.end = s.body.Read(buf)
	s.got = append(s.got, buf[:n]...)
}

func (s *eventStream) readH3(ctx context.Context) {
	typ, payload, err := s.str.next(ctx)
	switch {
	case typ == h3FrameData:
		// Content cut inside its frame comes with what ended it.
		s.got = append(s.got, payload...)
	case typ == h3FrameHeaders && s.status == 0 && err == nil:
		var fields [][2]string
		if fields, err = decodeSection(payload); err == nil {
			s.status, s.header = splitStatus(fields)
		}
	}
	if se, ok := errors.AsType[*quic.StreamError](err); ok && se.Remote {
		err = fmt.Errorf("%w: %v", errReset, http3.ErrCode(se.ErrorCode))
	} else if s.h3.qc.Context().Err() != nil && err != nil && !errors.Is(err, io.EOF) {
		err = errors.Join(errGone, err)
	}
	s.end = err
}

func (s *eventStream) readH2(ctx context.Context) {
	ev, ok := s.h2.next(ctx)
	switch {
	case !ok && errors.Is(ev.Err, context.DeadlineExceeded):
		s.end = ev.Err
	case !ok:
		s.end = errors.Join(errGone, errors.New(ev.Err.Error()))
	case ev.Type == http2.FrameGoAway:
		s.goAways = append(s.goAways, ev.Code)
	case ev.StreamID != s.on:
	case ev.Type == http2.FrameRSTStream:
		s.end = fmt.Errorf("%w: %v", errReset, ev.Code)
	case ev.Type == http2.FrameHeaders && s.status == 0:
		s.status, s.header = ev.status(), ev.header()
	case ev.Type == http2.FrameData:
		s.got = append(s.got, ev.Data...)
	}
	if ok && ev.StreamID == s.on && ev.EndStream {
		s.end = io.EOF
	}
}

// send has the origin send text next.
func (s *eventStream) send(ctx context.Context, text string) {
	s.t.Helper()
	s.feed(ctx, piece{text: text})
}

// feed has the origin do p next.
func (s *eventStream) feed(ctx context.Context, p piece) {
	s.t.Helper()
	if err := s.g.origin.send(ctx, s.id, p); err != nil {
		s.t.Fatalf("%v: %v", s, err)
	}
}

// want fails the test unless text is what the client gets next.
func (s *eventStream) want(ctx context.Context, text string) {
	s.t.Helper()
	for len(s.got) < len(text) && s.end == nil {
		s.read(ctx)
	}
	n := min(len(text), len(s.got))
	if string(s.got[:n]) != text {
		s.t.Fatalf("%v: the client got %s (%v), want %s", s, brief(s.got), s.end, brief([]byte(text)))
	}
	s.got = s.got[n:]
}

// rest returns what the client still gets until the stream ends.
func (s *eventStream) rest(ctx context.Context) string {
	for s.end == nil {
		s.read(ctx)
	}
	out := string(s.got)
	s.got = nil
	return out
}

// wantEnd fails the test unless the client gets text and then the end of a
// whole response.
func (s *eventStream) wantEnd(ctx context.Context, text string) {
	s.t.Helper()
	if got := s.rest(ctx); got != text || !errors.Is(s.end, io.EOF) {
		s.t.Errorf("%v: the stream ends with %s (%v), want %s and the end of a whole response", s, brief([]byte(got)), s.end, brief([]byte(text)))
	}
}

// wantCut fails the test unless the client gets text and then an end that no
// client takes for that of a whole response: a chunked body without its last
// chunk on HTTP/1.1, RST_STREAM on HTTP/2 and RESET_STREAM on HTTP/3.
func (s *eventStream) wantCut(ctx context.Context, text string) {
	s.t.Helper()
	got, want := s.rest(ctx), errReset
	if s.h1 != nil {
		want = io.ErrUnexpectedEOF
	}
	if got != text || !errors.Is(s.end, want) {
		s.t.Errorf("%v: the stream ends with %s (%v), want %s and %v", s, brief([]byte(got)), s.end, brief([]byte(text)), want)
	}
}

// wantError fails the test unless the client gets an error event, whose data is
// a problem document with code, and then the end of a whole response.
func (s *eventStream) wantError(ctx context.Context, code string) {
	s.t.Helper()
	got := s.rest(ctx)
	doc, ok := strings.CutPrefix(got, "event: error\ndata: ")
	doc, whole := strings.CutSuffix(doc, "\n\n")
	var p problem
	if err := json.Unmarshal([]byte(doc), &p); !ok || !whole || err != nil || !errors.Is(s.end, io.EOF) {
		s.t.Fatalf("%v: the stream ends with %s (%v), want an error event with a problem document and the end of a whole response", s, brief([]byte(got)), s.end)
	}
	if p.Code != code || p.Title == "" || p.Status < 400 || len(p.RequestID) != 32 {
		s.t.Errorf("%v: problem document %+v, want code %s with a title, a status and a 32-hex requestId", s, p, code)
	}
}

// wantGone fails the test unless the Upstream request of the stream ends.
func (s *eventStream) wantGone(ctx context.Context) {
	s.t.Helper()
	if err := s.g.origin.waitHeld(ctx, s.id, 0); err != nil {
		s.t.Errorf("%v: its Upstream request goes on: %v", s, err)
	}
}

// brief quotes b for a failure, its middle left out when it is long.
func brief(b []byte) string {
	const end = 200
	if len(b) <= 2*end {
		return strconv.Quote(string(b))
	}
	return fmt.Sprintf("%q... %d bytes ...%q", b[:end], len(b)-2*end, b[len(b)-end:])
}

// TestEventStreams checks the rules of an event stream that no timer of the
// Node takes part in, against one Node whose clock only passes the windows of
// its metric collections.
func TestEventStreams(t *testing.T) {
	t.Parallel()
	g := startStreams(t, 0)
	for _, c := range []struct {
		rule string
		run  func(t *testing.T, g *gateway)
	}{
		{"events are forwarded as they arrive", caseEventsCopied},
		{"onChunk runs per event", caseEventsMarked},
		{"a Plugin ends the stream", caseEventsEnded},
		{"an Upstream failure ends it with an error event", caseEventsFailed},
		{"an event over the cap", caseEventOverCap},
		{"a response-body gate buffers the stream", caseEventsBuffered},
	} {
		t.Run(c.rule, func(t *testing.T) {
			t.Logf("rule: %s, %s", sseDoc, c.rule)
			c.run(t, g)
		})
	}
	wantNoPins(t, g)
}

// eventStep is one piece of an event stream, and what the client gets for it on
// a Route that marks each event.
type eventStep struct{ sent, marked string }

// eventSteps returns the pieces of a stream in every form the format allows: a
// byte order mark and a comment in front of the first event, the three line
// ends, an event of several fields and lines, a comment that keeps the
// connection busy, and an event that arrives in two parts. A Policy of onChunk
// sees each event once, whole, and nothing in between.
func eventSteps() []eventStep {
	steps := []eventStep{
		{"\ufeff: hello\n\n", "\ufeff: hello\n\n"},
		{sent: "data: one\n\n"},
		{sent: "event: e\r\nid: 7\r\ndata: two\r\ndata: lines\r\n\r\n"},
		{sent: "data: three\r\r"},
		{": keep-alive\n\n", ": keep-alive\n\n"},
		{"data: ha", ""},
		{"lf\n\n", eventMark + "data: half\n\n"},
	}
	for i, s := range steps {
		if s.marked == "" && strings.ContainsAny(s.sent, "\r\n") {
			steps[i].marked = eventMark + s.sent
		}
	}
	return steps
}

// eventRest is the event the origin ends eventSteps in the middle of, which a
// client drops, and drops as well with the line a Policy puts in front of it.
const eventRest = "data: last"

// wantEventHead fails the test unless s is the event stream of the origin: a
// 200 whose Content-Type is the origin's and whose length nobody declares.
func (s *eventStream) wantEventHead() {
	s.t.Helper()
	if s.status != http.StatusOK || s.header.Get(originHeader) == "" || s.header.Get("Content-Type") != eventStreamType {
		s.t.Fatalf("%v: %d %v, want the origin's event stream", s, s.status, s.header)
	}
	if n, ok := s.header["Content-Length"]; ok {
		s.t.Errorf("%v: Content-Length %v on an event stream", s, n)
	}
}

// caseEventsCopied checks that a stream no Policy reads passes byte for byte,
// each piece the moment it arrives: the header section before the first event,
// part of an event before the rest of it. Last-Event-ID reaches the Upstream,
// which can resume the stream from there.
func caseEventsCopied(t *testing.T, g *gateway) {
	eachPairing(t, protos(), func(t *testing.T, p proto, u upstream) {
		ctx := guard(t, exchangeGuard)
		s := g.openEvents(ctx, t, p, "/copied/"+u.String()+"/"+bEvents, [2]string{"Last-Event-ID", "6"})
		s.wantEventHead()
		if got := g.origin.only(t, s.id).Header.Get("Last-Event-ID"); got != "6" {
			t.Errorf("the Upstream got Last-Event-ID %q, want the client's 6", got)
		}
		for _, step := range eventSteps() {
			s.send(ctx, step.sent)
			s.want(ctx, step.sent)
		}
		s.feed(ctx, piece{text: eventRest, end: true})
		s.wantEnd(ctx, eventRest)
	})
}

// caseEventsMarked checks a stream whose events a Plugin reads and replaces:
// each reaches the client, as the Plugin left it, before the origin sends the
// next, and what is no event, or not whole yet, never reaches the Plugin.
func caseEventsMarked(t *testing.T, g *gateway) {
	eachPairing(t, protos(), func(t *testing.T, p proto, u upstream) {
		ctx := guard(t, exchangeGuard)
		s := g.openEvents(ctx, t, p, "/marked/"+u.String()+"/"+bEvents)
		s.wantEventHead()
		for _, step := range eventSteps() {
			s.send(ctx, step.sent)
			s.want(ctx, step.marked)
		}
		s.feed(ctx, piece{text: eventRest, end: true})
		s.wantEnd(ctx, eventMark+eventRest)
	})
}

// caseEventsEnded checks a stream a Plugin ends: the client gets the event it
// ended it behind and the end of a whole response, and the Upstream request
// ends.
func caseEventsEnded(t *testing.T, g *gateway) {
	eachProto(t, protos(), func(t *testing.T, p proto) {
		ctx := guard(t, exchangeGuard)
		s := g.openEvents(ctx, t, p, "/marked/h1/"+bEvents)
		s.send(ctx, "data: one\n\n")
		s.want(ctx, eventMark+"data: one\n\n")
		s.send(ctx, "data: stop\n\ndata: never\n\n")
		s.wantEnd(ctx, eventMark+"data: stop\n\n")
		s.wantGone(ctx)
	})
}

// caseEventsFailed checks an Upstream that breaks off its stream: an error
// event with RZ-UP-009 follows the last whole event. Where the client got part
// of an event no other event can follow, so the response is cut; a Policy that
// reads the events holds that part back, so its client still gets the error
// event. The Upstream breaks off once that part arrived, since the reset of an
// HTTP/3 stream takes with it what the client did not read yet.
func caseEventsFailed(t *testing.T, g *gateway) {
	eachPairing(t, protos(), func(t *testing.T, p proto, u upstream) {
		ctx := guard(t, exchangeGuard)
		for route, mark := range map[string]string{"copied": "", "marked": eventMark} {
			target := "/" + route + "/" + u.String() + "/" + bEvents
			between := g.openEvents(ctx, t, p, target)
			between.send(ctx, "data: one\n\n")
			between.want(ctx, mark+"data: one\n\n")
			between.feed(ctx, piece{cut: true})
			between.wantError(ctx, "RZ-UP-009")

			inside := g.openEvents(ctx, t, p, target)
			inside.send(ctx, "data: one\n\n")
			inside.want(ctx, mark+"data: one\n\n")
			inside.send(ctx, "data: ha")
			if mark == "" {
				inside.want(ctx, "data: ha")
				inside.feed(ctx, piece{cut: true})
				inside.wantCut(ctx, "")
			} else {
				inside.feed(ctx, piece{cut: true})
				inside.wantError(ctx, "RZ-UP-009")
			}
		}
	})
}

// caseEventOverCap checks an event over limits.maxChunkBytes: a stream whose
// events a Policy reads ends with an error event with RZ-RT-013 in its place,
// while one that is copied passes it.
func caseEventOverCap(t *testing.T, g *gateway) {
	big := "data: " + strings.Repeat("x", eventLimit) + "\n\n"
	eachProto(t, protos(), func(t *testing.T, p proto) {
		ctx := guard(t, exchangeGuard)
		read := g.openEvents(ctx, t, p, "/marked/h1/"+bEvents)
		read.send(ctx, "data: one\n\n")
		read.want(ctx, eventMark+"data: one\n\n")
		read.send(ctx, big)
		read.wantError(ctx, "RZ-RT-013")
		read.wantGone(ctx)

		copied := g.openEvents(ctx, t, p, "/copied/h1/"+bEvents)
		copied.feed(ctx, piece{text: big, end: true})
		copied.wantEnd(ctx, big)
	})
}

// ask sends req on a connection of its own and returns a function that reads
// the response, which it hands to the teardown leak scan.
func (g *gateway) ask(ctx context.Context, t testing.TB, p proto, req request) (answer func() *response) {
	t.Helper()
	var read func() *response
	switch {
	case p.isH1():
		c := g.dialH1(t, p) //nolint:contextcheck // the connection is dialed on the test's context.
		t.Cleanup(c.close)
		c.write(req.h1Bytes(g.addr(p)))
		read = func() *response { return c.read(ctx, req.method()) }
	case p.isH2():
		c := g.dialH2(t, p) //nolint:contextcheck // the connection is dialed on the test's context.
		id := c.newStream()
		if err := c.send(ctx, p, id, req); err != nil {
			t.Fatal(err)
		}
		read = func() *response { return c.collect(ctx, id) }
	default:
		s := g.dialH3(t).mustOpen(ctx) //nolint:contextcheck // the connection is dialed on the test's context.
		s.send(req)
		read = func() *response { return s.collect(ctx) }
	}
	return func() *response {
		r := read()
		g.capture(r)
		return r
	}
}

// caseEventsBuffered checks a stream behind a response-body gate: the client
// gets it once it ended, as any gated response, with its length, or 502
// RZ-UP-010 past limits.maxResponseBodyBytes; each counts in
// ruralz_sse_buffered_total.
func caseEventsBuffered(t *testing.T, g *gateway) {
	before := buffered(guard(t, exchangeGuard), t, g)
	eachProto(t, servedProtos(), func(t *testing.T, p proto) {
		ctx := guard(t, exchangeGuard)
		id := g.origin.newCase()
		answer := g.ask(ctx, t, p, request{Target: "/gated/" + bEvents, Header: withCase(id)})
		for _, next := range []piece{{text: "data: one\n\n"}, {text: "data: three\n\n", end: true}} {
			if err := g.origin.send(ctx, id, next); err != nil {
				t.Fatal(err)
			}
		}
		const want = "data: two\n\ndata: three\n\n"
		r := answer()
		wantOK(t, r)
		if string(r.Body) != want || r.Header.Get("Content-Length") != strconv.Itoa(len(want)) || r.Header.Get("Content-Type") != eventStreamType {
			t.Errorf("response %v with %v, want the gated events and their length", r, r.Header)
		}

		id = g.origin.newCase()
		answer = g.ask(ctx, t, p, request{Target: "/gated/" + bEvents, Header: withCase(id)})
		if err := g.origin.send(ctx, id, piece{text: strings.Repeat("data: x\n\n", eventLimit/9+1)}); err != nil {
			t.Fatal(err)
		}
		wantProblem(t, answer(), http.StatusBadGateway, "RZ-UP-010")
		if err := g.origin.waitHeld(ctx, id, 0); err != nil {
			t.Errorf("the Upstream request of a stream over the cap goes on: %v", err)
		}
	})
	if got, want := buffered(guard(t, exchangeGuard), t, g)-before, 2*len(servedProtos()); got != want {
		t.Errorf("ruralz_sse_buffered_total rose by %d, want %d, one for each stream", got, want)
	}
}

// buffered returns how many streams the Route gated buffered so far
// (ruralz_sse_buffered_total).
func buffered(ctx context.Context, t testing.TB, g *gateway) int {
	t.Helper()
	return int(g.metrics(ctx, t).Sum("ruralz_sse_buffered_total", promtext.L("route", "gated")))
}

// metrics returns what the Node measured so far. The Node reuses a collection of
// its metrics for collectionWindow, so its clock passes the window first.
func (g *gateway) metrics(ctx context.Context, t testing.TB) promtext.Set {
	t.Helper()
	const past = collectionWindow + time.Millisecond
	if g.top.TestClock() {
		if err := g.top.Advance(ctx, past); err != nil {
			t.Fatal(err)
		}
	} else {
		time.Sleep(past)
	}
	resp, err := g.node.Admin(ctx, admin.PathMetrics)
	if err != nil {
		t.Fatal(err)
	}
	set, err := promtext.ParseBytes(resp.Body)
	if err != nil {
		t.Fatalf("parse %s: %v", admin.PathMetrics, err)
	}
	return set
}

// waitMetric waits until the metric name with labels has the value want, and returns
// what the Node measured then.
func (g *gateway) waitMetric(ctx context.Context, t testing.TB, name string, labels promtext.Labels, want float64) promtext.Set {
	t.Helper()
	for {
		m := g.metrics(ctx, t)
		if m.Sum(name, labels) == want {
			return m
		}
		select {
		case <-ctx.Done():
			t.Fatalf("%s%v = %v, want %v", name, labels, m.Sum(name, labels), want)
		case <-time.After(topology.PollInterval):
		}
	}
}

// TestEventStreamTimeout checks that the Route timeout bounds an event stream
// (docs/architecture/09-traffic-management-and-resilience.md "Timeouts"): one
// under way ends with an error event with RZ-UP-009, and one a response-body
// gate still reads is 504 RZ-RT-034. The timeout runs on the Node clock, which
// the case moves.
func TestEventStreamTimeout(t *testing.T) {
	t.Parallel()
	needsTestClock(t)
	g := startStreams(t, 0)
	t.Logf("rule: %s", sseDoc)
	ctx := guard(t, holdWait)
	var live []*eventStream
	for _, p := range servedProtos() {
		for route, mark := range map[string]string{"copied": "", "marked": eventMark} {
			s := g.openEvents(ctx, t, p, "/brief/"+route+"/"+bEvents)
			s.send(ctx, "data: one\n\n")
			s.want(ctx, mark+"data: one\n\n")
			live = append(live, s)
		}
	}
	if err := g.top.Advance(ctx, briefTimeout); err != nil {
		t.Fatal(err)
	}
	for _, s := range live {
		s.wantError(ctx, "RZ-UP-009")
		s.wantGone(ctx)
	}

	gated := map[proto]func() *response{}
	for _, p := range servedProtos() {
		id := g.origin.newCase()
		gated[p] = g.ask(ctx, t, p, request{Target: "/gated/" + bEvents, Header: withCase(id)})
		if err := g.origin.send(ctx, id, piece{text: "data: one\n\n"}); err != nil {
			t.Fatal(err)
		}
	}
	// A gate reads its stream once the metric counts it; before, the timeout
	// would find a request without a response. Each look moves the clock by a
	// second or so, of the hour these requests have.
	for buffered(ctx, t, g) < len(gated) {
		select {
		case <-ctx.Done():
			t.Fatal("no response-body gate reads its event stream")
		case <-time.After(topology.PollInterval):
		}
	}
	if err := g.top.Advance(ctx, liveTimeout); err != nil {
		t.Fatal(err)
	}
	for p, answer := range gated {
		t.Run("gated/"+p.String(), func(t *testing.T) { wantProblem(t, answer(), http.StatusGatewayTimeout, "RZ-RT-034") })
	}
}

// TestEventStreamGatewayTime checks that the time a Node adds to an event
// stream ends with the header section of its response: every stream is
// measured, and the wait for its next event is no part of the measure. The
// clock of the Node stands still but for one move, while the streams wait.
func TestEventStreamGatewayTime(t *testing.T) {
	t.Parallel()
	needsTestClock(t)
	g := startStreams(t, 0)
	t.Logf("rule: %s", gatewayTimeDoc)
	ctx := guard(t, holdWait)
	before := g.metrics(ctx, t)
	live := map[*eventStream]string{}
	for _, p := range servedProtos() {
		for route, mark := range map[string]string{"copied": "", "marked": eventMark} {
			s := g.openEvents(ctx, t, p, "/"+route+"/h1/"+bEvents)
			s.send(ctx, "data: one\n\n")
			s.want(ctx, mark+"data: one\n\n")
			live[s] = mark
		}
	}
	if err := g.top.Advance(ctx, briefTimeout); err != nil {
		t.Fatal(err)
	}
	for s, mark := range live {
		s.feed(ctx, piece{text: "data: two\n\n", end: true})
		s.wantEnd(ctx, mark+"data: two\n\n")
	}
	wantNoPins(t, g)
	after := g.metrics(ctx, t)
	if n := promtext.Delta(before, after, catalog.HTTPGatewayDurationSeconds+"_count", nil); n != float64(len(live)) {
		t.Errorf("%s has %v of %d event streams", catalog.HTTPGatewayDurationSeconds, n, len(live))
	}
	if sum := promtext.Delta(before, after, catalog.HTTPGatewayDurationSeconds+"_sum", nil); sum != 0 {
		t.Errorf("%s rose by %v s, want 0: no time passed before the header sections", catalog.HTTPGatewayDurationSeconds, sum)
	}
}

// TestEventStreamStall checks a client that stops reading: the write that waits
// for it is cut off a write window after it began
// (docs/architecture/03-data-plane.md "Bounded resources"), long before the
// Route timeout, and its Upstream request ends. On HTTP/2 the client leaves its
// stream window at 0, so the first event waits; on HTTP/3, where the header
// section counts against the window, it gives credit for that and for some of
// the events; on HTTP/1.1 it stops reading a stream larger than the buffers in
// between. The window runs on the Node clock.
func TestEventStreamStall(t *testing.T) {
	t.Parallel()
	needsTestClock(t)
	g := startStreams(t, 0)
	t.Logf("rule: %s", boundedDoc)
	// stalled moves the clock until the Upstream request of case id ended:
	// nothing tells the case when the write began.
	stalled := func(ctx context.Context, t *testing.T, id string) {
		t.Helper()
		for past := time.Duration(0); past < liveTimeout; past += handler.WriteWindow {
			if err := g.top.Advance(ctx, handler.WriteWindow); err != nil {
				t.Fatal(err)
			}
			wait, cancel := context.WithTimeout(ctx, 10*topology.PollInterval)
			err := g.origin.waitHeld(wait, id, 0)
			cancel()
			if err == nil {
				return
			}
		}
		t.Fatalf("a client that reads nothing keeps its stream for %v", liveTimeout)
	}
	for _, p := range h2Protos() {
		for _, route := range []string{"copied", "marked"} {
			t.Run(p.String()+"/"+route, func(t *testing.T) {
				ctx := guard(t, deadlineWait)
				c := g.dialH2(t, p, h2Options{Settings: []http2.Setting{{ID: http2.SettingInitialWindowSize, Val: 0}}})
				id, kase := c.newStream(), g.origin.newCase()
				if err := c.send(ctx, p, id, request{Target: "/" + route + "/h1/" + bEvents, Header: withCase(kase)}); err != nil {
					t.Fatal(err)
				}
				if ev, ok := c.waitEvent(ctx, func(e h2Event) bool { return e.StreamID == id }); !ok || ev.status() != http.StatusOK {
					t.Fatalf("the stream begins with %+v, want its header section", ev)
				}
				if err := g.origin.send(ctx, kase, piece{text: "data: one\n\n"}); err != nil {
					t.Fatal(err)
				}
				stalled(ctx, t, kase)
				if r := c.collect(ctx, id); !r.WasReset || len(r.Body) > 0 {
					t.Errorf("the stalled stream ends with %v, want RST_STREAM", r)
				}
			})
		}
	}
	for _, route := range []string{"copied", "marked"} {
		t.Run(h3.String()+"/"+route, func(t *testing.T) {
			ctx := guard(t, deadlineWait)
			const credit = 4 << 10
			c, kase := g.dialH3(t, h3Options{Window: credit}), g.origin.newCase()
			s := c.mustOpen(ctx)
			s.send(request{Target: "/" + route + "/h1/" + bEvents, Header: withCase(kase)})
			if typ, payload, err := s.next(ctx); err != nil || typ != h3FrameHeaders || len(payload) > credit/2 {
				t.Fatalf("the stream begins with a frame of type %#x and %d bytes (%v), want its header section", typ, len(payload), err)
			}
			// Twice the credit, in events short enough for the Plugin of mark.
			event := "data: " + strings.Repeat("x", 120) + "\n\n"
			if err := g.origin.send(ctx, kase, piece{text: strings.Repeat(event, 2*credit/len(event))}); err != nil {
				t.Fatal(err)
			}
			// The clock stands still until the write waits: the Policy that
			// reads the events has a deadline on it too.
			if _, err := c.log.waitFrame(ctx, blockedOn(s)); err != nil {
				t.Fatalf("the Node never ran out of credit: %v", err)
			}
			stalled(ctx, t, kase)
			f, err := c.log.waitFrame(ctx, resetOf(s))
			if err != nil {
				t.Fatalf("no RESET_STREAM for a stalled stream: %v", err)
			}
			if code := http3.ErrCode(f.Frame.(qlog.ResetStreamFrame).ErrorCode); code != http3.ErrCodeInternalError {
				t.Errorf("the stalled stream was reset with %v, want H3_INTERNAL_ERROR", code)
			}
		})
	}
	for _, p := range h1Protos() {
		t.Run(p.String(), func(t *testing.T) {
			ctx := guard(t, deadlineWait)
			s := g.openEvents(ctx, t, p, "/copied/h1/"+bEvents)
			const line = ": 0123456789abcdef0123456789abcdef0123456789abcdef0123456789abc\n"
			s.send(ctx, strings.Repeat(line, (64<<20)/len(line)))
			stalled(ctx, t, s.id)
			if got := s.rest(ctx); !strings.HasPrefix(got, line) || !errors.Is(s.end, io.ErrUnexpectedEOF) {
				t.Errorf("%v: the client reads %d bytes to %v, want a response cut short", s, len(got), s.end)
			}
		})
	}
}

// longLivedUnits is what a limits.maxLongLivedPercent of 1 leaves of the
// Node's 20,000 in-flight units (docs/architecture/03-data-plane.md "Bounded
// resources").
const longLivedUnits = 200

// TestEventStreamShare checks the share of the in-flight units that long-lived
// operations may hold: with every unit of it taken by an event stream, the next
// one is 503 RZ-RT-005 before its response commits and its Upstream request
// ends, other requests are served, and the end of one stream makes room for
// another.
func TestEventStreamShare(t *testing.T) {
	t.Parallel()
	g := startStreams(t, 1)
	t.Logf("rule: %s", boundedDoc)
	ctx := guard(t, holdWait)
	c := g.dialH2(t, h2c)
	id := g.origin.newCase()
	open := make([]uint32, longLivedUnits)
	for i := range open {
		open[i] = c.newStream()
		if err := c.send(ctx, h2c, open[i], request{Target: "/copied/h2/" + bEvents, Header: withCase(id)}); err != nil {
			t.Fatal(err)
		}
	}
	for n := range open {
		ev, ok := c.waitEvent(ctx, func(e h2Event) bool { return e.Type == http2.FrameHeaders || e.Type == http2.FrameRSTStream })
		if !ok || ev.status() != http.StatusOK {
			t.Fatalf("event stream %d of %d gets %+v, want 200", n+1, len(open), ev)
		}
	}
	eachProto(t, protos(), func(t *testing.T, p proto) {
		ctx := guard(t, exchangeGuard)
		id := g.origin.newCase()
		wantProblem(t, g.do(t, p, request{Target: "/copied/h1/" + bEvents, Header: withCase(id)}), http.StatusServiceUnavailable, "RZ-RT-005")
		if err := g.origin.waitHeld(ctx, id, 0); err != nil {
			t.Errorf("the Upstream request of a refused stream goes on: %v", err)
		}
		wantOK(t, g.do(t, p, request{Target: "/copied/h1/" + bOK, Header: withCase(g.origin.newCase())}))
	})
	if err := c.writeFrames(func(fr *http2.Framer) error { return fr.WriteRSTStream(open[0], http2.ErrCodeCancel) }); err != nil {
		t.Fatal(err)
	}
	// The unit is free once the Node saw the reset.
	for {
		s := g.openEvents(ctx, t, h2c, "/copied/h1/"+bEvents)
		if s.status == http.StatusOK {
			s.send(ctx, "data: one\n\n")
			s.want(ctx, "data: one\n\n")
			return
		}
		select {
		case <-ctx.Done():
			t.Fatalf("no event stream is let in after one ended: %d", s.status)
		case <-time.After(topology.PollInterval):
		}
	}
}

// goodbyeHint is what an event stream ends with that its Node asks to go away:
// a retry field from 1 to 10 s, and no event.
var goodbyeHint = regexp.MustCompile(`^retry: ([1-9][0-9]{3}|10000)\n\n$`)

// TestEventStreamDrain checks live event streams across a Drain
// (docs/architecture/07-multi-protocol.md "Termination per protocol",
// docs/operations/02-zero-downtime-upgrades-and-hot-reload.md "Drain timeline
// defaults"): they go on through the accept window, and within the jitter
// window each ends as a whole response with a retry hint, whether a Policy
// reads it or not, its Upstream request with it; the server closes the
// connection, an HTTP/2 one with one GOAWAY NO_ERROR and an HTTP/3 one with
// one GOAWAY and H3_NO_ERROR. The Node exits 0. The Drain runs on the Node
// clock, which the case moves to the end of the jitter window at once and
// holds there, before the Drain deadline.
func TestEventStreamDrain(t *testing.T) {
	t.Parallel()
	needsTestClock(t)
	g := startStreams(t, 0)
	t.Logf("rule: %s, %s", sseDoc, drainDoc)
	ctx := guard(t, deadlineWait)
	streams := map[*eventStream]string{}
	for _, p := range servedProtos() {
		for route, mark := range map[string]string{"copied/h1": "", "marked/h2": eventMark} {
			s := g.openEvents(ctx, t, p, "/"+route+"/"+bEvents)
			s.wantEventHead()
			streams[s] = mark
		}
	}
	if err := g.node.Signal(ctx, syscall.SIGTERM); err != nil {
		t.Fatal(err)
	}
	waitDraining(ctx, t, g.node)
	for s, mark := range streams {
		s.send(ctx, "data: draining\n\n")
		s.want(ctx, mark+"data: draining\n\n")
	}
	// Every client reads its stream as it arrives: one that comes late to an
	// HTTP/3 stream may find its connection closed.
	rests := map[*eventStream]chan string{}
	for s := range streams {
		ch := make(chan string, 1)
		rests[s] = ch
		go func() { ch <- s.rest(ctx) }()
	}
	if err := g.top.Advance(ctx, shardsDown); err != nil {
		t.Fatal(err)
	}
	for s, rest := range rests {
		if got := <-rest; !goodbyeHint.MatchString(got) || !errors.Is(s.end, io.EOF) {
			t.Errorf("%v: the stream ends with %q (%v), want a retry hint and the end of a whole response", s, got, s.end)
		}
		s.wantGone(ctx)
		s.wantClosed(ctx)
	}
	code, err := g.node.Stop(guard(t, deadlineWait))
	if err != nil {
		t.Fatal(err)
	}
	if code != 0 {
		t.Errorf("the Node exited %d after the Drain, want 0", code)
	}
}

// wantClosed fails the test unless the server closes the connection of the
// ended stream, on HTTP/2 after one GOAWAY NO_ERROR and on HTTP/3, with
// H3_NO_ERROR, after one GOAWAY.
func (s *eventStream) wantClosed(ctx context.Context) {
	s.t.Helper()
	switch {
	case s.h1 != nil:
		if !s.h1.waitClosed(exchangeGuard) {
			s.t.Errorf("%v: the connection stays open", s)
		}
		return
	case s.h3 != nil:
		if code, err := s.h3.waitEnd(ctx); err != nil || code != http3.ErrCodeNoError {
			s.t.Errorf("%v: the connection ended with %v, %v, want H3_NO_ERROR", s, code, err)
		}
		if ids, _ := s.h3.waitGoAway(ctx); len(ids) != 1 {
			s.t.Errorf("%v: GOAWAY frames %v, want one", s, ids)
		}
		return
	}
	ev, _ := s.h2.waitEvent(ctx, func(e h2Event) bool {
		if e.Type == http2.FrameGoAway {
			s.goAways = append(s.goAways, e.Code)
		}
		return false
	})
	if ev.Err == nil || errors.Is(ev.Err, context.DeadlineExceeded) {
		s.t.Errorf("%v: the connection stays open: %+v", s, ev)
	}
	if !slices.Equal(s.goAways, []http2.ErrCode{http2.ErrCodeNo}) {
		s.t.Errorf("%v: GOAWAY %v, want one NO_ERROR", s, s.goAways)
	}
}
