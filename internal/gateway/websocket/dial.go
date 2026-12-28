// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package websocket

import (
	"context"
	"errors"
	"net/http"

	coder "github.com/coder/websocket"

	"github.com/ravindu-rev/ruralz/internal/gateway/snapshot"
	"github.com/ravindu-rev/ruralz/internal/gateway/websocket/handshake"
)

// placeholder is the URL the library dials. A leg finds its own way.
const placeholder = "ws://upstream.invalid/"

// Errors of a dial.
var (
	// errNotSwitched ends the library's dial for a leg that opened no
	// connection, whose result is the caller's.
	errNotSwitched = errors.New("websocket: the leg switched to no session")
	// errUpgrade is a library that took no connection from a leg that opened
	// one.
	errUpgrade = errors.New("websocket: the library refused the connection of a leg")
)

// Dial opens the hop to the Upstream: a leg f runs over o, with the breaker,
// bulkhead, retries, TLS and credentials of every leg, whose request is an
// opening handshake (docs/architecture/07-multi-protocol.md "Session
// lifecycle"). settings returns those of the Upstream of that name, which f
// may choose.
//
// res is what the leg returned: with a 101 the hop comes with it, whose
// connection is res.Body, and without one c is nil, and res any other
// response to answer the client with. err is that of a leg without a response.
func (e *Engine) Dial(ctx context.Context, f snapshot.Forwarder, o *snapshot.Outbound, settings func(upstream string) Settings) (c *Conn, res *snapshot.UpstreamResponse, err error) {
	l := &leg{e: e, forward: f, out: o, settings: settings}
	lib, resp, err := coder.Dial(ctx, placeholder, &coder.DialOptions{
		HTTPClient: &http.Client{Transport: l}, CompressionMode: coder.CompressionDisabled,
	})
	if resp != nil && resp.Body != nil {
		defer func() { _ = resp.Body.Close() }()
	}
	switch {
	case l.conn == nil:
		return nil, l.res, l.err
	case err != nil:
		_ = l.res.Body.Close()
		return nil, nil, errors.Join(errUpgrade, err)
	}
	lib.SetReadLimit(-1)
	l.conn.lib = lib
	return l.conn, l.res, nil
}

// leg is the way the library opens a connection: a leg of the Route, which
// makes the handshake with the Endpoint itself, one for each attempt
// (package upstream). What the library asked for is answered in its place.
type leg struct {
	e        *Engine
	forward  snapshot.Forwarder
	out      *snapshot.Outbound
	settings func(upstream string) Settings

	conn *Conn
	res  *snapshot.UpstreamResponse
	err  error
}

// RoundTrip implements http.RoundTripper.
func (l *leg) RoundTrip(r *http.Request) (*http.Response, error) {
	if l.res, l.err = l.forward.Forward(r.Context(), l.out); l.err != nil {
		return nil, errNotSwitched
	}
	sw, ok := l.res.Body.(snapshot.Switched)
	if !ok || l.res.Generated != nil {
		return nil, errNotSwitched
	}
	l.conn = l.e.overUpstream(sw, l.settings(l.res.Upstream))
	return &http.Response{
		StatusCode: http.StatusSwitchingProtocols,
		Header: http.Header{
			handshake.FieldConnection: {handshake.Upgrade},
			handshake.FieldUpgrade:    {handshake.Token},
			handshake.FieldAccept:     {handshake.Accept(r.Header.Get(handshake.FieldKey))},
		},
		Body:    &feed{wire: &l.conn.in},
		Request: r,
	}, nil
}

// overUpstream returns the hop on the connection sw to an Upstream.
func (e *Engine) overUpstream(sw snapshot.Switched, s Settings) *Conn {
	c := e.newConn(s)
	c.upstream, c.in.src, c.in.deflate = true, e.reader(sw), sw.Window() > 0
	c.out.dst, c.out.masks, c.out.window = sw, true, sw.Window()
	c.cut = sw.Interrupt
	c.shut = func() { _ = sw.Close() }
	return c
}
