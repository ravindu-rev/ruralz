// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package controlstream

import (
	"bytes"
	"context"
	"crypto/tls"
	"crypto/x509"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"connectrpc.com/connect"

	"github.com/ravindu-rev/ruralz/internal/clock/clocktest"
	"github.com/ravindu-rev/ruralz/internal/errcode"
	controlv1 "github.com/ravindu-rev/ruralz/internal/gen/proto/ruralz/control/v1"
	"github.com/ravindu-rev/ruralz/internal/gen/proto/ruralz/control/v1/controlv1connect"
	"github.com/ravindu-rev/ruralz/internal/nodecert"
)

// refuseStream is a stream handler no test expects to run.
func refuseStream(context.Context, Peer, ServerStream) error {
	return errors.New("the stream handler ran")
}

func TestEnroll(t *testing.T) {
	var source string
	s := serve(t, handlerFuncs{stream: refuseStream, enroll: func(_ context.Context, from string, req *controlv1.EnrollRequest) (*controlv1.EnrollResponse, error) {
		source = from
		if req.GetToken() != "good" {
			return nil, errcode.Errorf(CodeToken, "the token is not valid")
		}
		return &controlv1.EnrollResponse{Cluster: "prod", CertificateChain: [][]byte{[]byte("leaf")}}, nil
	}})
	c := s.client(t, nil)
	resp, err := c.Enroll(t.Context(), &controlv1.EnrollRequest{Token: "good", NodeId: testNode})
	if err != nil {
		t.Fatal(err)
	}
	if resp.GetCluster() != "prod" || len(resp.GetCertificateChain()) != 1 {
		t.Errorf("Enroll = %v, want the handler's response", resp)
	}
	if !strings.HasPrefix(source, "127.0.0.1:") {
		t.Errorf("source = %q, want the caller's address", source)
	}
	_, err = c.Enroll(t.Context(), &controlv1.EnrollRequest{Token: "used"})
	if code, _ := errcode.CodeOf(err); code != CodeToken {
		t.Errorf("Enroll with a refused token = %v, want %s", err, CodeToken)
	}
}

// headed is a client's transport that adds a field to the header of each
// RPC, as an instrumented client does.
type headed struct {
	next       http.RoundTripper
	key, value string
}

// RoundTrip sends the RPC with the field.
func (h headed) RoundTrip(r *http.Request) (*http.Response, error) {
	r = r.Clone(r.Context())
	r.Header.Set(h.key, h.value)
	return h.next.RoundTrip(r)
}

// TestRequestHeader: a Handler reads the header that each of the two RPCs
// came with in its context, and nothing outside one.
func TestRequestHeader(t *testing.T) {
	const caller = "00-4bf92f3577b34da6a3ce929d0e0e4736-00f067aa0ba902b7-01"
	told := make(chan string, 2)
	s := serve(t, handlerFuncs{
		enroll: func(ctx context.Context, _ string, _ *controlv1.EnrollRequest) (*controlv1.EnrollResponse, error) {
			told <- "Enroll " + RequestHeader(ctx).Get("Traceparent")
			return &controlv1.EnrollResponse{}, nil
		},
		stream: func(ctx context.Context, _ Peer, _ ServerStream) error {
			told <- "Stream " + RequestHeader(ctx).Get("Traceparent")
			return nil
		},
	})
	tr := s.client(t, s.nodeCertificate(t)).Transport()
	defer tr.CloseIdleConnections()
	rpc := controlv1connect.NewControlStreamClient(&http.Client{Transport: headed{tr, "Traceparent", caller}}, "https://"+s.addr, connect.WithGRPC())
	if _, err := rpc.Enroll(t.Context(), connect.NewRequest(&controlv1.EnrollRequest{})); err != nil {
		t.Fatal(err)
	}
	bidi := rpc.Stream(t.Context())
	if err := bidi.Send(nil); err != nil {
		t.Fatal(err)
	}
	if _, err := bidi.Receive(); !errors.Is(err, io.EOF) {
		t.Fatalf("the stream ends with %v", err)
	}
	for _, want := range []string{"Enroll " + caller, "Stream " + caller} {
		if got := <-told; got != want {
			t.Errorf("the handler is told %q, want %q", got, want)
		}
	}
	if h := RequestHeader(t.Context()); h != nil {
		t.Errorf("outside an RPC the header is %v", h)
	}
}

func TestEnrollRequestIsCapped(t *testing.T) {
	called := false
	s := serve(t, handlerFuncs{stream: refuseStream, enroll: func(context.Context, string, *controlv1.EnrollRequest) (*controlv1.EnrollResponse, error) {
		called = true
		return &controlv1.EnrollResponse{}, nil
	}})
	_, err := s.client(t, nil).Enroll(t.Context(), &controlv1.EnrollRequest{Csr: make([]byte, MaxEnrollBytes)})
	if err == nil || called {
		t.Errorf("Enroll of more than %d bytes = %v, handler ran %t; want a refusal before the handler", MaxEnrollBytes, err, called)
	}
}

func TestStreamCarriesMessagesBothWays(t *testing.T) {
	var peer Peer
	s := serve(t, handlerFuncs{stream: func(_ context.Context, p Peer, ss ServerStream) error {
		peer = p
		for {
			m, err := ss.Receive()
			if errors.Is(err, io.EOF) {
				return nil
			}
			if err != nil {
				return err
			}
			switch m.GetMessage().(type) {
			case *controlv1.StreamRequest_Hello:
				err = ss.Send(&controlv1.StreamResponse{Message: &controlv1.StreamResponse_Snapshot{Snapshot: &controlv1.Snapshot{Chunk: make([]byte, MaxChunkBytes)}}})
			default:
				err = ss.Send(&controlv1.StreamResponse{Message: &controlv1.StreamResponse_HeartbeatReply{HeartbeatReply: &controlv1.HeartbeatReply{}}})
			}
			if err != nil {
				return err
			}
		}
	}})
	st, err := s.client(t, s.nodeCertificate(t)).Open(t.Context(), &controlv1.Hello{BinaryVersion: "0.2.0"})
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	m, err := st.Receive()
	if err != nil || len(m.GetSnapshot().GetChunk()) != MaxChunkBytes {
		t.Fatalf("the first message = %v, want a full Snapshot chunk", err)
	}
	if err := st.Send(&controlv1.StreamRequest{Message: &controlv1.StreamRequest_Heartbeat{Heartbeat: &controlv1.Heartbeat{Ready: true}}}); err != nil {
		t.Fatal(err)
	}
	if m, err := st.Receive(); err != nil || m.GetHeartbeatReply() == nil {
		t.Fatalf("the second message = %v, %v, want a HeartbeatReply", m, err)
	}
	if peer.Cluster != "prod" || peer.NodeID != testNode || peer.Certificate == nil {
		t.Errorf("peer = %+v, want the certificate's Node", peer)
	}
}

func TestStreamErrorReachesTheNode(t *testing.T) {
	cases := []struct {
		name string
		err  error
		want string
	}{
		{"node.id taken", errcode.Errorf(CodeNodeTaken, "another stream holds it"), CodeNodeTaken},
		{"revoked", errcode.Errorf(CodeIdentity, "the Node is revoked"), CodeIdentity},
		{"no leader", errcode.Errorf(CodeNoLeader, "no leader"), CodeNoLeader},
		{"shed", errcode.Errorf(CodeShed, "retry later"), CodeShed},
		{"without a code", errors.New("secret detail"), ""},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			s := serve(t, handlerFuncs{stream: func(context.Context, Peer, ServerStream) error { return c.err }})
			st, err := s.client(t, s.nodeCertificate(t)).Open(t.Context(), &controlv1.Hello{})
			if err == nil {
				defer st.Close()
				_, err = st.Receive()
			}
			if code, _ := errcode.CodeOf(err); err == nil || code != c.want {
				t.Errorf("the stream ended with %v, want code %q", err, c.want)
			}
			if c.want == "" && strings.Contains(err.Error(), "secret detail") {
				t.Errorf("an error without a code reached the Node: %v", err)
			}
		})
	}
}

// TestStreamEndsBeforeItsHello: what Ruralz Control sent before it ended a
// stream reaches the Node although its Hello was never read.
func TestStreamEndsBeforeItsHello(t *testing.T) {
	refusal := errcode.Errorf(CodeShed, "retry later")
	cases := map[string]struct {
		handler func(ServerStream) error
		want    string
	}{
		"with a Reconnect": {func(ss ServerStream) error {
			return ss.Send(&controlv1.StreamResponse{Message: &controlv1.StreamResponse_Reconnect{Reconnect: &controlv1.Reconnect{
				Reason: controlv1.ReconnectReason_RECONNECT_REASON_SHED,
			}}})
		}, ""},
		"with an error": {func(ServerStream) error { return refusal }, CodeShed},
	}
	for name, c := range cases {
		t.Run(name, func(t *testing.T) {
			s := serve(t, handlerFuncs{stream: func(_ context.Context, _ Peer, ss ServerStream) error { return c.handler(ss) }})
			// A Hello past the flow-control window is still being sent when
			// the stream ends.
			st, err := s.client(t, s.nodeCertificate(t)).Open(t.Context(), &controlv1.Hello{BinaryVersion: strings.Repeat("a", MaxMessageBytes-1024)})
			if err != nil {
				t.Fatalf("Open = %v, want the stream", err)
			}
			defer st.Close()
			m, err := st.Receive()
			if c.want != "" {
				if code, _ := errcode.CodeOf(err); code != c.want {
					t.Errorf("Receive = %v, want %s", err, c.want)
				}
				return
			}
			if err != nil || m.GetReconnect().GetReason() != controlv1.ReconnectReason_RECONNECT_REASON_SHED {
				t.Errorf("Receive = %v, %v, want the Reconnect", m, err)
			}
			if _, err := st.Receive(); !errors.Is(err, io.EOF) {
				t.Errorf("Receive after it = %v, want io.EOF", err)
			}
		})
	}
}

// TestOpenFailsWithItsConnection: Open tells a Ruralz Control that cannot
// be reached, or is another one, from one that ended the stream.
func TestOpenFailsWithItsConnection(t *testing.T) {
	s := serve(t, handlerFuncs{stream: refuseStream})
	// An address that takes connections and drops them, as a load balancer
	// without a replica behind it does.
	dropping, err := new(net.ListenConfig).Listen(t.Context(), "tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	done := make(chan struct{})
	go func() {
		defer close(done)
		for {
			c, err := dropping.Accept()
			if err != nil {
				return
			}
			_ = c.Close()
		}
	}()
	t.Cleanup(func() { _ = dropping.Close(); <-done })
	stranger := newAuthority(t, "another CA")
	for name, o := range map[string]ClientOptions{
		"nobody listens":         {Address: "127.0.0.1:1", ServerCAs: func() []string { return []string{s.serverCA.pin()} }},
		"connections are closed": {Address: dropping.Addr().String(), ServerCAs: func() []string { return []string{s.serverCA.pin()} }},
		"another server CA":      {Address: s.addr, ServerCAs: func() []string { return []string{stranger.pin()} }},
	} {
		t.Run(name, func(t *testing.T) {
			o.Clock = clocktest.New(testTime())
			c, err := NewClient(o)
			if err != nil {
				t.Fatal(err)
			}
			st, err := c.Open(t.Context(), &controlv1.Hello{})
			if err == nil {
				_, rerr := st.Receive()
				st.Close()
				t.Fatalf("Open returned a stream, whose Receive returns %v", rerr)
			}
			if code, coded := errcode.CodeOf(err); coded || errors.Is(err, ErrStreamEnded) || errors.Is(err, io.EOF) {
				t.Errorf("Open = %v (%s), want what failed the connection", err, code)
			}
		})
	}
}

func TestStreamEnds(t *testing.T) {
	s := serve(t, handlerFuncs{stream: func(context.Context, Peer, ServerStream) error { return nil }})
	st, err := s.client(t, s.nodeCertificate(t)).Open(t.Context(), &controlv1.Hello{})
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	if _, err := st.Receive(); !errors.Is(err, io.EOF) {
		t.Errorf("Receive after the handler returned = %v, want io.EOF", err)
	}
	for range 100 {
		if err = st.Send(&controlv1.StreamRequest{}); err != nil {
			break
		}
	}
	if !errors.Is(err, ErrStreamEnded) {
		t.Errorf("Send after the stream ended = %v, want ErrStreamEnded", err)
	}
}

func TestStreamNeedsANodeCertificate(t *testing.T) {
	s := serve(t, handlerFuncs{stream: refuseStream})
	replica, err := url.Parse("urn:ruralz:replica:" + testNode)
	if err != nil {
		t.Fatal(err)
	}
	for name, cert := range map[string]*tls.Certificate{
		"no certificate": nil, "a certificate naming no Node": s.node.issue(t, x509.ExtKeyUsageClientAuth, replica),
	} {
		t.Run(name, func(t *testing.T) {
			st, err := s.client(t, cert).Open(t.Context(), &controlv1.Hello{})
			if err == nil {
				defer st.Close()
				_, err = st.Receive()
			}
			if code, _ := errcode.CodeOf(err); code != CodeIdentity {
				t.Errorf("Stream = %v, want %s", err, CodeIdentity)
			}
		})
	}
}

func TestClientRefusesAnotherServerCA(t *testing.T) {
	s := serve(t, handlerFuncs{enroll: func(context.Context, string, *controlv1.EnrollRequest) (*controlv1.EnrollResponse, error) {
		return &controlv1.EnrollResponse{}, nil
	}})
	other := newAuthority(t, "another CA")
	pins := []string{other.pin()}
	c, err := NewClient(ClientOptions{Address: s.addr, ServerCAs: func() []string { return pins }, Clock: clocktest.New(testTime())})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := c.Enroll(t.Context(), &controlv1.EnrollRequest{}); err == nil {
		t.Error("Enroll reached a server whose CA is not pinned")
	}
	pins = append(pins, s.serverCA.pin())
	if _, err := c.Enroll(t.Context(), &controlv1.EnrollRequest{}); err != nil {
		t.Errorf("Enroll after the pin was added = %v", err)
	}
}

func TestOnlyGRPCIsServed(t *testing.T) {
	_, h := NewHandler(handlerFuncs{})
	for _, contentType := range []string{"application/json", "application/proto", "application/grpc-web", ""} {
		r, err := http.NewRequestWithContext(t.Context(), http.MethodPost, controlv1connect.ControlStreamEnrollProcedure, bytes.NewReader(nil))
		if err != nil {
			t.Fatal(err)
		}
		r.Header.Set("Content-Type", contentType)
		w := &recorder{h: http.Header{}}
		h.ServeHTTP(w, r)
		if w.status != http.StatusUnsupportedMediaType {
			t.Errorf("Content-Type %q = status %d, want 415", contentType, w.status)
		}
	}
}

// recorder keeps a response's status.
type recorder struct {
	h      http.Header
	status int
}

func (r *recorder) Header() http.Header         { return r.h }
func (r *recorder) Write(b []byte) (int, error) { return len(b), nil }
func (r *recorder) WriteHeader(status int)      { r.status = status }

func TestOneGRPCCodePerCode(t *testing.T) {
	want := map[string]connect.Code{
		CodeToken: connect.CodeUnauthenticated, CodeNodeTaken: connect.CodeAlreadyExists, CodeIdentity: connect.CodePermissionDenied,
		CodeNoLeader: connect.CodeUnavailable, CodeShed: connect.CodeUnavailable, "RZ-CP-013": connect.CodeInternal,
	}
	for code, grpc := range want {
		if got := connect.CodeOf(toWire(errcode.Errorf(code, "detail"))); got != grpc {
			t.Errorf("gRPC code of %s = %v, want %v", code, got, grpc)
		}
	}
	if toWire(nil) != nil {
		t.Error("no error became one")
	}
	canceled := connect.NewError(connect.CodeCanceled, errors.New("gone"))
	if got := connect.CodeOf(toWire(canceled)); got != connect.CodeCanceled {
		t.Errorf("a connect error became %v, want it unchanged", got)
	}
}

// TestStatusOf: an error is named by the gRPC status the Node reads, as
// gRPC spells it.
func TestStatusOf(t *testing.T) {
	for _, tc := range []struct {
		name string
		err  error
		want string
	}{
		{"none", nil, "OK"},
		{"a refused token", errcode.Errorf(CodeToken, "detail"), "UNAUTHENTICATED"},
		{"a taken node.id", errcode.Errorf(CodeNodeTaken, "detail"), "ALREADY_EXISTS"},
		{"a revoked certificate", errcode.Errorf(CodeIdentity, "detail"), "PERMISSION_DENIED"},
		{"no leader", errcode.Errorf(CodeNoLeader, "detail"), "UNAVAILABLE"},
		{"a wrapped code", fmt.Errorf("enroll: %w", errcode.Errorf(CodeShed, "detail")), "UNAVAILABLE"},
		{"a malformed message", fmt.Errorf("%w: a nonce of 3 bytes", ErrMalformed), "INVALID_ARGUMENT"},
		{"no code", errors.New("disk full"), "INTERNAL"},
		{"a Node that went away", context.Canceled, "CANCELLED"}, //nolint:misspell // gRPC spells the status with two letters l.
		{"a deadline", context.DeadlineExceeded, "DEADLINE_EXCEEDED"},
	} {
		if got := StatusOf(tc.err); got != tc.want {
			t.Errorf("%s: StatusOf = %s, want %s", tc.name, got, tc.want)
		}
	}
}

// TestServes: the client asks GET /v2/ under the Node's certificate whether
// Ruralz Control there would keep a stream of the Node now. Any answer but 200
// and no answer at all are its reason not to, and no question leaves a
// connection open.
func TestServes(t *testing.T) {
	s := serve(t, handlerFuncs{stream: refuseStream})
	asks := make(chan string, 1)
	var status atomic.Int64
	s.mux.HandleFunc("GET /v2/{$}", func(w http.ResponseWriter, r *http.Request) {
		if len(r.TLS.PeerCertificates) == 0 {
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		asks <- r.TLS.PeerCertificates[0].URIs[0].String()
		w.WriteHeader(int(status.Load()))
	})
	closed := make(chan struct{}, 1)
	c := s.client(t, s.nodeCertificate(t))
	dial := c.o.Dial
	c.o.Dial = func(ctx context.Context, network, address string) (net.Conn, error) {
		conn, err := dial(ctx, network, address)
		if err != nil {
			return nil, err
		}
		return &countedConn{Conn: conn, closed: sync.OnceFunc(func() { closed <- struct{}{} })}, nil
	}
	for _, tc := range []struct {
		status int64
		want   string
	}{
		{http.StatusOK, ""},
		{http.StatusServiceUnavailable, "503 Service Unavailable"},
		{http.StatusUnauthorized, "401 Unauthorized"},
		{http.StatusNoContent, "204 No Content"},
	} {
		status.Store(tc.status)
		err := c.Serves(t.Context())
		if got := <-asks; got != (nodecert.Identity{Cluster: "prod", NodeID: testNode}).URI().String() {
			t.Errorf("%d: %s asks, want the Node", tc.status, got)
		}
		if tc.want == "" && err != nil || tc.want != "" && (err == nil || !strings.Contains(err.Error(), tc.want)) {
			t.Errorf("Serves() with the answer %d = %v, want %q", tc.status, err, tc.want)
		}
		<-closed
	}

	if err := s.client(t, nil).Serves(t.Context()); err == nil || !strings.Contains(err.Error(), "401") {
		t.Errorf("Serves() without a certificate = %v, want the 401 of Ruralz Control", err)
	}
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	if err := c.Serves(ctx); !errors.Is(err, context.Canceled) {
		t.Errorf("Serves() in a context that ended = %v, want %v", err, context.Canceled)
	}
	refused := errors.New("connection refused")
	c.o.Dial = func(context.Context, string, string) (net.Conn, error) { return nil, refused }
	if err := c.Serves(t.Context()); !errors.Is(err, refused) {
		t.Errorf("Serves() without a connection = %v, want %v", err, refused)
	}
}

func TestNewClientChecksItsOptions(t *testing.T) {
	pins := func() []string { return nil }
	for name, o := range map[string]ClientOptions{"no port": {Address: "control.example", ServerCAs: pins}, "no pins": {Address: "control.example:8091"}} {
		if _, err := NewClient(o); err == nil {
			t.Errorf("NewClient with %s succeeded", name)
		}
	}
}

// TestCloseSendSaysGoodbye: what the Node sent before it closed its side
// arrives, and Ruralz Control then ends the stream.
func TestCloseSendSaysGoodbye(t *testing.T) {
	got := make(chan bool, 1)
	s := serve(t, handlerFuncs{stream: func(_ context.Context, _ Peer, ss ServerStream) error {
		draining := false
		for {
			m, err := ss.Receive()
			if errors.Is(err, io.EOF) {
				got <- draining
				return nil
			}
			if err != nil {
				return err
			}
			draining = m.GetHeartbeat().GetDraining()
		}
	}})
	st, err := s.client(t, s.nodeCertificate(t)).Open(t.Context(), &controlv1.Hello{})
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	if err := st.Send(&controlv1.StreamRequest{Message: &controlv1.StreamRequest_Heartbeat{Heartbeat: &controlv1.Heartbeat{Draining: true}}}); err != nil {
		t.Fatal(err)
	}
	if err := st.CloseSend(); err != nil {
		t.Fatal(err)
	}
	if _, err := st.Receive(); !errors.Is(err, io.EOF) {
		t.Errorf("Receive after CloseSend = %v, want io.EOF", err)
	}
	if !<-got {
		t.Error("the message sent before CloseSend did not arrive")
	}
}

// TestCloseIsNoGoodbye: Ruralz Control reads a stream that the Node closes as
// a canceled one and never as one that CloseSend ended, whether it answered the
// Node before or not, and also when the transport hears of the end of the
// request alone, before it learns that the call is canceled.
func TestCloseIsNoGoodbye(t *testing.T) {
	for _, answered := range []bool{false, true} {
		for name, end := range map[string]func(*clientStream){
			"closed": (*clientStream).Close,
			"the end of the request comes first": func(s *clientStream) {
				s.once.Do(func() {
					s.cancel()
					_ = s.bidi.CloseRequest()
				})
			},
		} {
			t.Run(fmt.Sprintf("%s, answered %t", name, answered), func(t *testing.T) {
				open, got := make(chan struct{}), make(chan error, 1)
				s := serve(t, handlerFuncs{stream: func(_ context.Context, _ Peer, ss ServerStream) error {
					_, err := ss.Receive()
					if err == nil && answered {
						err = ss.Send(&controlv1.StreamResponse{})
					}
					close(open)
					if err == nil {
						_, err = ss.Receive()
					}
					got <- err
					return err
				}})
				st, err := s.client(t, s.nodeCertificate(t)).Open(t.Context(), &controlv1.Hello{})
				if err != nil {
					t.Fatal(err)
				}
				cs, ok := st.(*clientStream)
				if !ok {
					t.Fatalf("the stream is a %T", st)
				}
				// The connection stays when the test ends the request alone.
				defer cs.t.CloseIdleConnections()
				<-open
				if answered {
					if _, err := st.Receive(); err != nil {
						t.Fatal(err)
					}
				}
				end(cs)
				if err := <-got; StatusOf(err) != "CANCELLED" { //nolint:misspell // gRPC spells it with two letters l.
					t.Errorf("Ruralz Control reads %v, want a canceled stream", err)
				}
			})
		}
	}
}

// TestCloseEndsTheConnection: a stream's connection ends with the stream,
// so a Node that redials for days leaves none behind.
func TestCloseEndsTheConnection(t *testing.T) {
	s := serve(t, handlerFuncs{stream: func(ctx context.Context, _ Peer, ss ServerStream) error {
		if err := ss.Send(&controlv1.StreamResponse{}); err != nil {
			return err
		}
		<-ctx.Done()
		return ctx.Err()
	}})
	open := new(atomic.Int64)
	c := s.client(t, s.nodeCertificate(t))
	dial := c.o.Dial
	c.o.Dial = func(ctx context.Context, network, address string) (net.Conn, error) {
		conn, err := dial(ctx, network, address)
		if err != nil {
			return nil, err
		}
		open.Add(1)
		return &countedConn{Conn: conn, closed: sync.OnceFunc(func() { open.Add(-1) })}, nil
	}
	for range 10 {
		st, err := c.Open(t.Context(), &controlv1.Hello{})
		if err != nil {
			t.Fatal(err)
		}
		if _, err := st.Receive(); err != nil {
			t.Fatal(err)
		}
		st.Close()
	}
	deadline := time.Now().Add(10 * time.Second)
	for open.Load() > 0 {
		if time.Now().After(deadline) {
			t.Fatalf("%d connections of closed streams are still open", open.Load())
		}
		time.Sleep(time.Millisecond)
	}
}

// TestContextEndsAnIdleStream: the end of a stream's context ends the
// stream on both sides, also while nothing is being sent or received.
func TestContextEndsAnIdleStream(t *testing.T) {
	ended := make(chan struct{})
	s := serve(t, handlerFuncs{stream: func(ctx context.Context, _ Peer, ss ServerStream) error {
		defer close(ended)
		if err := ss.Send(&controlv1.StreamResponse{}); err != nil {
			return err
		}
		<-ctx.Done()
		return ctx.Err()
	}})
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	st, err := s.client(t, s.nodeCertificate(t)).Open(ctx, &controlv1.Hello{})
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	if _, err := st.Receive(); err != nil {
		t.Fatal(err)
	}
	cancel()
	late := time.NewTimer(10 * time.Second)
	defer late.Stop()
	select {
	case <-ended:
	case <-late.C:
		t.Fatal("Ruralz Control still waits after the Node's context ended")
	}
	if _, err := st.Receive(); err == nil || errors.Is(err, io.EOF) {
		t.Errorf("Receive() = %v, want an error", err)
	}
	if err := st.Send(&controlv1.StreamRequest{}); err == nil {
		t.Error("a message was sent on the ended stream")
	}
}

// countedConn reports its Close.
type countedConn struct {
	net.Conn
	closed func()
}

// Close closes the connection.
func (c *countedConn) Close() error {
	c.closed()
	return c.Conn.Close()
}
