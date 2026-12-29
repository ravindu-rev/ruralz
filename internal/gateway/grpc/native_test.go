// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package grpc_test

import (
	"context"
	"errors"
	"fmt"
	"io"
	"slices"
	"strconv"
	"testing"
	"time"

	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/credentials"
	"google.golang.org/grpc/credentials/insecure"
	"google.golang.org/grpc/encoding/gzip"
	"google.golang.org/grpc/metadata"
	"google.golang.org/grpc/reflection/grpc_reflection_v1"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/descriptorpb"
	"google.golang.org/protobuf/types/known/durationpb"
	"google.golang.org/protobuf/types/known/wrapperspb"

	"github.com/ravindu-rev/ruralz/internal/testkit/mockgrpc"
)

// These tests call the Node with the client library of the gRPC project, which holds
// it to what that expects of a server.

// dial returns a client connection to the listener in cleartext or the one with TLS.
func (n *node) dial(t *testing.T, secure bool) *grpc.ClientConn {
	t.Helper()
	creds, port := insecure.NewCredentials(), n.ports[0]
	if secure {
		creds, port = credentials.NewTLS(n.clientTLS()), n.ports[1]
	}
	c, err := grpc.NewClient("passthrough:///127.0.0.1:"+strconv.Itoa(port), grpc.WithTransportCredentials(creds))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = c.Close() })
	return c
}

// name returns a message whose bytes are those of an Item with the name given.
func name(s string) *wrapperspb.StringValue { return wrapperspb.String(s) }

// TestNativeClient: the client of grpc-go calls the four types of methods through the
// Node, with metadata in text and in bytes, trailers, a deadline and compressed
// messages, and gets the status of the Upstream with its details.
func TestNativeClient(t *testing.T) {
	timeouts := make(chan time.Duration, 64)
	s := serve(t, func(c *mockgrpc.Call) error {
		timeouts <- c.Timeout
		c.SetTrailer(map[string][]string{"spent-bin": {"\x00\xff"}, "spent": {"3"}})
		if len(c.Metadata["fail"]) > 0 {
			if _, err := c.Recv(); err != nil {
				return err
			}
			return mockgrpc.Status(uint32(codes.FailedPrecondition), "no pens: 100% sold", durationpb.New(time.Minute))
		}
		return mockgrpc.Echo(c)
	})
	for _, b := range []struct {
		name   string
		bundle bundle
	}{{"with descriptors", cart(t, "", s.Addr())}, {"without descriptors", opaque("", s.Addr())}} {
		n := newNode(t, b.bundle)
		for _, secure := range []bool{false, true} {
			conn := n.dial(t, secure)
			for _, tc := range []struct {
				name, path   string
				client, serv bool
				sent         []string
			}{
				{"unary", cartPut, false, false, []string{"pen"}},
				{"client stream", cartUpload, true, false, []string{"pen"}},
				{"server stream", cartWatch, false, true, []string{"pen"}},
				{"bidirectional", cartChat, true, true, []string{"pen", "", "ink"}},
			} {
				t.Run(fmt.Sprintf("%s %s over TLS %v", tc.name, b.name, secure), func(t *testing.T) {
					ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
					defer cancel()
					ctx = metadata.AppendToOutgoingContext(ctx, "shop", "north", "shop", "south", "key-bin", "\x01\x02\xff")
					desc := &grpc.StreamDesc{ClientStreams: tc.client, ServerStreams: tc.serv}
					st, err := conn.NewStream(ctx, desc, tc.path, grpc.UseCompressor(gzip.Name))
					if err != nil {
						t.Fatal(err)
					}
					for _, m := range tc.sent {
						if err := st.SendMsg(name(m)); err != nil {
							t.Fatal(err)
						}
					}
					if err := st.CloseSend(); err != nil {
						t.Fatal(err)
					}
					var got []string
					for {
						var m wrapperspb.StringValue
						err := st.RecvMsg(&m)
						if errors.Is(err, io.EOF) {
							break
						}
						if err != nil {
							t.Fatalf("the call ends with %v after %q", err, got)
						}
						got = append(got, m.GetValue())
						if !tc.serv {
							break
						}
					}
					if !slices.Equal(got, tc.sent) {
						t.Errorf("the client got %q, want %q", got, tc.sent)
					}
					h, err := st.Header()
					if err != nil || !slices.Equal(h["shop"], []string{"north", "south"}) || !slices.Equal(h["key-bin"], []string{"\x01\x02\xff"}) {
						t.Errorf("the response headers are %v, %v", h, err)
					}
					if tr := st.Trailer(); !slices.Equal(tr["spent"], []string{"3"}) || !slices.Equal(tr["spent-bin"], []string{"\x00\xff"}) {
						t.Errorf("the trailers are %v", tr)
					}
					if left := <-timeouts; left <= 0 || left > 10*time.Second {
						t.Errorf("the Upstream has %v for a call whose client gives it 10 s", left)
					}

					ctx = metadata.AppendToOutgoingContext(ctx, "fail", "yes")
					if st, err = conn.NewStream(ctx, desc, tc.path); err != nil {
						t.Fatal(err)
					}
					if err := st.SendMsg(name("pen")); err != nil {
						t.Fatal(err)
					}
					var m wrapperspb.StringValue
					e, ok := status.FromError(st.RecvMsg(&m))
					if !ok || e.Code() != codes.FailedPrecondition || e.Message() != "no pens: 100% sold" {
						t.Errorf("a call that fails ends with %v", e)
					}
					if d := e.Details(); len(d) != 1 || !proto.Equal(d[0].(proto.Message), durationpb.New(time.Minute)) {
						t.Errorf("the details are %v", d)
					}
					<-timeouts
				})
			}
		}
	}
}

// TestReflection: server reflection is a call of an ordinary Route to the Upstream
// that answers for its own services. Without that Route it is UNIMPLEMENTED, and the
// Node answers nothing from the descriptors that it has
// (docs/architecture/07-multi-protocol.md "HTTP/JSON transcoding and reflection").
func TestReflection(t *testing.T) {
	s := serveWith(t, mockgrpc.Config{Handler: mockgrpc.Echo, Descriptors: shopSet(t)})
	b := cart(t, "", s.Addr())
	reflection := doc("Route", "reflection", "  match: {grpc: {service: grpc.reflection.v1.ServerReflection}}\n  upstreams: [{name: shop}]\n")
	ask := func(t *testing.T, n *node, r *grpc_reflection_v1.ServerReflectionRequest) (*grpc_reflection_v1.ServerReflectionResponse, error) {
		t.Helper()
		st, err := grpc_reflection_v1.NewServerReflectionClient(n.dial(t, false)).ServerReflectionInfo(within(t))
		if err != nil {
			t.Fatal(err)
		}
		// A call that the Node refuses may be over before its message goes out: Send
		// returns io.EOF then, and Recv the status.
		if err := st.Send(r); err != nil && !errors.Is(err, io.EOF) {
			t.Fatal(err)
		}
		res, err := st.Recv()
		_ = st.CloseSend()
		return res, err
	}
	n := newNode(t, b.with(reflection))
	res, err := ask(t, n, &grpc_reflection_v1.ServerReflectionRequest{MessageRequest: &grpc_reflection_v1.ServerReflectionRequest_ListServices{}})
	if err != nil {
		t.Fatal(err)
	}
	var services []string
	for _, v := range res.GetListServicesResponse().GetService() {
		services = append(services, v.GetName())
	}
	if !slices.Contains(services, "shop.v1.Cart") {
		t.Errorf("the services are %q, want shop.v1.Cart among them", services)
	}
	res, err = ask(t, n, &grpc_reflection_v1.ServerReflectionRequest{
		MessageRequest: &grpc_reflection_v1.ServerReflectionRequest_FileContainingSymbol{FileContainingSymbol: "shop.v1.Cart.Put"},
	})
	if err != nil {
		t.Fatal(err)
	}
	files := res.GetFileDescriptorResponse().GetFileDescriptorProto()
	if len(files) != 1 {
		t.Fatalf("the symbol is in %d files: %v", len(files), res)
	}
	var f descriptorpb.FileDescriptorProto
	if err := proto.Unmarshal(files[0], &f); err != nil || f.GetPackage() != "shop.v1" {
		t.Errorf("the file is one of the package %q, %v", f.GetPackage(), err)
	}

	calls := s.Calls()
	if _, err := ask(t, newNode(t, b), &grpc_reflection_v1.ServerReflectionRequest{MessageRequest: &grpc_reflection_v1.ServerReflectionRequest_ListServices{}}); status.Code(err) != codes.Unimplemented {
		t.Errorf("reflection without a Route ends with %v, want UNIMPLEMENTED", err)
	}
	if s.Calls() != calls {
		t.Error("reflection without a Route reached the Upstream")
	}
}
