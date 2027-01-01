// Copyright 2027 Revington
// SPDX-License-Identifier: Apache-2.0

package mqtt

import (
	"context"
	"maps"
	"net"
	"slices"
	"sync"

	"github.com/ravindu-rev/ruralz/internal/clock"
	"github.com/ravindu-rev/ruralz/internal/gateway/mqtt/packet"
)

// Server serves MQTT on the connections that a listener gives it.
type Server struct {
	clk      clock.Clock
	handler  Handler
	sessions *Sessions
	hooks    Hooks

	mu    sync.Mutex
	conns map[*Conn]struct{}
	// over is set once Drain was called, with the reason code for the devices.
	over bool
	code packet.ReasonCode
}

// New returns a Server.
func New(cfg Config) *Server {
	s := &Server{clk: cfg.Clock, handler: cfg.Handler, sessions: cfg.Sessions, hooks: cfg.Hooks, conns: make(map[*Conn]struct{})}
	if s.sessions == nil {
		s.sessions = NewSessions()
	}
	return s
}

// Serve serves one connection and closes it. It returns once nothing of it is left: every message
// that ran has ended, and the Session has heard of the end. conn is as the listener accepted it, a
// *tls.Conn included, whose handshake runs within the time that the device has for its CONNECT.
//
// When ctx ends, the connection is closed at once and its messages are canceled, without a word to
// the device. Shutdown is the way to end it in order.
func (s *Server) Serve(ctx context.Context, conn net.Conn, l Limits) {
	// The connection ends before its messages and the Handler hear of the end of ctx, so that what
	// they make of that does not reach the device.
	messages, cancel := context.WithCancel(context.WithoutCancel(ctx))
	defer cancel()
	c := newConn(s, conn, l, cancel)
	defer close(c.done)
	s.add(c)
	defer s.remove(c)
	cut := make(chan struct{})
	stop := context.AfterFunc(ctx, func() {
		defer close(cut)
		defer cancel()
		defer c.contain()
		c.end(End{Cause: Canceled, Code: packet.UnspecifiedError, Err: context.Cause(ctx)})
		c.cut()
	})
	defer func() {
		if !stop() {
			<-cut
		}
	}()
	c.serve(messages)
	c.close(messages)
}

// Drain has every connection end with the reason code, such as packet.ServerShuttingDown when the
// Node drains, and every one that Serve gets from now on. It does not wait for that. A device hears
// of it once the messages that run have ended and their answers have left. Those that it sends
// meanwhile, or whose payload is still on its way, are not taken, so it sends them again elsewhere
// where it asked for an answer. Its Will Message does not run: it did nothing wrong, and connects
// again.
func (s *Server) Drain(code packet.ReasonCode) { s.drain(code) }

// drain is Drain, and returns the connections that are open.
func (s *Server) drain(code packet.ReasonCode) []*Conn {
	s.mu.Lock()
	s.over, s.code = true, code
	conns := slices.Collect(maps.Keys(s.conns))
	s.mu.Unlock()
	for _, c := range conns {
		c.Drain(code)
	}
	return conns
}

// Shutdown is Drain, and returns nil once all connections have ended. When ctx ends first, it cancels
// the messages that still run, which has their connections end, and returns the error of ctx without
// waiting for that.
func (s *Server) Shutdown(ctx context.Context, code packet.ReasonCode) error {
	conns := s.drain(code)
	for _, c := range conns {
		select {
		case <-c.done:
		case <-ctx.Done():
			for _, c := range conns {
				c.cancel()
			}
			return ctx.Err()
		}
	}
	return nil
}

// add counts c among the connections that Drain ends, and ends it itself where that was called.
func (s *Server) add(c *Conn) {
	s.mu.Lock()
	s.conns[c] = struct{}{}
	over, code := s.over, s.code
	s.mu.Unlock()
	if over {
		c.Drain(code)
	}
}

// remove forgets c.
func (s *Server) remove(c *Conn) {
	s.mu.Lock()
	defer s.mu.Unlock()
	delete(s.conns, c)
}
