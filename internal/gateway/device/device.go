// Copyright 2027 Revington
// SPDX-License-Identifier: Apache-2.0

package device

import (
	"context"
	"crypto/tls"
	"errors"
	"fmt"
	"log/slog"
	"maps"
	"net"
	"net/netip"
	"slices"
	"sync"

	"github.com/ravindu-rev/ruralz/internal/clock"
	"github.com/ravindu-rev/ruralz/internal/filter"
	"github.com/ravindu-rev/ruralz/internal/gateway/body"
	"github.com/ravindu-rev/ruralz/internal/gateway/ingress"
	"github.com/ravindu-rev/ruralz/internal/gateway/listener"
	"github.com/ravindu-rev/ruralz/internal/gateway/mqtt"
	"github.com/ravindu-rev/ruralz/internal/gateway/snapshot"
	"github.com/ravindu-rev/ruralz/internal/gateway/stream"
	"github.com/ravindu-rev/ruralz/internal/telemetry/emit"
)

// headBytes bounds a CONNECT that comes while the Node has no snapshot, whose limits it would have. It is
// the default of limits.maxRequestHeaderBytes.
const headBytes = 64 << 10

// ErrOptions reports Options without something that a Server needs.
var ErrOptions = errors.New("device: incomplete options")

// Gate decides whether a device may connect. The request handler implements it.
type Gate interface {
	// SignIn runs the Policy of the listener on the CONNECT of a device and says what came of it. It takes
	// the snapshot that is current when it begins, sees to its own time limit, and returns soon after ctx
	// ended, which is when the connection has to go.
	SignIn(ctx context.Context, a *Applicant) Verdict
}

// Conn is the connection of a device as its listener accepted it. *listener.Conn implements it.
type Conn interface {
	// Listener returns the name of the listener.
	Listener() string
	// MQTT returns what the listener served devices with at the time.
	MQTT() *snapshot.ListenerMQTT
	// Metrics returns the handles of the listener, which hold on for as long as the connection does.
	Metrics() *emit.ListenerMetrics
	// Stripe returns the stripe of the connection for metrics and pins.
	Stripe() emit.Stripe
	// Peer returns the address of the device. On a listener with proxyProtocol it is there once the first
	// bytes of the connection were read.
	Peer() netip.AddrPort
	// Cache returns the memo that auth.mtls has for the connection.
	Cache() *filter.ConnCache
	// ClientCertRequested reports whether the handshake asked for a client certificate.
	ClientCertRequested() bool
}

// Applicant is a device that wants to sign in.
type Applicant struct {
	Conn Conn
	// TLS is the state of its TLS session, nil without one.
	TLS *tls.ConnectionState
	// UserName and Password are what it sent, "" where it sent none. Nobody logs them.
	UserName, Password string
}

// Verdict is what came of a sign-in.
type Verdict struct {
	// Device is who signed in, nil for a device that may not connect.
	Device *ingress.Device
	// Grant is what the Policy left of the credential, and Consumer the Digest that the Consumer of the
	// device had, zero without one. By both the Node tells later whether the sign-in still holds.
	Grant    filter.Grant
	Consumer snapshot.Digest
	// Status is the status with which an HTTP client would be refused, and Code its RZ code, empty where
	// there is none. Status is 200 for a device that may connect, and 0 where its connection ended before
	// anybody had decided.
	Status int
	Code   string
}

// Snapshots has the current snapshot, nil before the first. *retire.Holder implements it.
type Snapshots interface {
	Active() *snapshot.Snapshot
}

// Options is what a Server needs. All of it is required but the Logger.
type Options struct {
	// Gate signs the devices in, and Runner runs their messages.
	Gate   Gate
	Runner ingress.Runner
	// Snapshots has the snapshot by which a sign-in has to hold.
	Snapshots Snapshots
	// Budget is the buffer budget of the Node, which the memory of the messages comes from.
	Budget *body.Budget
	// Streams is the Registry of the Node, which tells each connection of a Drain at a time of its own.
	Streams *stream.Registry
	Clock   clock.Clock
	// Logger comes from internal/telemetry; nil discards.
	Logger *slog.Logger
}

// Server serves the devices of a Node, those of all its listeners. It is safe for concurrent use.
type Server struct {
	o Options
	// sessions knows the connection of each device.
	sessions *mqtt.Sessions
	// revised has an element while another snapshot became current and Run has not looked at the connections
	// since.
	revised chan struct{}

	mu sync.Mutex
	// links are the connections that Serve has.
	links map[*link]struct{}
	// drains is set once no device signs in any more, and over once every connection has to end.
	drains, over bool
}

var _ listener.Devices = (*Server)(nil)

// New returns a Server. Its owner runs Run, and calls Revised after each snapshot that becomes current.
func New(o Options) (*Server, error) {
	switch {
	case o.Gate == nil:
		return nil, fmt.Errorf("%w: Gate is required", ErrOptions)
	case o.Runner == nil:
		return nil, fmt.Errorf("%w: Runner is required", ErrOptions)
	case o.Snapshots == nil:
		return nil, fmt.Errorf("%w: Snapshots is required", ErrOptions)
	case o.Budget == nil:
		return nil, fmt.Errorf("%w: Budget is required", ErrOptions)
	case o.Streams == nil:
		return nil, fmt.Errorf("%w: Streams is required", ErrOptions)
	case o.Clock == nil:
		return nil, fmt.Errorf("%w: Clock is required", ErrOptions)
	}
	if o.Logger == nil {
		o.Logger = slog.New(slog.DiscardHandler)
	}
	return &Server{o: o, sessions: mqtt.NewSessions(), revised: make(chan struct{}, 1), links: make(map[*link]struct{})}, nil
}

// Serve implements listener.Devices.
func (s *Server) Serve(ctx context.Context, rec *listener.Conn, conn net.Conn) {
	s.ServeConn(ctx, rec, conn)
}

// ServeConn is Serve for a connection of any kind: conn, or the TLS connection over it, which rec describes.
func (s *Server) ServeConn(ctx context.Context, rec Conn, conn net.Conn) {
	l := newLink(s, rec)
	defer close(l.done)
	s.add(l)
	defer s.remove(l)
	defer s.o.Streams.Leave(&l.entry)
	l.srv.Serve(ctx, conn, s.limits(rec.MQTT()))
}

// limits returns the limits of a connection that comes now: those of its listener, and for the size of a
// packet those of the current snapshot, which the device is told and which so stay as they are. Each
// message runs within the limits of its own snapshot beside them.
func (s *Server) limits(m *snapshot.ListenerMQTT) mqtt.Limits {
	l := mqtt.Limits{ReceiveMaximum: m.ReceiveMaximum, MaxKeepAlive: m.MaxKeepAlive, MaxHeaderBytes: headBytes}
	if snap := s.o.Snapshots.Active(); snap != nil {
		l.MaxPayloadBytes, l.MaxHeaderBytes = snap.Gateway.Limits.MaxRequestBodyBytes, int(snap.Gateway.Limits.MaxRequestHeaderBytes)
	}
	return l
}

// Revised says that another snapshot became current. It does not wait: Run looks at the connections.
func (s *Server) Revised() {
	select {
	case s.revised <- struct{}{}:
	default:
		// Run has yet to begin, and then sees this snapshot too.
	}
}

// Run ends the connections whose sign-in does not hold by a snapshot that became current, right after it
// did, until ctx ends. Each other connection hears nothing of it.
func (s *Server) Run(ctx context.Context) error {
	for {
		select {
		case <-ctx.Done():
			return nil
		case <-s.revised:
		}
		for _, l := range s.open() {
			select {
			case <-ctx.Done():
				return nil
			default:
				l.revised(ctx)
			}
		}
	}
}

// Drain has no further device sign in: each hears that the server is unavailable, and connects to another
// Node. Those that are signed in go on until the Registry of streams tells them.
func (s *Server) Drain() {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.drains = true
}

// draining reports whether no further device signs in.
func (s *Server) draining() bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.drains
}

// Shutdown implements listener.Devices: every connection ends with the word that the server shuts down, once
// the messages that run have their answers, and one that comes later ends at once. When ctx ends first it
// returns the error of that, and whoever ends the context of Serve ends the rest.
func (s *Server) Shutdown(ctx context.Context) error {
	s.mu.Lock()
	s.drains, s.over = true, true
	s.mu.Unlock()
	open := s.open()
	for _, l := range open {
		l.shutdown()
	}
	for _, l := range open {
		select {
		case <-l.done:
		case <-ctx.Done():
			return ctx.Err()
		}
	}
	return nil
}

// open returns the connections that Serve has.
func (s *Server) open() []*link {
	s.mu.Lock()
	defer s.mu.Unlock()
	return slices.Collect(maps.Keys(s.links))
}

// add counts l among the connections, and ends it where Shutdown was called.
func (s *Server) add(l *link) {
	s.mu.Lock()
	s.links[l] = struct{}{}
	over := s.over
	s.mu.Unlock()
	if over {
		l.shutdown()
	}
}

// remove forgets l.
func (s *Server) remove(l *link) {
	s.mu.Lock()
	defer s.mu.Unlock()
	delete(s.links, l)
}
