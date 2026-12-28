// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package websocket

import (
	"context"
	"net/http"
	"time"

	"github.com/ravindu-rev/ruralz/internal/gateway/snapshot"
	"github.com/ravindu-rev/ruralz/internal/gateway/stream"
	"github.com/ravindu-rev/ruralz/internal/phase"
)

// guardMargin is what the request handler's own bound of a write to the client
// has on top of the session's, so that a write past the latter still has
// CloseTimeout to be taken, with the close frame behind it.
const guardMargin = CloseTimeout + time.Second

// Direct is the snapshot.Server of a Route whose Upstreams have
// websocket.mode direct: each session has a connection to the Upstream of its
// own, and its messages pass one at a time in each direction
// (docs/architecture/07-multi-protocol.md "WebSocket"). It is immutable and
// safe for concurrent use.
type Direct struct {
	e         *Engine
	forward   snapshot.Forwarder
	upstreams map[string]Settings
	// window is the handler's bound of a write to the client, whichever
	// Upstream the session goes to.
	window time.Duration
}

var _ snapshot.Server = (*Direct)(nil)

// NewDirect returns the Server of a Route that f forwards to one of
// upstreams, whose settings are by the Upstream's name.
func (e *Engine) NewDirect(f snapshot.Forwarder, upstreams map[string]Settings) *Direct {
	d := &Direct{e: e, forward: f, upstreams: upstreams}
	for _, s := range upstreams {
		d.window = max(d.window, s.WriteTimeout+guardMargin)
	}
	return d
}

// Serve implements snapshot.Server: the request Phases admit the session,
// which counts among the long-lived operations from then on; a leg opens the
// connection to the Upstream; the response Phases run on what it answered; and
// a 101 begins the session.
func (d *Direct) Serve(ctx context.Context, c snapshot.Call) {
	r := c.Request(ctx)
	if gen := Check(c, r); gen != nil {
		c.Refuse(ctx, gen)
		c.Answer(ctx)
		return
	}
	for _, ph := range []phase.Phase{phase.OnRequestHeaders, phase.OnRoute} {
		if gen := c.Phase(ctx, ph); gen != nil {
			c.Refuse(ctx, gen)
			c.Answer(ctx)
			return
		}
	}
	if err := c.LongLived(snapshot.LongLived{WriteTimeout: d.window}); err != nil {
		fail(ctx, c, err)
		return
	}
	up, res, err := d.e.Dial(ctx, d.forward, c.Outbound(), func(name string) Settings { return d.upstreams[name] })
	switch {
	case err != nil:
		fail(ctx, c, err)
	case up == nil:
		if _, live := c.Respond(ctx, res); live {
			c.Answer(ctx)
		}
	default:
		d.session(ctx, c, r, up, res)
	}
}

// fail answers the client with the RZ code of err.
func fail(ctx context.Context, c snapshot.Call, err error) {
	if _, live := c.Fail(ctx, err); live {
		c.Answer(ctx)
	}
}

// session answers the handshake r with the 101 res of the Upstream, whose hop
// is up, and runs the session.
func (d *Direct) session(ctx context.Context, c snapshot.Call, r *http.Request, up *Conn, res *snapshot.UpstreamResponse) {
	chunks, err := c.Stream(snapshot.StreamConfig{Leg: res.Leg})
	if err != nil {
		up.Dismiss()
		res.Leg.End(ctx)
		fail(ctx, c, err)
		return
	}
	if chunks != nil {
		defer chunks.Close()
	}
	reply, live := c.Respond(ctx, res)
	if !live {
		up.Dismiss()
		return
	}
	if reply.Generated || reply.Status != http.StatusSwitchingProtocols {
		// A Policy answers in the place of the session.
		up.Dismiss()
		c.Answer(ctx)
		return
	}
	client, ok := d.e.Accept(c, r, reply, d.upstreams[res.Upstream])
	if !ok {
		up.Dismiss()
		return
	}
	in, out := &relay{from: client, to: up}, &relay{from: up, to: client}
	if chunks != nil {
		in.half, out.half = chunks.Half(stream.ToUpstream), chunks.Half(stream.ToClient)
	}
	defer func() {
		c.Messages(in.count, out.count)
		c.Count(client.Traffic())
	}()
	end := d.e.NewSession(client, up, c).Run(ctx, in.run, out.run)
	c.End(int(end.Status), end.Code)
}
