// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package upstream

import (
	"context"
	"io"
	"log/slog"
	"net/http"
	"strings"
	"sync"
	"time"

	clientbody "github.com/ravindu-rev/ruralz/internal/gateway/body"
	"github.com/ravindu-rev/ruralz/internal/gateway/grpc/field"
	"github.com/ravindu-rev/ruralz/internal/gateway/grpc/transport"
	"github.com/ravindu-rev/ruralz/internal/gateway/upstream/resilience"
	"github.com/ravindu-rev/ruralz/internal/telemetry/catalog"
	"github.com/ravindu-rev/ruralz/internal/telemetry/emit"
)

// grpcCall is what an attempt to a grpc Upstream has besides its record: what the
// transport must know of the call, and, for a streamed one, the clock of the
// answer (docs/architecture/07-multi-protocol.md "The leg to a grpc Upstream").
//
// A unary call has the attempt's deadline to its end, since only the end tells
// how it went. The client of a streamed call sends in its own time, so the
// bounds of its attempt stand still from the open stream until the Upstream has
// something to answer, and start anew then, up to the response headers. The
// Route deadline runs all the time, and is the one the Upstream is told.
type grpcCall struct {
	transport.Call
	ls  *legState
	rec *attemptRecord
	// tracked tells that the attempt has a stall clock, and streamed that the
	// client sends a stream of messages.
	tracked, streamed bool
	// mu orders sent, which runs on the goroutine that sends the client's
	// messages, with the end of the round trip, after which the leg's state may
	// serve another leg.
	mu sync.Mutex
	// waiting is set while the Upstream has nothing to answer, over once the round
	// trip has ended.
	waiting, over bool
	// room is what the reply of a unary call has of the buffer budget while the
	// transport holds it.
	room replyRoom
	// answer is the deadline of the response headers once waiting is over.
	answer resilience.Deadline
}

// newCall returns the call of attempt a, whose record is rec and whose request
// has body.
func (ls *legState) newCall(rec *attemptRecord, a *resilience.Attempt, body io.ReadCloser) *grpcCall {
	c := &grpcCall{ls: ls, rec: rec}
	c.Deadline, c.MaxMessage = a.Deadline, ls.o.Messages.MaxBytes
	if ls.t.MaxBodyBytes > 0 {
		c.MaxMessage = ls.t.MaxBodyBytes
	}
	if _, c.streamed = body.(transport.Uplink); c.streamed {
		c.Deadline, c.Upload = ls.o.Deadline, ls.o.Messages.Upload
		c.Opened, c.Sent = c.opened, c.sent
		if m := ls.o.Messages.Memory; m != nil {
			c.Memory = m
		}
		return c
	}
	c.Headers = c.headers
	if b := ls.u.rt.m.bodies; b != nil {
		c.room.Bind(b, clientbody.Gate, ls.o.Stripe)
		c.Memory = &c.room
	}
	return c
}

// replyRoom is the transport.Memory of the reply of a unary call, which has room or
// ends the call: nobody waits for the memory of a body.
type replyRoom struct{ clientbody.Account }

// Reserve implements transport.Memory.
func (r *replyRoom) Reserve(_, n int64) error { return r.Account.Reserve(n) }

// Await implements transport.Memory.
func (r *replyRoom) Await(_ context.Context, _, n int64) error { return r.Account.Reserve(n) }

// mirrorCall returns the call of a mirror leg to u, which is over by deadline. Of
// the reply, which nobody gets, it takes as much as of any discarded response body.
// headers runs once the response headers came.
func (u *Upstream) mirrorCall(deadline time.Time, stripe emit.Stripe, headers func()) *transport.Call {
	c := &transport.Call{Deadline: deadline, MaxMessage: resilience.RetryDrainBytes, Headers: headers}
	if b := u.rt.m.bodies; b != nil {
		room := new(replyRoom)
		room.Bind(b, clientbody.Gate, stripe)
		c.Memory = room
	}
	return c
}

// framed returns the client's message as the call carries it: the GetBody of a
// call, and that of a hedge as long as its leg lasts.
func (ls *legState) framed() (io.ReadCloser, error) {
	if r := ls.race; r != nil {
		return r.lent.open(ls.frame)
	}
	return ls.frame()
}

// frame frames the client's message.
func (ls *legState) frame() (io.ReadCloser, error) {
	return clientbody.Framed(ls.body.Buffered()), nil
}

// headers records that the response headers of a unary call came: its Endpoint is
// alive, whatever the call still takes, and a hedge has no more to win.
func (c *grpcCall) headers() {
	if r := c.ls.race; r != nil {
		r.headers(c.tracked)
		return
	}
	c.ls.answering()
	if c.tracked {
		c.ls.ha.Headers(c.ls.now())
	}
}

// opened stops the clocks of a streamed call.
func (c *grpcCall) opened() {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.waiting = true
	c.rec.dl.Stop()
	c.ls.leg.Wait()
	if c.tracked {
		c.ls.ha.Pause()
	}
}

// sent starts them anew.
func (c *grpcCall) sent() {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.over || !c.waiting {
		return
	}
	c.waiting = false
	a := c.ls.leg.Resume(c.ls.o.Deadline)
	c.answer.InitAfter(&c.rec.dl, a.Deadline, a.Cause)
	if c.tracked {
		c.ls.ha.Resume(a.Start)
	}
}

// end ends the round trip and reports whether the Upstream had nothing to answer
// until then.
func (c *grpcCall) end() bool {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.over = true
	c.answer.Stop()
	if c.waiting {
		c.ls.leg.Resume(c.ls.o.Deadline)
	}
	return c.waiting
}

// describeCall gives the span s of an attempt the method that req calls, as the
// Policies of the leg left it (docs/architecture/10-observability.md "Span
// model").
func describeCall(s emit.Span, req *http.Request) {
	s.SetAttr(catalog.AttrRPCSystem, slog.StringValue(catalog.RPCSystemGRPC))
	s.SetAttr(catalog.AttrRPCMethod, slog.StringValue(strings.TrimPrefix(req.URL.Path, "/")))
}

// describeStatus gives s the gRPC status in the fields h of a response, if there
// is one.
func describeStatus(s emit.Span, h http.Header) {
	if v, ok := field.StatusOf(h); ok {
		s.SetAttr(catalog.AttrRPCStatus, slog.StringValue(v.Code.String()))
	}
}
