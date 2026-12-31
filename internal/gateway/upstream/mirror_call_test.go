// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package upstream

import (
	"bytes"
	"compress/gzip"
	"context"
	"errors"
	"io"
	"net/http"
	"net/url"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/ravindu-rev/ruralz/internal/filter"
	"github.com/ravindu-rev/ruralz/internal/gateway/body"
	"github.com/ravindu-rev/ruralz/internal/gateway/snapshot"
	"github.com/ravindu-rev/ruralz/internal/gateway/upstream/discovery/discoverytest"
	"github.com/ravindu-rev/ruralz/internal/gateway/upstream/mirror"
	"github.com/ravindu-rev/ruralz/internal/gateway/upstream/resilience"
	"github.com/ravindu-rev/ruralz/internal/telemetry/emit"
	"github.com/ravindu-rev/ruralz/internal/testkit/mockgrpc"
	"github.com/ravindu-rev/ruralz/pkg/config/v1alpha1"
)

// shadowUpstream returns the grpc Upstream shadow, that of a mirror, which would
// retry.
func shadowUpstream(addrs ...string) *v1alpha1.Upstream {
	u := grpcUpstream(addrs...)
	u.Metadata.Name = "shadow"
	u.Spec.Retries = &v1alpha1.Retries{Attempts: ptr[int32](2)}
	return u
}

// callCopy returns a copy of a call of procedure with the message "id=42" as the Runner
// builds it.
func callCopy() *snapshot.MirrorCopy {
	const m = "id=42"
	r := mirrorRequest(http.MethodPost, "")
	r.URL = &url.URL{Path: procedure}
	r.Header.Set("Content-Type", "application/grpc+proto")
	r.Body, r.ContentLength = body.NewMessage([]byte(m)), int64(len(m))
	return &snapshot.MirrorCopy{Request: r, Deadline: epoch().Add(15 * time.Second)}
}

// visit is a call as a mirror Upstream got it.
type visit struct {
	procedure, authority, message string
	metadata                      map[string][]string
	timeout                       time.Duration
}

// visited returns c with its message m.
func visited(c *mockgrpc.Call, m []byte) visit {
	return visit{c.Procedure, c.Authority, string(m), c.Metadata, c.Timeout}
}

// TestSetMirrorSendsCall checks the one attempt of a mirror leg to a grpc
// Upstream: the copy is a call of the same procedure with the same message and
// metadata, at the authority of the Upstream of the mirror and with its own time.
// It counts there as an attempt, starts no span and is never retried.
func TestSetMirrorSendsCall(t *testing.T) {
	got := make(chan visit, 1)
	srv := grpcServer(t, mockgrpc.Config{}, mockgrpc.Unary(func(c *mockgrpc.Call, m []byte) ([]byte, error) {
		got <- visited(c, m)
		return []byte("order 42"), nil
	}))
	f := newFixture(t)
	met := newMetrics()
	u := shadowUpstream(srv.Addr())
	u.Spec.Timeout = dur(9 * time.Second)
	s := f.compile(nil, Config{Upstream: u, Metrics: met.m})
	if err := s.Mirror(t.Context(), "shadow", callCopy()); err != nil {
		t.Fatalf("Mirror: %v", err)
	}
	v := <-got
	if v.procedure != procedure || v.message != "id=42" || v.authority != srv.Addr() {
		t.Errorf("the server got %q for %s at %s, want id=42 for %s at its own address", v.message, v.procedure, v.authority, procedure)
	}
	if !slices.Equal(v.metadata["x-signed"], []string{"1"}) || !slices.Equal(v.metadata["traceparent"], []string{injected}) {
		t.Errorf("metadata = %v, want that of the copy", v.metadata)
	}
	if v.timeout > 9*time.Second || v.timeout < 6*time.Second {
		t.Errorf("grpc-timeout = %v, want about the 9 s of the Upstream", v.timeout)
	}
	if a := met.attempts.list(); !slices.Equal(a, []string{"200"}) || srv.Calls() != 1 {
		t.Errorf("attempts = %v after %d calls, want [200] and 1", a, srv.Calls())
	}
	if spans := f.tracer.list(); len(spans) != 0 || met.retries.get() != 0 {
		t.Errorf("spans %v, retries %d; want none", spans, met.retries.get())
	}
	if n := f.upstream(s, "shadow").rt.res.Bulkhead().InFlight(); n != 0 {
		t.Errorf("bulkhead slots held = %d, want 0", n)
	}
	met.waitConnections(t, 0, 1)
}

// TestSetMirrorCallResults checks what counts as a call that reached the Upstream of
// a mirror: any status of the server, and any reply, however long. A call without an
// answer is an error. Either way it is one attempt, which failureWhen judges.
func TestSetMirrorCallResults(t *testing.T) {
	const refused = "127.0.0.1:1"
	for _, tc := range []struct {
		name string
		// h answers the call; nil for an Upstream where nobody listens.
		h        mockgrpc.Handler
		sent     bool
		attempt  string
		failures int
	}{
		{"a reply", answer("order 42"), true, "200", 0},
		{"a status that is a failure", refuse(codeUnavailable, "warming up"), true, "503", 1},
		{"a status that is none", refuse(codeInvalidArgument, "no such id"), true, "400", 0},
		{"a reply that is longer than what is read", answer(strings.Repeat("r", resilience.RetryDrainBytes+1)), true, "200", 0},
		{"OK without a reply", func(*mockgrpc.Call) error { return nil }, false, "reset", 1},
		{"no connection", nil, false, "connect", 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			addr, calls := refused, func() int { return 1 }
			if tc.h != nil {
				srv := grpcServer(t, mockgrpc.Config{}, tc.h)
				addr, calls = srv.Addr(), srv.Calls
			}
			f := newFixture(t, refused)
			met := newMetrics()
			s := f.compile(nil, Config{Upstream: shadowUpstream(addr), Metrics: met.m})
			if err := s.Mirror(t.Context(), "shadow", callCopy()); (err == nil) != tc.sent {
				t.Errorf("Mirror = %v, want it sent: %v", err, tc.sent)
			}
			if a := met.attempts.list(); !slices.Equal(a, []string{tc.attempt}) || calls() != 1 {
				t.Errorf("attempts = %v after %d calls, want [%s] and 1", a, calls(), tc.attempt)
			}
			up := f.upstream(s, "shadow")
			if st := up.rt.tracker.Status(f.clk.Now()); st[0].ConsecutiveErrors != tc.failures {
				t.Errorf("failures of the Endpoint = %d, want %d", st[0].ConsecutiveErrors, tc.failures)
			}
			if n := up.rt.res.Bulkhead().InFlight(); n != 0 {
				t.Errorf("bulkhead slots held = %d, want 0", n)
			}
		})
	}
}

// highest is a gauge that remembers the most it held.
type highest struct {
	gauge
	mu  sync.Mutex
	top int64
}

// Add changes the sum and the most that it was together, so that neither misses
// what another goroutine adds at the same time.
func (h *highest) Add(s emit.Stripe, d int64) {
	h.mu.Lock()
	defer h.mu.Unlock()
	h.gauge.Add(s, d)
	h.top = max(h.top, h.get())
}

// most returns the most that h held.
func (h *highest) most() int64 {
	h.mu.Lock()
	defer h.mu.Unlock()
	return h.top
}

// TestSetMirrorCallMemory checks that the reply to a mirror, which nobody gets, takes
// its memory from the Node's buffer budget and gives it back, and that the call went
// out all the same when the budget has too little for it.
func TestSetMirrorCallMemory(t *testing.T) {
	var zipped bytes.Buffer
	z := gzip.NewWriter(&zipped)
	if _, err := z.Write(make([]byte, 40<<10)); err != nil {
		t.Fatal(err)
	}
	if err := z.Close(); err != nil {
		t.Fatal(err)
	}
	reply := mockgrpc.Frame(zipped.Bytes())
	reply[0] = 1
	srv, err := mockgrpc.StartRaw(context.WithoutCancel(t.Context()), nil, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.Copy(io.Discard, r.Body)
		w.Header().Set("Content-Type", "application/grpc")
		w.Header().Set("Grpc-Encoding", "gzip")
		_, _ = w.Write(reply)
		w.Header().Set(http.TrailerPrefix+"Grpc-Status", "0")
	}))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(srv.Close)
	for _, tc := range []struct {
		name string
		// room is what the budget has for the reply, in increments, all of which it takes.
		room int64
	}{
		// 48 KiB to decompress it, and three pieces of 16 KiB for what comes out.
		{"with room", 3},
		{"with too little room", 2},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newFixture(t)
			held := &highest{}
			bodies := body.NewBudget(100*body.Increment, held)
			bodies.SetExternal(bodies.Total() - bodies.StreamShare() - tc.room*body.Increment)
			f.m = NewManager(Options{Clock: f.clk, Resolver: discoverytest.NoNames{}, Rand: lowSource{}, Dial: f.dial.dial, Status: f.status, Tracer: f.tracer, Bodies: bodies})
			met := newMetrics()
			s := f.compile(nil, Config{Upstream: shadowUpstream(srv.Addr()), Metrics: met.m})
			if err := s.Mirror(t.Context(), "shadow", callCopy()); err != nil {
				t.Errorf("Mirror: %v", err)
			}
			if a := met.attempts.list(); !slices.Equal(a, []string{"200"}) {
				t.Errorf("attempts = %v, want [200]", a)
			}
			if top := held.most(); top != tc.room*body.Increment || bodies.Used() != 0 {
				t.Errorf("the reply took %d bytes and left %d, want %d increments and none", top, bodies.Used(), tc.room)
			}
		})
	}
}

// TestSetMirrorCallTime checks the time of a mirrored call: its Endpoint is suspect
// until the response headers came, and perTryTimeout runs to the end of the call. A
// call that the Node ends counts as no attempt.
func TestSetMirrorCallTime(t *testing.T) {
	ended := errors.New("the snapshot retired")
	for _, tc := range []struct {
		name     string
		end      func(f *fixture, cancel context.CancelCauseFunc)
		err      error
		attempts []string
	}{
		{"perTryTimeout", func(f *fixture, _ context.CancelCauseFunc) { f.clk.Advance(time.Second) }, resilience.ErrAttemptTimeout, []string{"timeout"}},
		{"ended by the Node", func(_ *fixture, cancel context.CancelCauseFunc) { cancel(ended) }, ended, nil},
	} {
		t.Run(tc.name, func(t *testing.T) {
			headers := make(chan struct{})
			srv := grpcServer(t, mockgrpc.Config{}, func(c *mockgrpc.Call) error {
				<-headers
				if err := c.SendHeader(); err != nil {
					return err
				}
				<-c.Context().Done()
				return nil
			})
			f := newFixture(t)
			met := newMetrics()
			u := shadowUpstream(srv.Addr())
			u.Spec.Retries.PerTryTimeout = dur(2 * time.Second)
			s := f.compile(nil, Config{Upstream: u, Metrics: met.m})
			up := f.upstream(s, "shadow")
			suspect := func() bool { return up.rt.tracker.Status(f.clk.Now())[0].Suspect }
			ctx, cancel := context.WithCancelCause(t.Context())
			defer cancel(nil)
			done := make(chan error, 1)
			go func() { done <- s.Mirror(ctx, "shadow", callCopy()) }()
			waitFor(t, "the call", func() bool { return srv.Calls() == 1 })
			f.clk.Advance(time.Second)
			if !suspect() {
				t.Error("the Endpoint is not suspect without response headers for stallTimeout")
			}
			close(headers)
			waitFor(t, "the response headers", func() bool { return !suspect() })
			select {
			case err := <-done:
				t.Fatalf("Mirror returned with the response headers: %v", err)
			case <-time.After(20 * time.Millisecond):
			}
			tc.end(f, cancel)
			select {
			case err := <-done:
				if !errors.Is(err, tc.err) {
					t.Errorf("Mirror = %v, want %v", err, tc.err)
				}
			case <-time.After(10 * time.Second):
				t.Fatal("Mirror did not return")
			}
			if a := met.attempts.list(); !slices.Equal(a, tc.attempts) {
				t.Errorf("attempts = %v, want %v", a, tc.attempts)
			}
			if st := up.rt.tracker.Status(f.clk.Now()); st[0].ConsecutiveErrors != len(tc.attempts) {
				t.Errorf("failures of the Endpoint = %d, want %d", st[0].ConsecutiveErrors, len(tc.attempts))
			}
		})
	}
}

// TestMirrorOfCallNeverDelaysPrimary drives the Upstream layer with the mirror Runner:
// the Upstream of the mirror gets the message that the first attempt sends, whether it
// is the client's, that of a Policy of the leg or one that a request was transcoded to,
// and the reply of the primary comes back without waiting for the mirror.
func TestMirrorOfCallNeverDelaysPrimary(t *testing.T) {
	for _, tc := range []struct {
		name string
		// ask makes the client's call o another one, and write is what the leg's Policy
		// makes of the message.
		ask   func(t *testing.T, o *snapshot.Outbound)
		write string
		want  string
	}{
		{name: "the message of the client", want: "id=42"},
		{name: "an empty message", ask: func(t *testing.T, o *snapshot.Outbound) { o.Body = messageBody(t, "") }},
		{name: "the message of a Policy", write: "id=43", want: "id=43"},
		{name: "the message made of a request", want: "id=44", ask: func(_ *testing.T, o *snapshot.Outbound) {
			o.X = exchange(http.MethodGet, "/v1/orders/44")
			o.Transcoded = &transcoding{sent: &snapshot.Sent{
				Method: http.MethodPost, Path: procedure, Header: http.Header{"Content-Type": {"application/json"}},
				Body: body.NewMade([]byte("id=44"), true), Unary: true,
			}}
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			release, got := make(chan struct{}), make(chan visit, 1)
			shadow := grpcServer(t, mockgrpc.Config{}, mockgrpc.Unary(func(c *mockgrpc.Call, m []byte) ([]byte, error) {
				got <- visited(c, m)
				select {
				case <-release:
				case <-c.Context().Done():
				}
				return []byte("nobody reads it"), nil
			}))
			orders := grpcServer(t, mockgrpc.Config{}, mockgrpc.Unary(func(_ *mockgrpc.Call, m []byte) ([]byte, error) { return m, nil }))
			f := newFixture(t)
			s := f.compile(nil, Config{Upstream: grpcUpstream(orders.Addr())}, Config{Upstream: shadowUpstream(shadow.Addr())})
			runner := startRunner(t, f)
			m, counts := newRouteMirror("shadow")
			snap := &snapshot.Snapshot{MirrorLegs: s}
			o := unaryCall(t, "id=42", &hooks{onRequest: func(leg *filter.Leg) *filter.Response {
				r := leg.Request
				r.Header.Set("X-Signed", "1")
				if tc.write != "" {
					b := []byte(tc.write)
					r.Body, r.ContentLength = body.NewMessage(b), int64(len(b))
					r.GetBody = func() (io.ReadCloser, error) { return body.Framed(b), nil }
				}
				return nil
			}})
			if tc.ask != nil {
				tc.ask(t, o)
			}
			o.Mirror = &offers{next: func(r *http.Request) {
				runner.Offer(&mirror.Offer{Snapshot: snap, Mirrors: []*snapshot.Mirror{m}, Request: r, Vars: o.X.Vars(), Deadline: o.Deadline})
			}}
			r, err := f.upstream(s, "orders").Leg(t.Context(), o, Target{})
			if err != nil {
				t.Fatalf("Leg: %v", err)
			}
			if b := strings.Trim(readAll(t, r), "{}"); b != tc.want {
				t.Errorf("the primary got the message %q, want %q", b, tc.want)
			}
			v := <-got
			if n := counts[emit.MirrorSent].get() + counts[emit.MirrorFailed].get(); n != 0 {
				t.Fatalf("the mirror ended before its Upstream answered: %d", n)
			}
			if v.message != tc.want || v.procedure != procedure || v.authority != shadow.Addr() {
				t.Errorf("the mirror got %q for %s at %s, want %q for %s at its own address", v.message, v.procedure, v.authority, tc.want, procedure)
			}
			if !slices.Equal(v.metadata["x-signed"], []string{"1"}) || !slices.Equal(v.metadata["traceparent"], []string{injected}) {
				t.Errorf("metadata of the mirror = %v, want what the Policy and the trace of the attempt set", v.metadata)
			}
			close(release)
			waitFor(t, "the mirror's end", func() bool { return m.InFlight.Load() == 0 })
			if counts[emit.MirrorSent].get() != 1 {
				t.Errorf("mirror counts = sent %d dropped %d failed %d, want 1 sent", counts[0].get(), counts[1].get(), counts[2].get())
			}
		})
	}
}
