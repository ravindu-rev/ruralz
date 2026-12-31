// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package handler

import (
	"bytes"
	"context"
	"errors"
	"io"
	"maps"
	"net/http"
	"net/http/httptest"
	"net/url"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/ravindu-rev/ruralz/internal/filter"
	"github.com/ravindu-rev/ruralz/internal/gateway/handler/handlertest"
	"github.com/ravindu-rev/ruralz/internal/gateway/snapshot"
	"github.com/ravindu-rev/ruralz/internal/gateway/stream"
	"github.com/ravindu-rev/ruralz/internal/gateway/upstream"
	"github.com/ravindu-rev/ruralz/internal/phase"
	"github.com/ravindu-rev/ruralz/internal/statestore"
	"github.com/ravindu-rev/ruralz/internal/telemetry/emit"
	"github.com/ravindu-rev/ruralz/pkg/config/v1alpha1"
)

// Tests for the operations a session carries (snapshot.SessionOperation) and for
// the responses that are only the beginning of something
// (snapshot.UpstreamResponse.Live).

// jsonPost is the header section of an operation with a JSON request.
func jsonPost() http.Header { return http.Header{"Content-Type": {"application/json"}} }

// charger is a Filter that charges the State Store, as a quota Policy does,
// decides by itself and keeps the outcome that each onLog call showed it.
type charger struct {
	mu     sync.Mutex
	asked  []string
	deny   string // the X-Op field of the request it denies
	finals []filter.Final
}

func (c *charger) Prepare(_ context.Context, x filter.Exchange, _ *statestore.Call) (filter.Result, bool) {
	c.mu.Lock()
	defer c.mu.Unlock()
	op := x.Header().Get("X-Op")
	c.asked = append(c.asked, x.Method()+" "+op)
	if c.deny != "" && op == c.deny {
		return filter.Deny(http.StatusTooManyRequests, "RZ-RL-003", nil), true
	}
	return filter.Next(), true
}

func (*charger) Complete(context.Context, filter.Exchange, *statestore.Call) filter.Result {
	return filter.Next()
}
func (*charger) Undo(filter.Exchange) {}
func (c *charger) Handle(_ context.Context, _ phase.Phase, x filter.Exchange) filter.Result {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.finals = append(c.finals, x.Final())
	return filter.Next()
}

// operations publishes a Route of sessions of operations that f serves behind ps,
// with needs, on k and opens a session on it.
func (k *kit) operations(f handlertest.ServerFunc, needs snapshot.BodyNeeds, ps ...*snapshot.Policy) {
	k.t.Helper()
	rt := sessionRoute(func(ctx context.Context, c snapshot.Call) {
		if gen := c.Phase(ctx, phase.OnRequestHeaders); gen != nil {
			k.t.Fatalf("the session is refused with %s", gen.Code)
		}
		if err := c.LongLived(snapshot.LongLived{}); err != nil {
			k.t.Fatal(err)
		}
		f(ctx, c)
		c.Refuse(ctx, &filter.Response{Status: http.StatusNoContent})
		c.Answer(ctx)
	})
	rt.Policies, rt.Body = ps, needs
	rt.Body.RequestGate = true
	k.publish(handlertest.Spec{Routes: []handlertest.Route{rt}, Limits: snapshot.Limits{MaxRequestBodyBytes: 100, MaxChunkBytes: 1 << 10}})
	k.get("/graph?tenant=a")
}

// TestCallOperation checks what an operation of a session takes and gives back: an
// in-flight unit, a place in the share of long-lived operations once it lasts, and
// the room of a stream. One past a bound keeps nothing, and neither does the session.
func TestCallOperation(t *testing.T) {
	k := newKit(t, func(o *kitOptions) { o.units = 4 })
	held := func(units, longLived, streams int64) {
		t.Helper()
		if k.units.InUse() != units || k.units.LongLived() != longLived || k.budget.Used() < streams*stream.Reservation || k.budget.Used() >= (streams+1)*stream.Reservation {
			t.Errorf("%d units, %d places and %d bytes held, want %d, %d and those of %d streams", k.units.InUse(), k.units.LongLived(), k.budget.Used(), units, longLived, streams)
		}
	}
	k.operations(func(ctx context.Context, c snapshot.Call) {
		begin := func() snapshot.SessionOperation {
			t.Helper()
			_, op, err := c.Operation(ctx, jsonPost(), nil)
			if err != nil {
				t.Fatal(err)
			}
			return op
		}
		held(1, 1, 0)
		subscription := begin()
		held(2, 1, 1)
		for range 2 { // a second call changes nothing
			if err := subscription.LongLived(); err != nil {
				t.Fatal(err)
			}
			held(2, 2, 1)
		}
		query := begin()
		if err := query.LongLived(); codeOf(err) != codeFull {
			t.Errorf("a subscription past the share = %v, want RZ-RT-005", err)
		}
		held(3, 2, 2)
		more := begin()
		held(4, 2, 3)
		if opCtx, op, err := c.Operation(ctx, jsonPost(), nil); codeOf(err) != codeFull || op != nil || opCtx != nil {
			t.Errorf("an operation past the ceiling = %v, want RZ-RT-005", err)
		}
		held(4, 2, 3)
		query.End(ctx, http.StatusOK, "")
		held(3, 2, 2)
		subscription.End(ctx, http.StatusOK, "")
		held(2, 1, 1)
		more.End(ctx, 0, "")
	}, snapshot.BodyNeeds{})
	held(0, 0, 0)
}

// TestCallOperationRefused checks an operation whose request the Route refuses as it
// does a body, or that finds no room: the code says why, and nothing is kept of it.
func TestCallOperationRefused(t *testing.T) {
	for _, tt := range []struct {
		name, body, want string
		needs            snapshot.BodyNeeds
		full             bool
	}{
		{"over limits.maxRequestBodyBytes", strings.Repeat("a", 101), codeBodyTooLarge, snapshot.BodyNeeds{}, false},
		{"no strict JSON where a Policy reads it", `{"a":1,"a":2}`, "RZ-RT-028", snapshot.BodyNeeds{StrictJSON: true}, false},
		{"no room", "", codeBudget, snapshot.BodyNeeds{}, true},
	} {
		t.Run(tt.name, func(t *testing.T) {
			k := newKit(t, func(o *kitOptions) { o.decode = true })
			k.operations(func(ctx context.Context, c snapshot.Call) {
				if tt.full {
					for {
						s, err := stream.Open(stream.Config{Budget: k.budget, MaxChunk: 1})
						if err != nil {
							break
						}
						defer s.Close()
					}
				}
				used := k.budget.Used()
				if _, _, err := c.Operation(ctx, jsonPost(), []byte(tt.body)); codeOf(err) != tt.want {
					t.Errorf("Operation = %v, want %s", err, tt.want)
				}
				if k.units.InUse() != 1 || k.budget.Used() != used {
					t.Errorf("%d units and %d bytes held behind it, want the session's unit and %d bytes", k.units.InUse(), k.budget.Used(), used)
				}
			}, tt.needs)
			if k.units.InUse() != 0 || k.budget.Used() != 0 {
				t.Errorf("%d units and %d bytes held at the end", k.units.InUse(), k.budget.Used())
			}
		})
	}
}

// TestCallOperationIsARequest checks that an operation is admitted like a request:
// it passes the quota Policies of onRequestHeaders and no other Policy of that Phase,
// onRequestBody with its own body, the hooks of its legs and, message by message,
// onChunk, and its quota settles at its end with how that was. The denial of one
// leaves the others and the session alone, and the one access record tells of them all.
func TestCallOperationIsARequest(t *testing.T) {
	k := newKit(t)
	quota := &charger{deny: "denied"}
	var phases, bodies []string
	seen := filterFunc(func(ctx context.Context, p phase.Phase, x filter.Exchange) filter.Result {
		phases = append(phases, p.String())
		if p == phase.OnRequestBody {
			b, _ := x.Message().Body(ctx)
			bodies = append(bodies, x.Method()+" "+x.Message().RawQuery()+" "+string(b))
		}
		return filter.Next()
	})
	upper := onChunk(func(c filter.Chunk) filter.Result {
		_ = c.Replace(bytes.ToUpper(c.Data()))
		return filter.Next()
	})
	k.operations(func(ctx context.Context, c snapshot.Call) {
		named := func(name string) http.Header { return http.Header{"X-Op": {name}} }
		opCtx, op, err := c.Operation(ctx, named("admitted"), []byte("the body as it came"))
		if err != nil {
			t.Fatal(err)
		}
		_, denied, err := c.Operation(ctx, named("denied"), nil)
		if err != nil {
			t.Fatal(err)
		}
		if gen := denied.Admit(ctx); gen == nil || gen.Code != "RZ-RL-003" {
			t.Fatalf("Admit = %+v, want the denial", gen)
		}
		denied.End(ctx, http.StatusTooManyRequests, "RZ-RL-003")

		if _, err := op.Exchange().Message().Body(opCtx); !errors.Is(err, filter.ErrNotAvailable) {
			t.Errorf("the body before Admit = %v, want none for the Policies of the header section", err)
		}
		if gen := op.Admit(opCtx); gen != nil {
			t.Fatalf("Admit = %+v, want nil", gen)
		}
		// Whoever decodes the operation reads its body, and may put another in its
		// place.
		if b, err := op.Exchange().Message().Body(opCtx); err != nil || string(b) != "the body as it came" {
			t.Errorf("the body behind Admit = %q, %v, want that of the operation", b, err)
		}
		if err := op.Exchange().Message().SetBody(opCtx, []byte("its body")); err != nil {
			t.Errorf("SetBody = %v", err)
		}
		op.SetProtocol("decoded")
		if gen := op.Phase(opCtx, phase.OnRequestBody); gen != nil || op.Exchange().Protocol() != "decoded" {
			t.Fatalf("Phase = %+v with %v, want nil with the decoded request", gen, op.Exchange().Protocol())
		}
		o, session := op.Outbound(), c.Outbound()
		if o.X != op.Exchange() || o.Hooks == nil || o.Hooks == session.Hooks || o.Trace != session.Trace || o.Via != "1.1 ruralz" || !o.Readable ||
			!o.Deadline.Equal(epoch().Add(5*time.Second)) || o.Messages.MaxBytes != handlertest.DefaultLimits().MaxResponseBodyBytes || o.Gone() {
			t.Errorf("Outbound = %+v, want the operation's own exchange, hooks and deadline on the session's trace", o)
		}
		o.Reached.Store(true)
		op.Answered(&snapshot.UpstreamResponse{Status: http.StatusOK, Upstream: "orders", Endpoint: "10.0.0.1:80", Attempts: 2}, nil)
		half := op.Stream().Half(stream.ToClient)
		out, err := half.Run(opCtx, stream.Piece{Data: []byte("event")})
		if err != nil || string(out) != "EVENT" {
			t.Errorf("Run = %q, %v, want what the Policy made of the event", out, err)
		}
		half.Done()
		op.End(ctx, http.StatusOK, "")
		if opCtx.Err() == nil {
			t.Error("the context of an ended operation goes on")
		}
	}, snapshot.BodyNeeds{},
		handlertest.Policy("seen", phase.ClassAuth, v1alpha1.PolicyTypeHeaders, seen, phase.OnRequestHeaders, phase.OnRequestBody, phase.OnLog),
		handlertest.Policy("quota", phase.ClassAdmission, v1alpha1.PolicyTypeQuota, quota, phase.OnRequestHeaders, phase.OnLog), upper)
	if want := []string{"onRequestHeaders", "onRequestBody", "onLog"}; !slices.Equal(phases, want) || !slices.Equal(bodies, []string{"POST tenant=a its body"}) {
		t.Errorf("Phases of a Policy = %v with %v, want %v: the session's admission, the operation, the session's end", phases, bodies, want)
	}
	if want := []string{"GET ", "POST denied", "POST admitted"}; !slices.Equal(quota.asked, want) {
		t.Errorf("the quota was asked for %q, want %q", quota.asked, want)
	}
	want := []filter.Final{
		{Status: http.StatusTooManyRequests, Code: "RZ-RL-003", Committed: true},
		{Status: http.StatusOK, LegStatus: http.StatusOK, Committed: true, UpstreamReached: true},
		{Status: http.StatusNoContent, Committed: true, UpstreamReached: true},
	}
	if !slices.Equal(quota.finals, want) {
		t.Errorf("the quota settled with %+v, want %+v", quota.finals, want)
	}
	rec := k.record()
	if rec.Method != http.MethodGet || rec.Upstream != "orders" || rec.Endpoint != "10.0.0.1:80" || rec.Attempts != 2 ||
		rec.ShortCircuitPolicy != "quota" || rec.ShortCircuitPhase != phase.OnRequestHeaders || rec.Status != http.StatusNoContent || rec.Code != "" {
		t.Errorf("record = %+v, want the session's with its last leg and the denial", rec)
	}
}

// TestCallOperationAnswered checks which leg the access record of a session names: the one
// that has answered or failed last, whichever operation it was of. A response that no leg
// has returned, which is that of a Policy, and an error that is none of a leg's leave the
// last one there.
func TestCallOperationAnswered(t *testing.T) {
	leg := &snapshot.UpstreamResponse{Status: http.StatusOK, Upstream: "orders", Endpoint: "10.0.0.1:80", Attempts: 2, Live: true}
	failed := &upstream.LegError{Upstream: "users", Endpoint: "10.0.0.2:80", Attempts: 3, Err: errUpstream(codeUpstreamReset)}
	type answer struct {
		u   *snapshot.UpstreamResponse
		err error
	}
	for _, tt := range []struct {
		name, upstream, endpoint string
		attempts                 int
		answers                  []answer
	}{
		{"none", "", "", 0, nil},
		{"a leg", "orders", "10.0.0.1:80", 2, []answer{{u: leg}}},
		{"a leg, then one that fails", "users", "10.0.0.2:80", 3, []answer{{u: leg}, {err: failed}}},
		{"a leg that fails, then another", "orders", "10.0.0.1:80", 2, []answer{{err: failed}, {u: leg}}},
		{"a leg, then a Policy", "orders", "10.0.0.1:80", 2, []answer{{u: leg}, {u: &snapshot.UpstreamResponse{Status: http.StatusOK, Live: true}}}},
		{"a leg, then an error of the Node", "orders", "10.0.0.1:80", 2, []answer{{u: leg}, {err: errUpstream("RZ-RT-033")}}},
	} {
		t.Run(tt.name, func(t *testing.T) {
			k := newKit(t)
			k.operations(func(ctx context.Context, c snapshot.Call) {
				for _, a := range tt.answers {
					opCtx, op, err := c.Operation(ctx, jsonPost(), nil)
					if err != nil {
						t.Fatal(err)
					}
					if gen := op.Admit(opCtx); gen != nil {
						t.Fatalf("Admit = %+v, want nil", gen)
					}
					op.Answered(a.u, a.err)
					op.End(ctx, http.StatusOK, "")
				}
			}, snapshot.BodyNeeds{})
			if rec := k.record(); rec.Upstream != tt.upstream || rec.Endpoint != tt.endpoint || rec.Attempts != tt.attempts {
				t.Errorf("record = %+v, want %d attempts of %q at %q", rec, tt.attempts, tt.upstream, tt.endpoint)
			}
		})
	}
}

// TestCallOperationTime checks how long an operation has: the timeout that its Route
// has for a request, from its own beginning, unless it lasts, and never longer than
// its session.
func TestCallOperationTime(t *testing.T) {
	k := newKit(t)
	k.operations(func(ctx context.Context, c snapshot.Call) {
		begin := func() (context.Context, snapshot.SessionOperation) {
			t.Helper()
			opCtx, op, err := c.Operation(ctx, jsonPost(), nil)
			if err != nil {
				t.Fatal(err)
			}
			return opCtx, op
		}
		k.clk.Advance(time.Minute)
		queryCtx, query := begin()
		lastsCtx, lasts := begin()
		if err := lasts.LongLived(); err != nil {
			t.Fatal(err)
		}
		if d := lasts.Outbound().Deadline; !d.Equal(epoch().Add(time.Hour)) {
			t.Errorf("deadline = %v, want that of the session", d)
		}
		k.clk.Advance(5*time.Second - 1)
		if queryCtx.Err() != nil {
			t.Error("a query ended before the Route's timeout")
		}
		k.clk.Advance(1)
		<-queryCtx.Done()
		if err := context.Cause(queryCtx); !errors.Is(err, context.DeadlineExceeded) || query.Outbound().Gone() { //nolint:contextcheck // the context is that of the operation.
			t.Errorf("the query ended with %v, want its deadline and nobody gone", err)
		}
		if lastsCtx.Err() != nil || ctx.Err() != nil {
			t.Error("the deadline of the query ended more than it")
		}
		query.End(ctx, http.StatusGatewayTimeout, "RZ-UP-003")
		k.clk.Advance(time.Hour - 66*time.Second)
		lateCtx, late := begin()
		if d := late.Outbound().Deadline; !d.Equal(epoch().Add(time.Hour)) {
			t.Errorf("the deadline of a late query = %v, want that of the session", d)
		}
		k.clk.Advance(time.Second)
		<-lastsCtx.Done()
		<-lateCtx.Done()
		if err := context.Cause(lastsCtx); !errors.Is(err, context.DeadlineExceeded) { //nolint:contextcheck // the context is that of the operation.
			t.Errorf("the subscription ended with %v, want the session's deadline", err)
		}
		lasts.End(ctx, http.StatusOK, "RZ-UP-009")
		late.End(ctx, 0, "")
	}, snapshot.BodyNeeds{})
}

// TestCallOperationMirrors checks what the mirrors of a Route get of a session: the first
// attempt of each operation, with its own variables and the time that it has, also when
// two of them send theirs at once, and nothing of an operation that lasts or of the session
// itself.
func TestCallOperationMirrors(t *testing.T) {
	k := newKit(t, func(o *kitOptions) { o.mirrors = true })
	legs := newMirrorLegs()
	close(legs.release)
	rt := sessionRoute(func(ctx context.Context, c snapshot.Call) {
		if err := c.LongLived(snapshot.LongLived{}); err != nil {
			t.Fatal(err)
		}
		begin := func() snapshot.SessionOperation {
			t.Helper()
			_, op, err := c.Operation(ctx, jsonPost(), nil)
			if err != nil {
				t.Fatal(err)
			}
			return op
		}
		subscription := begin()
		if err := subscription.LongLived(); err != nil {
			t.Fatal(err)
		}
		if c.Outbound().Mirror != nil || subscription.Outbound().Mirror != nil {
			t.Error("a session or a subscription is offered to the mirrors")
		}
		subscription.End(ctx, http.StatusOK, "")
		var ops []snapshot.SessionOperation
		var all sync.WaitGroup
		for _, name := range []string{"first", "second"} {
			k.clk.Advance(time.Second)
			op := begin()
			ops = append(ops, op)
			sink := op.Outbound().Mirror
			if sink == nil {
				t.Fatal("a query is not offered to the mirrors")
			}
			all.Go(func() {
				sink.MirrorAttempt(&http.Request{Method: http.MethodPost, URL: &url.URL{Path: "/" + name}, Header: http.Header{}, Body: http.NoBody})
			})
		}
		all.Wait()
		for _, op := range ops {
			op.End(ctx, http.StatusOK, "")
		}
		c.Refuse(ctx, &filter.Response{Status: http.StatusNoContent})
		c.Answer(ctx)
	})
	rt.Mirrors = []*snapshot.Mirror{routeMirror(k, "r")}
	s := k.publish(handlertest.Spec{MirrorLegs: legs, Routes: []handlertest.Route{rt}})
	k.get("/graph")
	waitUntil(t, "the end of the mirrors", func() bool { return pins(s) == 0 })
	legs.mu.Lock()
	defer legs.mu.Unlock()
	got := map[string]time.Duration{}
	for _, c := range legs.copies {
		if c.Stripe != k.conn.StripeV {
			t.Errorf("the copy of %s counts on stripe %d, want %d", c.Request.URL.Path, c.Stripe, k.conn.StripeV)
		}
		got[c.Request.URL.Path] = c.Deadline.Sub(epoch())
	}
	if want := map[string]time.Duration{"/first": 6 * time.Second, "/second": 7 * time.Second}; !maps.Equal(got, want) {
		t.Errorf("the mirror got copies with the deadlines %v, want %v", got, want)
	}
	if !slices.Equal(legs.keys, []string{"shadow /graph", "shadow /graph"}) {
		t.Errorf("the ring-hash keys are over %q, want the variables of the two operations", legs.keys)
	}
}

// TestCallOperationCanceled checks an operation that its client lets go of: its
// context ends, and its legs learn that nobody waits for them, while the others go on.
func TestCallOperationCanceled(t *testing.T) {
	k := newKit(t)
	k.operations(func(ctx context.Context, c snapshot.Call) {
		opCtx, op, err := c.Operation(ctx, jsonPost(), nil)
		if err != nil {
			t.Fatal(err)
		}
		otherCtx, other, err := c.Operation(ctx, jsonPost(), nil)
		if err != nil {
			t.Fatal(err)
		}
		op.Cancel()
		if !errors.Is(context.Cause(opCtx), context.Canceled) || !op.Outbound().Gone() {
			t.Error("the canceled operation goes on")
		}
		if otherCtx.Err() != nil || other.Outbound().Gone() || ctx.Err() != nil {
			t.Error("it took others with it")
		}
		op.End(ctx, 0, "")
		other.End(ctx, http.StatusOK, "")
	}, snapshot.BodyNeeds{})
}

// TestCallStreamBare checks the stream of messages that a session's protocol answers
// itself: no onChunk Policy sees them, and the cap holds for them.
func TestCallStreamBare(t *testing.T) {
	k := newKit(t)
	k.serveOne(func(ctx context.Context, c snapshot.Call) {
		s, err := c.Stream(snapshot.StreamConfig{Bare: true})
		if err != nil || s == nil || k.budget.Used() != stream.Reservation {
			t.Fatalf("Stream = %v, %v with %d bytes held, want one", s, err, k.budget.Used())
		}
		defer s.Close()
		h := s.Half(stream.ToUpstream)
		if b, err := h.Read(ctx, strings.NewReader("m"), -1); err != nil || string(b) != "m" {
			t.Errorf("Read = %q, %v", b, err)
		}
		if _, err := h.Run(ctx, stream.Piece{Data: []byte("m")}); err != nil {
			t.Errorf("Run: %v", err)
		}
		h.Done()
		big := strings.NewReader(strings.Repeat("a", int(handlertest.DefaultLimits().MaxChunkBytes)+1))
		if _, err := h.Read(ctx, big, -1); codeOf(err) != codeTooLarge {
			t.Errorf("a message over limits.maxChunkBytes = %v, want RZ-RT-013", err)
		}
		c.Refuse(ctx, &filter.Response{Status: http.StatusOK})
		c.Answer(ctx)
	}, "", onChunk(func(filter.Chunk) filter.Result {
		t.Error("an onChunk Policy sees a message of the session's protocol")
		return filter.Next()
	}))
}

// framed is a Source whose messages come from a channel and stand in brackets
// between the words of their protocol. It cannot carry the message "bad".
type framed struct {
	msgs chan string
	sent []string
}

func (f *framed) Next(ctx context.Context, h *stream.Half) (stream.Piece, error) {
	select {
	case m, more := <-f.msgs:
		if !more {
			return stream.Piece{}, io.EOF
		}
		b, err := h.Read(ctx, strings.NewReader(m), int64(len(m)))
		return stream.Piece{Data: b, Plain: m == "plain"}, err
	case <-ctx.Done():
		return stream.Piece{}, context.Cause(ctx)
	}
}
func (f *framed) Sent(b []byte)                       { f.sent = append(f.sent, string(b)) }
func (*framed) Value(stream.Direction, []byte) any    { return nil }
func (*framed) Tail(stream.Direction, []byte) string  { return "" }
func (*framed) Resumable()                            {}
func (*framed) Frame(b []byte) (_, _ []byte, _ error) { return frame(b) }
func (*framed) Last() []byte                          { return []byte(".") }
func (*framed) End(e stream.End) []byte {
	if e.Retry > 0 {
		return []byte("again in " + strconv.Itoa(int(e.Retry/time.Second)))
	}
	return []byte("failed with " + e.Code)
}

// frame puts b between brackets, but for "bad".
func frame(b []byte) (before, behind []byte, err error) {
	if string(b) == "bad" {
		return nil, nil, errUpstream("RZ-PLG-007")
	}
	return []byte("<"), []byte(">"), nil
}

// live answers with the messages of f, the beginning of a subscription's events.
func (f *framed) live() snapshot.Forwarder {
	return answer(func() *snapshot.UpstreamResponse {
		return &snapshot.UpstreamResponse{Status: http.StatusOK, Header: eventHeader(), Body: newTracked(""), Source: f, Live: true, Upstream: "graph"}
	})
}

// graphRouteTo returns a Route of GraphQL operations named "r" that forwards to f.
func graphRouteTo(f snapshot.Forwarder, needs snapshot.BodyNeeds, ps ...*snapshot.Policy) handlertest.Route {
	rt := route("r", f, ps...)
	rt.Protocol, rt.Body = v1alpha1.UpstreamProtocolGraphQL, needs
	rt.Body.RequestGate = true
	rt.Decoder = handlertest.DecoderFunc(func(context.Context, filter.Exchange) (any, *filter.Response) { return asks(true), nil })
	return rt
}

// TestLiveResponse checks the events of a subscription on a Route whose other
// responses are read whole, by a Policy and for the Response Cache: nothing gates
// them, and neither kind of Policy runs on them. They count as any event stream.
func TestLiveResponse(t *testing.T) {
	k := newKit(t)
	src := &framed{msgs: make(chan string)}
	var ran []string
	named := func(name string, typ v1alpha1.PolicyType, reads bool) *snapshot.Policy {
		p := handlertest.Policy(name, phase.ClassTransform, typ, phaseLog(&ran, name), phase.OnResponse)
		p.ReadsResponse = reads
		return p
	}
	k.publish(handlertest.Spec{Routes: []handlertest.Route{graphRouteTo(src.live(), snapshot.BodyNeeds{ResponseGate: true, DocumentGate: true, ResponseTee: true},
		named("cache", v1alpha1.PolicyTypeCache, false), named("reads", v1alpha1.PolicyTypeTransformResponse, true), named("headers", "", false))}})
	c := k.liveDo(httptest.NewRequestWithContext(t.Context(), http.MethodPost, "/", strings.NewReader("{}")))
	c.began()
	src.msgs <- "a"
	if got := c.next(); got != "<a>" {
		t.Errorf("the client got %q, want the message at once", got)
	}
	close(src.msgs)
	if body, aborted := c.ends(); aborted || body != "<a>." {
		t.Errorf("aborted %t, the client got %q", aborted, body)
	}
	if want := []string{"headers onResponse"}; !slices.Equal(ran, want) {
		t.Errorf("Policies ran = %v, want %v", ran, want)
	}
	if rec := k.record(); rec.Protocol != protoSSE || rec.MessagesOut != 1 || rec.Upstream != "graph" || rec.Code != "" {
		t.Errorf("record = %+v, want an event stream with one message", rec)
	}
	lh, rh := k.plan.ListenerHandles(handlertest.ListenerName), k.plan.RouteHandles("r")
	if v := lh.Sessions[emit.ProtoSSE].Values(); len(v) != 1 || len(lh.Sessions[emit.ProtoGraphQL].Values()) != 0 || len(rh.Duration.Values()) != 0 {
		t.Errorf("durations = %v of event streams, want one, and of nothing else", v)
	}
	if n := rh.Buffered.Value(); n != 0 {
		t.Errorf("%d buffered streams counted, want none", n)
	}
}

// TestFramedStream checks a Source whose messages stand between words of their
// protocol: the Policies get and put messages alone, one that is taken out leaves no
// words, bytes between two messages get none, and one that the protocol cannot carry
// ends the stream in its place. What ends a complete stream in the protocol follows its
// last message, that with which a Policy ended it too, and nothing that failed.
func TestFramedStream(t *testing.T) {
	put := map[string]string{"b": "changed", "c": "", "d": "bad"}
	policy := onChunk(func(c filter.Chunk) filter.Result {
		if to, ok := put[string(c.Data())]; ok {
			_ = c.Replace([]byte(to))
		}
		if string(c.Data()) == "last" {
			c.End("")
		}
		return filter.Next()
	})
	for _, tt := range []struct {
		name string
		msgs []string
		want string
		sent []string
		code string
	}{
		{"whole", []string{"a", "b", "c", "plain", "a"}, "<a><changed>plain<a>.", []string{"a", "changed", "", "plain", "a"}, ""},
		{"without a message", nil, ".", nil, ""},
		{"ended by a Policy", []string{"a", "last", "a"}, "<a><last>.", []string{"a", "last"}, ""},
		{"a message nothing can carry", []string{"a", "d", "a"}, "<a>failed with RZ-PLG-007", []string{"a", ""}, "RZ-PLG-007"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			k := newKit(t)
			src := &framed{msgs: make(chan string, len(tt.msgs))}
			for _, m := range tt.msgs {
				src.msgs <- m
			}
			close(src.msgs)
			k.publish(handlertest.Spec{Routes: []handlertest.Route{graphRouteTo(src.live(), snapshot.BodyNeeds{Chunks: true}, policy)}})
			res := k.do(httptest.NewRequestWithContext(t.Context(), http.MethodPost, "/", strings.NewReader("{}")))
			if res.Body.String() != tt.want || !slices.Equal(src.sent, tt.sent) || res.aborted {
				t.Errorf("the client got %q and the Source learned of %q, want %q and %q", res.Body.String(), src.sent, tt.want, tt.sent)
			}
			if rec := k.record(); rec.Code != tt.code || rec.ResponseBytes != int64(len(tt.want)) {
				t.Errorf("record = %q with %d bytes, want %q with %d", rec.Code, rec.ResponseBytes, tt.code, len(tt.want))
			}
		})
	}
}

// TestFramedStreamGoesAway checks that a Source whose client may connect again gets
// to say so when its snapshot retires or its Node drains.
func TestFramedStreamGoesAway(t *testing.T) {
	for _, why := range []string{codeGrace, codeDrain} {
		t.Run(why, func(t *testing.T) {
			k := newKit(t)
			src := &framed{msgs: make(chan string)}
			s := k.publish(handlertest.Spec{Routes: []handlertest.Route{graphRouteTo(src.live(), snapshot.BodyNeeds{})}})
			c := k.liveDo(httptest.NewRequestWithContext(t.Context(), http.MethodPost, "/", strings.NewReader("{}")))
			c.began()
			goodbyes(k, s)[why]()
			if body, aborted := c.ends(); aborted || !strings.HasPrefix(body, "again in ") {
				t.Errorf("aborted %t, the client got %q, want when to connect again", aborted, body)
			}
			if rec := k.record(); rec.Code != "" {
				t.Errorf("code = %q, want none: nothing failed", rec.Code)
			}
		})
	}
}
