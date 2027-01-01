// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package handler

import (
	"context"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http"
	"net/netip"
	"runtime/debug"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/ravindu-rev/ruralz/internal/clock"
	"github.com/ravindu-rev/ruralz/internal/errcode"
	"github.com/ravindu-rev/ruralz/internal/filter"
	"github.com/ravindu-rev/ruralz/internal/gateway/body"
	"github.com/ravindu-rev/ruralz/internal/gateway/composition"
	"github.com/ravindu-rev/ruralz/internal/gateway/exchange"
	"github.com/ravindu-rev/ruralz/internal/gateway/executor"
	"github.com/ravindu-rev/ruralz/internal/gateway/snapshot"
	"github.com/ravindu-rev/ruralz/internal/gateway/tap"
	"github.com/ravindu-rev/ruralz/internal/gateway/upstream"
	"github.com/ravindu-rev/ruralz/internal/gateway/upstream/mirror"
	"github.com/ravindu-rev/ruralz/internal/gateway/websocket/handshake"
	"github.com/ravindu-rev/ruralz/internal/httpfield"
	"github.com/ravindu-rev/ruralz/internal/phase"
	"github.com/ravindu-rev/ruralz/internal/routematch"
	"github.com/ravindu-rev/ruralz/internal/statestore"
	"github.com/ravindu-rev/ruralz/internal/telemetry/catalog"
	"github.com/ravindu-rev/ruralz/internal/telemetry/emit"
	"github.com/ravindu-rev/ruralz/pkg/config/v1alpha1"
)

// state is one request's pooled handler state. It belongs to the request
// goroutine between Get and Put, except what the 103 relay reads under
// wmu and what the ending protocol reaches through rec.
type state struct {
	h *Handler

	// rec is the pinned request the ending protocol acts on, and rc the
	// controller it moves the connection deadlines through; the handler
	// commits under rec.Mu.
	rec snapshot.PinnedRequest
	rc  http.ResponseController

	// wmu orders the 103 relays against the commit and the handler's end:
	// it guards gen, committed and done, and w's header map and writes
	// until commit. gen moves on with every request, so a relay that holds
	// an earlier request's token writes nothing.
	wmu       sync.Mutex
	gen       uint64
	committed bool
	done      bool

	w    http.ResponseWriter
	r    *http.Request
	conn Conn
	// proto is the protocol label index the request is counted under: that of
	// its connection until its response, or its Server, makes it a session's.
	proto int
	// start is the request start on the handler's clock; wallStart the
	// same instant on the wall clock, which dates the socket deadlines.
	start         time.Time
	wallStart     time.Time
	stripe        emit.Stripe
	cancel        context.CancelCauseFunc
	cancelFn      context.CancelFunc
	deadlineTimer clock.Timer

	snap         *snapshot.Snapshot
	view         *snapView
	lis          *snapshot.Listener
	lm           *emit.ListenerMetrics
	x            *exchange.Request
	run          *executor.Run
	route        *snapshot.Route
	decision     emit.Decision
	span         emit.Span
	spanEnded    bool
	tls          filter.ConnTLS
	src          filter.Source
	resp         filter.Response
	deadline     time.Time
	listenerName string
	scheme       string
	path         string
	pathCode     string
	hints        bool
	// prefix is the beginning of the request body, read for a Router that
	// needs the operation in it (readPrefix), and readsCut is set once the
	// client took too long to send it (cutReads); rec.Mu guards readsCut.
	prefix   *body.Prefix
	readsCut bool
	// connOpts are the client's Connection field values, read before the
	// admission strip removes them: they name hop-by-hop fields of the
	// request's trailer section too.
	connOpts []string
	// page has the credentials that the script of a page sent as subprotocols, and
	// pageSize and pageLines what they took of the header section (takeCredentials).
	page      []string
	pageSize  int64
	pageLines int
	// redirect and locHdr hold a redirect Route's answer (st.redirectTo);
	// offer is the offer of the request's first attempt to its Route's
	// mirrors (MirrorAttempt).
	redirect snapshot.RedirectRequest
	locHdr   http.Header
	offer    mirror.Offer

	// The outcome the commit and the copy leave for finish.
	status       int
	code         string
	generated    bool
	fromUpstream bool
	abort        bool
	respBytes    int64
	upstream     string
	endpoint     string
	attempts     int
	stream       io.ReadCloser
	sent         func(b []byte, last bool)
	upTrailer    http.Header
	trailerKeys  []string
	// up is the Excluder the Upstream layer marks its I/O on, and state the
	// one for the State Store round trips of the Policies.
	up, state waitClock
	// reached records that an attempt reached an Upstream (Outbound.Reached).
	reached atomic.Bool
	// opMu guards upstream, endpoint and attempts while the request is a session
	// whose operations run legs at once (sessionOp.Answered).
	opMu sync.Mutex

	// call is the snapshot.Call of a request a Server serves and callIO the
	// client's side of it, nil for any other request. hijacked is the
	// connection the Server took over; endStatus is the status its framing
	// ended with, once endSet.
	call      call
	callIO    *callIO
	hijacked  net.Conn
	endStatus int
	endSet    bool
	// unary is set once the Server said that the request is a unary call, whose
	// reply is read whole on every Route (call.Unary).
	unary bool

	// streaming is what the request holds of a stream or session, and guard
	// watches the writes of a stream the handler sends; the pooled guard keeps
	// its timer. admitFn is admit and goneFn clientGone, each made once.
	streaming
	guard   writeGuard
	admitFn func(status int, h http.Header) bool
	goneFn  func() bool

	// caller is the request an internal request is made for, nil for a
	// client's own, and only the name of the one Route that may answer it.
	// internalFn is internal, made once, and kept holds the credentials of a
	// request whose Route makes internal ones, as they arrived, and outerScheme
	// the scheme, http or https, with which its client sent it as a trusted
	// proxy says, "" where none does. lent holds the credentials an internal
	// request was given, the very values its header section had before a Policy
	// ran.
	caller      *state
	only        string
	internalFn  func(ctx context.Context, q *filter.InternalRequest) (*filter.InternalResponse, error)
	kept, lent  http.Header
	outerScheme string

	// msg is set for a request that is an attempt of a message (Handler.Run).
	msg *message

	buf     []byte
	scratch []byte
	ev      tap.Event
}

// newState returns a state for h; its hooks and its Call are made once.
func newState(h *Handler) *state {
	st := &state{h: h}
	st.cancelFn, st.admitFn, st.goneFn, st.internalFn = st.cancelRoot, st.admit, st.clientGone, st.internal
	st.guard.clk, st.guard.cut = h.clk, st.cutWrites
	st.call.st = st
	return st
}

// cancelRoot cancels the request's root context: the ending protocol's
// rec.Cancel.
func (st *state) cancelRoot() {
	if c := st.cancel; c != nil {
		c(nil)
	}
}

// reset drops everything st holds for the next request, keeping its
// buffers.
func (st *state) reset() {
	st.rec.Committed, st.rec.Words, st.rec.Ended, st.rec.Cancel, st.rec.RC = false, false, snapshot.EndNone, nil, nil
	st.rc = http.ResponseController{}
	st.w, st.r, st.conn, st.start, st.wallStart, st.stripe, st.cancel, st.deadlineTimer = nil, nil, nil, time.Time{}, time.Time{}, 0, nil, nil
	st.snap, st.view, st.lis, st.lm, st.x, st.run, st.route = nil, nil, nil, nil, nil, nil, nil
	st.decision, st.span, st.spanEnded, st.tls, st.src, st.resp = emit.Decision{}, nil, false, filter.ConnTLS{}, filter.Source{}, filter.Response{}
	st.deadline, st.listenerName, st.scheme, st.path, st.pathCode, st.hints, st.connOpts = time.Time{}, "", "", "", "", false, nil
	st.prefix, st.readsCut = nil, false
	st.page, st.pageSize, st.pageLines = nil, 0, 0
	st.redirect, st.offer = snapshot.RedirectRequest{}, mirror.Offer{}
	clear(st.locHdr)
	st.status, st.code, st.generated, st.fromUpstream, st.abort, st.respBytes = 0, "", false, false, false, 0
	st.upstream, st.endpoint, st.attempts, st.stream, st.sent, st.upTrailer = "", "", 0, nil, nil, nil
	st.proto, st.callIO, st.hijacked, st.endStatus, st.endSet, st.unary = 0, nil, nil, 0, false, false
	st.streaming = streaming{}
	st.caller, st.only, st.outerScheme, st.msg = nil, "", "", nil
	clear(st.kept)
	clear(st.lent)
	clear(st.trailerKeys)
	st.trailerKeys = st.trailerKeys[:0]
	st.scratch = st.scratch[:0]
	st.ev = tap.Event{}
}

// serve runs one admitted request.
func (st *state) serve(w http.ResponseWriter, r *http.Request, conn Conn, start time.Time) {
	h := st.h
	ctx, cancel := context.WithCancelCause(r.Context())
	defer cancel(nil)
	st.begin(w, r, conn, start, cancel)
	snap := h.snaps.Pin(st.stripe, &st.rec)
	if snap == nil {
		st.unpublished()
		return
	}
	defer h.snaps.Unpin(snap, st.stripe, &st.rec)
	defer st.release()
	defer st.recoverFault(ctx)
	st.snap = snap
	st.handle(ctx)
}

// begin records what the request knows before it pins a snapshot.
func (st *state) begin(w http.ResponseWriter, r *http.Request, conn Conn, start time.Time, cancel context.CancelCauseFunc) {
	h := st.h
	st.w, st.r, st.conn, st.start, st.cancel = w, r, conn, start, cancel
	st.proto = protoIndex(r)
	st.wallStart = h.wall.Now()
	switch {
	case st.caller != nil:
		st.listenerName, st.stripe = st.caller.listenerName, st.caller.stripe
	case st.msg != nil:
		// A message has no connection whose stripe it could have.
		st.listenerName, st.stripe, st.proto = st.msg.Listener, h.snaps.ConnStripe(), st.msg.proto()
	case conn != nil:
		st.listenerName = conn.Listener()
		// The sequence stands in for an HTTP/2 stream ID, which
		// RequestStripe halves.
		st.stripe = h.snaps.RequestStripe(conn.Stripe(), 2*conn.NextRequest())
	}
	st.rc = *http.NewResponseController(w)
	st.rec.RC, st.rec.Cancel = &st.rc, st.cancelFn
	st.up.own.Reset(start)
	st.state.own.Reset(start)
	st.reached.Store(false)
	st.takeCredentials()
	st.hints = st.caller == nil && r.ProtoAtLeast(1, 1)
	st.wmu.Lock()
	st.gen++
	st.committed, st.done = false, false
	st.wmu.Unlock()
}

// unpublished answers a request that found no published snapshot,
// possible only around shutdown: 503 RZ-RT-016, without an access record
// or /tap event, since no snapshot selects or redacts them.
func (st *state) unpublished() {
	h := st.h
	h.tracer.Decide(st.r.Header, 0, &st.decision)
	until := st.wallStart.Add(AdmissionWindow)
	_ = st.rc.SetWriteDeadline(until)
	_ = st.rc.SetReadDeadline(until)
	h.writeBareProblem(st.w, st.r, codeDrain, &st.decision)
	h.countBare(st.r, st.conn, codeDrain)
}

// release ends the request's use of its pooled parts, before the pin goes:
// no 103 relay writes from now on, the Route deadline timer stops, nobody
// reaches the request's stream or session any more, the connection a Server
// took over and the Upstream body, with a leg that waited for its messages,
// close, the executor run and the exchange return to their pools, and the
// request's in-flight unit leaves the share of long-lived operations.
func (st *state) release() {
	st.wmu.Lock()
	st.done = true
	st.wmu.Unlock()
	if st.deadlineTimer != nil {
		st.deadlineTimer.Stop()
	}
	st.leaveStream()
	if st.hijacked != nil {
		_ = st.hijacked.Close()
		st.hijacked = nil
	}
	if st.stream != nil {
		_ = st.stream.Close()
		st.stream = nil
	}
	if st.run != nil {
		st.run.Release()
		st.run = nil
	}
	if st.x != nil {
		st.h.pool.Put(st.x)
		st.x = nil
	}
	if st.shared {
		st.h.units.LeaveLongLived()
		st.shared = false
	}
}

// recoverFault recovers a fault in request handling outside the Filter
// Chain (docs/architecture/03-data-plane.md "Goroutines"), that of another
// goroutine of the request's Server included (snapshot.Fault): it logs the
// panic with its stack and the trace ID, the requestId the client sees, at
// error, and answers 500 RZ-RT-025 with a problem document when nothing
// was written yet, else aborts with http.ErrAbortHandler, which resets the
// HTTP/2 stream or closes the HTTP/1.1 connection. The response counts in
// the Route (or _unmatched), listener and Node response metrics and for
// the snapshot's Rollout, and ends the server span; onLog, the access record and /tap do not run on state a
// fault left. The deferred release and Unpin that follow free the pooled
// state and the pin, ServeHTTP the in-flight unit. An http.ErrAbortHandler
// panic is the handler's own abort and passes on.
func (st *state) recoverFault(ctx context.Context) {
	v := recover()
	if v == nil {
		return
	}
	var stack []byte
	if f, ok := v.(snapshot.Fault); ok {
		v, stack = f.Value, f.Stack
	}
	if err, ok := v.(error); ok && errors.Is(err, http.ErrAbortHandler) {
		panic(v)
	}
	if stack == nil {
		stack = debug.Stack()
	}
	h := st.h
	h.log.LogAttrs(ctx, slog.LevelError, "request handling panic recovered",
		slog.String(catalog.KeyListener, st.listenerName),
		slog.String(catalog.KeyTraceID, hex.EncodeToString(st.decision.TraceID[:])),
		slog.String(catalog.KeyPanicType, fmt.Sprintf("%T", v)),
		slog.String(catalog.KeyStack, string(stack)))
	committed := !st.commitBare(codeFault)
	status, code := h.statusOf(codeFault), codeFault
	if committed {
		// The stream ends with an error and has no status of its own.
		status = 0
	}
	if st.lm == nil {
		st.lm = h.listenerMetrics(st.conn, nil)
	}
	if status != 0 {
		rm := &h.noop.route
		switch {
		case st.route != nil && st.route.Metrics != nil:
			rm = st.route.Metrics
		case st.view != nil:
			rm = st.view.unmatched
		}
		rm.Requests.Inc(st.stripe, status)
		st.lm.Requests.Inc(st.stripe, st.proto, status, emit.OriginNode)
		st.snap.Rollout.Observe(st.stripe, status, false)
	}
	h.node.NodeResponses.Inc(st.stripe, code)
	if st.span != nil && !st.spanEnded {
		st.spanEnded = true
		st.span.End(status, code, "")
	}
	if st.msg != nil {
		st.msg.settle(status, code)
	}
	if committed {
		panic(http.ErrAbortHandler)
	}
}

// listenerMetrics returns the handles of l, else of the connection's
// listener at accept, else no-op handles.
func (h *Handler) listenerMetrics(conn Conn, l *snapshot.Listener) *emit.ListenerMetrics {
	if l != nil && l.Metrics != nil {
		return l.Metrics
	}
	if conn != nil {
		if m := conn.Metrics(); m != nil {
			return m
		}
	}
	return &h.noop.listener
}

// handle runs the request on its pinned snapshot: request hardening, which is
// done before anything reads the header section, the trace decision and server
// span, the admission deadlines, the Router and the matched Route.
func (st *state) handle(ctx context.Context) {
	h, r, snap := st.h, st.r, st.snap
	if c := st.caller; c != nil {
		st.view = c.view
	} else {
		st.view = h.viewOf(snap)
	}
	st.arrived()
	st.lm.Active.Add(st.stripe, 1)
	defer st.lm.Active.Add(st.stripe, -1)
	st.target()
	refusal := st.harden()

	st.decide()
	sctx, span := st.startSpan(ctx)
	st.span = span
	if !st.extendDeadlines(st.start.Add(AdmissionWindow)) {
		st.ended(sctx)
		return
	}

	st.src = st.source()
	x := h.pool.Get()
	st.x = x
	begin := exchange.Start{
		TraceID: st.decision.TraceID, Time: st.start, Listener: st.listenerName, Scheme: st.scheme,
		Path: st.path, Source: st.src, TLS: st.connTLS(), Identity: st.known(), Stripe: st.stripe, Limits: snap.Gateway.Limits,
		Made: st.caller != nil, StateClock: &st.state,
	}
	if !begin.Made {
		begin.Internal = st.internalFn
	}
	x.Begin(r, &begin)
	st.up.gw, st.state.gw = x.Timer(), x.Timer()
	if refusal != "" {
		st.preRouting(sctx, refusal)
		return
	}
	// A Connection field names the fields present now, so the end-to-end
	// fields it lists go before any Policy can set one of them for the
	// Upstream; the fixed hop-by-hop fields go at leg build. Its values
	// stay for the trailer section, whose fields it names too (forward).
	st.connOpts = r.Header["Connection"]
	httpfield.StripConnectionOptions(r.Header)

	router := snap.Routers[st.listenerName]
	if router == nil {
		st.preRouting(sctx, codeNoRoute)
		return
	}
	_, mspan := h.tracer.StartRouteMatch(sctx)
	res, refused := st.match(sctx, router)
	routeName := unmatchedRoute
	if res.Err == nil && res.Route >= 0 && int(res.Route) < len(snap.Routes) {
		routeName = snap.Routes[res.Route].Name
	}
	mspan.SetAttr(catalog.AttrRoute, slog.StringValue(routeName))
	switch {
	case st.abort:
		mspan.End(0, "", "")
		st.finish(sctx)
		panic(http.ErrAbortHandler)
	case refused != nil:
		mspan.End(0, refused.Code, "")
		st.beforeRouting(sctx, refused)
		return
	case res.Err != nil:
		mspan.End(0, codeWhen, "")
		st.preRouting(sctx, codeWhen)
		return
	case res.Route < 0 || int(res.Route) >= len(snap.Routes):
		mspan.End(0, codeNoRoute, "")
		st.preRouting(sctx, codeNoRoute)
		return
	}
	mspan.End(0, "", "")
	rt := snap.Routes[res.Route]
	x.SetRoute(rt, res.Params)
	span.SetAttr(catalog.AttrRoute, slog.StringValue(rt.Name))
	st.proxy(sctx, rt)
}

// arrived finds what the request came to in the pinned snapshot, its listener or,
// for a message, its event source, with the metric handles of that, and its scheme.
func (st *state) arrived() {
	st.lis = listenerOf(st.snap, st.listenerName)
	st.lm = st.h.listenerMetrics(st.conn, st.lis)
	if st.msg != nil {
		st.brought()
		return
	}
	st.scheme = "http"
	if st.r.TLS != nil || (st.lis != nil && st.lis.Protocol == v1alpha1.ListenerProtocolHTTPS) {
		st.scheme = "https"
	}
}

// target sets the path of the request, and why it is refused for it, if it is.
func (st *state) target() {
	if m := st.msg; m != nil {
		st.path, st.pathCode = m.path, m.pathCode
		return
	}
	st.path, st.pathCode = normalizePath(st.r)
}

// startSpan starts the span of the request: that of a server, or for a message that
// of a consumer (docs/architecture/10-observability.md "Span model").
func (st *state) startSpan(ctx context.Context) (context.Context, emit.Span) {
	if st.msg != nil {
		return st.h.tracer.StartMessage(ctx, &st.decision, st.messageAttrs())
	}
	r := st.r
	return st.h.tracer.StartServer(ctx, &st.decision, r.Method, emit.ServerAttrs{
		Listener: st.listenerName, Scheme: st.scheme, Host: r.Host, Path: routematch.RequestPath(r.URL),
		UserAgent: r.Header.Get("User-Agent"), Protocol: protoLabel(st.proto), Port: listenerPort(st.lis),
	})
}

// listenerPort returns the listener's port, 0 when unknown.
func listenerPort(l *snapshot.Listener) int {
	if l == nil {
		return 0
	}
	return l.Port
}

// normalizePath returns the one normalized path of r
// (routematch.NormalizePath) or, when request hardening refuses it, the
// escaped path as received with the refusal's code: RZ-RT-017, or
// RZ-RT-001 for the asterisk form.
func normalizePath(r *http.Request) (path, code string) {
	raw := routematch.RequestPath(r.URL)
	p, err := routematch.NormalizePath(raw)
	if err != nil {
		code, _ = errcode.CodeOf(err)
		if code == "" {
			code = codeRejected
		}
		return raw, code
	}
	return p, ""
}

// source returns the client address after trusted-proxy and PROXY v2
// handling (internal/clientaddr) with the snapshot's trusted proxies; an
// internal request has that of the request it is made for, and a message that of
// its device, if it came from one.
func (st *state) source() filter.Source {
	if c := st.caller; c != nil {
		return c.src
	}
	if st.msg != nil {
		return st.msg.source()
	}
	var peer netip.AddrPort
	if st.conn != nil {
		peer = st.conn.Peer()
	} else if ap, err := netip.ParseAddrPort(st.r.RemoteAddr); err == nil {
		peer = ap
	}
	res := st.view.trusted.Resolve(peer, st.r.Header)
	return filter.Source{IP: res.IP, Port: res.Port, Peer: res.Peer, FromHeader: res.FromHeader(), PeerTrusted: res.PeerTrusted}
}

// connTLS returns the request's TLS state, nil on cleartext.
func (st *state) connTLS() *filter.ConnTLS {
	if st.r.TLS == nil {
		return nil
	}
	if st.msg != nil {
		return st.msg.Device.TLS
	}
	st.tls = filter.ConnTLS{State: st.r.TLS}
	if c := st.conn; c != nil {
		st.tls.ClientCertRequested, st.tls.Cache = c.ClientCertRequested(), c.Cache()
	}
	return &st.tls
}

// extendDeadlines moves the connection's body read and response write
// deadlines to t, an instant on the handler's clock, under rec.Mu, unless
// the ending protocol already ended the request (it moved them itself);
// false then. The deadlines are socket deadlines the Go runtime enforces,
// so they are dated on the wall clock: t's distance from the request
// start, from the request's wall-clock start.
func (st *state) extendDeadlines(t time.Time) bool {
	st.rec.Mu.Lock()
	defer st.rec.Mu.Unlock()
	if st.endReason() != snapshot.EndNone {
		return false
	}
	wt := st.wallStart.Add(t.Sub(st.start))
	// A writer without deadlines (http.ErrNotSupported) is served without
	// them.
	if st.callIO == nil || !st.callIO.r.stopped.Load() {
		_ = st.rc.SetReadDeadline(wt)
	}
	_ = st.rc.SetWriteDeadline(wt)
	return true
}

// ended answers a request the ending protocol ended before any work, such
// as one that pinned after the Drain deadline: 503 with the end code.
func (st *state) ended(ctx context.Context) {
	st.src = st.source()
	x := st.h.pool.Get()
	st.x = x
	x.Begin(st.r, &exchange.Start{
		TraceID: st.decision.TraceID, Time: st.start, Listener: st.listenerName, Scheme: st.scheme,
		Path: st.path, Source: st.src, Identity: st.known(), Stripe: st.stripe, Limits: st.snap.Gateway.Limits,
	})
	code := st.endCode()
	x.SetGenerated(st.nodeResponse(code))
	st.commitBare(code)
	st.finish(ctx)
}

// endCode returns the code of the end reason the ending protocol set.
func (st *state) endCode() string {
	if c := st.endedCode(); c != "" {
		return c
	}
	return codeDrain
}

// endReason returns why the ending protocol ended the request, EndNone while
// it has not; the caller holds rec.Mu. An internal request is not pinned
// itself: it ends with the request it is made for, whose pin holds the
// snapshot for both.
func (st *state) endReason() snapshot.EndReason {
	c := st.caller
	if c == nil {
		return st.rec.Ended
	}
	c.rec.Mu.Lock()
	defer c.rec.Mu.Unlock()
	return c.rec.Ended
}

// preRouting answers a request before or at routing with the problem document of
// code: RZ-RT-001, RZ-RT-002, RZ-RT-006 or RZ-RT-017 (beforeRouting).
func (st *state) preRouting(ctx context.Context, code string) {
	st.beforeRouting(ctx, st.nodeResponse(code))
}

// bareConn is the client connection of an answer before routing. The limiter gives
// the client time for the rest of its request. A client whose time was over already
// gets no more of it: where its reads were cut off, or the ending protocol ended its
// request, the deadlines stay as they were set then.
type bareConn struct{ st *state }

// SetReadDeadline implements admission.Conn.
func (c bareConn) SetReadDeadline(t time.Time) error {
	st := c.st
	st.rec.Mu.Lock()
	defer st.rec.Mu.Unlock()
	if st.readsCut || st.rec.Ended != snapshot.EndNone {
		return nil
	}
	return st.rc.SetReadDeadline(t)
}

// SetWriteDeadline implements admission.Conn.
func (c bareConn) SetWriteDeadline(t time.Time) error {
	st := c.st
	st.rec.Mu.Lock()
	defer st.rec.Mu.Unlock()
	if st.rec.Ended != snapshot.EndNone {
		return nil
	}
	return st.rc.SetWriteDeadline(t)
}

// Flush implements admission.Conn.
func (c bareConn) Flush() error { return c.st.rc.Flush() }

// beforeRouting answers a request that has no Route with gen, which without
// content is the problem document of its code, and for a call, whatever its content,
// the code in the words of its protocol. No Filter Chain runs; the response
// gets a 5 s write deadline through the pre-routing limiter, which aborts the
// request without writing past its bound, and the request still gets an access
// record, selected by the snapshot's accessLog.when, and a /tap event. The answer
// to an internal request and that to a message go to no client, so nothing bounds
// its write.
func (st *state) beforeRouting(ctx context.Context, gen *filter.Response) {
	st.x.SetGenerated(gen)
	commit := func() { st.commit(ctx) }
	if _, call := st.callOf(); len(gen.Body) == 0 || call && gen.Code != "" {
		code, status := gen.Code, gen.Status
		commit = func() { st.commitBareStatus(code, status) }
	}
	if st.caller != nil || st.msg != nil {
		commit()
	} else {
		st.h.pre.Do(bareConn{st}, commit)
	}
	st.finish(ctx)
}

// nodeResponse returns the Node-generated response with code at its
// status, in st's memory (SetGenerated copies it).
func (st *state) nodeResponse(code string) *filter.Response {
	st.resp = filter.Response{Status: st.h.statusOf(code), Code: code}
	return &st.resp
}

// proxy runs a matched Route: the Route deadline, then the dispatch on what
// the Route serves (docs/architecture/07-multi-protocol.md "One listener,
// dispatch after the match"), a Server of its protocol or an HTTP exchange:
// the request Phases, the request body, the Forwarder, the response Phases,
// the commit and onLog.
func (st *state) proxy(ctx context.Context, rt *snapshot.Route) {
	h, x := st.h, st.x
	st.route = rt
	if passesOperations(rt) {
		st.proto = emit.ProtoGraphQL
	}
	st.deadline = st.start.Add(rt.Timeout)
	if c := st.caller; c != nil && c.deadline.Before(st.deadline) {
		st.deadline = c.deadline
	}
	st.armDeadline(rt.Timeout)
	if !st.extendDeadlines(st.deadline.Add(RouteGrace)) {
		st.respondEnded(ctx)
		return
	}
	if rt.Internal != nil {
		st.keep(rt.Internal.Keep)
	}
	if st.caller != nil {
		st.lend()
	}
	st.run = h.exec.Begin(x, &rt.Chain, storeOf(st.snap))
	// A request the Route serves in no way is rejected after the match and
	// before onRequestHeaders; the response Phases run on it as on any
	// generated response.
	var gen *filter.Response
	switch upgrade := upgradesToWebSocket(st.r); {
	case unserved(rt):
		gen = st.nodeResponse(codeFault)
	case upgrade && rt.Upgrade != nil:
		x.SetUpgrade(st.page)
		st.serveCall(ctx, rt.Upgrade)
		return
	case upgrade:
		gen = st.nodeResponse(codeWebSocket)
	case rt.Protocol == v1alpha1.UpstreamProtocolWebSocket:
		gen = st.upgradeRequired()
	case rt.Calls != nil:
		st.serveCall(ctx, rt.Calls)
		return
	default:
		gen = st.requestPhases(ctx, rt)
	}
	kind := executor.ResponseGenerated
	switch {
	case st.abort:
	case gen != nil:
		x.SetGenerated(gen)
	default:
		kind = st.forward(ctx, rt)
	}
	if !st.abort {
		st.run.Response(ctx, kind)
		st.commit(ctx)
	}
	st.finish(ctx)
	if st.abort {
		panic(http.ErrAbortHandler)
	}
}

// passesOperations reports a Route on which clients send GraphQL operations,
// whose requests, refused ones too, count under the protocol graphql
// (docs/architecture/10-observability.md "Naming and label rules"). The
// clients of a Route with a fixed operation speak plain HTTP.
func passesOperations(rt *snapshot.Route) bool {
	return rt.Protocol == v1alpha1.UpstreamProtocolGraphQL && rt.Decoder != nil
}

// unserved reports a Route whose Upstream protocol the Node has nothing to
// serve with. The serve check refuses such a Revision with RZ-CFG-040, so a
// snapshot that holds one is a fault, not a client error.
func unserved(rt *snapshot.Route) bool {
	switch rt.Protocol {
	case "", v1alpha1.UpstreamProtocolHTTP:
		return false
	case v1alpha1.UpstreamProtocolGraphQL:
		// A fixed operation is the Bundle's, so its Route has a Forwarder and
		// nothing to decode.
		return rt.Decoder == nil && rt.Upgrade == nil && rt.Forward == nil
	case v1alpha1.UpstreamProtocolKafka, v1alpha1.UpstreamProtocolNATS, v1alpha1.UpstreamProtocolMQTT:
		// The client speaks plain HTTP, and each request of it becomes a
		// message.
		return rt.Forward == nil
	default:
		return rt.Decoder == nil && rt.Transcoder == nil && rt.Upgrade == nil && rt.Calls == nil
	}
}

// upgradeRequired returns the 426 RZ-RT-030 of a plain request on a Route
// that serves WebSocket sessions only. It names the protocol in Upgrade, but
// for an HTTP/2 or later client, to which that connection-specific field may
// not be sent (RFC 9110 section 15.5.22; RFC 9113 section 8.2.2).
func (st *state) upgradeRequired() *filter.Response {
	gen := st.nodeResponse(codeUpgradeRequired)
	if st.r.ProtoMajor == 1 {
		gen.Header = http.Header{headerConnection: {headerUpgrade}, headerUpgrade: {webSocketProtocol}}
	}
	return gen
}

// requestPhases runs the request Phases of a matched Route and returns the
// response one of them generated, nil to forward: onRequestHeaders, then,
// on a redirect Route, the redirect, which answers there, so
// authentication and Rate Limits still apply and no body is read
// (docs/architecture/09-traffic-management-and-resilience.md "Redirects");
// otherwise the request body, the Route's Decoder, which reads the request
// for every Policy that follows or refuses it, and tells one that asks for a
// stream, so a full share of long-lived operations refuses that before a
// Policy reserves for it, onRequestBody, the Route's Transcoder, which makes a
// call of the request as these Policies left it or refuses it, and onRoute,
// unless the request aborted.
func (st *state) requestPhases(ctx context.Context, rt *snapshot.Route) *filter.Response {
	if gen := st.run.Request(ctx, phase.OnRequestHeaders); gen != nil {
		return gen
	}
	if rt.Redirect != nil {
		return st.redirectTo(rt.Redirect)
	}
	if gen := st.prepareBody(ctx); gen != nil || st.abort {
		return gen
	}
	if gen := st.checkOperation(rt); gen != nil {
		return gen
	}
	if rt.Decoder != nil {
		st.x.Enter(nil, phase.OnRequestBody, nil)
		v, refused := rt.Decoder.Decode(ctx, st.x.Exchange())
		st.x.SetProtocol(v)
		if refused != nil {
			return refused
		}
		if s, ok := v.(snapshot.Streamed); ok && s.Streamed() {
			if !st.enterShare() {
				return st.nodeResponse(codeFull)
			}
			st.toStreamTimeout()
		}
	}
	if gen := st.run.Request(ctx, phase.OnRequestBody); gen != nil || st.abort {
		return gen
	}
	if rt.Transcoder != nil {
		if err := rt.Transcoder.Transcode(ctx, st.x.Outbound()); err != nil {
			code := requestCode(err)
			if code == "" {
				code = codeFault
			}
			return st.explained(code, err)
		}
	}
	return st.run.Request(ctx, phase.OnRoute)
}

// explained returns the Node-generated response with code that says what err does
// for the client to read (detailOf).
func (st *state) explained(code string, err error) *filter.Response {
	gen := st.nodeResponse(code)
	gen.Detail = detailOf(err)
	return gen
}

// respondEnded answers a matched request the ending protocol ended before
// its Route work started.
func (st *state) respondEnded(ctx context.Context) {
	code := st.endCode()
	st.x.SetGenerated(st.nodeResponse(code))
	st.commitBare(code)
	st.finish(ctx)
}

// armDeadline cancels the request's root context with
// context.DeadlineExceeded once its Route timeout has passed from the
// request start, on the handler's clock: State Store calls, legs and body
// reads end then, and an Upstream attempt cut by it counts as timed out.
func (st *state) armDeadline(timeout time.Duration) {
	if timeout <= 0 {
		return
	}
	cancel := st.cancel
	if !st.h.clk.Now().Before(st.deadline) {
		cancel(context.DeadlineExceeded)
		return
	}
	st.deadlineTimer = st.h.clk.AfterFuncAt(st.deadline, func() { cancel(context.DeadlineExceeded) })
}

// storeOf returns the snapshot's main State Store, nil without one.
func storeOf(s *snapshot.Snapshot) statestore.Store {
	if s.StateStore == nil {
		return nil
	}
	return s.StateStore.Store()
}

// takeCredentials takes the credentials that the script of a page sends as
// subprotocols out of the header section, before anything reads it: out of any
// request, so that no match, Policy, log, /tap event or Upstream sees one. Only
// the auth Policies of a handshake get them
// (docs/architecture/08-security-and-identity.md "Credentials of a page that
// opens a WebSocket"). What they took of the section still counts in its limits
// (harden).
func (st *state) takeCredentials() {
	h := st.r.Header
	if len(h[handshake.FieldProtocol]) == 0 {
		return
	}
	size, lines := fieldSize(handshake.FieldProtocol, h[handshake.FieldProtocol])
	if st.page = handshake.TakeCredentials(h); len(st.page) == 0 {
		return
	}
	left, leftLines := fieldSize(handshake.FieldProtocol, h[handshake.FieldProtocol])
	st.pageSize, st.pageLines = size-left, lines-leftLines
}

// upgradesToWebSocket reports whether r asks for a WebSocket upgrade: an
// Upgrade field listing the websocket token, in any case, on HTTP/1.1. The
// field of an HTTP/1.0 request is ignored (RFC 9110 section 7.8), and later
// versions have no upgrade.
func upgradesToWebSocket(r *http.Request) bool {
	if r.ProtoMajor != 1 || r.ProtoMinor < 1 {
		return false
	}
	for _, v := range r.Header[headerUpgrade] {
		for v != "" {
			var tok string
			tok, v, _ = strings.Cut(v, ",")
			tok = strings.TrimSpace(tok)
			if i := strings.IndexByte(tok, '/'); i >= 0 {
				tok = tok[:i]
			}
			if strings.EqualFold(tok, webSocketProtocol) {
				return true
			}
		}
	}
	return false
}

// prepareBody sets the request body up after onRequestHeaders
// (exchange.Request.PrepareBody): a gated body is read whole now, as
// client I/O outside gateway-added time. A declared or read body over
// limits.maxRequestBodyBytes is 413 RZ-RT-003, a spent buffer budget
// 503 RZ-RT-004 and a body that is not the strict JSON its Route reads 400
// RZ-RT-028; a body that cannot be read (the client went away, its
// read deadline passed, its framing broke) leaves nothing to answer, so
// the request aborts.
func (st *state) prepareBody(ctx context.Context) *filter.Response {
	err := st.readBody(ctx)
	if err == nil {
		return nil
	}
	if code := requestCode(err); code != "" {
		return st.nodeResponse(code)
	}
	st.abort = true
	return nil
}

// readBody is the part of prepareBody that gets the body. The value of a message is
// in memory and has its room there already, so it is read where it is.
func (st *state) readBody(ctx context.Context) error {
	x := st.x
	switch {
	case st.msg != nil:
		return x.LendBody(st.msg.Value)
	case !x.ReadsWhole():
		return x.PrepareBody(ctx)
	}
	x.Timer().Enter(st.h.clk.Now())
	err := x.PrepareBody(ctx)
	x.Timer().Leave(st.h.clk.Now())
	return err
}

// requestCode returns the RZ code of a request body that was refused with
// err, "" for one that could not be read.
func requestCode(err error) string {
	if code, _ := errcode.CodeOf(err); code != "" {
		return code
	}
	return body.Code(err, body.SideRequest)
}

// outbound returns the input of the request's legs, without what only an
// HTTP exchange hands on: the client's trailers, the 103 relay and the
// admission of an event stream; and without the mirrors (withMirrors).
func (st *state) outbound() *snapshot.Outbound {
	o := st.x.Outbound()
	o.Trace, o.Deadline, o.Hooks, o.Via = &st.decision, st.deadline, st.run, viaEntry(st.r)
	o.Excluder, o.Reached, o.Gone = &st.up, &st.reached, st.goneFn
	o.Messages.MaxBytes = st.snap.Gateway.Limits.MaxResponseBodyBytes
	if st.caller != nil {
		// The Node itself reads the response, and the credentials the request
		// carries are for the Policies that ran.
		o.Readable, o.Withheld = true, st.withheld()
	}
	if m := st.msg; m != nil {
		// It came over no hop of HTTP, and from a broker by way of no client.
		o.Via, o.Unforwarded, o.Taken = "", m.Device == nil, &m.taken
	}
	return o
}

// withMirrors has o, the input of a leg, offer the leg's first attempt to the
// mirrors of the Route through sink, if it has any.
func (st *state) withMirrors(o *snapshot.Outbound, sink snapshot.MirrorSink) {
	if len(st.route.Mirrors) > 0 && st.h.mirror != nil {
		o.Mirror = sink
	}
}

// forward runs the Route's Forwarder after the request Phases and makes
// its outcome the client response onResponse runs on; it returns the kind
// of that response. A Route that forwards nothing is an MCP Server, whose
// ai.mcp Policy answers every request it runs on, so one that gets here is one
// that the Policy's when keeps from the server: 403. On any other Route it is a
// fault.
func (st *state) forward(ctx context.Context, rt *snapshot.Route) executor.ResponseKind {
	x := st.x
	if rt.Forward == nil {
		res := st.nodeResponse(codeFault)
		if rt.Internal != nil {
			res.Status, res.Code = http.StatusForbidden, codeUnserved
		}
		x.SetGenerated(res)
		return executor.ResponseGenerated
	}
	o := st.outbound()
	if len(st.r.Trailer) > 0 {
		// The client's Connection field named hop-by-hop fields of the
		// whole request (RFC 9110 section 7.6.1), so a trailer field it
		// names is no more forwarded than a header field. The names go
		// before any leg declares the trailer section, and a gated body
		// was read whole already, so net/http adds none of them back that
		// a leg would forward.
		httpfield.StripNamed(st.r.Trailer, st.connOpts)
		o.Trailer = st.r.Trailer
	}
	if !snapshot.Composes(rt.Forward) && st.msg == nil {
		// Only the one leg of a Route with upstreams relays 103s, asks
		// whether its event stream is admitted, and tells that it reads that
		// whole: all are about the response the client gets, that of a
		// composition step or a subgraph is not, and nobody gets one to a message.
		if st.hints {
			o.Hints = st
		}
		o.Admit, o.Gates = st.admitFn, x
	}
	if !st.shared {
		// No mirror gets what the Decoder found to be a stream.
		st.withMirrors(o, st)
	}
	// The Forwarder reads the request as the last request Phase has it, whichever
	// Policy ran last.
	x.Enter(nil, phase.OnRoute, nil)
	u, err := rt.Forward.Forward(ctx, o)
	st.legOf(u, err)
	if x.RequestBody().Exceeded() {
		// The streamed body passed its limit while a leg sent it: 413
		// before commit (docs/architecture/03-data-plane.md "Streaming").
		if u != nil && u.Body != nil {
			_ = u.Body.Close()
		}
		x.SetGenerated(st.nodeResponse(codeBodyTooLarge))
		return executor.ResponseGenerated
	}
	if x.RequestBody().Broken() {
		// Reading the streamed body failed while a leg sent it: its
		// framing broke, it ended short of its declared length or its
		// read deadline passed. No Upstream failed and the client's
		// request cannot be read to its end, so nothing is answered:
		// the request aborts, which resets the HTTP/2 stream or closes
		// the HTTP/1.1 connection, as for a gated body that cannot be
		// read (prepareBody).
		if u != nil && u.Body != nil {
			_ = u.Body.Close()
		}
		st.abort = true
		return executor.ResponseGenerated
	}
	if err != nil {
		return st.failed(err)
	}
	return st.answered(ctx, u)
}

// failed makes the Node-generated response of a failed leg's error the
// client response, and returns its kind; it aborts the request of a client
// that went away instead.
func (st *state) failed(err error) executor.ResponseKind {
	if st.clientGone() {
		st.abort = true
		return executor.ResponseGenerated
	}
	if st.msg != nil {
		st.msg.failed(err)
	}
	code, _ := errcode.CodeOf(err)
	if code == "" {
		code = codeFault
	}
	gen := st.nodeResponse(code)
	var le *upstream.LegError
	if errors.As(err, &le) {
		gen.Detail = le.Detail
	}
	st.x.SetGenerated(gen)
	return kindOf(code)
}

// answered makes u, what the request's leg returned, the client response,
// reading its body whole on a Route that gates it, and returns the kind of
// that response. A stream the Node has no room for, a stream a closed Policy
// cannot read and a failed gate are answered in u's place; the request of a
// client that went away meanwhile aborts. What follows the header section of a
// subscription or a session is no body to gate (snapshot.UpstreamResponse.Live), and
// the answer to a message goes to no client (absorb).
func (st *state) answered(ctx context.Context, u *snapshot.UpstreamResponse) executor.ResponseKind {
	x := st.x
	st.stream, st.sent, st.leg = u.Body, u.Sent, u.Leg
	if st.msg != nil {
		return st.absorb(ctx, u)
	}
	if u.Generated != nil {
		if st.clientGone() {
			st.abort = true
			return executor.ResponseGenerated
		}
		x.SetResponse(u)
		return kindOf(u.Generated.Code)
	}
	streamed := st.streamed(u)
	if streamed {
		if gen := st.openStream(ctx, u); gen != nil {
			// The exchange learns of the Upstream's response all the same: it
			// may have changed what the Response Cache holds.
			x.SetResponse(u)
			x.SetGenerated(gen)
			return kindOf(gen.Code)
		}
	}
	x.SetResponse(u)
	st.stream, st.upTrailer = u.Body, u.Trailer
	switch {
	case u.Live:
		return executor.ResponseLive
	case !st.gates(u, streamed):
		return executor.ResponseUpstream
	}
	err := x.GateResponse(ctx)
	st.endChunks()
	if err == nil {
		return executor.ResponseUpstream
	}
	code := st.gateCode(ctx, err)
	if code == "" {
		st.abort = true
		return executor.ResponseGenerated
	}
	st.upTrailer = nil
	x.SetGenerated(st.explained(code, err))
	return kindOf(code)
}

// gates reports whether u, the response of the request's leg, a stream of messages
// or not, is read whole before the response Phases run: where a Policy of the
// Route reads it so, for an internal request, whose caller gets it whole, for a
// unary call, whose reply is one message, that of a transcoded request included,
// which may have no form in the client's protocol, and for a client that gets a
// GraphQL result in an event stream alone (replyEvents). One that is only the
// beginning of something never is.
func (st *state) gates(u *snapshot.UpstreamResponse, streamed bool) bool {
	switch {
	case u.Live:
		return false
	case st.caller != nil, st.unary, st.route.Body.ResponseGate, st.route.Transcoder != nil:
		return true
	case streamed:
		return false
	default:
		return st.route.Body.DocumentGate || bodyAllowed(st.r.Method, u.Status) && st.eventsAlone(false)
	}
}

// redirectTo returns a redirect Route's answer, the response onResponse
// runs on: the redirect status with the Location r builds from the
// request (docs/architecture/09-traffic-management-and-resilience.md
// "Redirects") and no content. A Location r cannot build, a
// locationExpression that failed at runtime or built no valid Location,
// is 500 RZ-RT-027: a redirect without a Location.
func (st *state) redirectTo(r snapshot.Redirector) *filter.Response {
	st.redirect = snapshot.RedirectRequest{
		Scheme: st.scheme, Host: st.r.Host, Path: st.path, RawQuery: st.r.URL.RawQuery, Vars: st.x.Exchange().Vars(),
	}
	loc, err := r.Location(&st.redirect)
	if err != nil {
		return st.nodeResponse(codeRedirectLocation)
	}
	if st.locHdr == nil {
		st.locHdr = make(http.Header, 1)
	}
	// The value slice is the response's own: the client header section
	// and the exchange keep it past this request's state.
	st.locHdr[headerLocation] = []string{loc}
	st.resp = filter.Response{Status: r.Status(), Header: st.locHdr, Body: []byte{}}
	return &st.resp
}

// MirrorAttempt implements snapshot.MirrorSink: the first attempt of the
// Route's upstreams leg, after its onUpstreamRequest Policies, goes to the
// Node's mirror Runner with the request's snapshot, Base variables, Route
// deadline and stripe, on the request's goroutine; the Runner never blocks
// on a mirror (docs/architecture/09-traffic-management-and-resilience.md
// "Mirroring"). The copies of a message that may still turn out to wait go out at
// the end of its attempt (sendCopies).
func (st *state) MirrorAttempt(r *http.Request) {
	st.offer = mirror.Offer{
		Snapshot: st.snap, Mirrors: st.route.Mirrors, Request: r, Vars: st.x.Exchange().Vars(),
		Deadline: st.deadline, Stripe: st.stripe,
	}
	if m := st.msg; m != nil && m.waits() {
		m.copies = st.h.mirror.Keep(&st.offer)
	} else {
		st.h.mirror.Offer(&st.offer)
	}
	st.offer = mirror.Offer{}
}

// legOf records the Upstream, last Endpoint and attempts of the leg that
// returned u, or that a failed leg's error names, for the access record. Every
// request comes here, so one that was answered allocates nothing.
func (st *state) legOf(u *snapshot.UpstreamResponse, err error) {
	if u != nil {
		st.upstream, st.endpoint, st.attempts = u.Upstream, u.Endpoint, u.Attempts
		return
	}
	if le, ok := errors.AsType[*upstream.LegError](err); ok {
		st.upstream, st.endpoint, st.attempts = le.Upstream, le.Endpoint, le.Attempts
	} else if ce, ok := errors.AsType[*composition.Error](err); ok {
		st.upstream, st.endpoint, st.attempts = ce.Upstream, ce.Endpoint, ce.Attempts
	}
}

// gateCode returns the code of a failed response gate (exchange.UnreadCode); ""
// when the client went away and nothing is left to answer.
func (st *state) gateCode(ctx context.Context, err error) string {
	code := exchange.UnreadCode(ctx, err, body.SideResponse)
	switch code {
	case "", codeUpstreamTimeout, codeUpstreamReset:
		if st.clientGone() {
			return ""
		}
	}
	if code == "" {
		// The Node ended the request, whose answer says so.
		return codeUpstreamReset
	}
	return code
}

// clientGone reports whether the client went away: its request context
// ended without the Route deadline or the ending protocol ending it. A
// request past its Route deadline was ended by that deadline, whose
// response the client still gets, whatever else ended its context
// meanwhile.
func (st *state) clientGone() bool {
	if st.r.Context().Err() == nil {
		return false
	}
	if !st.deadline.IsZero() && !st.h.clk.Now().Before(st.deadline) {
		return false
	}
	st.rec.Mu.Lock()
	defer st.rec.Mu.Unlock()
	return st.endReason() == snapshot.EndNone
}

// kindOf returns the kind of a Node-generated response with code: an
// Upstream failure where the Upstream, or every provider of a model, could not
// answer, whose response the Response Cache may still replace under
// stale-if-error; generated otherwise.
func kindOf(code string) executor.ResponseKind {
	if emit.OriginOf(code, false) == emit.OriginDependency {
		return executor.ResponseUpstreamError
	}
	return executor.ResponseGenerated
}
