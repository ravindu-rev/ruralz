// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package websocket

import (
	"context"
	"fmt"
	"log/slog"
	"net/http"
	"time"

	"github.com/ravindu-rev/ruralz/internal/errcode"
	"github.com/ravindu-rev/ruralz/internal/expr"
	"github.com/ravindu-rev/ruralz/internal/filter"
	"github.com/ravindu-rev/ruralz/internal/gateway/snapshot"
	"github.com/ravindu-rev/ruralz/internal/gateway/stream"
	"github.com/ravindu-rev/ruralz/internal/phase"
	"github.com/ravindu-rev/ruralz/internal/ulid"
)

// guardMargin is what the request handler's own bound of a write to the client
// has on top of the session's, so that a write past the latter still has
// CloseTimeout to be taken, with the close frame behind it.
const guardMargin = CloseTimeout + time.Second

// Config is what the Server of a Route is made of.
type Config struct {
	// Route is the name of the Route.
	Route string
	// Forward runs the legs of the Route, to one of Upstreams, whose settings are
	// by the Upstream's name.
	Forward   snapshot.Forwarder
	Upstreams map[string]Settings
	// MaxMessage is limits.maxChunkBytes, which bounds each message of a session
	// that shares its connection to the Upstream.
	MaxMessage int64
	// Logger records a panic of such a connection, which is of no one request; nil
	// discards it.
	Logger *slog.Logger
}

// Server is the snapshot.Server of a Route to websocket Upstreams, whose sessions
// each have the mode of the Upstream they go to
// (docs/architecture/07-multi-protocol.md "WebSocket"): in direct mode a connection to
// it of its own, whose messages pass one at a time in each direction, and in multiplex
// mode a place on one that all sessions on the Endpoint share. It is safe for
// concurrent use.
type Server struct {
	e   *Engine
	cfg Config
	// window is the handler's bound of a write to the client, whichever
	// Upstream the session goes to.
	window time.Duration
	// share has the connections to the Upstreams in multiplex mode, nil for a
	// Route without one.
	share *share
}

var _ snapshot.Server = (*Server)(nil)

// NewServer returns the Server of a Route. Close ends the connections that its
// sessions share.
func (e *Engine) NewServer(cfg Config) *Server {
	if cfg.Logger == nil {
		cfg.Logger = slog.New(slog.DiscardHandler)
	}
	s := &Server{e: e, cfg: cfg}
	for _, u := range cfg.Upstreams {
		s.window = max(s.window, u.WriteTimeout+guardMargin)
		if u.Multiplex && s.share == nil {
			s.share = e.newShare(cfg.Upstreams, cfg.MaxMessage, cfg.Logger)
		}
	}
	return s
}

// Shares reports whether sessions of the Route share connections, which outlive them
// until Close.
func (s *Server) Shares() bool { return s.share != nil }

// Close implements io.Closer: it ends the connections that sessions shared, once the
// snapshot of the Route is over and no session is left. That takes RetireTimeout at
// most.
func (s *Server) Close() error {
	if s.share == nil {
		return nil
	}
	return s.share.Close()
}

// Serve implements snapshot.Server: the request Phases admit the session,
// which counts among the long-lived operations from then on; a leg opens the
// connection to the Upstream, or takes a place on one; the response Phases run on what
// it answered; and a 101 begins the session.
func (s *Server) Serve(ctx context.Context, c snapshot.Call) {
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
	if err := c.LongLived(snapshot.LongLived{WriteTimeout: s.window}); err != nil {
		fail(ctx, c, err)
		return
	}
	o := c.Outbound()
	if s.share != nil {
		o.Shares = joiner{share: s.share, call: c}
	}
	res, err := s.cfg.Forward.Forward(ctx, o)
	if err != nil {
		fail(ctx, c, err)
		return
	}
	if res.Generated == nil {
		switch body := res.Body.(type) {
		case *seat:
			s.multiplexed(ctx, c, r, body, res)
			return
		case snapshot.Switched:
			s.direct(ctx, c, r, body, res)
			return
		}
	}
	if _, live := c.Respond(ctx, res); live {
		c.Answer(ctx)
	}
}

// fail answers the client with the RZ code of err.
func fail(ctx context.Context, c snapshot.Call, err error) {
	if _, live := c.Fail(ctx, err); live {
		c.Answer(ctx)
	}
}

// direct serves the session whose leg opened the connection sw with the 101 res, in
// answer to the handshake r.
func (s *Server) direct(ctx context.Context, c snapshot.Call, r *http.Request, sw snapshot.Switched, res *snapshot.UpstreamResponse) {
	settings := s.cfg.Upstreams[res.Upstream]
	up, err := s.e.adopt(ctx, sw, settings)
	if err != nil {
		res.Leg.End(ctx)
		fail(ctx, c, err)
		return
	}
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
	client, ok := s.accept(ctx, c, r, res, settings)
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
	end := s.e.NewSession(client, up, c).Run(ctx, in.run, out.run)
	c.End(int(end.Status), end.Code)
}

// accept answers the handshake r with the 101 res, as the response Phases leave it,
// and returns the hop to the client. ok is false when no session follows: the client
// then has its answer.
func (s *Server) accept(ctx context.Context, c snapshot.Call, r *http.Request, res *snapshot.UpstreamResponse, settings Settings) (client *Conn, ok bool) {
	reply, live := c.Respond(ctx, res)
	if !live {
		return nil, false
	}
	if reply.Generated || reply.Status != http.StatusSwitchingProtocols {
		// A Policy answers in the place of the session.
		c.Answer(ctx)
		return nil, false
	}
	return s.e.Accept(c, r, reply, settings)
}

// multiplexed serves the session that has the place p on a shared connection, in
// answer to the handshake r. res is the 101 of its leg, which no response Phase of an
// Upstream's Policy ran on: those run once, on that of the connection
// (docs/architecture/07-multi-protocol.md "Multiplexing").
func (s *Server) multiplexed(ctx context.Context, c snapshot.Call, r *http.Request, p *seat, res *snapshot.UpstreamResponse) {
	defer func() { _ = p.Close() }()
	settings := s.cfg.Upstreams[res.Upstream]
	// The Node wraps every message whole, so all of them are chunks.
	chunks, err := c.Stream(snapshot.StreamConfig{Leg: res.Leg, Always: true})
	if err != nil {
		res.Leg.End(ctx)
		fail(ctx, c, err)
		return
	}
	defer chunks.Close()
	open, err := s.introduce(c.Exchange(), p, chunks, settings.Claims)
	if err != nil {
		res.Leg.End(ctx)
		fail(ctx, c, err)
		return
	}
	client, ok := s.accept(ctx, c, r, res, settings)
	if !ok {
		return
	}
	in := &relay{from: client, to: p, half: chunks.Half(stream.ToUpstream)}
	defer func() {
		c.Messages(in.count, p.count)
		c.Count(client.Traffic())
	}()
	session := s.e.NewSession(client, nil, c)
	p.begin(session, chunks, open)
	end := session.Run(ctx, in.run, p.deliver)
	c.End(int(end.Status), end.Code)
}

// introduce gives the session on p its id and returns its open envelope, of which
// every byte of memory is reserved in chunks: what an Upstream learns of the client
// that x is the exchange of, once and nowhere else.
func (s *Server) introduce(x filter.Exchange, p *seat, chunks *stream.Stream, claims []string) ([]byte, error) {
	id, err := ulid.New(s.e.clk.Now(), s.e.entropy)
	if err != nil {
		return nil, errcode.Wrap(codeFault, err)
	}
	p.id = id.String()
	open, err := openingOf(x, p.id, s.cfg.Route, claims)
	switch {
	case err != nil:
		return nil, errcode.Wrap(codeFault, err)
	case len(open) > p.c.limit:
		return nil, errcode.Wrap(stream.CodeTooLarge, errEnvelopeLimit)
	case !chunks.Reserve(sizeOf(open)):
		return nil, errcode.Wrap(stream.CodeBudget, filter.ErrBudget)
	}
	return open, nil
}

// openingOf returns the open envelope of the session id on the Route of that name,
// for the client that x is the exchange of: its Consumer, those of claims that its
// token has, and the path and query as the request Phases left them.
func openingOf(x filter.Exchange, id, route string, claims []string) ([]byte, error) {
	o := introduction{route: route, path: x.Path()}
	if m := x.Message(); m != nil {
		if p := m.Path(); p != "" {
			o.path = p
		}
		if q := m.RawQuery(); q != "" {
			o.path += "?" + q
		}
	}
	if who := x.Identity(); who != nil {
		if who.Consumer != nil {
			o.consumer = who.Consumer.Name
		}
		var err error
		if o.claims, err = claimsOf(who.Claims, claims); err != nil {
			return nil, err
		}
	}
	return appendOpen(nil, id, o)
}

// claimsOf returns the claims that names has and the token v is of, in the order of
// names.
func claimsOf(v expr.Value, names []string) ([]claim, error) {
	if v == nil || len(names) == 0 {
		return nil, nil
	}
	var tree any
	if t, ok := v.(expr.Tree); ok {
		tree = t.Tree()
	} else {
		var err error
		if tree, err = v.Native(); err != nil {
			return nil, fmt.Errorf("websocket: the claims of a client: %w", err)
		}
	}
	all, _ := tree.(map[string]any)
	var out []claim
	for _, name := range names {
		if value, ok := all[name]; ok {
			out = append(out, claim{name: name, value: value})
		}
	}
	return out, nil
}
