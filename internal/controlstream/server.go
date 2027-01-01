// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package controlstream

import (
	"context"
	"crypto/x509"
	"errors"
	"io"
	"net/http"
	"strings"
	"sync"
	"time"

	"connectrpc.com/connect"

	"github.com/ravindu-rev/ruralz/internal/errcode"
	controlv1 "github.com/ravindu-rev/ruralz/internal/gen/proto/ruralz/control/v1"
	"github.com/ravindu-rev/ruralz/internal/gen/proto/ruralz/control/v1/controlv1connect"
	"github.com/ravindu-rev/ruralz/internal/nodecert"
	"github.com/ravindu-rev/ruralz/internal/portlimit"
)

// Peer is the Node at the other end of a connection, named by its verified
// client certificate.
type Peer struct {
	nodecert.Identity
	// Certificate is the verified leaf.
	Certificate *x509.Certificate
	// Source is the connection's remote address.
	Source string
}

// Handler is Ruralz Control's side of the two RPCs. An error it returns
// with an RZ-CP code reaches the Node with that code; one without reads as
// an internal error.
type Handler interface {
	// Enroll redeems a token for a caller without a certificate, at
	// address source.
	Enroll(ctx context.Context, source string, req *controlv1.EnrollRequest) (*controlv1.EnrollResponse, error)
	// Stream serves one Node's stream until it returns, which ends the
	// stream; ctx is done once the Node or the connection is gone.
	Stream(ctx context.Context, peer Peer, s ServerStream) error
}

// ServerStream is Ruralz Control's end of a stream. One goroutine may send
// while another receives.
type ServerStream interface {
	// Send writes a message and returns once the transport took its bytes.
	Send(m *controlv1.StreamResponse) error
	// Receive returns the Node's next message, io.EOF once it closed its
	// end.
	Receive() (*controlv1.StreamRequest, error)
}

// StreamEnder is what the ServerStream of a Handler NewHandler serves also
// is: the means to end a call blocked on the Node. Both methods may be
// called from any goroutine, and more than once.
type StreamEnder interface {
	// StopReceiving fails the Receive under way and every later one. The
	// stream stays open to send, so a Handler can wait for the goroutine
	// that receives before it returns, and its error still reaches the
	// Node.
	StopReceiving()
	// Abort resets the stream: the Send under way, blocked on a Node that
	// takes no bytes, and every later call fail at once, and the Node reads
	// a reset stream instead of an error.
	Abort()
}

// The full names of the two RPCs.
const (
	MethodEnroll = controlv1connect.ControlStreamName + "/Enroll"
	MethodStream = controlv1connect.ControlStreamName + "/Stream"
)

// procedurePrefix is the path of the service's procedures.
const procedurePrefix = "/" + controlv1connect.ControlStreamName + "/"

// NewHandler returns the path prefix of the service and its handler. An
// EnrollRequest is capped at MaxEnrollBytes and every other message at
// MaxMessageBytes; Stream without a verified Node certificate is refused
// with RZ-CP-003 before a message is read; and only gRPC is served, not
// connect's other protocols.
func NewHandler(h Handler) (string, http.Handler) {
	svc := service{h: h}
	send := connect.WithSendMaxBytes(MaxMessageBytes)
	_, enroll := controlv1connect.NewControlStreamHandler(svc, connect.WithReadMaxBytes(MaxEnrollBytes), send)
	_, stream := controlv1connect.NewControlStreamHandler(svc, connect.WithReadMaxBytes(MaxMessageBytes), send)
	refuse := connect.NewErrorWriter()
	return procedurePrefix, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if !isGRPC(r) {
			http.Error(w, "the Control Stream speaks gRPC", http.StatusUnsupportedMediaType)
			return
		}
		ctx := context.WithValue(r.Context(), headerKey{}, r.Header)
		if r.URL.Path == controlv1connect.ControlStreamEnrollProcedure {
			enroll.ServeHTTP(w, r.WithContext(ctx))
			return
		}
		p, err := PeerOf(r)
		if err != nil {
			_ = refuse.Write(w, r, toWire(err))
			return
		}
		c := &call{peer: p, body: r.Body, ctl: http.NewResponseController(w)}
		defer c.end()
		stream.ServeHTTP(w, r.WithContext(context.WithValue(ctx, callKey{}, c)))
	})
}

// isGRPC reports whether a request is a gRPC call.
func isGRPC(r *http.Request) bool {
	ct := r.Header.Get("Content-Type")
	return strings.HasPrefix(ct, "application/grpc") && !strings.HasPrefix(ct, "application/grpc-web")
}

// IsStream reports whether the handler of NewHandler serves r as a Control
// Stream, which goes on for as long as the Node and the Handler want: a call
// of Stream on a connection with a Node's certificate.
func IsStream(r *http.Request) bool {
	if r.URL.Path != controlv1connect.ControlStreamStreamProcedure || !isGRPC(r) {
		return false
	}
	_, err := PeerOf(r)
	return err == nil
}

// headerKey keys the header of an RPC in its context.
type headerKey struct{}

// RequestHeader returns the header that the RPC served in ctx came with, nil
// outside an RPC. Its trace context is what a Handler reads of it: who calls
// is told by the connection alone.
func RequestHeader(ctx context.Context) http.Header {
	h, _ := ctx.Value(headerKey{}).(http.Header)
	return h
}

// RequireUnexpired returns next behind the check TLS makes only at the
// handshake: a request on a connection whose client certificate has expired
// since, by now, is refused with RZ-CP-003, and the connection closes, so
// the Node dials again with a renewed certificate. A request that is not
// gRPC is refused with the status 403 and the code in its body.
func RequireUnexpired(now func() time.Time, next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.TLS == nil || len(r.TLS.VerifiedChains) == 0 || len(r.TLS.VerifiedChains[0]) == 0 {
			next.ServeHTTP(w, r)
			return
		}
		leaf := r.TLS.VerifiedChains[0][0]
		if !now().After(leaf.NotAfter) {
			next.ServeHTTP(w, r)
			return
		}
		Refuse(w, r, errcode.Errorf(CodeIdentity, "the Node certificate expired at %s", leaf.NotAfter.UTC().Format(time.RFC3339)), http.StatusForbidden)
	})
}

// Refuse answers a request with err, whatever it asks for, and has its connection
// close: a call of the Control Stream with the code of err, and any other request
// with a status and the text of err.
func Refuse(w http.ResponseWriter, r *http.Request, err error, status int) {
	w.Header().Set("Connection", "close")
	if refuse := connect.NewErrorWriter(); refuse.IsSupported(r) {
		_ = refuse.Write(w, r, toWire(err))
		return
	}
	http.Error(w, err.Error(), status)
}

// PeerOf returns the Node a request's verified client certificate names,
// for the Control Stream and the Plugin pull relay beside it. A request
// without one, or with a certificate that names no Node, is RZ-CP-003.
func PeerOf(r *http.Request) (Peer, error) {
	if r.TLS == nil || len(r.TLS.VerifiedChains) == 0 || len(r.TLS.VerifiedChains[0]) == 0 {
		return Peer{}, errcode.Errorf(CodeIdentity, "a Node certificate is required")
	}
	leaf := r.TLS.VerifiedChains[0][0]
	id, err := nodecert.Of(leaf)
	if err != nil {
		return Peer{}, errcode.Wrap(CodeIdentity, err)
	}
	return Peer{Identity: id, Certificate: leaf, Source: r.RemoteAddr}, nil
}

// callKey keys the call in a stream's context.
type callKey struct{}

// call is what a stream's handler needs of its request beside the messages.
type call struct {
	peer Peer

	// mu guards body and ctl, which belong to the HTTP server again once
	// the handler returned, ended.
	mu    sync.Mutex
	ended bool
	body  io.Closer
	ctl   *http.ResponseController
}

// end marks the handler as returned.
func (c *call) end() {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.ended = true
}

// use runs fn unless the handler returned.
func (c *call) use(fn func()) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if !c.ended {
		fn()
	}
}

// serverStream is a stream and the means to end it.
type serverStream struct {
	*connect.BidiStream[controlv1.StreamRequest, controlv1.StreamResponse]
	c *call
}

// StopReceiving closes the request body, which fails a blocked read.
func (s serverStream) StopReceiving() { s.c.use(func() { _ = s.c.body.Close() }) }

// Abort sets a write deadline that has passed, on which the HTTP/2 server
// resets the stream.
func (s serverStream) Abort() { s.c.use(func() { _ = s.c.ctl.SetWriteDeadline(time.Unix(1, 0)) }) }

// service adapts a Handler to connect.
type service struct{ h Handler }

// Enroll serves the unary RPC.
func (s service) Enroll(ctx context.Context, req *connect.Request[controlv1.EnrollRequest]) (*connect.Response[controlv1.EnrollResponse], error) {
	resp, err := s.h.Enroll(ctx, req.Peer().Addr, req.Msg)
	if err != nil {
		return nil, toWire(err)
	}
	return connect.NewResponse(resp), nil
}

// Stream serves the bidirectional RPC.
func (s service) Stream(ctx context.Context, bidi *connect.BidiStream[controlv1.StreamRequest, controlv1.StreamResponse]) error {
	c, ok := ctx.Value(callKey{}).(*call)
	if !ok {
		return toWire(errcode.Wrap(CodeIdentity, errors.New("a Node certificate is required")))
	}
	return toWire(s.h.Stream(ctx, c.peer, serverStream{BidiStream: bidi, c: c}))
}

// HTTP2 returns the HTTP/2 settings of the 8091 server: those of every port,
// and the end of a connection whose peer takes no byte.
func HTTP2() *http.HTTP2Config {
	c := portlimit.HTTP2()
	c.WriteByteTimeout = writeTimeout
	return c
}

// clientHTTP2 returns the HTTP/2 settings of a Node's client, which finds a
// dead peer as the server does. What it may be sent ahead of its reads is as
// much as net/http takes, for the sake of Snapshots and artifacts.
func clientHTTP2() *http.HTTP2Config {
	return &http.HTTP2Config{SendPingTimeout: portlimit.PingAfter, PingTimeout: portlimit.PingTimeout, WriteByteTimeout: writeTimeout}
}

// writeTimeout closes a connection whose peer takes no byte of a pending
// write for this long (target).
const writeTimeout = 30 * time.Second
