// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package planner

import (
	"context"
	"crypto/rand"
	"encoding/binary"
	"errors"
	"fmt"
	"net/http"
	"runtime/debug"
	"slices"
	"sync"

	"github.com/wundergraph/graphql-go-tools/v2/pkg/engine/resolve"

	"github.com/ravindu-rev/ruralz/internal/graphql"
	"github.com/ravindu-rev/ruralz/internal/graphql/syntax"
)

// Resolver runs the plans of any number of Planners.
type Resolver struct {
	engine *resolve.Resolver
	// slots has room for as many as the engine runs at one time. The engine
	// would let a request wait for that even once it is over.
	slots chan struct{}
}

// NewResolver returns a Resolver that makes as many results at one time as
// results says, and at least one. Each holds a slot, from its first request to
// a subgraph until all of it is in memory: the wait for the subgraphs is in
// that, and the client is not. What is past them waits, so one slow subgraph
// can hold back every operation of the Resolver. Each event of a subscription
// is a result, and a subscription that waits for one holds no slot. ctx is the
// life of a goroutine of the engine.
func NewResolver(ctx context.Context, results int) *Resolver {
	results = max(1, results)
	// A subgraph's errors never come to the engine, so none of its options
	// says what a client sees of them.
	engine := resolve.New(ctx, resolve.ResolverOptions{
		MaxConcurrency: results, SubgraphErrorPropagationMode: resolve.SubgraphErrorPropagationModePassThrough,
	})
	return &Resolver{engine: engine, slots: make(chan struct{}, results)}
}

// The messages for operations that a plan cannot run.
const (
	messageMerge  = "the answers of the subgraphs do not fit together"
	messageEvent  = "an event of the subscription is no GraphQL result"
	messageErrors = "the errors that end the subscription are no GraphQL errors"
)

var (
	errSubscription   = errors.New("the operation is a subscription")
	errNoSubscription = errors.New("the operation is no subscription")
)

// Resolve runs a query or a mutation, and returns its result once all of it is
// in memory and the slot of r is free again: a client that takes it slowly
// holds back nobody. A subgraph that does not answer is an error in the
// result.
//
// The bytes of the result are taken from b, which is for them alone:
// graphql.NewResultBudget for a response, or graphql.NewEventBudget for a
// session. While the result is made, the Memory of b also holds what it is
// made of, the answers of the subgraphs and what they become in memory, within
// the bounds of b.Answers and b.Values. The caller frees b once the result is
// sent. Where there is none, b is freed already: on an error, and on a panic
// of a Transport, which is one of Resolve.
//
// The error of Resolve is that of ctx, that of the Memory of b, or a
// *graphql.Error: of the code of b for a result, or for answers, past its
// bounds, and of graphql.CodeResult where the answers cannot be joined.
func (c *Call) Resolve(ctx context.Context, r *Resolver, b *graphql.Budget) (*Result, error) {
	if c.Type == syntax.Subscription {
		return nil, errSubscription
	}
	return c.result(ctx, r, nil, b)
}

// result makes a result of c in the memory of b. For a subscription it begins
// with the data of event, which is nil for a query and a mutation, and has the
// errors of that before all others.
func (c *Call) result(ctx context.Context, r *Resolver, event *sent, b *graphql.Budget) (made *Result, err error) {
	defer func() {
		if made == nil {
			b.Free()
		}
	}()
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	h := newHeld(c, b)
	if event != nil {
		h.event = event.errors
		// An event is no larger than the answers to a query together.
		if err := b.Answers(int64(len(event.text))).Take(0); err != nil {
			return nil, err
		}
	}
	if event != nil && event.data == nil && event.errors != nil {
		// The engine would add an error of its own for a field that cannot be
		// null.
		h.nothing()
	} else if err := r.run(ctx, event, h); err != nil {
		return nil, err
	}
	return h.end()
}

// run has the engine write a result into h, which begins with the data of
// event. It has a slot of r, and one of the engine, until it returns, and the
// memory for what the result is made of.
func (r *Resolver) run(ctx context.Context, event *sent, h *held) error {
	select {
	case r.slots <- struct{}{}:
	case <-ctx.Done():
		return ctx.Err()
	}
	defer func() { <-r.slots }()
	own := h.call.context(ctx, event, h.memory)
	of := runningIn(own.Context()) //nolint:contextcheck // the context of own is derived from ctx.
	defer of.close()
	h.of = of
	var data []byte
	if event != nil && event.data != nil {
		if err := of.take(of.values, event.takes, event.takes); err != nil {
			return err
		}
		data = event.data
	}
	_, err := r.engine.ResolveGraphQLResponse(own, h.call.response, data, h)
	switch {
	case of.panicked != nil:
		panic(of.panicked)
	case ctx.Err() != nil:
		return ctx.Err()
	case of.past != nil:
		return of.past
	case err != nil:
		h.odd(h.call.named(err))
	default:
	}
	return nil
}

// named returns the error with which the engine ends, by the name of the
// subgraph whose answer it could not join to those of others.
func (c *Call) named(err error) error {
	var merge resolve.ErrMergeResult
	if !errors.As(err, &merge) {
		return err
	}
	for _, s := range c.sources {
		if merge.Subgraph == markOf(s.number) {
			return fmt.Errorf("subgraph %q: the answer does not fit at %q: %w", c.nameOf(s), merge.Path, merge.Reason)
		}
	}
	return err
}

// running is a Call while the engine makes one result of it.
type running struct {
	*Call
	// answers are what the requests came to that have errors or no answer,
	// and tallies count the objects of those that are for entities, both by
	// their numbers. One goroutine writes what there is for a request, and the
	// engine has all of these end before it writes the result.
	answers []answer
	tallies []*tally
	// event is set where the event that the result begins with has errors.
	event bool
	// lists are errors in the form of the engine's, as a JSON list, for the lists in the
	// data that are null in others, nil for none.
	lists []byte
	// result has the bytes that the client gets.
	result *graphql.Budget
	// stop ends the context of the requests.
	stop context.CancelFunc

	// mu guards what follows, for some requests run at one time.
	mu sync.Mutex
	// texts are the bytes of the answers, and values those of what they become. longest is
	// how long the longest of the answers is, or the event.
	texts, values *graphql.Budget
	longest       int64
	// past is why one of these has no more, and panicked the first panic of a
	// transport. The operation has ended with either.
	past     error
	panicked *legPanic
}

// take counts n bytes toward the bound of b, which is one of the two of r, and holds
// so many of memory. Without room for both the operation ends, as end says.
func (r *running) take(b *graphql.Budget, n, held int64) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.past == nil {
		if r.past = b.Count(n); r.past == nil {
			r.past = b.Reserve(held)
		}
		if r.past != nil {
			r.stop()
		}
	}
	return r.past
}

// end ends the operation for err, unless it has ended: what is underway of it is over,
// and nothing more is sent. It returns why the operation has ended.
func (r *running) end(err error) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.past == nil {
		r.past = err
		r.stop()
	}
	return r.past
}

// share is one of the two budgets of a running for a jsonval.Buffer, which may do
// with less than it asks for at first. So a refusal does not end the operation here.
type share struct {
	of     *running
	budget *graphql.Budget
}

// Reserve implements jsonval.Budget.
func (s share) Reserve(n int64) error {
	s.of.mu.Lock()
	defer s.of.mu.Unlock()
	return s.budget.Reserve(n)
}

// Release implements jsonval.Budget.
func (s share) Release(n int64) {
	s.of.mu.Lock()
	defer s.of.mu.Unlock()
	s.budget.Release(n)
}

// over reports whether the operation has ended before its time. The engine
// has returned, or writes the result.
func (r *running) over() bool { return r.past != nil || r.panicked != nil }

// close lets go of what the requests came to once the engine has returned, and gives
// the memory of it back.
func (r *running) close() {
	r.stop()
	r.answers, r.tallies, r.lists = nil, nil, nil
	r.texts.Free()
	r.values.Free()
}

// tallyOf returns the tally of the request with the number.
func (r *running) tallyOf(number int) *tally {
	if r.tallies[number] == nil {
		r.tallies[number] = newTally(share{r, r.values})
	}
	return r.tallies[number]
}

// short reports whether what s takes from others may be missing for an error.
// They all have answered by the time that s is sent.
func (r *running) short(s *source) bool {
	return r.event || slices.ContainsFunc(s.needs, func(n int) bool { return r.answers[n].bad() })
}

// runningKey is the key of a running in the context that it has.
type runningKey struct{}

// runningIn returns what the engine runs with ctx.
func runningIn(ctx context.Context) *running {
	r, _ := ctx.Value(runningKey{}).(*running)
	return r
}

// legPanic is a panic of the transport of a Leg. The engine sends requests
// that need nothing of each other in goroutines of its own, where a panic
// would end the process, so it is raised again where the result is asked for.
type legPanic struct {
	value any
	stack []byte
}

// Error returns the value of the panic and the stack that it had.
func (p *legPanic) Error() string {
	return fmt.Sprintf("planner: a request to a subgraph panicked: %v\n\n%s", p.value, p.stack)
}

// Fault returns the value of the panic and the stack that it had, for a caller that
// raises it again as one of its own.
func (p *legPanic) Fault() (value any, stack []byte) { return p.value, p.stack }

// Unwrap returns the value of the panic when it is an error.
func (p *legPanic) Unwrap() error {
	err, _ := p.value.(error)
	return err
}

// errOver is what the engine sees of a panic in a transport, and of an
// operation that has ended.
var errOver = errors.New("the operation has ended")

// guard, deferred where the engine calls what is Ruralz's own, keeps a panic
// for the end of the run, and has an error for the engine in its place.
func (r *running) guard(err *error) {
	if v := recover(); v != nil {
		r.mu.Lock()
		defer r.mu.Unlock()
		if r.panicked == nil {
			r.panicked = &legPanic{value: v, stack: debug.Stack()}
		}
		r.stop()
		*err = errOver
	}
}

// context returns what the engine runs c with, for a result in the memory of b
// that begins with event, or with nothing for nil. No other function makes one,
// so that no result is made without what keeps it apart from those of others.
func (c *Call) context(ctx context.Context, event *sent, b *graphql.Budget) *resolve.Context {
	r := &running{Call: c, answers: make([]answer, len(c.sources)), tallies: make([]*tally, len(c.sources)), result: b, values: b.Values()}
	if event != nil {
		r.longest, r.event = int64(len(event.text)), event.errors != nil
	}
	r.texts = b.Answers(r.longest)
	ctx, r.stop = context.WithCancel(ctx)
	own := resolve.NewContext(context.WithValue(ctx, runningKey{}, r))
	own.ExecutionOptions.DisableSubgraphRequestDeduplication = true
	own.ExecutionOptions.DisableInboundRequestDeduplication = true
	own.SubgraphHeadersBuilder = newSecret()
	return own
}

// secret stands for the hash of the headers that a request to a subgraph has.
// The engine puts it into the keys by which it shares requests, results and
// subscriptions. It is another one for each result, so none has the key of
// another, and nobody who does not know it can look for a variable that gives
// one.
type secret uint64

// newSecret returns 64 random bits, and never 0, which is no hash for the
// engine.
func newSecret() secret {
	for {
		var b [8]byte
		_, _ = rand.Read(b[:])
		if s := binary.NativeEndian.Uint64(b[:]); s != 0 {
			return secret(s)
		}
	}
}

// HeadersForSubgraph implements resolve.SubgraphHeadersBuilder. The headers
// are for the transport of a Leg to set, which has the context of the caller.
func (s secret) HeadersForSubgraph(string) (http.Header, uint64) { return nil, uint64(s) }

// HashAll implements resolve.SubgraphHeadersBuilder.
func (s secret) HashAll() uint64 { return uint64(s) }
