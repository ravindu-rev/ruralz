// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

//go:build integration

package protocol

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"net/http"
	"regexp"
	"slices"
	"testing"
	"time"

	"github.com/quic-go/quic-go"
	"github.com/quic-go/quic-go/http3"

	"github.com/ravindu-rev/ruralz/internal/config/diag"
	"github.com/ravindu-rev/ruralz/internal/gateway/drain"
)

// Documents of the HTTP/3 side of a listener: its discovery and Hot Reload,
// the FIPS refusal and the binary upgrade.
const (
	http3Doc    = "docs/architecture/03-data-plane.md#listeners-and-protocols"
	earlyDoc    = "docs/architecture/07-multi-protocol.md#http3"
	fipsDoc     = "docs/architecture/08-security-and-identity.md#fips-build"
	handoverDoc = "docs/adr/0015-zero-downtime-upgrades-so-reuseport.md#decision-outcome"
)

// altSvc returns the Alt-Svc value that names port for HTTP/3.
func altSvc(port int) string { return fmt.Sprintf(`h3=":%d"; ma=3600`, port) }

// wantAltSvc checks the Alt-Svc fields of r: want alone, or none for an empty
// want.
func wantAltSvc(t testing.TB, r *response, want string) {
	t.Helper()
	var fields []string
	if want != "" {
		fields = []string{want}
	}
	if got := r.Header.Values("Alt-Svc"); !slices.Equal(got, fields) {
		t.Errorf("Alt-Svc fields %q on %v, want %q", got, r, fields)
	}
}

// TestAltSvc checks HTTP/3 discovery: every HTTP/1.1 and HTTP/2 response of a
// listener with http3 names its UDP port in one Alt-Svc field, whatever makes
// the response, in place of a field of the Upstream. No response over HTTP/3
// carries the field, and a listener without http3 adds none and passes the
// Upstream's on.
func TestAltSvc(t *testing.T) {
	t.Parallel()
	node.NeedServed(t, http3Item())
	t.Logf("rule: %s", http3Doc)
	g := startGateway(t, bundleOptions{})
	own := altSvc(mustPort(t, g, secureListener))
	for _, c := range []struct {
		name   string
		req    request
		status int
	}{
		{"a response of the Upstream", request{Target: upH1.path(bOK)}, http.StatusOK},
		{"HEAD", request{Method: http.MethodHead, Target: upH1.path(bOK)}, http.StatusOK},
		{"304", request{Target: upH1.path(bNotModified)}, http.StatusNotModified},
		{"no Route", request{Target: "/no-route"}, http.StatusNotFound},
		{"a denial", request{Target: "/auth/api-key/" + bOK}, http.StatusUnauthorized},
		{"a redirect", request{Target: "/redirect/host"}, http.StatusFound},
		{"a field of the Upstream", request{Target: upH1.path(bAltSvc)}, http.StatusOK},
	} {
		t.Run(c.name, func(t *testing.T) {
			eachProto(t, protos(), func(t *testing.T, p proto) {
				req := c.req
				req.Header = withCase(g.origin.newCase())
				r := g.do(t, p, req)
				if r.Status != c.status {
					t.Fatalf("response %v, want %d", r, c.status)
				}
				want := ""
				switch {
				case p == h1TLS || p == h2TLS:
					want = own
				case !p.isTLS() && req.Target == upH1.path(bAltSvc):
					want = originAltSvc
				}
				wantAltSvc(t, r, want)
			})
		})
	}
}

// TestHTTP3EarlyResponse refuses uploads before they came, by a limit and by a
// Policy. A client is told to stop sending, except a browser that would then
// never show the response: the Node reads its whole upload and then ends the
// response.
func TestHTTP3EarlyResponse(t *testing.T) {
	t.Parallel()
	node.NeedServed(t, http3Item())
	t.Logf("rule: %s", earlyDoc)
	g := startGateway(t, bundleOptions{})
	const agent = "Mozilla/5.0 (Windows NT 10.0; Win64; x64) AppleWebKit/537.36 (KHTML, like Gecko) Chrome/%d.0.0.0 Safari/537.36"
	for _, tt := range []struct {
		name    string
		version int
		stopped bool
	}{{"a browser that sends first", 160, false}, {"a repaired browser", 161, true}} {
		for _, c := range []struct {
			name, target string
			// declared uploads name their length, which is over the limit.
			declared bool
			check    func(testing.TB, *response)
		}{
			{"too large", upH1.path(bOK), true, func(t testing.TB, r *response) {
				wantProblem(t, r, http.StatusRequestEntityTooLarge, "RZ-RT-003")
			}},
			{"denied", "/auth/api-key/" + bOK, false, func(t testing.TB, r *response) {
				if r.Status != http.StatusUnauthorized {
					t.Errorf("response %v, want 401", r)
				}
			}},
		} {
			t.Run(tt.name+"/"+c.name, func(t *testing.T) {
				ctx := guard(t, exchangeGuard)
				id := g.origin.newCase()
				s := g.dialH3(t).mustOpen(ctx)
				req := request{
					Method: http.MethodPost, Target: c.target, Body: make([]byte, 4<<20), Chunked: !c.declared,
					Header: withCase(id, [2]string{"User-Agent", fmt.Sprintf(agent, tt.version)}),
				}
				s.must(s.writeHead(req))
				err := s.writeFrame(h3FrameData, req.Body)
				switch se, ok := errors.AsType[*quic.StreamError](err); {
				case !tt.stopped && err != nil:
					t.Errorf("the upload ended with %v, want the Node to read it", err)
				case tt.stopped && (!ok || !se.Remote || se.ErrorCode != quic.StreamErrorCode(http3.ErrCodeNoError)):
					t.Errorf("the upload ended with %v, want H3_NO_ERROR", err)
				}
				_ = s.str.Close()
				c.check(t, s.collect(ctx))
				if n := len(g.origin.requests(id)); n != 0 {
					t.Errorf("the origin saw %d requests", n)
				}
			})
		}
	}
}

// wantRefused checks that a new QUIC connection gets CONNECTION_REFUSED, with
// which its client goes to TCP at once.
func wantRefused(ctx context.Context, t testing.TB, g *gateway) {
	t.Helper()
	_, err := g.tryH3(ctx, t)
	if te, ok := errors.AsType[*quic.TransportError](err); !ok || te.ErrorCode != quic.ConnectionRefused {
		t.Errorf("a new QUIC connection got %v, want CONNECTION_REFUSED", err)
	}
}

// wantUDPClosed waits until no socket is bound to the UDP address addr.
func wantUDPClosed(ctx context.Context, t testing.TB, addr string) {
	t.Helper()
	for {
		pc, err := (&net.ListenConfig{}).ListenPacket(ctx, "udp", addr)
		if err == nil {
			_ = pc.Close()
			return
		}
		select {
		case <-ctx.Done():
			t.Fatalf("the UDP port of the listener stays bound: %v", err)
		case <-time.After(clockTick):
		}
	}
}

// TestHTTP3Reload switches the HTTP/3 side of a listener by Hot Reload. A
// change elsewhere in the Bundle and one of http3AdvertisedPort keep every
// connection. Without http3 the HTTP/3 connections get GOAWAY and finish what
// they carry, new ones are refused, the UDP port closes, and the connections
// over TCP stay. With http3 again the listener serves HTTP/3 at once.
func TestHTTP3Reload(t *testing.T) {
	t.Parallel()
	node.NeedServed(t, http3Item())
	t.Logf("rule: %s", http3Doc)
	top := newTopology(t)
	o := startOrigin(t, top)
	// Each Bundle has one Route, /up/<rev>/, so a response names the Bundle
	// that made it.
	bundle := func(rev string, secure smallListener) []byte {
		return smallBundle(&secure, smallUpstream{name: rev, address: o.addr(upH1)})
	}
	g := startNode(t, top, o, bundle("first", smallListener{http3: true}))
	own := altSvc(mustPort(t, g, secureListener))
	udp, tcp := g.dialH3(t), g.dialH2(t, h2TLS)
	defer tcp.close()
	// serves checks that the Bundle rev answers on the connections the test
	// has, with the Alt-Svc field want over TCP.
	serves := func(t *testing.T, rev, want string) {
		t.Helper()
		ctx := guard(t, exchangeGuard)
		get := func() request { return request{Target: "/up/" + rev + "/" + bOK, Header: withCase(o.newCase())} }
		r := tcp.roundTrip(ctx, h2TLS, get())
		wantOK(t, r)
		wantAltSvc(t, r, want)
		if udp != nil {
			wantOK(t, udp.roundTrip(ctx, get()))
		}
	}
	serves(t, "first", own)
	for _, step := range []struct {
		name string
		run  func(t *testing.T)
	}{
		{"a change elsewhere", func(t *testing.T) {
			g.reload(t, bundle("second", smallListener{http3: true}))
			serves(t, "second", own)
		}},
		{"another http3AdvertisedPort", func(t *testing.T) {
			g.reload(t, bundle("third", smallListener{http3: true, advertisedPort: 443}))
			serves(t, "third", altSvc(443))
		}},
		{"http3 turned off", func(t *testing.T) {
			ctx := guard(t, holdWait)
			id := o.newCase()
			held := udp.mustOpen(ctx)
			held.send(request{Target: "/up/third/" + bHold, Header: withCase(id)})
			if err := o.waitHeld(ctx, id, 1); err != nil {
				t.Fatal(err)
			}
			g.reload(t, bundle("fourth", smallListener{}))
			if ids, err := udp.waitGoAway(ctx); err != nil || ids[0] <= held.id() {
				t.Errorf("GOAWAY %v, %v, want one that covers the request on stream %d", ids, err, held.id())
			}
			wantRefused(ctx, t, g)
			o.releaseCase(id)
			wantOK(t, held.collect(ctx))
			if code, err := udp.waitEnd(ctx); err != nil || code != http3.ErrCodeNoError {
				t.Errorf("the QUIC connection ended with %v, %v, want H3_NO_ERROR", code, err)
			}
			wantUDPClosed(ctx, t, g.addr(h3))
			udp = nil
			serves(t, "fourth", "")
		}},
		{"http3 turned on", func(t *testing.T) {
			g.reload(t, bundle("fifth", smallListener{http3: true}))
			udp = g.dialH3(t)
			serves(t, "fifth", own)
		}},
	} {
		if !t.Run(step.name, step.run) {
			t.Fatalf("%s failed, and the next step builds on it", step.name)
		}
	}
}

// TestFIPSRefusesHTTP3 checks that a Node in FIPS 140-3 mode refuses a Bundle
// that asks for HTTP/3, on a listener or toward an Upstream, with RZ-CFG-040
// at the field, and serves the Bundle it has, without discovery and without
// the listener's UDP port.
func TestFIPSRefusesHTTP3(t *testing.T) {
	t.Parallel()
	node.NeedServed(t, http3Item())
	t.Logf("rule: %s", fipsDoc)
	top := newTopology(t)
	o := startOrigin(t, top)
	first := smallUpstream{name: "first", address: o.addr(upH1)}
	g := startNode(t, top, o, smallBundle(&smallListener{}, first), "GODEBUG=fips140=on")
	for _, tt := range []struct {
		name, path string
		bundle     []byte
	}{
		{"a listener", "spec.listeners[name=secure].http3", smallBundle(&smallListener{http3: true}, first)},
		{"an Upstream", "spec.httpVersion", smallBundle(&smallListener{},
			smallUpstream{name: "first", address: o.addr(upH3), httpVersion: "http3", tls: true})},
	} {
		t.Run(tt.name, func(t *testing.T) {
			ctx := guard(t, holdWait)
			r, err := g.node.Reload(ctx, tt.bundle)
			if err != nil {
				t.Fatal(err)
			}
			re := regexp.MustCompile(`(?m)^.*"msg":"revision rejected".*"digest":"` + regexp.QuoteMeta(r.TestDigest) + `".*\n`)
			var line []string
			if err := advancing(ctx, top, func() (err error) {
				line, err = g.node.Process().WaitOutput(ctx, re)
				return err
			}); err != nil {
				t.Fatalf("the Node did not reject the Bundle: %v", err)
			}
			var rec struct {
				Code     string    `json:"code"`
				Findings diag.List `json:"findings"`
			}
			if err := json.Unmarshal([]byte(line[0]), &rec); err != nil {
				t.Fatalf("%s: %v", line[0], err)
			}
			if rec.Code != "RZ-CFG-040" || len(rec.Findings) != 1 || rec.Findings[0].Path.String() != tt.path {
				t.Errorf("rejected with %s, %v, want RZ-CFG-040 at %s alone", rec.Code, rec.Findings, tt.path)
			}
			after := g.do(t, h2TLS, request{Target: "/up/first/" + bOK, Header: withCase(o.newCase())})
			wantOK(t, after)
			wantAltSvc(t, after, "")
			wantUDPClosed(ctx, t, g.addr(h3))
		})
	}
}

// TestHTTP3Handover checks an in-place binary upgrade on a listener with
// http3. A QUIC connection does not move to the successor: it gets GOAWAY as
// the successor takes the port, and H3_NO_ERROR once the old process's linger
// ends. A new one reaches the successor, which still serves it when the old
// process has exited.
func TestHTTP3Handover(t *testing.T) {
	t.Parallel()
	needsTestClock(t)
	node.NeedServed(t, http3Item())
	t.Logf("rule: %s", handoverDoc)
	top := newTopology(t)
	o := startOrigin(t, top)
	g := startNode(t, top, o, smallBundle(&smallListener{http3: true}, smallUpstream{name: "first", address: o.addr(upH1)}))
	ctx := guard(t, holdWait)
	// get sends one request on c and waits for its record in the access log
	// of the process that has to serve it.
	get := func(c *h3Conn, from interface {
		WaitOutput(ctx context.Context, re *regexp.Regexp) ([]string, error)
	},
	) {
		t.Helper()
		trace := newTraceID(t)
		wantOK(t, c.roundTrip(ctx, request{Target: "/up/first/" + bOK, Header: withCase(o.newCase(), [2]string{"Traceparent", "00-" + trace + "-00f067aa0ba902b7-00"})}))
		if _, err := from.WaitOutput(ctx, regexp.MustCompile(`"msg":"access","trace_id":"`+trace+`"`)); err != nil {
			t.Errorf("another process served the request: %v", err)
		}
	}
	old, before := g.node.Process(), g.dialH3(t)
	get(before, old)
	successor, err := g.node.Handover(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if err := advancing(ctx, top, func() error { return g.node.WaitHolder(ctx, successor) }); err != nil {
		t.Fatalf("the successor did not take over: %v", err)
	}
	if ids, err := before.waitGoAway(ctx); err != nil || len(ids) != 1 {
		t.Errorf("GOAWAY %v, %v on the connection of the old process, want one", ids, err)
	}
	after := g.dialH3(t)
	get(after, successor)
	if code, err := before.waitEnd(ctx); err != nil || code != http3.ErrCodeNoError {
		t.Errorf("the connection of the old process ended with %v, %v, want H3_NO_ERROR", code, err)
	}
	if err := top.Advance(ctx, drain.JitterWindow); err != nil {
		t.Fatal(err)
	}
	if err := advancing(ctx, top, func() error {
		code, err := old.Wait(ctx)
		if err == nil && code != 0 {
			err = fmt.Errorf("exit code %d", code)
		}
		return err
	}); err != nil {
		t.Fatalf("the old process did not end its Drain with 0: %v", err)
	}
	get(after, successor)
}
