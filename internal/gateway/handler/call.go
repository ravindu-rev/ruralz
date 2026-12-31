// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package handler

import (
	"bufio"
	"context"
	"errors"
	"io"
	"net"
	"net/http"
	"slices"
	"sync/atomic"
	"time"

	"github.com/ravindu-rev/ruralz/internal/clock"
	"github.com/ravindu-rev/ruralz/internal/errcode"
	"github.com/ravindu-rev/ruralz/internal/filter"
	"github.com/ravindu-rev/ruralz/internal/gateway/admission"
	"github.com/ravindu-rev/ruralz/internal/gateway/body"
	"github.com/ravindu-rev/ruralz/internal/gateway/executor"
	"github.com/ravindu-rev/ruralz/internal/gateway/retire"
	"github.com/ravindu-rev/ruralz/internal/gateway/snapshot"
	"github.com/ravindu-rev/ruralz/internal/gateway/stream"
	"github.com/ravindu-rev/ruralz/internal/gateway/websocket/handshake"
	"github.com/ravindu-rev/ruralz/internal/phase"
	"github.com/ravindu-rev/ruralz/internal/telemetry/emit"
)

// serveCall hands a matched request to srv, the Server of its protocol, and
// records the request once srv returned. A Server that left without an
// answer is an internal fault, unless the client went away first; a
// committed exchange the ending protocol ended records its end code.
func (st *state) serveCall(ctx context.Context, srv snapshot.Server) {
	st.callIO = newCallIO(st)
	srv.Serve(ctx, &st.call)
	// Nobody asks the Server for anything any more, and what the records of the
	// request say of its header section is what the client sent.
	st.leaveRegistry()
	st.x.Uncover()
	switch {
	case st.abort:
	case st.committed:
		if c := st.endedCode(); c != "" {
			st.code = c
		}
	case st.clientGone():
		st.abort = true
	default:
		st.x.SetGenerated(st.nodeResponse(codeFault))
		st.commitBare(codeFault)
	}
	st.respBytes += st.callIO.w.n.Load()
	st.finish(ctx)
	if st.abort {
		panic(http.ErrAbortHandler)
	}
}

// call implements snapshot.Call over the pooled state it is part of.
type call struct{ st *state }

var _ snapshot.Call = (*call)(nil)

// Request implements snapshot.Call.
func (c *call) Request(ctx context.Context) *http.Request {
	st := c.st
	r := st.r.WithContext(ctx)
	r.Header = st.r.Header.Clone()
	if len(st.connOpts) > 0 {
		r.Header[headerConnection] = st.connOpts
	}
	r.Body = &st.callIO.r
	return r
}

// Writer implements snapshot.Call.
func (c *call) Writer() http.ResponseWriter { return &c.st.callIO.w }

// Exchange implements snapshot.Call.
func (c *call) Exchange() filter.Exchange { return c.st.x.Exchange() }

// SetProtocol implements snapshot.Call.
func (c *call) SetProtocol(v any) { c.st.x.SetProtocol(v) }

// GateBody implements snapshot.Call.
func (c *call) GateBody(ctx context.Context, b []byte) *filter.Response {
	err := c.st.x.GateBody(ctx, b)
	if err == nil {
		return nil
	}
	code := requestCode(err)
	if code == "" {
		code = codeFault
	}
	return c.st.nodeResponse(code)
}

// Unary implements snapshot.Call.
func (c *call) Unary(f snapshot.Forms) {
	c.st.unary = true
	c.st.x.SetForms(f)
}

// GateMessage implements snapshot.Call.
func (c *call) GateMessage(ctx context.Context, m *snapshot.Message) (*filter.Response, bool) {
	c.Unary(m.Forms)
	st := c.st
	err := st.x.GateMessage(ctx, m)
	if err == nil {
		return nil, true
	}
	code := requestCode(err)
	if code == "" {
		code = st.cutShort()
	}
	if code == "" {
		st.abort = true
		return nil, false
	}
	return st.explained(code, err), true
}

// cutShort returns the code of what ended the time of a request whose message was
// still being read: the ending protocol or the request's deadline. It is "" when
// neither did, as when the client left or broke its framing.
func (st *state) cutShort() string {
	if c := st.endedCode(); c != "" {
		return c
	}
	if !st.h.clk.Now().Before(st.deadline) {
		return codeRouteTimeout
	}
	return ""
}

// detailOf returns what err says for the client to read (snapshot.Explained), ""
// for an error that says nothing for it.
func detailOf(err error) string {
	var e snapshot.Explained
	if errors.As(err, &e) {
		return e.Detail()
	}
	return ""
}

// Within implements snapshot.Call.
func (c *call) Within(d time.Duration) {
	st := c.st
	if at := st.start.Add(d); at.Before(st.deadline) {
		st.moveDeadline(d)
	}
}

// StopReading implements snapshot.Call. The read of a body that is at its end
// cannot be in progress, and the deadline would then end the read by which
// net/http waits for the client of an HTTP/1.1 connection to leave.
func (c *call) StopReading() {
	st, b := c.st, &c.st.callIO.r
	if b.stopped.Swap(true) || b.ended.Load() {
		return
	}
	st.rec.Mu.Lock()
	defer st.rec.Mu.Unlock()
	if rc := st.rec.RC; rc != nil && st.rec.Ended == snapshot.EndNone {
		_ = rc.SetReadDeadline(time.Unix(1, 0))
	}
}

// Phase implements snapshot.Call.
func (c *call) Phase(ctx context.Context, ph phase.Phase) *filter.Response {
	return c.st.run.Request(ctx, ph)
}

// Problem implements snapshot.Call.
func (c *call) Problem(code string) *filter.Response { return c.st.nodeResponse(code) }

// Outbound implements snapshot.Call. The mirrors of the Route get a unary call,
// and nothing of a stream or a session. The operations that a session carries have
// an Outbound of their own (sessionOp).
func (c *call) Outbound() *snapshot.Outbound {
	o := c.st.outbound()
	if c.st.unary {
		c.st.withMirrors(o, c.st)
	}
	return o
}

// Respond implements snapshot.Call.
func (c *call) Respond(ctx context.Context, u *snapshot.UpstreamResponse) (snapshot.Reply, bool) {
	st := c.st
	if !u.Live && u.Generated == nil {
		// No Policy has seen anything of what an Upstream answers.
		st.left = nil
	}
	first, selected := st.left == nil, slices.Clone(u.Header[handshake.FieldProtocol])
	st.legOf(u, nil)
	r, ok := c.reply(ctx, st.answered(ctx, u))
	if ok && u.Live {
		if first {
			st.spoke = !slices.Equal(selected, r.Header[handshake.FieldProtocol])
		}
		// What the session does from here on, its leg and its operations, is about the
		// request.
		st.left = r.Header
		st.x.Enter(nil, phase.OnRoute, nil)
	}
	return r, ok
}

// Refuse implements snapshot.Call.
func (c *call) Refuse(ctx context.Context, gen *filter.Response) snapshot.Reply {
	c.st.x.SetGenerated(gen)
	r, _ := c.reply(ctx, executor.ResponseGenerated)
	return r
}

// Fail implements snapshot.Call.
func (c *call) Fail(ctx context.Context, err error) (snapshot.Reply, bool) {
	c.st.legOf(nil, err)
	return c.reply(ctx, c.st.failed(err))
}

// reply runs the response Phases on the client response of kind, unless they have run
// on a header section before it, and returns what they left; false for an aborted
// request, which gets none. The reply of a unary call whose client gets its JSON form
// may not have one any more, now that a Policy changed it, and is refused then. The
// handler closes the response's stream as it ends the request.
func (c *call) reply(ctx context.Context, kind executor.ResponseKind) (snapshot.Reply, bool) {
	st := c.st
	if st.abort {
		return snapshot.Reply{}, false
	}
	if st.left != nil {
		st.carryOver()
	} else {
		st.run.Response(ctx, kind)
	}
	if err := st.x.ReadyReply(); err != nil {
		refused := st.nodeResponse(replyCode(err))
		refused.Detail = detailOf(err)
		st.x.SetGenerated(refused)
	}
	return st.x.Reply(), true
}

// carryOver gives the client response the header fields that the response Phases have
// left of the header section it comes after (streaming.left), unless it has them itself.
// They have run for this one too. The subprotocol is that of the Upstream which has the
// session in the end, unless a Policy decided on it (streaming.spoke), and an error gets
// none, which only a session has.
func (st *state) carryOver() {
	r := st.x.Reply()
	spoken := st.spoke && !r.Generated
	if spoken {
		delete(r.Header, handshake.FieldProtocol)
	}
	for name, lines := range st.left {
		if _, ok := r.Header[name]; ok || !spoken && name == handshake.FieldProtocol {
			continue
		}
		r.Header[name] = lines
	}
}

// replyCode returns the RZ code of a reply that was refused with err.
func replyCode(err error) string {
	if code, _ := errcode.CodeOf(err); code != "" {
		return code
	}
	if code := body.Code(err, body.SideResponse); code != "" {
		return code
	}
	return codeUpstreamReset
}

// Answer implements snapshot.Call.
func (c *call) Answer(ctx context.Context) {
	if !c.st.committed {
		c.st.commit(ctx)
	}
}

// Commit implements snapshot.Call.
func (c *call) Commit(r snapshot.Reply) (end string) {
	st := c.st
	st.wmu.Lock()
	defer st.wmu.Unlock()
	if st.committed {
		return ""
	}
	st.rec.Mu.Lock()
	defer st.rec.Mu.Unlock()
	st.rec.Committed, st.committed = true, true
	hdr := st.w.Header()
	if code := retire.Code(st.rec.Ended); code != "" {
		clear(hdr)
		st.codeHead(hdr, code, st.h.statusOf(code))
		return code
	}
	st.replyHead(hdr, &r, st.h.clk.Now())
	return ""
}

// Ended implements snapshot.Call.
func (c *call) Ended() string { return c.st.endedCode() }

// End implements snapshot.Call.
func (c *call) End(status int, code string) {
	c.st.endStatus, c.st.endSet = status, true
	if code != "" {
		c.st.code = code
	}
}

// Count implements snapshot.Call.
func (c *call) Count(request, response int64) {
	c.st.callIO.r.n.Add(request)
	c.st.callIO.w.n.Add(response)
}

// Outlast implements snapshot.Call.
func (c *call) Outlast(g snapshot.Goodbye) { c.st.outlast(g) }

// Abort implements snapshot.Call.
func (c *call) Abort() { c.st.abort = true }

// LongLived implements snapshot.Call.
func (c *call) LongLived(o snapshot.LongLived) error {
	st := c.st
	if st.going != nil {
		return nil
	}
	if !st.enterShare() {
		return admission.ErrFull
	}
	st.session, st.unmeasured = true, true
	st.toStreamTimeout()
	window := o.WriteTimeout
	if window <= 0 {
		window = WriteWindow
	}
	st.callIO.guard.start(window)
	st.going, st.goAway = make(chan string, 1), o.GoAway
	st.endsInWords(o.Words)
	st.enter(o.Stays)
	return nil
}

// endsInWords says whether the Server ends a committed stream in its protocol's
// words also when the ending protocol ended it, which leaves it the time then.
func (st *state) endsInWords(words bool) {
	st.rec.Mu.Lock()
	defer st.rec.Mu.Unlock()
	st.rec.Words = words
}

// GoingAway implements snapshot.Call.
func (c *call) GoingAway() <-chan string { return c.st.going }

// Stream implements snapshot.Call.
func (c *call) Stream(o snapshot.StreamConfig) (*stream.Stream, error) {
	st := c.st
	if o.Bare {
		return st.x.OpenStream(nil, o.Codec)
	}
	if o.Early {
		chain := st.run.EarlyChunks()
		if chain == nil && !o.Always {
			return nil, nil
		}
		// The messages of the client are the body from here on.
		st.x.FixBody()
		return st.x.OpenStream(chain, o.Codec)
	}
	if !o.Always && !st.run.Subscribed(o.Leg) {
		if o.Scratch {
			return st.x.OpenScratch()
		}
		return nil, nil
	}
	return st.x.OpenStream(st.run.Chunks(o.Leg, nil), o.Codec)
}

// Messages implements snapshot.Call.
func (c *call) Messages(in, out int64) { c.st.messages(in, out) }

// CountAs implements snapshot.Call.
func (c *call) CountAs(protocol int) { c.st.proto = protocol }

// EndCode implements snapshot.Call.
func (c *call) EndCode(err error) string { return c.st.streamCode(err) }

// callIO is the client's side of one served request, the request body and
// the response writer a Server's protocol library works on. It is made per
// request, not pooled, so a library that still holds a part of it once the
// request is over reaches net/http's own refusal and never the bytes of the
// state's next request.
type callIO struct {
	r callBody
	w callWriter
	// guard watches the writes of a session (call.LongLived).
	guard writeGuard
}

// newCallIO returns the client's side of st's request.
func newCallIO(st *state) *callIO {
	t, clk := st.timer(), st.h.clk
	c := &callIO{
		r: callBody{src: st.x.ClientBody(), t: t, clk: clk},
		w: callWriter{st: st, gen: st.gen, w: st.w, rc: http.NewResponseController(st.w), t: t, clk: clk},
	}
	c.guard.clk, c.guard.cut = clk, st.cutWrites
	c.w.guard = &c.guard
	return c
}

// callBody is the request body of a served request: its reads are client
// I/O, outside gateway-added time, and count in the request's bytes.
type callBody struct {
	src io.ReadCloser
	t   emit.Excluder
	clk clock.Clock
	n   atomic.Int64
	// ended is set once the content was read to its end, and stopped once nobody
	// reads on (call.StopReading).
	ended, stopped atomic.Bool
}

// errStopped is the error of a read behind call.StopReading.
var errStopped = errors.New("handler: the request is not read any further")

// Read implements io.Reader.
func (b *callBody) Read(p []byte) (int, error) {
	if b.stopped.Load() {
		return 0, errStopped
	}
	b.t.Enter(b.clk.Now())
	n, err := b.src.Read(p)
	b.t.Leave(b.clk.Now())
	b.n.Add(int64(n))
	if errors.Is(err, io.EOF) {
		b.ended.Store(true)
	}
	return n, err
}

// Close implements io.Closer.
func (b *callBody) Close() error { return b.src.Close() }

// callWriter is the client response writer of a served request: its writes
// are client I/O, outside gateway-added time, and count in the response's
// bytes. A final header section commits the request, so the ending protocol
// sees it, if the Server did not (call.Commit).
type callWriter struct {
	st *state
	// gen is the request's token under st.wmu, which keeps a late writer
	// from committing the state's next request.
	gen uint64
	w   http.ResponseWriter
	rc  *http.ResponseController
	t   emit.Excluder
	clk clock.Clock
	n   atomic.Int64
	// guard bounds each write of a session.
	guard *writeGuard
	// final is set once the final header section was written, or the
	// connection taken over.
	final bool
}

var (
	_ http.ResponseWriter = (*callWriter)(nil)
	_ http.Flusher        = (*callWriter)(nil)
	_ http.Hijacker       = (*callWriter)(nil)
)

// Header implements http.ResponseWriter.
func (w *callWriter) Header() http.Header { return w.w.Header() }

// WriteHeader implements http.ResponseWriter: a 1xx response, but for 101,
// which ends the HTTP exchange, is written at once and leaves the final one
// to come; the first final one commits, and a later one is dropped.
func (w *callWriter) WriteHeader(status int) {
	switch {
	case w.final:
	case status < http.StatusOK && status != http.StatusSwitchingProtocols:
		w.w.WriteHeader(status)
	default:
		w.final = true
		w.commit(status)
		w.w.WriteHeader(status)
	}
}

// Write implements http.ResponseWriter; without a header section it writes
// that of a 200 first.
func (w *callWriter) Write(p []byte) (int, error) {
	w.WriteHeader(http.StatusOK)
	w.guard.begin()
	defer w.guard.end()
	w.t.Enter(w.clk.Now())
	n, err := w.w.Write(p)
	w.t.Leave(w.clk.Now())
	w.n.Add(int64(n))
	return n, err
}

// Flush implements http.Flusher.
func (w *callWriter) Flush() { _ = w.FlushError() }

// FlushError is the Flush http.ResponseController calls: it sends what was
// written to the client, with the header section of a 200 when none was.
func (w *callWriter) FlushError() error {
	w.WriteHeader(http.StatusOK)
	w.guard.begin()
	defer w.guard.end()
	w.t.Enter(w.clk.Now())
	err := w.rc.Flush()
	w.t.Leave(w.clk.Now())
	return err
}

// Hijack implements http.Hijacker: the Server takes the connection over,
// with what was written of the response flushed to it. The ending protocol
// lets go of the connection first, so it never moves a deadline the Server
// set, and from then on only cancels the request's context; the connection
// of a request it already ended is refused with its end code. Each write to
// the connection of a session stays bounded (call.LongLived). The handler
// closes the connection once the Server returned.
func (w *callWriter) Hijack() (net.Conn, *bufio.ReadWriter, error) {
	hj, ok := w.w.(http.Hijacker)
	if !ok {
		return nil, nil, http.ErrNotSupported
	}
	if err := w.st.releaseConn(); err != nil {
		return nil, nil, err
	}
	c, brw, err := hj.Hijack()
	if err != nil {
		return nil, nil, err
	}
	if !w.final {
		w.final = true
		w.commit(http.StatusSwitchingProtocols)
	}
	w.st.takeConn(c)
	g := &guardedConn{Conn: c, guard: w.guard}
	// What the reader holds of the client's bytes stays with it; the writer
	// holds nothing and writes around the guard.
	return g, bufio.NewReadWriter(brw.Reader, bufio.NewWriter(g)), nil
}

// takeConn makes c, the connection the Server took over, the one the handler
// closes and a guard cuts.
func (st *state) takeConn(c net.Conn) {
	st.rec.Mu.Lock()
	defer st.rec.Mu.Unlock()
	st.hijacked = c
}

// releaseConn takes the connection's deadlines from the ending protocol, or
// returns the error of the end that came first.
func (st *state) releaseConn() error {
	st.rec.Mu.Lock()
	defer st.rec.Mu.Unlock()
	if err := retire.EndError(st.rec.Ended); err != nil {
		return err
	}
	st.rec.RC = nil
	return nil
}

// commit commits a Node response with status under the commit locks, unless
// the Server committed one: what a protocol library answers on its own, such
// as 415 for a content type it does not know.
func (w *callWriter) commit(status int) {
	st := w.st
	st.wmu.Lock()
	defer st.wmu.Unlock()
	if st.committed || st.done || st.gen != w.gen {
		return
	}
	st.rec.Mu.Lock()
	defer st.rec.Mu.Unlock()
	st.rec.Committed, st.committed = true, true
	st.status, st.generated, st.fromUpstream = status, true, false
	st.nodeFields(w.w.Header(), w.clk.Now())
}
