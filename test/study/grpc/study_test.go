// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package grpc

import (
	"bytes"
	"context"
	"crypto/tls"
	"crypto/x509"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"testing"
	"time"

	"connectrpc.com/connect"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/credentials"
	"google.golang.org/grpc/credentials/insecure"
	testgrpc "google.golang.org/grpc/interop/grpc_testing"
	"google.golang.org/grpc/metadata"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/proto"
)

// env is the study's topology: the Upstream, the proxy, and the proxy
// served unencrypted (HTTP/1.1 and HTTP/2 with prior knowledge) and over
// TLS (HTTP/1.1 and HTTP/2).
type env struct {
	up     *upstream
	upAddr string
	proxy  *proxy
	h2c    *httptest.Server
	tls    *httptest.Server
}

// newEnv starts the topology with the Route timeout timeout.
func newEnv(tb testing.TB, timeout time.Duration) *env {
	tb.Helper()
	up := &upstream{canceled: make(chan error, 8)}
	lis, err := (&net.ListenConfig{}).Listen(tb.Context(), "tcp", "127.0.0.1:0")
	if err != nil {
		tb.Fatal(err)
	}
	srv := grpc.NewServer()
	testgrpc.RegisterTestServiceServer(srv, up)
	go func() { _ = srv.Serve(lis) }()
	tb.Cleanup(srv.Stop)
	conn := dial(tb, lis.Addr().String(), insecure.NewCredentials())
	p := newProxy(conn, timeout, "/grpc.testing.TestService/")
	h2c := httptest.NewUnstartedServer(p)
	var protos http.Protocols
	protos.SetHTTP1(true)
	protos.SetUnencryptedHTTP2(true)
	h2c.Config.Protocols = &protos
	h2c.Start()
	tb.Cleanup(h2c.Close)
	ts := httptest.NewUnstartedServer(p)
	ts.EnableHTTP2 = true
	ts.StartTLS()
	tb.Cleanup(ts.Close)
	return &env{up: up, upAddr: lis.Addr().String(), proxy: p, h2c: h2c, tls: ts}
}

// dial returns a grpc-go client connection to addr.
func dial(tb testing.TB, addr string, creds credentials.TransportCredentials) *grpc.ClientConn {
	tb.Helper()
	conn, err := grpc.NewClient("passthrough:///"+addr, grpc.WithTransportCredentials(creds))
	if err != nil {
		tb.Fatal(err)
	}
	tb.Cleanup(func() { _ = conn.Close() })
	return conn
}

// grpcGo returns a grpc-go caller of the proxy, over HTTP/2 with prior
// knowledge or over TLS.
func (e *env) grpcGo(tb testing.TB, overTLS bool) caller {
	tb.Helper()
	if !overTLS {
		return grpcCaller{testgrpc.NewTestServiceClient(dial(tb, strings.TrimPrefix(e.h2c.URL, "http://"), insecure.NewCredentials()))}
	}
	pool := x509.NewCertPool()
	pool.AddCert(e.tls.Certificate())
	creds := credentials.NewTLS(&tls.Config{RootCAs: pool, MinVersion: tls.VersionTLS12})
	return grpcCaller{testgrpc.NewTestServiceClient(dial(tb, strings.TrimPrefix(e.tls.URL, "https://"), creds))}
}

// httpVersion is how a connect client reaches the proxy.
type httpVersion int

const (
	h2c httpVersion = iota
	http1
	overTLS
)

// connectGo returns a connect-go caller of the proxy speaking a protocol
// (connect.WithGRPC(), connect.WithGRPCWeb(), or none for Connect).
func (e *env) connectGo(v httpVersion, opts ...connect.ClientOption) caller {
	switch v {
	case http1:
		return connectCaller{hc: &http.Client{Transport: &http.Transport{}}, base: e.h2c.URL, opts: opts}
	case overTLS:
		return connectCaller{hc: e.tls.Client(), base: e.tls.URL, opts: opts}
	default:
		var protos http.Protocols
		protos.SetUnencryptedHTTP2(true)
		return connectCaller{hc: &http.Client{Transport: &http.Transport{Protocols: &protos}}, base: e.h2c.URL, opts: opts}
	}
}

// result is what a client saw of one call: the response payloads, a
// client stream's aggregated size as text, the response header and
// trailer with binary values decoded, and the status of a failed call.
type result struct {
	payloads []string
	header   http.Header
	trailer  http.Header
	err      error
	code     connect.Code
	message  string
	details  []string
}

// caller makes the four call types with the metadata x-client and the
// binary x-client-bin.
type caller interface {
	unary(ctx context.Context, req *testgrpc.SimpleRequest) result
	clientStream(ctx context.Context, n int) result
	serverStream(ctx context.Context, n int) result
	bidi(ctx context.Context, payloads ...string) result
}

// payload is a Payload of body s.
func payload(s string) *testgrpc.Payload { return &testgrpc.Payload{Body: []byte(s)} }

// grpcCaller calls with a grpc-go client.
type grpcCaller struct{ c testgrpc.TestServiceClient }

func clientContext(ctx context.Context) context.Context {
	return metadata.AppendToOutgoingContext(ctx, "x-client", "c", "x-client-bin", "\x00\xff")
}

// fromMD returns md as a header.
func fromMD(md metadata.MD) http.Header {
	h := http.Header{}
	for k, vs := range md {
		for _, v := range vs {
			h.Add(k, v)
		}
	}
	return h
}

// grpcStatus fills r's status from a grpc-go error.
func (r *result) grpcStatus(err error) {
	r.err = err
	if err == nil {
		return
	}
	st := status.Convert(err)
	r.code, r.message = connect.Code(st.Code()), st.Message()
	for _, d := range st.Details() {
		if p, ok := d.(*testgrpc.Payload); ok {
			r.details = append(r.details, string(p.GetBody()))
		}
	}
}

func (g grpcCaller) unary(ctx context.Context, req *testgrpc.SimpleRequest) result {
	var header, trailer metadata.MD
	res, err := g.c.UnaryCall(clientContext(ctx), req, grpc.Header(&header), grpc.Trailer(&trailer))
	r := result{header: fromMD(header), trailer: fromMD(trailer)}
	r.grpcStatus(err)
	if err == nil {
		r.payloads = []string{string(res.GetPayload().GetBody())}
	}
	return r
}

func (g grpcCaller) clientStream(ctx context.Context, n int) result {
	s, err := g.c.StreamingInputCall(clientContext(ctx))
	if err != nil {
		var r result
		r.grpcStatus(err)
		return r
	}
	for range n {
		if s.Send(&testgrpc.StreamingInputCallRequest{Payload: payload("ab")}) != nil {
			break
		}
	}
	res, err := s.CloseAndRecv()
	var r result
	r.grpcStatus(err)
	if h, herr := s.Header(); herr == nil {
		r.header = fromMD(h)
	}
	r.trailer = fromMD(s.Trailer())
	if err == nil {
		r.payloads = []string{strconv.Itoa(int(res.GetAggregatedPayloadSize()))}
	}
	return r
}

func (g grpcCaller) serverStream(ctx context.Context, n int) result {
	params := make([]*testgrpc.ResponseParameters, n)
	for i := range params {
		params[i] = &testgrpc.ResponseParameters{}
	}
	s, err := g.c.StreamingOutputCall(clientContext(ctx), &testgrpc.StreamingOutputCallRequest{ResponseParameters: params, Payload: payload("out")})
	var r result
	if err != nil {
		r.grpcStatus(err)
		return r
	}
	for {
		m, err := s.Recv()
		if err != nil {
			if !errors.Is(err, io.EOF) {
				r.grpcStatus(err)
			}
			break
		}
		r.payloads = append(r.payloads, string(m.GetPayload().GetBody()))
	}
	if h, herr := s.Header(); herr == nil {
		r.header = fromMD(h)
	}
	r.trailer = fromMD(s.Trailer())
	return r
}

func (g grpcCaller) bidi(ctx context.Context, payloads ...string) result {
	s, err := g.c.FullDuplexCall(clientContext(ctx))
	var r result
	if err != nil {
		r.grpcStatus(err)
		return r
	}
	for _, p := range payloads {
		if s.Send(&testgrpc.StreamingOutputCallRequest{Payload: payload(p)}) != nil {
			break
		}
	}
	_ = s.CloseSend()
	for {
		m, err := s.Recv()
		if err != nil {
			if !errors.Is(err, io.EOF) {
				r.grpcStatus(err)
			}
			break
		}
		r.payloads = append(r.payloads, string(m.GetPayload().GetBody()))
	}
	if h, herr := s.Header(); herr == nil {
		r.header = fromMD(h)
	}
	r.trailer = fromMD(s.Trailer())
	return r
}

// connectCaller calls with a connect-go client.
type connectCaller struct {
	hc   *http.Client
	base string
	opts []connect.ClientOption
}

func setClientHeaders(h http.Header) {
	h.Set("x-client", "c")
	h.Set("x-client-bin", connect.EncodeBinaryHeader([]byte{0, 0xff}))
}

// decoded returns h with binary values decoded.
func decoded(h http.Header) http.Header {
	out := http.Header{}
	for k, vs := range h {
		for _, v := range vs {
			if strings.HasSuffix(strings.ToLower(k), "-bin") {
				if b, err := connect.DecodeBinaryHeader(v); err == nil {
					v = string(b)
				}
			}
			out.Add(k, v)
		}
	}
	return out
}

// connectStatus fills r's status from a connect-go error.
func (r *result) connectStatus(err error) {
	r.err = err
	if err == nil {
		return
	}
	r.code = connect.CodeOf(err)
	var ce *connect.Error
	if errors.As(err, &ce) {
		r.message = ce.Message()
		r.trailer = decoded(ce.Meta())
		for _, d := range ce.Details() {
			if v, verr := d.Value(); verr == nil {
				if p, ok := v.(*testgrpc.Payload); ok {
					r.details = append(r.details, string(p.GetBody()))
				}
			}
		}
	}
}

func (c connectCaller) url(method string) string {
	return c.base + "/grpc.testing.TestService/" + method
}

func (c connectCaller) unary(ctx context.Context, req *testgrpc.SimpleRequest) result {
	cl := connect.NewClient[testgrpc.SimpleRequest, testgrpc.SimpleResponse](c.hc, c.url("UnaryCall"), c.opts...)
	cr := connect.NewRequest(req)
	setClientHeaders(cr.Header())
	res, err := cl.CallUnary(ctx, cr)
	var r result
	r.connectStatus(err)
	if err == nil {
		r.payloads = []string{string(res.Msg.GetPayload().GetBody())}
		r.header, r.trailer = decoded(res.Header()), decoded(res.Trailer())
	}
	return r
}

func (c connectCaller) clientStream(ctx context.Context, n int) result {
	cl := connect.NewClient[testgrpc.StreamingInputCallRequest, testgrpc.StreamingInputCallResponse](c.hc, c.url("StreamingInputCall"), c.opts...)
	s := cl.CallClientStream(ctx)
	setClientHeaders(s.RequestHeader())
	for range n {
		if s.Send(&testgrpc.StreamingInputCallRequest{Payload: payload("ab")}) != nil {
			break
		}
	}
	res, err := s.CloseAndReceive()
	var r result
	r.connectStatus(err)
	if err == nil {
		r.payloads = []string{strconv.Itoa(int(res.Msg.GetAggregatedPayloadSize()))}
		r.header, r.trailer = decoded(res.Header()), decoded(res.Trailer())
	}
	return r
}

func (c connectCaller) serverStream(ctx context.Context, n int) result {
	cl := connect.NewClient[testgrpc.StreamingOutputCallRequest, testgrpc.StreamingOutputCallResponse](c.hc, c.url("StreamingOutputCall"), c.opts...)
	params := make([]*testgrpc.ResponseParameters, n)
	for i := range params {
		params[i] = &testgrpc.ResponseParameters{}
	}
	cr := connect.NewRequest(&testgrpc.StreamingOutputCallRequest{ResponseParameters: params, Payload: payload("out")})
	setClientHeaders(cr.Header())
	s, err := cl.CallServerStream(ctx, cr)
	var r result
	if err != nil {
		r.connectStatus(err)
		return r
	}
	defer func() { _ = s.Close() }()
	for s.Receive() {
		r.payloads = append(r.payloads, string(s.Msg().GetPayload().GetBody()))
	}
	r.connectStatus(s.Err())
	if s.Err() == nil {
		r.header, r.trailer = decoded(s.ResponseHeader()), decoded(s.ResponseTrailer())
	}
	return r
}

func (c connectCaller) bidi(ctx context.Context, payloads ...string) result {
	cl := connect.NewClient[testgrpc.StreamingOutputCallRequest, testgrpc.StreamingOutputCallResponse](c.hc, c.url("FullDuplexCall"), c.opts...)
	s := cl.CallBidiStream(ctx)
	setClientHeaders(s.RequestHeader())
	for _, p := range payloads {
		if s.Send(&testgrpc.StreamingOutputCallRequest{Payload: payload(p)}) != nil {
			break
		}
	}
	_ = s.CloseRequest()
	var r result
	for {
		m, err := s.Receive()
		if err != nil {
			if !errors.Is(err, io.EOF) {
				r.connectStatus(err)
			}
			break
		}
		r.payloads = append(r.payloads, string(m.GetPayload().GetBody()))
	}
	_ = s.CloseResponse()
	if r.err == nil {
		r.header, r.trailer = decoded(s.ResponseHeader()), decoded(s.ResponseTrailer())
	}
	return r
}

// checkMetadata checks the Upstream's header and trailer reached the
// client and the client's metadata reached the Upstream, binary values
// intact, on the method called.
func checkMetadata(t *testing.T, r result, calls []seen, method string) {
	t.Helper()
	if r.header.Get("x-upstream-header") != "h" || r.header.Get("x-upstream-bin") != "\x00\x01\xfe" || r.trailer.Get("x-upstream-trailer") != "t" {
		t.Errorf("header %v trailer %v, want the Upstream's", r.header, r.trailer)
	}
	if len(calls) != 1 {
		t.Fatalf("the Upstream saw %d calls, want 1", len(calls))
	}
	c := calls[0]
	if c.method != "/grpc.testing.TestService/"+method || len(c.md["x-client"]) != 1 || c.md["x-client"][0] != "c" ||
		len(c.md["x-client-bin"]) != 1 || c.md["x-client-bin"][0] != "\x00\xff" {
		t.Errorf("the Upstream saw %s with %v", c.method, c.md)
	}
}

// TestStreamTypes: every protocol and HTTP version reaches the Upstream
// through the generic handlers and one grpc-go client stream per call,
// payloads, metadata, binary values and trailers intact, the gRPC
// protocol over HTTP/1.1 included. On HTTP/1.x an enveloped call is
// half-duplex: a client stream of two messages fails with UNIMPLEMENTED,
// and connect-go clients refuse a bidirectional stream before sending.
func TestStreamTypes(t *testing.T) {
	e := newEnv(t, time.Minute)
	for _, tc := range []struct {
		name string
		c    caller
		// halfDuplex marks HTTP/1.x.
		halfDuplex bool
	}{
		{name: "gRPC, HTTP/2 with prior knowledge", c: e.grpcGo(t, false)},
		{name: "gRPC, HTTP/2 over TLS", c: e.grpcGo(t, true)},
		{name: "gRPC-Web, HTTP/2 with prior knowledge", c: e.connectGo(h2c, connect.WithGRPCWeb())},
		{name: "gRPC-Web, HTTP/2 over TLS", c: e.connectGo(overTLS, connect.WithGRPCWeb())},
		{name: "gRPC-Web, HTTP/1.1", c: e.connectGo(http1, connect.WithGRPCWeb()), halfDuplex: true},
		{name: "Connect, HTTP/2 with prior knowledge", c: e.connectGo(h2c)},
		{name: "Connect, HTTP/1.1", c: e.connectGo(http1), halfDuplex: true},
		{name: "gRPC, HTTP/1.1", c: e.connectGo(http1, connect.WithGRPC()), halfDuplex: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			e.up.take()
			r := tc.c.unary(t.Context(), &testgrpc.SimpleRequest{Payload: payload("hi")})
			if r.err != nil || len(r.payloads) != 1 || r.payloads[0] != "hi" {
				t.Fatalf("unary = %v %v", r.payloads, r.err)
			}
			checkMetadata(t, r, e.up.take(), "UnaryCall")

			r = tc.c.serverStream(t.Context(), 3)
			if r.err != nil || len(r.payloads) != 3 {
				t.Fatalf("server stream = %v %v", r.payloads, r.err)
			}
			checkMetadata(t, r, e.up.take(), "StreamingOutputCall")

			r = tc.c.clientStream(t.Context(), 2)
			switch {
			case tc.halfDuplex:
				if r.code != connect.CodeUnimplemented {
					t.Errorf("a client stream of two messages on HTTP/1.1 = %v %v, want UNIMPLEMENTED", r.payloads, r.err)
				}
			case r.err != nil || len(r.payloads) != 1 || r.payloads[0] != "4":
				t.Errorf("client stream = %v %v", r.payloads, r.err)
			default:
				checkMetadata(t, r, e.up.take(), "StreamingInputCall")
			}
			e.up.take()

			r = tc.c.bidi(t.Context(), "m0", "m1")
			if tc.halfDuplex {
				if r.code != connect.CodeUnimplemented || !strings.Contains(r.message, "require at least HTTP/2") || len(e.up.take()) != 0 {
					t.Errorf("a bidirectional stream on HTTP/1.1 = %v %v, want the client's refusal", r.payloads, r.err)
				}
				return
			}
			if r.err != nil || strings.Join(r.payloads, ",") != "m0,m1" {
				t.Fatalf("bidirectional = %v %v", r.payloads, r.err)
			}
			checkMetadata(t, r, e.up.take(), "FullDuplexCall")
		})
	}
}

// TestErrorMapping: the Upstream's status reaches every client with its
// code, message, detail and trailer. Over net/http, connect-go sends a
// gRPC error before any message as a header and HTTP trailers, never one
// HEADERS frame, so grpc-status is a trailer; a gRPC-Web error without
// response headers is trailers-only, grpc-status a header.
func TestErrorMapping(t *testing.T) {
	e := newEnv(t, time.Minute)
	fail := &testgrpc.SimpleRequest{ResponseStatus: &testgrpc.EchoStatus{Code: int32(codes.FailedPrecondition), Message: "nope"}}
	for _, tc := range []struct {
		name string
		c    caller
	}{
		{name: "gRPC", c: e.grpcGo(t, false)},
		{name: "gRPC-Web, HTTP/2", c: e.connectGo(h2c, connect.WithGRPCWeb())},
		{name: "gRPC-Web, HTTP/1.1", c: e.connectGo(http1, connect.WithGRPCWeb())},
		{name: "Connect, HTTP/2", c: e.connectGo(h2c)},
		{name: "Connect, HTTP/1.1", c: e.connectGo(http1)},
	} {
		t.Run(tc.name, func(t *testing.T) {
			r := tc.c.unary(t.Context(), fail)
			if r.code != connect.CodeFailedPrecondition || r.message != "nope" || len(r.details) != 1 || r.details[0] != "detail" || r.trailer.Get("x-upstream-trailer") != "t" {
				t.Errorf("the failed call = code %v message %q details %v trailer %v (%v)", r.code, r.message, r.details, r.trailer, r.err)
			}
		})
	}

	msg, err := proto.Marshal(fail)
	if err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		name, contentType string
		client            *http.Client
		// inHeader: grpc-status arrives as a header, not a trailer.
		inHeader bool
	}{
		{name: "gRPC: grpc-status is an HTTP trailer", contentType: "application/grpc", client: priorKnowledge()},
		{name: "gRPC-Web: trailers-only", contentType: "application/grpc-web+proto", client: &http.Client{Transport: &http.Transport{}}, inHeader: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			req, err := http.NewRequestWithContext(t.Context(), http.MethodPost, e.h2c.URL+"/grpc.testing.TestService/UnaryCall", bytes.NewReader(envelope(msg)))
			if err != nil {
				t.Fatal(err)
			}
			req.Header.Set("Content-Type", tc.contentType)
			req.Header.Set("Te", "trailers")
			resp, err := tc.client.Do(req)
			if err != nil {
				t.Fatal(err)
			}
			body, _ := io.ReadAll(resp.Body)
			_ = resp.Body.Close()
			where := resp.Trailer
			if tc.inHeader {
				where = resp.Header
			}
			if where.Get("Grpc-Status") != "9" || where.Get("X-Upstream-Trailer") != "t" || len(body) != 0 {
				t.Errorf("header %v, trailer %v, %d body bytes", resp.Header, resp.Trailer, len(body))
			}
		})
	}
}

// envelope frames msg as one uncompressed gRPC message.
func envelope(msg []byte) []byte {
	b := make([]byte, 5, 5+len(msg))
	binary.BigEndian.PutUint32(b[1:], uint32(len(msg))) //nolint:gosec // G115: test messages are small.
	return append(b, msg...)
}

// priorKnowledge is an HTTP/2 client that needs no TLS.
func priorKnowledge() *http.Client {
	var protos http.Protocols
	protos.SetUnencryptedHTTP2(true)
	return &http.Client{Transport: &http.Transport{Protocols: &protos}}
}

// TestDeadlines: the client's deadline, from grpc-timeout or
// connect-timeout-ms, reaches the Upstream clamped by the Route timeout,
// and the Route timeout applies to a call without one.
func TestDeadlines(t *testing.T) {
	const route = 20 * time.Second
	e := newEnv(t, route)
	for _, tc := range []struct {
		name   string
		c      caller
		client time.Duration
		bound  time.Duration
	}{
		{name: "gRPC, a shorter client deadline", c: e.grpcGo(t, false), client: 10 * time.Second, bound: 10 * time.Second},
		{name: "gRPC, a longer client deadline", c: e.grpcGo(t, false), client: time.Hour, bound: route},
		{name: "gRPC, no client deadline", c: e.grpcGo(t, false), bound: route},
		{name: "gRPC-Web over HTTP/1.1, a shorter client deadline", c: e.connectGo(http1, connect.WithGRPCWeb()), client: 10 * time.Second, bound: 10 * time.Second},
		{name: "Connect unary, a shorter client deadline", c: e.connectGo(h2c), client: 10 * time.Second, bound: 10 * time.Second},
		{name: "Connect unary, a longer client deadline", c: e.connectGo(http1), client: time.Hour, bound: route},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx := t.Context()
			if tc.client > 0 {
				var cancel context.CancelFunc
				ctx, cancel = context.WithTimeout(ctx, tc.client)
				defer cancel()
			}
			e.up.take()
			if r := tc.c.unary(ctx, &testgrpc.SimpleRequest{Payload: payload("d")}); r.err != nil {
				t.Fatal(r.err)
			}
			calls := e.up.take()
			if len(calls) != 1 || calls[0].deadline <= 0 || calls[0].deadline > tc.bound {
				t.Errorf("the Upstream saw %+v, want a deadline within %v", calls, tc.bound)
			}
		})
	}
}

// TestCancellation: a client resetting a bidirectional call cancels the
// Upstream's stream through the proxy at once. grpc-go resets the stream
// when its context is canceled; a connect-go client resets it when it
// closes the response.
func TestCancellation(t *testing.T) {
	e := newEnv(t, time.Minute)
	t.Run("gRPC", func(t *testing.T) {
		ctx, cancel := context.WithCancel(t.Context())
		s, err := testgrpc.NewTestServiceClient(dial(t, strings.TrimPrefix(e.h2c.URL, "http://"), insecure.NewCredentials())).FullDuplexCall(ctx)
		if err != nil {
			t.Fatal(err)
		}
		if err := s.Send(&testgrpc.StreamingOutputCallRequest{Payload: payload("hold")}); err != nil {
			t.Fatal(err)
		}
		if _, err := s.Recv(); err != nil {
			t.Fatal(err)
		}
		cancel()
		if err := <-e.up.canceled; !errors.Is(err, context.Canceled) {
			t.Errorf("the Upstream's stream ended with %v, want context.Canceled", err)
		}
	})
	for _, tc := range []struct {
		name string
		opts []connect.ClientOption
	}{{name: "gRPC-Web", opts: []connect.ClientOption{connect.WithGRPCWeb()}}, {name: "Connect"}} {
		t.Run(tc.name, func(t *testing.T) {
			ctx, cancel := context.WithCancel(t.Context())
			cl := connect.NewClient[testgrpc.StreamingOutputCallRequest, testgrpc.StreamingOutputCallResponse](priorKnowledge(), e.h2c.URL+"/grpc.testing.TestService/FullDuplexCall", tc.opts...)
			s := cl.CallBidiStream(ctx)
			if err := s.Send(&testgrpc.StreamingOutputCallRequest{Payload: payload("hold")}); err != nil {
				t.Fatal(err)
			}
			if _, err := s.Receive(); err != nil {
				t.Fatal(err)
			}
			cancel()
			_ = s.CloseResponse()
			if err := <-e.up.canceled; !errors.Is(err, context.Canceled) {
				t.Errorf("the Upstream's stream ended with %v, want context.Canceled", err)
			}
		})
	}
}

// TestBidiHandlerRefusesHTTP1: connect-go serves a bidirectional handler
// only over HTTP/2; on HTTP/1.1 it answers 505 and closes the connection,
// so the front handler picks the half-duplex handler there.
func TestBidiHandlerRefusesHTTP1(t *testing.T) {
	h := connect.NewBidiStreamHandler("/x.Y/Z", func(context.Context, *connect.BidiStream[frame, frame]) error { return nil }, connect.WithCodec(passCodec{}))
	srv := httptest.NewServer(h)
	defer srv.Close()
	req, err := http.NewRequestWithContext(t.Context(), http.MethodPost, srv.URL+"/x.Y/Z", bytes.NewReader(envelope(nil)))
	if err != nil {
		t.Fatal(err)
	}
	req.Header.Set("Content-Type", "application/grpc-web+proto")
	resp, err := srv.Client().Do(req)
	if err != nil {
		t.Fatal(err)
	}
	_ = resp.Body.Close()
	if resp.StatusCode != http.StatusHTTPVersionNotSupported || !resp.Close {
		t.Errorf("HTTP/1.1 to a bidirectional handler = %d, close %v; want 505 and a closed connection", resp.StatusCode, resp.Close)
	}
}

// TestUnmatchedProcedure: a procedure no Route matches, and a JSON call
// without descriptors, get UNIMPLEMENTED in every protocol from connect-go's
// ErrorWriter, and no handler reads a byte of the request body; a Connect
// unary one answers HTTP 501.
func TestUnmatchedProcedure(t *testing.T) {
	e := newEnv(t, time.Minute)
	big := &testgrpc.SimpleRequest{Payload: payload(strings.Repeat("x", 1<<20))}
	unknown := func(c connectCaller) connectCaller {
		c.base += "/grpc.testing.Unknown"
		return c
	}
	e.proxy.read.Store(0)
	t.Run("gRPC", func(t *testing.T) {
		conn := dial(t, strings.TrimPrefix(e.h2c.URL, "http://"), insecure.NewCredentials())
		err := conn.Invoke(t.Context(), "/grpc.testing.Unknown/Call", big, &testgrpc.SimpleResponse{})
		if status.Code(err) != codes.Unimplemented {
			t.Errorf("an unmatched gRPC call = %v, want UNIMPLEMENTED", err)
		}
	})
	for _, tc := range []struct {
		name string
		c    connectCaller
	}{
		{name: "gRPC-Web, HTTP/1.1", c: unknown(e.connectGo(http1, connect.WithGRPCWeb()).(connectCaller))},
		{name: "Connect unary, HTTP/1.1", c: unknown(e.connectGo(http1).(connectCaller))},
		{name: "Connect, HTTP/2", c: unknown(e.connectGo(h2c).(connectCaller))},
		{name: "Connect unary JSON to a routed method", c: e.connectGo(http1, connect.WithProtoJSON()).(connectCaller)},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if r := tc.c.unary(t.Context(), big); r.code != connect.CodeUnimplemented {
				t.Errorf("unary = %v, want UNIMPLEMENTED", r.err)
			}
		})
	}
	t.Run("Connect streaming, HTTP/2", func(t *testing.T) {
		if r := unknown(e.connectGo(h2c).(connectCaller)).bidi(t.Context(), strings.Repeat("x", 1<<20)); r.code != connect.CodeUnimplemented {
			t.Errorf("bidirectional = %v, want UNIMPLEMENTED", r.err)
		}
	})
	if n := e.proxy.read.Load(); n != 0 {
		t.Errorf("the handlers read %d request body bytes, want 0", n)
	}
	msg, err := proto.Marshal(big)
	if err != nil {
		t.Fatal(err)
	}
	req, err := http.NewRequestWithContext(t.Context(), http.MethodPost, e.h2c.URL+"/grpc.testing.Unknown/Call", bytes.NewReader(msg))
	if err != nil {
		t.Fatal(err)
	}
	req.Header.Set("Content-Type", "application/proto")
	resp, err := (&http.Client{Transport: &http.Transport{}}).Do(req)
	if err != nil {
		t.Fatal(err)
	}
	_ = resp.Body.Close()
	if resp.StatusCode != http.StatusNotImplemented {
		t.Errorf("a Connect unary call to an unmatched procedure = HTTP %d, want 501", resp.StatusCode)
	}
}

// TestConnectGET: a Connect GET reaches the Upstream through the unary
// handler when the procedure is marked free of side effects.
func TestConnectGET(t *testing.T) {
	e := newEnv(t, time.Minute)
	c := e.connectGo(http1, connect.WithHTTPGet(), connect.WithIdempotency(connect.IdempotencyNoSideEffects))
	r := c.unary(t.Context(), &testgrpc.SimpleRequest{Payload: payload("get")})
	if gets := e.proxy.gets.Load(); r.err != nil || len(r.payloads) != 1 || r.payloads[0] != "get" || gets != 1 {
		t.Errorf("GET = %v %v after %d GET requests", r.payloads, r.err, gets)
	}
	checkMetadata(t, r, e.up.take(), "UnaryCall")
}

// BenchmarkUnaryDirect is a grpc-go unary call to the Upstream.
func BenchmarkUnaryDirect(b *testing.B) {
	e := newEnv(b, time.Minute)
	c := testgrpc.NewTestServiceClient(dial(b, e.upAddr, insecure.NewCredentials()))
	benchUnary(b, c)
}

// BenchmarkUnaryProxied is the same call through the proxy over HTTP/2
// with prior knowledge.
func BenchmarkUnaryProxied(b *testing.B) {
	e := newEnv(b, time.Minute)
	c := testgrpc.NewTestServiceClient(dial(b, strings.TrimPrefix(e.h2c.URL, "http://"), insecure.NewCredentials()))
	benchUnary(b, c)
}

// benchUnary calls UnaryCall with a 1 KiB payload b.N times.
func benchUnary(b *testing.B, c testgrpc.TestServiceClient) {
	b.Helper()
	req := &testgrpc.SimpleRequest{Payload: payload(strings.Repeat("x", 1024))}
	b.ReportAllocs()
	for b.Loop() {
		if _, err := c.UnaryCall(b.Context(), req); err != nil {
			b.Fatal(fmt.Errorf("UnaryCall: %w", err))
		}
	}
}
