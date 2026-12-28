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
	"runtime"
	"runtime/debug"
	"sync"

	"connectrpc.com/connect"
	"google.golang.org/protobuf/proto"

	"github.com/ravindu-rev/ruralz/internal/errcode"
	"github.com/ravindu-rev/ruralz/internal/gateway/body"
	"github.com/ravindu-rev/ruralz/internal/gateway/grpc/protocol"
	"github.com/ravindu-rev/ruralz/internal/telemetry/catalog"
)

// Library is what the Servers of a Node share: connect-go, which writes the
// answers of calls in the protocols of their clients, and what the messages of
// both sides are compressed with. It is safe for concurrent use.
type Library struct {
	streamed, unary *connect.Handler
	errors          *protocol.Errors
	// inflaters and deflaters hold the gzip readers and writers that nobody uses.
	// deflating has an element for each writer in use.
	inflaters, deflaters sync.Pool
	deflating            chan struct{}
	log                  *slog.Logger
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
			a := answerOf(ctx)
			return a.stream(&outlet{call: out, w: a.w})
		}, options...),
		unary: connect.NewUnaryHandler("/", func(ctx context.Context, _ *connect.Request[frame]) (*connect.Response[frame], error) {
			res := connect.NewResponse(new(frame))
			maps.Copy(res.Trailer(), answerOf(ctx).trailer)
			return res, nil
		}, options...),
		errors:    protocol.NewErrors(),
		inflaters: sync.Pool{New: func() any { return new(gzip.Reader) }},
		deflaters: sync.Pool{New: func() any { return gzip.NewWriter(io.Discard) }},
		deflating: make(chan struct{}, runtime.GOMAXPROCS(0)),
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

// answer is what connect-go serves in the place of a method. stream sends the
// messages of an enveloped call. For a client that speaks Connect as for a unary call
// the answer is message, compressed when zipped says so, and trailer.
type answer struct {
	stream  func(out *outlet) error
	message []byte
	zipped  bool
	trailer http.Header
	// w is what the answer is written to.
	w *flusher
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
	a.w = &flusher{ResponseWriter: w}
	r := &http.Request{Method: http.MethodPost, URL: &url.URL{Path: "/"}, ProtoMajor: 2, Header: h, Body: http.NoBody}
	r = r.WithContext(context.WithValue(context.WithoutCancel(ctx), answerKey{}, a))
	if t.call.Protocol != protocol.ConnectUnary {
		r.Body = io.NopCloser(new(blank))
		l.streamed.ServeHTTP(a.w, r)
		return
	}
	// connect-go has nothing to write but the header section, which goes out with the
	// message.
	l.unary.ServeHTTP(a.w, r)
	if a.zipped {
		w.Header()[sent] = []string{gzipCoding}
	}
	if len(a.message) > 0 {
		// A client that is gone is no failure of the call.
		_, _ = w.Write(a.message)
	}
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

// frame is a message to connect-go, which has nothing in it: the Server reads and
// writes the messages of a call itself.
type frame struct{}

// codec has connect-go take and give frames. Its name is that of the form that the
// messages have in their place.
type codec struct{ name string }

var _ connect.Codec = codec{}

// Name implements connect.Codec.
func (c codec) Name() string { return c.name }

// Marshal implements connect.Codec.
func (c codec) Marshal(v any) ([]byte, error) { return c.MarshalAppend(nil, v) }

// MarshalAppend appends the bytes of v to dst. connect-go also encodes the details
// of an error with it, which are a Protobuf message.
func (codec) MarshalAppend(dst []byte, v any) ([]byte, error) {
	switch m := v.(type) {
	case *frame:
		return dst, nil
	case proto.Message:
		return proto.MarshalOptions{}.MarshalAppend(dst, m)
	default:
		return nil, fmt.Errorf("grpc: no message: %T", v)
	}
}

// Unmarshal implements connect.Codec for the message that stands in the place of
// the client's.
func (codec) Unmarshal([]byte, any) error { return nil }
