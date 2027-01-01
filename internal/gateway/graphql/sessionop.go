// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package graphql

import (
	"context"
	"errors"
	"net/http"
	"sync"
	"sync/atomic"
	"time"

	"github.com/ravindu-rev/ruralz/internal/errcode"
	"github.com/ravindu-rev/ruralz/internal/filter"
	"github.com/ravindu-rev/ruralz/internal/gateway/snapshot"
	"github.com/ravindu-rev/ruralz/internal/gateway/stream"
	"github.com/ravindu-rev/ruralz/internal/goroutine"
	gql "github.com/ravindu-rev/ruralz/internal/graphql"
	"github.com/ravindu-rev/ruralz/internal/graphql/syntax"
	"github.com/ravindu-rev/ruralz/internal/phase"
	"github.com/ravindu-rev/ruralz/internal/telemetry/emit"
)

// operation is one operation of a session: a query, a mutation or a subscription. A
// goroutine of its own runs it, admits it like a request of its own and hands its results
// to the client. As the taker of a subscription it gets one result for each event, and
// the answer to a query or a mutation is one result as well.
type operation struct {
	s  *session
	id string
	op snapshot.SessionOperation
	// out is the input of its legs, once the Policies have let it pass.
	out *snapshot.Outbound
	// half is the way of the results to the client, past the onChunk Policies of the
	// client chain, and head is how the message of each begins.
	half *stream.Half
	head []byte
	// say writes a message to the client, and cut reports whether the session ends,
	// when none goes out any more.
	say func(words) error
	cut func() bool
	// asked is when its client asked for it, and gone is closed once the id is free again.
	asked time.Time
	gone  chan struct{}
	// ending is set, under the mu of the session, once nothing but the last message is
	// left to say.
	ending bool

	// These are the goroutine's. from is the Upstream whose results the client gets, ""
	// before there is one. inHand is set while a session that has to go away waits for
	// the operation: all the time but for a subscription, which lasts, and for that while
	// a message of its service is on its way to the client. told is set once the client
	// knows how it ended, and status and code are what the Policies learn of that.
	from          string
	lasts, inHand bool
	told          bool
	status        int
	code          string

	// counted is set once the metrics have what became of the operation, and took has the
	// time that those of its type take, nil before that is known.
	counted atomic.Bool
	took    atomic.Pointer[emit.Histogram]

	// mu is held while a message of the operation goes out, and quiet is set once none
	// may, since the client has let go of it.
	mu    sync.Mutex
	quiet bool
}

var _ taker = (*operation)(nil)

// run runs the operation until it is over. ctx is its own.
func (o *operation) run(ctx context.Context) {
	defer goroutine.Catch(o.s.broke)
	// Whatever does not come to its end is a fault.
	o.code = codeFault
	defer o.release()
	defer func() { o.s.finish(ctx, o.op, o.status, o.code) }()
	defer o.count(emit.OperationFailed)
	if gen, err := o.perform(ctx); gen != nil {
		o.replied(ctx, gen)
	} else if err != nil {
		o.refused(ctx, err)
	}
}

// perform admits the operation and runs it. It returns the response with which a Policy
// has ended it, or the error that has refused it, before it ran.
func (o *operation) perform(ctx context.Context) (*filter.Response, error) {
	if gen := o.op.Admit(ctx); gen != nil {
		return gen, nil
	}
	on := o.s.of.on
	r, err := on.decode(ctx, o.op.Exchange(), true)
	if err != nil {
		return nil, err
	}
	o.op.SetProtocol(r)
	o.took.Store(&o.s.counts.Durations[typeIndex(r.admission.Operation().Type())])
	if r.live {
		if err := o.op.LongLived(); err != nil {
			return nil, err
		}
		o.lasts = true
		o.leave()
	}
	if gen := o.op.Phase(ctx, phase.OnRequestBody); gen != nil {
		return gen, nil
	}
	if o.out = o.op.Outbound(); r.live {
		on.subscribe(ctx, o.out, o)
	} else {
		on.answer(ctx, o.out, o)
	}
	return nil, nil
}

// typeIndex returns the emit.Operation* type of t.
func typeIndex(t syntax.OperationType) int {
	switch t {
	case syntax.Mutation:
		return emit.OperationMutation
	case syntax.Subscription:
		return emit.OperationSubscription
	case syntax.Query:
	}
	return emit.OperationQuery
}

// count has the metrics of the Route know what became of the operation, by the
// emit.Operation* result, unless they do.
func (o *operation) count(result int) {
	if o.counted.Swap(true) {
		return
	}
	o.s.count(result)
	if took := o.took.Load(); took != nil && result != emit.OperationRefused {
		(*took).Record(o.s.stripe, uint64(max(o.s.of.feeds.clk.Since(o.asked), 0)))
	}
}

// replied ends the operation with the response gen of a Policy, before a leg of it began.
func (o *operation) replied(ctx context.Context, gen *filter.Response) {
	result, err := answerOf(gen, o.memory())
	if err != nil {
		o.refused(ctx, err)
		return
	}
	o.op.Answered(&snapshot.UpstreamResponse{Status: gen.Status, Header: gen.Header, Live: true}, nil)
	o.over(ctx, o.next(ctx, result))
}

// enter implements holder: the session waits for the message that is in hand.
func (o *operation) enter() bool {
	o.inHand = o.inHand || o.s.loop.Enter()
	return o.inHand
}

// leave implements holder.
func (o *operation) leave() {
	if o.lasts {
		o.release()
	}
}

// release has the session wait no more for the operation.
func (o *operation) release() {
	if o.inHand {
		o.inHand = false
		o.s.loop.Leave()
	}
}

// open implements taker. What the Policies see of the response is that there is one: the
// client gets the results, and nothing of the header section of the service.
func (o *operation) open(_ context.Context, u *snapshot.UpstreamResponse) (*stream.Half, error) {
	o.from = u.Upstream
	o.op.Answered(&snapshot.UpstreamResponse{
		Status: http.StatusOK, Upstream: u.Upstream, Endpoint: u.Endpoint, Attempts: u.Attempts, Composed: u.Composed, Live: true,
	}, nil)
	return o.half, nil
}

// next implements taker: the result passes the onChunk Policies and goes out in a message
// of its own.
func (o *operation) next(ctx context.Context, result []byte) error {
	defer o.half.Done()
	out, end := o.half.Run(ctx, stream.Piece{Data: result})
	if err := spoiled(result, out, o.memory()); err != nil {
		return err
	}
	if len(out) > 0 {
		if err := o.tell(out); err != nil {
			return err
		}
	}
	return end
}

// memory returns the memory of what is made of a result on its way to the client.
func (o *operation) memory() gql.Memory { return &memory{half: o.half} }

// tell writes a result to the client.
func (o *operation) tell(result []byte) error {
	if err := o.write(words{o.head, result, []byte(gql.MessageTail)}); err != nil {
		return err
	}
	o.status = http.StatusOK
	return nil
}

// failed implements taker. The onChunk Policies see the errors as the result that they
// are, and what is left of them is the last message.
func (o *operation) failed(ctx context.Context, list []byte) error {
	defer o.half.Done()
	result, err := errorsOnly(o.half, list)
	if err != nil {
		return err
	}
	out, end := o.half.Run(ctx, stream.Piece{Data: result})
	if err := spoiled(result, out, o.memory()); err != nil {
		return err
	}
	if len(out) == 0 {
		return end
	}
	left, err := gql.ReadOutcome(out, o.memory())
	switch {
	case err != nil:
		return err
	case left.Data:
		if err := o.tell(out); err != nil {
			return err
		}
	case left.Errors != nil:
		o.told, o.status = true, http.StatusOK
		o.last(emit.OperationCompleted, o.s.speak.refused(o.id, refusal{list: left.Errors})...)
	}
	return end
}

// answered implements taker: the answer of a service is the one result of the operation,
// with the bounds of an event.
func (o *operation) answered(ctx context.Context, u *snapshot.UpstreamResponse) error {
	o.from = u.Upstream
	o.op.Answered(&snapshot.UpstreamResponse{
		Status: u.Status, Header: u.Header, Upstream: u.Upstream, Endpoint: u.Endpoint, Attempts: u.Attempts, Live: true,
	}, nil)
	f := &feed{feeds: o.s.of.feeds, o: o.out, u: u}
	defer f.close(ctx)
	if !o.enter() {
		return errLeft
	}
	if gen := u.Generated; gen != nil {
		result, err := answerOf(gen, o.memory())
		if err != nil {
			return err
		}
		return o.next(ctx, result)
	}
	text, err := f.whole(ctx)
	if err != nil {
		return err
	}
	has, err := outcome(u.Status, text, o.memory())
	if err != nil {
		return err
	}
	return o.result(ctx, text, has)
}

// result gives the client text, the one result of the operation, of which has is what it
// has. That of a query or a mutation passes the onResponse Policies that read a response
// body whole before, as the body of the response to a request does. A subscription runs
// without them, whatever its service answers.
func (o *operation) result(ctx context.Context, text []byte, has gql.Outcome) error {
	if !o.lasts {
		var err error
		if text, has, err = o.reviewed(ctx, text, has); err != nil {
			return err
		}
	}
	if !has.Data {
		return o.failed(ctx, has.Errors)
	}
	return o.next(ctx, text)
}

// reviewed returns what those Policies leave of the result text, which has to be a result
// still.
func (o *operation) reviewed(ctx context.Context, text []byte, has gql.Outcome) (left []byte, had gql.Outcome, err error) {
	r, err := o.op.Result(ctx, text)
	if err != nil {
		return nil, has, err
	}
	left = r.Body
	if r.Generated {
		// It is a result with data, or the error that ends the operation.
		if left, err = answerOf(&filter.Response{Status: r.Status, Code: r.Code, Detail: r.Detail, Body: r.Body}, o.memory()); err != nil {
			return nil, has, err
		}
	}
	if same(text, left) {
		return left, has, nil
	}
	has, err = gql.ReadOutcome(left, o.memory())
	switch none := (*gql.Error)(nil); {
	case errors.As(err, &none), err == nil && !has.Data && has.Errors == nil:
		return nil, has, errcode.Wrap(codeSpoiled, errSpoiled)
	case err != nil:
		return nil, has, err
	default:
		return left, has, nil
	}
}

// refused implements taker.
func (o *operation) refused(ctx context.Context, err error) {
	o.ended(ctx, err, emit.OperationRefused)
}

// over implements taker.
func (o *operation) over(ctx context.Context, err error) { o.ended(ctx, err, emit.OperationFailed) }

// ended has the client and the Policies learn how the operation ended, which is complete or
// has the error err, and the log what is behind that. A client that has let go of it, or
// whose session ends, is told nothing. result is that of an operation with an error.
func (o *operation) ended(ctx context.Context, err error, result int) {
	if err != nil {
		o.op.Answered(nil, err)
	}
	var end []words
	switch {
	case err == nil || errors.Is(err, stream.ErrEnd):
		o.code, result = "", emit.OperationCompleted
		if o.status == 0 {
			o.status = http.StatusOK
		}
		end = []words{o.s.speak.complete(o.id)}
	case errors.Is(err, errLeft) || o.cut() || o.hushed():
		o.code, result = "", emit.OperationCanceled
	default:
		o.s.of.feeds.failed(ctx, o.from, err)
		r := o.s.of.feeds.refusal(err)
		o.code = r.code
		if o.status == 0 {
			o.status = r.status
		}
		end = o.s.speak.refused(o.id, r)
	}
	if !o.told {
		o.last(result, end...)
	}
}

// last writes the last messages of the operation, none for a client that is told nothing,
// and lets go of its id. It counts among those of the session until its client can know
// that it is over, and no longer. By then the metrics have its result.
func (o *operation) last(result int, end ...words) {
	o.count(result)
	o.s.settle(o)
	if len(end) > 0 && o.enter() {
		_ = o.write(end...)
	}
	o.s.forget(o)
	close(o.gone)
	// Its service may have a goodbye to take still, for which no client waits.
	o.release()
}

// write writes messages to the client, unless that takes none of the operation any more.
func (o *operation) write(messages ...words) error {
	o.mu.Lock()
	defer o.mu.Unlock()
	for _, w := range messages {
		if o.quiet || o.cut() {
			return errLeft
		}
		if err := o.say(w); err != nil {
			return errLeft
		}
	}
	return nil
}

// hush has nothing of the operation go out any more, once the message is out that is on
// its way.
func (o *operation) hush() {
	o.mu.Lock()
	defer o.mu.Unlock()
	o.quiet = true
}

// hushed reports whether hush was called.
func (o *operation) hushed() bool {
	o.mu.Lock()
	defer o.mu.Unlock()
	return o.quiet
}
