// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

// Command ruralzd is the gRPC study's size probe of ruralzd: the Gateway
// with the gRPC pass-through's libraries, generic connect handlers and a
// grpc-go client stream per call, reached only behind a flag no test
// passes.
package main

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"os"

	"connectrpc.com/connect"
	"google.golang.org/grpc"
	"google.golang.org/grpc/credentials/insecure"
	"google.golang.org/grpc/mem"

	"github.com/ravindu-rev/ruralz/internal/gateway"
)

func main() {
	if len(os.Args) == 3 && os.Args[1] == "-study-grpc-probe" {
		if err := serve(os.Args[2]); err != nil {
			os.Exit(1)
		}
		os.Exit(0)
	}
	os.Exit(gateway.Run(context.Background(), os.Args[1:], os.Stdout, os.Stderr))
}

// frame is one message's bytes.
type frame struct{ b []byte }

// codec passes frames through.
type codec struct{}

func (codec) Name() string { return "proto" }

func (codec) Marshal(v any) ([]byte, error) {
	if f, ok := v.(*frame); ok {
		return f.b, nil
	}
	return nil, fmt.Errorf("%T", v)
}

func (codec) Unmarshal(b []byte, v any) error {
	if f, ok := v.(*frame); ok {
		f.b = b
		return nil
	}
	return fmt.Errorf("%T", v)
}

// codecV2 passes frames through grpc-go.
type codecV2 struct{}

func (codecV2) Name() string { return "proto" }

func (codecV2) Marshal(v any) (mem.BufferSlice, error) {
	if f, ok := v.(*frame); ok {
		return mem.BufferSlice{mem.SliceBuffer(f.b)}, nil
	}
	return nil, fmt.Errorf("%T", v)
}

func (codecV2) Unmarshal(data mem.BufferSlice, v any) error {
	if f, ok := v.(*frame); ok {
		f.b = data.Materialize()
		return nil
	}
	return fmt.Errorf("%T", v)
}

// serve proxies every call on :8080 to upstream.
func serve(upstream string) error {
	conn, err := grpc.NewClient(upstream, grpc.WithTransportCredentials(insecure.NewCredentials()))
	if err != nil {
		return err
	}
	h := connect.NewBidiStreamHandler("/p.S/M", func(ctx context.Context, s *connect.BidiStream[frame, frame]) error {
		up, err := conn.NewStream(ctx, &grpc.StreamDesc{ClientStreams: true, ServerStreams: true}, "/p.S/M", grpc.ForceCodecV2(codecV2{}))
		if err != nil {
			return err
		}
		f, err := s.Receive()
		if err != nil {
			return err
		}
		if err := up.SendMsg(f); err != nil {
			return err
		}
		var out frame
		if err := up.RecvMsg(&out); err != nil {
			return err
		}
		return s.Send(&out)
	}, connect.WithCodec(codec{}))
	srv := &http.Server{Addr: ":8080", Handler: h} //nolint:gosec // G112: a size probe that never runs.
	return errors.Join(srv.ListenAndServe(), connect.NewErrorWriter().Write(nil, nil, nil))
}
