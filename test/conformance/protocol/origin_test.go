// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

//go:build integration

package protocol

import (
	"bufio"
	"bytes"
	"compress/gzip"
	"context"
	"crypto/tls"
	"encoding/binary"
	"fmt"
	"io"
	"log/slog"
	"maps"
	"net"
	"net/http"
	"path"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
	"unicode/utf16"

	"github.com/quic-go/quic-go/http3"

	"github.com/ravindu-rev/ruralz/internal/testkit/mockgraph"
	"github.com/ravindu-rev/ruralz/internal/testkit/topology"
	"github.com/ravindu-rev/ruralz/internal/testkit/wspeer"
)

// upstream is the transport of one test Upstream: the Node reaches it as an
// http Upstream over the HTTP version its httpVersion names
// (docs/architecture/07-multi-protocol.md "Upstream HTTP versions"): under
// auto HTTP/1.1 in cleartext and, over TLS, what ALPN agrees on, HTTP/2 in
// cleartext under h2c, and HTTP/3 under http3.
type upstream int

// Upstream transports.
const (
	// upH1 is HTTP/1.1 in cleartext.
	upH1 upstream = iota
	// upH1TLS is HTTP/1.1 over TLS: the server offers only http/1.1 by
	// ALPN.
	upH1TLS
	// upH2 is HTTP/2 over TLS: the server offers only h2 by ALPN.
	upH2
	// upH2C is HTTP/2 in cleartext. The server speaks HTTP/1.1 too, so a
	// request that took it shows itself.
	upH2C
	// upH3 is HTTP/3. TCP on the same port serves HTTP/2 and HTTP/1.1 over
	// TLS, so a request that took one of them shows itself.
	upH3
	// upWire is HTTP/1.1 in cleartext to a raw origin that records each
	// request head as its bytes arrived, which net/http's server would
	// normalize; it answers 200 "ok" and closes the connection.
	upWire
	// upBlackhole is TLS to a listener that accepts connections and never
	// answers, so an attempt waits on its TLS handshake, whose timeout
	// runs on the Node clock.
	upBlackhole
	numOrigins
)

// upstreams returns every Upstream transport.
func upstreams() []upstream { return []upstream{upH1, upH1TLS, upH2, upH2C, upH3} }

// isH1 reports an HTTP/1.1 transport, the only one with a Connection field:
// the servers of the others drop it (RFC 9113 section 8.2.2, RFC 9114 section
// 4.2), so a field it names reaches the Node as an end-to-end field.
func (u upstream) isH1() bool { return u == upH1 || u == upH1TLS }

// httpVersion returns the Upstream's httpVersion, empty for the default.
func (u upstream) httpVersion() string {
	switch u {
	case upH2C:
		return "h2c"
	case upH3:
		return "http3"
	default:
		return ""
	}
}

// isTLS reports an Upstream with tls.
func (u upstream) isTLS() bool { return u == upH1TLS || u == upH2 || u == upH3 || u == upBlackhole }

// spec returns the lines of an Upstream's spec that choose u, each behind a
// line end, none for the default transport.
func (u upstream) spec() string {
	var lines string
	if v := u.httpVersion(); v != "" {
		lines += "\n  httpVersion: " + v
	}
	if u.isTLS() {
		lines += "\n  tls: {}"
	}
	return lines
}

// served reports whether the Node under test reaches u: a release build
// refuses an httpVersion before the HTTP/3 track exits.
func (u upstream) served() bool { return u.httpVersion() == "" || servesHTTP3() }

// need skips t when the Node under test does not reach u.
func (u upstream) need(t testing.TB) {
	t.Helper()
	if !u.served() {
		node.NeedServed(t, http3Item())
	}
}

// String names the transport; it is also the Upstream's metadata.name.
func (u upstream) String() string {
	switch u {
	case upH1:
		return "h1"
	case upH1TLS:
		return "h1tls"
	case upH2:
		return "h2"
	case upH2C:
		return "h2c"
	case upH3:
		return "h3"
	case upWire:
		return "wire"
	case upBlackhole:
		return "blackhole"
	default:
		return "upstream(" + strconv.Itoa(int(u)) + ")"
	}
}

// path returns the request path of behavior on the plain Route to u:
// /up/<transport>/<behavior>.
func (u upstream) path(behavior string) string { return "/up/" + u.String() + "/" + behavior }

// Field names the suite and its origin use.
const (
	// caseHeader carries the ID of one exchange, under which the origin
	// records what reached it.
	caseHeader = "X-Conformance-Case"
	// originHeader names the origin transport on every origin response.
	originHeader = "X-Conformance-Origin"
)

// Origin behaviors, chosen by the last path segment. That of a service of the library
// has the name of the service (origin.subgraph).
const (
	// bOK answers 200 with "ok" after reading the whole request.
	bOK = "ok"
	// bTrailers answers 200 with a declared and an undeclared trailer
	// field.
	bTrailers = "trailers"
	// bRawTrailers writes, on an HTTP/1.1 transport, a chunked response by
	// hand whose trailer section also holds hop-by-hop and framing fields.
	bRawTrailers = "raw-trailers"
	// bConnTrailers answers like bTrailers, plus a declared and an
	// undeclared trailer field that its Connection field names.
	bConnTrailers = "conn-trailers"
	// bHints sends 103 Early Hints with a Link field before 200.
	bHints = "hints"
	// bHopHints sends 103 Early Hints whose Link travels with hop-by-hop
	// fields: Keep-Alive and a field its own Connection field names.
	bHopHints = "hop-hints"
	// bInterim sends an unsolicited 100 Continue, 102 Processing and 103
	// Early Hints before 200.
	bInterim = "interim"
	// bDate answers with a fixed Date and a Server field.
	bDate = "date"
	// bNoDate answers without a Date field.
	bNoDate = "no-date"
	// bNotModified answers 304 with an ETag.
	bNotModified = "not-modified"
	// bSized answers 200 with Content-Length 1234 and its body (none to a
	// HEAD).
	bSized = "sized"
	// bHopByHop answers with hop-by-hop fields and one a Connection
	// option names.
	bHopByHop = "hop-by-hop"
	// bFlaky answers 503 to the first attempt of a case and 200 to the
	// next.
	bFlaky = "flaky"
	// bHold records the request head and waits until the case is released or
	// the request ends.
	bHold = "hold"
	// bBig answers 200 with a body of ?size= bytes, written in 32 KiB
	// pieces.
	bBig = "big"
	// bVia answers with a Via field of its own.
	bVia = "via"
	// bEvents answers with an event stream: its header section at once, then
	// each piece the test sends the case (origin.send), until one ends the
	// response or the request ends.
	bEvents = "events"
	// bDocument answers as bEvents does with the content of a JSON document of
	// no declared length.
	bDocument = "document"
	// bFlakyEvents answers 503 to the first attempt of a case and an event
	// stream of two events to the next.
	bFlakyEvents = "flaky-events"
	// bCut answers 200, writes cutContent, waits until the case is released
	// and aborts the response, so its content never ends.
	bCut = "cut"
	// bAltSvc answers with the Alt-Svc field originAltSvc.
	bAltSvc = "alt-svc"
	// bJSON answers with a JSON object that names the transport as origin.
	bJSON = "json"
	// bGraphQL answers as a GraphQL service (graphQLService), and has a subscription
	// where the test plays one (origin.subscription).
	bGraphQL = "graphql"
	// bFlakyGraphQL answers 503 to the first attempt of a case and then as
	// bGraphQL.
	bFlakyGraphQL = "flaky-graphql"
	// bSession begins a WebSocket session, whose server the test plays, where
	// it expects one (origin.expectSessions).
	bSession = "session"
	// bFlakySession answers 503 to the first attempt of a case and then as
	// bSession.
	bFlakySession = "flaky-session"
	// bForms answers 200 with cardContent in the form the request asks for: in
	// gzip where Accept-Encoding takes it, in UTF-16 where Accept-Charset does,
	// and as a 206 with one part, the whole of it, where there is a Range. With
	// ?form=gzip or ?form=part it takes that form whatever the request asks.
	bForms = "forms"
)

// originAltSvc is the Alt-Svc field of a bAltSvc response, which names the
// origin's own HTTP/3 port.
const originAltSvc = `h3=":4433"; ma=60`

// cutContent is the content of a bCut response before the abort.
const cutContent = "the first half, "

// cardNumber is what the Policies in front of a bForms response take out of it.
const cardNumber = "4111 1111 1111 1111"

// cardContent returns the content of a bForms response, before it takes a form.
// The note is long enough for gzip to compress the whole, so that nobody finds
// the number in the compressed bytes.
func cardContent() string {
	return `{"card":"` + cardNumber + `","id":7,"note":"` + strings.Repeat("no note, ", 100) + `"}`
}

// cardTag is the ETag of a bForms response.
const cardTag = `"v1"`

// seen is what one request carried when it reached the origin.
type seen struct {
	Upstream   upstream
	Proto      string
	ALPN       string
	Method     string
	RequestURI string
	Host       string
	Header     http.Header
	Body       []byte
	// Truncated reports a body whose read failed: Body holds what came
	// before the failure, not a complete request.
	Truncated bool
	Trailer   http.Header
	// Attempt numbers the requests of one case at the origin, from 1.
	Attempt int
	// RawHead is the request head as its bytes arrived, on upWire only.
	RawHead string
}

// origin is the in-process test Upstream of a topology: one server per
// transport, sharing a recorder keyed by caseHeader.
type origin struct {
	t     testing.TB
	addrs [numOrigins]string

	mu      sync.Mutex
	seen    map[string][]seen
	changed chan struct{}
	release map[string]chan struct{}
	feeds   map[string]chan piece
	expects map[string]*expectation
	given   map[string]given
	// held counts the requests of a case the origin has under way, and peak
	// the most it had at once.
	held map[string]int
	peak map[string]int

	// library are the services behind the supergraphs of the federation cases.
	library mockgraph.Library

	ids atomic.Int64
}

// originReadHeaderTimeout bounds the origin's header reads, a test hang
// guard.
const originReadHeaderTimeout = 30 * time.Second

// startOrigin starts every transport of the origin on loopback, the TLS ones
// with certificates from the topology's CA, which every Node trusts. They end
// with the test.
func startOrigin(t testing.TB, top *topology.Topology) *origin {
	t.Helper()
	o := &origin{
		t: t, seen: map[string][]seen{}, changed: make(chan struct{}),
		release: map[string]chan struct{}{}, feeds: map[string]chan piece{}, expects: map[string]*expectation{},
		given: map[string]given{}, held: map[string]int{}, peak: map[string]int{}, library: mockgraph.NewLibrary(),
	}
	for _, u := range upstreams() {
		var tlsConfig *tls.Config
		if u.isTLS() {
			var err error
			if tlsConfig, err = top.ServerTLS(); err != nil {
				t.Fatal(err)
			}
		}
		if u != upH3 {
			o.startHTTP(t, u, listenTCP(t), tlsConfig)
			continue
		}
		ln, pc := listenBoth(t)
		o.startQUIC(t, pc, tlsConfig.Clone())
		o.startHTTP(t, u, ln, tlsConfig)
	}
	o.startWire(t)
	o.startBlackhole(t)
	return o
}

// listenTCP returns a listener on a free loopback port.
func listenTCP(t testing.TB) net.Listener {
	t.Helper()
	ln, err := (&net.ListenConfig{}).Listen(t.Context(), "tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	return ln
}

// portTries bounds the search for a port that is free over TCP and UDP.
const portTries = 100

// listenBoth returns a TCP listener and a UDP socket on one free loopback
// port. The TCP listener comes first: the harness gives its Nodes no port
// that is taken over TCP.
func listenBoth(t testing.TB) (net.Listener, net.PacketConn) {
	t.Helper()
	for range portTries {
		ln := listenTCP(t)
		pc, err := (&net.ListenConfig{}).ListenPacket(t.Context(), "udp", ln.Addr().String())
		if err == nil {
			return ln, pc
		}
		// Another socket has the number over UDP.
		_ = ln.Close()
	}
	t.Fatalf("no loopback port of %d is free over TCP and UDP", portTries)
	return nil, nil
}

// startHTTP serves transport u on ln through net/http, with cfg over TLS.
func (o *origin) startHTTP(t testing.TB, u upstream, ln net.Listener, cfg *tls.Config) {
	t.Helper()
	var protos http.Protocols
	protos.SetHTTP1(u != upH2)
	protos.SetHTTP2(u == upH2 || u == upH3)
	protos.SetUnencryptedHTTP2(u == upH2C)
	srv := &http.Server{
		Handler:           o.handler(u),
		ReadHeaderTimeout: originReadHeaderTimeout,
		ErrorLog:          slog.NewLogLogger(slog.DiscardHandler, slog.LevelError),
		Protocols:         &protos,
	}
	if cfg != nil {
		cfg.NextProtos = nil
		if protos.HTTP2() {
			cfg.NextProtos = append(cfg.NextProtos, "h2")
		}
		if protos.HTTP1() {
			cfg.NextProtos = append(cfg.NextProtos, "http/1.1")
		}
		srv.TLSConfig = cfg
		ln = tls.NewListener(ln, cfg)
	}
	o.addrs[u] = ln.Addr().String()
	done := make(chan struct{})
	go func() {
		defer close(done)
		_ = srv.Serve(ln)
	}()
	t.Cleanup(func() {
		o.releaseAll()
		_ = srv.Close()
		<-done
	})
}

// startQUIC serves upH3 on pc, over HTTP/3.
func (o *origin) startQUIC(t testing.TB, pc net.PacketConn, cfg *tls.Config) {
	t.Helper()
	srv := &http3.Server{Handler: o.handler(upH3), TLSConfig: http3.ConfigureTLSConfig(cfg), Logger: slog.New(slog.DiscardHandler)}
	done := make(chan struct{})
	go func() {
		defer close(done)
		_ = srv.Serve(pc)
	}()
	t.Cleanup(func() {
		o.releaseAll()
		_ = srv.Close()
		<-done
		_ = pc.Close()
	})
}

// addr returns the loopback address of transport u.
func (o *origin) addr(u upstream) string { return o.addrs[u] }

// newCase returns a fresh exchange ID for caseHeader.
func (o *origin) newCase() string { return "case-" + strconv.FormatInt(o.ids.Add(1), 10) }

// record stores what reached the origin for one case.
func (o *origin) record(id string, s seen) int {
	o.mu.Lock()
	defer o.mu.Unlock()
	s.Attempt = len(o.seen[id]) + 1
	o.seen[id] = append(o.seen[id], s)
	o.signalLocked()
	return s.Attempt
}

// requests returns what reached the origin for case id, in arrival order.
func (o *origin) requests(id string) []seen {
	o.mu.Lock()
	defer o.mu.Unlock()
	return append([]seen(nil), o.seen[id]...)
}

// only returns the one request of case id, failing t when the origin saw
// another number of them.
func (o *origin) only(t testing.TB, id string) seen {
	t.Helper()
	rs := o.requests(id)
	if len(rs) != 1 {
		t.Fatalf("the origin saw %d requests of %s, want 1", len(rs), id)
	}
	return rs[0]
}

// waitRequests waits until the origin saw n requests of case id, or ctx
// ends.
func (o *origin) waitRequests(ctx context.Context, id string, n int) ([]seen, error) {
	var rs []seen
	if err := o.wait(ctx, func() bool { rs = append([]seen(nil), o.seen[id]...); return len(rs) >= n }); err != nil {
		return rs, fmt.Errorf("the origin saw %d requests of %s, want %d: %w", len(rs), id, n, err)
	}
	return rs, nil
}

// wait waits until ok, called with the recorder locked, holds, or ctx ends.
func (o *origin) wait(ctx context.Context, ok func() bool) error {
	for {
		o.mu.Lock()
		done, ch := ok(), o.changed
		o.mu.Unlock()
		if done {
			return nil
		}
		select {
		case <-ch:
		case <-ctx.Done():
			return ctx.Err()
		}
	}
}

// holdChan returns the release channel of case id.
func (o *origin) holdChan(id string) chan struct{} {
	o.mu.Lock()
	defer o.mu.Unlock()
	ch, ok := o.release[id]
	if !ok {
		ch = make(chan struct{})
		o.release[id] = ch
	}
	return ch
}

// releaseCase lets every held request of case id answer.
func (o *origin) releaseCase(id string) {
	ch := o.holdChan(id)
	o.mu.Lock()
	defer o.mu.Unlock()
	select {
	case <-ch:
	default:
		close(ch)
	}
}

// releaseAll releases every held request, at cleanup.
func (o *origin) releaseAll() {
	o.mu.Lock()
	defer o.mu.Unlock()
	for _, ch := range o.release {
		select {
		case <-ch:
		default:
			close(ch)
		}
	}
}

// begin counts a request of case id in, and end counts it out.
func (o *origin) begin(id string) {
	o.mu.Lock()
	defer o.mu.Unlock()
	o.held[id]++
	o.peak[id] = max(o.peak[id], o.held[id])
	o.signalLocked()
}

func (o *origin) end(id string) {
	o.mu.Lock()
	defer o.mu.Unlock()
	o.held[id]--
	o.signalLocked()
}

// piece is one step of an event stream or a document of the origin: text, which
// goes out at once, and whether the response is over behind it, as a complete one
// (end) or cut off (cut).
type piece struct {
	text     string
	end, cut bool
}

// feed returns the channel the response of case id takes its pieces from.
func (o *origin) feed(id string) chan piece {
	o.mu.Lock()
	defer o.mu.Unlock()
	ch, ok := o.feeds[id]
	if !ok {
		ch = make(chan piece)
		o.feeds[id] = ch
	}
	return ch
}

// send gives the response of case id its next piece, once the one before went
// out.
func (o *origin) send(ctx context.Context, id string, p piece) error {
	select {
	case o.feed(id) <- p:
		return nil
	case <-ctx.Done():
		return fmt.Errorf("no response of %s takes a piece: %w", id, ctx.Err())
	}
}

// expectation is what the origin answers the upgrades of a case with: each of the
// first ones with the status that refusals has for it, and the others with a 101
// that has the fields of header, whose connection the server of the session takes
// to servers.
type expectation struct {
	t        testing.TB
	header   http.Header
	refusals []int
	servers  chan *wspeer.Peer
}

// expectSessions has the origin refuse as many upgrades of case id as refusals has
// statuses and begin a session for each that follows, the fields of header in its
// 101. It returns the channel the servers of the sessions come on, which ends with
// the test t.
func (o *origin) expectSessions(t testing.TB, id string, header http.Header, refusals ...int) <-chan *wspeer.Peer {
	t.Helper()
	e := &expectation{t: t, header: header, refusals: refusals, servers: make(chan *wspeer.Peer, 1)}
	o.mu.Lock()
	defer o.mu.Unlock()
	o.expects[id] = e
	return e.servers
}

// session answers the upgrade that a test expects for case id, and reports
// whether one does.
func (o *origin) session(w http.ResponseWriter, r *http.Request, id string) bool {
	refusal := 0
	o.mu.Lock()
	e := o.expects[id]
	if e != nil && len(e.refusals) > 0 {
		refusal, e.refusals = e.refusals[0], e.refusals[1:]
	}
	o.mu.Unlock()
	switch {
	case e == nil:
		return false
	case refusal != 0:
		w.WriteHeader(refusal)
		return true
	}
	h := http.Header{originHeader: {w.Header().Get(originHeader)}}
	for name, v := range e.header {
		h[name] = v
	}
	e.servers <- wspeer.Upgrade(e.t, w, r, h)
	return true
}

// given is an answer that a test gives the requests of a case, whatever path they
// have, or those for one path.
type given struct {
	status  int
	header  http.Header
	body    string
	trailer http.Header
	// held says that the origin answers once the case is released, cut that it breaks
	// the response off behind the body, and flaky that the first request of the case
	// gets a 503.
	held, cut, flaky bool
	// conditional says that the origin goes by the preconditions and the Range of a
	// request, against the ETag in header, so another status can take the place of 200.
	conditional bool
}

// answers has the origin answer every request of case id with a, but those for a path
// that has an answer of its own.
func (o *origin) answers(id string, a given) {
	o.mu.Lock()
	defer o.mu.Unlock()
	o.given[id] = a
}

// answersAt has the origin answer every request of case id for path with a.
func (o *origin) answersAt(id, path string, a given) { o.answers(id+" "+path, a) }

// give writes the answer that a test gave case id for the request number attempt of it,
// and reports whether there is one.
func (o *origin) give(w http.ResponseWriter, r *http.Request, id string, attempt int) bool {
	o.mu.Lock()
	a, ok := o.given[id+" "+r.URL.Path]
	if !ok {
		a, ok = o.given[id]
	}
	o.mu.Unlock()
	if !ok {
		return false
	}
	if a.flaky && attempt == 1 {
		w.WriteHeader(http.StatusServiceUnavailable)
		return true
	}
	if a.held {
		select {
		case <-o.holdChan(id):
		case <-r.Context().Done():
			return true
		}
	}
	maps.Copy(w.Header(), a.header)
	if a.conditional {
		http.ServeContent(w, r, "", time.Time{}, strings.NewReader(a.body))
		return true
	}
	w.WriteHeader(a.status)
	_, _ = io.WriteString(w, a.body)
	if a.cut || len(a.trailer) > 0 {
		// A short response over HTTP/1.1 has its length, and no trailer section, unless
		// it goes out before its end.
		_ = http.NewResponseController(w).Flush()
	}
	if a.cut {
		panic(http.ErrAbortHandler)
	}
	for name, values := range a.trailer {
		w.Header()[http.TrailerPrefix+name] = values
	}
	return true
}

// maxHeld returns the most requests of case id under way at once.
func (o *origin) maxHeld(id string) int {
	o.mu.Lock()
	defer o.mu.Unlock()
	return o.peak[id]
}

// waitHeld waits until exactly n requests of case id are under way, or ctx
// ends.
func (o *origin) waitHeld(ctx context.Context, id string, n int) error {
	var held int
	if err := o.wait(ctx, func() bool { held = o.held[id]; return held == n }); err != nil {
		return fmt.Errorf("%d requests of %s under way, want %d: %w", held, id, n, err)
	}
	return nil
}

// waitArrived waits until a request of case id reached the origin, which may
// have answered it since, or ctx ends.
func (o *origin) waitArrived(ctx context.Context, id string) error {
	if err := o.wait(ctx, func() bool { return o.peak[id] > 0 }); err != nil {
		return fmt.Errorf("no request of %s reached the origin: %w", id, err)
	}
	return nil
}

// signalLocked wakes the waiters of the recorder; the caller holds mu.
func (o *origin) signalLocked() {
	close(o.changed)
	o.changed = make(chan struct{})
}

// startWire starts the raw origin of upWire, which ends with the test:
// the cleanup closes the listener and every open connection and waits for
// their goroutines.
func (o *origin) startWire(t testing.TB) {
	t.Helper()
	ln := listenTCP(t)
	o.addrs[upWire] = ln.Addr().String()
	var (
		wg   sync.WaitGroup
		mu   sync.Mutex
		open = map[net.Conn]bool{}
	)
	wg.Add(1)
	go func() {
		defer wg.Done()
		for {
			c, err := ln.Accept()
			if err != nil {
				return
			}
			mu.Lock()
			open[c] = true
			mu.Unlock()
			wg.Add(1)
			go func() {
				defer wg.Done()
				o.serveWire(c)
				mu.Lock()
				delete(open, c)
				mu.Unlock()
			}()
		}
	}()
	t.Cleanup(func() {
		_ = ln.Close()
		mu.Lock()
		for c := range open {
			_ = c.Close()
		}
		mu.Unlock()
		wg.Wait()
	})
}

// startBlackhole starts the listener of upBlackhole: it accepts every
// connection and never answers; the cleanup closes them all.
func (o *origin) startBlackhole(t testing.TB) {
	t.Helper()
	ln := listenTCP(t)
	o.addrs[upBlackhole] = ln.Addr().String()
	var (
		mu    sync.Mutex
		conns []net.Conn
		done  = make(chan struct{})
	)
	go func() {
		defer close(done)
		for {
			c, err := ln.Accept()
			if err != nil {
				return
			}
			mu.Lock()
			conns = append(conns, c)
			mu.Unlock()
		}
	}()
	t.Cleanup(func() {
		_ = ln.Close()
		<-done
		mu.Lock()
		defer mu.Unlock()
		for _, c := range conns {
			_ = c.Close()
		}
	})
}

// wireGuard bounds one connection of the raw origin, a hang guard only.
const wireGuard = 30 * time.Second

// serveWire records one request head as it arrived, reads the body by the
// head's framing, answers 200 "ok" and closes the connection.
func (o *origin) serveWire(c net.Conn) {
	defer func() { _ = c.Close() }()
	_ = c.SetDeadline(time.Now().Add(wireGuard))
	br := bufio.NewReader(c)
	var head strings.Builder
	for {
		line, err := br.ReadString('\n')
		head.WriteString(line)
		if err != nil {
			return
		}
		if line == "\r\n" {
			break
		}
	}
	req, err := http.ReadRequest(bufio.NewReader(io.MultiReader(strings.NewReader(head.String()), br)))
	if err != nil {
		return
	}
	body, _ := io.ReadAll(io.LimitReader(req.Body, 16<<20))
	o.record(req.Header.Get(caseHeader), seen{
		Upstream: upWire, Proto: req.Proto, Method: req.Method, RequestURI: req.RequestURI, Host: req.Host,
		Header: req.Header, Body: body, Trailer: req.Trailer, RawHead: head.String(),
	})
	_, _ = io.WriteString(c, "HTTP/1.1 200 OK\r\n"+originHeader+": wire\r\nContent-Length: 2\r\nConnection: close\r\n\r\nok")
}

// headLines returns the field lines of a raw request head, without the
// request line, each as name and value with the name canonicalized.
func headLines(raw string) [][2]string {
	var out [][2]string
	lines := strings.Split(strings.TrimSuffix(raw, "\r\n\r\n"), "\r\n")
	for _, l := range lines[1:] {
		name, value, ok := strings.Cut(l, ":")
		if !ok {
			continue
		}
		out = append(out, [2]string{http.CanonicalHeaderKey(strings.TrimSpace(name)), strings.TrimSpace(value)})
	}
	return out
}

// fixedDate is the Date an origin response of bDate carries.
const fixedDate = "Mon, 02 Jan 2006 15:04:05 GMT"

// handler returns the origin handler of transport u.
func (o *origin) handler(u upstream) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		id := r.Header.Get(caseHeader)
		o.begin(id)
		defer o.end(id)
		behavior := path.Base(r.URL.Path)
		s := seen{
			Upstream: u, Proto: r.Proto, Method: r.Method, RequestURI: r.RequestURI, Host: r.Host,
			Header: r.Header.Clone(),
		}
		if r.TLS != nil {
			s.ALPN = r.TLS.NegotiatedProtocol
		}
		w.Header().Set(originHeader, u.String())
		if behavior == bHold {
			o.hold(w, r, id, s)
			return
		}
		body, err := io.ReadAll(io.LimitReader(r.Body, 16<<20))
		if err != nil {
			s.Body, s.Truncated = body, true
			o.record(id, s)
			panic(http.ErrAbortHandler)
		}
		s.Body, s.Trailer = body, r.Trailer.Clone()
		attempt := o.record(id, s)
		if o.give(w, r, id, attempt) {
			return
		}
		switch behavior {
		case bEvents:
			o.pieces(w, r, id, eventStreamType)
			return
		case bDocument:
			o.pieces(w, r, id, "application/json")
			return
		}
		subgraph := o.library[behavior] != nil
		if behavior == bGraphQL || behavior == bFlakyGraphQL && attempt > 1 || subgraph {
			switch {
			case s.subscribes():
				o.subscription(w, r, id)
			case subgraph:
				o.subgraph(w, r, id, behavior, body)
			default:
				graphQLService(w, r, body)
			}
			return
		}
		// The handshake of a connection that sessions share has the path of none.
		shared := r.Header.Get("Sec-WebSocket-Protocol") == wspeer.Multiplexed
		if (behavior == bSession || behavior == bFlakySession && attempt > 1 || shared) && o.session(w, r, id) {
			return
		}
		o.respond(w, r, u, behavior, attempt)
	})
}

// eventStreamType is the media type of an event stream.
const eventStreamType = "text/event-stream"

// subscribes reports whether a Node asked for a subscription with s: over a connection
// of graphql-transport-ws, or for an event stream, with the document first in the body and
// the word that says so first in that. A client may ask for the result of a query in an
// event stream too.
func (s seen) subscribes() bool {
	return s.Header.Get("Sec-WebSocket-Protocol") == modernProtocol ||
		s.Header.Get("Accept") == eventStreamType && bytes.HasPrefix(s.Body, []byte(`{"query":"subscription`))
}

// subscription answers the request of case id for a subscription, whose service the test
// plays: on the connection of a session that it expects, or with an event stream.
func (o *origin) subscription(w http.ResponseWriter, r *http.Request, id string) {
	if r.Method == http.MethodPost {
		o.pieces(w, r, id, eventStreamType)
		return
	}
	if !o.session(w, r, id) {
		http.Error(w, "nobody plays the service of this subscription", http.StatusNotImplemented)
	}
}

// pieces answers with the content of media that the test sends case id, which
// holds the request until a piece ends it or the request ends.
func (o *origin) pieces(w http.ResponseWriter, r *http.Request, id, media string) {
	w.Header().Set("Content-Type", media)
	rc := http.NewResponseController(w)
	_ = rc.Flush()
	for feed := o.feed(id); ; {
		select {
		case p := <-feed:
			_, _ = io.WriteString(w, p.text)
			_ = rc.Flush()
			switch {
			case p.cut:
				panic(http.ErrAbortHandler)
			case p.end:
				return
			}
		case <-r.Context().Done():
			return
		}
	}
}

// hold records the request head, then waits for the case's release or the
// request's end before answering 200. It passes over the body first: a server of
// HTTP/1.1 hears only behind that when the request ends.
func (o *origin) hold(w http.ResponseWriter, r *http.Request, id string, s seen) {
	o.record(id, s)
	_, _ = io.Copy(io.Discard, r.Body)
	select {
	case <-o.holdChan(id):
		w.Header().Set("Content-Type", "text/plain")
		_, _ = io.WriteString(w, "released")
	case <-r.Context().Done():
	}
}

// respond writes the answer of behavior.
func (o *origin) respond(w http.ResponseWriter, r *http.Request, u upstream, behavior string, attempt int) {
	h := w.Header()
	switch behavior {
	case bTrailers:
		h.Set("Trailer", "X-Trailer-Declared")
		h.Set("Content-Type", "text/plain")
		w.WriteHeader(http.StatusOK)
		_, _ = io.WriteString(w, "hello")
		h.Set("X-Trailer-Declared", "declared-value")
		h.Set(http.TrailerPrefix+"X-Trailer-Undeclared", "undeclared-value")
	case bRawTrailers:
		o.rawTrailers(w, u)
	case bConnTrailers:
		h.Set("Connection", "X-Trailer-Hop, X-Trailer-Hop-Late")
		h.Set("Trailer", "X-Trailer-Declared, X-Trailer-Hop")
		h.Set("Content-Type", "text/plain")
		w.WriteHeader(http.StatusOK)
		_, _ = io.WriteString(w, "hello")
		h.Set("X-Trailer-Declared", "declared-value")
		h.Set("X-Trailer-Hop", "hop-value")
		h.Set(http.TrailerPrefix+"X-Trailer-Undeclared", "undeclared-value")
		h.Set(http.TrailerPrefix+"X-Trailer-Hop-Late", "hop-late-value")
	case bHints:
		h.Set("Link", "</style.css>; rel=preload; as=style")
		w.WriteHeader(http.StatusEarlyHints)
		h.Del("Link")
		_, _ = io.WriteString(w, "ok")
	case bHopHints:
		h.Set("Link", "</style.css>; rel=preload; as=style")
		h.Set("Keep-Alive", "timeout=5")
		h.Set("Connection", "X-Hint-Private")
		h.Set("X-Hint-Private", "secret")
		w.WriteHeader(http.StatusEarlyHints)
		for _, f := range []string{"Link", "Keep-Alive", "Connection", "X-Hint-Private"} {
			h.Del(f)
		}
		_, _ = io.WriteString(w, "ok")
	case bInterim:
		w.WriteHeader(http.StatusContinue)
		w.WriteHeader(http.StatusProcessing)
		h.Set("Link", "</app.js>; rel=preload; as=script")
		w.WriteHeader(http.StatusEarlyHints)
		h.Del("Link")
		_, _ = io.WriteString(w, "ok")
	case bDate:
		h.Set("Date", fixedDate)
		h.Set("Server", "conformance-origin")
		_, _ = io.WriteString(w, "ok")
	case bNoDate:
		h["Date"] = nil
		_, _ = io.WriteString(w, "ok")
	case bNotModified:
		h.Set("ETag", `"v1"`)
		w.WriteHeader(http.StatusNotModified)
	case bSized:
		h.Set("Content-Length", "1234")
		h.Set("Content-Type", "application/octet-stream")
		w.WriteHeader(http.StatusOK)
		if r.Method != http.MethodHead {
			_, _ = w.Write(make([]byte, 1234))
		}
	case bHopByHop:
		h.Set("Connection", "X-Origin-Private")
		h.Set("X-Origin-Private", "secret")
		h.Set("Keep-Alive", "timeout=5")
		h.Set("Proxy-Authenticate", `Basic realm="origin"`)
		h.Set("Proxy-Connection", "keep-alive")
		h.Set("X-Origin-Public", "public")
		_, _ = io.WriteString(w, "ok")
	case bFlakySession, bFlakyGraphQL:
		w.WriteHeader(http.StatusServiceUnavailable)
	case bFlaky:
		if attempt == 1 {
			w.WriteHeader(http.StatusServiceUnavailable)
			return
		}
		_, _ = io.WriteString(w, "ok")
	case bFlakyEvents:
		if attempt == 1 {
			w.WriteHeader(http.StatusServiceUnavailable)
			return
		}
		h.Set("Content-Type", eventStreamType)
		_, _ = io.WriteString(w, "data: one\n\n")
		_ = http.NewResponseController(w).Flush()
		_, _ = io.WriteString(w, "data: two\n\n")
	case bBig:
		size, _ := strconv.Atoi(r.URL.Query().Get("size"))
		h.Set("Content-Length", strconv.Itoa(size))
		buf := make([]byte, 32<<10)
		for size > 0 {
			n := min(size, len(buf))
			if _, err := w.Write(buf[:n]); err != nil {
				return
			}
			size -= n
		}
	case bVia:
		h.Set("Via", "1.1 origin-proxy")
		_, _ = io.WriteString(w, "ok")
	case bAltSvc:
		h.Set("Alt-Svc", originAltSvc)
		_, _ = io.WriteString(w, "ok")
	case bCut:
		h.Set("Content-Type", "text/plain")
		_, _ = io.WriteString(w, cutContent)
		_ = http.NewResponseController(w).Flush()
		select {
		case <-o.holdChan(r.Header.Get(caseHeader)):
		case <-r.Context().Done():
		}
		panic(http.ErrAbortHandler)
	case bJSON:
		h.Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, `{"origin":"`+u.String()+`"}`)
	case bForms:
		writeForm(w, r)
	default:
		h.Set("Content-Type", "text/plain")
		_, _ = io.WriteString(w, "ok")
	}
}

// writeForm writes the bForms response to r, which a shared cache may store.
func writeForm(w http.ResponseWriter, r *http.Request) {
	h, form := w.Header(), r.URL.Query().Get("form")
	h.Set("Cache-Control", "max-age=600")
	h.Set("Vary", "Accept-Encoding, Accept-Charset")
	h.Set("Etag", cardTag)
	h.Set("Content-Type", "application/json")
	content := []byte(cardContent())
	if strings.Contains(r.Header.Get("Accept-Charset"), "utf-16") {
		h.Set("Content-Type", "application/json; charset=utf-16")
		content = []byte{0xfe, 0xff}
		for _, u := range utf16.Encode([]rune(cardContent())) {
			content = binary.BigEndian.AppendUint16(content, u)
		}
	}
	if form == "gzip" || strings.Contains(r.Header.Get("Accept-Encoding"), "gzip") {
		h.Set("Content-Encoding", "gzip")
		var b bytes.Buffer
		zw := gzip.NewWriter(&b)
		_, _ = zw.Write(content)
		_ = zw.Close()
		content = b.Bytes()
	}
	if form == "part" || r.Header.Get("Range") != "" {
		h.Set("Content-Range", fmt.Sprintf("bytes 0-%d/%d", len(content)-1, len(content)))
		w.WriteHeader(http.StatusPartialContent)
	}
	_, _ = w.Write(content)
}

// rawTrailers writes a chunked response by hand whose trailer section
// holds a declared field, an undeclared one, and hop-by-hop and framing
// fields that net/http's server refuses to send: an HTTP/1.1 transport
// only; on HTTP/2 and HTTP/3 it answers like bTrailers.
func (o *origin) rawTrailers(w http.ResponseWriter, u upstream) {
	hj, ok := w.(http.Hijacker)
	if !u.isH1() || !ok {
		h := w.Header()
		h.Set("Trailer", "X-Trailer-Declared")
		w.WriteHeader(http.StatusOK)
		_, _ = io.WriteString(w, "hello")
		h.Set("X-Trailer-Declared", "declared-value")
		h.Set(http.TrailerPrefix+"X-Trailer-Undeclared", "undeclared-value")
		return
	}
	c, brw, err := hj.Hijack()
	if err != nil {
		return
	}
	defer func() { _ = c.Close() }()
	writeRawTrailers(brw.Writer)
}

// writeRawTrailers writes the bRawTrailers response.
func writeRawTrailers(bw *bufio.Writer) {
	_, _ = io.WriteString(bw, "HTTP/1.1 200 OK\r\n"+
		originHeader+": raw\r\n"+
		"Content-Type: text/plain\r\n"+
		"Trailer: X-Trailer-Declared\r\n"+
		"Transfer-Encoding: chunked\r\n"+
		"Connection: close\r\n\r\n"+
		"5\r\nhello\r\n0\r\n"+
		"X-Trailer-Declared: declared-value\r\n"+
		"X-Trailer-Undeclared: undeclared-value\r\n"+
		"Keep-Alive: timeout=5\r\n"+
		"Proxy-Authenticate: Basic\r\n"+
		"Content-Length: 5\r\n"+
		"Trailer: X-Sneaky\r\n\r\n")
	_ = bw.Flush()
}
