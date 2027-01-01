// Copyright 2027 Revington
// SPDX-License-Identifier: Apache-2.0

package upstream

import (
	"bytes"
	"cmp"
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptrace"
	"reflect"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/ravindu-rev/ruralz/internal/filter"
	"github.com/ravindu-rev/ruralz/internal/gateway/body"
	"github.com/ravindu-rev/ruralz/internal/gateway/snapshot"
	"github.com/ravindu-rev/ruralz/internal/gateway/upstream/health"
	"github.com/ravindu-rev/ruralz/internal/gateway/upstream/resilience"
	"github.com/ravindu-rev/ruralz/internal/goroutine"
	"github.com/ravindu-rev/ruralz/internal/goroutine/goroutinetest"
	"github.com/ravindu-rev/ruralz/internal/telemetry/emit"
	"github.com/ravindu-rev/ruralz/pkg/config/v1alpha1"
)

// Tests of hedging (docs/architecture/09-traffic-management-and-resilience.md
// "Hedging"). Their attempts wait in the transport for the test to answer them, so the
// test and no clock says which of two attempts ends first.

// hedgeAfter is the hedgeDelay of these Upstreams.
const hedgeAfter = 80 * time.Millisecond

// The Endpoints of these Upstreams, in the order in which lowSource picks them.
const (
	epA = "10.0.0.1:80"
	epB = "10.0.0.2:80"
	epC = "10.0.0.3:80"
)

// answerFunc ends the round trip of a request.
type answerFunc func(*http.Request) (*http.Response, error)

// says answers with status and text.
func says(status int, text string) answerFunc {
	return func(r *http.Request) (*http.Response, error) {
		resp := okResponse(r, text)
		resp.StatusCode = status
		return resp, nil
	}
}

// breaks fails the round trip with err.
func breaks(err error) answerFunc {
	return func(*http.Request) (*http.Response, error) { return nil, err }
}

// errBroken is the error of a connection that broke off.
var errBroken = errors.New("connection reset by peer")

// shot is one attempt in the transport of a duel.
type shot struct {
	req *http.Request
	// host is the Endpoint, and body what the attempt sent.
	host, body string
	// reply ends the round trip.
	reply chan answerFunc
	// ended is closed once the round trip is over, and canceled says that its context
	// ended it.
	ended    chan struct{}
	canceled atomic.Bool
}

// duel is the Upstream orders with the two Endpoints epA and epB, one retry and a
// hedgeDelay, and the transport of its attempts.
type duel struct {
	*fixture
	met *metrics
	set *Set
	up  *Upstream
	// shots are the attempts that went out.
	shots chan *shot
	// deaf are the Endpoints whose round trip goes on when its context ends, until it
	// gets a reply, and away those to which no connection comes about.
	deaf, away map[string]bool
}

// newDuel returns a duel whose configuration edit changes.
func newDuel(t *testing.T, edit func(*Config)) *duel {
	t.Helper()
	return newDuelWith(t, nil, edit)
}

// newDuelWith is newDuel with the options of the Manager changed by with.
func newDuelWith(t *testing.T, with func(*Options), edit func(*Config)) *duel {
	t.Helper()
	d := &duel{fixture: newFixture(t), met: newMetrics(), shots: make(chan *shot, 8), deaf: map[string]bool{}, away: map[string]bool{}}
	opts := Options{Clock: d.clk, Rand: lowSource{}, Status: d.status, Tracer: d.tracer, Send: d}
	if with != nil {
		with(&opts)
	}
	d.m = NewManager(opts)
	d.reload(edit)
	return d
}

// reload puts the configuration that edit makes of the first one in force.
func (d *duel) reload(edit func(*Config)) {
	d.t.Helper()
	c := Config{Upstream: newUpstream("orders", epA, epB), Metrics: d.met.m}
	c.Upstream.Spec.Retries = &v1alpha1.Retries{Attempts: ptr[int32](1), HedgeDelay: dur(hedgeAfter)}
	if edit != nil {
		edit(&c)
	}
	d.set = d.compile(nil, c)
	d.up = d.upstream(d.set, "orders")
}

// RoundTrip implements http.RoundTripper.
func (d *duel) RoundTrip(r *http.Request) (*http.Response, error) {
	s := &shot{req: r, host: r.URL.Host, reply: make(chan answerFunc, 1), ended: make(chan struct{})}
	if ct := httptrace.ContextClientTrace(r.Context()); ct != nil && ct.GotConn != nil && !d.away[s.host] {
		ct.GotConn(httptrace.GotConnInfo{})
	}
	b, err := io.ReadAll(r.Body)
	_ = r.Body.Close()
	if err != nil {
		return nil, err
	}
	s.body = string(b)
	defer close(s.ended)
	d.shots <- s
	select {
	case f := <-s.reply:
		return f(r)
	case <-r.Context().Done():
		s.canceled.Store(true)
		if d.deaf[s.host] {
			return (<-s.reply)(r)
		}
		return nil, context.Cause(r.Context())
	}
}

// next returns the next attempt that goes out.
func (d *duel) next() *shot {
	d.t.Helper()
	select {
	case s := <-d.shots:
		return s
	case <-time.After(10 * time.Second):
		d.t.Fatal("no attempt went out")
		return nil
	}
}

// both runs the leg of o until its first attempt and the hedge are out.
func (d *duel) both(ctx context.Context, o *snapshot.Outbound) (leg <-chan legResult, first, hedge *shot) {
	d.t.Helper()
	leg = goLeg(ctx, d.up, o)
	first = d.next()
	d.clk.Advance(hedgeAfter)
	hedge = d.next()
	if hedge.host == first.host {
		d.t.Errorf("the hedge went to %s, like the first attempt", hedge.host)
	}
	return leg, first, hedge
}

// watched is goLeg for a test that has to see how far the leg has come, which its state
// says.
func (d *duel) watched(ctx context.Context, o *snapshot.Outbound) (*legState, <-chan legResult) {
	ls, ch := d.m.getLeg(), make(chan legResult, 1)
	go func() {
		var res legResult
		defer func() { ch <- res }()
		defer d.m.putLeg(ls)
		if res.err = ls.init(ctx, d.up, o, Target{}); res.err == nil {
			res.r, res.err = ls.run(ctx)
		}
	}()
	return ls, ch
}

// alone checks that no attempt is out but those that the test knows, once every hedge
// that was due has been decided about.
func (d *duel) alone(what string) {
	d.t.Helper()
	none := make(chan struct{})
	go func() {
		d.m.hedges.wait()
		close(none)
	}()
	select {
	case s := <-d.shots:
		d.t.Fatalf("%s: an attempt went out to %s", what, s.host)
	case <-none:
	case <-time.After(10 * time.Second):
		d.t.Fatalf("%s: the hedge waits for something", what)
	}
}

// judged waits until the results of n attempts are counted.
func (d *duel) judged(n int) {
	d.t.Helper()
	waitFor(d.t, fmt.Sprintf("the results of %d attempts", n), func() bool { return len(d.met.attempts.list()) == n })
}

// ledger is how a leg went and what was counted for it.
type ledger struct {
	// answer is the status and body of the response with its Endpoint, the status of
	// that of a Policy, or the code of the error.
	answer string
	// attempts are those of the leg, and counted the results of those which ended by
	// themselves.
	attempts int
	counted  []string
	// retries are the retries with the hedge among them, and refused those that the
	// retry budget had no room for.
	retries, refused uint64
	// won and lost are the hedges.
	won, lost uint64
	// legs are those that the breaker counted, and failed the failures among them.
	legs, failed int
	// errors are the failures of each Endpoint.
	errors []int
}

// check compares how the leg res of o went with want, and then that nothing of its
// attempts is left.
func (d *duel) check(res legResult, want ledger) {
	d.t.Helper()
	var got ledger
	switch {
	case res.err != nil:
		var leg *LegError
		if !errors.As(res.err, &leg) {
			d.t.Fatalf("Leg: %v", res.err)
		}
		got.answer, got.attempts = codeOf(res.err), leg.Attempts
	case res.r.Generated != nil:
		got.answer, got.attempts = fmt.Sprintf("Policy %d", res.r.Generated.Status), res.r.Attempts
	default:
		got.answer, got.attempts = fmt.Sprintf("%d %q from %s", res.r.Status, readAll(d.t, res.r), res.r.Endpoint), res.r.Attempts
	}
	d.idle()
	got.counted = d.met.attempts.list()
	got.retries, got.refused = d.met.retries.get(), d.met.budget.get()
	got.won, got.lost = d.met.hedges[emit.HedgeWon].get(), d.met.hedges[emit.HedgeLost].get()
	st := d.up.rt.res.Breaker().Stats()
	got.legs, got.failed = st.WindowLegs, st.WindowFailures
	for _, e := range d.up.rt.tracker.Status(d.clk.Now()) {
		got.errors = append(got.errors, e.ConsecutiveErrors)
	}
	if want.errors == nil {
		want.errors = make([]int, len(got.errors))
	}
	if !reflect.DeepEqual(got, want) {
		d.t.Errorf("the leg went\n%+v, want\n%+v", got, want)
	}
}

// idle checks that no attempt holds anything any more: slots, counts, units of the
// retry budget, pools, timers and spans.
func (d *duel) idle() {
	d.t.Helper()
	d.alone("at the end")
	res := d.up.rt.res
	if n := res.Bulkhead().InFlight(); n != 0 {
		d.t.Errorf("%d bulkhead slots are held", n)
	}
	if originals, retries := res.Budget().InFlight(); originals != 0 || retries != 0 {
		d.t.Errorf("the retry budget holds %d legs and %d retries", originals, retries)
	}
	tab, _ := d.up.bal.bal.Load().Payload().(*table)
	for _, e := range tab.eps {
		if n := e.st.inflight.Load(); n != 0 {
			d.t.Errorf("%d attempts are in flight to %s", n, e.st.identity)
		}
		for _, p := range e.st.pools.Load().list() {
			if n := p.state.Load(); n != 0 {
				d.t.Errorf("%d attempts hold the pool of %s", n, e.st.identity)
			}
		}
	}
	for _, e := range d.up.rt.tracker.Status(d.clk.Now()) {
		if e.Stalled != 0 {
			d.t.Errorf("%d attempts to %s are stalled", e.Stalled, e.Identity)
		}
	}
	if n := d.clk.Pending(); n != 0 {
		d.t.Errorf("%d timers run", n)
	}
	if started, ended := d.tracer.started.Load(), len(d.tracer.list()); started != int64(ended) {
		d.t.Errorf("%d of %d spans have ended", ended, started)
	}
}

// slots are the bulkhead slots in use.
func (d *duel) slots() int { return d.up.rt.res.Bulkhead().InFlight() }

// get returns a GET whose Policies are h, nil for none.
func get(h *hooks) *snapshot.Outbound {
	o := outbound(exchange(http.MethodGet, "/v1/orders/42"), nil)
	if h != nil {
		o.Hooks = h
	}
	return o
}

// retryOn is a retryOn that is always b.
func retryOn(b bool) func(*Config) {
	return func(c *Config) { c.RetryOn = &program{b: b} }
}

// retries changes the retries of an Upstream.
func retries(edit func(*v1alpha1.Retries)) func(*Config) {
	return func(c *Config) { edit(c.Upstream.Spec.Retries) }
}

// described makes the Upstream a grpc one, whose descriptors declare an idempotency level
// for the unary methods at paths.
func described(paths ...string) func(*Config) {
	return func(c *Config) {
		c.Upstream.Spec.Protocol = v1alpha1.UpstreamProtocolGRPC
		c.Repeatable = func(path string) bool { return slices.Contains(paths, path) }
	}
}

// protocol gives the Upstream the protocol p, which is without descriptors for a grpc
// one.
func protocol(p v1alpha1.UpstreamProtocol) func(*Config) {
	return func(c *Config) { c.Upstream.Spec.Protocol = p }
}

// other is a procedure besides the one that the calls of these tests make.
const other = "/shop.Orders/Cancel"

// requested makes a request by method.
func requested(method string) func(*testing.T) *snapshot.Outbound {
	return func(*testing.T) *snapshot.Outbound { return outbound(exchange(method, "/v1/orders/42"), nil) }
}

// queried makes a GraphQL request by method, whose operation may come twice as i says.
func queried(method string, i snapshot.Idempotency) func(*testing.T) *snapshot.Outbound {
	return func(t *testing.T) *snapshot.Outbound {
		o := outbound(exchange(method, "/graphql"), nil)
		if method == http.MethodPost {
			o.Body = gatedBody(t, `{"query":"{orders{id}}"}`)
		}
		o.Idempotency = i
		return o
	}
}

// called makes a unary call of procedure.
func called(t *testing.T) *snapshot.Outbound { return unaryCall(t, "id=42", nil) }

// redirected makes a unary call of procedure of which a Policy of the Upstream makes
// one of other.
func redirected(t *testing.T) *snapshot.Outbound {
	return unaryCall(t, "id=42", &hooks{onRequest: func(leg *filter.Leg) *filter.Response {
		leg.Request.URL.Path = other
		return nil
	}})
}

// remade makes a request by the method client in whose place the leg sends one by the
// method sent, which may come twice as i says: a call of procedure to a grpc Upstream, or
// what an http one gets for a call.
func remade(client, sent string, i snapshot.Idempotency) func(*testing.T) *snapshot.Outbound {
	return func(*testing.T) *snapshot.Outbound {
		o := outbound(exchange(client, "/v1/orders/42"), nil)
		o.Messages.MaxBytes = 1 << 20
		o.Transcoded = &transcoding{sent: &snapshot.Sent{
			Method: sent, Path: procedure, Header: http.Header{}, Body: body.NewMade([]byte("id=42"), sent == http.MethodPost), Idempotency: i,
		}}
		return o
	}
}

// TestHedgeWins checks a hedge that answers first: it goes out hedgeDelay after the
// first attempt, to the other Endpoint, with the same request, and its answer is the
// leg's, as its Policies see it too. The first attempt is canceled at once: it is no
// failure for its Endpoint, no result in a metric and no error in its span, and what it
// held is free before anybody reads the answer. The breaker counts the leg once.
func TestHedgeWins(t *testing.T) {
	d := newDuel(t, nil)
	var seen []string
	h := &hooks{onHeaders: func(leg *filter.Leg) (bool, *filter.Response) {
		seen = append(seen, fmt.Sprintf("headers %d %s %s", leg.Attempt, leg.Endpoint, leg.Request.URL.Host))
		return false, nil
	}, onBody: func(leg *filter.Leg) *filter.Response {
		seen = append(seen, fmt.Sprintf("body %d %s %s", leg.Attempt, leg.Endpoint, leg.Request.URL.Host))
		return nil
	}}
	x := exchange(http.MethodPut, "/v1/orders/42")
	o := outbound(x, h)
	o.Body = gatedBody(t, "order 42")
	leg := goLeg(t.Context(), d.up, o)
	first := d.next()
	d.clk.Advance(hedgeAfter - time.Millisecond)
	d.alone("before hedgeDelay has passed")
	d.clk.Advance(time.Millisecond)
	hedge := d.next()
	if first.host != epA || hedge.host != epB || first.body != "order 42" || hedge.body != "order 42" ||
		hedge.req.Method != http.MethodPut || hedge.req.URL.Path != "/v1/orders/42" {
		t.Errorf("attempts: %q to %s, then %s %s with %q to %s", first.body, first.host, hedge.req.Method, hedge.req.URL.Path, hedge.body, hedge.host)
	}
	if n := d.slots(); n != 2 {
		t.Errorf("slots with both attempts out = %d, want 2", n)
	}
	hedge.reply <- says(http.StatusOK, "b")
	signaled(t, "the end of the first attempt", first.ended)
	res := await(t, leg)
	if !first.canceled.Load() || hedge.canceled.Load() {
		t.Errorf("canceled: the first attempt %v, the hedge %v, want the first alone", first.canceled.Load(), hedge.canceled.Load())
	}
	if n := d.slots(); n != 1 {
		t.Errorf("slots with the answer unread = %d, want that of the hedge alone", n)
	}
	d.check(res, ledger{answer: `200 "b" from ` + epB, attempts: 2, counted: []string{"200"}, retries: 1, won: 1, legs: 1})
	if want := []string{`begin orders ""`, "request 1 " + epA, "request 2 " + epB, "headers 2 200", "body 200", "end"}; !slices.Equal(h.list(), want) {
		t.Errorf("events = %q, want %q", h.list(), want)
	}
	if want := []string{"headers 2 " + epB + " " + epB, "body 2 " + epB + " " + epB}; !slices.Equal(seen, want) {
		t.Errorf("the response Phases saw %q, want %q", seen, want)
	}
	if want := []string{"request 1 under 1", "request 2 under 2", "headers 2 under 2", "body 2 under 2"}; !slices.Equal(h.listUnder(), want) {
		t.Errorf("spans of the Phases = %q, want %q", h.listUnder(), want)
	}
	if n := d.met.duration.n.Load(); n != 2 {
		t.Errorf("%d attempt durations, want 2", n)
	}
	want := []spanRecord{
		{attrs: emit.UpstreamAttrs{Attempt: 1, Endpoint: epA}},
		{attrs: emit.UpstreamAttrs{Attempt: 2, Endpoint: epB, Hedge: true}, status: http.StatusOK},
	}
	spans := d.tracer.list()
	slices.SortFunc(spans, func(a, b spanRecord) int { return a.attrs.Attempt - b.attrs.Attempt })
	if !reflect.DeepEqual(spans, want) {
		t.Errorf("spans = %+v, want %+v", spans, want)
	}
}

// TestHedgeLoses checks a hedge that is out when the first attempt answers: the answer
// is the first attempt's, and the hedge is canceled at once. The leg does not wait for
// the end of its round trip, and nothing of the hedge loads the Upstream any more.
func TestHedgeLoses(t *testing.T) {
	d := newDuel(t, nil)
	d.deaf[epB] = true
	h := &hooks{}
	leg, first, hedge := d.both(t.Context(), get(h))
	first.reply <- says(http.StatusOK, "a")
	res := await(t, leg)
	waitFor(t, "the cancellation of the hedge", hedge.canceled.Load)
	if n := d.slots(); n != 1 {
		t.Errorf("slots with the answer unread = %d, want that of the first attempt alone", n)
	}
	st, _ := d.up.rt.lookup(epB)
	if n := st.inflight.Load(); n != 0 {
		t.Errorf("attempts in flight to the Endpoint of the hedge = %d, want 0", n)
	}
	hedge.reply <- breaks(context.Canceled)
	d.check(res, ledger{answer: `200 "a" from ` + epA, attempts: 2, counted: []string{"200"}, retries: 1, lost: 1, legs: 1})
	if want := []string{`begin orders ""`, "request 1 " + epA, "request 2 " + epB, "headers 1 200", "body 200", "end"}; !slices.Equal(h.list(), want) {
		t.Errorf("events = %q, want %q", h.list(), want)
	}
	for _, s := range d.tracer.list() {
		if s.attrs.Hedge != (s.attrs.Attempt == 2) || s.errType != "" {
			t.Errorf("span %+v, want the second attempt alone as the hedge, without an error", s)
		}
	}
}

// TestHedgeOfStalledAttempt checks a first attempt whose stallTimeout has passed when the
// hedge wins: it is stalled no longer, and the Endpoint is as good as before.
func TestHedgeOfStalledAttempt(t *testing.T) {
	d := newDuel(t, func(c *Config) {
		c.Upstream.Spec.HealthCheck = &v1alpha1.HealthCheck{StallTimeout: dur(50 * time.Millisecond)}
	})
	leg, _, hedge := d.both(t.Context(), get(nil))
	if st := d.up.rt.tracker.Status(d.clk.Now()); st[0].Stalled != 1 || st[1].Stalled != 0 {
		t.Fatalf("stalled attempts = %d and %d, want the first one alone", st[0].Stalled, st[1].Stalled)
	}
	hedge.reply <- says(http.StatusOK, "b")
	d.check(await(t, leg), ledger{answer: `200 "b" from ` + epB, attempts: 2, counted: []string{"200"}, retries: 1, won: 1, legs: 1})
	if st := d.up.rt.tracker.Status(d.clk.Now())[0]; st.Suspect {
		t.Error("the Endpoint of the attempt that lost is suspect")
	}
}

// TestHedgeOutcomes checks who decides about a leg with two attempts: the first answer
// that neither retryOn nor a Policy would have repeated. An attempt that ends otherwise
// while the other one runs decides nothing, and once both have, the leg goes on as
// after one attempt, with the later end as its result. By default a 503 is no such
// answer to what a GET is, nor to a call whose method may run twice, but is one to a
// GraphQL query that comes by POST.
func TestHedgeOutcomes(t *testing.T) {
	const first, hedge, retry = 0, 1, 2
	type end struct {
		who int
		how answerFunc
	}
	unavailable := func(s string) answerFunc { return says(http.StatusServiceUnavailable, s) }
	ok := func(s string) answerFunc { return says(http.StatusOK, s) }
	again := func(attempts ...int) *hooks {
		return &hooks{onHeaders: func(leg *filter.Leg) (bool, *filter.Response) { return slices.Contains(attempts, leg.Attempt), nil }}
	}
	two := retries(func(r *v1alpha1.Retries) { r.Attempts = ptr[int32](2) })
	three := func(c *Config) {
		two(c)
		c.Upstream.Spec.Endpoints = append(c.Upstream.Spec.Endpoints, v1alpha1.Endpoint{Address: epC})
	}
	for _, tc := range []struct {
		name string
		edit func(*Config)
		// out makes the request, a GET whose Policies are h when it is nil.
		out func(*testing.T) *snapshot.Outbound
		h   *hooks
		// ends are the ends of the attempts, each once the one before has been judged.
		ends []end
		want ledger
	}{
		{
			name: "the first answers 503 while the hedge runs",
			ends: []end{{first, unavailable("a")}, {hedge, ok("b")}},
			want: ledger{answer: `200 "b" from ` + epB, attempts: 2, counted: []string{"503", "200"}, retries: 1, won: 1, legs: 1, errors: []int{1, 0}},
		},
		{
			name: "the hedge answers 503 while the first runs",
			ends: []end{{hedge, unavailable("b")}, {first, ok("a")}},
			want: ledger{answer: `200 "a" from ` + epA, attempts: 2, counted: []string{"503", "200"}, retries: 1, lost: 1, legs: 1, errors: []int{0, 1}},
		},
		{
			name: "the first breaks off while the hedge runs",
			ends: []end{{first, breaks(errBroken)}, {hedge, ok("b")}},
			want: ledger{answer: `200 "b" from ` + epB, attempts: 2, counted: []string{"reset", "200"}, retries: 1, won: 1, legs: 1, errors: []int{1, 0}},
		},
		{
			name: "the hedge breaks off while the first runs",
			ends: []end{{hedge, breaks(errBroken)}, {first, ok("a")}},
			want: ledger{answer: `200 "a" from ` + epA, attempts: 2, counted: []string{"reset", "200"}, retries: 1, lost: 1, legs: 1, errors: []int{0, 1}},
		},
		{
			name: "an error that retryOn would not repeat decides nothing either",
			edit: retryOn(false),
			ends: []end{{first, breaks(errBroken)}, {hedge, ok("b")}},
			want: ledger{answer: `200 "b" from ` + epB, attempts: 2, counted: []string{"reset", "200"}, retries: 1, won: 1, legs: 1, errors: []int{1, 0}},
		},
		{
			name: "an answer that retryOn would not repeat decides, whatever it says",
			edit: retryOn(false),
			ends: []end{{first, unavailable("a")}},
			want: ledger{answer: `503 "a" from ` + epA, attempts: 2, counted: []string{"503"}, retries: 1, lost: 1, legs: 1, failed: 1, errors: []int{1, 0}},
		},
		{
			name: "a Policy would repeat the first answer",
			h:    again(1),
			ends: []end{{first, ok("a")}, {hedge, ok("b")}},
			want: ledger{answer: `200 "b" from ` + epB, attempts: 2, counted: []string{"200", "200"}, retries: 1, won: 1, legs: 1},
		},
		{
			name: "a Policy would repeat the answer of the hedge",
			h:    again(2),
			ends: []end{{hedge, ok("b")}, {first, ok("a")}},
			want: ledger{answer: `200 "a" from ` + epA, attempts: 2, counted: []string{"200", "200"}, retries: 1, lost: 1, legs: 1},
		},
		{
			name: "both fail and a retry follows",
			edit: three,
			ends: []end{{first, unavailable("a")}, {hedge, unavailable("b")}, {retry, ok("c")}},
			want: ledger{answer: `200 "c" from ` + epC, attempts: 3, counted: []string{"503", "503", "200"}, retries: 2, lost: 1, legs: 1, errors: []int{1, 1, 0}},
		},
		{
			name: "both fail, the hedge first, and a retry follows",
			edit: three,
			ends: []end{{hedge, breaks(errBroken)}, {first, unavailable("a")}, {retry, ok("c")}},
			want: ledger{answer: `200 "c" from ` + epC, attempts: 3, counted: []string{"reset", "503", "200"}, retries: 2, lost: 1, legs: 1, errors: []int{1, 1, 0}},
		},
		{
			name: "both fail and a retry that is no hedge fails too",
			edit: three,
			ends: []end{{first, unavailable("a")}, {hedge, unavailable("b")}, {retry, unavailable("c")}},
			want: ledger{answer: `503 "c" from ` + epC, attempts: 3, counted: []string{"503", "503", "503"}, retries: 2, lost: 1, legs: 1, failed: 1, errors: []int{1, 1, 1}},
		},
		{
			name: "both fail and the attempts are used up",
			ends: []end{{first, unavailable("a")}, {hedge, unavailable("b")}},
			want: ledger{answer: `503 "b" from ` + epB, attempts: 2, counted: []string{"503", "503"}, retries: 1, lost: 1, legs: 1, failed: 1, errors: []int{1, 1}},
		},
		{
			name: "both fail, the hedge first, and the attempts are used up",
			ends: []end{{hedge, unavailable("b")}, {first, unavailable("a")}},
			want: ledger{answer: `503 "a" from ` + epA, attempts: 2, counted: []string{"503", "503"}, retries: 1, lost: 1, legs: 1, failed: 1, errors: []int{1, 1}},
		},
		{
			name: "both fail and the budget is used up",
			edit: retries(func(r *v1alpha1.Retries) {
				r.Attempts, r.Budget = ptr[int32](2), &v1alpha1.RetryBudget{Percent: ptr[int32](0), Min: ptr[int32](1)}
			}),
			ends: []end{{first, unavailable("a")}, {hedge, unavailable("b")}},
			want: ledger{answer: `503 "b" from ` + epB, attempts: 2, counted: []string{"503", "503"}, retries: 1, refused: 1, lost: 1, legs: 1, failed: 1, errors: []int{1, 1}},
		},
		{
			name: "both break off",
			ends: []end{{first, breaks(errBroken)}, {hedge, breaks(errBroken)}},
			want: ledger{answer: "RZ-UP-007", attempts: 2, counted: []string{"reset", "reset"}, retries: 1, lost: 1, legs: 1, failed: 1, errors: []int{1, 1}},
		},
		{
			name: "the first answers 503 and the hedge breaks off",
			ends: []end{{first, unavailable("a")}, {hedge, breaks(errBroken)}},
			want: ledger{answer: "RZ-UP-007", attempts: 2, counted: []string{"503", "reset"}, retries: 1, lost: 1, legs: 1, failed: 1, errors: []int{1, 1}},
		},
		{
			name: "the first attempt of a call gets 503 while the hedge runs",
			edit: described(procedure),
			out:  called,
			ends: []end{{first, unavailable("a")}, {hedge, ok("b")}},
			want: ledger{answer: `200 "b" from ` + epB, attempts: 2, counted: []string{"503", "200"}, retries: 1, won: 1, legs: 1, errors: []int{1, 0}},
		},
		{
			name: "the hedge of a call gets 503 while the first runs",
			edit: described(procedure),
			out:  called,
			ends: []end{{hedge, unavailable("b")}, {first, ok("a")}},
			want: ledger{answer: `200 "a" from ` + epA, attempts: 2, counted: []string{"503", "200"}, retries: 1, lost: 1, legs: 1, errors: []int{0, 1}},
		},
		{
			name: "both attempts of a call get 503 and a retry follows",
			edit: func(c *Config) { described(procedure)(c); three(c) },
			out:  called,
			ends: []end{{first, unavailable("a")}, {hedge, unavailable("b")}, {retry, ok("c")}},
			want: ledger{answer: `200 "c" from ` + epC, attempts: 3, counted: []string{"503", "503", "200"}, retries: 2, lost: 1, legs: 1, errors: []int{1, 1, 0}},
		},
		{
			name: "both attempts of a call get 503 and the attempts are used up",
			edit: described(procedure),
			out:  called,
			ends: []end{{first, unavailable("a")}, {hedge, unavailable("b")}},
			want: ledger{answer: `503 "b" from ` + epB, attempts: 2, counted: []string{"503", "503"}, retries: 1, lost: 1, legs: 1, failed: 1, errors: []int{1, 1}},
		},
		{
			name: "the first attempt of a call gets 503, which an own retryOn would not repeat",
			edit: func(c *Config) { described(procedure)(c); retryOn(false)(c) },
			out:  called,
			ends: []end{{first, unavailable("a")}},
			want: ledger{answer: `503 "a" from ` + epA, attempts: 2, counted: []string{"503"}, retries: 1, lost: 1, legs: 1, failed: 1, errors: []int{1, 0}},
		},
		{
			name: "a POST that became a call gets 503 while the hedge runs",
			edit: described(procedure),
			out:  remade(http.MethodPost, http.MethodPost, snapshot.IdempotentByMethod),
			ends: []end{{first, unavailable("a")}, {hedge, ok("b")}},
			want: ledger{answer: `202 "{b}" from ` + epB, attempts: 2, counted: []string{"503", "200"}, retries: 1, won: 1, legs: 1, errors: []int{1, 0}},
		},
		{
			name: "a call that became a POST gets 503 while the hedge runs",
			out:  remade(http.MethodPost, http.MethodPost, snapshot.Idempotent),
			ends: []end{{first, unavailable("a")}, {hedge, ok("b")}},
			want: ledger{answer: `202 "{b}" from ` + epB, attempts: 2, counted: []string{"503", "200"}, retries: 1, won: 1, legs: 1, errors: []int{1, 0}},
		},
		{
			name: "a GraphQL query by POST gets 503 while the hedge runs",
			edit: protocol(v1alpha1.UpstreamProtocolGraphQL),
			out:  queried(http.MethodPost, snapshot.Idempotent),
			ends: []end{{first, unavailable("a")}, {hedge, ok("b")}},
			want: ledger{answer: `200 "b" from ` + epB, attempts: 2, counted: []string{"503", "200"}, retries: 1, won: 1, legs: 1, errors: []int{1, 0}},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			d, o := newDuel(t, tc.edit), get(tc.h)
			if tc.out != nil {
				o = tc.out(t)
			}
			leg, a, b := d.both(t.Context(), o)
			for i, e := range tc.ends {
				s := a
				switch e.who {
				case hedge:
					s = b
				case retry:
					s = d.next()
				}
				s.reply <- e.how
				d.judged(i + 1)
			}
			d.check(await(t, leg), tc.want)
			if tc.h != nil && slices.Contains(tc.h.list(), "overlap") {
				t.Errorf("Phases ran at the same time: %q", tc.h.list())
			}
		})
	}
}

// TestHedgeFailedPhase checks an onUpstreamResponseHeaders Phase that fails closed. Over
// an answer its response is final, whichever attempt had that. Over an attempt without
// an answer it is not, while the other attempt runs.
func TestHedgeFailedPhase(t *testing.T) {
	failing := func(attempt int) *hooks {
		return &hooks{onHeaders: func(leg *filter.Leg) (bool, *filter.Response) {
			if leg.Attempt != attempt {
				return false, nil
			}
			return false, &filter.Response{Status: http.StatusBadGateway}
		}}
	}
	t.Run("the answer of the hedge", func(t *testing.T) {
		d := newDuel(t, nil)
		leg, first, hedge := d.both(t.Context(), get(failing(2)))
		hedge.reply <- says(http.StatusOK, "b")
		signaled(t, "the end of the first attempt", first.ended)
		d.check(await(t, leg), ledger{answer: "Policy 502", attempts: 2, counted: []string{"200"}, retries: 1, won: 1, legs: 1})
	})
	t.Run("the answer of the first attempt", func(t *testing.T) {
		d := newDuel(t, nil)
		leg, first, hedge := d.both(t.Context(), get(failing(1)))
		first.reply <- says(http.StatusOK, "a")
		signaled(t, "the end of the hedge", hedge.ended)
		d.check(await(t, leg), ledger{answer: "Policy 502", attempts: 2, counted: []string{"200"}, retries: 1, lost: 1, legs: 1})
	})
	t.Run("no answer to the first attempt", func(t *testing.T) {
		d := newDuel(t, nil)
		leg, first, hedge := d.both(t.Context(), get(failing(1)))
		first.reply <- breaks(errBroken)
		d.judged(1)
		hedge.reply <- says(http.StatusOK, "b")
		d.check(await(t, leg), ledger{answer: `200 "b" from ` + epB, attempts: 2, counted: []string{"reset", "200"}, retries: 1, won: 1, legs: 1, errors: []int{1, 0}})
	})
	t.Run("no answer to either", func(t *testing.T) {
		d := newDuel(t, nil)
		leg, first, hedge := d.both(t.Context(), get(failing(2)))
		first.reply <- breaks(errBroken)
		d.judged(1)
		hedge.reply <- breaks(errBroken)
		d.check(await(t, leg), ledger{answer: "Policy 502", attempts: 2, counted: []string{"reset", "reset"}, retries: 1, lost: 1, legs: 1, failed: 1, errors: []int{1, 1}})
	})
}

// TestHedgeClientLeaves checks a client that leaves while both attempts run, or while
// the leg waits for the hedge alone: both are canceled, and nothing counts as a failure
// of the Upstream.
func TestHedgeClientLeaves(t *testing.T) {
	t.Run("with both attempts out", func(t *testing.T) {
		d := newDuel(t, nil)
		h := &hooks{}
		ctx, leave := context.WithCancel(t.Context())
		defer leave()
		leg, first, hedge := d.both(ctx, get(h))
		leave()
		signaled(t, "the end of the first attempt", first.ended)
		signaled(t, "the end of the hedge", hedge.ended)
		d.check(await(t, leg), ledger{answer: "RZ-UP-003", attempts: 2, retries: 1, lost: 1})
		if want := []string{`begin orders ""`, "request 1 " + epA, "request 2 " + epB, "end"}; !slices.Equal(h.list(), want) {
			t.Errorf("events = %q, want %q", h.list(), want)
		}
	})
	t.Run("with the first attempt over", func(t *testing.T) {
		d := newDuel(t, nil)
		ctx, leave := context.WithCancel(t.Context())
		defer leave()
		leg, first, hedge := d.both(ctx, get(nil))
		first.reply <- says(http.StatusServiceUnavailable, "a")
		d.judged(1)
		leave()
		signaled(t, "the end of the hedge", hedge.ended)
		d.check(await(t, leg), ledger{answer: "RZ-UP-003", attempts: 2, counted: []string{"503"}, retries: 1, lost: 1, errors: []int{1, 0}})
	})
}

// TestHedgeDeadlines checks the time that the attempts of a hedged leg have: each its
// own perTryTimeout, or its share of the leg time left when it goes out, and both no
// more than the leg deadline.
func TestHedgeDeadlines(t *testing.T) {
	t.Run("the leg deadline", func(t *testing.T) {
		d := newDuel(t, func(c *Config) {
			c.Upstream.Spec.Timeout = dur(200 * time.Millisecond)
			c.Upstream.Spec.Retries.PerTryTimeout = dur(time.Second)
		})
		leg, first, hedge := d.both(t.Context(), get(nil))
		d.clk.Advance(120 * time.Millisecond)
		signaled(t, "the end of the first attempt", first.ended)
		signaled(t, "the end of the hedge", hedge.ended)
		d.check(await(t, leg), ledger{answer: "RZ-UP-003", attempts: 2, counted: []string{"timeout", "timeout"}, retries: 1, lost: 1, legs: 1, failed: 1, errors: []int{1, 1}})
	})
	t.Run("perTryTimeout", func(t *testing.T) {
		d := newDuel(t, retries(func(r *v1alpha1.Retries) { r.PerTryTimeout = dur(300 * time.Millisecond) }))
		leg, first, hedge := d.both(t.Context(), get(nil))
		d.clk.Advance(220 * time.Millisecond)
		signaled(t, "the end of the first attempt", first.ended)
		d.judged(1)
		d.clk.Advance(hedgeAfter - time.Millisecond)
		if hedge.canceled.Load() {
			t.Error("the hedge ended before its own perTryTimeout")
		}
		d.clk.Advance(time.Millisecond)
		signaled(t, "the end of the hedge", hedge.ended)
		d.check(await(t, leg), ledger{answer: "RZ-UP-003", attempts: 2, counted: []string{"timeout", "timeout"}, retries: 1, lost: 1, legs: 1, failed: 1, errors: []int{1, 1}})
	})
	t.Run("the default of perTryTimeout", func(t *testing.T) {
		// The first of two attempts has half of the time, and the hedge the rest.
		d := newDuel(t, func(c *Config) { c.Upstream.Spec.Timeout = dur(time.Second) })
		leg, first, hedge := d.both(t.Context(), get(nil))
		d.clk.Advance(420 * time.Millisecond)
		signaled(t, "the end of the first attempt", first.ended)
		d.judged(1)
		d.clk.Advance(499 * time.Millisecond)
		if hedge.canceled.Load() {
			t.Error("the hedge ended before the leg deadline")
		}
		hedge.reply <- says(http.StatusOK, "b")
		d.check(await(t, leg), ledger{answer: `200 "b" from ` + epB, attempts: 2, counted: []string{"timeout", "200"}, retries: 1, won: 1, legs: 1, errors: []int{1, 0}})
	})
}

// TestHedgeGates checks what keeps a due hedge from going out. The first attempt then
// goes on as if there were none, and only an empty retry budget is counted.
func TestHedgeGates(t *testing.T) {
	alone := ledger{answer: `200 "a" from ` + epA, attempts: 1, counted: []string{"200"}, legs: 1}
	with := func(edit func(*ledger)) ledger {
		l := alone
		edit(&l)
		return l
	}
	for _, tc := range []struct {
		name string
		edit func(*Config)
		// out runs while the first attempt waits.
		out  func(d *duel)
		want ledger
	}{
		{
			name: "one Endpoint alone",
			edit: func(c *Config) { c.Upstream.Spec.Endpoints = c.Upstream.Spec.Endpoints[:1] },
			want: alone,
		},
		{
			name: "no free slot",
			edit: func(c *Config) {
				c.Upstream.Spec.CircuitBreaker = &v1alpha1.CircuitBreaker{MaxConnections: ptr[int32](1)}
			},
			want: alone,
		},
		{
			name: "no retry left",
			edit: retries(func(r *v1alpha1.Retries) { r.Attempts = ptr[int32](0) }),
			want: alone,
		},
		{
			name: "an open breaker",
			out:  func(d *duel) { openBreaker(d.t, d.up) },
			// The leg, which began before, is not counted any more.
			want: with(func(l *ledger) { l.legs, l.failed = resilience.BreakerMinimumLegs, resilience.BreakerMinimumLegs }),
		},
		{
			name: "an empty budget",
			edit: retries(func(r *v1alpha1.Retries) {
				r.Budget = &v1alpha1.RetryBudget{Percent: ptr[int32](0), Min: ptr[int32](1)}
			}),
			out: func(d *duel) {
				b := d.up.rt.res.Budget()
				if !b.TryRetry(&d.up.res.Retry.Budget) {
					d.t.Fatal("the budget has no unit")
				}
				d.t.Cleanup(b.ReturnRetry)
			},
			want: with(func(l *ledger) { l.refused = 1 }),
		},
		{
			name: "the leg deadline",
			edit: func(c *Config) { c.Upstream.Spec.Timeout = dur(hedgeAfter) },
			want: ledger{answer: "RZ-UP-003", attempts: 1, counted: []string{"timeout"}, legs: 1, failed: 1, errors: []int{1, 0}},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			d := newDuel(t, tc.edit)
			if tc.name == "the leg deadline" {
				// The deadline comes first, and the attempt ends with it unless it is
				// deaf: the hedge is due while it still runs.
				d.deaf[epA] = true
			}
			leg := goLeg(t.Context(), d.up, get(nil))
			first := d.next()
			if tc.out != nil {
				tc.out(d)
			}
			d.clk.Advance(hedgeAfter)
			d.alone("a hedge that must not go out")
			first.reply <- says(http.StatusOK, "a")
			if tc.name == "an empty budget" {
				res := await(t, leg)
				d.up.rt.res.Budget().ReturnRetry()
				d.check(res, tc.want)
				return
			}
			d.check(await(t, leg), tc.want)
		})
	}
}

// TestHedgeEndpoint checks where a hedge goes: to an Endpoint that the leg has not
// tried, and to one that is down only when all are.
func TestHedgeEndpoint(t *testing.T) {
	probed := func(c *Config) {
		c.Upstream.Spec.HealthCheck = &v1alpha1.HealthCheck{Active: &v1alpha1.ActiveHealthCheck{}}
	}
	down := func(d *duel, identity string) {
		for range health.DefaultUnhealthyThreshold {
			d.up.rt.tracker.RecordProbe(identity, false, d.clk.Now())
		}
	}
	t.Run("the only other Endpoint is down", func(t *testing.T) {
		d := newDuel(t, probed)
		leg := goLeg(t.Context(), d.up, get(nil))
		first := d.next()
		down(d, epB)
		d.clk.Advance(hedgeAfter)
		d.alone("with one healthy Endpoint, which the leg has tried")
		first.reply <- says(http.StatusOK, "a")
		if res := await(t, leg); res.err != nil || res.r.Attempts != 1 || res.r.Endpoint != epA {
			t.Errorf("Leg = %+v, %v, want the answer of the first attempt", res.r, res.err)
		} else {
			readAll(t, res.r)
		}
	})
	t.Run("one of two others is down", func(t *testing.T) {
		d := newDuel(t, func(c *Config) {
			probed(c)
			c.Upstream.Spec.Endpoints = append(c.Upstream.Spec.Endpoints, v1alpha1.Endpoint{Address: epC})
		})
		leg := goLeg(t.Context(), d.up, get(nil))
		d.next()
		down(d, epB)
		d.clk.Advance(hedgeAfter)
		hedge := d.next()
		if hedge.host != epC {
			t.Errorf("the hedge went to %s, want %s", hedge.host, epC)
		}
		hedge.reply <- says(http.StatusOK, "c")
		readAll(t, await(t, leg).r)
	})
	t.Run("all are down", func(t *testing.T) {
		d := newDuel(t, probed)
		leg := goLeg(t.Context(), d.up, get(nil))
		first := d.next()
		down(d, epA)
		down(d, epB)
		d.clk.Advance(hedgeAfter)
		hedge := d.next()
		if first.host != epA || hedge.host != epB {
			t.Errorf("attempts to %s and %s, want one to each Endpoint", first.host, hedge.host)
		}
		hedge.reply <- says(http.StatusOK, "b")
		readAll(t, await(t, leg).r)
	})
}

// TestHedgeWaitsForNoSlot checks that the time for which the first attempt waits for a
// bulkhead slot hedges nothing: hedgeDelay counts from the moment it goes out.
func TestHedgeWaitsForNoSlot(t *testing.T) {
	d := newDuel(t, func(c *Config) {
		c.Upstream.Spec.CircuitBreaker = &v1alpha1.CircuitBreaker{MaxConnections: ptr[int32](2), MaxPendingRequests: ptr[int32](1)}
	})
	post := func() *snapshot.Outbound {
		o := get(nil)
		o.X = exchange(http.MethodPost, "/v1/orders") // never hedged
		return o
	}
	var legs [2]<-chan legResult
	var shots [2]*shot
	for i := range legs {
		legs[i] = goLeg(t.Context(), d.up, post())
		shots[i] = d.next()
	}
	third := goLeg(t.Context(), d.up, get(nil))
	waitFor(t, "the third leg in the queue", func() bool { return d.up.rt.res.Bulkhead().Pending() == 1 })
	d.clk.Advance(10 * hedgeAfter)
	d.alone("while the leg waits for its slot")
	for i, s := range shots {
		s.reply <- says(http.StatusOK, "")
		readAll(t, await(t, legs[i]).r)
	}
	first := d.next()
	d.clk.Advance(hedgeAfter - time.Millisecond)
	d.alone("before hedgeDelay has passed since the attempt went out")
	d.clk.Advance(time.Millisecond)
	hedge := d.next()
	hedge.reply <- says(http.StatusOK, "b")
	signaled(t, "the end of the first attempt", first.ended)
	d.check(await(t, third), ledger{answer: `200 "b" from ` + hedge.host, attempts: 2, counted: []string{"200", "200", "200"}, retries: 1, won: 1, legs: 3})
}

// TestHedgeOfFirstAttemptAlone checks that a retry is not hedged, and that there is no
// second hedge.
func TestHedgeOfFirstAttemptAlone(t *testing.T) {
	three := func(c *Config) {
		c.Upstream.Spec.Retries.Attempts = ptr[int32](3)
		c.Upstream.Spec.Endpoints = append(c.Upstream.Spec.Endpoints, v1alpha1.Endpoint{Address: epC})
	}
	t.Run("a retry", func(t *testing.T) {
		d := newDuel(t, three)
		leg := goLeg(t.Context(), d.up, get(nil))
		d.next().reply <- says(http.StatusServiceUnavailable, "a")
		second := d.next()
		d.clk.Advance(10 * hedgeAfter)
		d.alone("the retry of an attempt that failed before its hedge was due")
		second.reply <- says(http.StatusOK, "b")
		d.check(await(t, leg), ledger{answer: `200 "b" from ` + epB, attempts: 2, counted: []string{"503", "200"}, retries: 1, legs: 1, errors: []int{1, 0, 0}})
	})
	t.Run("a second hedge", func(t *testing.T) {
		d := newDuel(t, three)
		leg, first, hedge := d.both(t.Context(), get(nil))
		d.clk.Advance(10 * hedgeAfter)
		select {
		case s := <-d.shots:
			t.Errorf("a third attempt went out to %s", s.host)
		default:
		}
		first.reply <- says(http.StatusServiceUnavailable, "a")
		hedge.reply <- says(http.StatusServiceUnavailable, "b")
		retry := d.next()
		d.clk.Advance(10 * hedgeAfter)
		d.alone("the retry after the hedge")
		retry.reply <- says(http.StatusOK, "c")
		d.check(await(t, leg), ledger{answer: `200 "c" from ` + epC, attempts: 3, counted: []string{"503", "503", "200"}, retries: 2, lost: 1, legs: 1, errors: []int{1, 1, 0}})
	})
}

// TestHedgePolicyAnswers checks a Policy that answers in the place of the hedge, in
// onUpstreamRequest or as it signs: that ends the hedge, which counts as no attempt and
// no retry, and not the request, unless the first attempt has failed by then.
func TestHedgePolicyAnswers(t *testing.T) {
	refused := &filter.Response{Status: http.StatusTooManyRequests}
	alone := ledger{answer: `200 "a" from ` + epA, attempts: 1, counted: []string{"200"}, legs: 1}
	for _, tc := range []struct {
		name string
		// script has the Policies of the second attempt answer with resp.
		script func(h *hooks, resp func() *filter.Response)
		phase  string
	}{
		{"onUpstreamRequest", func(h *hooks, resp func() *filter.Response) {
			h.onRequest = func(leg *filter.Leg) *filter.Response {
				if leg.Attempt == 1 {
					return nil
				}
				return resp()
			}
		}, "request"},
		{"the signature", func(h *hooks, resp func() *filter.Response) {
			h.onSign = func(leg *filter.Leg) *filter.Response {
				if leg.Attempt == 1 {
					return nil
				}
				return resp()
			}
		}, "sign"},
	} {
		t.Run(tc.name+" while the first attempt waits", func(t *testing.T) {
			d := newDuel(t, nil)
			h := &hooks{}
			tc.script(h, func() *filter.Response { return refused })
			leg := goLeg(t.Context(), d.up, get(h))
			first := d.next()
			d.clk.Advance(hedgeAfter)
			d.alone("a hedge whose Policy answers")
			first.reply <- says(http.StatusOK, "a")
			d.check(await(t, leg), alone)
			if n := len(h.list()); h.list()[n-4] != "drop" {
				t.Errorf("events = %q, want the response of the Policy dropped before the answer came", h.list())
			}
		})
		// The Policy answers once the first attempt has ended.
		late := func(t *testing.T, end answerFunc, want ledger) []string {
			t.Helper()
			d := newDuel(t, nil)
			h := &hooks{}
			at, goOn := make(chan struct{}), make(chan struct{})
			tc.script(h, func() *filter.Response {
				close(at)
				<-goOn
				return refused
			})
			ls, leg := d.watched(t.Context(), get(h))
			first := d.next()
			d.clk.Advance(hedgeAfter)
			signaled(t, "the Policy of the hedge", at)
			first.reply <- end
			waitFor(t, "the leg to have the end of the first attempt", func() bool {
				ls.hedge.mu.Lock()
				defer ls.hedge.mu.Unlock()
				return ls.hedge.race.progress.Load() == firstEnded
			})
			close(goOn)
			d.check(await(t, leg), want)
			return h.list()
		}
		t.Run(tc.name+" after the first attempt failed", func(t *testing.T) {
			events := late(t, says(http.StatusServiceUnavailable, "a"), ledger{answer: "Policy 429", attempts: 1, counted: []string{"503"}, errors: []int{1, 0}})
			if slices.Contains(events, "drop") {
				t.Errorf("events = %q, want the response of the Policy kept", events)
			}
		})
		t.Run(tc.name+" after the first attempt broke off", func(t *testing.T) {
			late(t, breaks(errBroken), ledger{answer: "Policy 429", attempts: 1, counted: []string{"reset"}, errors: []int{1, 0}})
		})
		t.Run(tc.name+" after the first attempt got its answer", func(t *testing.T) {
			events := late(t, says(http.StatusOK, "a"), alone)
			if !slices.Contains(events, "drop") {
				t.Errorf("events = %q, want the response of the Policy dropped", events)
			}
		})
	}
}

// TestHedgeOfAnotherCall checks a hedge of which the Policies make another call than of
// the first attempt, one that the Upstream must not get twice: it stays, and gives back
// what it took of the retry budget.
func TestHedgeOfAnotherCall(t *testing.T) {
	d := newDuel(t, described(procedure))
	h := &hooks{onRequest: func(leg *filter.Leg) *filter.Response {
		if leg.Attempt == 2 {
			leg.Request.URL.Path = "/shop.Orders/Cancel"
		}
		return nil
	}}
	leg := goLeg(t.Context(), d.up, unaryCall(t, "id=42", h))
	first := d.next()
	d.clk.Advance(hedgeAfter)
	d.alone("a hedge that calls another method")
	first.reply <- says(http.StatusOK, "a")
	d.check(await(t, leg), ledger{answer: `200 "a" from ` + epA, attempts: 1, counted: []string{"200"}, legs: 1})
	if want := []string{`begin orders ""`, "request 1 " + epA, "request 2 " + epB, "headers 1 200", "body 200", "end"}; !slices.Equal(h.list(), want) {
		t.Errorf("events = %q, want %q", h.list(), want)
	}
}

// TestHedgePhasesNeverOverlap checks that the Phases of the two attempts run one after
// the other: a Policy's state and a Plugin's instance belong to the leg. An answer that
// comes while the Policies have the request of the hedge waits for them, and the hedge
// then stays; one that comes while they have the answer of the hedge has lost.
func TestHedgePhasesNeverOverlap(t *testing.T) {
	t.Run("the answer waits for the request Phase of the hedge", func(t *testing.T) {
		d := newDuel(t, nil)
		at, goOn := make(chan struct{}), make(chan struct{})
		h := &hooks{onRequest: func(leg *filter.Leg) *filter.Response {
			if leg.Attempt == 2 {
				close(at)
				<-goOn
			}
			return nil
		}}
		leg := goLeg(t.Context(), d.up, get(h))
		first := d.next()
		d.clk.Advance(hedgeAfter)
		signaled(t, "the request Phase of the hedge", at)
		first.reply <- says(http.StatusOK, "a")
		signaled(t, "the end of the first attempt", first.ended)
		notReturned(t, leg, "the request Phase of the hedge was over")
		close(goOn)
		d.check(await(t, leg), ledger{answer: `200 "a" from ` + epA, attempts: 1, counted: []string{"200"}, legs: 1})
		if want := []string{`begin orders ""`, "request 1 " + epA, "request 2 " + epB, "headers 1 200", "body 200", "end"}; !slices.Equal(h.list(), want) {
			t.Errorf("events = %q, want %q", h.list(), want)
		}
	})
	t.Run("the answer comes during the response Phase of the hedge", func(t *testing.T) {
		d := newDuel(t, nil)
		at, goOn := make(chan struct{}), make(chan struct{})
		h := &hooks{onHeaders: func(leg *filter.Leg) (bool, *filter.Response) {
			if leg.Attempt == 2 {
				close(at)
				<-goOn
			}
			return false, nil
		}}
		leg, first, hedge := d.both(t.Context(), get(h))
		hedge.reply <- says(http.StatusOK, "b")
		signaled(t, "the response Phase of the hedge", at)
		first.reply <- says(http.StatusOK, "a")
		signaled(t, "the end of the first attempt", first.ended)
		notReturned(t, leg, "the response Phase of the hedge was over")
		close(goOn)
		d.check(await(t, leg), ledger{answer: `200 "b" from ` + epB, attempts: 2, counted: []string{"200"}, retries: 1, won: 1, legs: 1})
		if want := []string{`begin orders ""`, "request 1 " + epA, "request 2 " + epB, "headers 2 200", "body 200", "end"}; !slices.Equal(h.list(), want) {
			t.Errorf("events = %q, want %q", h.list(), want)
		}
	})
}

// TestHedgedRequests checks which requests have a hedge: those that the Upstream may get
// twice at the same time, by their method, or by what a GraphQL operation or the
// descriptor of a call says (snapshot.Outbound.Idempotency), whose body is empty or held
// whole, and for which a client waits.
func TestHedgedRequests(t *testing.T) {
	graphql, grpc := protocol(v1alpha1.UpstreamProtocolGraphQL), protocol(v1alpha1.UpstreamProtocolGRPC)
	events := func(c *Config) {
		graphql(c)
		c.Upstream.Spec.GraphQL = &v1alpha1.UpstreamGraphQL{Subscriptions: ptr(v1alpha1.GraphQLSubscriptionsSSE)}
	}
	for _, tc := range []struct {
		name string
		edit func(*Config)
		out  func(*testing.T) *snapshot.Outbound
		t    Target
		// status is that of the answer, 200 when it is zero.
		status int
		hedge  bool
	}{
		{name: "GET", out: requested(http.MethodGet), hedge: true},
		{name: "HEAD", out: requested(http.MethodHead), hedge: true},
		{name: "OPTIONS", out: requested(http.MethodOptions), hedge: true},
		{name: "PUT", out: requested(http.MethodPut), hedge: true},
		{name: "DELETE", out: requested(http.MethodDelete), hedge: true},
		{name: "POST", out: requested(http.MethodPost)},
		{name: "PATCH", out: requested(http.MethodPatch)},
		{name: "a step that makes a GET of a POST", out: requested(http.MethodPost), t: Target{Step: "stock", Method: http.MethodGet, Path: "/v1/stock"}, hedge: true},
		{name: "a step that makes a POST of a GET", out: requested(http.MethodGet), t: Target{Step: "stock", Method: http.MethodPost, Path: "/v1/stock"}},
		{name: "a body that is held whole", out: func(t *testing.T) *snapshot.Outbound {
			o := requested(http.MethodPut)(t)
			o.Body = gatedBody(t, "order 42")
			return o
		}, hedge: true},
		{name: "a body that streams", out: func(t *testing.T) *snapshot.Outbound {
			o := requested(http.MethodPut)(t)
			o.Body = streamBody("order 42")
			return o
		}},
		{name: "the call of a Caller", out: func(t *testing.T) *snapshot.Outbound {
			o := requested(http.MethodGet)(t)
			o.Idempotency = snapshot.Idempotent
			return o
		}, t: Target{Caller: &caller{h: &hooks{}}}},
		{name: "no hedgeDelay", edit: retries(func(r *v1alpha1.Retries) { r.HedgeDelay = nil }), out: requested(http.MethodGet)},
		{name: "a background revalidation", out: func(t *testing.T) *snapshot.Outbound {
			o := requested(http.MethodGet)(t)
			o.Replay = true
			return o
		}},
		{name: "a query by POST", edit: graphql, out: queried(http.MethodPost, snapshot.Idempotent), hedge: true},
		{name: "a query by GET", edit: graphql, out: queried(http.MethodGet, snapshot.Idempotent), hedge: true},
		{name: "a mutation", edit: graphql, out: queried(http.MethodPost, snapshot.NotIdempotent)},
		{name: "a mutation by GET", edit: graphql, out: queried(http.MethodGet, snapshot.NotIdempotent)},
		{name: "a subscription whose answer is events", edit: events, out: queried(http.MethodPost, snapshot.Idempotent), t: Target{Subscription: true}},
		{name: "a subscription on a connection", edit: graphql, out: queried(http.MethodPost, snapshot.Idempotent), t: Target{Subscription: true}, status: http.StatusNotFound},
		{name: "a handshake", edit: protocol(v1alpha1.UpstreamProtocolWebSocket), out: func(*testing.T) *snapshot.Outbound {
			return outbound(upgrading("/chat"), nil)
		}, status: http.StatusNotFound},
		{name: "a method with an idempotency level", edit: described(procedure), out: called, hedge: true},
		{name: "a method without one", edit: described(other), out: called},
		{name: "a call at an Upstream without descriptors", edit: grpc, out: called},
		{name: "a call that a Policy made one with a level", edit: described(other), out: redirected, hedge: true},
		{name: "a call that a Policy made one without", edit: described(procedure), out: redirected},
		{name: "a stream of the client", edit: described(procedure), out: func(*testing.T) *snapshot.Outbound {
			return streamCall(newClient(), nil)
		}},
		{name: "a GET that became an idempotent call", edit: described(procedure), out: remade(http.MethodGet, http.MethodPost, snapshot.IdempotentByMethod), hedge: true},
		{name: "a GET that became another call", edit: described(other), out: remade(http.MethodGet, http.MethodPost, snapshot.IdempotentByMethod)},
		{name: "a POST that became an idempotent call", edit: described(procedure), out: remade(http.MethodPost, http.MethodPost, snapshot.IdempotentByMethod), hedge: true},
		{name: "an idempotent call that became a POST", out: remade(http.MethodPost, http.MethodPost, snapshot.Idempotent), hedge: true},
		{name: "another call that became a GET", out: remade(http.MethodPost, http.MethodGet, snapshot.NotIdempotent)},
	} {
		t.Run(tc.name, func(t *testing.T) {
			d := newDuel(t, tc.edit)
			ch := make(chan legResult, 1)
			o := tc.out(t)
			go func() {
				r, err := d.up.Leg(t.Context(), o, tc.t)
				ch <- legResult{r, err}
			}()
			first, attempts := d.next(), 1
			d.clk.Advance(hedgeAfter)
			if tc.hedge {
				attempts = 2
				hedge := d.next()
				if hedge.req.Method != first.req.Method || hedge.req.URL.RequestURI() != first.req.URL.RequestURI() || hedge.body != first.body {
					t.Errorf("the hedge sent %s %s %q, the first attempt %s %s %q", hedge.req.Method, hedge.req.URL.RequestURI(), hedge.body,
						first.req.Method, first.req.URL.RequestURI(), first.body)
				}
			} else {
				d.alone("a request that may not be hedged")
			}
			first.reply <- says(cmp.Or(tc.status, http.StatusOK), "a")
			if res := await(t, ch); res.err != nil || res.r.Attempts != attempts {
				t.Errorf("Leg = %+v, %v, want the answer of the first of %d attempts", res.r, res.err, attempts)
			} else {
				readAll(t, res.r)
			}
			d.idle()
		})
	}
}

// bodyNote is a response body that notes what becomes of it.
type bodyNote struct {
	io.Reader
	reads, closes atomic.Int64
}

func (b *bodyNote) Read(p []byte) (int, error) {
	b.reads.Add(1)
	return b.Reader.Read(p)
}

func (b *bodyNote) Close() error {
	b.closes.Add(1)
	return nil
}

// with answers 200 with b.
func (b *bodyNote) with(r *http.Request) (*http.Response, error) {
	resp := okResponse(r, "")
	resp.Body = b
	return resp, nil
}

// TestHedgeLateAnswer checks the answer that an attempt gets after the other one has
// won: it is closed without being read. That of a hedge may come when the leg, and the
// request with it, is long over: the hedge uses nothing of them any more.
func TestHedgeLateAnswer(t *testing.T) {
	t.Run("to the hedge", func(t *testing.T) {
		d := newDuel(t, nil)
		d.deaf[epB] = true
		ex := &excluder{}
		o := get(&hooks{})
		o.Excluder, o.Reached = ex, &atomic.Bool{}
		leg, first, hedge := d.both(t.Context(), o)
		first.reply <- says(http.StatusOK, "a")
		res := await(t, leg)
		if b := readAll(t, res.r); b != "a" {
			t.Errorf("answer = %q, want that of the first attempt", b)
		}
		// The next leg gets the state of the one that is over.
		for range 4 {
			next := goLeg(t.Context(), d.up, get(nil))
			d.next().reply <- says(http.StatusOK, "next")
			readAll(t, await(t, next).r)
		}
		depth, enters, _, _ := ex.state()
		if depth != 0 {
			t.Errorf("%d sections of gateway-added time are open after the leg, want 0", depth)
		}
		// What is the request's is another request's now.
		o.X, o.Excluder, o.Trace, *o = nil, nil, nil, snapshot.Outbound{}
		late := &bodyNote{Reader: strings.NewReader("late")}
		hedge.reply <- late.with
		d.m.hedges.wait()
		if late.reads.Load() != 0 || late.closes.Load() != 1 {
			t.Errorf("the late answer was read %d times and closed %d times, want closed unread", late.reads.Load(), late.closes.Load())
		}
		if depth, n, leaves, unbalanced := ex.state(); depth != 0 || n != enters || leaves != n || unbalanced {
			t.Errorf("gateway-added time: depth %d, %d enters, %d leaves, want those of the leg, %d", depth, n, leaves, enters)
		}
		d.idle()
	})
	t.Run("to the first attempt", func(t *testing.T) {
		d := newDuel(t, nil)
		d.deaf[epA] = true
		leg, first, hedge := d.both(t.Context(), get(nil))
		hedge.reply <- says(http.StatusOK, "b")
		waitFor(t, "the cancellation of the first attempt", first.canceled.Load)
		late := &bodyNote{Reader: strings.NewReader("late")}
		first.reply <- late.with
		d.check(await(t, leg), ledger{answer: `200 "b" from ` + epB, attempts: 2, counted: []string{"200"}, retries: 1, won: 1, legs: 1})
		if late.reads.Load() != 0 || late.closes.Load() != 1 {
			t.Errorf("the late answer was read %d times and closed %d times, want closed unread", late.reads.Load(), late.closes.Load())
		}
	})
}

// slowBody is a response body that gives one byte and then waits for the end of ctx.
type slowBody struct {
	ctx     context.Context
	reading chan struct{}
	gave    bool
}

func (b *slowBody) Read(p []byte) (int, error) {
	if !b.gave {
		b.gave = true
		p[0] = '.'
		close(b.reading)
		return 1, nil
	}
	<-b.ctx.Done()
	return 0, context.Cause(b.ctx)
}

func (*slowBody) Close() error { return nil }

// TestHedgeDiscardsFailedAnswer checks that nobody waits for the body of an answer that
// decides nothing: what is left of it is read for the sake of its connection, until the
// leg has its answer.
func TestHedgeDiscardsFailedAnswer(t *testing.T) {
	slow := func(reading chan struct{}) answerFunc {
		return func(r *http.Request) (*http.Response, error) {
			resp := okResponse(r, "")
			resp.StatusCode, resp.Body = http.StatusServiceUnavailable, &slowBody{ctx: r.Context(), reading: reading}
			return resp, nil
		}
	}
	t.Run("of the first attempt", func(t *testing.T) {
		d := newDuel(t, nil)
		leg, first, hedge := d.both(t.Context(), get(nil))
		reading := make(chan struct{})
		first.reply <- slow(reading)
		signaled(t, "the read of the failed answer", reading)
		if n := d.slots(); n != 1 {
			t.Errorf("slots while the failed answer is read = %d, want that of the hedge alone", n)
		}
		hedge.reply <- says(http.StatusOK, "b")
		d.check(await(t, leg), ledger{answer: `200 "b" from ` + epB, attempts: 2, counted: []string{"503", "200"}, retries: 1, won: 1, legs: 1, errors: []int{1, 0}})
	})
	t.Run("of the hedge", func(t *testing.T) {
		d := newDuel(t, nil)
		leg, first, hedge := d.both(t.Context(), get(nil))
		reading := make(chan struct{})
		hedge.reply <- slow(reading)
		signaled(t, "the read of the failed answer", reading)
		if n := d.slots(); n != 1 {
			t.Errorf("slots while the failed answer is read = %d, want that of the first attempt alone", n)
		}
		first.reply <- says(http.StatusOK, "a")
		d.check(await(t, leg), ledger{answer: `200 "a" from ` + epA, attempts: 2, counted: []string{"503", "200"}, retries: 1, lost: 1, legs: 1, errors: []int{0, 1}})
	})
}

// TestHedgeResend checks the body that net/http asks a hedge for again (GetBody), which
// is the whole one while the leg runs and none afterwards, when its memory is another
// request's.
func TestHedgeResend(t *testing.T) {
	for _, tc := range []struct {
		name string
		edit func(*Config)
		out  func(*testing.T) *snapshot.Outbound
		want string
	}{
		{"a request", nil, func(t *testing.T) *snapshot.Outbound {
			o := outbound(exchange(http.MethodPut, "/v1/orders/42"), nil)
			o.Body = gatedBody(t, "order 42")
			return o
		}, "order 42"},
		{"a call", described(procedure), func(t *testing.T) *snapshot.Outbound { return unaryCall(t, "id=42", nil) }, "\x00\x00\x00\x00\x05id=42"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			d := newDuel(t, tc.edit)
			d.deaf[epB] = true
			leg, first, hedge := d.both(t.Context(), tc.out(t))
			again := func() (string, error) {
				b, err := hedge.req.GetBody()
				if err != nil {
					return "", err
				}
				defer func() { _ = b.Close() }()
				text, err := io.ReadAll(b)
				return string(text), err
			}
			if b, err := again(); err != nil || b != tc.want {
				t.Errorf("GetBody while the leg runs = %q, %v, want %q", b, err, tc.want)
			}
			first.reply <- says(http.StatusOK, "a")
			readAll(t, await(t, leg).r)
			if b, err := again(); !errors.Is(err, errLegOver) {
				t.Errorf("GetBody after the leg = %q, %v, want %v", b, err, errLegOver)
			}
			hedge.reply <- breaks(context.Canceled)
			d.idle()
		})
	}
}

// TestHedgeGatewayAddedTime checks that gateway-added time leaves out the time in which
// either round trip runs, once.
func TestHedgeGatewayAddedTime(t *testing.T) {
	d := newDuel(t, nil)
	var timer emit.GatewayTimer
	timer.Reset(d.clk.Now())
	d.clk.Advance(5 * time.Millisecond) // the gateway's own
	o := get(nil)
	o.Excluder = &timer
	leg, first, hedge := d.both(t.Context(), o)
	d.clk.Advance(20 * time.Millisecond)
	first.reply <- says(http.StatusServiceUnavailable, "a")
	d.judged(1)
	d.clk.Advance(30 * time.Millisecond)
	hedge.reply <- says(http.StatusOK, "b")
	readAll(t, await(t, leg).r)
	d.clk.Advance(2 * time.Millisecond) // the gateway's own
	if added, sound := timer.Result(d.clk.Now()); added != 7*time.Millisecond || !sound {
		t.Errorf("gateway-added time = %v (sound %v), want the 7 ms in which no attempt ran", added, sound)
	}
	d.idle()
}

// TestHedgeMirrorAndHints checks what is the first attempt's alone: the mirrors copy it,
// and the client gets its Early Hints.
func TestHedgeMirrorAndHints(t *testing.T) {
	d := newDuel(t, nil)
	sink, hints := &offers{}, &hintsRecorder{}
	o := get(nil)
	o.Mirror, o.Hints = sink, hints
	leg, first, hedge := d.both(t.Context(), o)
	if got := sink.list(); len(got) != 1 || got[0].host != first.host {
		t.Errorf("the mirrors got %+v, want the first attempt", got)
	}
	relays := func(s *shot) bool { return httptrace.ContextClientTrace(s.req.Context()).Got1xxResponse != nil }
	if !relays(first) || relays(hedge) {
		t.Errorf("Early Hints relayed: the first attempt's %v, the hedge's %v, want those of the first alone", relays(first), relays(hedge))
	}
	hedge.reply <- says(http.StatusOK, "b")
	readAll(t, await(t, leg).r)
	if got := sink.list(); len(got) != 1 {
		t.Errorf("the mirrors got %d attempts, want one", len(got))
	}
	d.idle()
}

// TestHedgeReaches checks Outbound.Reached for a leg whose hedge alone got a connection.
func TestHedgeReaches(t *testing.T) {
	d := newDuel(t, nil)
	d.away[epA] = true
	o := get(nil)
	o.Reached = &atomic.Bool{}
	leg, _, hedge := d.both(t.Context(), o)
	if o.Reached.Load() {
		t.Error("the request reached the Upstream before any connection is the leg's")
	}
	hedge.reply <- says(http.StatusOK, "b")
	readAll(t, await(t, leg).r)
	if !o.Reached.Load() {
		t.Error("the request did not reach the Upstream, want by the connection of the hedge")
	}
	d.idle()
}

// TestHedgeOfProbe checks that the one leg that a half-open breaker lets through may
// have a hedge: the two attempts are one probe, which counts once.
func TestHedgeOfProbe(t *testing.T) {
	d := newDuel(t, nil)
	b := d.up.rt.res.Breaker()
	openBreaker(t, d.up)
	d.clk.Advance(time.Minute)
	for i := range resilience.HalfOpenSuccesses {
		o := get(nil)
		o.Deadline = d.clk.Now().Add(15 * time.Second)
		leg, _, hedge := d.both(t.Context(), o)
		if b.State() != resilience.StateHalfOpen || !b.Refuses() {
			t.Fatalf("during probe %d the breaker is %v and lets another leg through, want it half-open with one probe", i+1, b.State())
		}
		hedge.reply <- says(http.StatusOK, "b")
		readAll(t, await(t, leg).r)
	}
	if b.State() != resilience.StateClosed {
		t.Errorf("the breaker is %v after %d probes, want closed", b.State(), resilience.HalfOpenSuccesses)
	}
	d.idle()
}

// TestHedgeReload checks that a Hot Reload applies hedgeDelay to the legs after it, and
// leaves the ones that run as they are.
func TestHedgeReload(t *testing.T) {
	d := newDuel(t, nil)
	before := goLeg(t.Context(), d.up, get(nil))
	d.next()
	d.reload(retries(func(r *v1alpha1.Retries) { r.HedgeDelay = nil }))
	d.clk.Advance(hedgeAfter)
	hedge := d.next()
	after := goLeg(t.Context(), d.up, get(nil))
	first := d.next()
	d.clk.Advance(10 * hedgeAfter)
	select {
	case s := <-d.shots:
		t.Errorf("a leg of the new snapshot has a hedge, to %s", s.host)
	default:
	}
	hedge.reply <- says(http.StatusOK, "b")
	if r := await(t, before).r; r == nil || readAll(t, r) != "b" {
		t.Error("the leg that ran did not get the answer of its hedge")
	}
	first.reply <- says(http.StatusOK, "a")
	readAll(t, await(t, after).r)
	d.idle()
}

// TestHedgeTimerRunsLate checks the timer's function when it runs for a leg that is
// over: the next leg of the same state has its hedge when that is due, and not before.
func TestHedgeTimerRunsLate(t *testing.T) {
	d := newDuel(t, nil)
	ls := d.m.getLeg()
	ls.onHedge() // no leg at all
	ls.u = d.up
	end := &attemptEnd{start: d.clk.Now()}
	ls.hedgeLater(t.Context(), end)
	ls.onHedge()
	if ls.hedge.race != nil {
		t.Error("the hedge started before it was due")
	}
	if r := ls.raced(); r != nil || ls.hedge.ctx != nil {
		t.Errorf("raced = %v, want no race, and the context let go", r)
	}
	d.clk.Advance(hedgeAfter)
	ls.onHedge()
	if ls.hedge.race != nil {
		t.Error("the hedge started after the first attempt had ended")
	}
	d.m.putLeg(ls)
	d.idle()
}

// TestHedgePanics checks a fault of the Node in the hedge. While the first attempt runs,
// that one goes on and the log has the fault; a leg that waits for the hedge alone
// panics with it, as the request's own fault.
func TestHedgePanics(t *testing.T) {
	boom := func(*http.Request) (*http.Response, error) { panic("boom") }
	t.Run("while the first attempt runs", func(t *testing.T) {
		var out bytes.Buffer
		d := newDuelWith(t, func(o *Options) { o.Log = slog.New(slog.NewTextHandler(&out, nil)) }, nil)
		leg, first, hedge := d.both(t.Context(), get(&hooks{}))
		hedge.reply <- boom
		d.m.hedges.wait()
		if line := out.String(); !strings.Contains(line, "level=ERROR") || !strings.Contains(line, `msg="hedge panic recovered"`) ||
			!strings.Contains(line, "orders") || !strings.Contains(line, "string") || !strings.Contains(line, "hedge_test.go") || strings.Contains(line, "=boom") {
			t.Errorf("log = %q, want the type of the panic with its Upstream and stack", line)
		}
		first.reply <- says(http.StatusOK, "a")
		d.check(await(t, leg), ledger{answer: `200 "a" from ` + epA, attempts: 2, counted: []string{"200"}, retries: 1, lost: 1, legs: 1})
	})
	t.Run("as it comes due", func(t *testing.T) {
		var clk *goroutinetest.Clock
		log, records := goroutinetest.NewLog()
		d := newDuelWith(t, func(o *Options) {
			clk = goroutinetest.NewClock(o.Clock)
			o.Clock, o.Log = clk, log
		}, nil)
		leg := goLeg(t.Context(), d.up, get(&hooks{}))
		first := d.next()
		clk.Break()
		d.clk.Advance(hedgeAfter)
		waitFor(t, "the log", func() bool { return len(records.Records("hedge panic recovered")) > 0 })
		records.Fault(t, "hedge panic recovered", "upstream=orders")
		d.alone("a hedge that panicked")
		first.reply <- says(http.StatusOK, "a")
		d.check(await(t, leg), ledger{answer: `200 "a" from ` + epA, attempts: 1, counted: []string{"200"}, legs: 1})
	})
	t.Run("where it gives back what it had", func(t *testing.T) {
		var broken atomic.Bool
		log, records := goroutinetest.NewLog()
		d := newDuelWith(t, func(o *Options) {
			o.Log, o.Clock = log, usedClock{o.Clock, func() {
				if broken.CompareAndSwap(true, false) {
					goroutinetest.Panic()
				}
			}}
		}, nil)
		fault := make(chan *goroutine.Fault, 1)
		go func() {
			fault <- goroutinetest.Caught(func() { _, _ = d.up.Leg(t.Context(), get(nil), Target{}) })
		}()
		first := d.next()
		d.clk.Advance(hedgeAfter)
		hedge := d.next()
		first.reply <- says(http.StatusServiceUnavailable, "a")
		d.judged(1)
		waitFor(t, "the leg to wait for the hedge", func() bool { return d.slots() == 1 })
		hedge.reply <- func(r *http.Request) (*http.Response, error) {
			broken.Store(true)
			return boom(r)
		}
		select {
		case f := <-fault:
			if f == nil || f.Value != "boom" {
				t.Errorf("the leg panicked with %v, want the fault of the hedge", f)
			}
		case <-time.After(10 * time.Second):
			t.Fatal("the leg did not return")
		}
		d.idle()
		records.Fault(t, "hedge panic recovered", "upstream=orders")
	})
	t.Run("in a Phase before it went out", func(t *testing.T) {
		d := newDuel(t, nil)
		leg := goLeg(t.Context(), d.up, get(&hooks{onRequest: func(leg *filter.Leg) *filter.Response {
			if leg.Attempt == 2 {
				panic("boom")
			}
			return nil
		}}))
		first := d.next()
		d.clk.Advance(hedgeAfter)
		d.alone("a hedge that panicked")
		first.reply <- says(http.StatusOK, "a")
		d.check(await(t, leg), ledger{answer: `200 "a" from ` + epA, attempts: 1, counted: []string{"200"}, legs: 1})
	})
	t.Run("while the leg waits for it", func(t *testing.T) {
		d := newDuel(t, nil)
		fault := make(chan any, 1)
		go func() {
			defer func() { fault <- recover() }()
			_, _ = d.up.Leg(t.Context(), get(nil), Target{})
		}()
		first := d.next()
		d.clk.Advance(hedgeAfter)
		hedge := d.next()
		first.reply <- says(http.StatusServiceUnavailable, "a")
		d.judged(1)
		waitFor(t, "the leg to wait for the hedge", func() bool { return d.slots() == 1 })
		hedge.reply <- boom
		select {
		case v := <-fault:
			if f, ok := v.(snapshot.Fault); !ok || f.Value != "boom" || !bytes.Contains(f.Stack, []byte("hedge_test.go")) {
				t.Errorf("the leg panicked with %v, want the fault of the hedge with its stack", v)
			}
		case <-time.After(10 * time.Second):
			t.Fatal("the leg did not return")
		}
		d.idle()
		if n := d.met.hedges[emit.HedgeLost].get(); n != 1 {
			t.Errorf("hedges lost = %d, want 1", n)
		}
	})
}

// TestManagerWaitsForHedges checks that Run returns after the last hedge: it is the
// owner of their goroutines.
func TestManagerWaitsForHedges(t *testing.T) {
	d := newDuel(t, nil)
	d.deaf[epB] = true
	ctx, stop := context.WithCancel(t.Context())
	defer stop()
	ran := make(chan error, 1)
	go func() { ran <- d.m.Run(ctx) }()
	leg, first, hedge := d.both(t.Context(), get(nil))
	first.reply <- says(http.StatusOK, "a")
	readAll(t, await(t, leg).r)
	stop()
	select {
	case err := <-ran:
		t.Fatalf("Run = %v while a hedge was in its round trip", err)
	case <-time.After(20 * time.Millisecond):
	}
	hedge.reply <- breaks(context.Canceled)
	select {
	case err := <-ran:
		if err != nil {
			t.Errorf("Run = %v", err)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("Run did not return after the last hedge")
	}
}

// TestLent checks what a hedge has of its request: the leg takes it back, with the
// section of gateway-added time that is open then.
func TestLent(t *testing.T) {
	ex := &excluder{}
	l := lent{ex: ex}
	body := func() (io.ReadCloser, error) { return io.NopCloser(strings.NewReader("b")), nil }
	l.Enter(epoch())
	l.Leave(epoch())
	l.Leave(epoch())
	if b, err := l.open(body); err != nil || b == nil {
		t.Errorf("open = %v, %v", b, err)
	}
	l.Enter(epoch())
	l.takeBack(epoch())
	if depth, enters, leaves, unbalanced := ex.state(); depth != 0 || enters != 2 || leaves != 2 || unbalanced {
		t.Errorf("after takeBack: depth %d, %d enters, %d leaves", depth, enters, leaves)
	}
	l.Leave(epoch())
	l.Enter(epoch())
	l.Leave(epoch())
	l.takeBack(epoch())
	if b, err := l.open(body); b != nil || !errors.Is(err, errLegOver) {
		t.Errorf("open after takeBack = %v, %v, want %v", b, err, errLegOver)
	}
	if _, enters, leaves, unbalanced := ex.state(); enters != 2 || leaves != 2 || unbalanced {
		t.Errorf("afterwards: %d enters, %d leaves, want none more", enters, leaves)
	}
	none := lent{}
	none.Enter(epoch())
	none.Leave(epoch())
	none.takeBack(epoch())
}
