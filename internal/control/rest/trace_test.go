// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package rest

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"

	"github.com/ravindu-rev/ruralz/internal/control/access"
	"github.com/ravindu-rev/ruralz/internal/controlstore"
	"github.com/ravindu-rev/ruralz/internal/errcode"
	"github.com/ravindu-rev/ruralz/internal/telemetry/emit"
	"github.com/ravindu-rev/ruralz/internal/telemetry/tracing"
)

// told is what the span of one request is told of it.
type told struct {
	tracing.Request
	tracing.RequestEnd
	id string
}

// noting is a Tracer that notes what each span is told, over the telemetry
// runtime's, which gives the requests their IDs and the trace context they
// are sent on with. It exports nothing.
type noting struct {
	*tracing.Tracer
	mu    sync.Mutex
	spans []told
}

// inSpan keys the ID of the trace a context belongs to.
type inSpan struct{}

// StartRequest implements Tracer.
func (n *noting) StartRequest(ctx context.Context, r tracing.Request) (context.Context, tracing.ServedRequest) {
	ctx, served := n.Tracer.StartRequest(ctx, r)
	r.Header = r.Header.Clone()
	end := served.End
	served.End = func(e tracing.RequestEnd) {
		end(e)
		n.mu.Lock()
		defer n.mu.Unlock()
		n.spans = append(n.spans, told{Request: r, RequestEnd: e, id: served.ID})
	}
	return context.WithValue(ctx, inSpan{}, served.ID), served
}

// one returns the one span that ended since the last call.
func (n *noting) one(t *testing.T) told {
	t.Helper()
	n.mu.Lock()
	defer n.mu.Unlock()
	if len(n.spans) != 1 {
		t.Fatalf("%d spans ended, want 1: %+v", len(n.spans), n.spans)
	}
	s := n.spans[0]
	n.spans = nil
	return s
}

// tally is a counter.
type tally struct{ n atomic.Uint64 }

// Add implements emit.Counter.
func (c *tally) Add(_ emit.Stripe, n uint64) { c.n.Add(n) }

// tracedRig returns a rig that traces its requests, and what counts the
// requests of an operation by status class since the last call.
func tracedRig(t *testing.T) (r *gitRig, n *noting, counted func(operation string) string) {
	t.Helper()
	r = newGitRig(t)
	tr, err := tracing.New(tracing.Options{})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = tr.Shutdown(context.Background()) })
	n = &noting{Tracer: tr}
	r.o.Tracer = n
	counts := map[string][]*tally{}
	for name, classes := range r.requests {
		for i := range classes {
			counts[name] = append(counts[name], &tally{})
			classes[i] = counts[name][i]
		}
	}
	return r, n, func(operation string) string {
		var out []string
		for i, c := range counts[operation] {
			for range c.n.Swap(0) {
				out = append(out, fmt.Sprintf("%dxx", i+1))
			}
		}
		return strings.Join(out, " ")
	}
}

// asked returns a request as a client sends it to 8090.
func asked(t *testing.T, method, path, token string, body io.Reader) *http.Request {
	t.Helper()
	req := httptest.NewRequestWithContext(t.Context(), method, "https://control.example:8090"+path, body)
	req.RemoteAddr = "192.0.2.7:52110"
	req.Header.Set("User-Agent", "ruralz/0.2.0")
	if token != "" {
		req.Header.Set("Authorization", "Bearer "+token)
	}
	return req
}

// TestRequestsAreTraced: every request has one span, whose ID is the ID
// the answer gives the request, and which is told the operation and its
// path pattern, the status and the code of a refusal, but no path, query,
// credential or user.
func TestRequestsAreTraced(t *testing.T) {
	r, spans, counted := tracedRig(t)
	r.define(t)
	eve := r.token(t, "eve-the-viewer", access.RoleViewer, "")
	for _, tc := range []struct {
		name, method, path, token string
		length                    int64
		operation, route          string
		status                    int
		code, class               string
	}{
		{"served", http.MethodGet, "/api/v1/environments/dev?note=s3cret", eve, 0, "environments.get", "/api/v1/environments/{name}", http.StatusOK, "", "2xx"},
		{"no credential", http.MethodGet, "/api/v1/environments?note=s3cret", "", 0, "environments.list", "/api/v1/environments", http.StatusUnauthorized, access.CodeAuthentication, "4xx"},
		{"a credential that is none", http.MethodGet, "/api/v1/environments", "s3cret", 0, "environments.list", "/api/v1/environments", http.StatusUnauthorized, access.CodeAuthentication, "4xx"},
		{"another role", http.MethodPost, "/api/v1/rollouts/s3cret/pause", eve, 0, "rollouts.pause", "/api/v1/rollouts/{id}/pause", http.StatusForbidden, access.CodeDenied, "4xx"},
		{"not there", http.MethodGet, "/api/v1/environments/s3cret", eve, 0, "environments.get", "/api/v1/environments/{name}", http.StatusNotFound, access.CodeInvalid, "4xx"},
		{"no operation", http.MethodGet, "/api/v1/s3cret", eve, 0, "_unmatched", "", http.StatusNotFound, access.CodeInvalid, "4xx"},
		{"another method", http.MethodPatch, "/api/v1/access/users/s3cret", eve, 0, "_unmatched", "", http.StatusMethodNotAllowed, access.CodeInvalid, "4xx"},
		{"a body too long", http.MethodPost, "/api/v1/session", "", MaxBody + 1, "session.create", "/api/v1/session", http.StatusRequestEntityTooLarge, access.CodeInvalid, "4xx"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			req := asked(t, tc.method, tc.path, tc.token, http.NoBody)
			req.ContentLength = tc.length
			a, s := r.answered(t, req), spans.one(t)
			want := told{
				Request: tracing.Request{
					Method: tc.method, Route: tc.route, Operation: tc.operation, Scheme: "https", Host: "control.example:8090",
					Protocol: "HTTP/1.1", Client: "192.0.2.7:52110", UserAgent: "ruralz/0.2.0",
				},
				RequestEnd: tracing.RequestEnd{Status: tc.status, Code: tc.code},
			}
			got := s
			got.Header, got.id = nil, ""
			if fmt.Sprintf("%+v", got) != fmt.Sprintf("%+v", want) {
				t.Errorf("the span is told %+v, want %+v", got, want)
			}
			for _, secret := range []string{"s3cret", eve, "eve-the-viewer"} {
				if strings.Contains(fmt.Sprintf("%+v", got), secret) {
					t.Errorf("the span is told %q", secret)
				}
			}
			if a.status != tc.status || a.Code != tc.code {
				t.Errorf("the answer is %d %s, want %d with the code %q", a.status, a.body, tc.status, tc.code)
			}
			if ids := a.header.Values(HeaderRequestID); !slices.Equal(ids, []string{s.id}) || tc.code != "" && a.RequestID != s.id {
				t.Errorf("the request has the IDs %q and %q, want its trace's %s", ids, a.RequestID, s.id)
			}
			if got := counted(tc.operation); got != tc.class {
				t.Errorf("the request counts as %q, want %q", got, tc.class)
			}
		})
	}
}

// TestRequestIDIsTheClientsTrace: a request that comes with a trace context
// has the ID of its trace, sampled or not.
func TestRequestIDIsTheClientsTrace(t *testing.T) {
	const id = "4bf92f3577b34da6a3ce929d0e0e4736"
	r, spans, _ := tracedRig(t)
	for _, tc := range []struct {
		name, traceparent string
		clients           bool
	}{
		{"sampled", "00-" + id + "-00f067aa0ba902b7-01", true},
		{"not sampled", "00-" + id + "-00f067aa0ba902b7-00", true},
		{"malformed", id, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			req := asked(t, http.MethodGet, "/api/v1/session", "", http.NoBody)
			req.Header.Set("Traceparent", tc.traceparent)
			a, s := r.answered(t, req), spans.one(t)
			if a.header.Get(HeaderRequestID) != s.id || a.RequestID != s.id || (s.id == id) != tc.clients {
				t.Errorf("the request %s has the ID %s, and %s in its problem document, want the client's trace: %t", s.id, a.header.Get(HeaderRequestID), a.RequestID, tc.clients)
			}
		})
	}
}

// follow returns a rig that forwards to the leader r as a follower does.
func (r *gitRig) follow(t *testing.T) (follower *gitRig, n *noting, counted func(operation string) string) {
	t.Helper()
	leader := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) { r.serve(w, req, true) }))
	t.Cleanup(leader.Close)
	follower, n, counted = tracedRig(t)
	follower.o.Store = followerStore{address: leader.Listener.Addr().String()}
	return follower, n, counted
}

// TestForwardedRequestsAreOneTrace: a request that a follower forwards has
// a span on each replica in one trace, and one ID. Both spans are told what
// the client sent and the code of the answer, which the client finds in the
// problem document alone.
func TestForwardedRequestsAreOneTrace(t *testing.T) {
	leader, second, counted := tracedRig(t)
	leader.define(t)
	eve := leader.token(t, "eve", access.RoleViewer, "dev")
	follower, first, forwarded := leader.follow(t)
	for _, tc := range []struct {
		name, host, agent string
		header            http.Header
	}{
		{name: "a client that names itself", host: "control.example:8090", agent: "ruralz/0.2.0"},
		{name: "a client that does not", host: "control.example:8090"},
		{name: "a Host that is no name", host: "control\xff.example"},
		{
			name: "a client that speaks for a replica", host: "control.example:8090", agent: "ruralz/0.2.0",
			header: http.Header{headerForwardedFor: {"198.51.100.1:1"}, headerForwardedHost: {"elsewhere"}, headerForwardedCode: {"RZ-CP-001"}},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			req := asked(t, http.MethodPost, "/api/v1/rollouts/01JR/pause?note=1", eve, http.NoBody)
			req.Host = tc.host
			req.Header.Del("User-Agent")
			if tc.agent != "" {
				req.Header.Set("User-Agent", tc.agent)
			}
			for k, v := range tc.header {
				req.Header[k] = v
			}
			req.Header.Set("Traceparent", "00-4bf92f3577b34da6a3ce929d0e0e4736-00f067aa0ba902b7-01")
			a, outer, inner := follower.answered(t, req), first.one(t), second.one(t)
			if a.status != http.StatusForbidden || a.Code != access.CodeDenied {
				t.Fatalf("the answer is %d %s, want the leader's refusal", a.status, a.body)
			}
			if a.RequestID != outer.id || inner.id != outer.id || !slices.Equal(a.header.Values(HeaderRequestID), []string{outer.id}) {
				t.Errorf("the request is %s and %s in the answer, %s on the follower and %s on the leader", a.header.Values(HeaderRequestID), a.RequestID, outer.id, inner.id)
			}
			sent := inner.Header.Get("Traceparent")
			if !strings.HasPrefix(sent, "00-"+outer.id+"-") || sent == req.Header.Get("Traceparent") {
				t.Errorf("the leader is sent the trace context %q, want the follower's span of %s", sent, outer.id)
			}
			for replica, s := range map[string]told{"follower": outer, "leader": inner} {
				if s.Client != "192.0.2.7:52110" || s.Host != tc.host || s.UserAgent != tc.agent || s.Scheme != "https" {
					t.Errorf("the %s tells of the client %+v", replica, s.Request)
				}
				if s.Operation != "rollouts.pause" || s.Route != "/api/v1/rollouts/{id}/pause" || s.RequestEnd != (tracing.RequestEnd{Status: http.StatusForbidden, Code: access.CodeDenied}) {
					t.Errorf("the %s tells of the request %+v, answered %+v", replica, s.Request, s.RequestEnd)
				}
				if s.Forwarded != (replica == "leader") {
					t.Errorf("the %s tells that the request was forwarded: %t", replica, s.Forwarded)
				}
			}
			for _, h := range []string{headerForwardedFor, headerForwardedHost, headerForwardedCode} {
				if v, ok := a.header[h]; ok {
					t.Errorf("the client is sent %s: %q", h, v)
				}
			}
			if a, b := forwarded("rollouts.pause"), counted("rollouts.pause"); a != "4xx" || b != "4xx" {
				t.Errorf("the request counts as %q on the follower and %q on the leader, want 4xx on both", a, b)
			}
		})
	}
	t.Run("no leader", func(t *testing.T) {
		follower.o.Store = followerStore{address: "127.0.0.1:0"}
		a, s := follower.answered(t, asked(t, http.MethodGet, "/api/v1/sources", eve, http.NoBody)), first.one(t)
		if want := (tracing.RequestEnd{Status: http.StatusServiceUnavailable, Code: controlstore.CodeNoLeader}); s.RequestEnd != want || a.RequestID != s.id {
			t.Errorf("the span ends with %+v, want %+v", s.RequestEnd, want)
		}
	})
}

// failingWriter is the answer of a client that takes no more of it.
type failingWriter struct{ *httptest.ResponseRecorder }

// Write implements http.ResponseWriter.
func (failingWriter) Write([]byte) (int, error) { return 0, errors.New("broken pipe") }

// TestUnansweredRequests: an answer that Ruralz Control breaks off is a
// failure, and one that a client did not wait for is none: without a status
// it counts in no class.
func TestUnansweredRequests(t *testing.T) {
	const operation, path = "environments.list", "/api/v1/environments"
	boom := errors.New("boom")
	r, spans, counted := tracedRig(t)
	r.define(t)
	eve := r.token(t, "eve", access.RoleViewer, "")
	for _, tc := range []struct {
		name string
		// handle serves the request, whose client leave takes away.
		handle func(w http.ResponseWriter, leave func()) error
		deaf   bool
		want   tracing.RequestEnd
		class  string
		aborts bool
	}{
		{
			name: "broken off after its status",
			handle: func(w http.ResponseWriter, _ func()) error {
				w.WriteHeader(http.StatusOK)
				abort(w, errcode.Errorf(controlstore.CodeBackup, "boom"))
				return nil
			},
			want: tracing.RequestEnd{Status: http.StatusOK, Code: controlstore.CodeBackup, Aborted: true}, class: "2xx", aborts: true,
		},
		{
			name:   "broken off before its status",
			handle: func(http.ResponseWriter, func()) error { panic(http.ErrAbortHandler) },
			want:   tracing.RequestEnd{Aborted: true}, class: "5xx", aborts: true,
		},
		{
			name: "a failure once the client left",
			handle: func(_ http.ResponseWriter, leave func()) error {
				leave()
				return boom
			},
			aborts: true,
		},
		{
			name: "a refusal once the client left",
			handle: func(_ http.ResponseWriter, leave func()) error {
				leave()
				return errcode.Errorf(access.CodeDenied, "boom")
			},
			want: tracing.RequestEnd{Status: http.StatusForbidden, Code: access.CodeDenied}, class: "4xx",
		},
		{
			name: "broken off once the client left",
			handle: func(w http.ResponseWriter, leave func()) error {
				w.WriteHeader(http.StatusOK)
				leave()
				abort(w, boom)
				return nil
			},
			want: tracing.RequestEnd{Status: http.StatusOK}, class: "2xx", aborts: true,
		},
		{
			name: "broken off as the client takes no more", deaf: true,
			handle: func(w http.ResponseWriter, _ func()) error {
				_, err := w.Write([]byte("a part"))
				abort(w, err)
				return nil
			},
			want: tracing.RequestEnd{Status: http.StatusOK}, class: "2xx", aborts: true,
		},
		{
			name:   "nothing written",
			handle: func(http.ResponseWriter, func()) error { return nil },
			want:   tracing.RequestEnd{Status: http.StatusOK}, class: "2xx",
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx, leave := context.WithCancel(t.Context())
			defer leave()
			r.handlers[operation] = func(w http.ResponseWriter, _ *request) error { return tc.handle(w, leave) }
			rec := httptest.NewRecorder()
			var w http.ResponseWriter = rec
			if tc.deaf {
				w = failingWriter{rec}
			}
			aborted := func() (aborted bool) {
				defer func() {
					if v := recover(); v != nil {
						if err, ok := v.(error); !ok || !errors.Is(err, http.ErrAbortHandler) {
							panic(v)
						}
						aborted = true
					}
				}()
				r.ServeHTTP(w, asked(t, http.MethodGet, path, eve, http.NoBody).WithContext(ctx)) //nolint:contextcheck // WithContext gives the request the case's.
				return false
			}()
			if aborted != tc.aborts {
				t.Errorf("the answer is broken off: %t, want %t", aborted, tc.aborts)
			}
			if s := spans.one(t); s.RequestEnd != tc.want {
				t.Errorf("the span ends with %+v, want %+v", s.RequestEnd, tc.want)
			}
			if got := counted(operation); got != tc.class {
				t.Errorf("the request counts as %q, want %q", got, tc.class)
			}
		})
	}
}

// TestForwardedAnswerBreaksOff: an answer that breaks off on the leader is a
// failure of both replicas' spans.
func TestForwardedAnswerBreaksOff(t *testing.T) {
	leader, second, _ := tracedRig(t)
	leader.define(t)
	eve := leader.token(t, "eve", access.RoleViewer, "")
	follower, first, _ := leader.follow(t)
	leader.handlers["sources.list"] = func(w http.ResponseWriter, _ *request) error {
		w.WriteHeader(http.StatusOK)
		_ = http.NewResponseController(w).Flush()
		abort(w, errors.New("boom"))
		return nil
	}
	rec := httptest.NewRecorder()
	func() {
		defer func() {
			if err, ok := recover().(error); !ok || !errors.Is(err, http.ErrAbortHandler) {
				t.Errorf("the follower ends its answer with %v, want it broken off", err)
			}
		}()
		follower.ServeHTTP(rec, asked(t, http.MethodGet, "/api/v1/sources", eve, http.NoBody))
	}()
	want := tracing.RequestEnd{Status: http.StatusOK, Aborted: true}
	if outer, inner := first.one(t), second.one(t); outer.RequestEnd != want || inner.RequestEnd != want || outer.id != inner.id {
		t.Errorf("the spans end with %+v and %+v, want %+v", outer.RequestEnd, inner.RequestEnd, want)
	}
}

// record is one log record with the trace it was written in.
type record struct {
	message, err string
	trace        any
}

// journal is a log that keeps its records.
type journal struct {
	slog.Handler
	mu      sync.Mutex
	records []record
}

// Enabled implements slog.Handler.
func (*journal) Enabled(context.Context, slog.Level) bool { return true }

// Handle implements slog.Handler.
func (j *journal) Handle(ctx context.Context, r slog.Record) error {
	out := record{message: r.Message, trace: ctx.Value(inSpan{})}
	r.Attrs(func(a slog.Attr) bool {
		if a.Key == "error" {
			out.err = a.Value.String()
		}
		return true
	})
	j.mu.Lock()
	defer j.mu.Unlock()
	j.records = append(j.records, out)
	return nil
}

// TestFailureIsLoggedInItsTrace: the log names the error of a request that
// failed without a code, whose answer names only what the client may do,
// in the request's trace. A refusal is not logged.
func TestFailureIsLoggedInItsTrace(t *testing.T) {
	r, spans, _ := tracedRig(t)
	r.define(t)
	eve := r.token(t, "eve", access.RoleViewer, "")
	log := &journal{Handler: slog.DiscardHandler}
	r.o.Logger = slog.New(log)
	for _, tc := range []struct {
		name string
		err  error
		want []string
		end  tracing.RequestEnd
	}{
		{"a failure", errors.New("boom"), []string{"REST request failed: boom"}, tracing.RequestEnd{Status: http.StatusInternalServerError, Code: controlstore.CodeNoLeader}},
		{"a refusal", errcode.Errorf(access.CodeDenied, "boom"), nil, tracing.RequestEnd{Status: http.StatusForbidden, Code: access.CodeDenied}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			log.records = nil
			r.handlers["environments.list"] = func(http.ResponseWriter, *request) error { return tc.err }
			r.answered(t, asked(t, http.MethodGet, "/api/v1/environments", eve, http.NoBody))
			s := spans.one(t)
			if s.RequestEnd != tc.end {
				t.Errorf("the span ends with %+v, want %+v", s.RequestEnd, tc.end)
			}
			var got []string
			for _, l := range log.records {
				got = append(got, l.message+": "+l.err)
				if l.trace != s.id {
					t.Errorf("%q is logged in the trace %v, want %s", l.message, l.trace, s.id)
				}
			}
			if !slices.Equal(got, tc.want) {
				t.Errorf("the log says %q, want %q", got, tc.want)
			}
		})
	}
}
