// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package grpc

import (
	"context"
	"errors"
	"io"
	"maps"
	"net/http"

	"connectrpc.com/connect"

	"github.com/ravindu-rev/ruralz/internal/errcode"
	"github.com/ravindu-rev/ruralz/internal/filter"
	"github.com/ravindu-rev/ruralz/internal/gateway/grpc/field"
	"github.com/ravindu-rev/ruralz/internal/gateway/grpc/protocol"
	"github.com/ravindu-rev/ruralz/internal/gateway/grpc/transport"
	"github.com/ravindu-rev/ruralz/internal/gateway/snapshot"
	"github.com/ravindu-rev/ruralz/internal/gateway/stream"
	"github.com/ravindu-rev/ruralz/internal/goroutine"
	"github.com/ravindu-rev/ruralz/internal/grpc/transcode"
	"github.com/ravindu-rev/ruralz/internal/jsonval"
	"github.com/ravindu-rev/ruralz/internal/phase"
)

// streamed is a call whose messages stream: each one is a chunk, in either
// direction. The goroutine of the request runs the Phases, the leg and the way to
// the client, and one of its own, the pump, the way to the Upstream.
//
// Its methods know two contexts. ctx is that of the request, and what the Policies
// run under. life is the time that the stream has: it ends with ctx, and also when
// the Node asks the stream to go away, a Policy ends it or its client breaks it
// off. It bounds the leg, the reads and the waits, but no message that is with the
// Policies.
type streamed struct {
	*served
	// stop ends the time of the stream, for the cause it is given.
	stop context.CancelCauseFunc

	chunks *stream.Stream
	in     envelopes
	up     *uplink
	down   downlink
	// first is the message of a half-duplex call, which was read before its leg,
	// and half tells that the call is one.
	first []byte
	half  bool
	// bye is the time that the Upstream has for the last message of a stream that a
	// Policy ended behind it, nil in every other case. The pump sets it.
	bye *transport.Goodbye
}

// stream serves a call whose messages stream.
func (v *served) stream(ctx context.Context) {
	v.streams = true
	life, stop := context.WithCancelCause(ctx)
	defer stop(errOver)
	err := v.c.LongLived(snapshot.LongLived{
		Stays: true, Words: true,
		GoAway: func(code string) { stop(errcode.Wrap(code, errAway)) },
	})
	if err != nil {
		v.fail(ctx, err)
		return
	}
	// What a stream has in onRequestBody reads no body, only the metadata
	// (docs/architecture/07-multi-protocol.md "Policies on calls").
	if !v.begin(ctx) || !v.phase(ctx, phase.OnRequestBody) || !v.phase(ctx, phase.OnRoute) {
		return
	}
	chunks, err := v.c.Stream(snapshot.StreamConfig{Always: true, Early: true})
	if err != nil {
		v.fail(ctx, err)
		return
	}
	s := &streamed{
		served: v, stop: stop, chunks: chunks, up: newUplink(),
		in:   v.incoming(),
		down: downlink{h: chunks.Half(stream.ToClient), zips: v.t.zips() && !v.json()},
	}
	s.run(ctx, life)
}

// run serves the call from its first message on. When it returns, nothing uses the
// stream any more, also when it does so with a panic.
func (s *streamed) run(ctx, life context.Context) {
	done := s.reading(life)
	var pumped chan struct{}
	defer func() { s.close(done, pumped) }()
	if s.r.ProtoMajor < 2 {
		// Over HTTP/1.x a request ends before its response begins.
		if err := s.readFirst(life); err != nil {
			s.stopped(ctx, why(life, err))
			return
		}
	}
	pumped = make(chan struct{})
	go s.pump(ctx, life, pumped)
	s.exchange(ctx, life)
}

// close ends what the call still does once its client has an answer or is gone:
// the leg, the reads that done waits for, and the pump, which pumped tells the end
// of, nil for one that never began. What the Upstream still has to read outlasts it.
func (s *streamed) close(done func(), pumped <-chan struct{}) {
	s.stop(errOver)
	s.up.stop()
	done()
	if pumped != nil {
		<-pumped
	}
	s.in.release()
	s.c.Messages(s.chunks.Half(stream.ToUpstream).Count(), s.chunks.Half(stream.ToClient).Count())
	s.chunks.Close()
	if s.bye != nil {
		s.c.Outlast(s.bye)
	}
}

// why returns what ended life, or err while that goes on.
func why(life context.Context, err error) error {
	if cause := context.Cause(life); cause != nil {
		return cause
	}
	return err
}

// readFirst reads the one message that a half-duplex call has.
func (s *streamed) readFirst(life context.Context) error {
	msg, err := s.read(life)
	if errors.Is(err, io.EOF) {
		return errNoMessage()
	}
	if err != nil {
		return err
	}
	if err := s.in.last(); !errors.Is(err, io.EOF) {
		return err
	}
	s.first, s.half = msg, true
	return nil
}

// next returns the next message of the client, valid until Done, and io.EOF after
// the last.
func (s *streamed) next(life context.Context) ([]byte, error) {
	if !s.half {
		return s.read(life)
	}
	msg := s.first
	s.first = nil
	if msg == nil {
		return nil, io.EOF
	}
	return msg, nil
}

// read reads the next message off the request.
func (s *streamed) read(life context.Context) ([]byte, error) {
	size, err := s.in.next()
	if err != nil {
		return nil, err
	}
	h := s.chunks.Half(stream.ToUpstream)
	if size < 0 {
		// It is decompressed as it is read.
		if err := h.Work(life, inflating); err != nil {
			return nil, err
		}
	}
	msg, err := h.Read(life, &s.in, size)
	if size < 0 {
		h.Free(inflating)
	}
	if err != nil || !s.json() {
		return msg, err
	}
	// The Upstream and the Policies get the message, not its text.
	msg, err = h.Make(life, func(to *jsonval.Buffer) error {
		return s.m.request.WriteMessage(to, nil, msg, s.s.limits.MaxChunkBytes)
	})
	return msg, tooLarge(err)
}

// tooLarge returns err, that of a Form, under the code of a chunk over its cap when
// it is one.
func tooLarge(err error) error {
	if errors.Is(err, filter.ErrTooLarge) {
		return &fault{errcode.Wrap(stream.CodeTooLarge, err), detailOf(err)}
	}
	return err
}

// pump passes the messages of the client through their Policies to the Upstream,
// each before it reads the next, and closes pumped at its end. What keeps it from
// going on ends the stream, for the goroutine of the request to say so, and a panic
// does too.
func (s *streamed) pump(ctx, life context.Context, pumped chan<- struct{}) {
	defer close(pumped)
	defer goroutine.Catch(func(f goroutine.Fault) {
		s.stop(errcode.Wrap(codeFault, errPanic))
		s.s.lib.logPanic(ctx, f)
	})
	h := s.chunks.Half(stream.ToUpstream)
	for {
		msg, err := s.next(life)
		switch {
		case errors.Is(err, io.EOF):
			s.up.finish()
			return
		case err != nil:
			if code, _ := errcode.CodeOf(err); code == "" {
				err = broken(err)
			}
			s.stop(err)
			return
		}
		if !s.up.enter() {
			return
		}
		out, end := s.judge(ctx, h, msg)
		if end != nil {
			if out != nil {
				// The Upstream has a little time for the message, in which it first has to
				// find its way there. The client waits for no more than that.
				s.bye, _ = s.up.last(out, func() { s.stop(end) })
			}
			s.stop(end)
			return
		}
		if s.up.send(out) != nil {
			return
		}
		h.Done()
	}
}

// judge passes msg, which the uplink let in, through its Policies.
func (s *streamed) judge(ctx context.Context, h *stream.Half, msg []byte) ([]byte, error) {
	defer s.up.leave()
	return h.Run(ctx, stream.Piece{Data: msg})
}

// exchange runs the leg of the call and gives the client what comes of it.
func (s *streamed) exchange(ctx, life context.Context) {
	o := s.c.Outbound()
	o.Body = &messages{s.up}
	o.Messages = snapshot.Messages{MaxBytes: s.s.limits.MaxChunkBytes, Upload: s.m != nil && s.m.upload, Memory: &s.down}
	u, err := s.s.forward.Forward(life, o)
	switch cause := context.Cause(life); {
	case err == nil && u.Generated == nil && u.Status == http.StatusOK && u.Body != nil:
		s.answer(ctx, life, u)
	case err == nil:
		s.respond(ctx, u)
	case cause != nil && ctx.Err() == nil:
		s.stopped(ctx, cause)
	default:
		s.fail(ctx, err)
	}
}

// stopped answers a stream that err ended before its leg had an answer.
func (s *streamed) stopped(ctx context.Context, err error) {
	switch code, _ := errcode.CodeOf(err); {
	case errors.Is(err, stream.ErrEnd):
		// A Policy ends the stream as if it were complete.
		r := s.c.Refuse(ctx, &filter.Response{Status: http.StatusOK, Body: []byte{}})
		e := s.outcome(&r)
		e.message, e.has = nil, false
		s.conclude(ctx, r, e)
	case code != "":
		s.refuse(ctx, err)
	case s.c.Ended() != "":
		s.refuse(ctx, errcode.Wrap(s.c.Ended(), err))
	case errors.Is(err, context.DeadlineExceeded):
		s.refuse(ctx, errcode.Wrap(codeTimeout, err))
	default:
		s.c.Abort()
	}
}

// ended returns what connect-go ends an answer with whose status is st and whose
// metadata behind the messages is trailer.
func ended(st *field.Status, trailer http.Header) error {
	if st.Code == transcode.OK {
		return nil
	}
	return protocol.Error(st, trailer)
}

// answer gives the client u, the response of an Upstream whose messages stream.
func (s *streamed) answer(ctx, life context.Context, u *snapshot.UpstreamResponse) {
	r, ok := s.c.Respond(ctx, u)
	if !ok {
		return
	}
	e := s.outcome(&r)
	if r.Generated || r.Stream == nil || e.st.Code != transcode.OK {
		s.conclude(ctx, r, e)
		return
	}
	w := s.commit(&r, &e)
	s.s.lib.write(ctx, w, s.t, &answer{stream: func(out *outlet) error {
		if e.st.Code != transcode.OK {
			return ended(&e.st, nil)
		}
		err := errUnsent
		if out.open() == nil {
			s.up.resume()
			err = s.relay(ctx, life, r.Stream, out)
		}
		return s.settle(life, err, u.Trailer, out)
	}})
}

// settle returns what connect-go ends the committed answer of the stream with,
// after err: io.EOF for one that the Upstream ended, whose status is in trailer.
func (s *streamed) settle(life context.Context, err error, trailer http.Header, out *outlet) error {
	if errors.Is(err, io.EOF) {
		st, _ := field.StatusOf(trailer)
		s.c.End(int(st.Code), "")
		maps.Copy(out.trailer(), metadata(trailer))
		return ended(&st, nil)
	}
	err = why(life, err)
	if errors.Is(err, stream.ErrEnd) {
		s.c.End(int(transcode.OK), "")
		return nil
	}
	code := s.endCode(err)
	if code == "" {
		// Nobody is there to read an end.
		s.c.End(int(transcode.Canceled), "")
		s.c.Abort()
		return connect.NewError(connect.CodeCanceled, errOver)
	}
	st := protocol.Refused(s.c.Problem(code).Status, code, detailOf(err))
	s.c.End(int(st.Code), code)
	return ended(&st, nil)
}

// endCode returns the RZ code that a committed stream ends with after err, "" for
// one whose client is gone or takes no more.
func (s *streamed) endCode(err error) string {
	code, _ := errcode.CodeOf(err)
	switch {
	case code != "" || s.c.Ended() != "":
		return s.c.EndCode(err)
	case errors.Is(err, errBroken), errors.Is(err, errUnsent):
		return ""
	case errors.Is(err, context.DeadlineExceeded):
		return codeUpstreamTimeout
	case errors.Is(err, filter.ErrTooLarge):
		return stream.CodeTooLarge
	default:
		return s.c.EndCode(err)
	}
}

// relay passes the messages of body, the response of the Upstream, through their
// Policies to the client, each before it reads the next. It returns io.EOF once
// the Upstream ended the call, and otherwise what ends the stream.
func (s *streamed) relay(ctx, life context.Context, body io.Reader, out *outlet) error {
	h, zips := s.chunks.Half(stream.ToClient), s.t.zips()
	in := envelopes{body: source{r: body}, lib: s.s.lib, gzip: true, up: true}
	defer in.release()
	for {
		size, err := in.next()
		if err != nil {
			return err
		}
		lent, err := s.down.arrived(life, size)
		if err != nil {
			return err
		}
		msg, err := h.ReadLent(life, &in, size, lent)
		if size < 0 {
			h.Free(inflating)
		}
		if err != nil {
			return err
		}
		msg, end := h.Run(ctx, stream.Piece{Data: msg})
		if msg != nil {
			if err := s.deliver(life, h, msg, zips, out); err != nil {
				return err
			}
		}
		if end == nil {
			end = context.Cause(life)
		}
		if end != nil {
			return end
		}
		h.Done()
	}
}

// downlink is the memory of the messages that the Upstream sends. What the transport
// holds of one is reserved together with what relay makes of it, before the Upstream
// sends it, so a stream that waits for one has nothing of it.
type downlink struct {
	h *stream.Half
	// zips tells that the client gets a message compressed.
	zips bool
	// held is what the transport has, and spare what is there for relay.
	held, spare int64
}

var _ snapshot.MessageMemory = (*downlink)(nil)

// errRoom is a message that has to wait for its memory.
var errRoom = errors.New("grpc: no room for a message without a wait")

// Reserve implements snapshot.MessageMemory.
func (d *downlink) Reserve(size, n int64) error {
	spare := jsonval.AllocSize(size, false) + d.lent(size)
	if !d.h.Grab(n + spare) {
		return errRoom
	}
	d.held, d.spare = d.held+n, spare
	return nil
}

// Await implements snapshot.MessageMemory.
func (d *downlink) Await(ctx context.Context, size, n int64) error {
	spare := jsonval.AllocSize(size, false) + d.lent(size)
	if err := d.h.Work(ctx, d.held+n+spare); err != nil {
		return err
	}
	d.held, d.spare = d.held+n, spare
	return nil
}

// Release implements snapshot.MessageMemory.
func (d *downlink) Release(n int64) {
	d.held -= n
	d.h.Free(n)
}

// arrived readies the direction for relay to read a message of size bytes that came, -1
// for one that is compressed, and returns what has to be lent to it.
func (d *downlink) arrived(ctx context.Context, size int64) (lent int64, err error) {
	d.h.Spend(d.spare)
	d.spare = 0
	if size < 0 {
		// It is decompressed as it is read.
		return 0, d.h.Work(ctx, d.held+inflating)
	}
	return d.lent(size), nil
}

// lent returns what the form of a message of size bytes takes that the client gets.
func (d *downlink) lent(size int64) int64 {
	if !d.zips || size < compressFrom {
		return 0
	}
	// The compressed form of a message is no longer than that.
	return jsonval.AllocSize(deflated(size), false)
}

// deliver sends msg to the client in the form that it reads, compressed if it zips and
// that form is long enough.
func (s *streamed) deliver(life context.Context, h *stream.Half, msg []byte, zips bool, out *outlet) error {
	zipped := false
	if s.json() || zips && len(msg) >= compressFrom {
		form, err := h.Make(life, func(to *jsonval.Buffer) (err error) {
			zipped, err = s.write(to, msg, zips)
			return err
		})
		if err != nil {
			return tooLarge(err)
		}
		msg = form
	}
	if out.send(msg, zipped) != nil {
		return errUnsent
	}
	return nil
}

// write writes msg to to as deliver sends it, and reports whether that is compressed.
func (s *streamed) write(to *jsonval.Buffer, msg []byte, zips bool) (zipped bool, err error) {
	limit := s.s.limits.MaxChunkBytes
	switch {
	case !s.json():
		// What was lent to the message is for one array of this size.
		to.Grow(int(deflated(int64(len(msg)))))
		return true, s.s.lib.deflate(to, msg)
	case !zips:
		return false, s.m.reply.WriteText(to, msg, limit)
	}
	var text jsonval.Buffer
	text.Reset(to, 0)
	defer text.Drop()
	if err := s.m.reply.WriteText(&text, msg, limit); err != nil {
		return false, err
	}
	if len(text.Bytes()) < compressFrom {
		to.Append(text.Bytes())
		return false, to.Err()
	}
	return true, s.s.lib.deflate(to, text.Bytes())
}
