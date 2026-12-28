// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package handler

import (
	"context"
	"crypto/tls"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/ravindu-rev/ruralz/internal/expr"
	"github.com/ravindu-rev/ruralz/internal/filter"
	"github.com/ravindu-rev/ruralz/internal/gateway/handler/handlertest"
	"github.com/ravindu-rev/ruralz/internal/gateway/snapshot"
	"github.com/ravindu-rev/ruralz/internal/gateway/stream"
	"github.com/ravindu-rev/ruralz/internal/phase"
	"github.com/ravindu-rev/ruralz/pkg/config/v1alpha1"
)

// apartRequest is a request that has something of a client in every place there
// is for it.
func apartRequest(t *testing.T) *http.Request {
	t.Helper()
	r := httptest.NewRequestWithContext(t.Context(), http.MethodPost, "https://api.example/v1/chat?room=7", strings.NewReader("hello"))
	r.TLS = &tls.ConnectionState{Version: tls.VersionTLS13}
	r.Header.Set("Traceparent", "00-0af7651916cd43dd8448eb211c80319c-b7ad6b7169203331-01")
	r.Header.Set("Authorization", "Bearer mine")
	r.Header.Set("X-Forwarded-For", "203.0.113.9")
	r.Header.Set("Cookie", "session=mine")
	return r
}

// TestCallApartHasNothingOfTheClient checks the exchange that a Server gets for a
// connection many clients share: the request that asks for it is only what waits.
func TestCallApartHasNothingOfTheClient(t *testing.T) {
	k := newKit(t)
	k.publish(handlertest.Spec{Routes: []handlertest.Route{callRoute(func(ctx context.Context, c snapshot.Call) {
		if gen := c.Phase(ctx, phase.OnRequestHeaders); gen != nil {
			t.Errorf("Phase = %+v, want nil", gen)
		}
		own := c.Outbound()
		a, err := c.Apart(ctx)
		if err != nil {
			t.Errorf("Apart: %v", err)
			return
		}
		defer a.Held.Close()
		defer a.Done()
		o, x := a.Out, a.Out.X
		if x.Method() != http.MethodGet || x.Path() != "/" || x.Received().RawQuery != "" || x.Message().Path() != "/" || x.Message().RawQuery() != "" {
			t.Errorf("request = %s %q?%q, want GET / without a query", x.Method(), x.Path(), x.Received().RawQuery)
		}
		if h := x.Header(); len(h) != 0 {
			t.Errorf("header = %v, want none", h)
		}
		if x.Identity() != nil || x.Vars().Consumer != nil || x.Vars().Auth != nil {
			t.Errorf("identity = %+v, consumer %v, want none", x.Identity(), x.Vars().Consumer)
		}
		if x.Source() != (filter.Source{}) || x.TLS() != nil || x.Host() != "" {
			t.Errorf("source = %+v, TLS %v, host %q, want none", x.Source(), x.TLS(), x.Host())
		}
		if r := x.Route(); r == nil || r.Name != "r" {
			t.Errorf("Route = %+v, want that of the request", r)
		}
		if n := o.Body.ContentLength(); n != 0 || o.Body.Buffered() != nil {
			t.Errorf("body = %d bytes, gated %q, want none", n, o.Body.Buffered())
		}
		if !own.Trace.Sampled || o.Trace.Sampled || o.Trace.Remote || o.Trace.TraceID == own.Trace.TraceID || x.RequestID() == own.X.RequestID() {
			t.Errorf("trace = %+v beside the request's %+v, want one of its own, not sampled", o.Trace, own.Trace)
		}
		if !o.Replay || o.Via != "" || o.Trailer != nil || o.Hints != nil || o.Mirror != nil || o.Admit != nil {
			t.Errorf("Outbound = %+v, want one that no field of a client goes with", o)
		}
		if !o.Deadline.Equal(own.Deadline) {
			t.Errorf("deadline = %v, want %v, that of the request", o.Deadline, own.Deadline)
		}
	}, handlertest.Policy("auth", phase.ClassAuth, v1alpha1.PolicyTypeAuthJWT, filterFunc(func(_ context.Context, _ phase.Phase, x filter.Exchange) filter.Result {
		if err := x.SetIdentity(&filter.Identity{Method: filter.MethodJWT, Consumer: &expr.Consumer{Name: "alice"}}); err != nil {
			t.Errorf("SetIdentity: %v", err)
		}
		return filter.Next()
	}), phase.OnRequestHeaders))}})
	k.do(apartRequest(t))
}

// TestCallApartRunsTheLegPhases checks that the Upstream's own Policies run on that
// exchange, and none of the client's.
func TestCallApartRunsTheLegPhases(t *testing.T) {
	k := newKit(t)
	var phases []string
	rt := callRoute(func(ctx context.Context, c snapshot.Call) {
		a, err := c.Apart(ctx)
		if err != nil {
			t.Errorf("Apart: %v", err)
			return
		}
		defer a.Held.Close()
		defer a.Done()
		run := a.Out.Hooks.BeginLeg(ctx, "live", "")
		defer run.End(ctx)
		run.OnUpstreamRequest(ctx, &filter.Leg{Attempt: 1, Request: httptest.NewRequestWithContext(ctx, http.MethodGet, "/", nil)})
	}, handlertest.Policy("client", phase.ClassTransform, v1alpha1.PolicyTypeHeaders, phaseLog(&phases, "client"), phase.OnRequestHeaders, phase.OnRoute))
	rt.Legs = map[string][]*snapshot.Policy{
		"live":  {handlertest.Policy("live", phase.ClassTransform, v1alpha1.PolicyTypeHeaders, phaseLog(&phases, "live"), phase.OnUpstreamRequest)},
		"other": {handlertest.Policy("other", phase.ClassTransform, v1alpha1.PolicyTypeHeaders, phaseLog(&phases, "other"), phase.OnUpstreamRequest)},
	}
	k.publish(handlertest.Spec{Routes: []handlertest.Route{rt}})
	k.get("/")
	if want := []string{"live " + phase.OnUpstreamRequest.String()}; !slices.Equal(phases, want) {
		t.Errorf("Phases ran = %v, want %v", phases, want)
	}
}

// TestCallApartCountsForTheRequest checks what does stay with the request that waits:
// the time its Upstream takes, and the State Store and a declared remote call for a
// Policy of that Upstream, is none that the gateway added, and an Upstream that was
// reached was reached for it.
func TestCallApartCountsForTheRequest(t *testing.T) {
	k := newKit(t)
	var final filter.Final
	k.publish(handlertest.Spec{Routes: []handlertest.Route{callRoute(func(ctx context.Context, c snapshot.Call) {
		a, err := c.Apart(ctx)
		if err != nil {
			t.Errorf("Apart: %v", err)
			return
		}
		a.Out.Reached.Store(true)
		a.Out.Excluder.Enter(k.clk.Now())
		k.clk.Advance(30 * time.Millisecond)
		a.Out.Excluder.Leave(k.clk.Now())
		b := a.Out.X.StateBudget()
		b.Begin(k.clk.Now())
		k.clk.Advance(7 * time.Millisecond)
		b.Spend(7 * time.Millisecond)
		wait := a.Out.X.Excluder()
		wait.Enter(k.clk.Now())
		k.clk.Advance(11 * time.Millisecond)
		wait.Leave(k.clk.Now())
		a.Done()
		a.Held.Close()
		k.clk.Advance(5 * time.Millisecond)
		c.Respond(ctx, textResp(http.StatusOK, ""))
		c.Answer(ctx)
	}, handlertest.Policy("quota", phase.ClassAdmission, v1alpha1.PolicyTypeQuota, &finisher{f: func(x filter.Exchange) { final = x.Final() }}, phase.OnRequestHeaders, phase.OnLog))}})
	k.get("/")
	if rec := k.record(); rec.UpstreamDuration != 30*time.Millisecond || rec.StateStoreDuration != 7*time.Millisecond || rec.GatewayDuration != 5*time.Millisecond {
		t.Errorf("durations = upstream %v, State Store %v, gateway %v, want 30ms, 7ms and 5ms", rec.UpstreamDuration, rec.StateStoreDuration, rec.GatewayDuration)
	}
	if !final.UpstreamReached {
		t.Error("Final.UpstreamReached = false, want true")
	}
}

// TestCallApartHeldOutlivesTheRequest checks that what is held for a shared
// connection stays reserved until whoever has it says so, whatever becomes of the
// request that began it.
func TestCallApartHeldOutlivesTheRequest(t *testing.T) {
	k := newKit(t)
	var held *stream.Stream
	k.publish(handlertest.Spec{Routes: []handlertest.Route{callRoute(func(ctx context.Context, c snapshot.Call) {
		a, err := c.Apart(ctx)
		if err != nil {
			t.Errorf("Apart: %v", err)
			return
		}
		if !a.Held.Reserve(3 * stream.Reservation) {
			t.Error("three increments are refused in an empty budget")
		}
		a.Done()
		a.Done() // the second does nothing
		held = a.Held
	})}})
	k.get("/")
	if used := k.budget.Used(); held == nil || used < 3*stream.Reservation {
		t.Fatalf("%d bytes are reserved after the request, want those that are held", used)
	}
	held.Release(3 * stream.Reservation)
	held.Close()
	if used := k.budget.Used(); used != 0 {
		t.Errorf("%d bytes are reserved after Close, want 0", used)
	}
}

// TestCallApartWithoutBudget checks a request that finds no room for what a shared
// connection holds: RZ-RT-004, with nothing left behind.
func TestCallApartWithoutBudget(t *testing.T) {
	k := newKit(t)
	var spent []*stream.Stream
	for {
		s, err := stream.Open(stream.Config{Budget: k.budget, MaxChunk: 1})
		if err != nil {
			break
		}
		spent = append(spent, s)
	}
	before := k.budget.Used()
	k.publish(handlertest.Spec{Routes: []handlertest.Route{callRoute(func(ctx context.Context, c snapshot.Call) {
		a, err := c.Apart(ctx)
		if a != nil || codeOf(err) != stream.CodeBudget {
			t.Errorf("Apart = %v, %v, want %s", a, err, stream.CodeBudget)
		}
	})}})
	k.get("/")
	if used := k.budget.Used(); used != before {
		t.Errorf("%d bytes are reserved after the refusal, want %d as before", used, before)
	}
	for _, s := range spent {
		s.Close()
	}
}
