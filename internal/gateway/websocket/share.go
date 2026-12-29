// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package websocket

import (
	"context"
	"io"
	"log/slog"
	"net/http"
	"sync"
	"time"

	"github.com/ravindu-rev/ruralz/internal/errcode"
	"github.com/ravindu-rev/ruralz/internal/filter"
	"github.com/ravindu-rev/ruralz/internal/filter/cors"
	"github.com/ravindu-rev/ruralz/internal/gateway/snapshot"
	"github.com/ravindu-rev/ruralz/internal/gateway/stream"
)

// RetireTimeout is how long the shared connections of a Route have to end once its
// snapshot is over (target; docs/architecture/07-multi-protocol.md "Multiplexing").
// The last snapshot of a Node is over at the deadline of its Drain, which leaves 2 s for
// all that still runs, so an Upstream that takes nothing gets a part of them.
const RetireTimeout = time.Second

// share has the shared connections of one Route on one snapshot, one for each
// Endpoint (docs/architecture/07-multi-protocol.md "Multiplexing"). The first
// session on an Endpoint opens one, on its own goroutine, and those that come
// meanwhile wait for the same dial.
type share struct {
	e *Engine
	// upstreams are the settings of the Route's Upstreams by their name.
	upstreams map[string]Settings
	// maxMessage is limits.maxChunkBytes.
	maxMessage int64
	log        *slog.Logger

	mu sync.Mutex
	// links has what a session finds of an Endpoint, and conns every connection
	// that runs, those that end included, with what ends its context.
	links   map[snapshot.SharedEndpoint]*link
	conns   map[*shared]context.CancelFunc
	running sync.WaitGroup
}

// link is an Endpoint with a shared connection, or with the dial of one.
type link struct {
	// conn is the connection, nil until the dial is over.
	conn *shared
	// over is closed once the dial is. err is why it failed then, nil when there
	// is a connection, or when whoever dialed gave up.
	over chan struct{}
	err  error
}

// newShare returns the share of a Route without a connection.
func (e *Engine) newShare(upstreams map[string]Settings, maxMessage int64, log *slog.Logger) *share {
	return &share{
		e: e, upstreams: upstreams, maxMessage: maxMessage, log: log,
		links: map[snapshot.SharedEndpoint]*link{}, conns: map[*shared]context.CancelFunc{},
	}
}

// joiner is the share for the legs of one request, whose handshake is asks.
type joiner struct {
	*share
	call snapshot.Call
	asks *http.Request
}

// Admit implements snapshot.Sharer. Nothing on a shared connection says where the page
// of a session is from, so the Node judges it, before it takes a place for it or opens
// a connection: the response Phases run on the 101 that the page would get, which then
// stands for that of the place.
func (j joiner) Admit(ctx context.Context, upstream string, ep snapshot.SharedEndpoint) error {
	if !cors.Foreign(j.call.Exchange(), j.asks.Header) {
		return nil
	}
	_, err := offer(ctx, j.call, j.asks, &snapshot.UpstreamResponse{
		Status: http.StatusSwitchingProtocols, Header: j.upstreams[upstream].selected(j.asks), Upstream: upstream, Endpoint: ep.Identity(), Live: true,
	})
	return err
}

// Join implements snapshot.Sharer.
func (j joiner) Join(ctx context.Context, upstream string, ep snapshot.SharedEndpoint) (io.ReadCloser, snapshot.SharedDial, error) {
	for {
		p, l, dials := j.find(ep)
		switch {
		case p != nil:
			return p, nil, nil
		case dials:
			return nil, &dialing{share: j.share, link: l, call: j.call, upstream: upstream, ep: ep}, nil
		}
		select {
		case <-l.over:
			if l.err != nil {
				return nil, nil, l.err
			}
		case <-ctx.Done():
			return nil, nil, context.Cause(ctx)
		}
	}
}

// find returns a place on the connection to ep, or its link while somebody dials.
// dials says that the caller is the one to.
func (s *share) find(ep snapshot.SharedEndpoint) (p *seat, l *link, dials bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if l = s.links[ep]; l != nil {
		if l.conn == nil {
			return nil, l, false
		}
		if p = l.conn.sit(); p != nil {
			return p, l, false
		}
		// The connection ends, and the next one takes its place.
	}
	l = &link{over: make(chan struct{})}
	s.links[ep] = l
	return nil, l, true
}

// dialing implements snapshot.SharedDial.
type dialing struct {
	share    *share
	link     *link
	call     snapshot.Call
	upstream string
	ep       snapshot.SharedEndpoint
	// apart is what the handshake is sent on, once it is.
	apart *snapshot.Apart
}

// Outbound implements snapshot.SharedDial.
func (d *dialing) Outbound(ctx context.Context) (*snapshot.Outbound, error) {
	a, err := d.call.Apart(ctx)
	if err != nil {
		return nil, err
	}
	d.apart = a
	// The reader of the connection waits for nothing, so what it takes to decompress
	// an envelope is there for as long as the connection is.
	if d.compresses() && !a.Held.Reserve(inflating) {
		return nil, errcode.Wrap(stream.CodeBudget, filter.ErrBudget)
	}
	return a.Out, nil
}

// compresses reports whether the handshake offers compression.
func (d *dialing) compresses() bool { return d.share.upstreams[d.upstream].Compression }

// Open implements snapshot.SharedDial.
func (d *dialing) Open(ctx context.Context, sw snapshot.Switched) (place io.ReadCloser, err error) {
	s := d.share
	defer func() {
		if place != nil {
			return
		}
		// A fault leaves neither a connection behind nor anybody who waits for one.
		if err == nil {
			_ = sw.Close()
		}
		d.Fail(err)
	}()
	conn, err := s.e.adopt(ctx, sw, s.upstreams[d.upstream])
	if err != nil {
		return nil, err
	}
	d.apart.Done()
	if d.compresses() && !conn.in.deflate {
		d.apart.Held.Release(inflating)
	}
	c := s.e.newShared(conn, d.apart.Held, s.maxMessage, d.upstream, d.ep, s.log)
	c.forget = func() { s.forget(d.ep, d.link) }
	p := c.sit()
	s.start(c) //nolint:contextcheck // the connection outlives the request whose leg opened it.
	d.settle(c, nil)
	return p, nil
}

// Fail implements snapshot.SharedDial.
func (d *dialing) Fail(why error) {
	if d.apart != nil {
		d.apart.Done()
		d.apart.Held.Close()
	}
	d.settle(nil, why)
}

// settle ends the dial for everybody who waits for it.
func (d *dialing) settle(c *shared, why error) {
	s := d.share
	s.mu.Lock()
	defer s.mu.Unlock()
	if c == nil {
		delete(s.links, d.ep)
	}
	d.link.conn, d.link.err = c, why
	close(d.link.over)
}

// start runs c on a goroutine of the share's.
func (s *share) start(c *shared) {
	ctx, end := context.WithCancel(context.Background())
	s.mu.Lock()
	defer s.mu.Unlock()
	s.conns[c] = end
	s.running.Go(func() {
		defer s.stopped(c)
		c.run(ctx)
	})
}

// stopped lets go of c, which runs no more.
func (s *share) stopped(c *shared) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.conns[c]()
	delete(s.conns, c)
}

// forget has nobody find l any more, whose connection ends.
func (s *share) forget(ep snapshot.SharedEndpoint, l *link) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.links[ep] == l {
		delete(s.links, ep)
	}
}

// Close implements io.Closer for a snapshot that is over, whose sessions are too: the
// connections say goodbye once what waits went out, and those that are left after
// RetireTimeout are cut.
func (s *share) Close() error {
	if s.retire() == 0 {
		return nil
	}
	timer := s.e.clk.AfterFunc(RetireTimeout, s.cut)
	defer timer.Stop()
	s.running.Wait()
	return nil
}

// retire asks every connection to end and returns how many there are.
func (s *share) retire() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	for c := range s.conns {
		c.retire()
	}
	return len(s.conns)
}

// cut ends every connection at once.
func (s *share) cut() {
	s.mu.Lock()
	defer s.mu.Unlock()
	for c, end := range s.conns {
		c.keep.ended.Store(true)
		end()
	}
}
