// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package controlstream

import (
	"context"
	"crypto/tls"
	"crypto/x509"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"sync"
	"sync/atomic"
	"time"

	"connectrpc.com/connect"

	"github.com/ravindu-rev/ruralz/internal/capin"
	"github.com/ravindu-rev/ruralz/internal/clock"
	"github.com/ravindu-rev/ruralz/internal/errcode"
	controlv1 "github.com/ravindu-rev/ruralz/internal/gen/proto/ruralz/control/v1"
	"github.com/ravindu-rev/ruralz/internal/gen/proto/ruralz/control/v1/controlv1connect"
	"github.com/ravindu-rev/ruralz/internal/relaycert"
	"github.com/ravindu-rev/ruralz/internal/relayref"
	"github.com/ravindu-rev/ruralz/internal/tlsconf"
)

// ErrStreamEnded is a Send on a stream Ruralz Control ended: its Receive
// returns why.
var ErrStreamEnded = errors.New("controlstream: the stream ended")

// ClientStream is a Node's end of a stream. One goroutine may send while
// another receives.
type ClientStream interface {
	// Send writes a message and returns once the transport took its bytes,
	// or ErrStreamEnded.
	Send(m *controlv1.StreamRequest) error
	// Receive returns Ruralz Control's next message, io.EOF once it ended
	// the stream without an error, and an RZ-CP error it ended it with.
	Receive() (*controlv1.StreamResponse, error)
	// CloseSend ends the Node's side after the messages sent before it,
	// which Ruralz Control still reads; it then ends the stream, and
	// Receive returns io.EOF. Nothing is sent after it.
	CloseSend() error
	// Close cancels the stream and ends its connection. Ruralz Control never
	// reads that as the end that CloseSend says.
	Close()
}

// ClientOptions configure a Client.
type ClientOptions struct {
	// Address is a HOST:PORT of RURALZ_CONFIG=ruralz-control://HOST:8091.
	Address string
	// ServerCAs returns the fingerprints of the 8091 server CAs trusted
	// now: the Enrollment token's, then the anchor set's.
	ServerCAs func() []string
	// Certificate returns the Node's client certificate; nil during Enroll.
	Certificate func() (*tls.Certificate, error)
	// Cluster returns the Node's own Cluster, "" while only Ruralz Control knows
	// it, as for a Node that enrolls with a service account token; nil is that. The
	// certificate of a regional relay has to name it, or the address does not serve
	// the Node (docs/architecture/04-control-plane-and-gitops.md "The regional
	// relay").
	Cluster func() string
	// Dial opens TCP connections; nil uses a net.Dialer.
	Dial func(ctx context.Context, network, address string) (net.Conn, error)
	// Clock checks the server certificate's validity; nil is clock.Real().
	Clock clock.Clock
}

// Client dials the Control Stream. Every call and every stream has a
// connection of its own.
type Client struct {
	o ClientOptions
}

// NewClient checks o and returns a Client.
func NewClient(o ClientOptions) (*Client, error) {
	if _, _, err := net.SplitHostPort(o.Address); err != nil {
		return nil, fmt.Errorf("controlstream: address %q: %w", o.Address, err)
	}
	if o.ServerCAs == nil {
		return nil, errors.New("controlstream: a client needs the pinned server CAs")
	}
	if o.Dial == nil {
		d := &net.Dialer{Timeout: dialTimeout}
		o.Dial = d.DialContext
	}
	if o.Clock == nil {
		o.Clock = clock.Real()
	}
	if o.Cluster == nil {
		o.Cluster = func() string { return "" }
	}
	return &Client{o: o}, nil
}

// Dial bounds (target).
const (
	dialTimeout      = 10 * time.Second
	handshakeTimeout = 10 * time.Second
)

// Transport returns a new transport to the address: TLS 1.3 under the
// pinned server CAs, to a replica or to a regional relay of the Node's Cluster,
// the Node certificate when there is one, HTTP/2 only with pings, and never a
// proxy. The Plugin pull relay's client uses one too. The caller closes its idle
// connections.
func (c *Client) Transport() *http.Transport { return c.transport(c.serves) }

// serves returns an error for the server certificate of a regional relay that does
// not serve the Node's Cluster.
func (c *Client) serves(server *x509.Certificate) error {
	return relaycert.Check(server, c.o.Cluster())
}

// transport returns a Transport that takes a server whose certificate takes does.
func (c *Client) transport(takes func(server *x509.Certificate) error) *http.Transport {
	cfg := capin.Client(c.o.ServerCAs, c.o.Clock.Now, tlsconf.ProtoH2)
	verify := cfg.VerifyConnection
	cfg.VerifyConnection = func(cs tls.ConnectionState) error {
		if err := verify(cs); err != nil {
			return err
		}
		return takes(cs.PeerCertificates[0])
	}
	if c.o.Certificate != nil {
		cfg.GetClientCertificate = func(*tls.CertificateRequestInfo) (*tls.Certificate, error) { return c.o.Certificate() }
	}
	protos := new(http.Protocols)
	protos.SetHTTP2(true)
	return &http.Transport{DialContext: c.o.Dial, TLSClientConfig: cfg, TLSHandshakeTimeout: handshakeTimeout, Protocols: protos, HTTP2: clientHTTP2()}
}

// rpc returns a connect client over t, whose connection ends with its call: a
// transport that kept it would hold the connection of every stream the Node
// closed.
func (c *Client) rpc(t *http.Transport) controlv1connect.ControlStreamClient {
	t.DisableKeepAlives = true
	return controlv1connect.NewControlStreamClient(&http.Client{Transport: canceling{t}}, "https://"+c.o.Address,
		connect.WithGRPC(), connect.WithReadMaxBytes(MaxMessageBytes), connect.WithSendMaxBytes(MaxMessageBytes))
}

// canceling is a transport that resets a canceled call, whatever it hears of
// first. net/http reads the body of a request without a look at its context,
// so the end of the body, which wakes it, would else pass for the end of the
// Node's messages.
type canceling struct{ next http.RoundTripper }

// RoundTrip sends r with a body that fails once r is canceled.
func (t canceling) RoundTrip(r *http.Request) (*http.Response, error) {
	if r.Body != nil && r.Body != http.NoBody {
		body := r.Body
		r = r.WithContext(r.Context())
		r.Body = cancelable{ReadCloser: body, ctx: r.Context()}
	}
	return t.next.RoundTrip(r)
}

// cancelable is the body of a request in ctx.
type cancelable struct {
	io.ReadCloser
	ctx context.Context
}

// Read reads on. The end of the body of a canceled request is an error.
func (b cancelable) Read(p []byte) (int, error) {
	n, err := b.ReadCloser.Read(p)
	if errors.Is(err, io.EOF) && b.ctx.Err() != nil {
		err = b.ctx.Err()
	}
	return n, err
}

// Enroll redeems a token. A client that does not know the Node's Cluster learns it
// from the answer, and so takes none from a regional relay that does not serve it.
func (c *Client) Enroll(ctx context.Context, req *controlv1.EnrollRequest) (*controlv1.EnrollResponse, error) {
	var server atomic.Pointer[x509.Certificate]
	takes := c.serves
	if c.o.Cluster() == "" {
		takes = func(cert *x509.Certificate) error { server.Store(cert); return nil }
	}
	t := c.transport(takes)
	defer t.CloseIdleConnections()
	resp, err := c.rpc(t).Enroll(ctx, connect.NewRequest(req))
	if err != nil {
		return nil, fromWire(err)
	}
	if cert := server.Load(); cert != nil {
		if err := relaycert.Check(cert, resp.Msg.GetCluster()); err != nil {
			return nil, fmt.Errorf("controlstream: %w", err)
		}
	}
	return resp.Msg, nil
}

// Serves asks Ruralz Control at the address whether it would keep a stream of
// the Node now, and returns nil when it would: the base path of the Plugin pull
// relay answers that, for the Node's certificate
// (docs/architecture/04-control-plane-and-gitops.md "Plugin pull relay").
func (c *Client) Serves(ctx context.Context) error {
	t := c.Transport()
	t.DisableKeepAlives = true
	defer t.CloseIdleConnections()
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, "https://"+c.o.Address+relayref.Base, http.NoBody)
	if err != nil {
		return fmt.Errorf("controlstream: %w", err)
	}
	resp, err := t.RoundTrip(req)
	if err != nil {
		return fmt.Errorf("controlstream: %w", err)
	}
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode != http.StatusOK {
		return fmt.Errorf("controlstream: Ruralz Control answers %s", resp.Status)
	}
	return nil
}

// Open opens a stream and sends hello, its first message. It fails when the
// connection does. The stream ends when ctx is done or Close is called, and
// its error, such as RZ-CP-003, is Receive's. Ruralz Control may end a
// stream before it reads the Hello, as with a Reconnect while it sheds: that
// is no error here, and Receive returns what it sent.
func (c *Client) Open(ctx context.Context, hello *controlv1.Hello) (ClientStream, error) {
	ctx, cancel := context.WithCancel(ctx)
	t := c.Transport()
	s := &clientStream{bidi: c.rpc(t).Stream(ctx), cancel: cancel, t: t}
	// The transport waits for the Node's next message without watching
	// ctx, so an idle stream ends with ctx only when something closes it.
	context.AfterFunc(ctx, s.Close)
	if err := s.Send(&controlv1.StreamRequest{Message: &controlv1.StreamRequest_Hello{Hello: hello}}); err != nil {
		if errors.Is(err, ErrStreamEnded) {
			// connect says as much of a connection that failed, and keeps
			// what came of the call for Receive.
			s.early = new(received)
			s.early.m, s.early.err = s.receive()
			if err = s.early.err; answered(err) {
				return s, nil
			}
		}
		s.Close()
		return nil, err
	}
	return s, nil
}

// answered reports whether what a stream's Receive returned came from
// Ruralz Control: a message, the end of the stream or a coded error.
func answered(err error) bool {
	_, coded := errcode.CodeOf(err)
	return err == nil || coded || errors.Is(err, io.EOF)
}

// clientStream is a stream over its own transport.
type clientStream struct {
	bidi   *connect.BidiStreamForClient[controlv1.StreamRequest, controlv1.StreamResponse]
	cancel context.CancelFunc
	t      *http.Transport
	once   sync.Once
	// early is what Open received already, which the first Receive returns.
	early *received
}

// received is what one Receive returned.
type received struct {
	m   *controlv1.StreamResponse
	err error
}

// Send writes a message. connect answers a send on a stream the server
// ended with io.EOF and keeps the server's error for Receive.
func (s *clientStream) Send(m *controlv1.StreamRequest) error {
	err := s.bidi.Send(m)
	if errors.Is(err, io.EOF) {
		return ErrStreamEnded
	}
	if err != nil {
		return fromWire(err)
	}
	return nil
}

// Receive returns the next message.
func (s *clientStream) Receive() (*controlv1.StreamResponse, error) {
	if e := s.early; e != nil {
		s.early = nil
		return e.m, e.err
	}
	return s.receive()
}

// receive waits for the next message.
func (s *clientStream) receive() (*controlv1.StreamResponse, error) {
	m, err := s.bidi.Receive()
	if errors.Is(err, io.EOF) {
		return nil, io.EOF
	}
	if err != nil {
		return nil, fromWire(err)
	}
	return m, nil
}

// CloseSend half-closes the call.
func (s *clientStream) CloseSend() error {
	if err := s.bidi.CloseRequest(); err != nil {
		return fromWire(err)
	}
	return nil
}

// Close cancels the call and closes the connection. The end of the request
// wakes the transport, which then resets the call.
func (s *clientStream) Close() {
	s.once.Do(func() {
		s.cancel()
		_ = s.bidi.CloseRequest()
		_ = s.bidi.CloseResponse()
		s.t.CloseIdleConnections()
	})
}
