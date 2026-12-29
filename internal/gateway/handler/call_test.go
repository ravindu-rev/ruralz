// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package handler

import (
	"bufio"
	"context"
	"errors"
	"io"
	"maps"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/ravindu-rev/ruralz/internal/errcode"
	"github.com/ravindu-rev/ruralz/internal/filter"
	"github.com/ravindu-rev/ruralz/internal/gateway/body"
	"github.com/ravindu-rev/ruralz/internal/gateway/handler/handlertest"
	"github.com/ravindu-rev/ruralz/internal/gateway/snapshot"
	"github.com/ravindu-rev/ruralz/internal/gateway/upstream"
	"github.com/ravindu-rev/ruralz/internal/phase"
	"github.com/ravindu-rev/ruralz/internal/telemetry/emit"
	"github.com/ravindu-rev/ruralz/pkg/config/v1alpha1"
)

// callRoute returns a grpc Route named r whose Calls Server is f.
func callRoute(f handlertest.ServerFunc, ps ...*snapshot.Policy) handlertest.Route {
	return handlertest.Route{Name: "r", Protocol: v1alpha1.UpstreamProtocolGRPC, Calls: f, Policies: ps}
}

// serveOne publishes a Route served by f and serves a POST with body.
func (k *kit) serveOne(f handlertest.ServerFunc, body string, ps ...*snapshot.Policy) result {
	k.t.Helper()
	k.publish(handlertest.Spec{Routes: []handlertest.Route{callRoute(f, ps...)}})
	return k.do(httptest.NewRequestWithContext(k.t.Context(), http.MethodPost, "http://api.example/pkg.Service/Method", strings.NewReader(body)))
}

// ended ends every pinned request with the Drain deadline.
func (k *kit) ended(ctx context.Context) {
	k.t.Helper()
	if _, err := k.holder.EndAll(context.WithoutCancel(ctx), snapshot.EndDrain); err != nil {
		k.t.Errorf("EndAll: %v", err)
	}
}

// TestCallExchange checks a Server that answers a call as an ordinary HTTP
// exchange: the request Phases run where it calls them, the legs get the
// Forwarder's input without what belongs to HTTP exchanges, the response
// Phases run on what the leg returned, and the request ends with its record
// and metrics as any other.
func TestCallExchange(t *testing.T) {
	k := newKit(t)
	var phases []string
	var out snapshot.Outbound
	res := k.serveOne(func(ctx context.Context, c snapshot.Call) {
		for _, ph := range []phase.Phase{phase.OnRequestHeaders, phase.OnRoute} {
			if gen := c.Phase(ctx, ph); gen != nil {
				t.Errorf("Phase(%s) = %+v, want nil", ph, gen)
			}
		}
		out = *c.Outbound()
		u := textResp(http.StatusCreated, "made")
		u.Upstream, u.Endpoint, u.Attempts = "orders", "10.0.0.1:80", 2
		r, live := c.Respond(ctx, u)
		if !live || r.Status != http.StatusCreated || r.Header.Get("X-Resp") != "1" || r.Generated {
			t.Errorf("Respond = %+v, %t, want the leg's 201 with onResponse's X-Resp", r, live)
		}
		c.Answer(ctx)
		c.Answer(ctx) // nothing more to answer
	}, "",
		handlertest.Policy("log", phase.ClassAuth, v1alpha1.PolicyTypeAuthJWT, phaseLog(&phases, "log"), phase.OnRequestHeaders, phase.OnRequestBody, phase.OnRoute, phase.OnResponse, phase.OnLog),
		handlertest.Policy("hdr", phase.ClassTransform, v1alpha1.PolicyTypeHeaders, respHeader(), phase.OnResponse),
	)
	if res.Code != http.StatusCreated || res.Body.String() != "made" || res.Header().Get("X-Resp") != "1" || res.Header().Get("Date") == "" {
		t.Fatalf("response = %d %q %v, want 201 made with X-Resp and Date", res.Code, res.Body.String(), res.Header())
	}
	if want := []string{"log onRequestHeaders", "log onRoute", "log onResponse", "log onLog"}; !slices.Equal(phases, want) {
		t.Errorf("Phases ran = %v, want %v", phases, want)
	}
	if out.Hooks == nil || out.Trace == nil || out.Excluder == nil || out.Reached == nil || out.Via != "1.1 ruralz" || !out.Deadline.Equal(epoch().Add(handlertest.DefaultTimeout)) {
		t.Errorf("Outbound = %+v, want the hooks, trace, timer, Via and Route deadline of a Forwarder", out)
	}
	if out.Hints != nil || out.Mirror != nil || out.Trailer != nil {
		t.Errorf("Outbound carries Hints %v, Mirror %v, Trailer %v, want none", out.Hints, out.Mirror, out.Trailer)
	}
	if rec := k.record(); rec.Status != http.StatusCreated || rec.Upstream != "orders" || rec.Endpoint != "10.0.0.1:80" || rec.Attempts != 2 || rec.ResponseBytes != 4 {
		t.Errorf("record = %+v, want 201 from orders 10.0.0.1:80 in 2 attempts, 4 bytes", rec)
	}
	if ev := k.plan.ListenerHandles(handlertest.ListenerName).Requests.Events(); len(ev) != 1 || ev[0].Status != http.StatusCreated || ev[0].Origin != emit.OriginUpstream {
		t.Errorf("listener requests = %+v, want one 201 from the Upstream", ev)
	}
}

// TestCallMirrors checks which exchanges of a Server go to the mirrors of their Route: a
// unary call, whose message the mirror gets, and neither a stream nor a session. A Route
// without mirrors offers nothing, nor does a Node that runs none.
func TestCallMirrors(t *testing.T) {
	call := func(t *testing.T, ctx context.Context, c snapshot.Call) {
		if gen, live := c.GateMessage(ctx, &snapshot.Message{Forms: quotes(false), Body: strings.NewReader("pen"), Length: -1}); gen != nil || !live {
			t.Errorf("GateMessage = %+v, %t, want the message", gen, live)
		}
	}
	session := func(t *testing.T, _ context.Context, c snapshot.Call) {
		if err := c.LongLived(snapshot.LongLived{}); err != nil {
			t.Errorf("LongLived: %v", err)
		}
	}
	for _, tt := range []struct {
		name string
		kind func(*testing.T, context.Context, snapshot.Call)
		// bare is a Route without mirrors, and idle a Node that runs none.
		bare, idle bool
		want       []string
	}{
		{name: "a unary call", kind: call, want: []string{"pen"}},
		{name: "a stream or a session", kind: session},
		{name: "a Route without mirrors", kind: call, bare: true},
		{name: "a Node that runs none", kind: call, idle: true},
	} {
		t.Run(tt.name, func(t *testing.T) {
			k := newKit(t, func(o *kitOptions) { o.mirrors = !tt.idle })
			legs := newMirrorLegs()
			close(legs.release)
			rt := callRoute(func(ctx context.Context, c snapshot.Call) {
				tt.kind(t, ctx, c)
				if o := c.Outbound(); o.Mirror != nil {
					b, err := o.Body.Open()
					if err != nil {
						t.Errorf("Open: %v", err)
						return
					}
					o.Mirror.MirrorAttempt(&http.Request{Method: http.MethodPost, URL: &url.URL{Path: "/pkg.Service/Method"}, Header: http.Header{}, Body: b, ContentLength: -1})
				}
				c.Respond(ctx, textResp(http.StatusOK, "ok"))
				c.Answer(ctx)
			})
			if !tt.bare {
				rt.Mirrors = []*snapshot.Mirror{routeMirror(k, "r")}
			}
			s := k.publish(handlertest.Spec{MirrorLegs: legs, Routes: []handlertest.Route{rt}})
			if res := k.do(httptest.NewRequestWithContext(t.Context(), http.MethodPost, "http://api.example/pkg.Service/Method", nil)); res.Code != http.StatusOK {
				t.Errorf("status = %d, want 200", res.Code)
			}
			waitUntil(t, "the end of the mirrors", func() bool { return pins(s) == 0 })
			legs.mu.Lock()
			defer legs.mu.Unlock()
			var got []string
			for _, c := range legs.copies {
				b, err := io.ReadAll(c.Request.Body)
				if err != nil {
					t.Errorf("the copy of the message: %v", err)
				}
				got = append(got, string(b))
			}
			if !slices.Equal(got, tt.want) {
				t.Errorf("the mirror got %q, want %q", got, tt.want)
			}
		})
	}
}

// TestCallRefuse checks the refusals a Server answers: a Filter's
// short-circuit, a Problem of its own and a failed leg, each through
// onResponse, as a problem document with its code and in the record.
func TestCallRefuse(t *testing.T) {
	deny := filterFunc(func(_ context.Context, p phase.Phase, _ filter.Exchange) filter.Result {
		if p == phase.OnRequestHeaders {
			return filter.Reply(&filter.Response{Status: http.StatusUnauthorized, Code: "RZ-AUTH-001"})
		}
		return filter.Next()
	})
	refuse := func(t *testing.T, ctx context.Context, c snapshot.Call, gen *filter.Response) {
		t.Helper()
		if gen == nil {
			t.Fatal("no response to refuse the request with")
		}
		code := gen.Code
		if r := c.Refuse(ctx, gen); !r.Generated || r.Code != code || r.Buffered {
			t.Errorf("Refuse = %+v, want the generated response of %s", r, code)
		}
	}
	tests := []struct {
		name   string
		serve  func(t *testing.T, ctx context.Context, c snapshot.Call)
		status int
		code   string
		origin int
	}{
		{"filter", func(t *testing.T, ctx context.Context, c snapshot.Call) {
			refuse(t, ctx, c, c.Phase(ctx, phase.OnRequestHeaders))
		}, http.StatusUnauthorized, "RZ-AUTH-001", emit.OriginNode},
		{"problem", func(t *testing.T, ctx context.Context, c snapshot.Call) {
			refuse(t, ctx, c, c.Problem(codeUpgradeRequired))
		}, http.StatusUpgradeRequired, codeUpgradeRequired, emit.OriginNode},
		{"failed leg", func(t *testing.T, ctx context.Context, c snapshot.Call) {
			if r, live := c.Fail(ctx, errUpstream("RZ-UP-005")); !live || r.Code != "RZ-UP-005" || !r.Generated {
				t.Errorf("Fail = %+v, %t, want the generated response of RZ-UP-005", r, live)
			}
		}, http.StatusServiceUnavailable, "RZ-UP-005", emit.OriginDependency},
		{"failed leg without a code", func(t *testing.T, ctx context.Context, c snapshot.Call) {
			if _, live := c.Fail(ctx, errors.New("boom")); !live {
				t.Error("Fail reports the client gone")
			}
		}, http.StatusInternalServerError, codeFault, emit.OriginNode},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			k := newKit(t)
			res := k.serveOne(func(ctx context.Context, c snapshot.Call) {
				tt.serve(t, ctx, c)
				c.Answer(ctx)
			}, "",
				handlertest.Policy("auth", phase.ClassAuth, v1alpha1.PolicyTypeAuthJWT, deny, phase.OnRequestHeaders),
				handlertest.Policy("hdr", phase.ClassTransform, v1alpha1.PolicyTypeHeaders, respHeader(), phase.OnResponse),
			)
			wantProblem(t, res, tt.status, tt.code)
			if res.Header().Get("X-Resp") != "1" {
				t.Error("onResponse did not run on the refusal")
			}
			if rec := k.record(); rec.Status != tt.status || rec.Code != tt.code {
				t.Errorf("record = %d %s, want %d %s", rec.Status, rec.Code, tt.status, tt.code)
			}
			if c := k.node.Responses.Codes(); !slices.Equal(c, []string{tt.code}) {
				t.Errorf("node responses = %v, want [%s]", c, tt.code)
			}
			if ev := k.plan.ListenerHandles(handlertest.ListenerName).Requests.Events(); len(ev) != 1 || ev[0].Status != tt.status || ev[0].Origin != tt.origin {
				t.Errorf("listener requests = %+v, want one %d of origin %d", ev, tt.status, tt.origin)
			}
		})
	}
}

// TestCallRespondFirst checks a Server that responds with the Node's own header section
// before the leg of its session, to know what the Policies make of it. The response
// Phases run on that, once: whatever the client gets after it has the fields that they
// left there beside its own, but the subprotocol of its own alone, which no error has.
// Only what an Upstream has sent itself is news to them. In between the exchange is about
// the request, and the record has the leg that came last.
func TestCallRespondFirst(t *testing.T) {
	own := func(endpoint string, attempts int, fields ...string) *snapshot.UpstreamResponse {
		h := http.Header{}
		for i := 0; i < len(fields); i += 2 {
			h.Add(fields[i], fields[i+1])
		}
		return &snapshot.UpstreamResponse{Status: http.StatusOK, Header: h, Upstream: "chat", Endpoint: endpoint, Attempts: attempts, Live: true}
	}
	respond := func(u func() *snapshot.UpstreamResponse) func(*testing.T, context.Context, snapshot.Call) snapshot.Reply {
		return func(t *testing.T, ctx context.Context, c snapshot.Call) snapshot.Reply {
			r, live := c.Respond(ctx, u())
			if !live {
				t.Error("the client is reported as gone")
			}
			return r
		}
	}
	denied := func() *filter.Response {
		return &filter.Response{Status: http.StatusForbidden, Code: "RZ-RT-008", Header: http.Header{"X-First": {"its own"}}}
	}
	for _, tt := range []struct {
		name string
		then func(*testing.T, context.Context, snapshot.Call) snapshot.Reply
		// status and code are those of the reply, and header what it has beside the
		// fields of a problem document.
		status int
		code   string
		header http.Header
		// ran is how often the response Phases run, and endpoint and attempts are
		// those of the record.
		ran      int
		endpoint string
		attempts int
	}{
		{
			name:   "its session",
			then:   respond(func() *snapshot.UpstreamResponse { return own("10.0.0.2:80", 1, "X-Place", "2") }),
			status: http.StatusOK, ran: 1, endpoint: "10.0.0.2:80", attempts: 1,
			header: http.Header{"X-First": {"1"}, "X-Place": {"2"}, "X-Resp": {"1"}},
		},
		{
			name: "its session with a subprotocol of its own",
			then: respond(func() *snapshot.UpstreamResponse {
				return own("10.0.0.2:80", 1, "Sec-Websocket-Protocol", "chat.v2")
			}),
			status: http.StatusOK, ran: 1, endpoint: "10.0.0.2:80", attempts: 1,
			header: http.Header{"X-First": {"1"}, "X-Resp": {"1"}, "Sec-Websocket-Protocol": {"chat.v2"}},
		},
		{
			name: "a leg that failed",
			then: func(t *testing.T, ctx context.Context, c snapshot.Call) snapshot.Reply {
				r, live := c.Fail(ctx, &upstream.LegError{Upstream: "chat", Attempts: 2, Err: errUpstream("RZ-UP-001")})
				if !live {
					t.Error("the client is reported as gone")
				}
				return r
			},
			status: http.StatusBadGateway, code: "RZ-UP-001", ran: 1, attempts: 2,
			header: http.Header{"X-First": {"1"}, "X-Resp": {"1"}},
		},
		{
			name: "a refusal",
			then: func(_ *testing.T, ctx context.Context, c snapshot.Call) snapshot.Reply {
				return c.Refuse(ctx, denied())
			},
			status: http.StatusForbidden, code: "RZ-RT-008", ran: 1, endpoint: "10.0.0.1:80",
			header: http.Header{"X-First": {"its own"}, "X-Resp": {"1"}},
		},
		{
			name: "what a Policy of the leg answers",
			then: respond(func() *snapshot.UpstreamResponse {
				return &snapshot.UpstreamResponse{Upstream: "chat", Generated: denied()}
			}),
			status: http.StatusForbidden, code: "RZ-RT-008", ran: 1,
			header: http.Header{"X-First": {"its own"}, "X-Resp": {"1"}},
		},
		{
			name: "what an Upstream has sent",
			then: respond(func() *snapshot.UpstreamResponse {
				return &snapshot.UpstreamResponse{Status: http.StatusOK, Header: http.Header{"X-Up": {"1"}}, Upstream: "chat", Endpoint: "10.0.0.3:80", Attempts: 1, Body: http.NoBody}
			}),
			status: http.StatusOK, ran: 2, endpoint: "10.0.0.3:80", attempts: 1,
			header: http.Header{"X-Up": {"1"}, "X-Resp": {"2"}},
		},
	} {
		t.Run(tt.name, func(t *testing.T) {
			k, ran := newKit(t), 0
			count := filterFunc(func(_ context.Context, _ phase.Phase, x filter.Exchange) filter.Result {
				ran++
				x.Message().Header().Set("X-Resp", strconv.Itoa(ran))
				return filter.Next()
			})
			res := k.serveOne(func(ctx context.Context, c snapshot.Call) {
				r, live := c.Respond(ctx, own("10.0.0.1:80", 0, "X-First", "1", "Sec-Websocket-Protocol", "chat"))
				if !live || r.Header.Get("X-Resp") != "1" || r.Header.Get("X-First") != "1" {
					t.Errorf("the first Respond = %+v, %t, want its fields with that of onResponse", r, live)
				}
				if path := c.Exchange().Message().Path(); path != "/pkg.Service/Method" {
					t.Errorf("the message between the two is %q, want the request", path)
				}
				r = tt.then(t, ctx, c)
				got := maps.Clone(r.Header)
				for _, name := range []string{"Content-Type", "Cache-Control", "Content-Length"} {
					delete(got, name)
				}
				if r.Status != tt.status || r.Code != tt.code || !maps.EqualFunc(got, tt.header, slices.Equal[[]string]) {
					t.Errorf("the reply is %d %s with %v, want %d %s with %v", r.Status, r.Code, got, tt.status, tt.code, tt.header)
				}
				c.Answer(ctx)
			}, "", handlertest.Policy("count", phase.ClassTransform, v1alpha1.PolicyTypeHeaders, count, phase.OnResponse))
			if res.Code != tt.status || ran != tt.ran {
				t.Errorf("answered %d after %d runs of onResponse, want %d after %d", res.Code, ran, tt.status, tt.ran)
			}
			if rec := k.record(); rec.Status != tt.status || rec.Code != tt.code || rec.Upstream != "chat" || rec.Endpoint != tt.endpoint || rec.Attempts != tt.attempts {
				t.Errorf("record = %+v, want %d %s of chat at %q after %d attempts", rec, tt.status, tt.code, tt.endpoint, tt.attempts)
			}
		})
	}
}

// TestCallCommit checks a Server that writes the response in its own
// framing: Commit puts the reply's fields with the Node's in the writer's
// header map and fixes the status, code and origin the metrics count, the
// framing's own status goes on the wire, and the record and /tap report how
// the exchange ended.
func TestCallCommit(t *testing.T) {
	k := newKit(t)
	tap := subscribe(t, k)
	limit := filterFunc(func(_ context.Context, _ phase.Phase, x filter.Exchange) filter.Result {
		x.AddRateLimitField(filter.RateLimitField{Name: "per-minute", Q: 10, W: 60, R: 0, T: 30, Known: true, Denied: true})
		return filter.Reply(&filter.Response{Status: http.StatusTooManyRequests, Code: "RZ-RL-001"})
	})
	res := k.serveOne(func(ctx context.Context, c snapshot.Call) {
		if _, err := io.ReadAll(c.Request(ctx).Body); err != nil {
			t.Errorf("read the request body: %v", err)
		}
		r := c.Refuse(ctx, c.Phase(ctx, phase.OnRequestHeaders))
		if end := c.Commit(r); end != "" {
			t.Errorf("Commit = %s, want none", end)
		}
		if end := c.Commit(snapshot.Reply{Status: http.StatusTeapot}); end != "" {
			t.Errorf("second Commit = %s, want none", end)
		}
		w := c.Writer()
		w.Header().Set("Content-Type", "application/grpc")
		w.WriteHeader(http.StatusOK)
		w.WriteHeader(http.StatusTeapot) // the first final header section stands
		if _, err := w.Write([]byte("frame")); err != nil {
			t.Errorf("Write: %v", err)
		}
		c.Count(3, 2)
		c.End(8, "")
	}, "request", handlertest.Policy("rl", phase.ClassAdmission, v1alpha1.PolicyTypeRateLimit, limit, phase.OnRequestHeaders))
	if res.Code != http.StatusOK || res.Body.String() != "frame" || res.Header().Get("Content-Type") != "application/grpc" {
		t.Fatalf("response = %d %q %v, want the Server's framing", res.Code, res.Body.String(), res.Header())
	}
	if d := res.Header().Get("Date"); d != epoch().Format(http.TimeFormat) {
		t.Errorf("Date = %q, want the Node's", d)
	}
	if res.Header().Get("RateLimit") == "" || res.Header().Get("RateLimit-Policy") == "" {
		t.Errorf("header = %v, want the applied limits", res.Header())
	}
	rec := k.record()
	if rec.Status != 8 || rec.Code != "RZ-RL-001" || rec.RequestBytes != 7+3 || rec.ResponseBytes != 5+2 {
		t.Errorf("record = status %d code %s bytes %d/%d, want 8 RZ-RL-001 10/7", rec.Status, rec.Code, rec.RequestBytes, rec.ResponseBytes)
	}
	if s := k.plan.RouteHandles("r").Requests.Statuses(); !slices.Equal(s, []int{http.StatusTooManyRequests}) {
		t.Errorf("route requests = %v, want the committed [429]", s)
	}
	lh := k.plan.ListenerHandles(handlertest.ListenerName)
	if q, p := lh.RequestBody.Values(), lh.ResponseBody.Values(); !slices.Equal(q, []uint64{10}) || !slices.Equal(p, []uint64{7}) {
		t.Errorf("body sizes = %v and %v, want [10] and [7]", q, p)
	}
	if spans := k.tracer.Spans("server"); len(spans) != 1 {
		t.Fatalf("server spans = %d, want 1", len(spans))
	} else if _, status, code := spans[0].Done(); status != http.StatusTooManyRequests || code != "RZ-RL-001" {
		t.Errorf("server span = %d %s, want 429 RZ-RL-001", status, code)
	}
	<-tap.lines
	if line := tap.String(); !strings.Contains(line, `"status":8`) || !strings.Contains(line, `"code":"RZ-RL-001"`) {
		t.Errorf("tap line %s lacks status 8 and code RZ-RL-001", line)
	}
}

// TestCallEndCode checks the code End records: one that ended a committed
// exchange, such as a chunk over the cap, in the record and not as a
// response of the Node.
func TestCallEndCode(t *testing.T) {
	k := newKit(t)
	k.serveOne(func(ctx context.Context, c snapshot.Call) {
		r, _ := c.Respond(ctx, textResp(http.StatusOK, ""))
		c.Commit(r)
		c.Writer().WriteHeader(http.StatusOK)
		c.End(8, "RZ-RT-013")
	}, "")
	if rec := k.record(); rec.Status != 8 || rec.Code != "RZ-RT-013" {
		t.Errorf("record = %d %s, want 8 RZ-RT-013", rec.Status, rec.Code)
	}
	if c := k.node.Responses.Codes(); len(c) != 0 {
		t.Errorf("node responses = %v, want none", c)
	}
}

// TestCallCommitAfterEnd checks a request the ending protocol ended before
// its Server committed: Commit returns the end code with only the Node's
// fields in the header map, and the record holds that code at 503.
func TestCallCommitAfterEnd(t *testing.T) {
	k := newKit(t)
	k.serveOne(func(ctx context.Context, c snapshot.Call) {
		r, _ := c.Respond(ctx, &snapshot.UpstreamResponse{Status: http.StatusOK, Header: http.Header{"X-Up": {"1"}}, Body: http.NoBody})
		if e := c.Ended(); e != "" {
			t.Errorf("Ended = %s before the end, want none", e)
		}
		k.ended(ctx)
		<-ctx.Done()
		if e := c.Ended(); e != codeDrain {
			t.Errorf("Ended = %q, want RZ-RT-016", e)
		}
		if end := c.Commit(r); end != codeDrain {
			t.Errorf("Commit = %q, want RZ-RT-016", end)
		}
		h := c.Writer().Header()
		if h.Get("X-Up") != "" || h.Get("Date") == "" {
			t.Errorf("header map = %v, want the Node's fields alone", h)
		}
		c.Writer().WriteHeader(http.StatusOK)
		c.End(14, "")
	}, "")
	if rec := k.record(); rec.Status != 14 || rec.Code != codeDrain {
		t.Errorf("record = %d %s, want 14 RZ-RT-016", rec.Status, rec.Code)
	}
	if s := k.plan.RouteHandles("r").Requests.Statuses(); !slices.Equal(s, []int{http.StatusServiceUnavailable}) {
		t.Errorf("route requests = %v, want [503]", s)
	}
}

// TestCallEndedAfterCommit checks a committed exchange the ending protocol
// ends: its record holds the end code.
func TestCallEndedAfterCommit(t *testing.T) {
	k := newKit(t)
	k.serveOne(func(ctx context.Context, c snapshot.Call) {
		r, _ := c.Respond(ctx, textResp(http.StatusOK, ""))
		c.Commit(r)
		c.Writer().WriteHeader(http.StatusOK)
		k.ended(ctx)
		<-ctx.Done()
	}, "")
	if rec := k.record(); rec.Status != http.StatusOK || rec.Code != codeDrain {
		t.Errorf("record = %d %s, want 200 RZ-RT-016", rec.Status, rec.Code)
	}
}

// TestCallImplicitCommit checks what a protocol library answers without
// Commit: a Node response with that status, the Node's Date and no code. A
// write or a flush commits a 200, and an interim response commits nothing.
func TestCallImplicitCommit(t *testing.T) {
	tests := []struct {
		name   string
		write  func(w http.ResponseWriter)
		status int
	}{
		{"header section", func(w http.ResponseWriter) { w.WriteHeader(http.StatusUnsupportedMediaType) }, http.StatusUnsupportedMediaType},
		{"write", func(w http.ResponseWriter) { _, _ = w.Write([]byte("x")) }, http.StatusOK},
		{"flush", func(w http.ResponseWriter) {
			if f, ok := w.(http.Flusher); ok {
				f.Flush()
			}
		}, http.StatusOK},
		{"flush through a controller", func(w http.ResponseWriter) { _ = http.NewResponseController(w).Flush() }, http.StatusOK},
		{"interim response first", func(w http.ResponseWriter) {
			w.WriteHeader(http.StatusProcessing)
			w.WriteHeader(http.StatusNotFound)
		}, http.StatusNotFound},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			k := newKit(t)
			w := &hintWriter{ResponseRecorder: httptest.NewRecorder()}
			k.publish(handlertest.Spec{Routes: []handlertest.Route{callRoute(func(_ context.Context, c snapshot.Call) { tt.write(c.Writer()) })}})
			k.h.ServeHTTP(w, httptest.NewRequestWithContext(t.Context(), http.MethodPost, "/", nil))
			if last := w.codes[len(w.codes)-1]; last != tt.status {
				t.Errorf("statuses written = %v, want %d last", w.codes, tt.status)
			}
			if d := w.Header().Get("Date"); d != epoch().Format(http.TimeFormat) {
				t.Errorf("Date = %q, want the Node's", d)
			}
			if rec := k.record(); rec.Status != tt.status || rec.Code != "" {
				t.Errorf("record = %d %q, want %d without a code", rec.Status, rec.Code, tt.status)
			}
			if ev := k.plan.ListenerHandles(handlertest.ListenerName).Requests.Events(); len(ev) != 1 || ev[0].Status != tt.status || ev[0].Origin != emit.OriginNode {
				t.Errorf("listener requests = %+v, want one %d from the Node", ev, tt.status)
			}
		})
	}
}

// TestCallWithoutAnswer checks a Server that leaves without an answer: 500
// RZ-RT-025 with a problem document, the end code when the ending protocol
// ended the request, and an abort when the client went away or the Server
// aborted.
func TestCallWithoutAnswer(t *testing.T) {
	t.Run("silent", func(t *testing.T) {
		k := newKit(t)
		wantProblem(t, k.serveOne(func(context.Context, snapshot.Call) {}, ""), http.StatusInternalServerError, codeFault)
		if rec := k.record(); rec.Status != http.StatusInternalServerError || rec.Code != codeFault {
			t.Errorf("record = %d %s, want 500 RZ-RT-025", rec.Status, rec.Code)
		}
	})
	t.Run("ended", func(t *testing.T) {
		k := newKit(t)
		wantProblem(t, k.serveOne(func(ctx context.Context, _ snapshot.Call) {
			k.ended(ctx)
			<-ctx.Done()
		}, ""), http.StatusServiceUnavailable, codeDrain)
	})
	t.Run("client gone", func(t *testing.T) {
		k := newKit(t)
		ctx, cancel := context.WithCancel(context.Background())
		k.publish(handlertest.Spec{Routes: []handlertest.Route{callRoute(func(ctx context.Context, _ snapshot.Call) {
			cancel()
			<-ctx.Done()
		})}})
		res := k.do(httptest.NewRequestWithContext(ctx, http.MethodPost, "/", nil))
		if !res.aborted || res.Body.Len() != 0 {
			t.Errorf("aborted %t, body %q, want an abort writing nothing", res.aborted, res.Body.String())
		}
		if rec := k.record(); rec.Status != 0 {
			t.Errorf("record status = %d, want 0", rec.Status)
		}
	})
	t.Run("aborted", func(t *testing.T) {
		k := newKit(t)
		res := k.serveOne(func(ctx context.Context, c snapshot.Call) {
			c.End(1, "") // only a committed exchange has a status of its own
			c.Abort()
			if r := c.Refuse(ctx, c.Problem(codeFault)); r.Status != 0 {
				t.Errorf("Refuse after Abort = %+v, want nothing", r)
			}
		}, "")
		if !res.aborted || res.Body.Len() != 0 || k.units.InUse() != 0 {
			t.Errorf("aborted %t, body %q, units %d, want an abort writing nothing and no unit held", res.aborted, res.Body.String(), k.units.InUse())
		}
		if rec := k.record(); rec.Status != 0 {
			t.Errorf("record status = %d, want 0", rec.Status)
		}
	})
}

// TestCallClientGone checks what the leg outcomes report once the client
// went away: nothing is left to answer, and the request aborts.
func TestCallClientGone(t *testing.T) {
	for name, leave := range map[string]func(ctx context.Context, c snapshot.Call) bool{
		"failed leg": func(ctx context.Context, c snapshot.Call) bool {
			_, live := c.Fail(ctx, errcode.Wrap("RZ-UP-003", ctx.Err()))
			return live
		},
		"failed response gate": func(ctx context.Context, c snapshot.Call) bool {
			_, live := c.Respond(ctx, &snapshot.UpstreamResponse{Status: http.StatusOK, Header: http.Header{}, Body: &errReader{err: context.Canceled}})
			return live
		},
	} {
		t.Run(name, func(t *testing.T) {
			k := newKit(t)
			ctx, cancel := context.WithCancel(context.Background())
			rt := callRoute(func(ctx context.Context, c snapshot.Call) {
				cancel()
				<-ctx.Done()
				if leave(ctx, c) {
					t.Error("the outcome reports a client to answer")
				}
			})
			rt.Body = snapshot.BodyNeeds{ResponseGate: true}
			k.publish(handlertest.Spec{Routes: []handlertest.Route{rt}})
			if res := k.do(httptest.NewRequestWithContext(ctx, http.MethodPost, "/", nil)); !res.aborted {
				t.Error("the request did not abort")
			}
		})
	}
}

// TestCallResponseGate checks a Route that gates its response: Respond
// returns the whole body, and one over limits.maxResponseBodyBytes answers
// 502 RZ-UP-010 in the leg's place.
func TestCallResponseGate(t *testing.T) {
	for _, tt := range []struct {
		body string
		want snapshot.Reply
	}{
		{"1234", snapshot.Reply{Status: http.StatusOK, Buffered: true, Body: []byte("1234")}},
		{"12345", snapshot.Reply{Status: http.StatusBadGateway, Generated: true, Code: "RZ-UP-010"}},
	} {
		k := newKit(t)
		up := newTracked(tt.body)
		rt := callRoute(func(ctx context.Context, c snapshot.Call) {
			r, live := c.Respond(ctx, &snapshot.UpstreamResponse{Status: http.StatusOK, Header: http.Header{}, Body: up})
			if !live || r.Status != tt.want.Status || r.Generated != tt.want.Generated || r.Code != tt.want.Code || r.Buffered != tt.want.Buffered || string(r.Body) != string(tt.want.Body) {
				t.Errorf("Respond of %q = %+v, %t, want %+v", tt.body, r, live, tt.want)
			}
			c.Answer(ctx)
		})
		rt.Body = snapshot.BodyNeeds{ResponseGate: true}
		k.publish(handlertest.Spec{Limits: snapshot.Limits{MaxResponseBodyBytes: 4}, Routes: []handlertest.Route{rt}})
		if res := k.get("/"); res.Code != tt.want.Status {
			t.Errorf("status of a %d-byte body = %d, want %d", len(tt.body), res.Code, tt.want.Status)
		}
		if !up.closed {
			t.Errorf("the Upstream body of %q was not closed", tt.body)
		}
	}
}

// TestCallRequest checks the client request a Server hands to its protocol
// library: the header fields as the Phases left them, with the Connection
// field admission took out, in a map of its own, under the given context.
func TestCallRequest(t *testing.T) {
	k := newKit(t)
	type key struct{}
	edit := filterFunc(func(_ context.Context, _ phase.Phase, x filter.Exchange) filter.Result {
		x.Message().Header().Set("X-Added", "1")
		x.Message().Header().Del("X-Removed")
		return filter.Next()
	})
	k.publish(handlertest.Spec{Routes: []handlertest.Route{{
		Name: "r", Protocol: v1alpha1.UpstreamProtocolWebSocket,
		Policies: []*snapshot.Policy{handlertest.Policy("edit", phase.ClassTransform, v1alpha1.PolicyTypeHeaders, edit, phase.OnRequestHeaders)},
		Upgrade: handlertest.ServerFunc(func(ctx context.Context, c snapshot.Call) {
			c.Phase(ctx, phase.OnRequestHeaders)
			r := c.Request(context.WithValue(ctx, key{}, "v"))
			if r.Context().Value(key{}) != "v" || r.Method != http.MethodGet || r.URL.Path != "/chat" {
				t.Errorf("Request = %s %s, want GET /chat under the given context", r.Method, r.URL.Path)
			}
			if h := r.Header; h.Get("X-Added") != "1" || h.Get("X-Removed") != "" || h.Get("X-Hop") != "" || h.Get("Connection") != "Upgrade, X-Hop" || h.Get("Upgrade") != "websocket" {
				t.Errorf("header = %v, want the Phases' edits, the hop-by-hop X-Hop gone and Connection as sent", h)
			}
			r.Header.Set("X-Added", "library")
			if v := c.Exchange().Vars().Request.Header.Get("X-Added"); v != "1" {
				t.Errorf("a library's edit reached the Filters: X-Added = %q", v)
			}
			c.Refuse(ctx, &filter.Response{Status: http.StatusNoContent})
			c.Answer(ctx)
		}),
	}}})
	r := httptest.NewRequestWithContext(t.Context(), http.MethodGet, "/chat", nil)
	for name, v := range map[string]string{"Connection": "Upgrade, X-Hop", "Upgrade": "websocket", "X-Hop": "1", "X-Removed": "1"} {
		r.Header.Set(name, v)
	}
	if res := k.do(r); res.Code != http.StatusNoContent {
		t.Errorf("status = %d, want 204", res.Code)
	}
}

// TestCallGateBody checks the one message of a unary call: onRequestBody
// Policies read and rewrite it, the legs get what they left, and one over
// limits.maxRequestBodyBytes or the buffer budget refuses the request.
func TestCallGateBody(t *testing.T) {
	rewrite := filterFunc(func(ctx context.Context, _ phase.Phase, x filter.Exchange) filter.Result {
		b, err := x.Message().Body(ctx)
		if err != nil {
			return filter.Undecided("", err)
		}
		if err := x.Message().SetBody(ctx, []byte(strings.ToUpper(string(b)))); err != nil {
			return filter.Undecided("", err)
		}
		return filter.Next()
	})
	var sent string
	gate := func(ctx context.Context, c snapshot.Call) {
		if gen := c.GateBody(ctx, []byte("message")); gen != nil {
			c.Refuse(ctx, gen)
			c.Answer(ctx)
			return
		}
		if gen := c.Phase(ctx, phase.OnRequestBody); gen != nil {
			c.Refuse(ctx, gen)
			c.Answer(ctx)
			return
		}
		sent = string(c.Outbound().Body.Buffered())
		c.Respond(ctx, textResp(http.StatusOK, ""))
		c.Answer(ctx)
	}
	policy := func() *snapshot.Policy {
		return handlertest.Policy("t", phase.ClassTransform, v1alpha1.PolicyTypeTransformRequest, rewrite, phase.OnRequestBody)
	}
	t.Run("rewritten", func(t *testing.T) {
		k := newKit(t)
		if res := k.serveOne(gate, "", policy()); res.Code != http.StatusOK || sent != "MESSAGE" {
			t.Errorf("status %d, leg body %q, want 200 and MESSAGE", res.Code, sent)
		}
	})
	t.Run("over the limit", func(t *testing.T) {
		k := newKit(t)
		k.publish(handlertest.Spec{Limits: snapshot.Limits{MaxRequestBodyBytes: 6}, Routes: []handlertest.Route{callRoute(gate, policy())}})
		wantProblem(t, k.get("/"), http.StatusRequestEntityTooLarge, codeBodyTooLarge)
	})
	t.Run("over the budget", func(t *testing.T) {
		k := newKit(t)
		var spent body.Account
		spent.Bind(k.budget, body.Gate, 0)
		defer spent.ReleaseAll()
		for spent.Reserve(body.Increment) == nil { //nolint:revive // the loop spends what gates may take
		}
		wantProblem(t, k.serveOne(gate, "", policy()), http.StatusServiceUnavailable, "RZ-RT-004")
	})
}

// TestCallProtocolValue checks that what a Server decoded reaches the
// Filters of the later Phases.
func TestCallProtocolValue(t *testing.T) {
	k := newKit(t)
	var got any
	k.serveOne(func(ctx context.Context, c snapshot.Call) {
		c.SetProtocol("decoded")
		c.Phase(ctx, phase.OnRoute)
		c.Respond(ctx, textResp(http.StatusOK, ""))
		c.Answer(ctx)
	}, "", handlertest.Policy("p", phase.ClassTransform, v1alpha1.PolicyTypeHeaders, filterFunc(func(_ context.Context, _ phase.Phase, x filter.Exchange) filter.Result {
		got = x.Protocol()
		return filter.Next()
	}), phase.OnRoute))
	if got != "decoded" {
		t.Errorf("Protocol in onRoute = %v, want the Server's value", got)
	}
}

// clockIO is a client whose reads and writes each take a second on the kit's
// clock.
type clockIO struct {
	*httptest.ResponseRecorder
	k *kit
	r io.Reader
}

func (c *clockIO) Read(p []byte) (int, error) {
	c.k.clk.Advance(time.Second)
	return c.r.Read(p)
}

func (c *clockIO) Write(p []byte) (int, error) {
	c.k.clk.Advance(time.Second)
	return c.ResponseRecorder.Write(p)
}

func (c *clockIO) FlushError() error {
	c.k.clk.Advance(time.Second)
	return nil
}

// TestCallClientIO checks that a Server's reads, writes and flushes are
// client I/O, outside gateway-added time.
func TestCallClientIO(t *testing.T) {
	k := newKit(t)
	cio := &clockIO{ResponseRecorder: httptest.NewRecorder(), k: k, r: strings.NewReader("in")}
	k.publish(handlertest.Spec{Routes: []handlertest.Route{callRoute(func(ctx context.Context, c snapshot.Call) {
		if _, err := c.Request(ctx).Body.Read(make([]byte, 8)); err != nil {
			t.Errorf("Read: %v", err)
		}
		_, _ = c.Writer().Write([]byte("out"))
		_ = http.NewResponseController(c.Writer()).Flush()
	})}})
	k.h.ServeHTTP(cio, httptest.NewRequestWithContext(t.Context(), http.MethodPost, "/", cio))
	if rec := k.record(); rec.Duration != 3*time.Second || rec.GatewayDuration != 0 || rec.GatewayDurationSkipped {
		t.Errorf("record = duration %v, gateway duration %v, want 3s and 0", rec.Duration, rec.GatewayDuration)
	}
}

// TestCallPanic checks a Server that panics: 500 RZ-RT-025 before commit, an
// abort after it, with the pin and the in-flight unit released.
func TestCallPanic(t *testing.T) {
	k := newKit(t)
	snap := k.publish(handlertest.Spec{Routes: []handlertest.Route{callRoute(func(ctx context.Context, c snapshot.Call) {
		if c.Request(ctx).URL.Path == "/after" {
			c.Writer().WriteHeader(http.StatusOK)
		}
		panic("boom")
	})}})
	wantProblem(t, k.get("/before"), http.StatusInternalServerError, codeFault)
	if res := k.get("/after"); !res.aborted {
		t.Error("a panic after commit did not abort")
	}
	if pins(snap) != 0 || k.units.InUse() != 0 {
		t.Errorf("pins %d, units %d, want 0 and 0", pins(snap), k.units.InUse())
	}
}

// TestCallWriterOutlivesRequest checks a library that writes after its
// Server returned: the pooled state's next request is not committed by it.
func TestCallWriterOutlivesRequest(t *testing.T) {
	k := newKit(t)
	var late http.ResponseWriter
	k.publish(handlertest.Spec{Routes: []handlertest.Route{callRoute(func(ctx context.Context, c snapshot.Call) {
		if late == nil {
			late = c.Writer()
			c.Abort()
			return
		}
		late.WriteHeader(http.StatusTeapot)
		c.Refuse(ctx, c.Problem(codeUpgradeRequired))
		c.Answer(ctx)
	})}})
	if res := k.get("/"); !res.aborted {
		t.Fatal("the first request did not abort")
	}
	wantProblem(t, k.get("/"), http.StatusUpgradeRequired, codeUpgradeRequired)
}

// upgradeOver serves k over a real socket, sends a WebSocket upgrade on a new
// connection and returns that with a reader of what comes back.
func upgradeOver(t *testing.T, k *kit) (net.Conn, *bufio.Reader) {
	t.Helper()
	srv := httptest.NewServer(k.h)
	t.Cleanup(srv.Close)
	var d net.Dialer
	c, err := d.DialContext(t.Context(), "tcp", srv.Listener.Addr().String())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = c.Close() })
	if _, err := io.WriteString(c, "GET /chat HTTP/1.1\r\nHost: api.example\r\nConnection: Upgrade\r\nUpgrade: websocket\r\n\r\n"); err != nil {
		t.Fatal(err)
	}
	return c, bufio.NewReader(c)
}

// TestCallHijack checks a Server that takes the connection over: the
// committed 101 goes out, the ending protocol cancels the context and leaves
// the connection to the Server, which can still say goodbye, and the handler
// closes it once the Server returned and records the session.
func TestCallHijack(t *testing.T) {
	k := newKit(t, func(o *kitOptions) { o.start = beyondDeadlines() })
	k.publish(handlertest.Spec{Routes: []handlertest.Route{{
		Name: "r", Protocol: v1alpha1.UpstreamProtocolWebSocket,
		Upgrade: handlertest.ServerFunc(func(ctx context.Context, c snapshot.Call) {
			r, _ := c.Respond(ctx, &snapshot.UpstreamResponse{Status: http.StatusSwitchingProtocols, Header: http.Header{"X-Up": {"1"}}, Body: http.NoBody})
			c.Commit(r)
			w := c.Writer()
			w.Header().Set("Upgrade", "websocket")
			w.Header().Set("Connection", "Upgrade")
			w.WriteHeader(http.StatusSwitchingProtocols)
			conn, brw, err := http.NewResponseController(w).Hijack()
			if err != nil {
				t.Errorf("Hijack: %v", err)
				return
			}
			line, err := brw.ReadString('\n')
			if err != nil || line != "ping\n" {
				t.Errorf("read %q, %v from the client, want ping", line, err)
			}
			k.ended(ctx)
			<-ctx.Done()
			if _, err := io.WriteString(conn, "going away\n"); err != nil {
				t.Errorf("write after the ending protocol: %v", err)
			}
			c.Count(5, 11)
			c.End(1001, "")
		}),
	}}})
	c, br := upgradeOver(t, k)
	resp, err := http.ReadResponse(br, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode != http.StatusSwitchingProtocols || resp.Header.Get("X-Up") != "1" || resp.Header.Get("Date") == "" {
		t.Errorf("response = %d %v, want 101 with X-Up and Date", resp.StatusCode, resp.Header)
	}
	if _, err := io.WriteString(c, "ping\n"); err != nil {
		t.Fatal(err)
	}
	rest, err := io.ReadAll(br)
	if err != nil || string(rest) != "going away\n" {
		t.Errorf("the session sent %q, %v, want its goodbye and then the end of the connection", rest, err)
	}
	waitUntil(t, "the access record", func() bool { return len(k.alog.Records()) == 1 })
	if rec := k.record(); rec.Status != 1001 || rec.Code != codeDrain || rec.RequestBytes != 5 || rec.ResponseBytes != 11 {
		t.Errorf("record = status %d code %s bytes %d/%d, want 1001 RZ-RT-016 5/11", rec.Status, rec.Code, rec.RequestBytes, rec.ResponseBytes)
	}
	if s := k.plan.RouteHandles("r").Requests.Statuses(); !slices.Equal(s, []int{http.StatusSwitchingProtocols}) {
		t.Errorf("route requests = %v, want [101]", s)
	}
}

// TestCallHijackCommits checks a Hijack without a committed response: it
// counts as the 101 the Server writes itself, and a panic afterwards writes
// nothing into the session and closes its connection.
func TestCallHijackCommits(t *testing.T) {
	k := newKit(t, func(o *kitOptions) { o.start = beyondDeadlines() })
	k.publish(handlertest.Spec{Routes: []handlertest.Route{{
		Name: "r", Protocol: v1alpha1.UpstreamProtocolWebSocket,
		Upgrade: handlertest.ServerFunc(func(_ context.Context, c snapshot.Call) {
			conn, _, err := http.NewResponseController(c.Writer()).Hijack()
			if err != nil {
				t.Errorf("Hijack: %v", err)
				return
			}
			_, _ = io.WriteString(conn, "raw\n")
			panic("boom")
		}),
	}}})
	_, br := upgradeOver(t, k)
	if rest, err := io.ReadAll(br); err != nil || string(rest) != "raw\n" {
		t.Errorf("the session sent %q, %v, want raw and then the end of the connection", rest, err)
	}
}

// TestCallHijackRefused checks the connections a Server cannot take over: one
// net/http cannot hand over, and that of a request the ending protocol
// already ended.
func TestCallHijackRefused(t *testing.T) {
	k := newKit(t)
	hijack := func(c snapshot.Call) error {
		h, ok := c.Writer().(http.Hijacker)
		if !ok {
			return errors.New("the writer is no http.Hijacker")
		}
		_, _, err := h.Hijack()
		return err
	}
	k.serveOne(func(ctx context.Context, c snapshot.Call) {
		if err := hijack(c); !errors.Is(err, http.ErrNotSupported) {
			t.Errorf("Hijack over a writer without one = %v, want http.ErrNotSupported", err)
		}
		c.Refuse(ctx, c.Problem(codeWebSocket))
		c.Answer(ctx)
	}, "")
	if rec := k.record(); rec.Status != http.StatusBadRequest {
		t.Errorf("record status = %d, want 400: a refused Hijack commits nothing", rec.Status)
	}

	k = newKit(t, func(o *kitOptions) { o.start = beyondDeadlines() })
	k.publish(handlertest.Spec{Routes: []handlertest.Route{{
		Name: "r", Protocol: v1alpha1.UpstreamProtocolWebSocket,
		Upgrade: handlertest.ServerFunc(func(ctx context.Context, c snapshot.Call) {
			k.ended(ctx)
			<-ctx.Done()
			if code, _ := errcode.CodeOf(hijack(c)); code != codeDrain {
				t.Errorf("Hijack of an ended request = code %q, want RZ-RT-016", code)
			}
		}),
	}}})
	_, br := upgradeOver(t, k)
	resp, err := http.ReadResponse(br, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode != http.StatusServiceUnavailable {
		t.Errorf("status = %d, want 503", resp.StatusCode)
	}
}
