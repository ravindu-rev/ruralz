// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package transport

import (
	"cmp"
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"math"
	"net/http"
	"net/http/httptrace"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/connectivity"
	"google.golang.org/grpc/mem"
	"google.golang.org/grpc/metadata"
	"google.golang.org/grpc/status"

	"github.com/ravindu-rev/ruralz/internal/clock"
	"github.com/ravindu-rev/ruralz/internal/filter"
	"github.com/ravindu-rev/ruralz/internal/gateway/grpc/field"
	"github.com/ravindu-rev/ruralz/internal/grpc/transcode"
)

// contentType is the content type of a response whose server named none. A call has
// it with the subtype of its codec.
const (
	headerContentType = "Content-Type"
	contentType       = "application/grpc"
	subtype           = "proto"
)

// Errors of a call whose server gave no status.
var (
	errNoCall = errors.New("transport: the context of the request carries no Call")
	errBody   = errors.New("transport: a unary call needs a message of a known length")
	errMany   = errors.New("transport: the server answered a unary call with more than one message")
	errNone   = errors.New("transport: the server ended a unary call with OK and without a message")
)

// Call is what a call needs besides its request.
type Call struct {
	// Deadline is when the call's time is over, on the pool's clock. What is
	// left of it goes to the server as grpc-timeout; the zero time sends none.
	// It ends nothing by itself: the context of the request does.
	Deadline time.Time
	// MaxMessage is the most bytes a message of the server may have, as the server
	// sends it, and that of a unary call also without the compression that the server
	// may have given it.
	MaxMessage int64
	// Memory is charged with the messages of the server that do not fit into the window
	// of a stream, before the server sends them, and with what the message of a unary
	// call is decompressed to, before it is. nil charges nothing. The bytes go back as
	// the body of the response is read, and the rest of them once it is closed. A
	// message without its memory ends the body with the error of Memory.
	Memory Memory
	// Headers, when not nil, is called on the goroutine of RoundTrip once the
	// response headers of a unary call came, with its message still to come.
	Headers func()
	// Opened, when not nil, is called once on the goroutine of RoundTrip when a
	// streamed call is open, before its Uplink starts. The server has nothing to
	// answer until Sent.
	Opened func()
	// Sent, when not nil, is called once after Opened, when a streamed call gives
	// its server something to answer: before its first message goes out, or, for
	// an Upload, before the end of its messages does, on the goroutine that sends
	// it. A call that is sent again calls neither again.
	Sent func()
	// Upload tells that the server answers only when it has every message of the
	// client: the method takes a stream and gives one reply.
	Upload bool

	bye atomic.Pointer[Goodbye]
}

// Goodbye returns the goodbye of the server, nil while it has none. The call is over
// without it, but keeps what it takes of the server until then.
func (c *Call) Goodbye() *Goodbye { return c.bye.Load() }

// AsSent makes req, the request of a call, say what goes out of it: the fields that
// are metadata, in the form that they have then, and the content type of a call. A
// call has no length. So whoever signs req signs what the server gets.
func AsSent(req *http.Request) {
	field.Clean(req.Header)
	req.Header[headerContentType] = []string{contentType + "+" + subtype}
	if _, ok := req.Body.(Message); ok {
		req.ContentLength = -1
	}
}

// specKey is the context key of a Call.
type specKey struct{}

// With returns a child of ctx that carries c to a Pool.
func With(ctx context.Context, c *Call) context.Context { return context.WithValue(ctx, specKey{}, c) }

// Message is a request body that is one whole message, in memory that nobody
// writes to any more: grpc-go may still read it after the call ended. The
// message of any other body is read into such memory first.
type Message interface {
	io.ReadCloser
	Message() []byte
}

// Uplink is the request body of a streamed call: the messages of its client,
// which come while the response is under way. RoundTrip neither reads nor closes
// it; its owner ends it.
type Uplink interface {
	io.ReadCloser
	// Start gives the messages a way to the server, once the stream to it is
	// open. A call that is sent again gets a new one, which takes the place of
	// the last. Start returns without waiting for messages of the client that
	// did not come yet.
	Start(s Sender)
	// Hold keeps back the messages that Start's Sender did not get yet, and
	// returns once none is being prepared for it any more. RoundTrip calls it
	// before it returns, so nothing of the request happens behind the back of
	// whoever judges the response, until the owner of the uplink goes on.
	Hold()
}

// Sender takes the messages of a streamed call for its server, one at a time.
type Sender interface {
	// Send sends m and returns once the memory of m is free again, which for a
	// large message is when the server let it in. After an error it is not: the
	// call is over, and the response says why.
	Send(m []byte) error
	// Last sends m and ends the messages, for an owner that ends the call right
	// after. It returns once m has its place on the connection. The server has
	// GoodbyeTimeout from the call of Last on to read m and to end the call too, before
	// it learns that its client is gone. Where m has no place by then, late is called,
	// which ends the call, and Last fails. Its error is as that of Send, and there is no
	// Goodbye then: the server learns of the end at once.
	Last(m []byte, late func()) (*Goodbye, error)
	// CloseSend ends the messages.
	CloseSend() error
}

const (
	// copied is the largest message a Sender copies. grpc-go holds back no more
	// than 64 KiB of them for a stream.
	copied = 16 << 10
	// lendable is the least memory a message is lent in: grpc-go does not say when
	// it is done with less than a KiB.
	lendable = 2 << 10
)

// callKey is the context key that leads grpc-go's events to their call.
type callKey struct{}

// call is one call on one connection. It is the context grpc-go gets for it,
// which says how long the server has and leaves the end to the request's own
// context, on the Node's clock.
type call struct {
	context.Context
	cancel   context.CancelCauseFunc
	p        *Pool
	m        *member
	clk      clock.Clock
	deadline time.Time
	spec     *Call
	req      *http.Request
	stream   grpc.ClientStream
	// number is that of the stream on its connection, 0 before there is one.
	number uint32
	in     incoming
	// memory is that of spec, room orders its use, and short is why there was none for a
	// message.
	memory Memory
	room   room
	short  error
	// answered is set by the server's trailers: the status is the server's own.
	answered atomic.Bool
	// ignored is set when the server took no notice of the stream.
	ignored atomic.Bool
	// sent is set once a message of a streamed call went out.
	sent atomic.Bool

	// mu guards over, which is set once the call has ended, and bye, the goodbye of its
	// server, which may outlast it.
	mu   sync.Mutex
	over bool
	bye  *Goodbye
}

// Deadline is when the server's time is over on the wall clock, by which grpc-go
// writes grpc-timeout.
func (c *call) Deadline() (time.Time, bool) {
	if c.deadline.IsZero() {
		return time.Time{}, false
	}
	return clock.Real().Now().Add(max(c.deadline.Sub(c.clk.Now()), 0)), true
}

// Value leads grpc-go's events to c.
func (c *call) Value(key any) any {
	if key == (callKey{}) {
		return c
	}
	return c.Context.Value(key)
}

// RoundTrip implements http.RoundTripper for one call. It sends the call again
// on another connection when the server took no notice of it. Any other failure
// is the caller's to judge. The body of the response must be closed.
func (p *Pool) RoundTrip(req *http.Request) (*http.Response, error) {
	ctx := req.Context()
	up, streamed := req.Body.(Uplink)
	var msg []byte
	if !streamed {
		var err error
		if msg, err = message(req); err != nil {
			return nil, err
		}
	}
	spec, _ := ctx.Value(specKey{}).(*Call)
	if spec == nil {
		return nil, errNoCall
	}
	md := field.Metadata(req.Header)
	var hk hooks
	// not are the connections on which the call was sent for nothing.
	var not []*member
	for {
		g, err := p.place(ctx, not)
		if err != nil {
			return nil, err
		}
		c := p.begin(ctx, g, spec, req, md)
		resp, err := c.send(up, msg, &hk) //nolint:contextcheck // begin derives the context of c from ctx.
		if err == nil {
			return resp, nil
		}
		if ctx.Err() != nil {
			// Whoever made the call ended it, which says nothing about the connection:
			// the call may just not have left grpc-go's buffer yet.
			return nil, err
		}
		unsent := c.unsent()
		if unsent {
			// The connection was closing as the call got it.
			p.leave(g.m)
		}
		if !unsent && !c.ignored.Load() || c.sent.Load() {
			return nil, err
		}
		if unsent && g.reused {
			// Such a connection leaves the pool with the first call that finds
			// out, and is no sign of how the server takes new ones.
			continue
		}
		if not = append(not, g.m); len(not) == maxTries {
			return nil, err
		}
	}
}

// hooks calls those of a streamed call once, however often it is sent.
type hooks struct{ opened, sent sync.Once }

func (h *hooks) open(spec *Call) {
	if spec.Opened != nil {
		h.opened.Do(spec.Opened)
	}
}

func (h *hooks) send(spec *Call) {
	if spec.Sent != nil {
		h.sent.Do(spec.Sent)
	}
}

// message returns the message that the body of a unary call is, and closes the
// body.
func message(req *http.Request) ([]byte, error) {
	if req.Body == nil {
		return nil, nil
	}
	defer func() { _ = req.Body.Close() }()
	if m, ok := req.Body.(Message); ok {
		return m.Message(), nil
	}
	if req.ContentLength < 0 {
		return nil, errBody
	}
	b := make([]byte, req.ContentLength)
	if _, err := io.ReadFull(req.Body, b); err != nil {
		return nil, fmt.Errorf("transport: read the message: %w", err)
	}
	return b, nil
}

// begin returns a call on the connection that g gave it.
func (p *Pool) begin(ctx context.Context, g grant, spec *Call, req *http.Request, md metadata.MD) *call {
	if t := httptrace.ContextClientTrace(ctx); t != nil && t.GotConn != nil {
		t.GotConn(httptrace.GotConnInfo{Conn: g.m.c.Conn, Reused: g.reused})
	}
	c := &call{p: p, m: g.m, clk: p.o.Clock, deadline: spec.Deadline, spec: spec, req: req, memory: spec.Memory}
	if c.memory == nil {
		c.memory = uncounted{}
	}
	c.Context, c.cancel = context.WithCancelCause(metadata.NewOutgoingContext(ctx, md))
	c.in.limit = max(spec.MaxMessage, 0)
	return c
}

// send sends the messages of up, or msg for a unary call, and returns the response. The
// call keeps its place on the connection for a response alone: it is over with an error
// and with a panic.
func (c *call) send(up Uplink, msg []byte, hk *hooks) (resp *http.Response, err error) {
	defer func() {
		if resp == nil {
			c.finish()
		}
	}()
	if up != nil {
		return c.duplex(up, hk)
	}
	return c.unary(msg)
}

// finish ends whatever is left of the call and gives its place back, behind the goodbye
// of its server if there is one.
func (c *call) finish() {
	c.mu.Lock()
	over, bye := c.over, c.bye
	c.over = true
	c.mu.Unlock()
	if over {
		return
	}
	c.cancel(nil)
	c.m.c.forget(c.number)
	p, m := c.p, c.m
	if bye == nil {
		p.settle(m)
		return
	}
	bye.After(func() { p.settle(m) })
}

// part begins the goodbye of the server, for which late is as in Sender.Last. It returns
// nil once the call is over.
func (c *call) part(late func()) *Goodbye {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.over {
		return nil
	}
	// grpc-go opens the window by no more than the longest message ahead of what it reads,
	// and no window is larger than this number (RFC 9113 section 6.9.1).
	wide := math.MaxInt32 - streamWindow - prefix - int64(c.receiveLimit())
	c.bye = c.m.c.part(c.number, uint32(max(wide, 0)), c.clk, late) //nolint:gosec // G115: wide is less than that number.
	c.spec.bye.Store(c.bye)
	return c.bye
}

// unsent reports whether nothing of a call that failed went to the server, since
// the connection was closing when the call got it. grpc-go says so of a stream that it
// did not open, and of one that still waited for its turn to be written it does not. A
// call that whoever made it ended is not one that failed.
func (c *call) unsent() bool {
	if c.number == 0 {
		return c.m.cc.GetState() != connectivity.Ready
	}
	return c.m.c.begun.Load() < c.number
}

// open opens the stream. replay is how much of what the call sends grpc-go
// keeps for a second try, whose need tells that the server ignored the first.
func (c *call) open(desc *grpc.StreamDesc, replay int) error {
	if !c.deadline.IsZero() && !c.clk.Now().Before(c.deadline) {
		return fmt.Errorf("transport: no time left for the call: %w", context.DeadlineExceeded)
	}
	host := c.req.Host
	if host == "" {
		host = c.req.URL.Host
	}
	select {
	case c.m.opening <- struct{}{}:
	case <-c.Done():
		return context.Cause(c.Context)
	}
	defer func() { <-c.m.opening }()
	s, err := c.m.cc.NewStream(c, desc, c.req.URL.EscapedPath(),
		grpc.CallAuthority(host),
		grpc.MaxCallRecvMsgSize(c.receiveLimit()),
		grpc.MaxRetryRPCBufferSize(replay))
	if err != nil {
		return c.fault(err)
	}
	c.m.c.join(c)
	c.stream = s
	return nil
}

// receiveLimit is the longest message grpc-go reads: one byte more than allowed,
// so that its refusal, which only its text tells from a server's own, names a
// number no server has for a limit of its own.
func (c *call) receiveLimit() int { return int(min(c.in.limit, math.MaxInt32-1)) + 1 }

// unary sends msg and takes the reply.
func (c *call) unary(msg []byte) (*http.Response, error) {
	if err := c.open(&grpc.StreamDesc{ServerStreams: true}, math.MaxInt32); err != nil {
		return nil, err
	}
	if err := c.stream.SendMsg(&outgoing{data: mem.SliceBuffer(msg)}); err != nil && !errors.Is(err, io.EOF) {
		return nil, c.fault(err)
	}
	header, _ := c.stream.Header()
	if header != nil && c.spec.Headers != nil {
		c.spec.Headers()
	}
	err := c.receive()
	if err == nil && c.in.zipped {
		err = c.inflate()
	}
	if err != nil {
		return c.refused(header, err)
	}
	reply := &whole{arrived: c.in.arrived, memory: c.memory}
	switch err := c.receive(); {
	case err == nil:
		c.in.drop(c.memory)
		_ = reply.Close()
		return nil, errMany
	case errors.Is(err, io.EOF):
	default:
		_ = reply.Close()
		return c.refused(header, err)
	}
	c.finish()
	trailer := c.stream.Trailer()
	resp := c.response(transcode.OK, header)
	resp.ContentLength, resp.Body = int64(reply.data.Remaining()), reply
	resp.Trailer = trailerOf(trailer, &field.Status{})
	return resp, nil
}

// refused is the end of a call without a message, or of one whose message came
// with an error, for which the error is the answer: the response that says the
// server's status in its header, or an error when the server gave none.
func (c *call) refused(header metadata.MD, err error) (*http.Response, error) {
	if errors.Is(err, io.EOF) {
		return nil, errNone
	}
	if c.short != nil {
		return c.unread(header, -1, c.short), nil //nolint:nilerr // the body of the response ends with the error.
	}
	st := c.status(err)
	if st == nil && c.tooLarge(err) {
		return c.unread(header, c.in.limit+1, c.tooLargeError()), nil
	}
	if st == nil {
		return nil, c.fault(err)
	}
	c.finish()
	trailer := c.stream.Trailer()
	if header == nil {
		// The server sent one block, in which every field stands: what its
		// trailer says is in the header of the response, too.
		header, trailer = trailer, nil
	}
	resp := c.response(st.Code, header)
	st.Put(resp.Header)
	if trailer != nil {
		resp.Trailer = http.Header{}
		field.Add(resp.Trailer, trailer)
	}
	resp.Body = http.NoBody
	return resp, nil
}

// unread is the response of a server that answered with a message of size bytes, -1
// for an unknown number, which the client cannot have because of err.
func (c *call) unread(header metadata.MD, size int64, err error) *http.Response {
	c.finish()
	resp := c.response(transcode.OK, header)
	resp.ContentLength, resp.Body = size, failing{err}
	return resp
}

// duplex opens the stream for up and returns with the response headers.
func (c *call) duplex(up Uplink, hk *hooks) (*http.Response, error) {
	if err := c.open(&grpc.StreamDesc{ServerStreams: true, ClientStreams: true}, 0); err != nil {
		return nil, err
	}
	hk.open(c.spec)
	up.Start(&sender{c: c, hooks: hk, freed: make(chan struct{}, 1)})
	header, _ := c.stream.Header()
	up.Hold()
	if header == nil {
		// The stream ended without response headers of its own.
		if err := c.receive(); !errors.Is(err, io.EOF) {
			return c.refused(nil, err)
		}
		c.finish()
		resp := c.response(transcode.OK, nil)
		resp.Trailer = trailerOf(c.stream.Trailer(), &field.Status{})
		resp.Body, resp.ContentLength = http.NoBody, 0
		return resp, nil
	}
	resp := c.response(transcode.OK, header)
	resp.Trailer = http.Header{}
	resp.Body, resp.ContentLength = &messages{c: c, trailer: resp.Trailer, at: prefix}, -1
	return resp, nil
}

// response returns a response without a body, whose status is that of code and
// whose header is the metadata of md.
func (c *call) response(code transcode.Code, md metadata.MD) *http.Response {
	n := code.HTTPStatus()
	resp := &http.Response{
		Status:     fmt.Sprintf("%d %s", n, http.StatusText(n)),
		StatusCode: n,
		Proto:      "HTTP/2.0",
		ProtoMajor: 2,
		Header:     make(http.Header, len(md)+3),
		Request:    c.req,
	}
	resp.Header[headerContentType] = []string{contentType}
	if ct := md.Get(headerContentType); len(ct) > 0 {
		resp.Header[headerContentType] = ct
	}
	field.Add(resp.Header, md)
	return resp
}

// trailerOf returns the trailer of a response that ended with st.
func trailerOf(md metadata.MD, st *field.Status) http.Header {
	h := make(http.Header, len(md)+3)
	field.Add(h, md)
	st.Put(h)
	return h
}

// status returns the status with which the server ended the call, given the
// error of the read that met the end, or nil when the error is not the server's.
//
// grpc-go reports what it could not read of the server's messages in the form of
// a status as well, and by then the server's trailer may be in. But the status of
// a stream that ended is one value, for which every further read returns an error
// of its own, while an error about a message either has another status each time
// or ended the stream itself, which then returns that same error.
func (c *call) status(err error) *field.Status {
	if !c.answered.Load() || c.Err() != nil {
		return nil
	}
	again := c.receive()
	if again == nil {
		c.in.drop(c.memory)
		return nil
	}
	st := status.Convert(err)
	if status.Convert(again) != st || again == err { //nolint:errorlint // which error it is counts, not what it says.
		return nil
	}
	out := &field.Status{Code: transcode.Code(st.Code()), Message: st.Message()}
	if len(st.Proto().GetDetails()) > 0 {
		// grpc-go found the details where the server put them, and that they
		// belong to the status.
		if raw := c.stream.Trailer().Get(field.StatusDetails); len(raw) > 0 {
			out.Details = []byte(raw[0])
		}
	}
	return out
}

// fault returns what kept the server from ending the call: the end of the
// request's context, or what became of the stream.
func (c *call) fault(err error) error {
	if c.Err() != nil {
		return context.Cause(c.Context)
	}
	st := status.Convert(err)
	if st.Code() == codes.DeadlineExceeded {
		return fmt.Errorf("transport: %s: %w", st.Message(), context.DeadlineExceeded)
	}
	return fmt.Errorf("transport: %s", st.Message())
}

// tooLarge reports whether err is that of a message over the limit, for which
// grpc-go has a text of its own.
func (c *call) tooLarge(err error) bool {
	if c.in.over {
		return true
	}
	st := status.Convert(err)
	return st.Code() == codes.ResourceExhausted && strings.HasSuffix(st.Message(), fmt.Sprintf(" vs. %d)", c.receiveLimit()))
}

// tooLargeError is the error of a message over the limit.
func (c *call) tooLargeError() error {
	return fmt.Errorf("transport: a message of the server over %d bytes: %w", c.in.limit, filter.ErrTooLarge)
}

// sender is the Sender of a call.
type sender struct {
	c     *call
	hooks *hooks
	// freed takes a signal when grpc-go is done with the message lent to it.
	freed chan struct{}
}

// Send implements Sender.
func (s *sender) Send(m []byte) error {
	s.begin()
	if len(m) <= copied {
		return s.c.stream.SendMsg(&outgoing{data: mem.Copy(m, s.c.p.buffers)})
	}
	return s.lend(m)
}

// Last implements Sender.
func (s *sender) Last(m []byte, late func()) (*Goodbye, error) {
	s.begin()
	if cap(m) < lendable {
		m = append(make([]byte, 0, lendable), m...)
	}
	bye := s.c.part(late)
	if bye == nil {
		return nil, s.gone()
	}
	err := s.lend(m)
	if err == nil {
		err = s.CloseSend()
	}
	if err == nil && (s.c.Err() != nil || !bye.hold()) {
		// Something else ended the call meanwhile, so grpc-go may have dropped the message.
		err = s.gone()
	}
	if err != nil {
		bye.Cut()
		return nil, err
	}
	return bye, nil
}

// gone returns why the call is over.
func (s *sender) gone() error { return cmp.Or(context.Cause(s.c), errClosed) }

// begin notes that a message goes out, after which no other stream can take the place
// of the call's. grpc-go hears of that before the first message. By itself it finds out
// with that message or with the server's headers, and when these come while the message
// goes out, it never gives the memory of it back.
func (s *sender) begin() {
	if !s.c.spec.Upload {
		s.hooks.send(s.c.spec)
	}
	if !s.c.sent.Swap(true) {
		_ = s.c.stream.Context() // disables what grpc-go keeps for a second try
	}
}

// lend sends m from its own memory and returns once grpc-go is done with that, by
// when m has its place on the connection.
func (s *sender) lend(m []byte) error {
	if err := s.c.stream.SendMsg(&outgoing{data: mem.NewBuffer(&m, (*loan)(s))}); err != nil {
		return err
	}
	select {
	case <-s.freed:
		return nil
	case <-s.c.Done():
		return context.Cause(s.c)
	case <-s.c.m.c.closed:
		return errClosed
	}
}

// CloseSend implements Sender.
func (s *sender) CloseSend() error {
	s.hooks.send(s.c.spec)
	return s.c.stream.CloseSend()
}

// loan gets the memory of a message back that a sender lent to grpc-go.
type loan sender

// Get is never called: the pool of a buffer only takes back.
func (*loan) Get(n int) *[]byte { b := make([]byte, n); return &b }

// Put tells the sender that the memory is free.
func (l *loan) Put(*[]byte) {
	select {
	case l.freed <- struct{}{}:
	default:
	}
}

// whole is the body of a unary call's response: the message, whose memory goes back
// as it is read.
type whole struct {
	arrived
	memory Memory
}

// Read implements io.Reader.
func (w *whole) Read(p []byte) (int, error) { return w.read(w.memory, p) }

// Close gives back what is left of the memory of the message.
func (w *whole) Close() error {
	w.drop(w.memory)
	return nil
}

// failing is the body of a response that cannot be read.
type failing struct{ err error }

func (f failing) Read([]byte) (int, error) { return 0, f.err }

func (failing) Close() error { return nil }

// prefix is the size of what stands before each message in a body: a byte of
// flags and the length of the message. zippedFlag is the flag of one that the server
// compressed.
const (
	prefix     = 5
	zippedFlag = 1
)

// messages is the body of a streamed call's response: the messages of the
// server as they come, each behind its prefix. When it ends it fills the
// trailer.
type messages struct {
	c       *call
	trailer http.Header
	// head holds the prefix of the current message, from at on unread, and msg
	// the message.
	head [prefix]byte
	at   int
	msg  arrived
	err  error
}

// Read implements io.Reader. Its io.EOF means that the server ended the call,
// with whatever status; any other error means that it did not.
func (b *messages) Read(p []byte) (int, error) {
	if len(p) == 0 {
		return 0, nil
	}
	for {
		switch {
		case b.err != nil:
			return 0, b.err
		case b.at < prefix:
			n := copy(p, b.head[b.at:])
			b.at += n
			return n, nil
		case b.msg.data == nil:
			b.next()
		default:
			return b.msg.read(b.c.memory, p)
		}
	}
}

// next takes the next message.
func (b *messages) next() {
	c := b.c
	err := c.receive()
	if err == nil {
		b.msg, b.at = c.in.arrived, 0
		b.head = [prefix]byte{}
		if b.msg.zipped {
			b.head[0] = zippedFlag
		}
		size := b.msg.data.Remaining()
		binary.BigEndian.PutUint32(b.head[1:], uint32(min(size, math.MaxUint32))) //nolint:gosec // G115: capped to its range.
		if size == 0 {
			b.msg.drop(c.memory)
		}
		return
	}
	if errors.Is(err, io.EOF) {
		b.end(&field.Status{})
	} else if c.short != nil {
		b.err = c.short
	} else if st := c.status(err); st != nil {
		b.end(st)
	} else if c.tooLarge(err) {
		b.err = c.tooLargeError()
	} else {
		b.err = c.fault(err)
	}
	c.finish()
}

// end ends the body with the server's status st.
func (b *messages) end(st *field.Status) {
	field.Add(b.trailer, b.c.stream.Trailer())
	st.Put(b.trailer)
	b.err = io.EOF
}

// Close ends the call, which the server learns unless it was over.
func (b *messages) Close() error {
	b.c.finish()
	if b.err == nil {
		b.err = errClosed
	}
	b.msg.drop(b.c.memory)
	return nil
}
