// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

// Package grpc is the gRPC half of the gRPC and GraphQL study (R-1,
// docs/roadmap/01-roadmap-and-milestones.md "M2 scope"). It measures the
// pass-through design of docs/engineering/01-tech-stack-and-libraries.md
// "gRPC proxying" on connect-go and grpc-go as tests, and
// docs/architecture/07-multi-protocol.md "gRPC" states what they found. A
// proxy built as that design states, generic connect handlers sharing a
// pass-through codec in front of one grpc-go client stream per call,
// stands between clients of every protocol and HTTP version and a grpc-go
// Upstream serving grpc-go's interop TestService.
package grpc

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"connectrpc.com/connect"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	testgrpc "google.golang.org/grpc/interop/grpc_testing"
	"google.golang.org/grpc/mem"
	"google.golang.org/grpc/metadata"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/proto"
)

// frame is one message's bytes, passed through undecoded.
type frame struct{ b []byte }

// passCodec is the connect handlers' pass-through codec. Named "proto", it
// makes connect-go accept application/grpc, application/grpc-web,
// application/connect+proto and application/proto, and it never decodes a
// message. It still marshals Protobuf messages: connect-go encodes the
// google.rpc.Status of grpc-status-details-bin with the handler's "proto"
// codec, and a codec of frames alone turns every error with details into
// INTERNAL.
type passCodec struct{}

func (passCodec) Name() string { return "proto" }

func (passCodec) Marshal(v any) ([]byte, error) {
	switch m := v.(type) {
	case *frame:
		return m.b, nil
	case proto.Message:
		return proto.Marshal(m)
	}
	return nil, fmt.Errorf("pass-through codec: %T", v)
}

func (passCodec) Unmarshal(b []byte, v any) error {
	switch m := v.(type) {
	case *frame:
		m.b = bytes.Clone(b)
		return nil
	case proto.Message:
		return proto.Unmarshal(b, m)
	}
	return fmt.Errorf("pass-through codec: %T", v)
}

// passCodecV2 is the pass-through codec of grpc-go's client stream.
type passCodecV2 struct{}

func (passCodecV2) Name() string { return "proto" }

func (passCodecV2) Marshal(v any) (mem.BufferSlice, error) {
	f, ok := v.(*frame)
	if !ok {
		return nil, fmt.Errorf("pass-through codec: %T", v)
	}
	return mem.BufferSlice{mem.SliceBuffer(f.b)}, nil
}

func (passCodecV2) Unmarshal(data mem.BufferSlice, v any) error {
	f, ok := v.(*frame)
	if !ok {
		return fmt.Errorf("pass-through codec: %T", v)
	}
	f.b = data.Materialize()
	return nil
}

// procedureKey carries the request's procedure, its URL path, to the
// generic handlers, whose own procedure names no method.
type procedureKey struct{}

// bodyKey carries the request body, which the bidirectional handler closes
// to end its client-to-Upstream pump when the Upstream finishes first.
type bodyKey struct{}

// procedure returns the procedure the front handler put in ctx.
func procedure(ctx context.Context) string {
	s, _ := ctx.Value(procedureKey{}).(string)
	return s
}

// proxy is the design under study. Its front handler answers an unmatched
// procedure, and a JSON call, which needs descriptors, with connect-go's
// ErrorWriter without reading the body; it sends Connect unary calls to
// the unary handler, and enveloped calls to the bidirectional handler on
// HTTP/2 or to the server-streaming handler, half-duplex, on HTTP/1.x.
type proxy struct {
	up       *grpc.ClientConn
	services []string
	timeout  time.Duration
	unary    http.Handler
	bidi     http.Handler
	half     http.Handler
	errs     *connect.ErrorWriter
	// read counts the request body bytes read; gets the GET requests.
	read, gets atomic.Int64
}

// newProxy returns the proxy of the services, "/pkg.Service/" prefixes,
// to up, clamping each call's deadline by timeout, the Route timeout.
func newProxy(up *grpc.ClientConn, timeout time.Duration, services ...string) *proxy {
	p := &proxy{up: up, services: services, timeout: timeout, errs: connect.NewErrorWriter()}
	codec := connect.WithCodec(passCodec{})
	p.unary = connect.NewUnaryHandler("/ruralz.study.Proxy/Unary", p.callUnary, codec,
		connect.WithIdempotency(connect.IdempotencyNoSideEffects))
	p.bidi = connect.NewBidiStreamHandler("/ruralz.study.Proxy/Bidi", p.callBidi, codec)
	p.half = connect.NewServerStreamHandler("/ruralz.study.Proxy/HalfDuplex", p.callHalf, codec)
	return p
}

// ServeHTTP is the front handler.
func (p *proxy) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	if r.Method == http.MethodGet {
		p.gets.Add(1)
	}
	body := &countingBody{ReadCloser: r.Body, n: &p.read}
	r.Body = body
	ct := r.Header.Get("Content-Type")
	switch {
	case !p.routed(r.URL.Path):
		_ = p.errs.Write(w, r, connect.NewError(connect.CodeUnimplemented, fmt.Errorf("no Route matches %s", r.URL.Path)))
		return
	case isJSON(ct) || r.URL.Query().Get("encoding") == "json":
		_ = p.errs.Write(w, r, connect.NewError(connect.CodeUnimplemented, errors.New("a JSON call needs descriptors")))
		return
	}
	ctx := context.WithValue(r.Context(), procedureKey{}, r.URL.Path)
	ctx = context.WithValue(ctx, bodyKey{}, body)
	r = r.WithContext(ctx)
	switch {
	case r.Method == http.MethodGet || strings.HasPrefix(ct, "application/proto"):
		p.unary.ServeHTTP(w, r)
	case r.ProtoMajor >= 2:
		p.bidi.ServeHTTP(w, r)
	default:
		p.half.ServeHTTP(w, r)
	}
}

// routed reports whether a routed service prefix matches path.
func (p *proxy) routed(path string) bool {
	for _, s := range p.services {
		if strings.HasPrefix(path, s) && len(path) > len(s) {
			return true
		}
	}
	return false
}

// isJSON reports a JSON content type of any protocol.
func isJSON(contentType string) bool {
	base, _, _ := strings.Cut(contentType, ";")
	base = strings.ToLower(strings.TrimSpace(base))
	return base == "application/json" || strings.HasSuffix(base, "+json")
}

// callUnary forwards a Connect unary call as one grpc-go call.
func (p *proxy) callUnary(ctx context.Context, req *connect.Request[frame]) (*connect.Response[frame], error) {
	md, err := toMetadata(req.Header())
	if err != nil {
		return nil, err
	}
	ctx, cancel := context.WithTimeout(metadata.NewOutgoingContext(ctx, md), p.timeout)
	defer cancel()
	var out frame
	var header, trailer metadata.MD
	err = p.up.Invoke(ctx, procedure(ctx), req.Msg, &out, grpc.ForceCodecV2(passCodecV2{}), grpc.Header(&header), grpc.Trailer(&trailer))
	if err != nil {
		return nil, toConnectError(err, header, trailer)
	}
	res := connect.NewResponse(&out)
	copyMetadata(res.Header(), header)
	copyMetadata(res.Trailer(), trailer)
	return res, nil
}

// callBidi forwards an enveloped call on HTTP/2 as one bidirectional
// grpc-go client stream, whatever the method's type.
func (p *proxy) callBidi(ctx context.Context, s *connect.BidiStream[frame, frame]) error {
	md, err := toMetadata(s.RequestHeader())
	if err != nil {
		return err
	}
	ctx, cancel := context.WithTimeout(metadata.NewOutgoingContext(ctx, md), p.timeout)
	defer cancel()
	up, err := p.up.NewStream(ctx, &grpc.StreamDesc{ClientStreams: true, ServerStreams: true}, procedure(ctx), grpc.ForceCodecV2(passCodecV2{}))
	if err != nil {
		return toConnectError(err)
	}
	pumped := make(chan struct{})
	go func() {
		defer close(pumped)
		for {
			f, err := s.Receive()
			if err != nil {
				if errors.Is(err, io.EOF) {
					_ = up.CloseSend()
				} else {
					cancel()
				}
				return
			}
			if err := up.SendMsg(f); err != nil {
				return
			}
		}
	}()
	err = relay(up, s.ResponseHeader(), s.ResponseTrailer(), s.Send)
	if body, ok := ctx.Value(bodyKey{}).(io.Closer); ok {
		_ = body.Close()
	}
	<-pumped
	return err
}

// callHalf forwards an enveloped call on HTTP/1.x: its one request
// message, then the Upstream's responses.
func (p *proxy) callHalf(ctx context.Context, req *connect.Request[frame], s *connect.ServerStream[frame]) error {
	md, err := toMetadata(req.Header())
	if err != nil {
		return err
	}
	ctx, cancel := context.WithTimeout(metadata.NewOutgoingContext(ctx, md), p.timeout)
	defer cancel()
	up, err := p.up.NewStream(ctx, &grpc.StreamDesc{ClientStreams: true, ServerStreams: true}, procedure(ctx), grpc.ForceCodecV2(passCodecV2{}))
	if err != nil {
		return toConnectError(err)
	}
	if err := up.SendMsg(req.Msg); err != nil && !errors.Is(err, io.EOF) {
		return toConnectError(err)
	}
	if err := up.CloseSend(); err != nil {
		return toConnectError(err)
	}
	return relay(up, s.ResponseHeader(), s.ResponseTrailer(), s.Send)
}

// relay copies the Upstream's response header, messages and trailer to the
// client, and returns the Upstream's status as a connect error.
func relay(up grpc.ClientStream, header, trailer http.Header, send func(*frame) error) error {
	if md, err := up.Header(); err == nil {
		copyMetadata(header, md)
	}
	for {
		var f frame
		if err := up.RecvMsg(&f); err != nil {
			if errors.Is(err, io.EOF) {
				copyMetadata(trailer, up.Trailer())
				return nil
			}
			return toConnectError(err, up.Trailer())
		}
		if err := send(&f); err != nil {
			return err
		}
	}
}

// reserved reports a header the protocols carry themselves, never
// metadata.
func reserved(k string) bool {
	switch k {
	case "content-type", "content-length", "te", "user-agent", "host", "connection", "keep-alive",
		"transfer-encoding", "upgrade", "proxy-connection", "accept-encoding", "content-encoding",
		"grpc-timeout", "grpc-encoding", "grpc-accept-encoding", "grpc-status", "grpc-message",
		"grpc-status-details-bin", "x-grpc-web", "x-user-agent":
		return true
	}
	return strings.HasPrefix(k, "connect-")
}

// toMetadata turns request headers into outgoing metadata, binary ones
// decoded.
func toMetadata(h http.Header) (metadata.MD, error) {
	md := metadata.MD{}
	for k, vs := range h {
		k = strings.ToLower(k)
		if reserved(k) {
			continue
		}
		for _, v := range vs {
			if strings.HasSuffix(k, "-bin") {
				b, err := connect.DecodeBinaryHeader(v)
				if err != nil {
					return nil, connect.NewError(connect.CodeInvalidArgument, fmt.Errorf("%s: %w", k, err))
				}
				v = string(b)
			}
			md.Append(k, v)
		}
	}
	return md, nil
}

// copyMetadata adds metadata to h, binary values encoded.
func copyMetadata(h http.Header, md metadata.MD) {
	for k, vs := range md {
		if reserved(k) {
			continue
		}
		for _, v := range vs {
			if strings.HasSuffix(k, "-bin") {
				v = connect.EncodeBinaryHeader([]byte(v))
			}
			h.Add(k, v)
		}
	}
}

// toConnectError returns the Upstream's status as a connect error: its
// code, message, details and metadata. An error without a status is a leg
// failure, UNAVAILABLE.
func toConnectError(err error, md ...metadata.MD) error {
	st, ok := status.FromError(err)
	if !ok {
		return connect.NewError(connect.CodeUnavailable, err)
	}
	ce := connect.NewError(connect.Code(st.Code()), errors.New(st.Message()))
	for _, d := range st.Proto().GetDetails() {
		if ed, derr := connect.NewErrorDetail(d); derr == nil {
			ce.AddDetail(ed)
		}
	}
	for _, m := range md {
		copyMetadata(ce.Meta(), m)
	}
	return ce
}

// countingBody counts the bytes read from a request body.
type countingBody struct {
	io.ReadCloser
	n *atomic.Int64
}

func (b *countingBody) Read(p []byte) (int, error) {
	n, err := b.ReadCloser.Read(p)
	b.n.Add(int64(n))
	return n, err
}

// upstream is the grpc-go Upstream: grpc-go's interop TestService, which
// echoes payloads, sends a header and a trailer on every call, fails with
// a status and a detail on request, holds a full-duplex call on a "hold"
// payload until it is canceled, and records what each call saw.
type upstream struct {
	testgrpc.UnimplementedTestServiceServer
	mu    sync.Mutex
	calls []seen
	// canceled receives how a held call's context ended.
	canceled chan error
}

// seen is what the Upstream saw of one call at its arrival.
type seen struct {
	method   string
	md       metadata.MD
	deadline time.Duration
}

// record notes the call of ctx.
func (u *upstream) record(ctx context.Context) {
	s := seen{}
	s.method, _ = grpc.Method(ctx)
	s.md, _ = metadata.FromIncomingContext(ctx)
	if dl, ok := ctx.Deadline(); ok {
		s.deadline = time.Until(dl)
	}
	u.mu.Lock()
	defer u.mu.Unlock()
	u.calls = append(u.calls, s)
}

// take returns the calls recorded since the last take.
func (u *upstream) take() []seen {
	u.mu.Lock()
	defer u.mu.Unlock()
	c := u.calls
	u.calls = nil
	return c
}

// headerMD and trailerMD are the metadata every call answers with.
func headerMD() metadata.MD {
	return metadata.Pairs("x-upstream-header", "h", "x-upstream-bin", "\x00\x01\xfe")
}

func trailerMD() metadata.MD { return metadata.Pairs("x-upstream-trailer", "t") }

// failure is the status an EchoStatus asks for, with one detail.
func failure(st *testgrpc.EchoStatus) error {
	s, err := status.New(codes.Code(st.GetCode()), st.GetMessage()).WithDetails(&testgrpc.Payload{Body: []byte("detail")}) //nolint:gosec // G115: the tests ask for codes 0 to 16.
	if err != nil {
		return err
	}
	return s.Err()
}

func (u *upstream) EmptyCall(ctx context.Context, _ *testgrpc.Empty) (*testgrpc.Empty, error) {
	u.record(ctx)
	if err := grpc.SendHeader(ctx, headerMD()); err != nil {
		return nil, err
	}
	return &testgrpc.Empty{}, grpc.SetTrailer(ctx, trailerMD())
}

// UnaryCall echoes the payload; a requested failure answers trailers-only,
// with no header.
func (u *upstream) UnaryCall(ctx context.Context, req *testgrpc.SimpleRequest) (*testgrpc.SimpleResponse, error) {
	u.record(ctx)
	if err := grpc.SetTrailer(ctx, trailerMD()); err != nil {
		return nil, err
	}
	if st := req.GetResponseStatus(); st.GetCode() != 0 {
		return nil, failure(st)
	}
	if err := grpc.SendHeader(ctx, headerMD()); err != nil {
		return nil, err
	}
	return &testgrpc.SimpleResponse{Payload: req.GetPayload()}, nil
}

// StreamingOutputCall sends the payload once per response parameter.
func (u *upstream) StreamingOutputCall(req *testgrpc.StreamingOutputCallRequest, stream testgrpc.TestService_StreamingOutputCallServer) error {
	u.record(stream.Context())
	if err := stream.SendHeader(headerMD()); err != nil {
		return err
	}
	stream.SetTrailer(trailerMD())
	for range req.GetResponseParameters() {
		if err := stream.Send(&testgrpc.StreamingOutputCallResponse{Payload: req.GetPayload()}); err != nil {
			return err
		}
	}
	return nil
}

// StreamingInputCall answers the total payload size once the client
// half-closes.
func (u *upstream) StreamingInputCall(stream testgrpc.TestService_StreamingInputCallServer) error {
	u.record(stream.Context())
	if err := stream.SendHeader(headerMD()); err != nil {
		return err
	}
	stream.SetTrailer(trailerMD())
	var size int32
	for {
		req, err := stream.Recv()
		if errors.Is(err, io.EOF) {
			return stream.SendAndClose(&testgrpc.StreamingInputCallResponse{AggregatedPayloadSize: size})
		}
		if err != nil {
			return err
		}
		size += int32(len(req.GetPayload().GetBody())) //nolint:gosec // G115: test payloads are small.
	}
}

// FullDuplexCall echoes each payload until the client half-closes; after
// echoing "hold" it waits for the call's end and reports it.
func (u *upstream) FullDuplexCall(stream testgrpc.TestService_FullDuplexCallServer) error {
	u.record(stream.Context())
	if err := stream.SendHeader(headerMD()); err != nil {
		return err
	}
	stream.SetTrailer(trailerMD())
	for {
		req, err := stream.Recv()
		if errors.Is(err, io.EOF) {
			return nil
		}
		if err != nil {
			return err
		}
		if err := stream.Send(&testgrpc.StreamingOutputCallResponse{Payload: req.GetPayload()}); err != nil {
			return err
		}
		if string(req.GetPayload().GetBody()) == "hold" {
			<-stream.Context().Done()
			u.canceled <- stream.Context().Err()
			return stream.Context().Err()
		}
	}
}
