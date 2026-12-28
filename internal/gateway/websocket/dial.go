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

// placeholder is the URL the library dials. The connection is there already.
const placeholder = "ws://upstream.invalid/"

// errUpgrade is a library that took no connection from a leg that opened one.
var errUpgrade = errors.New("websocket: the library refused the connection of a leg")

// Dial opens the hop to the Upstream: a leg f runs over o, with the breaker,
// bulkhead, retries, TLS and credentials of every leg, whose request is an
// opening handshake (docs/architecture/07-multi-protocol.md "Session
// lifecycle"). settings returns those of the Upstream of that name, which f
// may choose.
//
// res is what the leg returned: with a 101 the hop comes with it, whose
// connection is res.Body, and without one c is nil, and res any other
// response to answer the client with. err is that of a leg without a response,
// or of one whose connection the library did not take, which has ended then.
func (e *Engine) Dial(ctx context.Context, f snapshot.Forwarder, o *snapshot.Outbound, settings func(upstream string) Settings) (c *Conn, res *snapshot.UpstreamResponse, err error) {
	if res, err = f.Forward(ctx, o); err != nil {
		return nil, res, err
	}
	sw, ok := res.Body.(snapshot.Switched)
	if !ok || res.Generated != nil {
		return nil, res, nil
	}
	if c, err = e.adopt(ctx, sw, settings(res.Upstream)); err != nil {
		res.Leg.End(ctx)
		return nil, nil, err
	}
	return c, res, nil
}

// adopt returns the hop on sw, the connection that a leg opened to an Upstream.
// Without one it closes sw.
func (e *Engine) adopt(ctx context.Context, sw snapshot.Switched, s Settings) (*Conn, error) {
	c := e.overUpstream(sw, s)
	lib, resp, err := coder.Dial(ctx, placeholder, &coder.DialOptions{
		HTTPClient: &http.Client{Transport: opened{c}}, CompressionMode: coder.CompressionDisabled,
	})
	if resp != nil && resp.Body != nil {
		defer func() { _ = resp.Body.Close() }()
	}
	if err != nil {
		_ = sw.Close()
		return nil, errors.Join(errUpgrade, err)
	}
	lib.SetReadLimit(-1)
	c.lib = lib
	return c, nil
}

// opened is the way the library opens the connection of conn, which a leg of the
// Route did before: the leg makes the handshake with the Endpoint itself, one for
// each attempt (package upstream), so what the library asks for is answered in its
// place.
type opened struct{ conn *Conn }

// RoundTrip implements http.RoundTripper.
func (o opened) RoundTrip(r *http.Request) (*http.Response, error) {
	return &http.Response{
		StatusCode: http.StatusSwitchingProtocols,
		Header: http.Header{
			handshake.FieldConnection: {handshake.Upgrade},
			handshake.FieldUpgrade:    {handshake.Token},
			handshake.FieldAccept:     {handshake.Accept(r.Header.Get(handshake.FieldKey))},
		},
		Body:    &feed{wire: &o.conn.in},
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
