// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package grpc

import (
	"compress/gzip"
	"context"
	"fmt"
	"io"
	"log/slog"
	"maps"
	"net/http"
	"net/url"
	"runtime/debug"
	"sync"

	"connectrpc.com/connect"
	"google.golang.org/protobuf/proto"

	"github.com/ravindu-rev/ruralz/internal/errcode"
	"github.com/ravindu-rev/ruralz/internal/gateway/body"
	"github.com/ravindu-rev/ruralz/internal/gateway/grpc/protocol"
	"github.com/ravindu-rev/ruralz/internal/telemetry/catalog"
)

// compressFrom is the least size of a message that is compressed for a client
// that takes it so. A smaller one takes one packet either way
// (docs/architecture/07-multi-protocol.md "Compression").
const compressFrom = 1 << 10

// Library is what the Servers of a Node share: connect-go, which writes the
// answers of calls in the protocols of their clients, and the memory that both
// sides of a call are compressed with. It is safe for concurrent use.
type Library struct {
	streamed, unary *connect.Handler
	errors          *protocol.Errors
	// inflaters holds the gzip readers that no request uses.
	inflaters sync.Pool
	log       *slog.Logger
	// budget is charged with the answers that are made of those of an Upstream.
	budget *body.Budget
	// statusBudget and statusUndecided are the statuses of codeBudget and
	// codeUndecided.
	statusBudget, statusUndecided int
}

// NewLibrary returns a Library whose Servers log to log, nil for nowhere, and charge
// budget with the answers that they make of those of an Upstream. A nil budget has
// no room for any.
func NewLibrary(log *slog.Logger, budget *body.Budget) *Library {
	if log == nil {
		log = slog.New(slog.DiscardHandler)
	}
	options := []connect.HandlerOption{
		connect.WithCodec(codec{protocol.Proto}),
		connect.WithCodec(codec{protocol.JSON}),
		connect.WithCompressMinBytes(compressFrom),
	}
	return &Library{
		streamed: connect.NewServerStreamHandler("/", func(ctx context.Context, _ *connect.Request[frame], out *connect.ServerStream[frame]) error {
			return answerOf(ctx).stream(out)
		}, options...),
		unary: connect.NewUnaryHandler("/", func(ctx context.Context, _ *connect.Request[frame]) (*connect.Response[frame], error) {
			a := answerOf(ctx)
			res := connect.NewResponse(&frame{a.message})
			maps.Copy(res.Trailer(), a.trailer)
			return res, nil
		}, options...),
		errors:    protocol.NewErrors(),
		inflaters: sync.Pool{New: func() any { return new(gzip.Reader) }},
		log:       log, budget: budget,
		statusBudget: errcode.Status(codeBudget), statusUndecided: errcode.Status(codeUndecided),
	}
}

// logPanic records v, a panic that the goroutine of a stream recovered: its type,
// never its text, which may hold what is in a message, and the stack.
func (l *Library) logPanic(ctx context.Context, v any) {
	l.log.LogAttrs(ctx, slog.LevelError, "stream pump panic recovered",
		slog.String(catalog.KeyPanicType, fmt.Sprintf("%T", v)),
		slog.String(catalog.KeyStack, string(debug.Stack())))
}

// answer is what connect-go serves in the place of a method: the messages of a
// call come from stream, or from message and trailer when the client speaks
// Connect as for a unary call.
type answer struct {
	stream  func(out *connect.ServerStream[frame]) error
	message []byte
	trailer http.Header
}

// answerKey is the context key of an answer.
type answerKey struct{}

// answerOf returns the answer that ctx, the context of a handler, carries.
func answerOf(ctx context.Context) *answer {
	a, _ := ctx.Value(answerKey{}).(*answer)
	return a
}

// write has connect-go write a to w for the client that t is about. connect-go gets
// a request of its own for that, in which a message without content stands in the
// place of the client's: the Server reads those, by the limits and the budget of
// the Node. The answer goes out to its end whatever becomes of ctx, whose time
// bounds the call and not the words that end it; the writes have deadlines of
// their own.
func (l *Library) write(ctx context.Context, w http.ResponseWriter, t *terms, a *answer) {
	if t.call.TextAnswer {
		text := newTextWriter(w, t.call.Media())
		defer text.send()
		w = text
	}
	h := http.Header{headerContentType: {t.call.Binary()}}
	sent, accepted := codings(t.call.Protocol)
	if t.gzip {
		h[sent] = []string{gzipCoding}
	}
	if t.accepts != "" {
		h[accepted] = []string{t.accepts}
	}
	r := &http.Request{Method: http.MethodPost, URL: &url.URL{Path: "/"}, ProtoMajor: 2, Header: h, Body: http.NoBody}
	handler := l.unary
	if t.call.Protocol != protocol.ConnectUnary {
		handler = l.streamed
		r.Body = io.NopCloser(new(blank))
	}
	handler.ServeHTTP(w, r.WithContext(context.WithValue(context.WithoutCancel(ctx), answerKey{}, a)))
}

// inflater returns a gzip reader, which the caller gives back with keep.
func (l *Library) inflater() *gzip.Reader {
	z, _ := l.inflaters.Get().(*gzip.Reader)
	return z
}

// keep takes back z, a gzip reader that nobody reads from any more, and has it
// forget what it read from.
func (l *Library) keep(z *gzip.Reader) {
	_ = z.Reset(io.LimitReader(nil, 0))
	l.inflaters.Put(z)
}

// blank is the body of an enveloped call with one message that has no content.
type blank struct{ at int }

// Read implements io.Reader.
func (b *blank) Read(p []byte) (int, error) {
	n := min(len(p), prefixBytes-b.at)
	if n == 0 && len(p) > 0 {
		return 0, io.EOF
	}
	clear(p[:n])
	b.at += n
	return n, nil
}

// frame is a message on its way through connect-go: bytes, which it does not look
// into.
type frame struct{ data []byte }

// codec has connect-go take and give frames. Its name is that of the form their
// bytes have.
type codec struct{ name string }

var _ connect.Codec = codec{}

// Name implements connect.Codec.
func (c codec) Name() string { return c.name }

// Marshal implements connect.Codec.
func (c codec) Marshal(v any) ([]byte, error) { return c.MarshalAppend(nil, v) }

// MarshalAppend appends the bytes of a frame to dst, which connect-go keeps for
// later answers, so that the memory of the frame stays that of the Server.
// connect-go also encodes the details of an error with it, which are a Protobuf
// message.
func (codec) MarshalAppend(dst []byte, v any) ([]byte, error) {
	switch m := v.(type) {
	case *frame:
		return append(dst, m.data...), nil
	case proto.Message:
		return proto.MarshalOptions{}.MarshalAppend(dst, m)
	default:
		return nil, fmt.Errorf("grpc: no message: %T", v)
	}
}

// Unmarshal implements connect.Codec for the message that stands in the place of
// the client's.
func (codec) Unmarshal([]byte, any) error { return nil }
