// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package upstream

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/ravindu-rev/ruralz/internal/errcode"
	"github.com/ravindu-rev/ruralz/internal/expr"
	"github.com/ravindu-rev/ruralz/internal/filter"
	"github.com/ravindu-rev/ruralz/internal/gateway/snapshot"
	"github.com/ravindu-rev/ruralz/internal/gateway/upstream/resilience"
	"github.com/ravindu-rev/ruralz/internal/telemetry/emit"
	"github.com/ravindu-rev/ruralz/pkg/config/v1alpha1"
)

// caller is a scripted Caller. It records its calls among those of its hooks,
// asks the Upstream for "/provider" with a credential, and takes a response
// with status 200 for an answer.
type caller struct {
	h   *hooks
	run snapshot.LegRun
	// send, receive and retry script the methods; nil sends r with a
	// credential, returns the response as it is, and lets a failed attempt be
	// followed by another.
	send    func(r *http.Request) error
	receive func(ctx context.Context, resp *http.Response) (*http.Response, error)
	retry   func(asked bool) bool
	// failed is the last error of Fail.
	failed error
	// status is that of the response at hand, 0 without one.
	status int
	body   io.Closer
	spans  []emit.Span
	// ended has what each span was handed over with, and hold leaves them open.
	ended []string
	hold  bool
}

func (c *caller) Hooks(ctx context.Context) snapshot.LegRun {
	if c.run == nil {
		c.run = c.h.BeginLeg(ctx, "llm", "")
	}
	return c.run
}

func (c *caller) Request(ctx context.Context, a CallAttempt) *http.Request {
	c.status = 0
	c.h.record("make %d", a.Number)
	c.spans = append(c.spans, a.Span)
	r, err := http.NewRequestWithContext(ctx, http.MethodPost, "https://client.example/seen", strings.NewReader("seen"))
	if err != nil {
		panic(err)
	}
	return r
}

func (c *caller) Send(ctx context.Context, r *http.Request) (*http.Request, error) {
	seen, _ := io.ReadAll(r.Body)
	c.h.record("send %s %s", r.URL.Path, seen)
	if c.send != nil {
		if err := c.send(r); err != nil {
			return nil, err
		}
	}
	out, err := http.NewRequestWithContext(ctx, http.MethodPost, "http://provider.example/provider", strings.NewReader("sent"))
	if err != nil {
		return nil, err
	}
	out.Header.Set("X-Policy", r.Header.Get("X-Policy"))
	out.Header.Set("Authorization", "Bearer secret")
	return out, nil
}

func (c *caller) Receive(ctx context.Context, resp *http.Response) (*http.Response, error) {
	c.h.record("receive %d", resp.StatusCode)
	if c.receive != nil {
		var err error
		if resp, err = c.receive(ctx, resp); err != nil {
			return nil, err
		}
	}
	c.status, c.body = resp.StatusCode, resp.Body
	return resp, nil
}

func (c *caller) Fail(kind resilience.Kind, err error) {
	c.h.record("fail %s", kind)
	c.failed = err
}

func (c *caller) Retry(asked bool) bool {
	c.h.record("retry? %d asked %v", c.status, asked)
	if c.retry != nil {
		return c.retry(asked)
	}
	return asked || c.status != http.StatusOK
}

func (c *caller) Done(again bool) bool {
	c.h.record("done again %v", again)
	if c.status == http.StatusOK && !again {
		return true
	}
	if c.status != 0 {
		_ = c.body.Close()
	}
	return false
}

func (c *caller) Ended(s emit.Span, status int, errType string) {
	c.ended = append(c.ended, strings.TrimSpace(fmt.Sprint(status, " ", errType)))
	if !c.hold {
		s.End(status, "", errType)
	}
}

// callFixture is a leg with a caller to one Upstream named llm.
type callFixture struct {
	*fixture
	set *Set
	srv *server
	x   *metrics
	h   *hooks
	c   *caller
	o   *snapshot.Outbound
}

func newCall(t *testing.T, h http.HandlerFunc, edit func(*v1alpha1.UpstreamSpec)) *callFixture {
	t.Helper()
	f := &callFixture{fixture: newFixture(t), srv: newServer(t, h), x: newMetrics(), h: &hooks{}}
	u := newUpstream("llm", f.srv.addr)
	if edit != nil {
		edit(&u.Spec)
	}
	f.set = f.compile(nil, Config{Upstream: u, Runtime: "llm/chat/main", Metrics: f.x.m})
	f.c = &caller{h: f.h}
	f.o = outbound(exchange(http.MethodPost, "/client"), f.h)
	f.o.Body = gatedBody(t, "client")
	return f
}

func (f *callFixture) leg(t *testing.T, attempts int) (*snapshot.UpstreamResponse, error) {
	t.Helper()
	return f.upstream(f.set, "llm/chat/main").Leg(t.Context(), f.o, Target{Caller: f.c, Attempts: attempts})
}

// TestCallerMakesTheAttempt: the Policies see the Caller's first request, the
// Endpoint gets its second one, the response passes through the Caller before
// the Policies see it, and its hooks go on after the leg.
func TestCallerMakesTheAttempt(t *testing.T) {
	f := newCall(t, func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("X-Raw", "yes")
		_, _ = io.WriteString(w, "raw")
	}, nil)
	f.h.onRequest = func(leg *filter.Leg) *filter.Response {
		leg.Request.Header.Set("X-Policy", "seen")
		return nil
	}
	f.h.onSign = func(*filter.Leg) *filter.Response { return nil }
	var later []string
	f.h.onHeaders = func(leg *filter.Leg) (bool, *filter.Response) {
		later = append(later, leg.Request.URL.Path, leg.Request.Header.Get("Authorization"), leg.Response.Header.Get("X-Turned"))
		return false, nil
	}
	f.c.receive = func(_ context.Context, resp *http.Response) (*http.Response, error) {
		b, err := io.ReadAll(resp.Body)
		if err != nil {
			return nil, err
		}
		_ = resp.Body.Close()
		resp.Header = http.Header{"X-Turned": {"yes"}}
		resp.Body = io.NopCloser(strings.NewReader("turned " + string(b)))
		return resp, nil
	}
	r, err := f.leg(t, 3)
	if err != nil {
		t.Fatal(err)
	}
	if got := readAll(t, r); got != "turned raw" || r.Header.Get("X-Raw") != "" || r.Attempts != 1 || r.Upstream != "llm" {
		t.Errorf("the leg returned %q with %+v", got, r)
	}
	want := []string{
		"make 4", `begin llm ""`, "request 4 " + f.srv.addr, "sign 4 " + f.srv.addr, "send /seen seen", "receive 200", "headers 4 200",
		"retry? 200 asked false", "done again false", "body 200",
	}
	if got := f.h.list(); !slices.Equal(got, want) {
		t.Errorf("calls:\n got %q\nwant %q", got, want)
	}
	sent := f.srv.last()
	if sent.URL.Path != "/provider" || sent.Host != "provider.example" || sent.Header.Get("Authorization") != "Bearer secret" ||
		sent.Header.Get("X-Policy") != "seen" || sent.Header.Get("Traceparent") != "" {
		t.Errorf("the Endpoint got %s %s with %v", sent.Host, sent.URL, sent.Header)
	}
	if want := []string{"/seen", "", "yes"}; !slices.Equal(later, want) {
		t.Errorf("onUpstreamResponseHeaders saw %q, want the request without the credential and the turned response, %q", later, want)
	}
	if spans := f.tracer.list(); len(spans) != 1 || spans[0].attrs.Attempt != 4 || spans[0].status != 200 || spans[0].errType != "" {
		t.Errorf("spans = %+v", spans)
	}
}

// TestCallerSpanOutlivesTheAnswer: the span of an answer is open until its
// body ended, and that of a failed attempt until the Caller is done with it.
func TestCallerSpanOutlivesTheAnswer(t *testing.T) {
	ended := func(s emit.Span) bool { return s.(*fakeSpan).ended.Load() }
	t.Run("an answer", func(t *testing.T) {
		f := newCall(t, status(http.StatusOK, "ok"), nil)
		r, err := f.leg(t, 0)
		if err != nil {
			t.Fatal(err)
		}
		if ended(f.c.spans[0]) {
			t.Error("the span ended before the body")
		}
		readAll(t, r)
		if !ended(f.c.spans[0]) {
			t.Error("the span is open after the body")
		}
	})
	for name, h := range map[string]http.HandlerFunc{
		"a failure with a response":    status(http.StatusBadRequest, "no"),
		"a failure without a response": func(http.ResponseWriter, *http.Request) { panic(http.ErrAbortHandler) },
	} {
		t.Run(name, func(t *testing.T) {
			f := newCall(t, h, nil)
			var open bool
			f.c.retry = func(bool) bool {
				open = !ended(f.c.spans[0])
				return false
			}
			if _, err := f.leg(t, 0); err == nil {
				t.Fatal("the leg returned an answer")
			}
			if !open || !ended(f.c.spans[0]) {
				t.Errorf("span open when the Caller judged the attempt %v, ended afterwards %v; want both", open, ended(f.c.spans[0]))
			}
		})
	}
}

// TestCallerEndsTheSpans: however an attempt ends, the leg hands its span over
// once with what it ended with, and leaves the end of it to the Caller.
func TestCallerEndsTheSpans(t *testing.T) {
	once := func(s *v1alpha1.UpstreamSpec) { s.Retries = &v1alpha1.Retries{Attempts: ptr(int32(1))} }
	for _, tc := range []struct {
		name    string
		handler http.HandlerFunc
		script  func(f *callFixture, leave func())
		want    []string
	}{
		{name: "an answer", handler: status(http.StatusOK, "ok"), want: []string{"200"}},
		{
			name: "an answer whose messages a Policy waits for", handler: status(http.StatusOK, "ok"),
			script: func(f *callFixture, _ func()) { f.h.keep = true }, want: []string{"200"},
		},
		{
			name: "an answer whose body a Policy replaces", handler: status(http.StatusOK, "ok"),
			script: func(f *callFixture, _ func()) {
				f.h.onBody = func(leg *filter.Leg) *filter.Response {
					leg.Response.Body = io.NopCloser(strings.NewReader("another"))
					return nil
				}
			},
			want: []string{"200"},
		},
		{
			name: "a Policy answers for the response", handler: status(http.StatusOK, "ok"),
			script: func(f *callFixture, _ func()) {
				f.h.onBody = func(*filter.Leg) *filter.Response { return &filter.Response{Status: http.StatusBadGateway} }
			},
			want: []string{"200"},
		},
		{
			name: "a Policy refuses the request", handler: status(http.StatusOK, "ok"),
			script: func(f *callFixture, _ func()) {
				f.h.onRequest = func(*filter.Leg) *filter.Response { return &filter.Response{Status: http.StatusForbidden} }
			},
			want: []string{"403"},
		},
		{
			name: "Send fails", handler: status(http.StatusOK, "ok"),
			script: func(f *callFixture, _ func()) {
				f.c.send = func(*http.Request) error { return errcode.Wrap("RZ-AUTH-020", errors.New("no token")) }
			},
			want: []string{"0 RZ-AUTH-020"},
		},
		{name: "a response that is no answer", handler: status(http.StatusBadRequest, "no"), want: []string{"400", "400"}},
		{
			name: "no response", handler: func(http.ResponseWriter, *http.Request) { panic(http.ErrAbortHandler) },
			want: []string{"0 reset", "0 reset"},
		},
		{
			name: "the client leaves", handler: status(http.StatusOK, "ok"),
			script: func(f *callFixture, leave func()) {
				f.c.receive = func(_ context.Context, resp *http.Response) (*http.Response, error) {
					leave()
					_ = resp.Body.Close()
					return nil, context.Canceled
				}
			},
			want: []string{"0 timeout"},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newCall(t, tc.handler, once)
			f.upstream(f.set, "llm/chat/main").res.Retry.RetryOn = &program{b: true}
			f.c.hold = true
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			if tc.script != nil {
				tc.script(f, cancel)
			}
			r, err := f.upstream(f.set, "llm/chat/main").Leg(ctx, f.o, Target{Caller: f.c})
			if err == nil && r.Generated == nil {
				if len(f.c.ended) > 0 && f.h.onBody == nil {
					t.Errorf("the span of an answer was handed over before its body ended: %q", f.c.ended)
				}
				readAll(t, r)
			}
			if !slices.Equal(f.c.ended, tc.want) {
				t.Errorf("the spans were handed over with %q, want %q", f.c.ended, tc.want)
			}
			for i, s := range f.c.spans {
				if s.(*fakeSpan).ended.Load() {
					t.Errorf("the leg has ended the span of attempt %d itself", i+1)
				}
			}
		})
	}
}

// TestCallerSendFails: nothing goes out, no attempt counts, nothing is judged
// and the leg returns the Caller's error.
func TestCallerSendFails(t *testing.T) {
	f := newCall(t, status(http.StatusOK, "ok"), nil)
	cause := errcode.Wrap("RZ-AUTH-020", errors.New("no token"))
	f.c.send = func(*http.Request) error { return cause }
	_, err := f.leg(t, 0)
	le, ok := errors.AsType[*LegError](err)
	if !ok || !errors.Is(err, cause) || le.Attempts != 0 || le.Endpoint != "" {
		t.Fatalf("Leg = %#v", err)
	}
	want := []string{"make 1", `begin llm ""`, "request 1 " + f.srv.addr, "send /seen seen"}
	if got := f.h.list(); !slices.Equal(got, want) {
		t.Errorf("calls = %q, want %q", got, want)
	}
	if n := f.srv.hits.Load(); n != 0 || len(f.x.attempts.list()) != 0 {
		t.Errorf("%d requests went out and %q attempts were counted", n, f.x.attempts.list())
	}
	if spans := f.tracer.list(); len(spans) != 1 || spans[0].errType != "RZ-AUTH-020" {
		t.Errorf("spans = %+v", spans)
	}
	if st := f.upstream(f.set, "llm/chat/main").rt.res.Bulkhead().InFlight(); st != 0 {
		t.Errorf("%d bulkhead slots are held after the leg", st)
	}
}

// TestCallerRetries: another attempt follows only where the Caller allows
// one, retryOn is asked only then, unless a Policy asked, and the Caller
// learns what follows before the delay.
func TestCallerRetries(t *testing.T) {
	always := func(s *v1alpha1.UpstreamSpec) { s.Retries = &v1alpha1.Retries{Attempts: ptr(int32(1))} }
	failing := func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(http.StatusServiceUnavailable) }
	retryOn := func(want bool) *program { return &program{b: want} }
	for _, tc := range []struct {
		name    string
		handler http.HandlerFunc
		retryOn *program
		retry   func(bool) bool
		asks    bool
		calls   []string
		status  int
	}{
		{
			name: "retryOn agrees", handler: failing, retryOn: retryOn(true),
			calls: []string{"receive 503", "retry? 503 asked false", "done again true", "receive 503", "retry? 503 asked false", "done again false"},
		},
		{
			name: "retryOn does not", handler: failing, retryOn: retryOn(false),
			calls: []string{"receive 503", "retry? 503 asked false", "done again false"},
		},
		{
			name: "the Caller allows none", handler: failing, retryOn: retryOn(true), retry: func(bool) bool { return false },
			calls: []string{"receive 503", "retry? 503 asked false", "done again false"},
		},
		{
			name: "a Policy asks for another answer", handler: status(http.StatusOK, "ok"), retryOn: retryOn(false), asks: true, status: 200,
			calls: []string{"receive 200", "retry? 200 asked true", "done again true", "receive 200", "retry? 200 asked true", "done again false"},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newCall(t, tc.handler, always)
			f.upstream(f.set, "llm/chat/main").res.Retry.RetryOn = tc.retryOn
			f.c.retry = tc.retry
			f.h.onHeaders = func(*filter.Leg) (bool, *filter.Response) { return tc.asks, nil }
			r, err := f.leg(t, 0)
			got := slices.DeleteFunc(f.h.list(), func(s string) bool {
				return !strings.HasPrefix(s, "receive") && !strings.HasPrefix(s, "retry?") && !strings.HasPrefix(s, "done")
			})
			if !slices.Equal(got, tc.calls) {
				t.Errorf("calls = %q, want %q", got, tc.calls)
			}
			if tc.status != 0 {
				if err != nil || r.Status != tc.status {
					t.Fatalf("Leg = %+v, %v", r, err)
				}
				readAll(t, r)
				return
			}
			if !errors.Is(err, ErrUnanswered) {
				t.Errorf("Leg = %+v, %v; want ErrUnanswered", r, err)
			}
		})
	}
}

// TestCallerReceiveIsPartOfTheAttempt: the deadline of the attempt bounds
// what the Caller waits for in the body, an error makes the attempt one
// without a response, and the body of an answer has no deadline.
func TestCallerReceiveIsPartOfTheAttempt(t *testing.T) {
	perTry := func(s *v1alpha1.UpstreamSpec) {
		s.Retries = &v1alpha1.Retries{Attempts: ptr(int32(0)), PerTryTimeout: dur(2 * time.Second)}
	}
	t.Run("a stall", func(t *testing.T) {
		arrived := make(chan struct{})
		f := newCall(t, func(w http.ResponseWriter, r *http.Request) {
			w.WriteHeader(http.StatusOK)
			_ = http.NewResponseController(w).Flush()
			close(arrived)
			<-r.Context().Done()
		}, perTry)
		f.c.receive = func(_ context.Context, resp *http.Response) (*http.Response, error) {
			<-arrived
			f.clk.Advance(2 * time.Second)
			_, err := io.ReadAll(resp.Body)
			_ = resp.Body.Close()
			return nil, err
		}
		_, err := f.leg(t, 0)
		if codeOf(err) != resilience.CodeTimeout || resilience.KindOf(err) != resilience.KindTimeout {
			t.Errorf("Leg = %v, want a timeout", err)
		}
		want := []string{"receive 200", "fail timeout", "headers 1 error timeout", "retry? 0 asked false", "done again false"}
		if got := f.h.list(); !slices.Equal(got[len(got)-len(want):], want) {
			t.Errorf("calls = %q, want them to end %q", got, want)
		}
		if got := f.x.attempts.list(); !slices.Equal(got, []string{"timeout"}) {
			t.Errorf("attempts = %q", got)
		}
	})
	t.Run("an error", func(t *testing.T) {
		f := newCall(t, status(http.StatusOK, "error"), perTry)
		cause := errors.New("the stream began with an error")
		f.c.receive = func(_ context.Context, resp *http.Response) (*http.Response, error) {
			_ = resp.Body.Close()
			return nil, cause
		}
		_, err := f.leg(t, 0)
		if codeOf(err) != resilience.CodeReset || resilience.KindOf(err) != resilience.KindReset {
			t.Errorf("Leg = %v, want a reset", err)
		}
		if !errors.Is(f.c.failed, cause) || !slices.Contains(f.h.list(), "fail reset") {
			t.Errorf("the Caller was told %v in %q, want its own error as a reset", f.c.failed, f.h.list())
		}
	})
	t.Run("a deadline that passes while it reads", func(t *testing.T) {
		f := newCall(t, status(http.StatusOK, "whole"), perTry)
		closed := false
		f.c.receive = func(_ context.Context, resp *http.Response) (*http.Response, error) {
			resp.Body = &closing{ReadCloser: resp.Body, closed: &closed}
			f.clk.Advance(2 * time.Second)
			return resp, nil
		}
		if _, err := f.leg(t, 0); codeOf(err) != resilience.CodeTimeout {
			t.Errorf("Leg = %v, want a timeout", err)
		}
		if !closed || !slices.Contains(f.h.list(), "fail timeout") {
			t.Errorf("body closed %v, calls %q; want the late response closed and the Caller told", closed, f.h.list())
		}
	})
	t.Run("the body of an answer", func(t *testing.T) {
		more := make(chan struct{})
		f := newCall(t, func(w http.ResponseWriter, _ *http.Request) {
			_, _ = io.WriteString(w, "first ")
			_ = http.NewResponseController(w).Flush()
			<-more
			_, _ = io.WriteString(w, "second")
		}, perTry)
		r, err := f.leg(t, 0)
		if err != nil {
			t.Fatal(err)
		}
		f.clk.Advance(time.Minute)
		close(more)
		if got := readAll(t, r); got != "first second" {
			t.Errorf("the body is %q", got)
		}
	})
}

// TestCallerGetsNo101: an Endpoint that switches protocols unasked has not answered
// a Caller, which never hears of the 101 but as a failure, and its connection
// closes.
func TestCallerGetsNo101(t *testing.T) {
	closed := make(chan struct{}, 1)
	f := newCall(t, switching(nil, func(c io.ReadWriteCloser) {
		_, _ = io.Copy(io.Discard, c)
		closed <- struct{}{}
	}), func(s *v1alpha1.UpstreamSpec) { s.Retries = &v1alpha1.Retries{Attempts: ptr(int32(0))} })
	_, err := f.leg(t, 0)
	if codeOf(err) != resilience.CodeReset || !errors.Is(f.c.failed, errUnasked) {
		t.Errorf("Leg = %v, and the Caller was told %v, want the unasked 101", err, f.c.failed)
	}
	signaled(t, "the end of the connection", closed)
	want := []string{"send /seen seen", "fail reset", "headers 1 error reset", "retry? 0 asked false", "done again false"}
	if got := f.h.list(); !slices.Equal(got[len(got)-len(want):], want) {
		t.Errorf("calls = %q, want them to end %q", got, want)
	}
}

// faulty is a Caller that panics in one of its methods.
type faulty struct {
	*caller
	in string
}

func (f *faulty) enter(method string) {
	if method == f.in {
		panic("a fault")
	}
}

func (f *faulty) Hooks(ctx context.Context) snapshot.LegRun {
	f.enter("Hooks")
	return f.caller.Hooks(ctx)
}

func (f *faulty) Request(ctx context.Context, a CallAttempt) *http.Request {
	f.enter("Request")
	return f.caller.Request(ctx, a)
}

func (f *faulty) Send(ctx context.Context, r *http.Request) (*http.Request, error) {
	f.enter("Send")
	return f.caller.Send(ctx, r)
}

func (f *faulty) Receive(ctx context.Context, resp *http.Response) (*http.Response, error) {
	f.enter("Receive")
	return f.caller.Receive(ctx, resp)
}

func (f *faulty) Fail(kind resilience.Kind, err error) {
	f.enter("Fail")
	f.caller.Fail(kind, err)
}

func (f *faulty) Retry(asked bool) bool {
	f.enter("Retry")
	return f.caller.Retry(asked)
}

func (f *faulty) Done(again bool) bool {
	f.enter("Done")
	return f.caller.Done(again)
}

func (f *faulty) Ended(s emit.Span, status int, errType string) {
	f.enter("Ended")
	f.caller.Ended(s, status, errType)
}

// TestCallerFaultGivesTheSlotBack: a Caller that panics over what it reads, in
// whichever method, costs its Upstream no slot, no connection and no place in the
// retry budget, and leaves no span open.
func TestCallerFaultGivesTheSlotBack(t *testing.T) {
	const streams, fails, breaks = "streams", "fails", "breaks off"
	for _, tc := range []struct {
		in string
		// answer is what the Endpoint does.
		answer string
		// asked says that it gets the request, and ended how many spans the Caller
		// gets of three legs.
		asked bool
		ended int
	}{
		{"Request", streams, false, 3},
		{"Hooks", streams, false, 3},
		{"Send", streams, false, 3},
		{"Receive", streams, true, 3},
		{"Fail", breaks, true, 3},
		{"Retry", streams, true, 3},
		{"Retry", fails, true, 3},
		{"Retry", breaks, true, 3},
		{"Done", streams, true, 3},
		{"Done", fails, true, 3},
		{"Done", breaks, true, 3},
		{"Ended", fails, true, 0},
		{"Ended", breaks, true, 0},
	} {
		t.Run(fmt.Sprintf("%s, the Endpoint %s", tc.in, tc.answer), func(t *testing.T) {
			over := make(chan struct{}, 3)
			f := newCall(t, func(w http.ResponseWriter, r *http.Request) {
				defer func() { over <- struct{}{} }()
				switch tc.answer {
				case breaks:
					panic(http.ErrAbortHandler)
				case fails:
					w.WriteHeader(http.StatusInternalServerError)
				}
				_, _ = io.WriteString(w, "begun")
				_ = http.NewResponseController(w).Flush()
				<-r.Context().Done()
			}, func(s *v1alpha1.UpstreamSpec) {
				s.CircuitBreaker = &v1alpha1.CircuitBreaker{MaxConnections: ptr(int32(1)), MaxPendingRequests: ptr(int32(0))}
				s.Retries = &v1alpha1.Retries{Attempts: ptr(int32(0))}
			})
			u := f.upstream(f.set, "llm/chat/main")
			for i := range 3 {
				func() {
					defer func() {
						if v := recover(); v != "a fault" {
							t.Errorf("the leg %d ended with %v, want the fault: is the only slot taken?", i+1, v)
						}
					}()
					_, err := u.Leg(t.Context(), f.o, Target{Caller: &faulty{f.c, tc.in}})
					t.Errorf("Leg = %v, want the fault", err)
				}()
				if tc.asked {
					signaled(t, "the end of the answer", over)
				}
			}
			if n := len(f.c.ended); n != tc.ended {
				t.Errorf("%d spans of 3 legs were handed over, want %d", n, tc.ended)
			}
			if originals, retries := u.rt.res.Budget().InFlight(); originals != 0 || retries != 0 {
				t.Errorf("the retry budget counts %d legs and %d retries behind the last one", originals, retries)
			}
		})
	}
}

// TestFaultInTheBodyPhase: a panic while a body Phase runs costs the Upstream no slot
// and no connection, and leaves no span open, with a Caller and without one, and
// whether or not the Phase had read the body to its end.
func TestFaultInTheBodyPhase(t *testing.T) {
	for _, calls := range []bool{false, true} {
		for _, read := range []bool{false, true} {
			t.Run(fmt.Sprintf("a Caller %v, read to the end %v", calls, read), func(t *testing.T) {
				over := make(chan struct{}, 3)
				f := newCall(t, func(w http.ResponseWriter, r *http.Request) {
					defer func() { over <- struct{}{} }()
					_, _ = io.WriteString(w, "all")
					if !read {
						_ = http.NewResponseController(w).Flush()
						<-r.Context().Done()
					}
				}, func(s *v1alpha1.UpstreamSpec) {
					s.CircuitBreaker = &v1alpha1.CircuitBreaker{MaxConnections: ptr(int32(1)), MaxPendingRequests: ptr(int32(0))}
				})
				f.h.onBody = func(leg *filter.Leg) *filter.Response {
					if read {
						_, _ = io.Copy(io.Discard, leg.Response.Body)
					}
					panic("a fault")
				}
				target := Target{}
				if calls {
					target.Caller = f.c
				}
				for i := range 3 {
					func() {
						defer func() {
							if v := recover(); v != "a fault" {
								t.Errorf("the leg %d ended with %v, want the fault: is the only slot taken?", i+1, v)
							}
						}()
						_, err := f.upstream(f.set, "llm/chat/main").Leg(t.Context(), f.o, target)
						t.Errorf("Leg = %v, want the fault", err)
					}()
					signaled(t, "the end of the answer", over)
				}
				if n := len(f.tracer.list()); n != 3 {
					t.Errorf("%d spans of 3 attempts have ended", n)
				}
			})
		}
	}
}

// closing notes that a body was closed.
type closing struct {
	io.ReadCloser
	closed *bool
}

func (c *closing) Close() error {
	*c.closed = true
	return c.ReadCloser.Close()
}

// TestCallerIsNotAskedWhenTheClientLeaves: an attempt that ends because the
// request itself did is no failure that the Caller judges.
func TestCallerIsNotAskedWhenTheClientLeaves(t *testing.T) {
	f := newCall(t, status(http.StatusOK, "ok"), nil)
	ctx, cancel := context.WithCancel(t.Context())
	f.c.receive = func(_ context.Context, resp *http.Response) (*http.Response, error) {
		cancel()
		_ = resp.Body.Close()
		return nil, context.Canceled
	}
	if _, err := f.upstream(f.set, "llm/chat/main").Leg(ctx, f.o, Target{Caller: f.c}); err == nil {
		t.Fatal("the leg returned a response")
	}
	if got := f.h.list(); got[len(got)-1] != "receive 200" {
		t.Errorf("calls = %q, want none after the client left", got)
	}
}

// TestUpstreamOpen: Open says when the breaker of the Upstream refuses a leg.
func TestUpstreamOpen(t *testing.T) {
	f := newCall(t, status(http.StatusServiceUnavailable, "down"), func(s *v1alpha1.UpstreamSpec) {
		s.Retries = &v1alpha1.Retries{Attempts: ptr(int32(0))}
	})
	u := f.upstream(f.set, "llm/chat/main")
	for i := range resilience.BreakerMinimumLegs {
		if u.Open() {
			t.Fatalf("open after %d failed legs", i)
		}
		if _, err := f.leg(t, i); !errors.Is(err, ErrUnanswered) {
			t.Fatalf("Leg = %v, want ErrUnanswered", err)
		}
	}
	if !u.Open() {
		t.Errorf("closed after %d failed legs", resilience.BreakerMinimumLegs)
	}
	if _, err := f.leg(t, 0); codeOf(err) != "RZ-UP-005" {
		t.Errorf("Leg = %v, want RZ-UP-005", err)
	}
}

// TestCallerLeavesTheHooks: a Policy that ends the leg does not end the
// Caller's hooks, while the Policies that wait for the messages of an answer
// take them along.
func TestCallerLeavesTheHooks(t *testing.T) {
	t.Run("a Policy answers", func(t *testing.T) {
		f := newCall(t, status(http.StatusOK, "ok"), nil)
		f.h.onRequest = func(*filter.Leg) *filter.Response { return &filter.Response{Status: http.StatusForbidden} }
		r, err := f.leg(t, 0)
		if err != nil || r.Generated == nil || r.Status != http.StatusForbidden || f.srv.hits.Load() != 0 {
			t.Fatalf("Leg = %+v, %v", r, err)
		}
		if ev := f.h.list(); slices.Contains(ev, "end") || slices.Contains(ev, "send /seen seen") {
			t.Errorf("calls = %q, want neither the end of the hooks nor a request", ev)
		}
	})
	t.Run("a Policy waits for messages", func(t *testing.T) {
		f := newCall(t, status(http.StatusOK, "ok"), nil)
		f.h.keep = true
		r, err := f.leg(t, 0)
		if err != nil || r.Leg == nil {
			t.Fatalf("Leg = %+v, %v; want a LegStream", r, err)
		}
		readAll(t, r)
		if ev := f.h.list(); ev[len(ev)-1] != "end" {
			t.Errorf("calls = %q, want the hooks to end with the body", ev)
		}
	})
	t.Run("the Leg of the Policies outlives the leg", func(t *testing.T) {
		f := newCall(t, status(http.StatusOK, "ok"), nil)
		var seen *filter.Leg
		f.h.onRequest = func(l *filter.Leg) *filter.Response { seen = l; return nil }
		r, err := f.leg(t, 0)
		if err != nil {
			t.Fatal(err)
		}
		readAll(t, r)
		if seen.Upstream != "llm" || seen.Attempt != 1 || seen.Response == nil {
			t.Errorf("the Leg reads %+v once the leg is over, want what it was", *seen)
		}
	})
}

// TestCallerReadsAreExcluded: what the Caller and the reader of the answer
// read of the Upstream is out of gateway-added time, each read once.
func TestCallerReadsAreExcluded(t *testing.T) {
	f := newCall(t, status(http.StatusOK, "0123456789"), nil)
	ex := &excluder{}
	f.o.Excluder = ex
	var in []int
	f.c.receive = func(_ context.Context, resp *http.Response) (*http.Response, error) {
		_, before, _, _ := ex.state()
		_, err := io.ReadFull(resp.Body, make([]byte, 4))
		_, after, _, _ := ex.state()
		in = append(in, before, after)
		return resp, err
	}
	r, err := f.leg(t, 0)
	if err != nil {
		t.Fatal(err)
	}
	if got := readAll(t, r); got != "456789" {
		t.Errorf("the rest of the body is %q", got)
	}
	depth, enters, leaves, unbalanced := ex.state()
	if in[0] != 1 || in[1] <= in[0] || enters <= in[1] || enters != leaves || depth != 0 || unbalanced {
		t.Errorf("exclusions: %v around the Caller's read, then depth %d, %d enters, %d leaves", in, depth, enters, leaves)
	}
}

// program is a bool expr.Program with one result.
type program struct {
	expr.Program
	b bool
}

func (p *program) EvalBool(*expr.Vars) (bool, error) { return p.b, nil }
