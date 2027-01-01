// Copyright 2027 Revington
// SPDX-License-Identifier: Apache-2.0

package control

import (
	"context"
	"crypto/tls"
	"crypto/x509"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math/big"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/ravindu-rev/ruralz/internal/control/access"
	"github.com/ravindu-rev/ruralz/internal/control/join"
	"github.com/ravindu-rev/ruralz/internal/control/pki"
	"github.com/ravindu-rev/ruralz/internal/control/replicadir"
	"github.com/ravindu-rev/ruralz/internal/controlstore"
	"github.com/ravindu-rev/ruralz/internal/gen/proto/ruralz/control/v1/controlv1connect"
	"github.com/ravindu-rev/ruralz/internal/nodecert"
	"github.com/ravindu-rev/ruralz/internal/portlimit"
	"github.com/ravindu-rev/ruralz/internal/portlimit/portlimittest"
	"github.com/ravindu-rev/ruralz/internal/telemetry/aggregate"
	"github.com/ravindu-rev/ruralz/internal/testkit/promtext"
)

// at returns where a port of the replica listens.
func (n *node) at(port int) string {
	switch port {
	case PortAPI:
		return n.r.lns[0].Addr().String()
	case PortStream:
		return n.r.lns[1].Addr().String()
	case PortAdmin:
		return n.r.lns[2].Addr().String()
	default:
		return n.advertise()
	}
}

// connections returns the metrics of the connections of a port: how many are
// open, and how many were refused. It moves the clock, as the readers of the
// metrics share what was collected within a second.
func (n *node) connections(t *testing.T, port int) (open, refused float64) {
	t.Helper()
	n.h.clk.Fake.Advance(aggregate.ReuseWindow)
	rec := httptest.NewRecorder()
	n.r.rt.MetricsHandler().ServeHTTP(rec, httptest.NewRequestWithContext(t.Context(), http.MethodGet, "/metrics", nil))
	set, err := promtext.ParseBytes(rec.Body.Bytes())
	if err != nil {
		t.Fatal(err)
	}
	labels := promtext.L("port", strconv.Itoa(port))
	return set.Sum("ruralz_control_connections", labels), set.Sum("ruralz_control_connections_refused_total", labels)
}

// opens waits until as many connections of 8090, 8091 or 9902 are open. It
// leaves the clock alone.
func (n *node) opens(t *testing.T, port int, want int64) {
	t.Helper()
	ln := n.r.lns[slices.Index([]int{PortAPI, PortStream, PortAdmin}, port)].(*portlimit.Listener)
	waitFor(t, fmt.Sprintf("%d open connections of %d", want, port), func() bool { return ln.Open() == want })
}

// counts waits until the metrics of a port tell of as many open and refused
// connections.
func (n *node) counts(t *testing.T, port int, open, refused float64) {
	t.Helper()
	waitFor(t, fmt.Sprintf("metrics of %d that count %v open and %v refused connections", port, open, refused), func() bool {
		o, r := n.connections(t, port)
		return o == open && r == refused
	})
}

// refusals returns the log records of the connections that a port refused.
func (n *node) refusals(port int) []map[string]any {
	var out []map[string]any
	for line := range strings.Lines(n.out.String()) {
		var record map[string]any
		if json.Unmarshal([]byte(line), &record) == nil && record["msg"] == "connections were refused" && record["listener"] == n.at(port) {
			out = append(out, record)
		}
	}
	return out
}

// tlsOf returns the client side of TLS to a port of the replica, without a
// certificate, for a protocol.
func (n *node) tlsOf(t *testing.T, port int, proto string) *tls.Config {
	t.Helper()
	kind := pki.KindServer
	if port == PortPeer {
		kind = pki.KindPeer
	}
	ca, err := n.r.ca.CA(kind)
	if err != nil {
		t.Fatal(err)
	}
	roots := x509.NewCertPool()
	roots.AddCert(ca)
	return &tls.Config{RootCAs: roots, ServerName: n.host(), MinVersion: tls.VersionTLS13, NextProtos: []string{proto}, Time: n.h.clk.Now}
}

// caller is a client of 8090, 8091 or 9902 with one connection, which it keeps
// between its requests.
type caller struct {
	t *testing.T
	*http.Client
	tr  *http.Transport
	url string
}

func (n *node) caller(t *testing.T, port int, proto string) *caller {
	t.Helper()
	c := &caller{t: t, tr: &http.Transport{MaxConnsPerHost: 1, ForceAttemptHTTP2: proto == "h2"}, url: "http://" + n.at(port)}
	if port != PortAdmin {
		c.url, c.tr.TLSClientConfig = "https://"+n.at(port), n.tlsOf(t, port, proto)
	}
	c.Client = &http.Client{Transport: c.tr}
	t.Cleanup(c.CloseIdleConnections)
	return c
}

// request returns a request, which has a body that begins with start and goes
// on for as long as the test, unless start is empty.
func (c *caller) request(method, path, start string) *http.Request {
	c.t.Helper()
	var body io.Reader
	if start != "" {
		r, w := io.Pipe()
		c.t.Cleanup(func() { _ = w.Close() })
		go func() { _, _ = io.WriteString(w, start) }()
		body = r
	}
	ctx, cancel := context.WithTimeout(c.t.Context(), waitBound)
	c.t.Cleanup(cancel)
	req, err := http.NewRequestWithContext(ctx, method, c.url+path, body)
	if err != nil {
		c.t.Fatal(err)
	}
	return req
}

// get returns the status of a GET, whose answer it reads to its end.
func (c *caller) get(path string) (int, error) {
	c.t.Helper()
	resp, err := c.Do(c.request(http.MethodGet, path, ""))
	if err != nil {
		return 0, err
	}
	defer func() { _ = resp.Body.Close() }()
	_, err = io.Copy(io.Discard, resp.Body)
	return resp.StatusCode, err
}

// joining opens a connection to 8092 as a replica does that joins, which has
// no certificate yet and sends its token next.
func (n *node) joining(t *testing.T) net.Conn {
	t.Helper()
	d := tls.Dialer{Config: n.tlsOf(t, PortPeer, string(controlstore.ClassJoin))}
	c, err := d.DialContext(t.Context(), "tcp", n.at(PortPeer))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = c.Close() })
	return c
}

// occupy opens a connection to a port that stays until end is called: it is
// idle after an answer, or waits for the message of a Join.
func (n *node) occupy(t *testing.T, port int) (end func()) {
	t.Helper()
	path, proto := "/healthz", "http/1.1"
	switch port {
	case PortPeer:
		c := n.joining(t)
		return func() { _ = c.Close() }
	case PortAPI:
		path = "/console/"
	case PortStream:
		path, proto = "/v2/", "h2"
	}
	c := n.caller(t, port, proto)
	if _, err := c.get(path); err != nil {
		t.Fatalf("GET %s of %d: %v", path, port, err)
	}
	return c.CloseIdleConnections
}

// ends expects the end of a connection before a byte came over it.
func ends(t *testing.T, c net.Conn) {
	t.Helper()
	_ = c.SetReadDeadline(time.Now().Add(waitBound))
	if n, err := c.Read(make([]byte, 1)); n != 0 || errors.Is(err, os.ErrDeadlineExceeded) {
		t.Errorf("the connection goes on: %d bytes, %v", n, err)
	}
}

// TestPortCeilings: each port takes as many connections as its ceiling and
// closes the next one at once, which has sent nothing yet, not even a
// handshake. Once one of the others is closed, there is room again. The
// metrics count both, and the first of the refused connections is logged.
func TestPortCeilings(t *testing.T) {
	h := newHarness(t)
	h.tweak = func(o *Options) { o.ceilings = func(int) ceiling { return ceiling{all: 2} } }
	n := h.firstServe("")
	ports := []int{PortAPI, PortStream, PortAdmin}
	if h.database == "" {
		ports = append(ports, PortPeer)
	}
	for _, port := range ports {
		t.Run(strconv.Itoa(port), func(t *testing.T) {
			end := n.occupy(t, port)
			n.occupy(t, port)
			n.counts(t, port, 2, 0)
			for range 2 {
				c, err := (&net.Dialer{}).DialContext(t.Context(), "tcp", n.at(port))
				if err != nil {
					t.Fatal(err)
				}
				ends(t, c)
				_ = c.Close()
			}
			n.counts(t, port, 2, 2)
			if got := n.refusals(port); len(got) != 1 || got[0]["level"] != "WARN" || got[0]["count"] != 1.0 || got[0]["bound"] != 2.0 {
				t.Errorf("the log says %v of the refused connections, want one record", got)
			}
			end()
			n.counts(t, port, 1, 2)
			n.occupy(t, port)
			n.counts(t, port, 2, 2)
		})
	}
}

// TestStreamCeilingWithoutACertificate: 8091 closes a connection without a
// Node's certificate, once its handshake tells, when it has as many of them as
// it takes, and keeps the rest of its room for the Nodes that have one.
func TestStreamCeilingWithoutACertificate(t *testing.T) {
	h := newHarness(t)
	h.tweak = func(o *Options) {
		o.ceilings = func(port int) ceiling {
			if port == PortStream {
				return ceiling{all: 4, uncertified: 1}
			}
			return ceilingOf(port)
		}
	}
	n := h.firstServe("")
	b := h.bootstrap(t, n)
	n.defineShop(t)
	n.openEpoch(t)
	nodes := make([]*gateway, 2)
	for i := range nodes {
		nodes[i] = h.enrolled(t, n, b.c.mint(bearer(b.adminToken)))
		n.opens(t, PortStream, 0)
	}

	end := n.occupy(t, PortStream)
	if status, err := n.caller(t, PortStream, "h2").get("/v2/"); err == nil {
		t.Errorf("a second client without a certificate is answered %d", status)
	}
	n.counts(t, PortStream, 1, 1)
	if got := n.refusals(PortStream); len(got) != 1 || got[0]["bound"] != 1.0 || !strings.Contains(got[0]["reason"].(string), "without a certificate") {
		t.Errorf("the log says %v of the refused connection", got)
	}
	for _, g := range nodes {
		g.beat(g.open(n))
	}
	n.opens(t, PortStream, 3)
	end()
	n.opens(t, PortStream, 2)
	n.occupy(t, PortStream)
}

// TestStreamCeilingOfANode: 8091 closes a connection of a Node, once its
// handshake tells, when it has as many of that Node as it takes, and goes on to
// serve it and every other Node. The log names the Node.
func TestStreamCeilingOfANode(t *testing.T) {
	h := newHarness(t)
	h.tweak = func(o *Options) {
		o.ceilings = func(port int) ceiling {
			if port == PortStream {
				return ceiling{all: 100, uncertified: 100, client: 2}
			}
			return ceilingOf(port)
		}
	}
	n := h.firstServe("")
	b := h.bootstrap(t, n)
	n.defineShop(t)
	n.openEpoch(t)
	busy, other := h.enrolled(t, n, b.c.mint(bearer(b.adminToken))), h.enrolled(t, n, b.c.mint(bearer(b.adminToken)))
	n.opens(t, PortStream, 0)

	s := busy.open(n)
	busy.beat(s)
	pulls := make([]*caller, 2)
	for i := range pulls {
		pulls[i] = n.caller(t, PortStream, "h2")
		pulls[i].tr.TLSClientConfig.Certificates = []tls.Certificate{*busy.cert}
	}
	if status, err := pulls[0].get("/v2/"); err != nil || status != http.StatusOK {
		t.Fatalf("a pull beside the Control Stream: %d, %v", status, err)
	}
	if status, err := pulls[1].get("/v2/"); err == nil {
		t.Errorf("the third connection of a Node is answered %d", status)
	}
	n.counts(t, PortStream, 2, 1)
	if got := n.refusals(PortStream); len(got) != 1 || got[0]["bound"] != 2.0 || got[0]["client"] != shop+"/"+busy.id {
		t.Errorf("the log says %v of the refused connection, want one record that names the Node %s", got, busy.id)
	}
	busy.beat(s)
	other.beat(other.open(n))
	pulls[0].CloseIdleConnections()
	n.opens(t, PortStream, 2)
	if status, err := pulls[1].get("/v2/"); err != nil || status != http.StatusOK {
		t.Errorf("a pull after the other one has ended: %d, %v", status, err)
	}
}

// TestCountNode: every certificate of a Node counts for it, a renewed one too,
// one of another Cluster for another Node, and all that name no Node for one
// client.
func TestCountNode(t *testing.T) {
	const a, b = "01J9ZK3M7Q8R2T4V6X8Y0A1B2C", "01J9ZK3M7Q8R2T4V6X8Y0A1B2D"
	shown := func(serial int64, uris ...*url.URL) tls.ConnectionState {
		leaf := &x509.Certificate{SerialNumber: big.NewInt(serial), URIs: uris}
		return tls.ConnectionState{PeerCertificates: []*x509.Certificate{leaf}, VerifiedChains: [][]*x509.Certificate{{leaf}}}
	}
	node := func(cluster, id string) *url.URL { return nodecert.Identity{Cluster: cluster, NodeID: id}.URI() }
	pipes := portlimittest.NewListener(t)
	ln := portlimit.Listen(pipes, portlimit.Options{MaxClient: 1, MaxUncertified: 1})
	for i, tt := range []struct {
		name  string
		state tls.ConnectionState
		over  bool
	}{
		{"a Node", shown(1, node("prod", a)), false},
		{"its renewed certificate", shown(2, node("prod", a)), true},
		{"another Node", shown(3, node("prod", b)), false},
		{"a Node of another Cluster", shown(4, node("edge", a)), false},
		{"a certificate that names no Node", shown(5), false},
		{"another one that names two", shown(6, node("prod", a), node("prod", b)), true},
		{"no certificate", tls.ConnectionState{}, false},
		{"no certificate that is verified", tls.ConnectionState{PeerCertificates: shown(7, node("prod", a)).PeerCertificates}, true},
	} {
		pipes.Dial(t)
		c, err := ln.Accept()
		if err != nil {
			t.Fatal(err)
		}
		if err := countNode(c, tt.state); errors.Is(err, portlimit.ErrCeiling) != tt.over {
			t.Errorf("connection %d, %s: %v, want it refused: %v", i+1, tt.name, err, tt.over)
		}
	}
}

// TestFileDescriptorWarning: a replica warns at its start when the process may
// have fewer files open than the connections of its ports and its own files
// come to, and starts all the same. One without 8092 needs none for that port.
func TestFileDescriptorWarning(t *testing.T) {
	need := uint64(2_000 + 20_000 + 5_000 + 256 + 512 + 1_024)
	if onDatabase != nil {
		need -= 5_000
	}
	for name, tt := range map[string]struct {
		limit   uint64
		limited bool
		warns   bool
	}{
		"fewer":    {need - 1, true, true},
		"enough":   {need, true, false},
		"no limit": {0, false, false},
	} {
		t.Run(name, func(t *testing.T) {
			h := newHarness(t)
			h.tweak = func(o *Options) { o.fileLimit = func() (uint64, bool) { return tt.limit, tt.limited } }
			n := h.firstServe("")
			var got []map[string]any
			for line := range strings.Lines(n.out.String()) {
				var record map[string]any
				if json.Unmarshal([]byte(line), &record) == nil && record["msg"] == "file descriptor limit is below the connection ceilings" {
					got = append(got, record)
				}
			}
			if len(got) != 0 != tt.warns {
				t.Fatalf("the log says %v, want a warning: %v", got, tt.warns)
			}
			if tt.warns && (len(got) != 1 || got[0]["level"] != "WARN" || got[0]["limit"] != strconv.FormatUint(need-1, 10) || got[0]["needed"] != strconv.FormatUint(need, 10)) {
				t.Errorf("the log says %v, want one warning of %d where %d are needed", got, need-1, need)
			}
		})
	}
}

// TestPeerCeilingWithoutACertificate: 8092 closes a connection without a peer
// certificate when it has as many replicas that join as it takes, while the
// replicas of the deployment go on.
func TestPeerCeilingWithoutACertificate(t *testing.T) {
	h := newGroup(t)
	h.tweak = func(o *Options) {
		o.ceilings = func(port int) ceiling {
			if port == PortPeer {
				return ceiling{all: 100, uncertified: 1}
			}
			return ceilingOf(port)
		}
	}
	n := h.firstServe("")
	other := h.joined(t, n, "")

	// The replica may have the second handshake before the first.
	over := make(chan int, 2)
	conns := []net.Conn{n.joining(t), n.joining(t)}
	for i, c := range conns {
		go func() {
			_, _ = c.Read(make([]byte, 1))
			over <- i
		}()
	}
	refused := portlimittest.Receive(t, "the end of one of two Joins", over)
	waitFor(t, "a refused connection of 8092", func() bool {
		_, got := n.connections(t, PortPeer)
		return got == 1
	})
	if rep := other.client(t).call(http.MethodPost, "/api/v1/session", map[string]string{"user": "eve", "password": "-"}, nil); rep.code() != access.CodeAuthentication {
		t.Errorf("a request that the follower forwards is answered %d %s", rep.status, rep.body)
	}
	_ = conns[1-refused].Close()
	portlimittest.Receive(t, "the end of the other Join", over)

	tok, err := n.r.joiner.Mint(t.Context(), join.MintOptions{Peer: n.advertise()})
	if err != nil {
		t.Fatal(err)
	}
	waitFor(t, "room for the next Join", func() bool {
		_, err = h.joinClient().JoinDir(t.Context(), replicadir.Dir{Root: t.TempDir()}, tok.String(), "", "127.0.0.1:1")
		return err == nil
	})
}

// raw opens a connection to 8090 or 9902 for HTTP/1.1.
func (n *node) raw(t *testing.T, port int) *portlimittest.Client {
	t.Helper()
	conn, err := (&net.Dialer{}).DialContext(t.Context(), "tcp", n.at(port))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = conn.Close() })
	_ = conn.SetDeadline(time.Now().Add(waitBound))
	if port == PortAPI {
		conn = tls.Client(conn, n.tlsOf(t, port, "http/1.1"))
	}
	return portlimittest.NewClient(t, conn)
}

// untimely moves the replica's clock to a time at which no other timer of the
// replica began, and returns the time that is d from then.
func (h *harness) untimely(d time.Duration) time.Time {
	h.clk.Fake.Advance(time.Millisecond + 7*time.Nanosecond)
	return h.clk.Now().Add(d)
}

// TestLateBodiesOfThePorts: a request of 8090 or 9902 whose body is not there
// 10 s after its header ends with its connection, after an answer where the
// REST API has one to give.
func TestLateBodiesOfThePorts(t *testing.T) {
	h := newHarness(t)
	n := h.firstServe("")
	for _, tt := range []struct {
		name    string
		port    int
		request string
		status  int
		says    string
	}{
		{"an operation of the REST API", PortAPI, "POST /api/v1/session", http.StatusBadRequest, "the request body did not arrive within 10s"},
		{"a path of 8090 that is not there", PortAPI, "GET /nothing", http.StatusNotFound, "no operation GET /nothing"},
		{"a file of Ruralz Console", PortAPI, "GET /console/", 0, ""},
		{"the metrics", PortAdmin, "GET /metrics", 0, ""},
		{"a path of 9902 that is not there", PortAdmin, "GET /nothing", 0, ""},
	} {
		t.Run(tt.name, func(t *testing.T) {
			c := n.raw(t, tt.port)
			late := h.untimely(portlimit.BodyTime)
			c.Send(tt.request + " HTTP/1.1\r\nHost: c\r\nContent-Length: 40\r\n\r\n{")
			portlimittest.Due(t, h.clk.Fake, late)
			h.clk.Fake.Advance(portlimit.BodyTime - time.Nanosecond)
			n.opens(t, tt.port, 1)
			h.clk.Fake.Advance(time.Nanosecond)
			if tt.status != 0 {
				resp := c.Answer()
				if text := c.Text(resp); resp.StatusCode != tt.status || !resp.Close || !strings.Contains(text, tt.says) {
					t.Errorf("the answer is %d %s, want %d and the end of the connection", resp.StatusCode, text, tt.status)
				}
			}
			c.Closed()
			n.opens(t, tt.port, 0)
		})
	}
}

// TestCallsOf8091: an Enroll whose message is not there after 10 s ends with
// its stream alone, a call that is no RPC is answered whatever goes on of its
// body, and a Control Stream lasts, as long as its Node sends Heartbeats.
func TestCallsOf8091(t *testing.T) {
	h := newHarness(t)
	n := h.firstServe("")
	b := h.bootstrap(t, n)
	n.defineShop(t)
	n.openEpoch(t)
	g := h.enrolled(t, n, b.c.mint(bearer(b.adminToken)))
	s := g.open(n)
	g.beat(s)

	c := n.caller(t, PortStream, "h2")
	rpc := func(path string) *http.Request {
		req := c.request(http.MethodPost, path, "\x00\x00\x00\x01\x00")
		req.Header.Set("Content-Type", "application/grpc")
		return req
	}
	type result struct {
		status, grpc string
		err          error
	}
	enrolled, req := make(chan result, 1), rpc(controlv1connect.ControlStreamEnrollProcedure)
	late := h.untimely(portlimit.BodyTime)
	go func() {
		resp, err := c.Do(req)
		if err != nil {
			enrolled <- result{err: err}
			return
		}
		defer func() { _ = resp.Body.Close() }()
		_, err = io.Copy(io.Discard, resp.Body)
		enrolled <- result{resp.Status, resp.Header.Get("Grpc-Status") + resp.Trailer.Get("Grpc-Status"), err}
	}()
	portlimittest.Due(t, h.clk.Fake, late)
	h.clk.Fake.Advance(portlimit.BodyTime - time.Nanosecond)
	if resp, err := c.Do(rpc("/ruralz.control.v1.Nothing/Nothing")); err != nil || resp.Header.Get("Grpc-Status") != grpcUnimplemented {
		t.Errorf("an unknown RPC whose body goes on: %+v, %v", resp, err)
	} else {
		_ = resp.Body.Close()
	}
	select {
	case got := <-enrolled:
		t.Fatalf("the Enroll ended before its time: %+v", got)
	default:
	}
	h.clk.Fake.Advance(time.Nanosecond)
	if got := portlimittest.Receive(t, "the end of the Enroll", enrolled); got.err == nil && (got.grpc == "" || got.grpc == "0") {
		t.Errorf("a late Enroll is answered %s with the gRPC status %q", got.status, got.grpc)
	}
	if status, err := c.get("/v2/"); err != nil || status != http.StatusUnauthorized {
		t.Errorf("the next call of the connection: %d, %v", status, err)
	}
	for range 3 {
		h.clk.Fake.Advance(portlimit.BodyTime)
		g.beat(s)
	}
	// That of the Control Stream and that of the calls.
	n.opens(t, PortStream, 2)
}

// TestAnswersThatNobodyTakes: 30 s after a client of 8090 or 9902 takes nothing
// more of an answer, the connection closes.
func TestAnswersThatNobodyTakes(t *testing.T) {
	h := newHarness(t)
	pipes := map[int]*portlimittest.Listener{PortAPI: portlimittest.NewListener(t), PortAdmin: portlimittest.NewListener(t)}
	h.tweak = func(o *Options) {
		listen := o.Listen
		o.Listen = func(ctx context.Context, port int, loopback bool) (net.Listener, error) {
			if ln := pipes[port]; ln != nil {
				return ln, nil
			}
			return listen(ctx, port, loopback)
		}
	}
	n := h.firstServe("")
	for port, path := range map[int]string{PortAPI: "/console/", PortAdmin: "/metrics"} {
		t.Run(strconv.Itoa(port), func(t *testing.T) {
			conn := pipes[port].Dial(t)
			if port == PortAPI {
				conn = tls.Client(conn, n.tlsOf(t, port, "http/1.1"))
			}
			c := portlimittest.NewClient(t, conn)
			if tc, ok := conn.(*tls.Conn); ok {
				if err := tc.HandshakeContext(t.Context()); err != nil {
					t.Fatal(err)
				}
			}
			late := h.untimely(portlimit.StallTime)
			c.Send("GET " + path + " HTTP/1.1\r\nHost: c\r\nAuthorization: Bearer operator-token-0123456789\r\n\r\n")
			portlimittest.Due(t, h.clk.Fake, late)
			h.clk.Fake.Advance(portlimit.StallTime - time.Nanosecond)
			n.opens(t, port, 1)
			h.clk.Fake.Advance(time.Nanosecond)
			n.opens(t, port, 0)
		})
	}
}

// TestStreamsThatNobodyTakes: over HTTP/2, 30 s after a client takes nothing
// more of an answer, its stream ends, on 8090 and 8091 alike, and the
// connection serves the next request.
func TestStreamsThatNobodyTakes(t *testing.T) {
	h := newHarness(t)
	n := h.firstServe("")
	for port, path := range map[int]string{PortAPI: "/console/", PortStream: "/v2/"} {
		t.Run(strconv.Itoa(port), func(t *testing.T) {
			c := n.caller(t, port, "h2")
			c.tr.HTTP2 = &http.HTTP2Config{MaxReceiveBufferPerStream: 1}
			late := h.untimely(portlimit.StallTime)
			resp, err := c.Do(c.request(http.MethodGet, path, ""))
			if err != nil {
				t.Fatal(err)
			}
			defer func() { _ = resp.Body.Close() }()
			portlimittest.Due(t, h.clk.Fake, late)
			h.clk.Fake.Advance(portlimit.StallTime)
			// The stream is over once its reset is there, which the byte that
			// the client has may come before.
			waitFor(t, "the end of the answer", func() bool { return h.clk.BlockUntilDue(canceled(t), late) != nil })
			if b, err := io.ReadAll(resp.Body); err == nil {
				t.Errorf("the client reads all %d bytes", len(b))
			}
			if status, err := c.get(path); err != nil || resp.ProtoMajor != 2 || status != resp.StatusCode {
				t.Errorf("the next request of the connection: %d, %v", status, err)
			}
			n.opens(t, port, 1)
			c.CloseIdleConnections()
			n.opens(t, port, 0)
		})
	}
}

// canceled returns a context that is over.
func canceled(t *testing.T) context.Context {
	t.Helper()
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	return ctx
}

// TestPortBounds: 8090, 8091 and 9902 leave a client 10 s for the header, the
// handshake before it included, and 120 s without a request, and ping an
// HTTP/2 client that is silent for 15 s, which has 10 s to answer. Over HTTP/2
// a client has 250 requests at a time, frames of 16 KiB, and a bound on what it
// sends ahead. No bound ends an answer that takes long. The ceilings are those
// of the documents.
func TestPortBounds(t *testing.T) {
	h := newHarness(t)
	n := h.firstServe("")
	for port, srv := range map[int]*http.Server{PortAPI: n.r.api, PortStream: n.r.stream, PortAdmin: n.r.admin} {
		if srv.ReadHeaderTimeout != 10*time.Second || srv.IdleTimeout != 120*time.Second || srv.ReadTimeout != 0 || srv.WriteTimeout != 0 || srv.MaxHeaderBytes != 256<<10 {
			t.Errorf("%d: a header has %s and %d bytes, an idle connection %s, a request %s and an answer %s",
				port, srv.ReadHeaderTimeout, srv.MaxHeaderBytes, srv.IdleTimeout, srv.ReadTimeout, srv.WriteTimeout)
		}
		// What one client of 9902 or 8091 may send ahead, in all and for a
		// request. An upload to 8090 takes as much as it gets.
		ahead := [2]int{256 << 10, 64 << 10}
		if port == PortAPI {
			ahead = [2]int{1 << 20, 1 << 20}
		}
		if c := srv.HTTP2; c == nil || c.SendPingTimeout != 15*time.Second || c.PingTimeout != 10*time.Second || c.MaxConcurrentStreams != 250 ||
			c.MaxReadFrameSize != 16<<10 || [2]int{c.MaxReceiveBufferPerConnection, c.MaxReceiveBufferPerStream} != ahead {
			t.Errorf("%d: the HTTP/2 settings are %+v", port, c)
		}
	}
	if got := n.r.stream.HTTP2.WriteByteTimeout; got != 30*time.Second {
		t.Errorf("a connection of 8091 whose client takes nothing ends after %s, want 30s", got)
	}
	for port, want := range map[int]ceiling{
		PortAPI: {all: 2_000}, PortStream: {all: 20_000, uncertified: 1_000, client: 256}, PortPeer: {all: 5_000, uncertified: 64}, PortAdmin: {all: 256}, PortWebhook: {},
	} {
		if got := n.r.o.ceiling(port); got != want {
			t.Errorf("the ceiling of %d is %+v, want %+v", port, got, want)
		}
	}
}

// TestAdminPortOnlyReads: 9902 answers GET and HEAD and no other method, so no
// endpoint has a body to read.
func TestAdminPortOnlyReads(t *testing.T) {
	h := newHarness(t)
	n := h.firstServe("")
	c := n.caller(t, PortAdmin, "http/1.1")
	for _, path := range []string{"/healthz", "/readyz", "/metrics", "/debug/pprof/symbol"} {
		for method, want := range map[string]int{http.MethodGet: http.StatusOK, http.MethodHead: http.StatusOK, http.MethodPost: http.StatusMethodNotAllowed} {
			req := c.request(method, path, "")
			req.Header.Set("Authorization", "Bearer operator-token-0123456789")
			resp, err := c.Do(req)
			if err != nil {
				t.Fatal(err)
			}
			_, _ = io.Copy(io.Discard, resp.Body)
			_ = resp.Body.Close()
			if resp.StatusCode != want {
				t.Errorf("%s %s = %d, want %d", method, path, resp.StatusCode, want)
			}
		}
	}
}
