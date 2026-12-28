// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package transport

import (
	"context"
	"errors"
	"fmt"
	"io"
	"sync"

	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/credentials"
	"google.golang.org/grpc/encoding"
	"google.golang.org/grpc/encoding/gzip"
	"google.golang.org/grpc/mem"
	"google.golang.org/grpc/stats"
	"google.golang.org/grpc/status"
)

// outgoing is a message to a server.
type outgoing struct{ data mem.Buffer }

// incoming is a message of a server.
type incoming struct {
	arrived
	// limit is the most bytes the message may have, and over is set by one that
	// has more.
	limit int64
	over  bool
}

// errOver is an incoming message over its limit.
var errOver = errors.New("transport: message over its limit")

// zips keeps the compressed messages of a connection from being decompressed by
// grpc-go, which would not ask anybody for the memory. grpc-go gives such a message
// to Do and what that returns to the codec, one after the other on the goroutine
// that reads the message. So Do returns a slice that stands for the message, which
// take finds by its address.
type zips struct {
	mu  sync.Mutex
	all map[*byte]*mem.Reader
}

// errZip is a message that says it is compressed and has nothing in it.
var errZip = errors.New("transport: a compressed message without content")

// Type implements grpc.Decompressor: the one coding that a call offers its server.
func (*zips) Type() string { return gzip.Name }

// Do implements grpc.Decompressor. It never returns a slice for a message that is
// not taken: one byte is within the limit of every call.
func (z *zips) Do(r io.Reader) ([]byte, error) {
	m, ok := r.(*mem.Reader)
	if !ok {
		return nil, fmt.Errorf("transport: no message: %T", r)
	}
	if m.Remaining() == 0 {
		return nil, errZip
	}
	b := make([]byte, 1)
	z.mu.Lock()
	defer z.mu.Unlock()
	if z.all == nil {
		z.all = map[*byte]*mem.Reader{}
	}
	z.all[&b[0]] = m
	return b, nil
}

// take returns the message that data stands for, and nil when it is a message
// itself.
func (z *zips) take(data mem.BufferSlice) *mem.Reader {
	if len(data) != 1 || data.Len() != 1 {
		return nil
	}
	at := &data[0].ReadOnlyData()[0]
	z.mu.Lock()
	defer z.mu.Unlock()
	m := z.all[at]
	delete(z.all, at)
	return m
}

// codec passes the bytes of messages through grpc-go as they are, compressed or not.
// Its name is that of the encoding the bytes have.
type codec struct{ zips *zips }

var _ encoding.CodecV2 = codec{}

// Name returns the content subtype of every call.
func (codec) Name() string { return subtype }

// Marshal returns the bytes of an outgoing.
func (codec) Marshal(v any) (mem.BufferSlice, error) {
	m, ok := v.(*outgoing)
	if !ok {
		return nil, fmt.Errorf("transport: no outgoing message: %T", v)
	}
	return mem.BufferSlice{m.data}, nil
}

// Unmarshal keeps the bytes of a message in an incoming.
func (c codec) Unmarshal(data mem.BufferSlice, v any) error {
	m, ok := v.(*incoming)
	if !ok {
		return fmt.Errorf("transport: no incoming message: %T", v)
	}
	if zip := c.zips.take(data); zip != nil {
		m.arrived = arrived{data: zip, zipped: true}
		return nil
	}
	if int64(data.Len()) > m.limit {
		m.over = true
		return errOver
	}
	m.arrived = arrived{data: data.Reader()}
	return nil
}

// events takes from grpc-go what its API does not say about a call: whether it
// went out at all, whether the server itself ended it, and that the server took
// no notice of it.
type events struct{}

var _ stats.Handler = events{}

// TagRPC returns ctx, which leads to its call already.
func (events) TagRPC(ctx context.Context, _ *stats.RPCTagInfo) context.Context { return ctx }

// HandleRPC notes an event of a call.
func (events) HandleRPC(ctx context.Context, e stats.RPCStats) {
	c, ok := ctx.Value(callKey{}).(*call)
	if !ok {
		return
	}
	switch e := e.(type) {
	case *stats.Begin:
		if e.IsTransparentRetryAttempt {
			// grpc-go is about to send the call again, which it does only for one
			// the server took no notice of.
			c.ignored.Store(true)
		}
	case *stats.OutHeader:
		c.opened.Store(true)
	case *stats.InTrailer:
		c.answered.Store(true)
	}
}

// TagConn returns ctx.
func (events) TagConn(ctx context.Context, _ *stats.ConnTagInfo) context.Context { return ctx }

// HandleConn does nothing.
func (events) HandleConn(context.Context, stats.ConnStats) {}

// once keeps grpc-go from sending a call a second time, which the pool does on a
// connection of its choice. As credentials of the call it is asked before each
// time, and its refusal is final.
type once struct{}

var _ credentials.PerRPCCredentials = once{}

// GetRequestMetadata adds nothing to the metadata of a call.
func (once) GetRequestMetadata(ctx context.Context, _ ...string) (map[string]string, error) {
	if c, ok := ctx.Value(callKey{}).(*call); ok && c.ignored.Load() {
		return nil, status.Error(codes.Unavailable, "the server took no notice of the call")
	}
	return nil, nil
}

// RequireTransportSecurity returns false: there is nothing to protect.
func (once) RequireTransportSecurity() bool { return false }
