// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

// Package mockgrpc is the gRPC server of the tests
// (docs/engineering/03-testing-and-quality-strategy.md, "Process harness"): a
// grpc-go server on loopback, in cleartext or with the TLS configuration passed
// in, whose procedures are functions over the bytes of messages. A test needs no
// generated code, and asserts on what came over the wire.
//
// [Raw] is an HTTP/2 server beside it whose handler writes its responses itself,
// for what no gRPC server answers.
//
// Goroutines: the serve loop and the handlers of the calls, owned by the
// [Server]; Close, or the end of the Start context, ends every call and waits
// for them.
package mockgrpc

import (
	"context"
	"crypto/tls"
	"errors"
	"fmt"
	"maps"
	"math"
	"net"
	"sync"
	"sync/atomic"
	"time"

	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/credentials"
	"google.golang.org/grpc/credentials/insecure"
	_ "google.golang.org/grpc/encoding/gzip" // a server that takes and sends gzip, as most do
	"google.golang.org/grpc/metadata"
	"google.golang.org/grpc/stats"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/protoadapt"
)

// Handler answers one call. The error it returns is the status of the call: nil
// is OK, Status gives any other.
type Handler func(c *Call) error

// Config configures a Server.
type Config struct {
	// Listen is the listen address; default "127.0.0.1:0".
	Listen string
	// TLS, when set, serves over TLS with this configuration.
	TLS *tls.Config
	// MaxStreams is how many calls a connection may have at once; 0 tells
	// clients no limit.
	MaxStreams uint32
	// Handler answers the procedures without a handler of their own. Without
	// one they are UNIMPLEMENTED.
	Handler Handler
	// Health serves grpc.health.v1; SetHealth says what it answers.
	Health bool
	// Descriptors is an encoded FileDescriptorSet that the server's reflection
	// service describes, in its versions v1 and v1alpha. Without one the server
	// has no such service.
	Descriptors []byte
}

// Server is a running gRPC server.
type Server struct {
	addr   string
	srv    *grpc.Server
	health *healthService
	conns  connections
	calls  atomic.Int64

	mu    sync.Mutex
	procs map[string]Handler
	def   Handler

	served    chan struct{}
	closeOnce sync.Once
	stopAfter func() bool
	// going waits for GoAway.
	going sync.WaitGroup
}

// Start listens and serves until Close is called or ctx ends.
func Start(ctx context.Context, c Config) (*Server, error) {
	if c.Listen == "" {
		c.Listen = "127.0.0.1:0"
	}
	s := &Server{procs: map[string]Handler{}, def: c.Handler, served: make(chan struct{})}
	creds := insecure.NewCredentials()
	if c.TLS != nil {
		creds = credentials.NewTLS(c.TLS.Clone())
	}
	opts := []grpc.ServerOption{
		grpc.Creds(creds),
		grpc.ForceServerCodecV2(newCodec()),
		grpc.StatsHandler(&s.conns),
		grpc.UnknownServiceHandler(s.serve),
		grpc.MaxRecvMsgSize(math.MaxInt32),
		grpc.WaitForHandlers(true),
	}
	if c.MaxStreams > 0 {
		opts = append(opts, grpc.MaxConcurrentStreams(c.MaxStreams))
	}
	s.srv = grpc.NewServer(opts...)
	if c.Health {
		s.health = newHealth()
		s.health.register(s.srv)
	}
	if c.Descriptors != nil {
		if err := reflect(s.srv, c.Descriptors); err != nil {
			return nil, err
		}
	}
	ln, err := (&net.ListenConfig{}).Listen(ctx, "tcp", c.Listen)
	if err != nil {
		return nil, fmt.Errorf("mockgrpc: listen %s: %w", c.Listen, err)
	}
	s.addr = ln.Addr().String()
	go func() {
		defer close(s.served)
		_ = s.srv.Serve(ln)
	}()
	stop := context.AfterFunc(ctx, s.Close)
	s.mu.Lock()
	s.stopAfter = stop
	s.mu.Unlock()
	return s, nil
}

// Addr returns the listen address (host:port).
func (s *Server) Addr() string { return s.addr }

// Handle answers procedure, "/package.Service/Method", with h from now on. It
// does not reach the health and reflection services.
func (s *Server) Handle(procedure string, h Handler) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.procs[procedure] = h
}

// Calls returns how many calls came, those of the health and reflection
// services not included.
func (s *Server) Calls() int { return int(s.calls.Load()) }

// Connections returns how many connections the server took, and how many of them
// are open.
func (s *Server) Connections() (taken, open int) {
	return int(s.conns.seq.Load()), int(s.conns.open.Load())
}

// GoAway stops taking connections and tells the open ones with a GOAWAY frame
// that they get no more calls; those under way go on.
func (s *Server) GoAway() { s.going.Go(s.srv.GracefulStop) }

// Close ends every call and connection and waits for the handlers. It is
// idempotent.
func (s *Server) Close() {
	s.closeOnce.Do(func() {
		if s.health != nil {
			s.health.srv.Shutdown()
		}
		s.srv.Stop()
		s.going.Wait()
		<-s.served
		s.mu.Lock()
		stop := s.stopAfter
		s.mu.Unlock()
		if stop != nil {
			stop()
		}
	})
}

// serve answers a call of a service that grpc-go does not know.
func (s *Server) serve(_ any, stream grpc.ServerStream) error {
	s.calls.Add(1)
	ctx := stream.Context()
	c := &Call{stream: stream}
	c.Procedure, _ = grpc.MethodFromServerStream(stream)
	if md, ok := metadata.FromIncomingContext(ctx); ok {
		c.Metadata = md
		if a := md.Get(":authority"); len(a) > 0 {
			c.Authority = a[0]
		}
	}
	if d, ok := ctx.Deadline(); ok {
		c.Timeout = time.Until(d)
	}
	c.Conn, _ = ctx.Value(connKey{}).(int64)
	s.mu.Lock()
	h, ok := s.procs[c.Procedure]
	if !ok {
		h = s.def
	}
	s.mu.Unlock()
	if h == nil {
		return status.Errorf(codes.Unimplemented, "unknown procedure %s", c.Procedure)
	}
	return h(c)
}

// Call is a call as its handler sees it.
type Call struct {
	// Procedure is "/package.Service/Method".
	Procedure string
	// Authority is the call's :authority.
	Authority string
	// Metadata is the call's metadata, with the values of -bin names decoded.
	Metadata map[string][]string
	// Timeout is about what was left of the time that the call's grpc-timeout
	// gave it, 0 without one.
	Timeout time.Duration
	// Conn numbers the server's connections from 1.
	Conn int64

	stream grpc.ServerStream
}

// Context ends with the call, and when the client goes away.
func (c *Call) Context() context.Context { return c.stream.Context() }

// Recv returns the client's next message, and io.EOF after its last one.
func (c *Call) Recv() ([]byte, error) {
	var m frame
	if err := c.stream.RecvMsg(&m); err != nil {
		return nil, err
	}
	return m, nil
}

// Send sends m to the client, after the response headers.
func (c *Call) Send(m []byte) error { return c.stream.SendMsg(frame(m)) }

// SetHeader adds metadata to the response headers.
func (c *Call) SetHeader(md map[string][]string) error { return c.stream.SetHeader(maps.Clone(md)) }

// SendHeader sends the response headers, which otherwise go out with the first
// message.
func (c *Call) SendHeader() error { return c.stream.SendHeader(nil) }

// SetTrailer adds metadata to the trailer.
func (c *Call) SetTrailer(md map[string][]string) { c.stream.SetTrailer(maps.Clone(md)) }

// Status returns the error with which a Handler ends a call with the status
// code, message and details.
func Status(code uint32, message string, details ...proto.Message) error {
	st := status.New(codes.Code(code), message)
	if len(details) > 0 {
		list := make([]protoadapt.MessageV1, len(details))
		for i, d := range details {
			list[i] = protoadapt.MessageV1Of(d)
		}
		with, err := st.WithDetails(list...)
		if err != nil {
			return fmt.Errorf("mockgrpc: details of a status: %w", err)
		}
		st = with
	}
	return st.Err()
}

// Echo is a Handler that sends every message back as it comes, and the metadata
// that is not gRPC's or HTTP's own in the response headers. It ends with OK after
// the client's last message.
func Echo(c *Call) error {
	md := map[string][]string{}
	for k, v := range c.Metadata {
		switch k {
		case ":authority", "content-type", "user-agent":
		default:
			md[k] = v
		}
	}
	if err := c.SetHeader(md); err != nil {
		return err
	}
	for {
		m, err := c.Recv()
		if err != nil {
			return eof(err)
		}
		if err := c.Send(m); err != nil {
			return err
		}
	}
}

// Unary returns a Handler that takes one message and answers with what reply
// makes of it.
func Unary(reply func(c *Call, message []byte) ([]byte, error)) Handler {
	return func(c *Call) error {
		m, err := c.Recv()
		if err != nil {
			return fmt.Errorf("mockgrpc: the call has no message: %w", err)
		}
		if _, err := c.Recv(); eof(err) != nil {
			return errors.New("mockgrpc: the call has more than one message")
		}
		out, err := reply(c, m)
		if err != nil {
			return err
		}
		return c.Send(out)
	}
}

// connKey leads from the context of a call to the number of its connection.
type connKey struct{}

// connections numbers and counts the server's connections.
type connections struct {
	seq  atomic.Int64
	open atomic.Int64
}

var _ stats.Handler = (*connections)(nil)

// TagConn numbers a connection.
func (h *connections) TagConn(ctx context.Context, _ *stats.ConnTagInfo) context.Context {
	return context.WithValue(ctx, connKey{}, h.seq.Add(1))
}

// HandleConn counts the open connections.
func (h *connections) HandleConn(_ context.Context, e stats.ConnStats) {
	switch e.(type) {
	case *stats.ConnBegin:
		h.open.Add(1)
	case *stats.ConnEnd:
		h.open.Add(-1)
	}
}

// TagRPC returns ctx.
func (*connections) TagRPC(ctx context.Context, _ *stats.RPCTagInfo) context.Context { return ctx }

// HandleRPC does nothing.
func (*connections) HandleRPC(context.Context, stats.RPCStats) {}
