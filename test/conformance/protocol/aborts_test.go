// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

//go:build integration

package protocol

import (
	"context"
	"io"
	"net/http"
	"regexp"
	"testing"

	"github.com/quic-go/quic-go/http3"
	"golang.org/x/net/http2"
)

// abortsDoc is the document of what happens to a request whose Upstream
// fails after commit.
const abortsDoc = "docs/architecture/09-traffic-management-and-resilience.md#failure-matrix"

// TestAborts checks what one side's end does to the other on every pairing
// of a client protocol with an Upstream transport: a client that gives its
// request up ends the Upstream request, whether the Upstream works on the
// answer or still receives the content, and an Upstream that fails after
// commit ends the client's response as an error, RZ-UP-009
// (docs/architecture/09-traffic-management-and-resilience.md "Failure
// matrix"). Neither side ever gets a cut message as a whole one, nor does the
// Upstream one that goes on past its declared length.
func TestAborts(t *testing.T) {
	t.Parallel()
	g := startGateway(t, bundleOptions{})
	for _, c := range []struct {
		rule   string
		protos []proto
		run    func(t *testing.T, g *gateway, p proto, u upstream)
	}{
		{"a client that leaves ends the Upstream request", protos(), caseClientLeaves},
		{"request content cut short", protos(), caseRequestCut},
		// What follows the declared content on HTTP/1.1 is the next request.
		{"request content past its declared length", []proto{h2c, h2TLS, h3}, caseRequestOverrun},
		{"response content cut short", protos(), caseResponseCut},
	} {
		t.Run(c.rule, func(t *testing.T) {
			t.Logf("rule: %s, %s", abortsDoc, c.rule)
			eachPairing(t, c.protos, func(t *testing.T, p proto, u upstream) { c.run(t, g, p, u) })
		})
	}
}

// openRequest is a request under way on a connection of its own.
type openRequest struct {
	// send sends a piece of the content.
	send func(b []byte)
	// leave gives the request up as the protocol has it: a closed connection
	// on HTTP/1.1, and a reset of the stream in both directions on the others.
	leave func()
	// first returns the response up to its first content, and rest what
	// follows, which ends the exchange.
	first func(ctx context.Context) []byte
	rest  func(ctx context.Context) *response
}

// openRequest sends the head of req and leaves the request open when it
// declares content.
func (g *gateway) openRequest(t testing.TB, p proto, req request) *openRequest {
	t.Helper()
	switch {
	case p.isH1():
		return g.openH1(t, p, req)
	case p.isH2():
		return g.openH2(t, p, req)
	default:
		return g.openH3(t, req)
	}
}

func (g *gateway) openH1(t testing.TB, p proto, req request) *openRequest {
	t.Helper()
	c := g.dialH1(t, p)
	t.Cleanup(c.close)
	c.write(req.h1Head(g.addr(p)))
	var resp *http.Response
	return &openRequest{
		send:  c.write,
		leave: c.close,
		first: func(ctx context.Context) []byte {
			var err error
			if resp, err = c.readOne(ctx, req.method()); err != nil { //nolint:bodyclose // rest closes it.
				t.Fatalf("no response: %v", err)
			}
			b := make([]byte, len(cutContent))
			n, err := io.ReadFull(resp.Body, b)
			if err != nil {
				t.Fatalf("no content: %v", err)
			}
			return b[:n]
		},
		rest: func(context.Context) *response {
			out := &response{Proto: resp.Proto, Status: resp.StatusCode, Header: resp.Header}
			out.Body, out.Broken = io.ReadAll(resp.Body)
			_ = resp.Body.Close()
			return out
		},
	}
}

func (g *gateway) openH2(t testing.TB, p proto, req request) *openRequest {
	t.Helper()
	c := g.dialH2(t, p)
	id := c.newStream()
	if err := c.writeHeaders(id, req.fieldList(p, g.addr(p)), req.Body == nil); err != nil {
		t.Fatal(err)
	}
	return &openRequest{
		send: func(b []byte) {
			if err := c.writeData(id, false, b); err != nil {
				t.Fatal(err)
			}
		},
		leave: func() {
			if err := c.writeFrames(func(fr *http2.Framer) error { return fr.WriteRSTStream(id, http2.ErrCodeCancel) }); err != nil {
				t.Fatal(err)
			}
		},
		first: func(ctx context.Context) []byte {
			ev, ok := c.waitEvent(ctx, func(e h2Event) bool { return e.StreamID == id && len(e.Data) > 0 })
			if !ok {
				t.Fatalf("no content: %v", ev.Err)
			}
			return ev.Data
		},
		rest: func(ctx context.Context) *response { return c.collect(ctx, id) },
	}
}

func (g *gateway) openH3(t testing.TB, req request) *openRequest {
	t.Helper()
	c := g.dialH3(t)
	s := c.mustOpen(guard(t, exchangeGuard))
	s.must(s.writeHead(req))
	if req.Body == nil {
		s.must(s.str.Close())
	}
	return &openRequest{
		send:  func(b []byte) { s.must(s.writeFrame(h3FrameData, b)) },
		leave: func() { s.reset(http3.ErrCodeRequestCanceled) },
		first: func(ctx context.Context) []byte {
			for {
				typ, payload, err := s.next(ctx)
				if err != nil {
					t.Fatalf("no content: %v", err)
				}
				if typ == h3FrameData {
					return payload
				}
			}
		},
		rest: s.collect,
	}
}

// caseClientLeaves checks that the Upstream request of a client that gives
// its request up ends at once, before the Upstream answered.
func caseClientLeaves(t *testing.T, g *gateway, p proto, u upstream) {
	id := g.origin.newCase()
	x := g.openRequest(t, p, request{Target: u.path(bHold), Header: withCase(id)})
	ctx := guard(t, exchangeGuard)
	if err := g.origin.waitHeld(ctx, id, 1); err != nil {
		t.Fatal(err)
	}
	x.leave()
	if err := g.origin.waitHeld(ctx, id, 0); err != nil {
		t.Errorf("the Upstream request outlived its client: %v", err)
	}
}

// caseRequestCut checks that content a client breaks off, 10 bytes of the 100
// it declared, reaches the Upstream as a request that failed.
func caseRequestCut(t *testing.T, g *gateway, p proto, u upstream) {
	id := g.origin.newCase()
	x := g.openRequest(t, p, request{Method: http.MethodPost, Target: u.path(bOK), Header: withCase(id), Body: make([]byte, 100)})
	x.send(make([]byte, 10))
	ctx := guard(t, exchangeGuard)
	if err := g.origin.waitHeld(ctx, id, 1); err != nil {
		t.Fatal(err)
	}
	x.leave()
	rs, err := g.origin.waitRequests(ctx, id, 1)
	if err != nil {
		t.Fatal(err)
	}
	if len(rs) != 1 || !rs[0].Truncated {
		t.Errorf("the origin saw %d requests, the first with %d bytes of content (cut short: %t), want one cut short", len(rs), len(rs[0].Body), rs[0].Truncated)
	}
}

// caseRequestOverrun checks that a request whose content goes on past its
// declared length, in a frame of its own behind every declared byte, reaches
// the Upstream as one that failed: until its stream ended, it may still prove
// malformed.
func caseRequestOverrun(t *testing.T, g *gateway, p proto, u upstream) {
	id := g.origin.newCase()
	x := g.openRequest(t, p, request{Method: http.MethodPost, Target: u.path(bOK), Header: withCase(id), Body: []byte("hello")})
	x.send([]byte("hello"))
	ctx := guard(t, exchangeGuard)
	if err := g.origin.waitArrived(ctx, id); err != nil {
		t.Fatal(err)
	}
	x.send([]byte("!"))
	r := x.rest(ctx)
	ok := r.WasReset && r.Reset == http2.ErrCodeProtocol
	if !p.isH2() {
		ok = r.WasReset && r.H3Reset == http3.ErrCodeMessageError
	}
	if !ok || r.Status != 0 {
		t.Errorf("the client got %v, want the reset of a malformed request", r)
	}
	rs, err := g.origin.waitRequests(ctx, id, 1)
	if err != nil {
		t.Fatal(err)
	}
	if len(rs) != 1 || !rs[0].Truncated {
		t.Errorf("the origin saw %d requests, the first with content %q (cut short: %t), want one cut short", len(rs), rs[0].Body, rs[0].Truncated)
	}
}

// caseResponseCut checks that content an Upstream breaks off after commit
// ends the client's response as an error: the connection closed within the
// chunked content on HTTP/1.1, RST_STREAM INTERNAL_ERROR on HTTP/2 and
// RESET_STREAM H3_INTERNAL_ERROR on HTTP/3; the access record holds
// RZ-UP-009.
func caseResponseCut(t *testing.T, g *gateway, p proto, u upstream) {
	id, trace := g.origin.newCase(), newTraceID(t)
	x := g.openRequest(t, p, request{Target: u.path(bCut), Header: withCase(id, [2]string{"Traceparent", "00-" + trace + "-00f067aa0ba902b7-00"})})
	ctx := guard(t, exchangeGuard)
	if got := x.first(ctx); string(got) != cutContent {
		t.Errorf("the first content is %q, want %q", got, cutContent)
	}
	g.origin.releaseCase(id)
	r := x.rest(ctx)
	var ok bool
	switch {
	case p.isH1():
		ok = r.Broken != nil
	case p.isH2():
		ok = r.WasReset && r.Reset == http2.ErrCodeInternal
	default:
		ok = r.WasReset && r.H3Reset == http3.ErrCodeInternalError
	}
	if !ok || len(r.Body) > 0 {
		t.Errorf("the client got %v after an Upstream response cut short, want an error", r)
	}
	re := regexp.MustCompile(`"msg":"access","trace_id":"` + trace + `".*"RZ-UP-009"`)
	if _, err := g.node.Process().WaitOutput(ctx, re); err != nil {
		t.Errorf("no access record with RZ-UP-009: %v", err)
	}
}
