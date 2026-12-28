// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package upstream

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"sync/atomic"

	"github.com/ravindu-rev/ruralz/internal/gateway/snapshot"
	"github.com/ravindu-rev/ruralz/internal/gateway/upstream/resilience"
	"github.com/ravindu-rev/ruralz/internal/gateway/websocket/handshake"
	"github.com/ravindu-rev/ruralz/pkg/config/v1alpha1"
)

// Errors of an Endpoint's 101.
var (
	// errUnasked is a 101 for a request that asked for no upgrade, which RFC
	// 9110 section 7.8 forbids a server.
	errUnasked = errors.New("upstream: the Endpoint switched protocols unasked")
	// errNoConn is a 101 whose connection the transport did not hand over.
	errNoConn = errors.New("upstream: the 101 came without its connection")
)

// webSocket is how every attempt to a websocket Upstream begins: with an
// opening handshake of its own (docs/architecture/07-multi-protocol.md
// "Session lifecycle"), in the place of the one the client sent.
type webSocket struct {
	// compression is Upstream.spec.websocket.compression, which offers the
	// Endpoint permessage-deflate.
	compression bool
	// multiplex is mode: multiplex. An attempt then opens a connection for all
	// sessions on the Endpoint, whose one subprotocol is that of the envelopes.
	multiplex bool
}

// webSocketOf returns the handshake settings of an Upstream; nil for one of
// another protocol.
func webSocketOf(sp *v1alpha1.UpstreamSpec) *webSocket {
	if sp.Protocol != v1alpha1.UpstreamProtocolWebSocket {
		return nil
	}
	w := &webSocket{}
	if ws := sp.WebSocket; ws != nil {
		w.compression = ws.Compression != nil && *ws.Compression
		w.multiplex = ws.Mode != nil && *ws.Mode == v1alpha1.WebSocketModeMultiplex
	}
	return w
}

// shares reports whether the sessions of the Upstream share their connections to it.
func (w *webSocket) shares() bool { return w != nil && w.multiplex }

// open returns the handshake of one attempt; nil when the Upstream takes
// ordinary requests.
func (w *webSocket) open() *handshake.Request {
	if w == nil {
		return nil
	}
	r := &handshake.Request{Key: handshake.NewKey(), Deflate: w.compression}
	if w.multiplex {
		r.Protocol = handshake.Multiplexed
	}
	return r
}

// switched settles a 101 that answered req, whose handshake was ask, nil
// without one. The connection behind a valid one becomes the response's Body
// (switchedBody), and the fields that spoke of this hop go. Any other 101
// ends the connection and the attempt.
func switched(ask *handshake.Request, req *http.Request, resp *http.Response) error {
	if ask == nil {
		_ = resp.Body.Close()
		return errUnasked
	}
	window, err := ask.Check(req.Header, resp.Header)
	if err != nil {
		_ = resp.Body.Close()
		return fmt.Errorf("upstream: %w", err)
	}
	conn, ok := resp.Body.(io.ReadWriteCloser)
	if !ok {
		_ = resp.Body.Close()
		return errNoConn
	}
	for _, f := range []string{handshake.FieldAccept, handshake.FieldExtensions, "Content-Length", "Transfer-Encoding"} {
		delete(resp.Header, f)
	}
	resp.Body = &switchedBody{conn: conn, window: window}
	return nil
}

// switchedBody is the Body of the 101 a leg to a websocket Upstream returns
// (snapshot.Switched).
type switchedBody struct {
	conn io.ReadWriteCloser
	// raw is the connection to the Endpoint, under its TLS session when there
	// is one; nil when the transport told of none.
	raw    *trackedConn
	window int
	end    attemptEnd
	done   atomic.Bool
}

var _ snapshot.Switched = (*switchedBody)(nil)

// Read implements io.Reader.
func (b *switchedBody) Read(p []byte) (int, error) { return b.conn.Read(p) }

// Write implements io.Writer.
func (b *switchedBody) Write(p []byte) (int, error) { return b.conn.Write(p) }

// Window implements snapshot.Switched.
func (b *switchedBody) Window() int { return b.window }

// Interrupt implements stream.Interrupter: it closes the connection under
// its TLS session, whose goodbye would wait for an Endpoint that reads
// nothing.
func (b *switchedBody) Interrupt() {
	if b.raw != nil {
		_ = b.raw.Close()
		return
	}
	_ = b.conn.Close()
}

// Close implements io.Closer: it closes the connection and ends the attempt.
func (b *switchedBody) Close() error {
	err := b.conn.Close()
	if b.done.CompareAndSwap(false, true) {
		b.end.finish()
	}
	return err
}

// hold returns the leg's 101, resp with the connection b: the breaker counts
// the leg, no body Phase runs, since a connection is no body, and the leg
// goes on as the response's Leg while a Policy of it waits for the messages.
// The attempt, end, lasts until the connection is closed, so a session holds
// its bulkhead slot for life
// (docs/architecture/09-traffic-management-and-resilience.md "Circuit
// breakers").
func (ls *legState) hold(ctx context.Context, resp *http.Response, b *switchedBody, end attemptEnd) *snapshot.UpstreamResponse {
	o := ls.leg.Outcome(true, resilience.KindNone)
	ls.leg.End(resilience.BreakerResult(ls.failed, o, 0, 0))
	kept := ls.keep(&end, nil)
	ls.endHooks(ctx)
	// The Policies that wait for messages still read the request, so its
	// header is not used again.
	end.out = nil
	b.raw, b.end = end.conn, end
	end.rec.resp = snapshot.UpstreamResponse{
		Status:   resp.StatusCode,
		Header:   resp.Header,
		Body:     b,
		Leg:      kept,
		Upstream: ls.u.name,
		Endpoint: ls.endpoint,
		Attempts: o.Attempts,
	}
	return &end.rec.resp
}
