// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package upstream

import (
	"context"
	"crypto/tls"
	"errors"
	"io"
	"net/http"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/ravindu-rev/ruralz/internal/cel/celtest"
	"github.com/ravindu-rev/ruralz/internal/egress"
	"github.com/ravindu-rev/ruralz/internal/expr"
	"github.com/ravindu-rev/ruralz/internal/filter"
	"github.com/ravindu-rev/ruralz/internal/gateway/body"
	"github.com/ravindu-rev/ruralz/internal/gateway/grpc/transport"
	"github.com/ravindu-rev/ruralz/internal/gateway/snapshot"
	"github.com/ravindu-rev/ruralz/internal/gateway/upstream/health"
	"github.com/ravindu-rev/ruralz/internal/gateway/upstream/resilience"
	"github.com/ravindu-rev/ruralz/internal/secret"
	"github.com/ravindu-rev/ruralz/internal/telemetry/emit"
	"github.com/ravindu-rev/ruralz/internal/testkit/mockgrpc"
	"github.com/ravindu-rev/ruralz/pkg/config/v1alpha1"
)

// procedure is the one the calls of these tests make.
const procedure = "/shop.Orders/Get"

// gRPC status codes of these tests (transcode.Code).
const (
	codeInvalidArgument = 3
	codeUnavailable     = 14
)

// grpcServer starts a gRPC server that answers procedure with h.
func grpcServer(t *testing.T, c mockgrpc.Config, h mockgrpc.Handler) *mockgrpc.Server {
	t.Helper()
	c.Handler = h
	s, err := mockgrpc.Start(context.WithoutCancel(t.Context()), c)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(s.Close)
	return s
}

// grpcServers starts one server per handler and returns them in the order in
// which lowSource picks among them, with the handlers in that order.
func grpcServers(t *testing.T, hs ...mockgrpc.Handler) []*mockgrpc.Server {
	t.Helper()
	slots := make([]atomic.Pointer[mockgrpc.Handler], len(hs))
	srvs := make([]*mockgrpc.Server, len(hs))
	index := map[*mockgrpc.Server]*atomic.Pointer[mockgrpc.Handler]{}
	for i := range hs {
		slot := &slots[i]
		srvs[i] = grpcServer(t, mockgrpc.Config{}, func(c *mockgrpc.Call) error { return (*slot.Load())(c) })
		index[srvs[i]] = slot
	}
	slices.SortFunc(srvs, func(a, b *mockgrpc.Server) int { return strings.Compare(a.Addr(), b.Addr()) })
	for i, s := range srvs {
		index[s].Store(&hs[i])
	}
	return srvs
}

// grpcUpstream returns a grpc Upstream with static Endpoints.
func grpcUpstream(addrs ...string) *v1alpha1.Upstream {
	u := newUpstream("orders", addrs...)
	u.Spec.Protocol = v1alpha1.UpstreamProtocolGRPC
	return u
}

// unaryCall returns a unary call of procedure with message m.
func unaryCall(t *testing.T, m string, h snapshot.LegHooks) *snapshot.Outbound {
	t.Helper()
	x := exchange(http.MethodPost, procedure)
	x.Hdr = http.Header{"Content-Type": {"application/grpc"}}
	o := outbound(x, h)
	o.Body = messageBody(t, m)
	o.Messages.MaxBytes = 1 << 20
	return o
}

// messageBody returns the body of a unary call whose message is m.
func messageBody(t *testing.T, m string) *body.Request {
	t.Helper()
	q := &body.Request{}
	if err := q.PrepareMessage(t.Context(), strings.NewReader(m), int64(len(m)), 1<<20, body.NewBudget(1<<20, &gauge{}), 0); err != nil {
		t.Fatal(err)
	}
	return q
}

// answer returns a handler that answers every unary call with m.
func answer(m string) mockgrpc.Handler {
	return mockgrpc.Unary(func(*mockgrpc.Call, []byte) ([]byte, error) { return []byte(m), nil })
}

// refuse returns a handler that ends every call with a status.
func refuse(code uint32, message string) mockgrpc.Handler {
	return func(*mockgrpc.Call) error { return mockgrpc.Status(code, message) }
}

// client is the request body of a streamed call, whose messages come when a test
// says them.
type client struct {
	mu     sync.Mutex
	sender transport.Sender
	starts chan struct{}
	said   atomic.Bool
}

func newClient() *client { return &client{starts: make(chan struct{}, 8)} }

func (*client) ContentLength() int64           { return -1 }
func (c *client) Replayable() bool             { return !c.said.Load() }
func (c *client) Open() (io.ReadCloser, error) { return c, nil }
func (*client) Buffered() []byte               { return nil }
func (*client) Read([]byte) (int, error)       { return 0, io.EOF }
func (*client) Close() error                   { return nil }
func (*client) Hold()                          {}

func (c *client) Start(s transport.Sender) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.sender = s
	c.starts <- struct{}{}
}

// opened waits until the call is open.
func (c *client) opened(t *testing.T) {
	t.Helper()
	signaled(t, "the open stream", c.starts)
}

// say sends the message "one" on the open stream.
func (c *client) say(t *testing.T) {
	t.Helper()
	c.said.Store(true)
	c.mu.Lock()
	defer c.mu.Unlock()
	if err := c.sender.Send([]byte("one")); err != nil {
		t.Errorf("send: %v", err)
	}
}

// last sends the message "last", behind which the call ends.
func (c *client) last(t *testing.T) *transport.Goodbye {
	t.Helper()
	c.said.Store(true)
	c.mu.Lock()
	defer c.mu.Unlock()
	bye, err := c.sender.Last([]byte("last"), func() { t.Error("the message is late") })
	if err != nil {
		t.Fatalf("the last message: %v", err)
	}
	return bye
}

// done half-closes it.
func (c *client) done(t *testing.T) {
	t.Helper()
	c.mu.Lock()
	defer c.mu.Unlock()
	if err := c.sender.CloseSend(); err != nil {
		t.Errorf("half-close: %v", err)
	}
}

// streamCall returns a streamed call of procedure by c, with an hour until the
// Route deadline.
func streamCall(c *client, h snapshot.LegHooks) *snapshot.Outbound {
	x := exchange(http.MethodPost, procedure)
	x.Hdr = http.Header{"Content-Type": {"application/grpc"}}
	o := outbound(x, h)
	o.Body, o.Deadline, o.Messages.MaxBytes = c, epoch().Add(time.Hour), 1<<20
	return o
}

// TestGRPCUnaryCall checks what goes to a grpc Upstream and what comes back: the
// message byte for byte on the procedure's path at the Endpoint's authority, the
// client's fields as metadata, with the trace context and without what belongs to
// one hop or to the client's own protocol, and the reply with the metadata around
// it.
func TestGRPCUnaryCall(t *testing.T) {
	var got mockgrpc.Call
	var message string
	srv := grpcServer(t, mockgrpc.Config{}, mockgrpc.Unary(func(c *mockgrpc.Call, m []byte) ([]byte, error) {
		got, message = *c, string(m)
		if err := c.SetHeader(map[string][]string{"x-served-by": {"a"}}); err != nil {
			return nil, err
		}
		c.SetTrailer(map[string][]string{"x-cost": {"3"}, "x-raw-bin": {"\x00\xff"}})
		return []byte("order 42"), nil
	}))
	f := newFixture(t)
	met := newMetrics()
	up := f.upstream(f.compile(nil, Config{Upstream: grpcUpstream(srv.Addr()), Metrics: met.m}), "orders")
	o := unaryCall(t, "id=42", nil)
	o.X.Header()["X-User"] = []string{"u1", "u2"}
	o.X.Header()["X-Key-Bin"] = []string{"AAE"}
	o.X.Header()["Grpc-Timeout"] = []string{"1S"}
	o.X.Header()["User-Agent"] = []string{"client/1.0"}
	o.X.Header()["Connection"] = []string{"X-Hop"}
	o.X.Header()["X-Hop"] = []string{"1"}
	o.Trailer = http.Header{"X-Checksum": {"9"}}
	r, err := up.Leg(t.Context(), o, Target{})
	if err != nil {
		t.Fatalf("Leg: %v", err)
	}
	if active, idle := met.connections(); active+idle != 1 {
		t.Errorf("%d connections active and %d idle with the reply unread, want one", active, idle)
	}
	if b := readAll(t, r); b != "order 42" || r.Status != http.StatusOK || r.Attempts != 1 || r.Endpoint != srv.Addr() {
		t.Errorf("Leg = %d %q from %s after %d attempts", r.Status, b, r.Endpoint, r.Attempts)
	}
	if r.Header.Get("X-Served-By") != "a" || r.Trailer.Get("X-Cost") != "3" || r.Trailer.Get("X-Raw-Bin") != "AP8" || r.Trailer.Get("Grpc-Status") != "0" {
		t.Errorf("header %v, trailer %v", r.Header, r.Trailer)
	}
	if message != "id=42" || got.Procedure != procedure || got.Authority != srv.Addr() {
		t.Errorf("the server got %q for %s at %s", message, got.Procedure, got.Authority)
	}
	for name, want := range map[string][]string{
		"x-user":          {"u1", "u2"},
		"x-key-bin":       {"\x00\x01"},
		"traceparent":     {injected},
		"x-forwarded-for": {"203.0.113.7"},
		"x-hop":           nil,
		"x-checksum":      nil,
	} {
		if !slices.Equal(got.Metadata[name], want) {
			t.Errorf("metadata %s = %q, want %q", name, got.Metadata[name], want)
		}
	}
	if ua := got.Metadata["user-agent"]; len(ua) != 1 || !strings.HasPrefix(ua[0], "grpc-go/") {
		t.Errorf("user-agent = %q, want that of the client that speaks to the server", ua)
	}
	if got.Timeout <= 5*time.Second || got.Timeout > 7500*time.Millisecond {
		t.Errorf("grpc-timeout = %v, want that of the first of two attempts in 15 s, whatever the client's field says", got.Timeout)
	}
	if a := met.attempts.list(); !slices.Equal(a, []string{"200"}) {
		t.Errorf("attempts = %v, want [200]", a)
	}
	met.waitConnections(t, 0, 1)
}

// TestGRPCStatus checks that the status with which a grpc Upstream ends a call is
// its answer: it comes back in the header, untouched, under the HTTP status of
// its code, which retryOn, failureWhen and the attempts metric read.
func TestGRPCStatus(t *testing.T) {
	const wantsRetry = `response != null && "grpc-status" in response.headers && response.headers["grpc-status"] == "14"`
	for _, tc := range []struct {
		name     string
		first    mockgrpc.Handler
		retryOn  string
		status   int
		code     string
		attempts []string
		failures int
	}{
		{"a refusal is final by default", refuse(codeUnavailable, "warming up"), "", http.StatusServiceUnavailable, "14", []string{"503"}, 1},
		{"retryOn reads grpc-status", refuse(codeUnavailable, "warming up"), wantsRetry, http.StatusOK, "0", []string{"503", "200"}, 1},
		{"another status is not retried", refuse(codeInvalidArgument, "no such id"), wantsRetry, http.StatusBadRequest, "3", []string{"400"}, 0},
		{"a success has no grpc-status to read", answer("first"), wantsRetry, http.StatusOK, "0", []string{"200"}, 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			srvs := grpcServers(t, tc.first, answer("second"))
			f := newFixture(t)
			met := newMetrics()
			c := Config{Upstream: grpcUpstream(srvs[0].Addr(), srvs[1].Addr()), Metrics: met.m}
			if tc.retryOn != "" {
				c.RetryOn = celtest.Program(t, celtest.At(expr.PlaceRetryOn), tc.retryOn)
			}
			up := f.upstream(f.compile(nil, c), "orders")
			r, err := up.Leg(t.Context(), unaryCall(t, "id=42", nil), Target{})
			if err != nil {
				t.Fatalf("Leg: %v", err)
			}
			readAll(t, r)
			code := r.Header.Get("Grpc-Status") + r.Trailer.Get("Grpc-Status")
			if r.Status != tc.status || code != tc.code || !slices.Equal(met.attempts.list(), tc.attempts) {
				t.Errorf("Leg = %d with grpc-status %q after %v, want %d with %q after %v", r.Status, code, met.attempts.list(), tc.status, tc.code, tc.attempts)
			}
			if st := up.rt.tracker.Status(f.clk.Now()); st[0].ConsecutiveErrors != tc.failures {
				t.Errorf("failures of the first Endpoint = %d, want %d", st[0].ConsecutiveErrors, tc.failures)
			}
			if met.cel[emit.CELRetryOn].get() != 0 {
				t.Error("retryOn failed")
			}
		})
	}
}

// TestGRPCFailures checks the code of every way in which a grpc Upstream gives no
// status, and the error kind that retryOn reads.
func TestGRPCFailures(t *testing.T) {
	raw := func(t *testing.T, h http.HandlerFunc) string {
		t.Helper()
		s, err := mockgrpc.StartRaw(context.WithoutCancel(t.Context()), nil, h)
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(s.Close)
		return s.Addr()
	}
	for _, tc := range []struct {
		name string
		addr func(t *testing.T) string
		code string
		kind resilience.Kind
	}{
		{"nobody listens", func(*testing.T) string { return "127.0.0.1:1" }, "RZ-UP-001", resilience.KindConnect},
		{"a server that speaks HTTP/1.1 only", func(t *testing.T) string { return newServer(t, status(http.StatusOK, "")).addr }, "RZ-UP-001", resilience.KindConnect},
		{"a stream that breaks off", func(t *testing.T) string {
			return raw(t, func(http.ResponseWriter, *http.Request) { panic(http.ErrAbortHandler) })
		}, "RZ-UP-004", resilience.KindReset},
		{"a response that is no gRPC", func(t *testing.T) string {
			return raw(t, func(w http.ResponseWriter, _ *http.Request) { _, _ = io.WriteString(w, "<html>") })
		}, "RZ-UP-004", resilience.KindReset},
		{"an end without a status", func(t *testing.T) string {
			return raw(t, func(w http.ResponseWriter, _ *http.Request) {
				w.Header().Set("Content-Type", "application/grpc")
				_, _ = w.Write(mockgrpc.Frame([]byte("reply")))
			})
		}, "RZ-UP-004", resilience.KindReset},
		{"a header block over the cap", func(t *testing.T) string {
			return grpcServer(t, mockgrpc.Config{}, func(c *mockgrpc.Call) error {
				return errors.Join(c.SetHeader(map[string][]string{"x-large": {strings.Repeat("a", MaxResponseHeaderBytes)}}), c.Send(nil))
			}).Addr()
		}, "RZ-UP-004", resilience.KindReset},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newFixture(t)
			met := newMetrics()
			u := grpcUpstream(tc.addr(t))
			u.Spec.Retries = &v1alpha1.Retries{Attempts: ptr[int32](0)}
			up := f.upstream(f.compile(nil, Config{Upstream: u, Metrics: met.m}), "orders")
			_, err := up.Leg(t.Context(), unaryCall(t, "m", nil), Target{})
			wantLegError(t, err, tc.code, tc.kind)
			if a := met.attempts.list(); !slices.Equal(a, []string{tc.kind.String()}) {
				t.Errorf("attempts = %v, want [%v]", a, tc.kind)
			}
		})
	}
}

// TestGRPCReplyOverTheLimit checks that a reply over the limit of its leg fails
// with filter.ErrTooLarge as it is read, and that the limit of a composition step
// comes before that of the request.
func TestGRPCReplyOverTheLimit(t *testing.T) {
	srv := grpcServer(t, mockgrpc.Config{}, answer("0123456789"))
	f := newFixture(t)
	up := f.upstream(f.compile(nil, Config{Upstream: grpcUpstream(srv.Addr())}), "orders")
	for _, tc := range []struct {
		name       string
		max        int64
		target     Target
		exceeds    bool
		wantLength int64
	}{
		{"at the limit", 10, Target{}, false, 10},
		{"over the limit", 9, Target{}, true, 10},
		{"over that of a step", 100, Target{Step: "price", MaxBodyBytes: 4}, true, 5},
		{"within that of a step", 4, Target{Step: "price", MaxBodyBytes: 100}, false, 10},
	} {
		t.Run(tc.name, func(t *testing.T) {
			o := unaryCall(t, "m", nil)
			o.Messages.MaxBytes = tc.max
			r, err := up.Leg(t.Context(), o, tc.target)
			if err != nil {
				t.Fatalf("Leg: %v", err)
			}
			b, err := io.ReadAll(r.Body)
			_ = r.Body.Close()
			if errors.Is(err, filter.ErrTooLarge) != tc.exceeds || !tc.exceeds && string(b) != "0123456789" {
				t.Errorf("read %q, %v", b, err)
			}
			if r.Status != http.StatusOK {
				t.Errorf("status = %d, want 200", r.Status)
			}
		})
	}
}

// TestGRPCReplyMemory checks that a reply that is larger than what a server may send
// unasked is charged to the buffer budget before it comes and until it is read or its
// body closed, and that a budget without room for it ends the body and not the attempt.
func TestGRPCReplyMemory(t *testing.T) {
	const size = 5 * body.Increment
	reply := strings.Repeat("r", size)
	srv := grpcServer(t, mockgrpc.Config{}, answer(reply))
	f := newFixture(t)
	bodies := body.NewBudget(100*body.Increment, nil)
	f.m = NewManager(Options{Clock: f.clk, Rand: lowSource{}, Dial: f.dial.dial, Status: f.status, Tracer: f.tracer, Bodies: bodies})
	up := f.upstream(f.compile(nil, Config{Upstream: grpcUpstream(srv.Addr())}), "orders")
	for _, tc := range []struct {
		name string
		// room is what the budget has for the reply, in increments, and read how much of
		// it is read before its body is closed.
		room int64
		read int64
		err  error
		// left is what is charged then, before it is.
		left int64
	}{
		// The reply and its prefix are one byte longer than ten pieces of 16 KiB.
		{"without room", 5, size, filter.ErrBudget, 0},
		{"with room", 6, size, nil, 0},
		{"half read", 6, size / 2, nil, 4},
		{"unread", 6, 0, nil, 6},
	} {
		t.Run(tc.name, func(t *testing.T) {
			bodies.SetExternal(bodies.Total() - bodies.StreamShare() - tc.room*body.Increment)
			defer bodies.SetExternal(0)
			r, err := up.Leg(t.Context(), unaryCall(t, "m", nil), Target{})
			if err != nil || r.Status != http.StatusOK {
				t.Fatalf("Leg = %+v, %v", r, err)
			}
			b, err := io.ReadAll(io.LimitReader(r.Body, tc.read))
			if !errors.Is(err, tc.err) || tc.err == nil && string(b) != reply[:tc.read] {
				t.Errorf("read %d bytes, %v, want %d, %v", len(b), err, tc.read, tc.err)
			}
			if got := bodies.Used(); got != tc.left*body.Increment {
				t.Errorf("%d bytes are charged for what is left, want %d increments", got, tc.left)
			}
			_ = r.Body.Close()
			if got := bodies.Used(); got != 0 {
				t.Errorf("%d bytes are charged after the reply", got)
			}
		})
	}
	if n := srv.Calls(); n != 4 {
		t.Errorf("the server got %d calls, want 4: nothing is wrong with it", n)
	}
}

// TestGRPCBalancing checks that an Endpoint is picked per call, not per
// connection, and that the calls to one Endpoint share a connection.
func TestGRPCBalancing(t *testing.T) {
	srvs := grpcServers(t, answer("a"), answer("b"))
	f := newFixture(t)
	u := grpcUpstream(srvs[0].Addr(), srvs[1].Addr())
	u.Spec.LoadBalancing = &v1alpha1.LoadBalancing{Algorithm: ptr(v1alpha1.LoadBalancingRoundRobin)}
	up := f.upstream(f.compile(nil, Config{Upstream: u}), "orders")
	var got []string
	for range 6 {
		r, err := up.Leg(t.Context(), unaryCall(t, "m", nil), Target{})
		if err != nil {
			t.Fatalf("Leg: %v", err)
		}
		got = append(got, readAll(t, r))
	}
	if srvs[0].Calls() != 3 || srvs[1].Calls() != 3 || got[0] == got[1] {
		t.Errorf("calls = %d and %d, replies %v, want three each in turn", srvs[0].Calls(), srvs[1].Calls(), got)
	}
	for i, s := range srvs {
		if taken, _ := s.Connections(); taken != 1 {
			t.Errorf("server %d took %d connections for 3 calls, want 1", i, taken)
		}
	}
}

// TestGRPCDeadline checks that a grpc Upstream is told the time its attempt has,
// that of the Upstream or of the try when they are shorter than what the Route
// leaves, and that the attempt ends with it as error kind timeout.
func TestGRPCDeadline(t *testing.T) {
	for _, tc := range []struct {
		name string
		mod  func(*v1alpha1.UpstreamSpec)
		want time.Duration
	}{
		{"what the Route leaves", func(*v1alpha1.UpstreamSpec) {}, 15 * time.Second},
		{"the Upstream's timeout", func(s *v1alpha1.UpstreamSpec) { s.Timeout = dur(9 * time.Second) }, 9 * time.Second},
		{"a try", func(s *v1alpha1.UpstreamSpec) { s.Retries.PerTryTimeout = dur(4 * time.Second) }, 4 * time.Second},
	} {
		t.Run(tc.name, func(t *testing.T) {
			told := make(chan time.Duration, 1)
			srv := grpcServer(t, mockgrpc.Config{}, func(c *mockgrpc.Call) error {
				told <- c.Timeout
				<-c.Context().Done()
				return nil
			})
			f := newFixture(t)
			u := grpcUpstream(srv.Addr())
			u.Spec.Retries = &v1alpha1.Retries{Attempts: ptr[int32](0)}
			tc.mod(&u.Spec)
			up := f.upstream(f.compile(nil, Config{Upstream: u}), "orders")
			ch := goLeg(t.Context(), up, unaryCall(t, "m", nil))
			if got := <-told; got > tc.want || got < tc.want-3*time.Second {
				t.Errorf("the server was told %v, want about %v", got, tc.want)
			}
			f.clk.Advance(tc.want - time.Nanosecond)
			notReturned(t, ch, "before its deadline")
			f.clk.Advance(time.Nanosecond)
			wantLegError(t, await(t, ch).err, "RZ-UP-003", resilience.KindTimeout)
		})
	}
}

// TestGRPCHeadersEndTheStall checks that the response headers of a unary call
// show its Endpoint alive while the call goes on.
func TestGRPCHeadersEndTheStall(t *testing.T) {
	headers, release := make(chan struct{}), make(chan struct{})
	srv := grpcServer(t, mockgrpc.Config{}, func(c *mockgrpc.Call) error {
		<-headers
		if err := c.SendHeader(); err != nil {
			return err
		}
		<-release
		return c.Send([]byte("late"))
	})
	f := newFixture(t)
	up := f.upstream(f.compile(nil, Config{Upstream: grpcUpstream(srv.Addr())}), "orders")
	suspect := func() bool { return up.rt.tracker.Status(f.clk.Now())[0].Suspect }
	ch := goLeg(t.Context(), up, unaryCall(t, "m", nil))
	waitFor(t, "the call", func() bool { return srv.Calls() == 1 })
	f.clk.Advance(time.Second)
	if !suspect() {
		t.Error("the Endpoint is not suspect without response headers for stallTimeout")
	}
	close(headers)
	waitFor(t, "the response headers", func() bool { return !suspect() })
	f.clk.Advance(5 * time.Second)
	if suspect() {
		t.Error("the Endpoint is suspect after it sent response headers")
	}
	close(release)
	res := await(t, ch)
	if res.err != nil {
		t.Fatalf("Leg: %v", res.err)
	}
	if b := readAll(t, res.r); b != "late" {
		t.Errorf("reply = %q", b)
	}
}

// TestGRPCStreamWaitsForItsClient checks the clocks of a streamed call
// (docs/architecture/07-multi-protocol.md "The leg to a grpc Upstream"): neither
// perTryTimeout nor stallTimeout runs while the Upstream has nothing to answer,
// and both run from the first message on, or, for a method that takes a stream and
// gives one reply, from the end of the messages.
func TestGRPCStreamWaitsForItsClient(t *testing.T) {
	for _, tc := range []struct {
		name   string
		upload bool
		give   func(t *testing.T, c *client)
	}{
		{"from the first message", false, func(t *testing.T, c *client) { c.say(t) }},
		{"from the half-close without a message", false, func(t *testing.T, c *client) { c.done(t) }},
		{"from the end of an upload", true, func(t *testing.T, c *client) { c.done(t) }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			srv := grpcServer(t, mockgrpc.Config{}, func(c *mockgrpc.Call) error {
				<-c.Context().Done()
				return nil
			})
			f := newFixture(t)
			met := newMetrics()
			u := grpcUpstream(srv.Addr())
			u.Spec.Retries = &v1alpha1.Retries{PerTryTimeout: dur(2 * time.Second)}
			u.Spec.Timeout = dur(3 * time.Second)
			up := f.upstream(f.compile(nil, Config{Upstream: u, Metrics: met.m}), "orders")
			suspect := func() bool { return up.rt.tracker.Status(f.clk.Now())[0].Suspect }
			c := newClient()
			o := streamCall(c, nil)
			o.Messages.Upload = tc.upload
			ch := goLeg(t.Context(), up, o)
			c.opened(t)
			f.clk.Advance(10 * time.Minute)
			if tc.upload {
				c.say(t)
				f.clk.Advance(10 * time.Minute)
			}
			notReturned(t, ch, "while it waits for its client")
			if suspect() {
				t.Fatal("the Endpoint is suspect before it has something to answer")
			}
			tc.give(t, c)
			f.clk.Advance(time.Second)
			if !suspect() {
				t.Error("the Endpoint is not suspect stallTimeout after it got something to answer")
			}
			f.clk.Advance(time.Second - time.Nanosecond)
			notReturned(t, ch, "before perTryTimeout")
			f.clk.Advance(time.Nanosecond)
			wantLegError(t, await(t, ch).err, "RZ-UP-003", resilience.KindTimeout)
			if a := met.attempts.list(); !slices.Equal(a, []string{"timeout"}) {
				t.Errorf("attempts = %v, want [timeout]", a)
			}
		})
	}
}

// TestGRPCStreamHasTheUpstreamsTimeout checks that the time an Upstream has to
// answer a stream is its timeout, whatever the client took, and never more than
// the Route leaves.
func TestGRPCStreamHasTheUpstreamsTimeout(t *testing.T) {
	for _, tc := range []struct {
		name string
		wait time.Duration
		want time.Duration
	}{
		{"its own", 10 * time.Minute, 30 * time.Second},
		{"what the Route leaves", time.Hour - 5*time.Second, 5 * time.Second},
	} {
		t.Run(tc.name, func(t *testing.T) {
			srv := grpcServer(t, mockgrpc.Config{}, func(c *mockgrpc.Call) error {
				<-c.Context().Done()
				return nil
			})
			f := newFixture(t)
			u := grpcUpstream(srv.Addr())
			u.Spec.Timeout = dur(30 * time.Second)
			up := f.upstream(f.compile(nil, Config{Upstream: u}), "orders")
			c := newClient()
			ch := goLeg(t.Context(), up, streamCall(c, nil))
			c.opened(t)
			f.clk.Advance(tc.wait)
			c.say(t)
			f.clk.Advance(tc.want - time.Nanosecond)
			notReturned(t, ch, "before its deadline")
			f.clk.Advance(time.Nanosecond)
			wantLegError(t, await(t, ch).err, "RZ-UP-003", resilience.KindTimeout)
		})
	}
}

// TestGRPCStreamTellsTheRoutesTime checks that a streamed call tells its server
// how long the Route has, not the attempt, which ends with the response headers.
func TestGRPCStreamTellsTheRoutesTime(t *testing.T) {
	told := make(chan time.Duration, 1)
	srv := grpcServer(t, mockgrpc.Config{}, func(c *mockgrpc.Call) error {
		told <- c.Timeout
		return nil
	})
	f := newFixture(t)
	u := grpcUpstream(srv.Addr())
	u.Spec.Retries = &v1alpha1.Retries{PerTryTimeout: dur(2 * time.Second)}
	up := f.upstream(f.compile(nil, Config{Upstream: u}), "orders")
	r, err := up.Leg(t.Context(), streamCall(newClient(), nil), Target{})
	if err != nil {
		t.Fatalf("Leg: %v", err)
	}
	_ = r.Body.Close()
	if got := <-told; got > time.Hour || got < 59*time.Minute {
		t.Errorf("the server was told %v, want about an hour", got)
	}
}

// TestGRPCSilentClientIsNoFailure checks that a Route deadline that passes before
// the client of a streamed call gave the Upstream anything to answer fails the
// call, and counts against neither the Endpoint nor the breaker.
func TestGRPCSilentClientIsNoFailure(t *testing.T) {
	srv := grpcServer(t, mockgrpc.Config{}, mockgrpc.Echo)
	f := newFixture(t)
	met := newMetrics()
	u := grpcUpstream(srv.Addr())
	u.Spec.HealthCheck = &v1alpha1.HealthCheck{Passive: &v1alpha1.PassiveHealthCheck{ConsecutiveErrors: ptr[int32](1)}}
	up := f.upstream(f.compile(nil, Config{Upstream: u, Metrics: met.m}), "orders")
	c := newClient()
	ctx, cancel := context.WithCancelCause(t.Context())
	ch := goLeg(ctx, up, streamCall(c, nil))
	c.opened(t)
	f.clk.Advance(time.Hour)
	cancel(context.DeadlineExceeded) // as the Route deadline does
	wantLegError(t, await(t, ch).err, "RZ-UP-003", resilience.KindTimeout)
	if a := met.attempts.list(); len(a) != 0 || up.rt.tracker.Status(f.clk.Now())[0].Ejected {
		t.Errorf("attempts = %v, ejected = %v, want neither", a, up.rt.tracker.Status(f.clk.Now())[0].Ejected)
	}
	if s := up.rt.res.Breaker().Stats(); s.WindowLegs != 0 {
		t.Errorf("the breaker counted %d legs, want none", s.WindowLegs)
	}
}

// TestGRPCStreamRetry checks that a streamed call is sent to another Endpoint
// until its first message went out, and never after.
func TestGRPCStreamRetry(t *testing.T) {
	const wantsRetry = `response != null && "grpc-status" in response.headers && response.headers["grpc-status"] == "14"`
	for _, tc := range []struct {
		name     string
		says     bool
		status   int
		attempts []string
	}{
		{"before the first message", false, http.StatusOK, []string{"503", "200"}},
		{"after the first message", true, http.StatusServiceUnavailable, []string{"503"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			srvs := grpcServers(t, func(c *mockgrpc.Call) error {
				if tc.says {
					if _, err := c.Recv(); err != nil {
						return err
					}
				}
				return mockgrpc.Status(codeUnavailable, "warming up")
			}, mockgrpc.Echo)
			f := newFixture(t)
			met := newMetrics()
			up := f.upstream(f.compile(nil, Config{
				Upstream: grpcUpstream(srvs[0].Addr(), srvs[1].Addr()),
				Metrics:  met.m,
				RetryOn:  celtest.Program(t, celtest.At(expr.PlaceRetryOn), wantsRetry),
			}), "orders")
			c := newClient()
			ch := goLeg(t.Context(), up, streamCall(c, nil))
			c.opened(t)
			if tc.says {
				c.say(t)
			} else {
				c.opened(t)
				c.say(t)
				c.done(t)
			}
			res := await(t, ch)
			if res.err != nil {
				t.Fatalf("Leg: %v", res.err)
			}
			b := readAll(t, res.r)
			if res.r.Status != tc.status || !slices.Equal(met.attempts.list(), tc.attempts) {
				t.Errorf("Leg = %d after %v, want %d after %v", res.r.Status, met.attempts.list(), tc.status, tc.attempts)
			}
			if !tc.says && b != string(mockgrpc.Frame([]byte("one"))) {
				t.Errorf("the stream says %q", b)
			}
		})
	}
}

// TestGRPCStreamEndsWithItsServer checks the body of a streamed call: a message
// behind its prefix each, io.EOF when the server ended the call, even after the
// Route deadline would have cut a body of unknown length, and an error when it did
// not; the bulkhead slot stays taken until the end.
func TestGRPCStreamEndsWithItsServer(t *testing.T) {
	for _, tc := range []struct {
		name string
		end  func(c *mockgrpc.Call) error
		ok   bool
	}{
		{"with OK", func(*mockgrpc.Call) error { return nil }, true},
		{"with a status", func(*mockgrpc.Call) error { return mockgrpc.Status(codeUnavailable, "restarting") }, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			release := make(chan struct{})
			srv := grpcServer(t, mockgrpc.Config{}, func(c *mockgrpc.Call) error {
				if err := c.Send([]byte("hello")); err != nil {
					return err
				}
				<-release
				return tc.end(c)
			})
			f := newFixture(t)
			up := f.upstream(f.compile(nil, Config{Upstream: grpcUpstream(srv.Addr())}), "orders")
			r, err := up.Leg(t.Context(), streamCall(newClient(), nil), Target{})
			if err != nil {
				t.Fatalf("Leg: %v", err)
			}
			first := make([]byte, 10)
			if _, err := io.ReadFull(r.Body, first); err != nil || string(first) != string(mockgrpc.Frame([]byte("hello"))) {
				t.Fatalf("read %q, %v", first, err)
			}
			if n := up.rt.res.Bulkhead().InFlight(); n != 1 {
				t.Errorf("%d attempts in flight during the stream, want 1", n)
			}
			close(release)
			rest, err := io.ReadAll(r.Body)
			if (err == nil) != tc.ok || len(rest) != 0 {
				t.Errorf("the stream ended with %q, %v", rest, err)
			}
			_ = r.Body.Close()
			if n := up.rt.res.Bulkhead().InFlight(); n != 0 {
				t.Errorf("%d attempts in flight after the stream, want 0", n)
			}
		})
	}
}

// TestGRPCGoodbye checks what stays of a call that its owner has ended behind the last
// message, until the Upstream has read that and ended the call too, or its time for it is
// up: the bulkhead slot, the Endpoint's in-flight count, the connection count, and the
// connection itself although the Revision was replaced meanwhile. The attempt is over all
// the same: its duration is recorded and its span has ended
// (docs/architecture/07-multi-protocol.md "The leg to a grpc Upstream").
func TestGRPCGoodbye(t *testing.T) {
	for _, tc := range []struct {
		name string
		// headers has the Upstream send response headers before the end, and ends has it
		// read the message and end the call.
		headers, ends bool
	}{
		{"before the response headers, and the Upstream ends it", false, true},
		{"before the response headers, and its time is up", false, false},
		{"behind the response headers, and the Upstream ends it", true, true},
		{"behind the response headers, and its time is up", true, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			read, got := make(chan struct{}), make(chan string, 1)
			srv := grpcServer(t, mockgrpc.Config{}, func(c *mockgrpc.Call) error {
				if tc.headers {
					if err := c.Send([]byte("hello")); err != nil {
						return err
					}
				}
				if !tc.ends {
					<-c.Context().Done()
					got <- "nothing"
					return nil
				}
				<-read
				m, err := c.Recv()
				if err == nil {
					_, err = c.Recv()
				}
				got <- string(m)
				if !errors.Is(err, io.EOF) {
					t.Errorf("behind the last message came %v", err)
				}
				return nil
			})
			f := newFixture(t)
			met := newMetrics()
			compile := func(connect time.Duration) *Set {
				u := grpcUpstream(srv.Addr())
				u.Spec.ConnectTimeout = dur(connect)
				return f.compile(nil, Config{Upstream: u, Metrics: met.m})
			}
			set := compile(time.Second)
			up := f.upstream(set, "orders")
			st, _ := up.rt.lookup(srv.Addr())
			c := newClient()
			ctx, end := context.WithCancel(t.Context())
			defer end()
			ch := goLeg(ctx, up, streamCall(c, nil))
			c.opened(t)
			var res legResult
			if tc.headers {
				if res = await(t, ch); res.err != nil {
					t.Fatalf("Leg: %v", res.err)
				}
			}
			bye := c.last(t)
			end()
			if tc.headers {
				_ = res.r.Body.Close()
			} else if res = await(t, ch); res.err == nil {
				t.Fatal("the leg has a response")
			}

			held := func(want int64) {
				t.Helper()
				active, _ := met.connections()
				if slots, n := up.rt.res.Bulkhead().InFlight(), st.inflight.Load(); int64(slots) != want || n != want || active != want {
					t.Errorf("%d slots, %d calls in flight and %d connections in use, want %d of each", slots, n, active, want)
				}
			}
			held(1)
			if spans := f.tracer.list(); met.duration.n.Load() != 1 || len(spans) != 1 {
				t.Errorf("%d durations and %d spans of the attempt that ended, want one each", met.duration.n.Load(), len(spans))
			}
			compile(3 * time.Second)
			if err := set.Close(); err != nil {
				t.Fatal(err)
			}
			held(1)
			// A server runs no handler for a call that is reset before it gets to that.
			waitFor(t, "the Upstream to have the call", func() bool { return srv.Calls() == 1 })
			if _, open := srv.Connections(); open != 1 {
				t.Errorf("%d connections of the old Revision are open during the goodbye, want 1", open)
			}

			want := "nothing"
			if tc.ends {
				want = "last"
				close(read)
			} else {
				f.clk.Advance(transport.GoodbyeTimeout - 1)
				held(1)
				f.clk.Advance(1)
			}
			signaled(t, "the end of the goodbye", bye.Done())
			if m := <-got; m != want {
				t.Errorf("the Upstream got %q, want %q", m, want)
			}
			held(0)
			waitFor(t, "the connection of the old Revision to close", func() bool { _, open := srv.Connections(); return open == 0 })
			if n := met.duration.n.Load(); n != 1 {
				t.Errorf("the attempt has %d durations, want one", n)
			}
		})
	}
}

// TestGRPCEjection checks that the statuses of a grpc Upstream feed passive
// ejection as HTTP statuses do.
func TestGRPCEjection(t *testing.T) {
	srvs := grpcServers(t, refuse(codeUnavailable, "down"), answer("ok"))
	f := newFixture(t)
	met := newMetrics()
	u := grpcUpstream(srvs[0].Addr(), srvs[1].Addr())
	u.Spec.HealthCheck = &v1alpha1.HealthCheck{Passive: &v1alpha1.PassiveHealthCheck{ConsecutiveErrors: ptr[int32](3)}}
	u.Spec.LoadBalancing = &v1alpha1.LoadBalancing{Algorithm: ptr(v1alpha1.LoadBalancingRandom)}
	up := f.upstream(f.compile(nil, Config{Upstream: u, Metrics: met.m}), "orders")
	for i := range 5 {
		r, err := up.Leg(t.Context(), unaryCall(t, "m", nil), Target{})
		if err != nil {
			t.Fatalf("leg %d: %v", i+1, err)
		}
		readAll(t, r)
		want := srvs[min(i/3, 1)].Addr()
		if r.Endpoint != want {
			t.Errorf("leg %d went to %s, want %s", i+1, r.Endpoint, want)
		}
	}
	if n := met.eject[emit.EjectPassive].get(); n != 1 {
		t.Errorf("ejections = %d, want 1", n)
	}
}

// TestGRPCBreaker checks that the statuses of a grpc Upstream feed its breaker as
// HTTP statuses do.
func TestGRPCBreaker(t *testing.T) {
	srv := grpcServer(t, mockgrpc.Config{}, refuse(codeUnavailable, "down"))
	f := newFixture(t)
	up := f.upstream(f.compile(nil, Config{Upstream: grpcUpstream(srv.Addr())}), "orders")
	for i := range resilience.BreakerMinimumLegs {
		r, err := up.Leg(t.Context(), unaryCall(t, "m", nil), Target{})
		if err != nil {
			t.Fatalf("leg %d: %v", i+1, err)
		}
		readAll(t, r)
	}
	if _, err := up.Leg(t.Context(), unaryCall(t, "m", nil), Target{}); codeOf(err) != "RZ-UP-005" {
		t.Errorf("Leg after %d refusals = %v, want RZ-UP-005", resilience.BreakerMinimumLegs, err)
	}
}

// TestGRPCProbeOfABreaker checks that a streamed call can be the probe of a
// half-open breaker, and that one whose client is silent keeps the slot from
// nobody.
func TestGRPCProbeOfABreaker(t *testing.T) {
	var down atomic.Bool
	down.Store(true)
	srv := grpcServer(t, mockgrpc.Config{}, func(c *mockgrpc.Call) error {
		if down.Load() {
			return mockgrpc.Status(codeUnavailable, "down")
		}
		return mockgrpc.Echo(c)
	})
	f := newFixture(t)
	up := f.upstream(f.compile(nil, Config{Upstream: grpcUpstream(srv.Addr())}), "orders")
	call := func() *snapshot.Outbound {
		o := unaryCall(t, "m", nil)
		o.Deadline = f.clk.Now().Add(15 * time.Second)
		return o
	}
	for range resilience.BreakerMinimumLegs {
		r, err := up.Leg(t.Context(), call(), Target{})
		if err != nil {
			t.Fatalf("Leg: %v", err)
		}
		readAll(t, r)
	}
	down.Store(false)
	f.clk.Advance(resilience.DefaultOpenDuration * (100 + resilience.OpenJitterPercent) / 100)

	silent := newClient()
	o := streamCall(silent, nil)
	o.Deadline = f.clk.Now().Add(time.Hour)
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	ch := goLeg(ctx, up, o)
	silent.opened(t)
	if st := up.rt.res.Breaker().State(); st != resilience.StateHalfOpen {
		t.Fatalf("breaker = %v with a probe under way, want half-open", st)
	}
	for i := range resilience.HalfOpenSuccesses {
		c := newClient()
		o := streamCall(c, nil)
		o.Deadline = f.clk.Now().Add(time.Hour)
		probe := goLeg(t.Context(), up, o)
		c.opened(t)
		c.say(t)
		c.done(t)
		res := await(t, probe)
		if res.err != nil {
			t.Fatalf("probe %d beside the silent one: %v", i+1, res.err)
		}
		readAll(t, res.r)
	}
	if st := up.rt.res.Breaker().State(); st != resilience.StateClosed {
		t.Errorf("breaker = %v after %d answered streams, want closed", st, resilience.HalfOpenSuccesses)
	}
	cancel()
	if res := await(t, ch); res.err == nil {
		t.Error("the silent call got a response")
	}
}

// TestGRPCTLS checks TLS and mTLS to a grpc Upstream, for which the server must
// agree on HTTP/2.
func TestGRPCTLS(t *testing.T) {
	ca, clients := newCA(t), newCA(t)
	leaf, err := ca.Server("127.0.0.1", "orders.internal")
	if err != nil {
		t.Fatal(err)
	}
	serverTLS, err := leaf.ServerTLS(clients)
	if err != nil {
		t.Fatal(err)
	}
	cert, err := clients.Client("gateway")
	if err != nil {
		t.Fatal(err)
	}
	crt := secret.Ref{Provider: v1alpha1.SecretProviderFile, Name: "/etc/ruralz/client.crt"}
	key := secret.Ref{Provider: v1alpha1.SecretProviderFile, Name: "/etc/ruralz/client.key"}
	secrets := secretStore{caRef(): ca.CertPEM, crt: cert.ChainPEM, key: cert.KeyPEM}
	mutual := func(sni string) *v1alpha1.UpstreamTLS {
		return &v1alpha1.UpstreamTLS{SNI: sni, CACertificate: secretValue(caRef()), ClientCertificate: secretValue(crt), ClientKey: secretValue(key)}
	}
	without := serverTLS.Clone()
	without.NextProtos = nil
	silent := newTLSListener(t, without)
	srv := grpcServer(t, mockgrpc.Config{TLS: serverTLS}, answer("secure"))
	for _, tc := range []struct {
		name string
		addr string
		tls  *v1alpha1.UpstreamTLS
		ok   bool
	}{
		{"mutual", srv.Addr(), mutual("orders.internal"), true},
		{"another name", srv.Addr(), mutual("billing.internal"), false},
		{"untrusted", srv.Addr(), &v1alpha1.UpstreamTLS{ClientCertificate: secretValue(crt), ClientKey: secretValue(key)}, false},
		{"no HTTP/2", silent, mutual("orders.internal"), false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newFixture(t)
			met := newMetrics()
			u := grpcUpstream(tc.addr)
			u.Spec.TLS = tc.tls
			up := f.upstream(f.compile(secrets, Config{Upstream: u, Metrics: met.m}), "orders")
			r, err := up.Leg(t.Context(), unaryCall(t, "m", nil), Target{})
			if !tc.ok {
				wantLegError(t, err, "RZ-UP-002", resilience.KindTLS)
				met.waitConnections(t, 0, 0)
				return
			}
			if err != nil {
				t.Fatalf("Leg: %v", err)
			}
			if b := readAll(t, r); b != "secure" {
				t.Errorf("reply = %q", b)
			}
		})
	}
}

// newTLSListener returns the address of a TLS server that shakes hands under cfg
// and says no more.
func newTLSListener(t *testing.T, cfg *tls.Config) string {
	t.Helper()
	ln, err := tls.Listen("tcp", "127.0.0.1:0", cfg)
	if err != nil {
		t.Fatal(err)
	}
	var wg sync.WaitGroup
	wg.Go(func() {
		for {
			c, err := ln.Accept()
			if err != nil {
				return
			}
			wg.Go(func() {
				defer func() { _ = c.Close() }()
				_, _ = io.Copy(io.Discard, c)
			})
		}
	})
	t.Cleanup(func() {
		_ = ln.Close()
		wg.Wait()
	})
	return ln.Addr().String()
}

// TestGRPCHealthCheck checks active checks of a grpc Upstream: a
// grpc.health.v1 Check of healthCheck.active.service, for which only the answer
// SERVING is a success.
func TestGRPCHealthCheck(t *testing.T) {
	for _, tc := range []struct {
		name    string
		service string
		config  mockgrpc.Config
		set     map[string]mockgrpc.Health
		healthy bool
	}{
		{"the server serves", "", mockgrpc.Config{Health: true}, map[string]mockgrpc.Health{"": mockgrpc.HealthServing}, true},
		{"the service serves", "shop.Orders", mockgrpc.Config{Health: true}, map[string]mockgrpc.Health{"": mockgrpc.HealthNotServing, "shop.Orders": mockgrpc.HealthServing}, true},
		{"the service does not", "shop.Orders", mockgrpc.Config{Health: true}, map[string]mockgrpc.Health{"shop.Orders": mockgrpc.HealthNotServing}, false},
		{"unknown", "shop.Orders", mockgrpc.Config{Health: true}, map[string]mockgrpc.Health{"shop.Orders": mockgrpc.HealthUnknown}, false},
		{"service unknown", "shop.Orders", mockgrpc.Config{Health: true}, map[string]mockgrpc.Health{"shop.Orders": mockgrpc.HealthServiceUnknown}, false},
		{"a service that the server does not know", "shop.Billing", mockgrpc.Config{Health: true}, nil, false},
		{"a server without the health service", "", mockgrpc.Config{}, nil, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			srv := grpcServer(t, tc.config, answer("ok"))
			for s, h := range tc.set {
				srv.SetHealth(s, h)
			}
			f := newFixture(t)
			met := newMetrics()
			u := grpcUpstream(srv.Addr())
			u.Spec.HealthCheck = &v1alpha1.HealthCheck{Active: &v1alpha1.ActiveHealthCheck{Service: tc.service}}
			up := f.upstream(f.compile(nil, Config{Upstream: u, Metrics: met.m}), "orders")
			act := up.rt.tracker.Active()
			if act == nil || act.Service != tc.service {
				t.Fatalf("active checks = %+v, want those of %q", act, tc.service)
			}
			p := healthProbe("orders", srv.Addr())
			p.Service = act.Service
			code, err := up.rt.probe(t.Context(), p)
			if tc.healthy && (code != http.StatusOK || err != nil) || !tc.healthy && err == nil {
				t.Errorf("probe = %d, %v, want healthy = %v", code, err, tc.healthy)
			}
			met.waitConnections(t, 0, 1)
			if n := srv.Calls(); tc.config.Health && n != 0 {
				t.Errorf("the check reached another service %d times", n)
			}
		})
	}
}

// TestGRPCActiveEjection checks that a grpc Endpoint leaves with
// unhealthyThreshold failed checks and comes back with healthyThreshold good ones.
func TestGRPCActiveEjection(t *testing.T) {
	srv := grpcServer(t, mockgrpc.Config{Health: true}, answer("ok"))
	srv.SetHealth("shop.Orders", mockgrpc.HealthNotServing)
	f := newFixture(t)
	met := newMetrics()
	u := grpcUpstream(srv.Addr())
	u.Spec.HealthCheck = &v1alpha1.HealthCheck{Active: &v1alpha1.ActiveHealthCheck{
		Service: "shop.Orders", UnhealthyThreshold: ptr[int32](1), HealthyThreshold: ptr[int32](1),
	}}
	up := f.upstream(f.compile(nil, Config{Upstream: u, Metrics: met.m}), "orders")
	runManager(t, f.m)
	healthy := func() bool { return up.rt.tracker.Status(f.clk.Now())[0].Healthy }
	waitFor(t, "the failed check", func() bool { return met.eject[emit.EjectActive].get() == 1 && !healthy() })
	srv.SetHealth("shop.Orders", mockgrpc.HealthServing)
	f.clk.Advance(up.rt.tracker.Active().Interval * (100 + health.ProbeJitterPercent) / 100)
	waitFor(t, "the good check", healthy)
}

// TestGRPCPools checks the life of the connections of a grpc Upstream: a Hot
// Reload that keeps the pool settings keeps them, one that changes connectTimeout
// does not, and pingTimeout, which such an Upstream has no use for, changes
// nothing; those of an old Revision close with its last call.
func TestGRPCPools(t *testing.T) {
	release := make(chan struct{})
	stop := sync.OnceFunc(func() { close(release) })
	defer stop()
	srv := grpcServer(t, mockgrpc.Config{}, mockgrpc.Unary(func(_ *mockgrpc.Call, m []byte) ([]byte, error) {
		if string(m) == "hold" {
			<-release
		}
		return m, nil
	}))
	f := newFixture(t)
	met := newMetrics()
	compile := func(mod func(*v1alpha1.UpstreamSpec)) *Set {
		u := grpcUpstream(srv.Addr())
		mod(&u.Spec)
		return f.compile(nil, Config{Upstream: u, Metrics: met.m})
	}
	echo := func(s *Set, m string) {
		t.Helper()
		r, err := f.upstream(s, "orders").Leg(t.Context(), unaryCall(t, m, nil), Target{})
		if err != nil {
			t.Fatalf("Leg: %v", err)
		}
		if got := readAll(t, r); got != m {
			t.Errorf("reply = %q, want %q", got, m)
		}
	}
	a := compile(func(*v1alpha1.UpstreamSpec) {})
	echo(a, "one")
	held := goLeg(t.Context(), f.upstream(a, "orders"), unaryCall(t, "hold", nil))
	waitFor(t, "the held call", func() bool { return srv.Calls() == 2 })

	b := compile(func(s *v1alpha1.UpstreamSpec) {
		s.HealthCheck = &v1alpha1.HealthCheck{PingTimeout: dur(9 * time.Second)}
	})
	if poolOf(t, f, b, srv.Addr()) != poolOf(t, f, a, srv.Addr()) {
		t.Error("another pingTimeout made another pool")
	}
	echo(b, "two")
	if taken, _ := srv.Connections(); taken != 1 {
		t.Errorf("%d connections after a reload that kept the pool, want 1", taken)
	}

	c := compile(func(s *v1alpha1.UpstreamSpec) { s.ConnectTimeout = dur(3 * time.Second) })
	echo(c, "three")
	if taken, open := srv.Connections(); taken != 2 || open != 2 {
		t.Errorf("%d connections taken and %d open after another connectTimeout, want 2 and 2", taken, open)
	}
	for _, s := range []*Set{a, b} {
		if err := s.Close(); err != nil {
			t.Fatal(err)
		}
	}
	notReturned(t, held, "when its Revision was replaced")
	stop()
	if res := await(t, held); res.err != nil {
		t.Errorf("the call of the old Revision ended with %v", res.err)
	} else if got := readAll(t, res.r); got != "hold" {
		t.Errorf("the call of the old Revision got %q", got)
	}
	waitFor(t, "the old connection to close", func() bool { _, open := srv.Connections(); return open == 1 })
	met.waitConnections(t, 0, 1)
}

// TestGRPCEgressGuard checks that the connections of a grpc Upstream pass the
// egress guard.
func TestGRPCEgressGuard(t *testing.T) {
	srv := grpcServer(t, mockgrpc.Config{}, answer("ok"))
	for _, tc := range []struct{ allow, code string }{{"", "RZ-UP-001"}, {"127.0.0.0/8", ""}} {
		t.Run("allow="+tc.allow, func(t *testing.T) {
			g, err := egress.ParseAllow(tc.allow)
			if err != nil {
				t.Fatal(err)
			}
			f := newFixture(t)
			f.m = NewManager(Options{Clock: f.clk, Rand: lowSource{}, Guard: g})
			u := grpcUpstream(srv.Addr())
			u.Spec.Retries = &v1alpha1.Retries{Attempts: ptr[int32](0)}
			up := f.upstream(f.compile(nil, Config{Upstream: u}), "orders")
			r, err := up.Leg(t.Context(), unaryCall(t, "m", nil), Target{})
			if tc.code != "" {
				wantLegError(t, err, tc.code, resilience.KindConnect)
				if taken, _ := srv.Connections(); taken != 0 || !errors.Is(err, egress.ErrDenied) {
					t.Errorf("Leg = %v after %d connections, want ErrDenied and none", err, taken)
				}
				return
			}
			if err != nil {
				t.Fatalf("Leg: %v", err)
			}
			readAll(t, r)
		})
	}
}

// TestGRPCLegPhases checks that the leg Phases run on a call as on a request, a
// signing Policy last, and that what they change goes out.
func TestGRPCLegPhases(t *testing.T) {
	var got map[string][]string
	srv := grpcServer(t, mockgrpc.Config{}, mockgrpc.Unary(func(c *mockgrpc.Call, m []byte) ([]byte, error) {
		got = c.Metadata
		return m, nil
	}))
	f := newFixture(t)
	up := f.upstream(f.compile(nil, Config{Upstream: grpcUpstream(srv.Addr())}), "orders")
	h := &hooks{
		onRequest: func(leg *filter.Leg) *filter.Response {
			leg.Request.Header.Set("X-Tenant", "acme")
			return nil
		},
		onSign: func(leg *filter.Leg) *filter.Response {
			leg.Request.Header.Set("X-Signature", "over "+leg.Request.Header.Get("X-Tenant"))
			return nil
		},
		onHeaders: func(leg *filter.Leg) (bool, *filter.Response) {
			leg.Response.Header.Set("X-Seen", leg.Response.Trailer.Get("Grpc-Status"))
			return false, nil
		},
	}
	r, err := up.Leg(t.Context(), unaryCall(t, "m", h), Target{})
	if err != nil {
		t.Fatalf("Leg: %v", err)
	}
	readAll(t, r)
	if !slices.Equal(got["x-tenant"], []string{"acme"}) || !slices.Equal(got["x-signature"], []string{"over acme"}) || r.Header.Get("X-Seen") != "0" {
		t.Errorf("metadata x-tenant %q, x-signature %q, header %v", got["x-tenant"], got["x-signature"], r.Header)
	}
	want := []string{`begin orders ""`, "request 1 " + srv.Addr(), "sign 1 " + srv.Addr(), "headers 1 200", "body 200", "end"}
	if ev := h.list(); !slices.Equal(ev, want) {
		t.Errorf("leg Phases = %q, want %q", ev, want)
	}
}

// TestGRPCSpans checks what the span of an attempt says of a call: the method, as
// the Policies of the leg left it, and the status that its Upstream ended it with,
// behind the messages of a stream too, whoever ends the span. An attempt that got
// no status has none, and one that a Policy answers called no method.
func TestGRPCSpans(t *testing.T) {
	const (
		aborted  = 10
		notFound = 5
	)
	called := func(status string) [3]string { return [3]string{"grpc", "shop.Orders/Get", status} }
	stream := func(code uint32) mockgrpc.Handler {
		return func(c *mockgrpc.Call) error {
			if err := c.Send([]byte("one")); err != nil || code == 0 {
				return err
			}
			return mockgrpc.Status(code, "gone")
		}
	}
	for _, tc := range []struct {
		name     string
		server   mockgrpc.Handler
		streamed bool
		refused  bool
		hooks    *hooks
		status   int
		errType  string
		rpc      [3]string
	}{
		{name: "a reply", server: answer("ok"), status: http.StatusOK, rpc: called("OK")},
		{name: "a refusal", server: refuse(notFound, "none"), status: http.StatusNotFound, rpc: called("NOT_FOUND")},
		{name: "a stream", server: stream(0), streamed: true, status: http.StatusOK, rpc: called("OK")},
		{name: "a stream that ends with an error", server: stream(aborted), streamed: true, status: http.StatusOK, rpc: called("ABORTED")},
		{
			name: "a stream with a Policy on its messages", server: stream(aborted), streamed: true, hooks: &hooks{keep: true},
			status: http.StatusOK, rpc: called("ABORTED"),
		},
		{
			name: "a stream without a message", server: refuse(notFound, "none"), streamed: true, status: http.StatusNotFound,
			rpc: called("NOT_FOUND"),
		},
		{name: "a server that is down", server: answer("ok"), refused: true, errType: "connect", rpc: called("")},
		{
			name: "a Policy that changes the method", server: answer("ok"), hooks: &hooks{onRequest: func(leg *filter.Leg) *filter.Response {
				leg.Request.URL.Path = "/shop.Orders/Find"
				return nil
			}},
			status: http.StatusOK, rpc: [3]string{"grpc", "shop.Orders/Find", "OK"},
		},
		{
			name: "a Policy that answers", server: answer("ok"), hooks: &hooks{onRequest: func(*filter.Leg) *filter.Response {
				return &filter.Response{Status: http.StatusForbidden}
			}},
			status: http.StatusForbidden,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			srv := grpcServer(t, mockgrpc.Config{}, tc.server)
			var f *fixture
			if tc.refused {
				f = newFixture(t, srv.Addr())
			} else {
				f = newFixture(t)
			}
			up := f.upstream(f.compile(nil, Config{Upstream: grpcUpstream(srv.Addr())}), "orders")
			var h snapshot.LegHooks
			if tc.hooks != nil {
				h = tc.hooks
			}
			o := unaryCall(t, "m", h)
			if tc.streamed {
				o = streamCall(newClient(), h)
			}
			r, err := up.Leg(t.Context(), o, Target{})
			if (err != nil) != tc.refused {
				t.Fatalf("Leg: %v", err)
			}
			if err == nil && r.Generated == nil {
				if _, err := io.Copy(io.Discard, r.Body); err != nil {
					t.Errorf("read the reply: %v", err)
				}
				_ = r.Body.Close()
			}
			spans := f.tracer.list()
			if len(spans) == 0 {
				t.Fatal("the attempt has no span")
			}
			for _, s := range spans {
				if s.status != tc.status || s.errType != tc.errType || s.rpc != tc.rpc {
					t.Errorf("the span has status %d, error %q and the call %q, want %d, %q and %q", s.status, s.errType, s.rpc, tc.status, tc.errType, tc.rpc)
				}
			}
		})
	}
}
