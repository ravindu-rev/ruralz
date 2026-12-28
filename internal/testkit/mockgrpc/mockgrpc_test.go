// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package mockgrpc

import (
	"bytes"
	"context"
	"crypto/tls"
	"errors"
	"io"
	"net"
	"net/http"
	"slices"
	"strconv"
	"testing"

	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/credentials"
	"google.golang.org/grpc/credentials/insecure"
	"google.golang.org/grpc/health/grpc_health_v1"
	"google.golang.org/grpc/metadata"
	"google.golang.org/grpc/reflection/grpc_reflection_v1"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/types/known/wrapperspb"

	"github.com/ravindu-rev/ruralz/internal/grpc/descriptor/descriptortest"
	"github.com/ravindu-rev/ruralz/internal/testkit/pki"
)

// start starts a Server for the test.
func start(t *testing.T, c Config) *Server {
	t.Helper()
	s, err := Start(t.Context(), c)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(s.Close)
	return s
}

// dial returns a client of the server at addr, over TLS when conf is not nil.
func dial(t *testing.T, addr string, conf *tls.Config) *grpc.ClientConn {
	t.Helper()
	creds := insecure.NewCredentials()
	if conf != nil {
		creds = credentials.NewTLS(conf)
	}
	cc, err := grpc.NewClient("passthrough:///"+addr, grpc.WithTransportCredentials(creds), grpc.WithNoProxy())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = cc.Close() })
	return cc
}

// exchange sends the messages of one call and returns what came back.
func exchange(ctx context.Context, cc *grpc.ClientConn, procedure string, sent ...[]byte) (got [][]byte, header, trailer metadata.MD, err error) {
	s, err := cc.NewStream(ctx, &grpc.StreamDesc{ClientStreams: true, ServerStreams: true}, procedure, grpc.ForceCodecV2(newCodec()))
	if err != nil {
		return nil, nil, nil, err
	}
	for _, m := range sent {
		if err := s.SendMsg(frame(m)); err != nil {
			break
		}
	}
	_ = s.CloseSend()
	header, _ = s.Header()
	for {
		var m frame
		if err := s.RecvMsg(&m); err != nil {
			return got, header, s.Trailer(), eof(err)
		}
		got = append(got, m)
	}
}

func TestServer(t *testing.T) {
	s := start(t, Config{Handler: Echo})
	s.Handle("/a.B/Reverse", Unary(func(c *Call, m []byte) ([]byte, error) {
		c.SetTrailer(map[string][]string{"x-conn": {strconv.FormatInt(c.Conn, 10)}})
		slices.Reverse(m)
		return m, nil
	}))
	s.Handle("/a.B/Refuse", func(*Call) error {
		return Status(uint32(codes.FailedPrecondition), "not so", wrapperspb.String("why"))
	})
	cc := dial(t, s.Addr(), nil)

	ctx := metadata.AppendToOutgoingContext(t.Context(), "x-a", "1", "x-bin", "\x00\xff")
	got, header, _, err := exchange(ctx, cc, "/a.B/Echo", []byte("one"), []byte("two"))
	if err != nil || len(got) != 2 || string(got[0]) != "one" || string(got[1]) != "two" {
		t.Errorf("Echo answered %q, %v; want both messages", got, err)
	}
	if v := header.Get("x-bin"); header.Get("x-a")[0] != "1" || len(v) != 1 || v[0] != "\x00\xff" {
		t.Errorf("Echo's response headers are %v; want the call's metadata", header)
	}

	got, _, trailer, err := exchange(t.Context(), cc, "/a.B/Reverse", []byte("abc"))
	if err != nil || len(got) != 1 || string(got[0]) != "cba" || trailer.Get("x-conn")[0] != "1" {
		t.Errorf("Reverse answered %q, trailer %v, %v; want cba on connection 1", got, trailer, err)
	}

	_, _, _, err = exchange(t.Context(), cc, "/a.B/Refuse")
	st := status.Convert(err)
	if st.Code() != codes.FailedPrecondition || st.Message() != "not so" || len(st.Details()) != 1 {
		t.Errorf("Refuse ended with %v; want FAILED_PRECONDITION with one detail", err)
	}
	if s.Calls() != 3 {
		t.Errorf("Calls() = %d, want 3", s.Calls())
	}
	if taken, open := s.Connections(); taken != 1 || open != 1 {
		t.Errorf("Connections() = %d, %d; want 1, 1", taken, open)
	}
}

func TestServerWithoutHandler(t *testing.T) {
	s := start(t, Config{})
	if _, _, _, err := exchange(t.Context(), dial(t, s.Addr(), nil), "/a.B/C"); status.Code(err) != codes.Unimplemented {
		t.Errorf("a procedure without a handler ended with %v, want UNIMPLEMENTED", err)
	}
}

func TestServerOverTLS(t *testing.T) {
	ca, err := pki.NewCA(pki.CAOptions{})
	if err != nil {
		t.Fatal(err)
	}
	leaf, err := ca.Server("127.0.0.1")
	if err != nil {
		t.Fatal(err)
	}
	conf, err := leaf.ServerTLS(nil)
	if err != nil {
		t.Fatal(err)
	}
	client, err := pki.ClientTLS(ca, nil)
	if err != nil {
		t.Fatal(err)
	}
	client.ServerName = "127.0.0.1"
	s := start(t, Config{TLS: conf, Handler: Echo})
	got, _, _, err := exchange(t.Context(), dial(t, s.Addr(), client), "/a.B/C", []byte("x"))
	if err != nil || len(got) != 1 || string(got[0]) != "x" {
		t.Errorf("Echo over TLS answered %q, %v; want x", got, err)
	}
}

func TestHealthAndReflection(t *testing.T) {
	s := start(t, Config{Health: true, Descriptors: descriptortest.Compile(t, descriptortest.Text(
		`syntax = "proto3"; package a; message M {} service B { rpc C(M) returns (M); }`))})
	s.SetHealth("a.B", HealthNotServing)
	cc := dial(t, s.Addr(), nil)
	health := grpc_health_v1.NewHealthClient(cc)
	for service, want := range map[string]Health{"": HealthServing, "a.B": HealthNotServing} {
		r, err := health.Check(t.Context(), &grpc_health_v1.HealthCheckRequest{Service: service})
		if err != nil || Health(r.GetStatus()) != want {
			t.Errorf("Check(%q) = %v, %v; want %d", service, r, err, want)
		}
	}

	stream, err := grpc_reflection_v1.NewServerReflectionClient(cc).ServerReflectionInfo(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	if err := stream.Send(&grpc_reflection_v1.ServerReflectionRequest{
		MessageRequest: &grpc_reflection_v1.ServerReflectionRequest_ListServices{},
	}); err != nil {
		t.Fatal(err)
	}
	r, err := stream.Recv()
	if err != nil {
		t.Fatal(err)
	}
	if l := r.GetListServicesResponse().GetService(); len(l) != 1 || l[0].GetName() != "a.B" {
		t.Errorf("the reflection service lists %v, want a.B", l)
	}
}

func TestGoAway(t *testing.T) {
	entered, leave := make(chan struct{}), make(chan struct{})
	s := start(t, Config{Handler: func(c *Call) error {
		close(entered)
		<-leave
		return c.Send([]byte("late"))
	}})
	cc := dial(t, s.Addr(), nil)
	type answer struct {
		got [][]byte
		err error
	}
	done := make(chan answer, 1)
	go func() {
		got, _, _, err := exchange(t.Context(), cc, "/a.B/C")
		done <- answer{got, err}
	}()
	<-entered
	s.GoAway()
	// The listener is closed, so no other call gets through.
	for {
		c, err := (&net.Dialer{}).DialContext(t.Context(), "tcp", s.Addr())
		if err != nil {
			break
		}
		_ = c.Close()
	}
	close(leave)
	if a := <-done; a.err != nil || len(a.got) != 1 || string(a.got[0]) != "late" {
		t.Errorf("the call under way at GoAway got %q, %v; want its answer", a.got, a.err)
	}
}

func TestRaw(t *testing.T) {
	r, err := StartRaw(t.Context(), nil, http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		if req.URL.Path == "/a.B/Abort" {
			panic(http.ErrAbortHandler)
		}
		b, _ := io.ReadAll(req.Body)
		w.Header().Set("Content-Type", "application/grpc")
		w.Header().Set("Trailer", "Grpc-Status")
		_, _ = w.Write(append(b, Frame([]byte("more"))...))
		w.Header().Set("Grpc-Status", "0")
	}))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(r.Close)
	cc := dial(t, r.Addr(), nil)
	got, _, _, err := exchange(t.Context(), cc, "/a.B/C", []byte("x"))
	if err != nil || len(got) != 2 || !bytes.Equal(got[0], []byte("x")) || !bytes.Equal(got[1], []byte("more")) {
		t.Errorf("the handler's frames came as %q, %v; want x and more", got, err)
	}
	if _, _, _, err := exchange(t.Context(), cc, "/a.B/Abort"); err == nil || errors.Is(err, io.EOF) {
		t.Errorf("an aborted handler ended the call with %v, want an error", err)
	}
}
