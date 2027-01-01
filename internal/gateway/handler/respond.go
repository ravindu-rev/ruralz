// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package handler

import (
	"context"
	"encoding/hex"
	"errors"
	"io"
	"maps"
	"net/http"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/ravindu-rev/ruralz/internal/gateway/grpc/protocol"
	"github.com/ravindu-rev/ruralz/internal/gateway/retire"
	"github.com/ravindu-rev/ruralz/internal/gateway/snapshot"
	"github.com/ravindu-rev/ruralz/internal/gateway/stream"
	"github.com/ravindu-rev/ruralz/internal/gateway/stream/sse"
	"github.com/ravindu-rev/ruralz/internal/httpfield"
	"github.com/ravindu-rev/ruralz/internal/problem"
	"github.com/ravindu-rev/ruralz/internal/telemetry/emit"
)

// Field names and values the handler writes.
const (
	headerConnection    = "Connection"
	headerContentType   = "Content-Type"
	headerContentLength = "Content-Length"
	headerCacheControl  = "Cache-Control"
	headerDate          = "Date"
	headerTrailer       = "Trailer"
	headerLocation      = "Location"
	headerUpgrade       = "Upgrade"
	noStore             = "no-store"
	webSocketProtocol   = "websocket"
)

// commit writes the client response onResponse left (snapshot.Reply): the
// header section under the commit locks, then the body: a problem document
// for a generated error, the whole buffered body, or the Upstream's as it
// arrives, copied or, for a stream of messages, through its onChunk Policies,
// then the Upstream's trailers. An event stream whose bytes the Node holds
// already passes those Policies here too (replayStream), and one that cannot
// is answered with a problem document of its own. Every write is bound by the
// connection deadlines, not by the request context, and those of a stream by
// their write window besides. An answer of GraphQL goes out in an event stream to a
// client that takes nothing else (replyEvents). The answer to a message goes nowhere
// (conclude).
func (st *state) commit(ctx context.Context) {
	reply := st.x.Reply()
	if st.msg != nil {
		st.conclude(&reply)
		return
	}
	st.varyReply(&reply)
	gen := st.replyEvents(&reply)
	if gen == nil {
		gen = st.replayStream(ctx, &reply)
	}
	if gen != nil {
		st.x.SetGenerated(gen)
		st.commitBareStatus(gen.Code, gen.Status)
		return
	}
	doc := reply.Generated && reply.Code != "" && !reply.Buffered
	if end := st.writeHead(&reply, doc); end != "" || doc {
		st.replaced(end)
		st.writeScratch()
		st.endGateway(st.h.clk.Now())
		return
	}
	if bodyAllowed(st.r.Method, st.status) && st.writeBody(ctx, &reply) {
		st.writeTrailers(reply.Stream, reply.Generated || reply.Cached)
	}
	st.endGateway(st.h.clk.Now())
	st.afterBody()
}

// writeBody writes the body of reply, whose header section went out, and
// reports whether the client has all of it. The Upstream's body never follows
// the header section of a generated or a stored response, which stands in its
// place.
func (st *state) writeBody(ctx context.Context, reply *snapshot.Reply) bool {
	own := reply.Generated || reply.Cached
	if own {
		st.sent = nil
	}
	switch {
	case reply.Buffered:
		if !st.writeClient(reply.Body) {
			return false
		}
		st.got(reply.Body, true)
		return true
	case st.feed != nil && (st.replay || !own):
		return st.runStream(ctx, reply.Stream)
	case own || reply.Stream == nil:
		return false
	case st.events:
		return st.copyEvents(reply.Stream)
	default:
		return st.copyBody(reply.Stream, flushes(st.w.Header()))
	}
}

// got tells the leg of the response what the client has got of it
// (snapshot.UpstreamResponse.Sent).
func (st *state) got(b []byte, last bool) {
	if st.sent != nil {
		st.sent(b, last)
	}
}

// writeHead writes the status and header section of reply under wmu and
// rec.Mu, so no 103 relay interleaves and the ending protocol sees the
// commit. A request the ending protocol ended first gets 503 with the end
// code instead, whose code it returns. doc prepares the problem document
// of a generated error in st.scratch.
func (st *state) writeHead(reply *snapshot.Reply, doc bool) (end string) {
	st.wmu.Lock()
	defer st.wmu.Unlock()
	st.rec.Mu.Lock()
	defer st.rec.Mu.Unlock()
	st.rec.Committed, st.committed = true, true
	hdr := st.w.Header()
	if code := retire.Code(st.endReason()); code != "" {
		clear(hdr)
		st.problemHead(hdr, code, st.h.statusOf(code))
		return code
	}
	now := st.h.clk.Now()
	st.replyHead(hdr, reply, now)
	status := st.status
	switch {
	case st.msg != nil:
		// The header section of an answer to nobody says nothing of its body.
	case doc:
		st.problemBody(hdr, reply.Code, reply.Detail, status)
	case bodyAllowed(st.r.Method, status):
		if _, ok := hdr[headerContentType]; !ok {
			// A nil value keeps net/http from sniffing a type the
			// Upstream did not send.
			hdr[headerContentType] = nil
		}
		events := st.x.Streams(hdr)
		switch {
		case !reply.Buffered && !reply.Generated && (events || st.feed != nil):
			// A stream may end before its Upstream does, with words of its
			// own, and a Policy may change what its messages take.
			delete(hdr, headerContentLength)
		case reply.Buffered && len(hdr[headerContentLength]) == 0:
			hdr[headerContentLength] = []string{strconv.Itoa(len(reply.Body))}
		}
		if !reply.Generated && !reply.Cached {
			st.declareTrailers(hdr)
		}
		if events {
			// An event stream is a session: it counts as one, and its
			// gateway-added time ends at header commit.
			st.proto, st.session, st.events = emit.ProtoSSE, true, true
			st.endGateway(now)
			st.framed = sse.Is(hdr) && !sse.Coded(hdr)
		}
	}
	st.w.WriteHeader(status)
	return ""
}

// replyHead puts reply's header fields, with those the Node adds to every
// response, in hdr and records its status, code and origin.
func (st *state) replyHead(hdr http.Header, reply *snapshot.Reply, now time.Time) {
	for k, vs := range reply.Header {
		hdr[k] = vs
	}
	st.status, st.generated, st.fromUpstream = reply.Status, reply.Generated, !reply.Generated
	if reply.Generated {
		st.code = reply.Code
	}
	st.nodeFields(hdr, now)
}

// nodeFields puts the fields the Node adds to every response in hdr, the
// header section of the response st recorded: its Date on a generated
// response and on a forwarded one without its own, as an Upstream's passes
// (docs/architecture/07-multi-protocol.md "HTTP intermediary behavior"), the
// listener's Alt-Svc and the applied limits.
func (st *state) nodeFields(hdr http.Header, now time.Time) {
	if st.generated || len(hdr[headerDate]) == 0 {
		hdr[headerDate] = st.h.date.get(now)
	}
	altSvcField(hdr, st.lis, protoIndex(st.r))
	st.rateLimitFields(hdr, st.status)
}

// codeHead records the Node-generated response of code with status and puts
// the Node's fields in hdr.
func (st *state) codeHead(hdr http.Header, code string, status int) {
	st.status, st.code, st.generated, st.fromUpstream = status, code, true, false
	st.nodeFields(hdr, st.h.clk.Now())
}

// commitBare commits a problem document for code with no other field, for
// a response no Filter Chain built: pre-routing refusals, an ended
// request, an internal fault. The client of a call gets it in the words of its
// protocol. A request the ending protocol ended first gets its end code instead.
// It returns false when a response was already committed.
func (st *state) commitBare(code string) bool {
	return st.commitBareStatus(code, st.h.statusOf(code))
}

// commitBareStatus is commitBare for a code whose status depends on what it
// refuses.
func (st *state) commitBareStatus(code string, status int) bool {
	end, ok := st.headBare(code, status)
	if !ok {
		return false
	}
	st.replaced(end)
	st.writeScratch()
	st.endGateway(st.h.clk.Now())
	return true
}

// replaced has accessLog.when judge what the client got: the answer with the end
// code, if the ending protocol put one in the place of the response. A fault may
// come before the exchange is there.
func (st *state) replaced(end string) {
	if end != "" && st.x != nil {
		st.x.SetEnded(st.nodeResponse(end))
	}
}

// headBare writes the bare problem's header section under the commit
// locks; false when something was committed already. A request the ending protocol
// ended first gets its end code instead, which headBare returns.
func (st *state) headBare(code string, status int) (end string, ok bool) {
	st.wmu.Lock()
	defer st.wmu.Unlock()
	if st.committed {
		return "", false
	}
	st.rec.Mu.Lock()
	defer st.rec.Mu.Unlock()
	st.rec.Committed, st.committed = true, true
	if end = retire.Code(st.endReason()); end != "" {
		code, status = end, st.h.statusOf(end)
	}
	hdr := st.w.Header()
	clear(hdr)
	if c, ok := st.callOf(); ok {
		st.callHead(hdr, c, code, status)
	} else {
		st.problemHead(hdr, code, status)
	}
	return end, true
}

// problemHead fills hdr for the problem document of code with status, with
// the rate-limit fields Filters recorded, and writes the status.
func (st *state) problemHead(hdr http.Header, code string, status int) {
	st.codeHead(hdr, code, status)
	st.problemBody(hdr, code, "", status)
	st.w.WriteHeader(status)
}

// problemBody prepares the problem document of code in st.scratch, in the shape
// that the clients of the Route expect of its API where they do
// (snapshot.Problems), and sets its Content-Type, Cache-Control and
// Content-Length. A message has nobody to read one.
func (st *state) problemBody(hdr http.Header, code, detail string, status int) {
	if st.msg != nil {
		st.scratch = st.scratch[:0]
		return
	}
	if of, ok := st.decoder().(snapshot.Problems); ok {
		extra, doc := of.Problem(st.x.Exchange(), st.problemOf(code, detail, status))
		maps.Copy(hdr, extra)
		st.scratch = append(st.scratch[:0], doc...)
	} else {
		st.problemDoc(code, detail, status)
	}
	hdr[headerContentType] = []string{problem.ContentType}
	hdr[headerCacheControl] = []string{noStore}
	hdr[headerContentLength] = []string{strconv.Itoa(len(st.scratch))}
}

// problemDoc writes the RFC 9457 document of code to st.scratch, on one line
// (docs/architecture/03-data-plane.md "Error response format").
func (st *state) problemDoc(code, detail string, status int) {
	st.scratch = problem.Append(st.scratch[:0], st.problemOf(code, detail, status))
}

// problemOf returns what the response with code says. It never echoes request
// content.
func (st *state) problemOf(code, detail string, status int) problem.Problem {
	id := ""
	if st.x != nil {
		id = st.x.Exchange().RequestID()
	} else {
		id = hex.EncodeToString(st.decision.TraceID[:])
	}
	return problem.Problem{Title: problem.Title(code, status), Status: status, Code: code, RequestID: id, Detail: detail}
}

// decoder returns the Decoder of the matched Route, nil for a request without
// one.
func (st *state) decoder() snapshot.Decoder {
	if st.route == nil {
		return nil
	}
	return st.route.Decoder
}

// writeScratch writes the problem document prepared in st.scratch, unless
// the response carries no content (a HEAD request sends the header
// section only).
func (st *state) writeScratch() {
	if bodyAllowed(st.r.Method, st.status) {
		st.writeClient(st.scratch)
	}
}

// writeClient writes b to the client as client I/O, outside gateway-added
// time, and reports whether it was written whole.
func (st *state) writeClient(b []byte) bool {
	if len(b) == 0 {
		return true
	}
	t, clk := st.timer(), st.h.clk
	t.Enter(clk.Now())
	n, err := st.w.Write(b)
	t.Leave(clk.Now())
	st.respBytes += int64(n)
	return err == nil
}

// timer returns the request's gateway-added time measurement, or one that
// measures nothing before the exchange began.
func (st *state) timer() emit.Excluder {
	if st.x != nil {
		return st.x.Timer()
	}
	return emit.NoopExcluder()
}

// readyBuffer makes the buffer Upstream bodies are copied through.
func (st *state) readyBuffer() {
	if st.buf == nil {
		st.buf = make([]byte, CopyBufferBytes)
	}
}

// copyBody copies an Upstream body to the client as it arrives, through
// the CopyBufferBytes buffer, feeding the tee of every cache the bytes it
// writes and completing them at the body's end; it flushes after every
// Upstream read when flush is set (no Content-Length). It reports whether the
// whole body was written. A failed Upstream read after commit ends the
// response with an error: the request aborts so the client never takes a cut
// body as whole, with the read's code or RZ-UP-009, or none when the client
// went away; a failed client write ends the copy, and so does a Filter that
// ended the stream behind the body on purpose (stream.ErrEnd), which nothing
// stores as whole.
func (st *state) copyBody(src io.Reader, flush bool) bool {
	st.readyBuffer()
	t, clk := st.timer(), st.h.clk
	for {
		n, rerr := src.Read(st.buf)
		if n > 0 {
			p := st.buf[:n]
			st.tee(p)
			t.Enter(clk.Now())
			w, werr := st.w.Write(p)
			if werr == nil && flush {
				werr = st.flush()
			}
			t.Leave(clk.Now())
			st.respBytes += int64(w)
			if werr != nil {
				return false
			}
			st.got(p, false)
		}
		switch {
		case rerr == nil:
		case errors.Is(rerr, io.EOF):
			st.got(nil, true)
			st.completeTees()
			return true
		case errors.Is(rerr, stream.ErrEnd):
			return false
		default:
			st.code, st.abort = st.streamCode(rerr), true
			return false
		}
	}
}

// afterBody applies what can still end a committed response: the ending
// protocol's end code, and a streamed request body that passed its limit
// after commit, which resets the stream
// (docs/architecture/03-data-plane.md "Streaming").
func (st *state) afterBody() {
	if c := st.endedCode(); c != "" {
		st.code = c
	}
	if st.x.RequestBody().Exceeded() {
		st.code, st.abort = codeBodyTooLarge, true
	}
}

// endedCode returns the end code the ending protocol set, "" while it has
// not ended the request.
func (st *state) endedCode() string {
	st.rec.Mu.Lock()
	defer st.rec.Mu.Unlock()
	return retire.Code(st.endReason())
}

// declareTrailers announces the trailer fields the Upstream declared,
// those IsForwardableTrailer admits, so net/http frames the response for
// them: on HTTP/1.1 chunked, without Content-Length; an HTTP/1.0 client
// cannot receive a trailer section and gets none.
func (st *state) declareTrailers(hdr http.Header) {
	if len(st.upTrailer) == 0 || !st.r.ProtoAtLeast(1, 1) {
		return
	}
	for k := range st.upTrailer {
		if httpfield.IsForwardableTrailer(k) {
			st.trailerKeys = append(st.trailerKeys, k)
		}
	}
	if len(st.trailerKeys) == 0 {
		return
	}
	slices.Sort(st.trailerKeys)
	hdr[headerTrailer] = []string{strings.Join(st.trailerKeys, ", ")}
	if st.r.ProtoMajor == 1 {
		delete(hdr, headerContentLength)
	}
}

// writeTrailers sends the Upstream's trailer fields after the body,
// without hop-by-hop and framing fields (docs/architecture/03-data-plane.md
// "Upstream layer"): the trailer section as the body's end completed it,
// undeclared fields included where the leg body exposes it. A generated or
// cached response has none, and an HTTP/1.0 client cannot receive one.
func (st *state) writeTrailers(src io.Reader, own bool) {
	if own || !st.r.ProtoAtLeast(1, 1) {
		return
	}
	tr := st.upTrailer
	if tb, ok := src.(interface{ Trailer() http.Header }); ok {
		if t := tb.Trailer(); t != nil {
			tr = t
		}
	}
	hdr := st.w.Header()
	for k, vs := range tr {
		if len(vs) == 0 || !httpfield.IsForwardableTrailer(k) {
			continue
		}
		if slices.Contains(st.trailerKeys, k) {
			hdr[k] = vs
		} else {
			hdr[http.TrailerPrefix+k] = vs
		}
	}
}

// HintsToken implements snapshot.EarlyHints: the current request's token.
func (st *state) HintsToken() uint64 {
	st.wmu.Lock()
	defer st.wmu.Unlock()
	return st.gen
}

// RelayHints implements snapshot.EarlyHints: it writes the fields of h,
// without hop-by-hop ones, as a 103 Early Hints response to an HTTP/1.1 or
// later client, while token is the request's and nothing final was
// written, then takes them out of the header map, which net/http keeps
// after a 1xx (docs/architecture/07-multi-protocol.md "HTTP intermediary
// behavior"). The hop-by-hop fields are those of any forwarded header
// section (httpfield.StripHopByHop): the fixed ones and the fields the
// 103's own Connection field names (RFC 9110 section 7.6.1). The strip
// runs on a copy, so the transport's map stays as it was; a 103 is rare
// enough that the copy costs nothing that counts.
func (st *state) RelayHints(token uint64, h http.Header) {
	st.wmu.Lock()
	defer st.wmu.Unlock()
	if st.done || st.committed || token != st.gen || st.w == nil {
		return
	}
	fields := h.Clone()
	httpfield.StripHopByHop(fields, httpfield.TowardClient)
	hdr := st.w.Header()
	n := 0
	for k, vs := range fields {
		if len(vs) == 0 {
			continue
		}
		hdr[k] = vs
		n++
	}
	if n == 0 {
		return
	}
	st.w.WriteHeader(http.StatusEarlyHints)
	for k := range fields {
		delete(hdr, k)
	}
}

// writeBareProblem writes the problem document of code for a request
// answered without a pinned snapshot, 503 RZ-RT-005 or RZ-RT-016, or tells the
// client of a call in the words of its protocol.
func (h *Handler) writeBareProblem(w http.ResponseWriter, r *http.Request, code string, d *emit.Decision) {
	if c, ok := protocol.Sure(r); ok {
		h.writeBareCall(w, r, c, code)
		return
	}
	status := h.statusOf(code)
	var buf [256]byte
	doc := problem.Append(buf[:0], problem.Problem{
		Title: problem.Title(code, status), Status: status, Code: code, RequestID: hex.EncodeToString(d.TraceID[:]),
	})
	hdr := w.Header()
	hdr[headerContentType] = []string{problem.ContentType}
	hdr[headerCacheControl] = []string{noStore}
	hdr[headerContentLength] = []string{strconv.Itoa(len(doc))}
	hdr[headerDate] = h.date.get(h.clk.Now())
	h.altSvcBare(hdr, r)
	w.WriteHeader(status)
	if bodyAllowed(r.Method, status) {
		_, _ = w.Write(doc)
	}
}

// bodyAllowed reports whether a response to method with status carries
// content: never for HEAD, 1xx, 204 or 304.
func bodyAllowed(method string, status int) bool {
	switch {
	case method == http.MethodHead:
		return false
	case status < 200, status == http.StatusNoContent, status == http.StatusNotModified:
		return false
	default:
		return true
	}
}

// flushes reports whether an Upstream body other than an event stream, which
// always is, is flushed after every read: it has no Content-Length
// (docs/architecture/03-data-plane.md "Streaming").
func flushes(h http.Header) bool { return len(h[headerContentLength]) == 0 }
