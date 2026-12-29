// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package graphql

import (
	"context"
	"errors"
	"io"
	"log/slog"
	"net/http"
	"runtime/debug"
	"strconv"
	"sync"

	"github.com/ravindu-rev/ruralz/internal/errcode"
	"github.com/ravindu-rev/ruralz/internal/filter"
	"github.com/ravindu-rev/ruralz/internal/gateway/body"
	"github.com/ravindu-rev/ruralz/internal/gateway/composition"
	"github.com/ravindu-rev/ruralz/internal/gateway/snapshot"
	"github.com/ravindu-rev/ruralz/internal/gateway/upstream/resilience"
	gql "github.com/ravindu-rev/ruralz/internal/graphql"
	"github.com/ravindu-rev/ruralz/internal/graphql/planner"
	"github.com/ravindu-rev/ruralz/internal/telemetry/emit"
)

// notStored is the Cache-Control of a result that says only what the subgraphs had
// to say at that moment.
const notStored = "no-store"

// errOver is an operation whose time is over, or whose client is gone.
var errOver = errors.New("graphql: the time of the operation is over")

// resolve runs call, the operation that the request of o has or stands for, and
// returns a response with its result: status 200 whatever became of a subgraph, and
// the header fields of a merged response (docs/architecture/07-multi-protocol.md
// "Results"). All of the result is in memory by then, no request to a subgraph is
// left, and no in-flight unit is held for one. Its error is that of result.
func (s *Supergraph) resolve(ctx context.Context, o *snapshot.Outbound, call *planner.Call) (*snapshot.UpstreamResponse, error) {
	defer rethrow()
	of := &run{o: o, fetches: make([]fetch, call.Requests)}
	defer of.close(ctx)
	b := s.newResult(o.Stripe)
	r, err := s.result(ctx, of, call, b.budget)
	if err != nil {
		_ = b.Close()
		return nil, err
	}
	b.text = r.Text
	u := s.response(of, r)
	u.Body = b
	return u, nil
}

// response returns the response with the result r of the run of, but for its body.
func (s *Supergraph) response(of *run, r *planner.Result) *snapshot.UpstreamResponse {
	h := http.Header{
		"Content-Type":   {gql.MediaTypeJSON},
		"Content-Length": {strconv.Itoa(len(r.Text))},
	}
	parts := of.parts()
	if r.Errors > 0 {
		// What is missing may be there for the next request, so no cache keeps the result.
		parts = append(parts, composition.Part{Header: http.Header{"Cache-Control": {notStored}}})
	}
	composition.SetCaching(h, of.o.X, parts, s.engine.clk.Now())
	u := &snapshot.UpstreamResponse{Status: http.StatusOK, Header: h, Composed: true}
	of.describe(u)
	return u
}

// result runs call for of and returns the result, whose bytes are taken from b.
//
// Its error is why there is none, with its code and with the leg that the access record
// describes: that of the operation (a *graphql.Error), a spent buffer budget, or the end
// of the request's time, which is told from the clock and not by which of the two came
// first, the last answer or the deadline.
func (s *Supergraph) result(ctx context.Context, of *run, call *planner.Call, b *gql.Budget) (*planner.Result, error) {
	r, err := call.Resolve(context.WithValue(ctx, runKey{}, of), s.engine.places(), b)
	deadline := of.o.Deadline
	if ctx.Err() != nil || !deadline.IsZero() && !s.engine.clk.Now().Before(deadline) {
		return nil, of.failed(expired(of.last() != nil))
	}
	if err != nil {
		return nil, of.failed(coded(err))
	}
	if attrs := s.feeds.behind(ctx, "", r.Causes...); attrs != nil {
		s.feeds.log.LogAttrs(ctx, slog.LevelDebug, "a GraphQL result has errors", attrs...)
	}
	return r, nil
}

// answer runs call, the query or the mutation that the request of o has on a session, for
// t. Its result is one message to the client, with the bounds of an event and in the
// memory of that. To the Policies it is the body of the response that a request gets.
func (s *Supergraph) answer(ctx context.Context, o *snapshot.Outbound, call *planner.Call, t *operation) {
	defer rethrow()
	of := &run{o: o, fetches: make([]fetch, call.Requests)}
	defer of.close(ctx)
	b := gql.NewEventBudget(s.limits.MaxChunkBytes, &memory{half: t.half})
	defer b.Free()
	r, err := s.result(ctx, of, call, b)
	// The answers have become the result, which a client may take slowly.
	of.close(ctx)
	if err == nil {
		u := s.response(of, r)
		u.Live = true
		t.op.Answered(u, nil)
		err = t.result(ctx, r.Text, gql.Outcome{Data: true})
	}
	t.over(ctx, err)
}

// expired returns the error of a request whose time is over: 504 RZ-UP-003 once a
// leg ran, else 504 RZ-RT-007.
func expired(ran bool) error {
	return errcode.Wrap(resilience.ExpiryCode(ran, false), errOver)
}

// coded gives err, which keeps an operation from its result, the code that the
// request fails with: its own, or RZ-RT-004 for a spent buffer budget. Any other
// error is a fault and has none.
func coded(err error) error {
	var e *gql.Error
	switch {
	case errors.As(err, &e):
		return errcode.Wrap(e.Code, err)
	case errors.Is(err, filter.ErrBudget):
		return errcode.Wrap(body.CodeBudget, err)
	default:
		return err
	}
}

// rethrow, deferred around the work of the planner, raises a panic of it again with
// the stack that it had (faultOf).
func rethrow() {
	if v := recover(); v != nil {
		panic(faultOf(v))
	}
}

// faultOf returns v, what recover has returned to the function that calls it, as the
// fault that is raised again on the goroutine of the client's request. One that comes
// from another goroutine keeps the stack that it had there: the engine of the planner
// runs in goroutines of its own, and the planner brings their panics as any value that
// has a method Fault.
func faultOf(v any) snapshot.Fault {
	switch p := v.(type) {
	case snapshot.Fault:
		return p
	case interface {
		Fault() (value any, stack []byte)
	}:
		value, stack := p.Fault()
		return snapshot.Fault{Value: value, Stack: stack}
	default:
		return snapshot.Fault{Value: v, Stack: debug.Stack()}
	}
}

// errClosed is a read of a result after Close.
var errClosed = errors.New("graphql: the result is closed")

// result is the body of a response that has the result of an operation. The buffer
// budget holds its bytes, and those of what it is made of meanwhile, until Close. It
// is safe for concurrent use once it is a body.
type result struct {
	acct   body.Account
	budget *gql.Budget

	mu     sync.Mutex
	text   []byte
	closed bool
}

// newResult returns the body for one result of s, whose reservations are recorded
// on the stripe.
func (s *Supergraph) newResult(stripe emit.Stripe) *result {
	b := &result{}
	b.acct.Bind(s.engine.budget, body.Gate, stripe)
	b.budget = gql.NewResultBudget(s.limits.MaxResponseBodyBytes, &b.acct)
	return b
}

// Read implements io.Reader.
func (b *result) Read(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	switch {
	case b.closed:
		return 0, errClosed
	case len(b.text) == 0:
		return 0, io.EOF
	default:
	}
	n := copy(p, b.text)
	b.text = b.text[n:]
	return n, nil
}

// Close implements io.Closer: it gives the memory back, once.
func (b *result) Close() error {
	b.mu.Lock()
	defer b.mu.Unlock()
	if !b.closed {
		b.closed, b.text = true, nil
		b.budget.Free()
	}
	return nil
}
