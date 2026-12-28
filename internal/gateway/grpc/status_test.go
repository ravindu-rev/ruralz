// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package grpc_test

import (
	"context"
	"errors"
	"fmt"
	"net"
	"net/http"
	"slices"
	"strings"
	"testing"
	"time"

	"connectrpc.com/connect"
	"google.golang.org/protobuf/types/known/durationpb"

	"github.com/ravindu-rev/ruralz/internal/errcode"
	"github.com/ravindu-rev/ruralz/internal/filter"
	"github.com/ravindu-rev/ruralz/internal/gateway/upstream/resilience"
	"github.com/ravindu-rev/ruralz/internal/phase"
	"github.com/ravindu-rev/ruralz/internal/problem"
	"github.com/ravindu-rev/ruralz/internal/testkit/mockgrpc"
)

// closedAddr returns an address on which nothing listens.
func closedAddr(tb testing.TB) string {
	tb.Helper()
	ln, err := (&net.ListenConfig{}).Listen(tb.Context(), "tcp", "127.0.0.1:0")
	if err != nil {
		tb.Fatal(err)
	}
	defer func() { _ = ln.Close() }()
	return ln.Addr().String()
}

// raws starts a server that speaks HTTP/2 as h does, until the test ends.
func raws(tb testing.TB, h http.HandlerFunc) string {
	tb.Helper()
	s, err := mockgrpc.StartRaw(context.Background(), nil, h)
	if err != nil {
		tb.Fatal(err)
	}
	tb.Cleanup(s.Close)
	return s.Addr()
}

// outcome is how a call ends that the Node or a Policy answers.
type outcome struct {
	// code is the RZ code, status that of gRPC and http the HTTP status of a unary
	// call in Connect.
	code   string
	status connect.Code
	http   int
}

// text is what the message of the status begins with.
func (o outcome) text() string {
	if errcode.Status(o.code) == 0 {
		// The code has no status of its own.
		return o.code + ": " + problem.Title(o.code, o.http)
	}
	return titled(o.code)
}

// titled returns the message of a status that stands for code: the code and the
// title of its problem document.
func titled(code string) string { return code + ": " + problem.Title(code, errcode.Status(code)) }

// TestStatusMapping: every outcome of Ruralz is a status of gRPC in each client
// protocol, with its RZ code in the message, for a unary call and for a stream
// (docs/architecture/07-multi-protocol.md "Status mapping"). A unary call in Connect
// has the HTTP status of that status. The access record holds the status of gRPC and
// the code.
func TestStatusMapping(t *testing.T) {
	const (
		once   = "  retries: {attempts: 0}\n"
		single = "  circuitBreaker: {maxConnections: 1, maxPendingRequests: 0}\n"
	)
	echo := serve(t, mockgrpc.Echo)
	hung := serve(t, func(c *mockgrpc.Call) error {
		<-c.Context().Done()
		return c.Context().Err()
	})
	undecided := func(context.Context, phase.Phase, filter.Exchange) filter.Result {
		return filter.Undecided("", errors.New("no idea"))
	}
	pen := item("pen", 2)
	for _, tc := range []struct {
		name string
		// route holds fields of the Route, upstream those of the Upstream at address,
		// and docs what they name. An address of "-" leaves the Upstream without
		// Endpoints of its own.
		route, upstream, address string
		docs                     []string
		// hook runs as the Policy hook in the Phase, with the fields of the Policy.
		hook   func(n *node) hook
		phase  phase.Phase
		policy string
		// path is the path called, "" for the method Put, and msg its message, "" for
		// a pen.
		path, msg string
		// before readies the Node for the call of path, and call makes one as it will
		// be made. passes is how much time of the Node passes once hung has the call.
		before func(t *testing.T, n *node, path string, call func())
		passes time.Duration
		// described tells that the Route needs descriptors of its method, and silent
		// that the call has no access record.
		described, silent bool
		unary             outcome
		// stream is how a stream ends where that differs.
		stream outcome
	}{
		{
			name: "authentication failed", route: attached("key"), docs: []string{policyDoc("key", "auth.api-key", "{header: x-api-key}", "")},
			unary: outcome{"RZ-AUTH-001", connect.CodeUnauthenticated, 401},
		},
		{
			name: "authentication undecided", route: attached("hook"), hook: func(*node) hook { return undecided }, phase: phase.OnRequestHeaders,
			policy: "  filterClass: auth\n",
			unary:  outcome{"RZ-AUTH-002", connect.CodeUnauthenticated, 401},
		},
		{
			name: "authorization denied", route: attached("rule"), docs: []string{policyDoc("rule", "authz.cel", `{rule: 'request.method == "GET"'}`, "")},
			unary: outcome{"RZ-AUTH-010", connect.CodePermissionDenied, 403},
		},
		{
			name: "authorization undecided", route: attached("rule"), docs: []string{policyDoc("rule", "authz.cel", `{rule: 'request.headers["x-none"] == "a"'}`, "")},
			unary: outcome{"RZ-AUTH-015", connect.CodePermissionDenied, 403},
		},
		{
			name: "Consumer quota missing", route: attached("quota"),
			docs: []string{
				policyDoc("quota", "quota", "{consumerQuota: daily}", ""),
				doc("Consumer", "acme", "  credentials: {basic: [{username: acme, hash: \"pbkdf2-sha256:p3QSJbD88BiOWUtS-PBuRA:s18LvDc4t_R93uVhQXgqaaBz1bwS7QkQFuZzsLHF95A\"}]}\n"+
					"  quotas: [{name: daily, unit: requests, limit: 5, window: 24h}]\n"),
			},
			unary: outcome{"RZ-RL-004", connect.CodePermissionDenied, 403},
		},
		{
			name: "rate limit", route: attached("limit"), docs: []string{policyDoc("limit", "ratelimit", `{limits: [{requests: 1, window: 1h}]}`, "")},
			before: func(_ *testing.T, _ *node, _ string, call func()) { call() },
			unary:  outcome{"RZ-RL-001", connect.CodeResourceExhausted, 429},
		},
		{
			name: "message over a limit", msg: item(strings.Repeat("p", 48<<10), 1),
			unary:  outcome{"RZ-RT-003", connect.CodeResourceExhausted, 429},
			stream: outcome{"RZ-RT-013", connect.CodeResourceExhausted, 0},
		},
		{
			name: "reply over a limit", upstream: once, address: serve(t, mockgrpc.Unary(func(*mockgrpc.Call, []byte) ([]byte, error) {
				return []byte(item(strings.Repeat("p", 48<<10), 1)), nil
			})).Addr(),
			unary:  outcome{"RZ-UP-010", connect.CodeResourceExhausted, 429},
			stream: outcome{"RZ-RT-013", connect.CodeResourceExhausted, 0},
		},
		{
			name: "Policy undecided", route: attached("mark"),
			docs:  []string{policyDoc("mark", "headers", `{request: {set: [{name: x-a, valueExpression: 'request.headers["x-none"]'}]}}`, "  failureMode: closed\n")},
			unary: outcome{"RZ-RT-011", connect.CodeUnavailable, 503},
		},
		{
			name: "Plugin undecided", route: attached("hook"), hook: func(*node) hook { return undecided }, phase: phase.OnRequestHeaders,
			policy: "  failureMode: closed\n",
			unary:  outcome{"RZ-PLG-001", connect.CodeUnavailable, 503},
		},
		{
			name: "response Policy undecided", route: attached("mark"),
			docs:  []string{policyDoc("mark", "headers", `{response: {set: [{name: x-a, valueExpression: 'response.headers["x-none"]'}]}}`, "  failureMode: closed\n")},
			unary: outcome{"RZ-RT-012", connect.CodeUnavailable, 503},
		},
		{
			name: "Node at capacity", silent: true,
			before: func(t *testing.T, n *node, _ string, _ func()) {
				if err := n.units.Acquire(n.units.Ceiling()); err != nil {
					t.Fatal(err)
				}
				t.Cleanup(func() { n.units.Release(n.units.Ceiling()) })
			},
			unary: outcome{"RZ-RT-005", connect.CodeUnavailable, 503},
		},
		{
			name: "breaker open", upstream: once, address: serve(t, func(*mockgrpc.Call) error { return mockgrpc.Status(uint32(connect.CodeUnavailable), "full") }).Addr(),
			before: func(_ *testing.T, _ *node, _ string, call func()) {
				for range resilience.BreakerMinimumLegs {
					call()
				}
			},
			unary: outcome{"RZ-UP-005", connect.CodeUnavailable, 503},
		},
		{
			name: "bulkhead full", upstream: once + single, address: hung.Addr(),
			before: func(t *testing.T, n *node, path string, _ func()) {
				ctx, cancel := context.WithCancel(t.Context())
				done, calls := make(chan struct{}), hung.Calls()
				go func() {
					defer close(done)
					n.plain(2).client(nativeGRPC).call(ctx, path, connect.StreamTypeUnary, nil, pen)
				}()
				t.Cleanup(func() {
					cancel()
					<-done
				})
				n.eventually("the Upstream to have a call", func() bool { return hung.Calls() > calls })
			},
			unary: outcome{"RZ-UP-006", connect.CodeUnavailable, 503},
		},
		{
			name: "no Endpoint", address: "-", upstream: "  discovery: {type: kubernetes, service: cart, namespace: shop, port: grpc}\n",
			unary: outcome{"RZ-UP-008", connect.CodeUnavailable, 503},
		},
		{
			name: "connect failed", address: closedAddr(t), upstream: once,
			unary: outcome{"RZ-UP-001", connect.CodeUnavailable, 503},
		},
		{
			name: "TLS failed", upstream: once + "  tls: {}\n",
			unary: outcome{"RZ-UP-002", connect.CodeUnavailable, 503},
		},
		{
			name: "reset", upstream: once, address: raws(t, func(http.ResponseWriter, *http.Request) { panic(http.ErrAbortHandler) }),
			unary: outcome{"RZ-UP-004", connect.CodeUnavailable, 503},
		},
		{
			name: "retries exhausted", address: closedAddr(t), upstream: "  retries: {attempts: 2}\n",
			unary: outcome{"RZ-UP-007", connect.CodeUnavailable, 503},
		},
		{
			name: "deadline", address: hung.Addr(), route: "  timeout: 10s\n", passes: 10 * time.Second,
			unary: outcome{"RZ-UP-003", connect.CodeDeadlineExceeded, 504},
		},
		{
			name: "deadline before the Upstream", route: "  timeout: 10s\n" + attached("hook"), phase: phase.OnRoute,
			hook: func(n *node) hook {
				return func(context.Context, phase.Phase, filter.Exchange) filter.Result {
					n.clk.Advance(time.Minute)
					return filter.Next()
				}
			},
			unary: outcome{"RZ-RT-007", connect.CodeDeadlineExceeded, 504},
		},
		{
			name: "no Route", path: "/shop.v1.Closed/Put",
			unary: outcome{"RZ-RT-001", connect.CodeUnimplemented, 501},
		},
		{
			name: "message of another type", route: attached("rule"), docs: []string{policyDoc("rule", "authz.cel", `{rule: 'request.body.count != 7'}`, "")},
			msg: "\x0a\x02\xff\xff", described: true,
			unary: outcome{"RZ-RT-029", connect.CodeInvalidArgument, 400},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			address := tc.address
			if address == "" {
				address = echo.Addr()
			}
			set := shopSet(t)
			// The Route dark serves the same methods of another service, whose
			// descriptors the Node lacks, so each call of it is a stream.
			b := bundle{gateway: "  limits: {maxRequestBodyBytes: 40Ki, maxResponseBodyBytes: 40Ki, maxChunkBytes: 32Ki}\n", files: map[string][]byte{shopFile: set}}
			ups := func(name, more string) string {
				if address == "-" {
					return doc("Upstream", name, "  protocol: grpc\n"+more+tc.upstream)
				}
				return upstreamDoc(name, more+tc.upstream, address)
			}
			if tc.described {
				b = b.with(ups("shop", described(set)), routeDoc("cart", "Put", "shop", tc.route))
			} else {
				b = b.with(ups("shop", described(set)), routeDoc("cart", "", "shop", tc.route),
					ups("dark", ""), strings.ReplaceAll(routeDoc("dark", "", "dark", tc.route), "shop.v1.Cart", "shop.v1.Dark"))
			}
			b = b.with(tc.docs...)
			msg := tc.msg
			if msg == "" {
				msg = pen
			}
			for _, unary := range []bool{true, false} {
				path, want := cartPut, tc.unary
				if !unary {
					if tc.described {
						break
					}
					path = "/shop.v1.Dark/Put"
					if tc.stream.code != "" {
						want = tc.stream
					}
				}
				if tc.path != "" {
					path = tc.path
				}
				for _, p := range every() {
					t.Run(fmt.Sprintf("%s unary %t", p, unary), func(t *testing.T) {
						b := b
						var n *node
						if tc.hook != nil {
							b = b.hooked("hook", tc.policy, func(ctx context.Context, ph phase.Phase, x filter.Exchange) filter.Result {
								return tc.hook(n)(ctx, ph, x)
							}, tc.phase)
						}
						n = newNode(t, b)
						short := p == connectRPC && unary
						body := enveloped(0, msg)
						if short {
							body = msg
						}
						call := func() *answer { return n.plain(2).post(t, path, p.media("proto", short), body, nil) }
						if tc.before != nil {
							tc.before(t, n, path, func() { call() })
						}
						var a *answer
						if tc.passes > 0 {
							calls, done := hung.Calls(), make(chan *answer, 1)
							go func() { done <- call() }()
							n.eventually("the Upstream to have the call", func() bool { return hung.Calls() > calls })
							n.clk.Advance(tc.passes)
							a = <-done
						} else {
							a = call()
						}
						code, message, msgs := a.ended(t, p, short)
						if text := want.text(); code != want.status || message != text && !strings.HasPrefix(message, text+": ") || len(msgs) > 0 {
							t.Errorf("the call ended with %v %q after %q, want %v %q", code, message, msgs, want.status, text)
						}
						status := http.StatusOK
						if short {
							status = want.http
						}
						if a.status != status {
							t.Errorf("the HTTP status is %d, want %d", a.status, status)
						}
						if tc.silent {
							if r := n.access.Records(); len(r) > 0 {
								t.Errorf("the call has an access record: %+v", r)
							}
							return
						}
						if tc.name == "bulkhead full" {
							n.records(1)
						} else {
							n.lastRecord()
						}
						r := n.access.Records()
						if last := r[len(r)-1]; last.Status != int(want.status) || last.Code != want.code || last.Protocol != "grpc" {
							t.Errorf("the access record has the status %d, the code %s and the protocol %s", last.Status, last.Code, last.Protocol)
						}
					})
				}
			}
		})
	}
}

// TestUpstreamStatus: the status of an Upstream reaches the client with its message,
// its details and its metadata as the Upstream gave them, in every protocol, for a
// unary call and for a stream, before a message and after one.
func TestUpstreamStatus(t *testing.T) {
	const message = "no more \u00fcnicorns: 100%"
	s := serve(t, func(c *mockgrpc.Call) error {
		m, err := c.Recv()
		if err != nil {
			return err
		}
		if err := c.SetHeader(map[string][]string{"shop": {"north"}}); err != nil {
			return err
		}
		c.SetTrailer(map[string][]string{"spent": {"3"}})
		var code uint32
		var after bool
		if _, err := fmt.Sscanf(c.Metadata["want"][0], "%d %t", &code, &after); err != nil {
			return err
		}
		if after {
			if err := c.Send(m); err != nil {
				return err
			}
		}
		return mockgrpc.Status(code, message, durationpb.New(1500*time.Millisecond))
	})
	n := newNode(t, cart(t, "", s.Addr()))
	pen := item("pen", 2)
	for _, w := range []wire{n.plain(1), n.plain(2), n.secure(3)} {
		for _, p := range every() {
			if p == nativeGRPC && w.major == 3 {
				continue
			}
			for code := connect.Code(1); code <= 16; code++ {
				for _, m := range []struct {
					name, path string
					kind       connect.StreamType
					after      bool
				}{
					{"unary", cartPut, connect.StreamTypeUnary, false},
					{"stream", cartWatch, connect.StreamTypeServer, false},
					{"stream after a message", cartWatch, connect.StreamTypeServer, true},
				} {
					t.Run(fmt.Sprintf("%s %s %v %s", w.name, p, code, m.name), func(t *testing.T) {
						r := w.client(p).call(within(t), m.path, m.kind, http.Header{"Want": {fmt.Sprintf("%d %t", code, m.after)}}, pen)
						if r.code != code || r.message != message {
							t.Fatalf("the call ended with %v, want %v %q", r, code, message)
						}
						if m.after != slices.Equal(r.msgs, []string{pen}) {
							t.Errorf("the messages are %q", r.msgs)
						}
						if len(r.details) != 1 {
							t.Fatalf("the status has %d details, want 1", len(r.details))
						}
						if v, err := r.details[0].Value(); err != nil {
							t.Error(err)
						} else if d, ok := v.(*durationpb.Duration); !ok || d.AsDuration() != 1500*time.Millisecond {
							t.Errorf("the detail is %v", v)
						}
						if v := r.trailer["Spent"]; !slices.Equal(v, []string{"3"}) {
							t.Errorf("the metadata of the error is %v, want that of the Upstream", r.trailer)
						}
					})
				}
			}
		}
	}
}
