// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package controlstream

import (
	"context"
	"crypto/x509"
	"errors"
	"net/http"
	"strings"
	"time"

	"connectrpc.com/connect"

	"github.com/ravindu-rev/ruralz/internal/errcode"
	controlv1 "github.com/ravindu-rev/ruralz/internal/gen/proto/ruralz/control/v1"
	"github.com/ravindu-rev/ruralz/internal/gen/proto/ruralz/control/v1/controlv1connect"
	"github.com/ravindu-rev/ruralz/internal/nodecert"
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
		if ct := r.Header.Get("Content-Type"); !strings.HasPrefix(ct, "application/grpc") || strings.HasPrefix(ct, "application/grpc-web") {
			http.Error(w, "the Control Stream speaks gRPC", http.StatusUnsupportedMediaType)
			return
		}
		if r.URL.Path == controlv1connect.ControlStreamEnrollProcedure {
			enroll.ServeHTTP(w, r)
			return
		}
		p, err := PeerOf(r)
		if err != nil {
			_ = refuse.Write(w, r, toWire(err))
			return
		}
		stream.ServeHTTP(w, r.WithContext(context.WithValue(r.Context(), peerKey{}, p)))
	})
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

// peerKey keys the Peer in a stream's context.
type peerKey struct{}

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
	p, ok := ctx.Value(peerKey{}).(Peer)
	if !ok {
		return toWire(errcode.Wrap(CodeIdentity, errors.New("a Node certificate is required")))
	}
	return toWire(s.h.Stream(ctx, p, bidi))
}

// HTTP2 returns the HTTP/2 settings of the 8091 server and of a Node's
// client: pings find a dead peer, as a stream has no timeout.
func HTTP2() *http.HTTP2Config {
	return &http.HTTP2Config{SendPingTimeout: pingAfter, PingTimeout: pingTimeout, WriteByteTimeout: writeTimeout}
}

// writeTimeout closes a connection whose peer takes no byte of a pending
// write for this long (target).
const writeTimeout = 30 * time.Second
