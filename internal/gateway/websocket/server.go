// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package websocket

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"slices"
	"time"

	"github.com/ravindu-rev/ruralz/internal/errcode"
	"github.com/ravindu-rev/ruralz/internal/expr"
	"github.com/ravindu-rev/ruralz/internal/filter"
	"github.com/ravindu-rev/ruralz/internal/gateway/snapshot"
	"github.com/ravindu-rev/ruralz/internal/gateway/stream"
	"github.com/ravindu-rev/ruralz/internal/gateway/websocket/handshake"
	"github.com/ravindu-rev/ruralz/internal/jsonval"
	"github.com/ravindu-rev/ruralz/internal/phase"
	"github.com/ravindu-rev/ruralz/internal/ulid"
)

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
	// window is the longest write bound of the Upstreams, since a session has its
	// Upstream only once it is admitted.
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
		s.window = max(s.window, u.WriteTimeout)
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
// it answered; and a 101 begins the session. What runs in onRequestBody reads no body,
// which an upgrade does not have: a transform.request that sets the path, the query or
// header fields (docs/architecture/07-multi-protocol.md "Validation rules").
func (s *Server) Serve(ctx context.Context, c snapshot.Call) {
	r, ok := Admit(ctx, c, s.window, phase.OnRequestHeaders, phase.OnRequestBody, phase.OnRoute)
	if !ok {
		return
	}
	o := c.Outbound()
	if s.share != nil {
		o.Shares = joiner{share: s.share, call: c, asks: r}
	}
	res, err := s.cfg.Forward.Forward(ctx, o)
	if err != nil {
		Fail(ctx, c, err)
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

// direct serves the session whose leg opened the connection sw with the 101 res, in
// answer to the handshake r.
func (s *Server) direct(ctx context.Context, c snapshot.Call, r *http.Request, sw snapshot.Switched, res *snapshot.UpstreamResponse) {
	settings := s.cfg.Upstreams[res.Upstream]
	up, err := s.e.adopt(ctx, sw, settings)
	if err != nil {
		res.Leg.End(ctx)
		Fail(ctx, c, err)
		return
	}
	chunks, err := c.Stream(snapshot.StreamConfig{Leg: res.Leg, Scratch: settings.Compression})
	if err != nil {
		up.Dismiss()
		res.Leg.End(ctx)
		Fail(ctx, c, err)
		return
	}
	if chunks != nil {
		defer chunks.Close()
	}
	client, ok := s.e.Welcome(ctx, c, r, res, settings)
	if !ok {
		up.Dismiss()
		return
	}
	in, out := &relay{from: client, to: up}, &relay{from: up, to: client}
	switch {
	case chunks == nil:
	case chunks.Subscribed():
		in.half, out.half = chunks.Half(stream.ToUpstream), chunks.Half(stream.ToClient)
	default:
		in.scratch, out.scratch = chunks.Half(stream.ToUpstream), chunks.Half(stream.ToClient)
	}
	defer func() {
		c.Messages(in.count, out.count)
		c.Count(client.Traffic())
	}()
	end := s.e.NewSession(client, up, c).Run(ctx, in.run, out.run)
	c.End(int(end.Status), end.Code)
}

// multiplexed serves the session that has the place p on a shared connection, in
// answer to the handshake r. res is the 101 of its leg, which no response Phase of an
// Upstream's Policy ran on: those run once, on that of the connection. It has nothing of
// the Endpoint, so the subprotocol in it is the Node's choice, and what the client has in
// the end goes into the open envelope (docs/architecture/07-multi-protocol.md
// "Multiplexing").
func (s *Server) multiplexed(ctx context.Context, c snapshot.Call, r *http.Request, p *seat, res *snapshot.UpstreamResponse) {
	defer func() { _ = p.Close() }()
	settings := s.cfg.Upstreams[res.Upstream]
	// The Node wraps every message whole, so all of them are chunks.
	chunks, err := c.Stream(snapshot.StreamConfig{Leg: res.Leg, Always: true})
	if err != nil {
		res.Leg.End(ctx)
		Fail(ctx, c, err)
		return
	}
	defer chunks.Close()
	open, err := s.introduce(c.Exchange(), r, p, chunks, settings.Claims)
	if err != nil {
		res.Leg.End(ctx)
		Fail(ctx, c, err)
		return
	}
	res.Header = settings.selected(r)
	client, ok := s.e.Welcome(ctx, c, r, res, settings)
	if !ok {
		return
	}
	in := &relay{from: client, to: p, half: chunks.Half(stream.ToUpstream)}
	defer func() {
		c.Messages(in.count, p.count)
		c.Count(client.Traffic())
	}()
	session := s.e.NewSession(client, nil, c)
	p.begin(session, chunks, open.settle(client.subprotocol))
	end := session.Run(ctx, in.run, p.deliver)
	c.End(int(end.Status), end.Code)
}

// introduce gives the session on p its id and returns its open envelope, of which
// every byte of memory is reserved in chunks before it is taken: what an Upstream
// learns of the client with the handshake r, which x is the exchange of, once and
// nowhere else.
func (s *Server) introduce(x filter.Exchange, r *http.Request, p *seat, chunks *stream.Stream, claims []string) (draft, error) {
	id, err := ulid.New(s.e.clk.Now(), s.e.entropy)
	if err != nil {
		return draft{}, errcode.Wrap(codeFault, err)
	}
	p.id = id.String()
	o, err := introductionOf(x, s.cfg.Route, claims)
	if err != nil {
		return draft{}, errcode.Wrap(codeFault, err)
	}
	o.offers = slices.Collect(handshake.Tokens(r.Header, handshake.FieldProtocol))
	open, err := o.envelope(p.id, p.c.limit, reserving{chunks})
	switch {
	case errors.Is(err, jsonval.ErrOutputTooLarge):
		return draft{}, errcode.Wrap(stream.CodeTooLarge, errEnvelopeLimit)
	case errors.Is(err, filter.ErrBudget):
		return draft{}, errcode.Wrap(stream.CodeBudget, err)
	case err != nil:
		return draft{}, errcode.Wrap(codeFault, err)
	}
	return open, nil
}

// reserving is a stream as the budget of what waits beside its messages.
type reserving struct{ s *stream.Stream }

// Reserve implements jsonval.Budget.
func (r reserving) Reserve(n int64) error {
	if !r.s.Reserve(int(n)) {
		return filter.ErrBudget
	}
	return nil
}

// Release implements jsonval.Budget.
func (r reserving) Release(n int64) { r.s.Release(int(n)) }

// introductionOf returns what the Upstream learns of a session on the Route of that
// name, for the client that x is the exchange of: its Consumer, those of claims that
// its token has, and the path and query as the request Phases left them.
func introductionOf(x filter.Exchange, route string, claims []string) (introduction, error) {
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
			return introduction{}, err
		}
	}
	return o, nil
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
