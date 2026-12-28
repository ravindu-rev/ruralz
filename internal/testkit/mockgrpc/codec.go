// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package mockgrpc

import (
	"errors"
	"io"

	"google.golang.org/grpc/encoding"
	"google.golang.org/grpc/mem"
)

// frame is a message as its bytes.
type frame []byte

// codec passes frames through and leaves the messages of the services that
// grpc-go brings to its own codec.
type codec struct{ base encoding.CodecV2 }

var _ encoding.CodecV2 = codec{}

func newCodec() codec { return codec{base: encoding.GetCodecV2("proto")} }

// Name returns the content subtype.
func (codec) Name() string { return "proto" }

// Marshal returns the bytes of a message.
func (c codec) Marshal(v any) (mem.BufferSlice, error) {
	if m, ok := v.(frame); ok {
		return mem.BufferSlice{mem.SliceBuffer(m)}, nil
	}
	return c.base.Marshal(v)
}

// Unmarshal reads a message.
func (c codec) Unmarshal(data mem.BufferSlice, v any) error {
	if m, ok := v.(*frame); ok {
		*m = data.Materialize()
		return nil
	}
	return c.base.Unmarshal(data, v)
}

// eof returns nil for io.EOF, the end of the client's messages, and err
// otherwise.
func eof(err error) error {
	if errors.Is(err, io.EOF) {
		return nil
	}
	return err
}
