// Copyright 2027 Revington
// SPDX-License-Identifier: Apache-2.0

package harness

import (
	"encoding/json"
	"errors"
	"net/http"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/ravindu-rev/ruralz/internal/errcode"
	"github.com/ravindu-rev/ruralz/internal/filter"
	"github.com/ravindu-rev/ruralz/internal/phase"
	"github.com/ravindu-rev/ruralz/internal/pluginhost"
	ht "github.com/ravindu-rev/ruralz/internal/pluginhost/pluginhosttest"
	"github.com/ravindu-rev/ruralz/pkg/config/v1alpha1"
)

// loadFilter activates the filter g of the proxy-wasm ABI in phases, with the
// Capabilities caps.
func loadFilter(t *testing.T, o Options, g *ht.Filter, phases []v1alpha1.Phase, caps ...v1alpha1.Capability) *Plugin {
	t.Helper()
	if o.Clock == nil {
		o.Clock, _ = fakeClock()
	}
	o.Binary, o.Spec = g.Encode(), v1alpha1.PluginSpec{ABI: v1alpha1.PluginABIProxyWasm, Phases: phases, Capabilities: caps}
	p, err := Load(t.Context(), o)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(p.Close)
	return p
}

// goesOn runs the Phases of x in turn, in each of which the filter goes on, and returns
// the last result.
func goesOn(t *testing.T, x *Exchange, phases ...phase.Phase) Result {
	t.Helper()
	var last Result
	for _, ph := range phases {
		r, err := x.Call(t.Context(), ph)
		if err != nil || r.Outcome != filter.Continue {
			t.Fatalf("%s = %+v (%v), want it to go on", ph, r.Result, err)
		}
		last = r
	}
	return last
}

// wantLines fails unless the filter of p has written the lines want and no others.
func wantLines(t *testing.T, p *Plugin, want ...string) {
	t.Helper()
	if got := lines(p); !slices.Equal(got, want) {
		t.Errorf("the filter logged %q, want %q", got, want)
	}
}

// lines returns what the filter of p has logged.
func lines(p *Plugin) []string {
	var out []string
	for _, l := range p.Logs() {
		if l.Text != "" {
			out = append(out, l.Text)
		}
	}
	return out
}

// TestFilterAtRouteScope: a filter of the proxy-wasm ABI runs in the Phases of a Route
// as on a Node. A message ends with its headers when it has no body, the protocol of the
// request is that of a Node's listener, and what the filter changes or answers is in the
// result of the Phase.
func TestFilterAtRouteScope(t *testing.T) {
	g := ht.NewFilter("0.2.1", "proxy_log", "proxy_get_property", "proxy_add_header_map_value", "proxy_get_buffer_bytes", "proxy_send_local_response")
	protocol, body := g.Out(), g.Out()
	g.On("proxy_on_request_headers", nil,
		g.Drop("proxy_get_property", "request\x00protocol", protocol),
		g.Drop("proxy_log", 2, ht.Addr(uint32(protocol)), ht.I32Load(0), ht.Addr(uint32(protocol)+4), ht.I32Load(0)),
		ht.LocalGet(2), ht.If(ht.BlockEmpty), g.Drop("proxy_log", 2, "no body"), ht.End(),
		g.Drop("proxy_add_header_map_value", 0, "x-filter", "seen"), ht.I32Const(0))
	g.On("proxy_on_request_body", nil,
		g.Drop("proxy_get_buffer_bytes", 0, 0, ht.LocalGet(1), body),
		g.Drop("proxy_send_local_response", 403, "denied", ht.Addr(uint32(body)), ht.I32Load(0), ht.Addr(uint32(body)+4), ht.I32Load(0), ht.Pairs("x-why", "body"), -1),
		ht.I32Const(1))
	g.On("proxy_on_response_headers", nil, g.Drop("proxy_add_header_map_value", 2, "x-filter", "answered"), ht.I32Const(0))
	g.On("proxy_on_log", nil, g.Drop("proxy_log", 2, "over"))
	p := loadFilter(t, Options{}, g,
		[]v1alpha1.Phase{v1alpha1.PhaseOnRequestHeaders, v1alpha1.PhaseOnRequestBody, v1alpha1.PhaseOnResponse, v1alpha1.PhaseOnLog},
		v1alpha1.CapabilityLogWrite, v1alpha1.CapabilityRequestMetadataRead, v1alpha1.CapabilityRequestHeadersWrite,
		v1alpha1.CapabilityRequestBodyRead, v1alpha1.CapabilityResponseSend, v1alpha1.CapabilityResponseHeadersWrite)

	x := p.NewRequest(Request{Response: Response{Header: http.Header{"Server": {"s"}}, Body: []byte("hello")}})
	r := goesOn(t, x, phase.OnRequestHeaders, phase.OnRequestBody, phase.OnResponse, phase.OnLog)
	x.Finish(t.Context())
	if got, want := r.RequestHeader["X-Filter"], []string{"seen"}; !slices.Equal(got, want) {
		t.Errorf("the request has X-Filter %q, want %q", got, want)
	}
	if got, want := r.ResponseHeader["X-Filter"], []string{"answered"}; !slices.Equal(got, want) {
		t.Errorf("the response has X-Filter %q, want %q", got, want)
	}
	wantLines(t, p, "HTTP/1.1", "no body", "over")

	x = p.NewRequest(Request{Method: http.MethodPost, Body: []byte("bad")})
	goesOn(t, x, phase.OnRequestHeaders)
	r, err := x.Call(t.Context(), phase.OnRequestBody)
	if err != nil || r.Outcome != filter.Respond || r.Response == nil || r.Response.Status != 403 || string(r.Response.Body) != "bad" || r.Response.Header.Get("X-Why") != "body" {
		t.Errorf("the body of a request = %+v (%v), want the filter's 403 with the body", r.Result, err)
	}
	x.Finish(t.Context())
	wantLines(t, p, "HTTP/1.1", "no body", "over", "HTTP/1.1")
}

// TestFilterRequestDuration: in onLog a filter reads how long the request took, which no
// Phase before it knows.
func TestFilterRequestDuration(t *testing.T) {
	g := ht.NewFilter("0.2.1", "proxy_log", "proxy_get_property")
	status, took := g.Cell(), g.Out()
	g.On("proxy_on_request_headers", nil,
		g.Do(status, "proxy_get_property", "request\x00duration", took),
		ht.I32Const(0), ht.I32Load(uint32(status)), ht.I32Const(1), ht.Op(ht.OpI32Eq),
		ht.If(ht.BlockEmpty), g.Drop("proxy_log", 2, "not yet"), ht.End(), ht.I32Const(0))
	g.On("proxy_on_log", nil,
		g.Drop("proxy_get_property", "request\x00duration", took),
		ht.I32Const(0), ht.I32Load(uint32(took)), ht.I64Load(0), ht.I64Const(int64(3*time.Second)), ht.Op(ht.OpI64Eq),
		ht.If(ht.BlockEmpty), g.Drop("proxy_log", 2, "3 seconds"), ht.End())
	clk, base := fakeClock()
	p := loadFilter(t, Options{Clock: clk}, g, []v1alpha1.Phase{v1alpha1.PhaseOnRequestHeaders, v1alpha1.PhaseOnLog},
		v1alpha1.CapabilityLogWrite, v1alpha1.CapabilityRequestMetadataRead)
	x := p.NewRequest(Request{})
	goesOn(t, x, phase.OnRequestHeaders)
	base.Advance(3 * time.Second)
	goesOn(t, x, phase.OnLog)
	x.Finish(t.Context())
	wantLines(t, p, "not yet", "3 seconds")
}

// TestFilterAtUpstreamScope: at Upstream scope the messages are those of an attempt,
// which say whether a body follows, and the filter can put another body in place of the
// one of the response.
func TestFilterAtUpstreamScope(t *testing.T) {
	g := ht.NewFilter("0.2.1", "proxy_log", "proxy_set_buffer_bytes")
	g.On("proxy_on_request_headers", nil, ht.LocalGet(2), ht.If(ht.BlockEmpty), g.Drop("proxy_log", 2, "no request body"), ht.End(), ht.I32Const(0))
	g.On("proxy_on_response_headers", nil, ht.LocalGet(2), ht.If(ht.BlockEmpty), g.Drop("proxy_log", 2, "no response body"), ht.End(), ht.I32Const(0))
	g.On("proxy_on_response_body", nil, g.Drop("proxy_set_buffer_bytes", 1, 0, ht.LocalGet(1), "other"), ht.I32Const(0))
	phases := []phase.Phase{phase.OnUpstreamRequest, phase.OnUpstreamResponseHeaders, phase.OnUpstreamResponseBody}
	p := loadFilter(t, Options{Scope: phase.ScopeUpstream}, g,
		[]v1alpha1.Phase{v1alpha1.PhaseOnUpstreamRequest, v1alpha1.PhaseOnUpstreamResponseHeaders, v1alpha1.PhaseOnUpstreamResponseBody},
		v1alpha1.CapabilityLogWrite, v1alpha1.CapabilityResponseBodyWrite)

	x := p.NewRequest(Request{Method: http.MethodPost, Body: []byte("in"), Response: Response{Body: []byte("out")}})
	if r := goesOn(t, x, phases...); string(r.ResponseBody) != "other" {
		t.Errorf("the response has the body %q, want the filter's", r.ResponseBody)
	}
	x.Finish(t.Context())
	wantLines(t, p)

	x = p.NewRequest(Request{})
	if r := goesOn(t, x, phases...); len(r.ResponseBody) != 0 {
		t.Errorf("a response without a body has %q after the filter", r.ResponseBody)
	}
	x.Finish(t.Context())
	wantLines(t, p, "no request body", "no response body")
}

// TestFilterAtBothScopes: a case that runs the Phases of a Route and those of an Upstream
// has a context for each, as a Node has, where a Policy is attached at both.
func TestFilterAtBothScopes(t *testing.T) {
	g := ht.NewFilter("0.2.1", "proxy_log", "proxy_set_property", "proxy_get_property")
	side := g.Out()
	logSide := ht.Code(
		g.Drop("proxy_get_property", "side", side),
		g.Drop("proxy_log", 2, ht.Addr(uint32(side)), ht.I32Load(0), ht.Addr(uint32(side)+4), ht.I32Load(0)))
	g.On("proxy_on_request_headers", nil,
		// The first context that the host makes is that of the request.
		ht.LocalGet(0), ht.I32Const(2), ht.Op(ht.OpI32Eq), ht.If(ht.BlockEmpty), g.Drop("proxy_set_property", "side", "route"),
		ht.Op(ht.OpElse), g.Drop("proxy_set_property", "side", "upstream"), ht.End(),
		ht.I32Const(0))
	g.On("proxy_on_response_headers", nil, logSide, ht.I32Const(0))
	g.On("proxy_on_delete", nil, g.Drop("proxy_log", 2, "gone"))
	p := loadFilter(t, Options{}, g,
		[]v1alpha1.Phase{v1alpha1.PhaseOnRequestHeaders, v1alpha1.PhaseOnUpstreamRequest, v1alpha1.PhaseOnUpstreamResponseHeaders, v1alpha1.PhaseOnResponse},
		v1alpha1.CapabilityLogWrite, v1alpha1.CapabilityContextUse)
	x := p.NewRequest(Request{})
	goesOn(t, x, phase.OnRequestHeaders, phase.OnUpstreamRequest, phase.OnUpstreamResponseHeaders, phase.OnResponse)
	x.Finish(t.Context())
	wantLines(t, p, "upstream", "route", "gone", "gone")
}

// TestFilterTimer: the timer of a filter runs on the base of the harness Clock. It ends
// the pause of a request, or the request ends it after the time that a Route gives one.
// The time of a call is longer than both, so that no advance ends the call of the
// request.
func TestFilterTimer(t *testing.T) {
	for _, tc := range []struct {
		name string
		// context is the one in which the filter goes on at each tick: that of the request,
		// or the root context, which has no request.
		context int
		after   time.Duration
		outcome filter.Outcome
		code    string
	}{
		{name: "a tick goes on with the request", context: 2, after: 100 * time.Millisecond, outcome: filter.Continue},
		{name: "no tick goes on with the request", context: 1, after: 15 * time.Second, outcome: filter.CannotDecide, code: pluginhost.CodeUndecided},
	} {
		t.Run(tc.name, func(t *testing.T) {
			g := ht.NewFilter("0.2.1", "proxy_log", "proxy_set_tick_period_milliseconds", "proxy_set_effective_context", "proxy_continue_stream")
			g.On("proxy_on_configure", nil, g.Drop("proxy_set_tick_period_milliseconds", 100), ht.I32Const(1))
			g.On("proxy_on_request_headers", nil, g.Drop("proxy_log", 2, "wait"), ht.I32Const(1))
			g.On("proxy_on_tick", nil, g.Drop("proxy_set_effective_context", tc.context), g.Drop("proxy_continue_stream", 0))
			clk, base := fakeClock()
			timeout := v1alpha1.Duration(time.Minute)
			p, err := Load(t.Context(), Options{
				Binary: g.Encode(), Clock: clk,
				Spec: v1alpha1.PluginSpec{
					ABI: v1alpha1.PluginABIProxyWasm, Phases: []v1alpha1.Phase{v1alpha1.PhaseOnRequestHeaders},
					Capabilities: []v1alpha1.Capability{v1alpha1.CapabilityClockRead, v1alpha1.CapabilityLogWrite},
					Limits:       &v1alpha1.PluginLimits{Timeout: &timeout},
				},
			})
			if err != nil {
				t.Fatal(err)
			}
			defer p.Close()
			start := base.Now()
			if err := base.BlockUntilDue(t.Context(), start.Add(100*time.Millisecond)); err != nil {
				t.Fatal(err)
			}
			done := callAsync(t, p)
			for deadline := time.After(10 * time.Second); len(lines(p)) == 0; {
				select {
				case <-deadline:
					t.Fatal("the request never came to the filter")
				case <-time.After(time.Millisecond):
				}
			}
			if err := base.BlockUntilDue(t.Context(), start.Add(tc.after)); err != nil {
				t.Fatal(err)
			}
			base.Set(start.Add(tc.after)) // A tick waits for the call of the request.
			if r := <-done; r.Outcome != tc.outcome || r.Code != tc.code {
				t.Errorf("the request = %+v (%v), want %v %q", r.Result, r.Err, tc.outcome, tc.code)
			}
		})
	}
}

// TestFilterLoadRefusals: a filter that does not start is an ActivationError with what
// the filter has logged, and one that the Plugin declares as a guest of Plugin ABI v1 is
// refused as on a Node.
func TestFilterLoadRefusals(t *testing.T) {
	g := ht.NewFilter("0.2.1", "proxy_log")
	g.On("proxy_on_configure", nil, g.Drop("proxy_log", 4, "no rules"), ht.I32Const(0))
	g.On("proxy_on_request_headers", nil, ht.I32Const(0))
	spec := v1alpha1.PluginSpec{
		ABI: v1alpha1.PluginABIProxyWasm, Phases: []v1alpha1.Phase{v1alpha1.PhaseOnRequestHeaders},
		Capabilities: []v1alpha1.Capability{v1alpha1.CapabilityLogWrite},
	}
	clk, _ := fakeClock()
	_, err := Load(t.Context(), Options{Binary: g.Encode(), Clock: clk, Spec: spec, Config: json.RawMessage(`{"a":1}`)})
	failed, ok := errors.AsType[*ActivationError](err)
	if code, _ := errcode.CodeOf(err); !ok || code != pluginhost.CodeConfigRejected {
		t.Fatalf("a filter that refuses its config = %v, want an ActivationError with %s", err, pluginhost.CodeConfigRejected)
	}
	if !slices.ContainsFunc(failed.Logs, func(l Log) bool { return l.Text == "no rules" }) {
		t.Errorf("the logs of the activation = %+v, want the line of the filter", failed.Logs)
	}
	spec.ABI = v1alpha1.PluginABIV1
	_, err = Load(t.Context(), Options{Binary: g.Encode(), Clock: clk, Spec: spec})
	if code, _ := errcode.CodeOf(err); code != pluginhost.CodeArtifact || !strings.Contains(err.Error(), "proxy-wasm") {
		t.Errorf("a filter with spec.abi %s = %v, want %s naming the ABI", spec.ABI, err, pluginhost.CodeArtifact)
	}
}
