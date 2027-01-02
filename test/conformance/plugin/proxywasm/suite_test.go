// Copyright 2027 Revington
// SPDX-License-Identifier: Apache-2.0

//go:build integration

// Package proxywasm is the corpus of the proxy-wasm adapter
// (docs/engineering/03-testing-and-quality-strategy.md "Conformance suites",
// docs/architecture/05-wasm-plugin-system.md "proxy-wasm adapter"): filters that are
// written against the published Rust SDK of the ABI, as their authors write them, do on
// Ruralz Gateway what they do on other hosts. It builds the filters of testdata/filters
// with cargo for each wasm32 target of the SDK and runs them on the Plugin host a Node
// runs, through internal/pluginhost/harness: they change headers, read a body and answer
// for it, count in the shared data, hold requests for a timer, pick one of two root
// contexts by a root ID and report what the host serves. A filter of testdata/go, which
// the Go toolchain builds, shows that the runtime of Go finds on the host what it needs.
// The Plugin limits run on a clock that only a case advances. Every function and callback
// of each version of the ABI has its tests beside the adapter, in internal/pluginhost,
// with guests that no SDK stands behind.
package proxywasm

import (
	"encoding/json"
	"errors"
	"log/slog"
	"net/http"
	"net/netip"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/ravindu-rev/ruralz/internal/clock/clocktest"
	"github.com/ravindu-rev/ruralz/internal/errcode"
	"github.com/ravindu-rev/ruralz/internal/filter"
	"github.com/ravindu-rev/ruralz/internal/phase"
	"github.com/ravindu-rev/ruralz/internal/pluginhost"
	"github.com/ravindu-rev/ruralz/internal/pluginhost/harness"
	"github.com/ravindu-rev/ruralz/internal/testkit/pluginbuild"
	"github.com/ravindu-rev/ruralz/pkg/config/v1alpha1"
)

// start is the time at which every case starts.
func start() time.Time { return time.Date(2027, 1, 1, 12, 0, 0, 0, time.UTC) }

// options are those of the filter bin in phases, with the Capabilities caps and without
// a configuration, and the clock that its limits run on.
func options(bin []byte, phases []v1alpha1.Phase, caps ...v1alpha1.Capability) (harness.Options, *clocktest.Fake) {
	base := clocktest.New(start())
	return harness.Options{
		Binary: bin, Clock: harness.NewClock(start(), base),
		Spec: v1alpha1.PluginSpec{ABI: v1alpha1.PluginABIProxyWasm, Phases: phases, Capabilities: caps},
	}, base
}

// withText gives the filter of o the configuration text.
func withText(t *testing.T, o harness.Options, text string) harness.Options {
	t.Helper()
	o.Spec.ConfigSchema = map[string]any{
		"type": "object", "additionalProperties": false,
		"properties": map[string]any{"text": map[string]any{"type": "string", "x-ruralz-raw": true}},
	}
	config, err := json.Marshal(map[string]string{"text": text})
	if err != nil {
		t.Fatal(err)
	}
	o.Config = config
	return o
}

// load activates the filter of o.
func load(t *testing.T, o harness.Options) *harness.Plugin {
	t.Helper()
	p, err := harness.Load(t.Context(), o)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(p.Close)
	return p
}

// send runs a request through phases, in which the filter goes on, and returns the
// result of the last one.
func send(t *testing.T, p *harness.Plugin, r harness.Request, phases ...phase.Phase) harness.Result {
	t.Helper()
	x := p.NewRequest(r)
	defer x.Finish(t.Context())
	var last harness.Result
	for _, ph := range phases {
		var err error
		if last, err = x.Call(t.Context(), ph); err != nil {
			t.Fatal(err)
		}
		if last.Outcome != filter.Continue {
			t.Fatalf("%s = %v %q (%v), want the filter to go on", ph, last.Outcome, last.Code, last.Err)
		}
	}
	return last
}

// call runs onRequestHeaders of a request and returns its result.
func call(t *testing.T, p *harness.Plugin, r harness.Request) harness.Result {
	t.Helper()
	x := p.NewRequest(r)
	defer x.Finish(t.Context())
	out, err := x.Call(t.Context(), phase.OnRequestHeaders)
	if err != nil {
		t.Fatal(err)
	}
	return out
}

// wantHeader fails unless name has the values want in h.
func wantHeader(t *testing.T, h http.Header, name string, want ...string) {
	t.Helper()
	if got := h.Values(name); !slices.Equal(got, want) {
		t.Errorf("%s is %q, want %q", name, got, want)
	}
}

// requestPhases are the Phases of a filter that reads a request with its body.
func requestPhases() []v1alpha1.Phase {
	return []v1alpha1.Phase{v1alpha1.PhaseOnRequestHeaders, v1alpha1.PhaseOnRequestBody}
}

// TestHeaders: a filter takes its configuration as text, replaces what the client has
// sent, adds to what the Upstream has sent and removes from both.
func TestHeaders(t *testing.T) {
	eachBuild(t, func(t *testing.T, b *build) {
		o, _ := options(b.modules["headers"], []v1alpha1.Phase{v1alpha1.PhaseOnRequestHeaders, v1alpha1.PhaseOnResponse},
			v1alpha1.CapabilityRequestHeadersWrite, v1alpha1.CapabilityResponseHeadersWrite, v1alpha1.CapabilityLogWrite)
		r := send(t, load(t, withText(t, o, "x-team: payments")), harness.Request{
			Header:   http.Header{"X-Team": {"other", "more"}, "X-Internal": {"1"}},
			Response: harness.Response{Header: http.Header{"X-Team": {"upstream"}, "X-Internal": {"2"}}},
		}, phase.OnRequestHeaders, phase.OnResponse)
		wantHeader(t, r.RequestHeader, "X-Team", "payments")
		wantHeader(t, r.RequestHeader, "X-Internal")
		wantHeader(t, r.ResponseHeader, "X-Team", "upstream", "payments")
		wantHeader(t, r.ResponseHeader, "X-Internal")

		_, err := harness.Load(t.Context(), withText(t, o, "nothing"))
		failed, ok := errors.AsType[*harness.ActivationError](err)
		if code, _ := errcode.CodeOf(err); !ok || code != pluginhost.CodeConfigRejected {
			t.Fatalf("a configuration without a header = %v, want %s", err, pluginhost.CodeConfigRejected)
		}
		if !slices.ContainsFunc(failed.Logs, func(l harness.Log) bool { return l.Text == `the configuration "nothing" names no header` }) {
			t.Errorf("the activation logged %+v, want what the filter says of its configuration", failed.Logs)
		}
	})
}

// TestHeadersWithoutCapability: a filter that the Plugin does not grant what it uses
// fails there, and the error names the function and the Capability.
func TestHeadersWithoutCapability(t *testing.T) {
	eachBuild(t, func(t *testing.T, b *build) {
		o, _ := options(b.modules["headers"], []v1alpha1.Phase{v1alpha1.PhaseOnRequestHeaders}, v1alpha1.CapabilityRequestHeadersRead)
		r := call(t, load(t, withText(t, o, "x-team: payments")), harness.Request{})
		if r.Outcome != filter.CannotDecide || r.Code != pluginhost.CodeMisuse ||
			!strings.Contains(r.Err.Error(), "proxy_replace_header_map_value") || !strings.Contains(r.Err.Error(), "request.headers.write") {
			t.Errorf("the request = %v %q (%v), want %s naming the function and request.headers.write", r.Outcome, r.Code, r.Err, pluginhost.CodeMisuse)
		}
	})
}

// TestBody: a filter that pauses in the headers callback gets the whole body next. It
// answers in place of the Upstream, or changes the headers after it has read the body; a
// request without a body it lets through. Of a response it replaces the body.
func TestBody(t *testing.T) {
	eachBuild(t, func(t *testing.T, b *build) {
		o, _ := options(b.modules["body"], requestPhases(),
			v1alpha1.CapabilityRequestBodyRead, v1alpha1.CapabilityRequestHeadersWrite, v1alpha1.CapabilityResponseSend)
		p := load(t, withText(t, o, "secret"))

		x := p.NewRequest(harness.Request{Method: http.MethodPost, Body: []byte("has a secret inside")})
		if r, err := x.Call(t.Context(), phase.OnRequestHeaders); err != nil || r.Outcome != filter.Continue {
			t.Fatalf("the headers = %v (%v), want the filter to wait for the body", r.Outcome, err)
		}
		r, err := x.Call(t.Context(), phase.OnRequestBody)
		if err != nil || r.Outcome != filter.Respond || r.Response == nil {
			t.Fatalf("a body with the word = %v %q (%v), want an answer", r.Outcome, r.Code, r.Err)
		}
		if r.Response.Status != http.StatusForbidden || string(r.Response.Body) != "the body is refused\n" {
			t.Errorf("the answer is %d %q, want the filter's 403", r.Response.Status, r.Response.Body)
		}
		wantHeader(t, r.Response.Header, "X-Refused-By", "body")
		x.Finish(t.Context())

		phases := []phase.Phase{phase.OnRequestHeaders, phase.OnRequestBody}
		r = send(t, p, harness.Request{Method: http.MethodPost, Body: []byte("fine")}, phases...)
		wantHeader(t, r.RequestHeader, "X-Body-Size", "4")
		r = send(t, p, harness.Request{}, phases...)
		wantHeader(t, r.RequestHeader, "X-Body-Size")

		o, _ = options(b.modules["body"], []v1alpha1.Phase{v1alpha1.PhaseOnUpstreamResponseHeaders, v1alpha1.PhaseOnUpstreamResponseBody},
			v1alpha1.CapabilityResponseBodyRead, v1alpha1.CapabilityResponseBodyWrite, v1alpha1.CapabilityResponseHeadersWrite)
		o.Scope = phase.ScopeUpstream
		r = send(t, load(t, withText(t, o, "secret")), harness.Request{Response: harness.Response{Body: []byte("a secret, two secrets")}},
			phase.OnUpstreamResponseHeaders, phase.OnUpstreamResponseBody)
		if got, want := string(r.ResponseBody), "a , two s"; got != want {
			t.Errorf("the response has the body %q, want %q", got, want)
		}
	})
}

// TestCounter: the shared data keeps a count over requests on every instance: no request
// gets the number of another, whichever instances they run on at a time, and another path
// has a count of its own.
func TestCounter(t *testing.T) {
	const requests = 64
	eachBuild(t, func(t *testing.T, b *build) {
		o, _ := options(b.modules["counter"], []v1alpha1.Phase{v1alpha1.PhaseOnRequestHeaders, v1alpha1.PhaseOnResponse},
			v1alpha1.CapabilityRequestMetadataRead, v1alpha1.CapabilityResponseHeadersWrite, v1alpha1.CapabilityStateRead, v1alpha1.CapabilityStateWrite)
		p := load(t, o)
		count := func(path string) (int, error) {
			x := p.NewRequest(harness.Request{Path: path})
			defer x.Finish(t.Context())
			if r, err := x.Call(t.Context(), phase.OnRequestHeaders); err != nil || r.Outcome != filter.Continue {
				return 0, errors.Join(errors.New("the request did not go on"), err, r.Err)
			}
			r, err := x.Call(t.Context(), phase.OnResponse)
			if err != nil || r.Outcome != filter.Continue {
				return 0, errors.Join(errors.New("the response did not go on"), err, r.Err)
			}
			return strconv.Atoi(r.ResponseHeader.Get("X-Count"))
		}
		counts, errs := make([]int, requests), make([]error, requests)
		var wg sync.WaitGroup
		for i := range requests {
			wg.Go(func() { counts[i], errs[i] = count("/a") })
		}
		wg.Wait()
		if err := errors.Join(errs...); err != nil {
			t.Fatal(err)
		}
		slices.Sort(counts)
		for i, n := range counts {
			if n != i+1 {
				t.Fatalf("the requests got the numbers %v, want each from 1 to %d once", counts, requests)
			}
		}
		if n, err := count("/b"); n != 1 || err != nil {
			t.Errorf("the first request of another path is number %d (%v), want 1", n, err)
		}
	})
}

// TestTimer: a request that a filter holds goes on at the next tick of its timer, with
// what the filter does to it then. The time of a call is longer than the period, so the
// advance ends no call.
func TestTimer(t *testing.T) {
	const period = 250 * time.Millisecond
	eachBuild(t, func(t *testing.T, b *build) {
		o, base := options(b.modules["timer"], []v1alpha1.Phase{v1alpha1.PhaseOnRequestHeaders},
			v1alpha1.CapabilityClockRead, v1alpha1.CapabilityRequestHeadersWrite, v1alpha1.CapabilityRequestMetadataRead, v1alpha1.CapabilityLogWrite)
		timeout := v1alpha1.Duration(time.Minute)
		o.Spec.Limits = &v1alpha1.PluginLimits{Timeout: &timeout}
		p := load(t, withText(t, o, strconv.FormatInt(period.Milliseconds(), 10)))

		type result struct {
			harness.Result
			err error
		}
		done := make(chan result, 1)
		x := p.NewRequest(harness.Request{Path: "/orders"})
		go func() {
			r, err := x.Call(t.Context(), phase.OnRequestHeaders)
			x.Finish(t.Context())
			done <- result{r, err}
		}()
		for deadline := time.After(time.Minute); !slices.ContainsFunc(p.Logs(), func(l harness.Log) bool { return l.Text == "held /orders" }); {
			select {
			case <-deadline:
				t.Fatal("the filter has not held the request")
			case <-time.After(time.Millisecond):
			}
		}
		if err := base.BlockUntilDue(t.Context(), start().Add(period)); err != nil {
			t.Fatal(err)
		}
		select {
		case r := <-done:
			t.Fatalf("the request = %v %q before the tick, want it held", r.Outcome, r.Code)
		default:
		}
		base.Set(start().Add(period))
		r := <-done
		if r.err != nil || r.Outcome != filter.Continue {
			t.Fatalf("the request = %v %q (%v), want it to go on at the tick", r.Outcome, r.Code, errors.Join(r.err, r.Err))
		}
		wantHeader(t, r.RequestHeader, "X-Tick", "1")
		wantHeader(t, r.RequestHeader, "X-Period", "250")
	})
}

// TestToken: a filter gets a secret of its config in the JSON, and the Authorization
// header of a request only with credentials.read: without it no request has one. It can
// take the header from the request that goes on. It refuses an HTTP request with 401, and
// a gRPC call with a status of gRPC.
func TestToken(t *testing.T) {
	const token = "tok-0123456789"
	eachBuild(t, func(t *testing.T, b *build) {
		loaded := func(caps ...v1alpha1.Capability) *harness.Plugin {
			o, _ := options(b.modules["token"], []v1alpha1.Phase{v1alpha1.PhaseOnRequestHeaders},
				append(caps, v1alpha1.CapabilityRequestHeadersRead, v1alpha1.CapabilityRequestHeadersWrite, v1alpha1.CapabilityResponseSend)...)
			o.Spec.ConfigSchema = map[string]any{"type": "object", "properties": map[string]any{"token": map[string]any{"x-ruralz-secret": true}}}
			o.Config = json.RawMessage(`{"token":{"secretRef":{"provider":"env","name":"TOKEN"}}}`)
			o.Secrets = map[v1alpha1.SecretRef][]byte{{Provider: v1alpha1.SecretProviderEnv, Name: "TOKEN"}: []byte(token)}
			return load(t, o)
		}
		with, without := loaded(v1alpha1.CapabilityCredentialsRead), loaded()
		right := http.Header{"Authorization": {"Bearer " + token}}

		passed := send(t, with, harness.Request{Header: right}, phase.OnRequestHeaders)
		wantHeader(t, passed.RequestHeader, "Authorization")
		for _, tc := range []struct {
			name   string
			p      *harness.Plugin
			header http.Header
		}{
			{"no token", with, nil},
			{"another token", with, http.Header{"Authorization": {"Bearer other"}}},
			{"the token without credentials.read", without, right},
		} {
			r := call(t, tc.p, harness.Request{Header: tc.header})
			if r.Outcome != filter.Respond || r.Response == nil || r.Response.Status != http.StatusUnauthorized || string(r.Response.Body) != "no token\n" {
				t.Errorf("%s = %v %+v (%v), want the filter's 401", tc.name, r.Outcome, r.Response, r.Err)
				continue
			}
			wantHeader(t, r.Response.Header, "Www-Authenticate", "Bearer")
		}
		r := call(t, with, harness.Request{Method: http.MethodPost, Header: http.Header{"Content-Type": {"application/grpc"}}})
		if r.Outcome != filter.Respond || r.Response == nil || r.Response.Status != http.StatusOK || len(r.Response.Body) != 0 {
			t.Fatalf("a gRPC call = %v %+v (%v), want an answer of gRPC", r.Outcome, r.Response, r.Err)
		}
		wantHeader(t, r.Response.Header, "Content-Type", "application/grpc")
		wantHeader(t, r.Response.Header, "Grpc-Status", "16")
		wantHeader(t, r.Response.Header, "Grpc-Message", "no token")
		wantHeader(t, r.Response.Header, "X-Refused-By", "token")
	})
}

// TestRootID: the rootId of a Plugin picks the root context of a module that has two: one
// refuses a request and the other marks it. Without a rootId, or with one that the module
// does not know, the request goes on as it is.
func TestRootID(t *testing.T) {
	eachBuild(t, func(t *testing.T, b *build) {
		for _, tc := range []struct {
			name, id string
			refused  bool
			mark     []string
		}{
			{name: "the one that refuses", id: "refuse", refused: true},
			{name: "the one that marks", id: "mark", mark: []string{"mark"}},
			{name: "none"},
			{name: "an unknown one", id: "refuses"},
		} {
			t.Run(tc.name, func(t *testing.T) {
				o, _ := options(b.modules["roots"], []v1alpha1.Phase{v1alpha1.PhaseOnRequestHeaders},
					v1alpha1.CapabilityRequestHeadersWrite, v1alpha1.CapabilityResponseSend)
				o.Spec.RootID = tc.id
				r := call(t, load(t, o), harness.Request{})
				if !tc.refused {
					if r.Outcome != filter.Continue {
						t.Fatalf("the request = %v %q (%v), want it to go on", r.Outcome, r.Code, r.Err)
					}
					wantHeader(t, r.RequestHeader, "X-Marked-By", tc.mark...)
					return
				}
				if r.Outcome != filter.Respond || r.Response == nil || r.Response.Status != http.StatusForbidden || string(r.Response.Body) != "refused\n" {
					t.Fatalf("the request = %v %+v (%v), want the filter's 403", r.Outcome, r.Response, r.Err)
				}
				wantHeader(t, r.Response.Header, "X-Refused-By", "refuse")
			})
		}
	})
}

// TestCallout: a filter that imports functions which a Node does not serve, as every
// filter of this SDK does, starts, with a warning that names them. They answer with a
// status that the SDK gives to the filter, for each kind of call and for a shared queue,
// so the filter decides what becomes of its request. What the filter does wrong itself
// ends in a panic, which fails the request and reaches the log.
func TestCallout(t *testing.T) {
	eachBuild(t, func(t *testing.T, b *build) {
		o, _ := options(b.modules["callout"], []v1alpha1.Phase{v1alpha1.PhaseOnRequestHeaders},
			v1alpha1.CapabilityRequestHeadersRead, v1alpha1.CapabilityResponseSend, v1alpha1.CapabilityLogWrite)
		p := load(t, o)
		if !slices.ContainsFunc(p.Logs(), func(l harness.Log) bool {
			return l.Level == slog.LevelWarn && strings.Contains(l.Attrs["functions"], "proxy_http_call")
		}) {
			t.Errorf("the activation logged %+v, want a warning that names proxy_http_call", p.Logs())
		}
		send(t, p, harness.Request{}, phase.OnRequestHeaders)
		for _, tc := range []struct {
			header, value string
			status        int
			body          string
		}{
			{"X-Call", "http", http.StatusServiceUnavailable, "no call: InternalFailure\n"},
			{"X-Call", "grpc", http.StatusServiceUnavailable, "no call: InternalFailure\n"},
			{"X-Call", "stream", http.StatusServiceUnavailable, "no call: InternalFailure\n"},
			{"X-Queue", "orders", http.StatusOK, "found: None, sent: Err(NotFound), waiting: Ok(None)\n"},
		} {
			r := call(t, p, harness.Request{Header: http.Header{tc.header: {tc.value}}})
			if r.Outcome != filter.Respond || r.Response == nil || r.Response.Status != tc.status || string(r.Response.Body) != tc.body {
				t.Errorf("a request with %s: %s = %v %q %+v (%v), want the filter's answer %d %q", tc.header, tc.value, r.Outcome, r.Code, r.Response, r.Err, tc.status, tc.body)
			}
		}
		r := call(t, p, harness.Request{Header: http.Header{"X-Call": {"cancel"}}})
		if r.Outcome != filter.CannotDecide || r.Code != pluginhost.CodeTrap {
			t.Errorf("a request that ends a call which nobody made = %v %q (%v), want %s", r.Outcome, r.Code, r.Err, pluginhost.CodeTrap)
		}
		// Only with WASI does the panic of a filter in Rust say something.
		if b.target == "wasm32-wasip1" && !slices.ContainsFunc(p.Logs(), func(l harness.Log) bool { return strings.Contains(l.Text, "NotFound") }) {
			t.Errorf("the filter logged %+v, want what the panic says", p.Logs())
		}
		send(t, p, harness.Request{}, phase.OnRequestHeaders)
	})
}

// TestGo: the runtime of Go finds on the host what it needs: the clock and random numbers
// at the start of an instance, also at the very moment the host starts, a goroutine in a
// callback, the standard output, which is the guest log, and its collector, without which
// the requests together would take more than the memory limit. Without a Capability for
// one of its functions the filter does not start, and the error names both.
func TestGo(t *testing.T) {
	pluginbuild.Check(t, greeting.err)
	runtime := []v1alpha1.Capability{v1alpha1.CapabilityClockRead, v1alpha1.CapabilityRandomRead, v1alpha1.CapabilityLogWrite}
	loaded := func(caps ...v1alpha1.Capability) (*harness.Plugin, error) {
		o, _ := options(greeting.module, []v1alpha1.Phase{v1alpha1.PhaseOnRequestHeaders},
			append(caps, v1alpha1.CapabilityRequestHeadersRead, v1alpha1.CapabilityRequestHeadersWrite)...)
		p, err := harness.Load(t.Context(), withText(t, o, "hello {name}"))
		if err == nil {
			t.Cleanup(p.Close)
		}
		return p, err
	}
	p, err := loaded(runtime...)
	if err != nil {
		t.Fatal(err)
	}
	if !slices.ContainsFunc(p.Logs(), func(l harness.Log) bool { return l.Text == "configured at 2027-01-01T12:00:00Z" }) {
		t.Errorf("the activation logged %+v, want the line with the time of the Node", p.Logs())
	}
	for i := range 32 {
		name := "visitor " + strconv.Itoa(i)
		r := send(t, p, harness.Request{Header: http.Header{"X-Name": {name}}}, phase.OnRequestHeaders)
		wantHeader(t, r.RequestHeader, "X-Greeting", "hello "+name)
	}

	for i, fn := range []string{"clock_time_get", "random_get"} {
		missing := runtime[i]
		_, err := loaded(slices.Delete(slices.Clone(runtime), i, i+1)...)
		if code, _ := errcode.CodeOf(err); code != pluginhost.CodeConfigRejected || !strings.Contains(err.Error(), fn) || !strings.Contains(err.Error(), string(missing)) {
			t.Errorf("without %s the filter starts with %v, want %s naming %s and the Capability", missing, err, pluginhost.CodeConfigRejected, fn)
		}
	}
}

// TestProbe: what a filter of the SDK reads is what the request holds, in the form that
// the SDK takes it: the configuration, the header maps with their pseudo-headers first,
// the properties, a property of the filter's own, the time, the level of the log and its
// metrics. The context of a request ends with done, log and delete, in this order.
func TestProbe(t *testing.T) {
	eachBuild(t, func(t *testing.T, b *build) {
		o, base := options(b.modules["probe"], []v1alpha1.Phase{v1alpha1.PhaseOnRequestHeaders, v1alpha1.PhaseOnResponse, v1alpha1.PhaseOnLog},
			v1alpha1.CapabilityLogWrite, v1alpha1.CapabilityClockRead, v1alpha1.CapabilityMetricsWrite, v1alpha1.CapabilityContextUse,
			v1alpha1.CapabilityRequestHeadersRead, v1alpha1.CapabilityRequestMetadataRead, v1alpha1.CapabilityResponseHeadersRead)
		o.Config = json.RawMessage(`{"b": [1, 2], "a": "x"}`)
		p := load(t, o)
		x := p.NewRequest(harness.Request{
			Path: "/orders/7", RawQuery: "page=2", Host: "shop.example", Source: netip.MustParseAddrPort("192.0.2.1:4711"), Header: http.Header{"Accept": {"text/html", "text/plain"}},
			Response: harness.Response{Status: http.StatusAccepted, Header: http.Header{"Server": {"upstream"}}, Body: []byte("done")},
		})
		for _, ph := range []phase.Phase{phase.OnRequestHeaders, phase.OnResponse} {
			if r, err := x.Call(t.Context(), ph); err != nil || r.Outcome != filter.Continue {
				t.Fatalf("%s = %v (%v), want the filter to go on", ph, r.Outcome, errors.Join(err, r.Err))
			}
		}
		base.Advance(time.Second)
		if r, err := x.Call(t.Context(), phase.OnLog); err != nil || r.Outcome != filter.Continue {
			t.Fatalf("onLog = %v (%v), want the filter to go on", r.Outcome, errors.Join(err, r.Err))
		}
		x.Finish(t.Context())
		// The pool may start another instance at any time, which reports the same.
		starts := []string{"vm=0", `configuration=19 {"a":"x","b":[1,2]}`}
		var started, got []string
		for _, l := range p.Logs() {
			switch {
			case l.Text == "":
			case slices.Contains(starts, l.Text):
				started = append(started, l.Text)
			default:
				got = append(got, l.Text)
			}
		}
		if len(started) < 2 || !slices.Equal(started[:2], starts) {
			t.Errorf("the filter starts with %q, want %q", started, starts)
		}
		want := []string{
			"request=6 true",
			"request :method=GET",
			"request :path=/orders/7?page=2",
			"request :authority=shop.example",
			"request :scheme=http",
			"request accept=text/html",
			"request accept=text/plain",
			"plugin_name=plugin",
			"plugin_root_id=absent", // The SDK takes an empty value for none.
			"plugin_vm_id=absent",
			"request.path=/orders/7?page=2",
			"request.url_path=/orders/7",
			"request.query=page=2",
			"request.host=shop.example",
			"request.method=GET",
			"request.protocol=HTTP/1.1",
			"request.headers.accept=text/html, text/plain",
			"source.address=192.0.2.1:4711",
			"source.port=4711",
			"request.time=" + strconv.FormatInt(start().UnixNano(), 10),
			"node.id=absent",
			"time=" + strconv.FormatInt(start().UnixMilli(), 10),
			"level=1",
			"foreign=Err(NotFound)",
			"metrics=2 4",
			"response=2 false",
			"response :status=202",
			"response server=upstream",
			"probe.state=kept",
			"response.code=202",
			"response.headers.server=upstream",
			"done=2",
			"log=2",
			"request.path=/orders/7?page=2",
			"request.duration=1000000000",
			"response.code=202",
			"deleted=2",
		}
		if !slices.Equal(got, want) {
			t.Errorf("the filter reports\n%s\nwant\n%s", strings.Join(got, "\n"), strings.Join(want, "\n"))
		}
	})
}
