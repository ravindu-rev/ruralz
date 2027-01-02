// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package graphql

import (
	"bytes"
	"context"
	"errors"
	"io"
	"net/http"

	"github.com/ravindu-rev/ruralz/internal/errcode"
	"github.com/ravindu-rev/ruralz/internal/filter"
	"github.com/ravindu-rev/ruralz/internal/gateway/body"
	"github.com/ravindu-rev/ruralz/internal/gateway/composition"
	"github.com/ravindu-rev/ruralz/internal/gateway/snapshot"
	"github.com/ravindu-rev/ruralz/internal/gateway/stream"
	"github.com/ravindu-rev/ruralz/internal/gateway/upstream"
	"github.com/ravindu-rev/ruralz/internal/gateway/upstream/resilience"
	gql "github.com/ravindu-rev/ruralz/internal/graphql"
	"github.com/ravindu-rev/ruralz/internal/graphql/planner"
)

// errNoRun is a request to a subgraph that belongs to no operation of a Supergraph.
var errNoRun = errors.New("graphql: a request to a subgraph without its operation")

// subgraph is the way of a Supergraph to one of its subgraphs, by which the planner
// sends the requests of its plans (planner.Leg.Transport): each goes out on the leg
// of the subgraph's Upstream, with the Policies, the retries, the circuit breaker
// and the credentials of that.
type subgraph struct {
	of *Supergraph
	// name is that of the subgraph, path where it is called, and upstream the name
	// of the Upstream that leg goes to.
	name, path, upstream string
	leg                  composition.Leg
	// most is limits.maxResponseBodyBytes, the most that a Policy of the Upstream
	// reads of an answer.
	most int64
}

var _ http.RoundTripper = (*subgraph)(nil)

// run is one operation on its way through the subgraphs. Its requests come from
// goroutines of the engine, and each has a fetch of its own; the goroutine of the
// client's request reads these once the engine has ended all others.
type run struct {
	o *snapshot.Outbound
	// fetches are the requests of the plan, by their numbers. For a subscription they are
	// those of the event at hand.
	fetches []fetch
	// events is the subscription at the subgraph that the events come from, nil for an
	// operation with one result; open takes it and hold waits for its messages, as those
	// of a feed do.
	events *feed
	open   func(ctx context.Context, u *snapshot.UpstreamResponse) (*stream.Half, error)
	hold   holder
}

// fetch is one request to a subgraph.
type fetch struct {
	// ran is set once its leg has ended, whatever it came to, with the Upstream, the
	// last Endpoint and the attempts of that.
	ran                bool
	upstream, endpoint string
	attempts           int
	// answered is set for one that brought an answer, of whose header fields part has
	// those that the ones of the result come from.
	answered bool
	part     composition.Part
	// unit gives the in-flight unit back, and answer ends the attempt; both are nil
	// where there is nothing to do.
	unit   func()
	answer io.Closer
}

// end gives back what the request holds. Another end does nothing.
func (f *fetch) end() {
	if c := f.answer; c != nil {
		f.answer = nil
		_ = c.Close()
	}
	if u := f.unit; u != nil {
		f.unit = nil
		u()
	}
}

// reset ends the requests whose answers nobody has read to their end, and readies r for
// those of the next event.
func (r *run) reset() {
	for i := range r.fetches {
		r.fetches[i].end()
	}
	clear(r.fetches)
}

// close ends all that is left of the operation, whose context is ctx.
func (r *run) close(ctx context.Context) {
	for i := range r.fetches {
		r.fetches[i].end()
	}
	if r.events != nil {
		r.events.close(ctx)
	}
}

// last returns the last request of the plan whose leg ran, nil for none: the one
// that the access record describes.
func (r *run) last() *fetch {
	for i := len(r.fetches) - 1; i >= 0; i-- {
		if f := &r.fetches[i]; f.ran {
			return f
		}
	}
	return nil
}

// describe has u say what the access record says of the last leg that ran.
func (r *run) describe(u *snapshot.UpstreamResponse) {
	if f := r.last(); f != nil {
		u.Upstream, u.Endpoint, u.Attempts = f.upstream, f.endpoint, f.attempts
	}
}

// parts returns the answers that a result is made of.
func (r *run) parts() []composition.Part {
	parts := make([]composition.Part, 0, len(r.fetches))
	for i := range r.fetches {
		if f := &r.fetches[i]; f.answered {
			parts = append(parts, f.part)
		}
	}
	return parts
}

// failed returns err, with which the operation ends, and beside it what the access
// record says of the last leg that ran.
func (r *run) failed(err error) error {
	f := r.last()
	if f == nil {
		return err
	}
	return &upstream.LegError{Upstream: f.upstream, Endpoint: f.endpoint, Attempts: f.attempts, Err: err}
}

// runKey is the key of a run in the context of its requests.
type runKey struct{}

// RoundTrip implements http.RoundTripper for a request of the planner. The answer is
// that of the subgraph, whatever its status, or the one that a Policy of the leg has
// made in its place. A leg without a response is an error, and so is a denial with a
// code by such a Policy. A fault in the leg is recovered as the failure of this one
// request.
func (g *subgraph) RoundTrip(r *http.Request) (answer *http.Response, err error) {
	ctx := r.Context()
	of, _ := ctx.Value(runKey{}).(*run)
	number, text := planner.RequestOf(r)
	if of == nil || number < 0 || number >= len(of.fetches) {
		return nil, errNoRun
	}
	f := &of.fetches[number]
	defer func() {
		if v := recover(); v != nil {
			answer, err = nil, g.fault(ctx, v)
		}
		if err != nil {
			f.end()
		}
	}()
	if units := g.of.engine.units; units != nil {
		if err := units.Acquire(1); err != nil {
			return nil, err
		}
		f.unit = func() { units.Release(1) }
	}
	own := worded(of.o, text, accepted)
	own.Idempotency = snapshot.IdempotentIf(!planner.Mutates(r))
	u, err := g.send(ctx, of, f, own)
	if err != nil {
		return nil, err
	}
	if made := u.Generated; made != nil {
		if made.Code != "" {
			return nil, errcode.Errorf(made.Code, "a Policy of the leg answered with the status %d", made.Status)
		}
		f.answered, f.part.Header = true, composition.PartHeader(made.Header)
		f.end()
		// The status is not the made one: that would say of the subgraph that it
		// has failed.
		return &http.Response{StatusCode: http.StatusOK, Body: io.NopCloser(bytes.NewReader(made.Body)), Request: r}, nil
	}
	f.answered, f.part.Header = true, composition.PartHeader(u.Header)
	return &http.Response{StatusCode: u.Status, Body: g.body(ctx, f, u.Body), Request: r}, nil
}

// send runs the leg of the request f, which is own, for the client's request of the run
// of. Of the latter the subgraph gets the header fields that go on with a fixed operation
// too (outgoingHeader), and nothing else.
func (g *subgraph) send(ctx context.Context, of *run, f *fetch, own *snapshot.Outbound) (*snapshot.UpstreamResponse, error) {
	clk, o := g.of.engine.clk, of.o
	f.part.Sent = clk.Now()
	u, err := g.leg.Leg(ctx, own, upstream.Target{
		Step: g.name, Method: http.MethodPost, Path: g.path, MaxBodyBytes: g.most,
	})
	f.part.Received = clk.Now()
	f.ran, f.upstream = true, g.upstream
	if err != nil {
		if le := (*upstream.LegError)(nil); errors.As(err, &le) {
			f.endpoint, f.attempts = le.Endpoint, le.Attempts
		}
		return nil, err
	}
	f.endpoint, f.attempts = u.Endpoint, u.Attempts
	if u.Generated == nil && o.Hooks != nil {
		// An answer that is a stream of messages passes the onChunk Policies of
		// its leg while it is read, as that of a composition step does.
		o.Hooks.Whole(ctx, u)
	}
	if u.Body != nil {
		f.answer = u.Body
	}
	return u, nil
}

// fault records v, which the request to g has panicked with, and returns the error
// that the request fails with.
func (g *subgraph) fault(ctx context.Context, v any) error {
	g.of.logPanic(ctx, g, v)
	return errcode.Wrap(gql.CodeResult, errPanic)
}

// body returns the body rc of the answer to the request f. The planner takes the
// memory for its bytes from the result as it reads them. Its errors have the codes
// of a composition step's (docs/architecture/03-data-plane.md "Composition engine").
func (g *subgraph) body(ctx context.Context, f *fetch, rc io.ReadCloser) io.ReadCloser {
	b := &answerBody{
		f:      f,
		failed: func(err error) error { return readError(ctx, err) },
		fault:  func(v any) error { return g.fault(ctx, v) },
	}
	if rc != nil {
		b.whole.R = rc
	}
	return b
}

// answerBody is the body of a subgraph's answer. One goroutine reads and closes it.
type answerBody struct {
	f     *fetch
	whole stream.Gated
	// failed gives the error of a read its code, and fault makes one of a panic.
	failed func(error) error
	fault  func(v any) error
}

// Read implements io.Reader.
func (b *answerBody) Read(p []byte) (n int, err error) {
	defer func() {
		if v := recover(); v != nil {
			n, err = 0, b.fault(v)
		}
	}()
	if b.whole.R == nil {
		return 0, io.EOF
	}
	n, err = b.whole.Read(p)
	if err != nil && !errors.Is(err, io.EOF) {
		err = b.failed(err)
	}
	return n, err
}

// Close implements io.Closer: it ends the request.
func (b *answerBody) Close() error {
	b.f.end()
	return nil
}

// readError returns err, the error of reading an answer, with its code: that of the
// Policy or the cap that ended a stream, 503 RZ-RT-004 for a spent buffer budget,
// RZ-UP-003 at a deadline, and RZ-UP-004 for an answer that ends too soon.
func readError(ctx context.Context, err error) error {
	if _, ok := errcode.CodeOf(err); ok {
		return err
	}
	code := resilience.CodeReset
	switch {
	case errors.Is(err, filter.ErrTooLarge):
		code = gql.CodeResult
	case errors.Is(err, filter.ErrBudget):
		code = body.CodeBudget
	case resilience.Classify(ctx, err) == resilience.KindTimeout:
		code = resilience.CodeTimeout
	default:
	}
	return errcode.Errorf(code, "read the answer: %w", err)
}
