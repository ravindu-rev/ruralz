// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package handler

import (
	"bytes"
	"context"
	"io"
	"net/http"
	"sync/atomic"
	"time"

	"github.com/ravindu-rev/ruralz/internal/clock"
	"github.com/ravindu-rev/ruralz/internal/errcode"
	"github.com/ravindu-rev/ruralz/internal/filter"
	"github.com/ravindu-rev/ruralz/internal/gateway/admission"
	"github.com/ravindu-rev/ruralz/internal/gateway/body"
	"github.com/ravindu-rev/ruralz/internal/gateway/exchange"
	"github.com/ravindu-rev/ruralz/internal/gateway/executor"
	"github.com/ravindu-rev/ruralz/internal/gateway/snapshot"
	"github.com/ravindu-rev/ruralz/internal/gateway/stream"
	"github.com/ravindu-rev/ruralz/internal/gateway/upstream/mirror"
	"github.com/ravindu-rev/ruralz/internal/phase"
)

// sessionOp implements snapshot.SessionOperation: an operation that the session
// of st carries, with an exchange and a Filter Chain run of its own, on the snapshot
// and the Route that the session has.
type sessionOp struct {
	st     *state
	x      *exchange.Request
	run    *executor.Run
	chunks *stream.Stream
	start  time.Time
	// stop ends the context of the operation, which timer does at deadline while
	// the operation has the time of a request. left is set once its client let go
	// of it, and reached once an attempt of it reached an Upstream.
	stop     context.CancelCauseFunc
	timer    clock.Timer
	deadline time.Time
	left     atomic.Bool
	reached  atomic.Bool
	// shared is set while its unit is in the share of long-lived operations.
	shared bool
}

var (
	_ snapshot.SessionOperation = (*sessionOp)(nil)
	_ snapshot.MirrorSink       = (*sessionOp)(nil)
)

// Operation implements snapshot.Call.
func (c *call) Operation(ctx context.Context, header http.Header, payload []byte) (context.Context, snapshot.SessionOperation, error) {
	st := c.st
	if err := st.h.units.Acquire(1); err != nil {
		return nil, nil, err
	}
	opCtx, stop := context.WithCancelCause(ctx)
	r := st.r.WithContext(opCtx)
	r.Method, r.Header, r.Trailer, r.TransferEncoding = http.MethodPost, header, nil, nil
	r.Body, r.ContentLength = io.NopCloser(bytes.NewReader(payload)), int64(len(payload))
	o := &sessionOp{st: st, x: st.h.pool.Get(), start: st.h.clk.Now(), stop: stop}
	o.x.BeginOperation(st.x, r, o.start)
	o.run = st.h.exec.Begin(o.x, &st.route.Chain, storeOf(st.snap))
	o.arm()
	if err := o.open(opCtx); err != nil {
		o.release()
		return nil, nil, err
	}
	return opCtx, o, nil
}

// arm gives the operation the time that its Route has for a request, which the end
// of the session cuts short.
func (o *sessionOp) arm() {
	st := o.st
	o.deadline = st.deadline
	at := o.start.Add(st.route.Timeout)
	if st.route.Timeout <= 0 || !at.Before(st.deadline) {
		return
	}
	stop := o.stop
	o.deadline, o.timer = at, st.h.clk.AfterFuncAt(at, func() { stop(context.DeadlineExceeded) })
}

// open reads the request of the operation and takes the room of its messages. The
// error has the RZ code that refuses the operation.
func (o *sessionOp) open(ctx context.Context) (err error) {
	if err = o.x.PrepareBody(ctx); err != nil {
		code := requestCode(err)
		if code == "" {
			code = codeFault
		}
		return errcode.Wrap(code, err)
	}
	o.chunks, err = o.x.OpenStream(o.run.Chunks(nil, nil), nil)
	return err
}

// Exchange implements snapshot.SessionOperation.
func (o *sessionOp) Exchange() filter.Exchange { return o.x.Exchange() }

// SetProtocol implements snapshot.SessionOperation.
func (o *sessionOp) SetProtocol(v any) { o.x.SetProtocol(v) }

// Admit implements snapshot.SessionOperation. What follows it decodes the request, as
// the Decoder of a Route does for one that is no part of a session.
func (o *sessionOp) Admit(ctx context.Context) *filter.Response {
	gen := o.run.Admit(ctx)
	o.x.Enter(nil, phase.OnRequestBody, nil)
	return gen
}

// Phase implements snapshot.SessionOperation.
func (o *sessionOp) Phase(ctx context.Context, ph phase.Phase) *filter.Response {
	return o.run.Request(ctx, ph)
}

// LongLived implements snapshot.SessionOperation.
func (o *sessionOp) LongLived() error {
	if !o.shared {
		if !o.st.h.units.EnterLongLived(o.st.snap.Gateway.Limits.MaxLongLivedPercent) {
			return admission.ErrFull
		}
		o.shared = true
	}
	if o.timer != nil && o.timer.Stop() {
		o.timer, o.deadline = nil, o.st.deadline
	}
	return nil
}

// Outbound implements snapshot.SessionOperation. What the legs wait for is time of
// the session's Upstreams, and their spans are children of its server span, on which each
// says what the operation is. The mirrors of the Route get an operation as they get a
// request, unless it lasts.
func (o *sessionOp) Outbound() *snapshot.Outbound {
	st, out := o.st, o.x.Outbound()
	out.Trace, out.Deadline, out.Hooks, out.Via = &st.decision, o.deadline, o.run, viaEntry(st.r)
	out.Operation, _ = o.x.Exchange().Protocol().(snapshot.Described)
	out.Excluder, out.Reached, out.Gone, out.Readable = &st.up, &o.reached, o.gone, true
	out.Messages.MaxBytes = st.snap.Gateway.Limits.MaxResponseBodyBytes
	if !o.shared {
		st.withMirrors(out, o)
	}
	return out
}

// MirrorAttempt implements snapshot.MirrorSink. The operations of a session run at the
// same time, so each makes an offer of its own.
func (o *sessionOp) MirrorAttempt(r *http.Request) {
	st := o.st
	st.h.mirror.Offer(&mirror.Offer{
		Snapshot: st.snap, Mirrors: st.route.Mirrors, Request: r, Vars: o.x.Exchange().Vars(),
		Deadline: o.deadline, Stripe: st.stripe,
	})
}

// gone reports whether nobody waits for the answer to the operation any more.
func (o *sessionOp) gone() bool { return o.left.Load() || o.st.clientGone() }

// Stream implements snapshot.SessionOperation.
func (o *sessionOp) Stream() *stream.Stream { return o.chunks }

// Answered implements snapshot.SessionOperation. The access record of the session
// names the leg that answered last, whichever operation it was of, and a response that no
// leg returned is not one.
func (o *sessionOp) Answered(u *snapshot.UpstreamResponse, err error) {
	if u != nil {
		o.x.SetResponse(u)
		if u.Upstream == "" {
			return
		}
	}
	st := o.st
	st.opMu.Lock()
	defer st.opMu.Unlock()
	st.legOf(u, err)
}

// Result implements snapshot.SessionOperation. Only on a Route with a Policy that reads
// a response body does text take the room of one.
func (o *sessionOp) Result(ctx context.Context, text []byte) (snapshot.Reply, error) {
	if b := &o.st.route.Body; !b.ResponseGate && !b.DocumentGate {
		return snapshot.Reply{Status: http.StatusOK, Buffered: true, Body: text}, nil
	}
	if err := o.x.GateResult(ctx, text); err != nil {
		return snapshot.Reply{}, body.Wrap(err, body.SideResponse)
	}
	o.run.Response(ctx, executor.ResponseResult)
	return o.x.Reply(), nil
}

// Cancel implements snapshot.SessionOperation.
func (o *sessionOp) Cancel() {
	o.left.Store(true)
	o.stop(context.Canceled)
}

// End implements snapshot.SessionOperation. The quota Policies settle whatever ended
// the operation, its session included.
func (o *sessionOp) End(ctx context.Context, status int, code string) {
	reached := o.reached.Load()
	if reached {
		o.st.reached.Store(true)
	}
	// No onChunk Policy runs behind onLog.
	o.chunks.Close()
	o.x.SetFinal(filter.Final{Status: status, Code: code, Committed: status != 0, UpstreamReached: reached}, o.st.h.clk.Now().Sub(o.start))
	o.run.Settle(context.WithoutCancel(ctx))
	o.st.x.EndOperation(o.x)
	o.release()
}

// release gives back what the operation holds.
func (o *sessionOp) release() {
	h := o.st.h
	if o.timer != nil {
		o.timer.Stop()
	}
	o.stop(nil)
	if o.chunks != nil {
		o.chunks.Close()
	}
	o.run.Release()
	h.pool.Put(o.x)
	if o.shared {
		h.units.LeaveLongLived()
	}
	h.units.Release(1)
}
