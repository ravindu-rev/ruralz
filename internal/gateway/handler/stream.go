// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package handler

import (
	"bytes"
	"context"
	"errors"
	"io"
	"net/http"
	"sync/atomic"
	"time"

	"github.com/ravindu-rev/ruralz/internal/errcode"
	"github.com/ravindu-rev/ruralz/internal/filter"
	"github.com/ravindu-rev/ruralz/internal/gateway/snapshot"
	"github.com/ravindu-rev/ruralz/internal/gateway/stream"
	"github.com/ravindu-rev/ruralz/internal/gateway/stream/sse"
	"github.com/ravindu-rev/ruralz/pkg/config/v1alpha1"
)

// errAway ends the wait of a stream for its next message, or for room in the
// buffer budget, once it has to go away.
var errAway = errors.New("handler: the stream has to go away")

// streaming is what a request holds of a stream: the response whose messages
// go to its client, or the session its Server serves.
type streaming struct {
	// shared is set while the request's in-flight unit is in the share of
	// long-lived operations, and full once the share refused it. unitKept is set once
	// the unit is with the goodbye of an Upstream, its place in the share included.
	shared, full, unitKept bool
	// session is set for a request whose time is measured as a session's: an
	// event stream, or what a Server declared long-lived. unmeasured is set
	// for the latter, which has no gateway-added time.
	session, unmeasured bool
	// left is what the response Phases have left of the Node's own header section of
	// a session (snapshot.UpstreamResponse.Live), nil before. They run once, so what
	// the client gets in its place has these fields. spoke is set where a Policy has
	// replaced the subprotocol in it or taken it away, which holds for the session then.
	left  http.Header
	spoke bool
	// counted is set once messages were counted: in came from the client, out
	// went to it.
	counted bool
	in, out int64

	// leg is the leg of the client response, while a Policy of it may still
	// wait for the response's messages; nil without one.
	leg *snapshot.LegStream
	// chunks passes the response's messages through their onChunk Policies.
	// feed reads them off the Upstream, or off the bytes a replay goes over;
	// it is nil while a response gate reads the stream.
	chunks *stream.Stream
	feed   stream.Source
	replay bool
	// passed says that the onChunk Policies of the client chain are done with
	// the response: a gate passed its messages by them, or they cannot read
	// it.
	passed bool
	// events says that the client gets an event stream, and framed that the
	// handler can add to it: an error event, or the retry hint. at is where the
	// copy of one stands.
	events, framed bool
	at             sse.Position

	// entry is the place of the stream or session in the Node's Registry,
	// which entered says it took.
	entry   stream.Entry
	entered bool
	// away is the stream.Reason GoAway came with, 0 before. going hands its
	// code to the Server of a session, or goAway when that has one; stopWait and
	// body end what a response's stream waits for. They are set before the entry
	// is entered, and GoAway reads them no more once it left.
	away     atomic.Uint32
	going    chan string
	goAway   func(code string)
	stopWait context.CancelCauseFunc
	body     stream.Interrupter
}

// enterShare moves the request's in-flight unit into the share of long-lived
// operations, and reports whether it is there. The share is asked once.
func (st *state) enterShare() bool {
	if !st.shared && !st.full {
		st.shared = st.h.units.EnterLongLived(st.snap.Gateway.Limits.MaxLongLivedPercent)
		st.full = !st.shared
	}
	return st.shared
}

// admit is the request's snapshot.Outbound.Admit: an event stream counts as
// long-lived from its response headers on, on every Route.
func (st *state) admit(status int, h http.Header) bool {
	return !bodyAllowed(st.r.Method, status) || !st.x.Streams(h) || st.enterShare()
}

// toStreamTimeout moves the request from the deadline its Route gives a
// request to the one it gives a stream, unless the first has passed.
func (st *state) toStreamTimeout() {
	if d := st.route.StreamTimeout; d > 0 && d != st.route.Timeout {
		st.moveDeadline(d)
	}
}

// moveDeadline moves the request's deadline to d after its start, unless the one
// it has has passed. That of d may have: the request ends at once then.
func (st *state) moveDeadline(d time.Duration) {
	if !st.h.clk.Now().Before(st.deadline) {
		return
	}
	if st.deadlineTimer != nil && !st.deadlineTimer.Stop() {
		return
	}
	st.deadline = st.start.Add(d)
	st.armDeadline(max(d, 1))
	st.extendDeadlines(st.deadline.Add(RouteGrace))
}

// streamed reports whether the client gets u as a stream of messages: an event
// stream, or one whose leg reads it as such, or has read it already.
func (st *state) streamed(u *snapshot.UpstreamResponse) bool {
	return u.Body != nil && bodyAllowed(st.r.Method, u.Status) && (u.Source != nil || u.Held || sse.Is(u.Header))
}

// openStream readies u, a stream of messages, before the response Phases run:
// it counts as long-lived, and when an onChunk Policy subscribes its messages
// get their room in the buffer budget. Without a subscriber they are bytes to
// copy. It returns the answer in u's place: 503 RZ-RT-005 while the share is
// full, 503 RZ-RT-004 without room, or that of a closed Policy that cannot read
// the stream.
func (st *state) openStream(ctx context.Context, u *snapshot.UpstreamResponse) *filter.Response {
	if !st.enterShare() {
		return st.nodeResponse(codeFull)
	}
	if st.gates(u, true) {
		g := st.run.Gate(ctx, u)
		st.chunks, st.passed = g.Stream, g.Passed
		return g.Refused
	}
	src := u.Source
	switch {
	case src != nil:
	case !st.run.Subscribed(u.Leg):
		return nil
	case sse.Coded(u.Header):
		st.passed = true
		return st.run.Unread(ctx, u.Leg)
	default:
		src = sse.NewSource(u.Body)
	}
	var deliver func([]byte)
	if st.route.Body.ResponseTee {
		deliver = st.tee
	}
	return st.open(src, st.run.Chunks(u.Leg, deliver))
}

// replayStream has the onChunk Policies of the client chain see the events of
// a response whose bytes the Node holds already, because a gate read them, a
// Filter set them or a cache stored them: they run behind
// onResponse, so they see the response it left, as it goes out. A generated
// response has no messages for them. It returns the answer in reply's place,
// as openStream does.
func (st *state) replayStream(ctx context.Context, reply *snapshot.Reply) *filter.Response {
	if !reply.Buffered || reply.Generated || st.passed ||
		!bodyAllowed(st.r.Method, reply.Status) || !st.run.Subscribed(nil) {
		return nil
	}
	src := st.replayed(reply)
	if src == nil {
		return nil
	}
	if sse.Coded(reply.Header) {
		st.endChunks()
		return st.run.Unread(ctx, nil)
	}
	reply.Buffered, reply.Body = false, nil
	return st.openReplay(src)
}

// openReplay opens the stream of src, the messages of a response whose bytes the Node
// holds already, over the onChunk Policies of the client chain. It returns the answer in
// the place of one that finds no room.
func (st *state) openReplay(src stream.Source) *filter.Response {
	st.endChunks()
	st.replay = true
	return st.open(src, st.run.Chunks(nil, nil))
}

// replayed returns the messages of the body of reply, nil for one that is no
// stream.
func (st *state) replayed(reply *snapshot.Reply) stream.Source {
	if r, ok := st.decoder().(snapshot.Replayer); ok && r.Streams(st.x.Exchange(), reply.Header) {
		return r.Replay(st.x.Exchange(), reply.Header, reply.Body)
	}
	if !sse.Is(reply.Header) {
		return nil
	}
	return sse.NewSource(bytes.NewReader(reply.Body))
}

// open opens the stream of src over chain, or returns the 503 RZ-RT-004 of one
// that finds no room.
func (st *state) open(src stream.Source, chain stream.Chain) *filter.Response {
	s, err := st.x.OpenStream(chain, src)
	if err != nil {
		return st.nodeResponse(codeBudget)
	}
	st.feed, st.chunks = src, s
	return nil
}

// tee passes b, bytes of the response as its leg left it, to the caches that copy
// it.
func (st *state) tee(b []byte) {
	for _, t := range st.x.Tees() {
		_, _ = t.Write(b)
	}
}

// completeTees ends the copies that the caches make of a response that came
// whole.
func (st *state) completeTees() {
	for _, t := range st.x.Tees() {
		t.Complete()
	}
}

// beginStream readies the way to the client for a stream whose header section
// was written: that goes out at once, since the first message may be long in
// coming, each write is watched, and the Registry may ask the stream to go
// away, as may the caller's stop. A replay is over too soon for that. It
// reports whether the client is still there.
func (st *state) beginStream(body io.ReadCloser, stop context.CancelCauseFunc) bool {
	st.guard.start(WriteWindow)
	if !st.replay {
		st.stopWait = stop
		st.body, _ = body.(stream.Interrupter)
		// A completion ends by itself, so a Drain lets it.
		st.enter(st.route.Protocol == v1alpha1.UpstreamProtocolAI)
	}
	return st.send()
}

// runStream passes the messages of the response through their onChunk
// Policies to the client, and forwards and flushes each before it reads the
// next, so a client that reads slowly stalls its own Upstream and nothing else
// (package stream). What the Source says in a silence is no message, so it goes out as it is.
// runStream reports whether the client has the whole stream.
func (st *state) runStream(ctx context.Context, body io.ReadCloser) bool {
	wait, stop := context.WithCancelCause(ctx)
	defer stop(nil)
	if !st.beginStream(body, stop) {
		return false
	}
	h := st.chunks.Half(stream.ToClient)
	for {
		p, err := st.feed.Next(wait, h)
		if err == nil && p.Idle {
			if !st.send(p.Data) {
				return false
			}
			continue
		}
		if err == nil {
			if p.Plain {
				st.tee(p.Data)
			}
			var out []byte
			// A message in hand is forwarded whole, whatever the stream was
			// told meanwhile: its Policies run under the request's context.
			out, err = h.Run(ctx, p)
			var sent bool
			if sent, err = st.forwardMessage(p, out, err); !sent {
				return false
			}
			h.Done()
		} else {
			err = st.interrupted(err)
		}
		if done, whole := st.streamEnds(err, st.endSource); done {
			return whole
		}
	}
}

// forwardMessage sends the client out, what the onChunk Policies left of p, with
// what its protocol puts around it (stream.Framer), and tells the Source. err is why
// the stream ends behind it, which forwardMessage returns, or in its place why the
// protocol cannot carry it. sent is false for a client that is not there any more.
func (st *state) forwardMessage(p stream.Piece, out []byte, err error) (sent bool, end error) {
	var before, behind []byte
	if f, ok := st.feed.(stream.Framer); ok && len(out) > 0 && !p.Plain {
		var bad error
		if before, behind, bad = f.Frame(out); bad != nil {
			before, out, behind, err = nil, nil, nil, bad
		}
	}
	if len(out) > 0 && !st.send(before, out, behind) {
		return false, err
	}
	st.got(out, false)
	st.feed.Sent(out)
	return true, err
}

// copyEvents copies an event stream no Policy reads to the client as it
// arrives. It is copyBody but for how the stream may end.
func (st *state) copyEvents(src io.ReadCloser) bool {
	if !st.beginStream(src, nil) {
		return false
	}
	st.readyBuffer()
	for {
		n, err := src.Read(st.buf)
		if n > 0 {
			p := st.buf[:n]
			st.tee(p)
			if !st.send(p) {
				return false
			}
			st.got(p, false)
			st.at.Write(p)
		}
		if err != nil {
			err = st.interrupted(err)
		}
		if done, whole := st.streamEnds(err, st.endCopied); done {
			return whole
		}
	}
}

// interrupted returns err, why there is nothing more to read of a stream, as
// errAway once the stream has to go away: that stopped the read, whatever its
// reader made of it, unless the stream was over by itself.
func (st *state) interrupted(err error) error {
	if st.away.Load() == 0 || errors.Is(err, io.EOF) || errors.Is(err, stream.ErrEnd) {
		return err
	}
	return errAway
}

// streamEnds settles what follows the message or read that ended with err:
// done says that the stream is over, and whole that the client has all of it.
// frame puts the end of a stream that stops early into its protocol's words.
func (st *state) streamEnds(err error, frame func(stream.End) []byte) (done, whole bool) {
	if err == nil && st.away.Load() != 0 {
		err = errAway
	}
	switch {
	case err == nil:
		return false, false
	case errors.Is(err, io.EOF):
		if !st.sendLast() {
			return true, false
		}
		st.got(nil, true)
		st.completeTees()
		return true, true
	case errors.Is(err, stream.ErrEnd):
		// A Filter wants the client to take it for the end.
		st.sendLast()
		return true, false
	default:
		st.endEarly(err, frame)
		return true, false
	}
}

// sendLast sends the client the words that end a complete stream of messages in its
// protocol, if there are any (stream.Framer). It reports whether the client is still
// there.
func (st *state) sendLast() bool {
	f, ok := st.feed.(stream.Framer)
	return !ok || st.send(f.Last())
}

// endEarly ends a committed stream before its end: with a goodbye when it has
// to go away and its client can take it up again, which is no failure and leaves
// no code, else with the code of err or of why it has to go away. A stream whose
// protocol has no words for it where it stands is cut, so its client never takes
// it for whole, and so is one whose client nobody can write to any more.
func (st *state) endEarly(err error, frame func(stream.End) []byte) {
	e := stream.End{Code: st.streamCode(err)}
	if st.endedCode() != "" || e.Code == "" {
		st.code, st.abort = e.Code, true
		return
	}
	if errors.Is(err, errAway) {
		e.Code = awayCode(stream.Reason(st.away.Load())) //nolint:gosec // G115: away holds a Reason.
		if st.resumable() {
			e.Retry = st.h.streams.Retry()
		}
	}
	st.problemDoc(e.Code, "", st.h.statusOf(e.Code))
	e.Problem = st.scratch
	words := frame(e)
	if len(words) > 0 && st.send(words) {
		if e.Retry == 0 {
			st.code = e.Code
		}
		return
	}
	st.code, st.abort = e.Code, true
}

// resumable reports whether the client can connect again and go on, as that of an
// event stream does with Last-Event-ID, and one that subscribes again. Nobody can go
// on with an answer of an API that a Source of its leg reads
// (docs/architecture/06-ai-llm-gateway.md "Error answers").
func (st *state) resumable() bool {
	if st.feed == nil {
		return true
	}
	_, ok := st.feed.(stream.Resumer)
	return ok
}

// endSource frames the end of a stream its Source reads. Those the handler
// made itself only speak to a client that gets their events.
func (st *state) endSource(e stream.End) []byte {
	if _, own := st.feed.(*sse.Source); own && !st.framed {
		return nil
	}
	return st.feed.End(e)
}

// endCopied frames the end of an event stream that was copied: the retry hint,
// which may stand anywhere, or an error event, which only stands between two
// events.
func (st *state) endCopied(e stream.End) []byte {
	switch {
	case !st.framed:
		return nil
	case e.Retry > 0:
		return st.at.AppendRetry(nil, e.Retry)
	case st.at.Between():
		return sse.AppendError(nil, e.Problem)
	default:
		return nil
	}
}

// send writes parts, of a stream and one behind the other, to the client and
// flushes them, as client I/O and within the stream's write window; nothing sends
// what waits, the header section. It reports whether that worked: a client that is
// gone, or that took too long, is no failure to record.
func (st *state) send(parts ...[]byte) bool {
	t, clk := st.timer(), st.h.clk
	st.guard.begin()
	t.Enter(clk.Now())
	var err error
	for _, b := range parts {
		if len(b) > 0 && err == nil {
			var n int
			n, err = st.w.Write(b)
			st.respBytes += int64(n)
		}
	}
	if err == nil {
		err = st.flush()
	}
	t.Leave(clk.Now())
	st.guard.end()
	return err == nil
}

// flush sends the client what was written so far. A writer that cannot is
// served without.
func (st *state) flush() error {
	if err := st.rc.Flush(); err != nil && !errors.Is(err, http.ErrNotSupported) {
		return err
	}
	return nil
}

// streamCode returns the RZ code a committed response ends with after err, what
// stopped it: that of the ending protocol, which lets nothing more out of a
// response but the words that a Server has for it, err's own, or RZ-UP-009 for a
// failure of the Upstream without one. It is "" for a client that went away,
// which is nobody's failure.
func (st *state) streamCode(err error) string {
	if c := st.endedCode(); c != "" {
		return c
	}
	if c, _ := errcode.CodeOf(err); c != "" {
		return c
	}
	if st.clientGone() {
		return ""
	}
	return codeAfterCommit
}

// awayCode returns the RZ code of why a stream has to go away.
func awayCode(why stream.Reason) string {
	if why == stream.Draining {
		return codeDrain
	}
	return codeGrace
}

// enter puts the stream or session in the Node's Registry, in place of the one
// the request had there. stays is as in stream.Registry.Enter.
func (st *state) enter(stays bool) {
	if st.entered {
		st.h.streams.Leave(&st.entry)
	}
	st.entered = true
	st.h.streams.Enter(&st.entry, &st.snap.Streams, st, stays)
}

// GoAway implements stream.Member. A Server gets the code of why, to end its
// session itself. A response's stream ends behind the message it is at: what
// it waits for ends now.
func (st *state) GoAway(why stream.Reason) {
	st.away.Store(uint32(why))
	switch {
	case st.goAway != nil:
		st.goAway(awayCode(why))
	case st.going != nil:
		select {
		case st.going <- awayCode(why):
		default:
		}
	}
	if st.stopWait != nil {
		st.stopWait(errAway)
	}
	if st.body != nil {
		st.body.Interrupt()
	}
}

// endStream ends what the request holds of a stream once its exchange with the
// client is over: nobody asks it to go away or watches its writes any more, and
// the onChunk Policies that waited for messages finish, so their records are in
// the request's.
func (st *state) endStream(ctx context.Context) {
	st.leaveStream()
	st.leg.End(ctx)
	st.leg = nil
}

// leaveStream is endStream without the end of the leg, which the close of the
// response's body ends too.
func (st *state) leaveStream() {
	st.leaveRegistry()
	st.guard.stop()
	if st.callIO != nil {
		st.callIO.guard.stop()
	}
	st.endChunks()
}

// leaveRegistry takes the stream or session out of the Node's Registry, if it is
// there: GoAway is not called any more once it returned.
func (st *state) leaveRegistry() {
	if st.entered {
		st.h.streams.Leave(&st.entry)
		st.entered = false
	}
}

// endChunks closes the stream of the response's messages, if there is one, and
// counts what it carried. The first stream of a response that is gated and then
// replayed saw what the Upstream sent, so its count stands.
func (st *state) endChunks() {
	if st.chunks == nil {
		return
	}
	if !st.counted || st.in+st.out == 0 {
		st.messages(st.chunks.Half(stream.ToUpstream).Count(), st.chunks.Half(stream.ToClient).Count())
	}
	st.chunks.Close()
	st.chunks, st.feed = nil, nil
}

// messages records the messages that came from the client and those that went
// to it.
func (st *state) messages(in, out int64) { st.counted, st.in, st.out = true, in, out }
