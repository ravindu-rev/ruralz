// Copyright 2027 Revington
// SPDX-License-Identifier: Apache-2.0

package pluginhost

import (
	"context"
	"fmt"
	"net/http"
	"net/url"
	"slices"
	"strings"
	"testing"

	"github.com/ravindu-rev/ruralz/internal/filter"
	"github.com/ravindu-rev/ruralz/internal/filter/filtertest"
	"github.com/ravindu-rev/ruralz/internal/phase"
	ht "github.com/ravindu-rev/ruralz/internal/pluginhost/pluginhosttest"
	"github.com/ravindu-rev/ruralz/internal/pluginhost/proxywasm"
	"github.com/ravindu-rev/ruralz/pkg/config/v1alpha1"
)

// filterVersions are the versions of the proxy-wasm ABI, as ht.NewFilter takes them.
func filterVersions() []string { return []string{"0.1.0", "0.2.0", "0.2.1"} }

// newest is the newest of them, for what no version does in its own way.
const newest = "0.2.1"

// everyCapability returns all Capabilities but for those that without takes away.
func everyCapability(without ...v1alpha1.Capability) []v1alpha1.Capability {
	all := (capSet(1)<<numCapabilities - 1).names()
	return slices.DeleteFunc(all, func(c v1alpha1.Capability) bool { return slices.Contains(without, c) })
}

// filterPlugin is the Plugin of the filter g in phases, with every Capability and a
// pool of one instance.
func filterPlugin(g *ht.Filter, phases ...v1alpha1.Phase) pluginOpts {
	return pluginOpts{
		name: "p", policy: "pol", abi: v1alpha1.PluginABIProxyWasm, bin: g.Encode(), phases: phases,
		caps: everyCapability(), capBytes: 4 * DefaultMemoryBytes,
	}
}

// instancesOf returns p with room for n instances in its pool.
func (p pluginOpts) instancesOf(n int64) pluginOpts {
	p.capBytes = 4 * n * DefaultMemoryBytes
	return p
}

// buildFilter builds the Filter of the one Plugin p, which is a filter.
func (h *harness) buildFilter(p pluginOpts, o buildOpts) (*pwFilter, error) {
	h.t.Helper()
	f, err := h.buildAny(context.Background(), h.bundleOf(p), p.policy, o)
	if err != nil {
		return nil, err
	}
	pf := f.(*pwFilter)
	h.t.Cleanup(func() { _ = pf.Close() })
	return pf, nil
}

// filter is buildFilter, or the failure of the test.
func (h *harness) filter(p pluginOpts, o buildOpts) *pwFilter {
	h.t.Helper()
	f, err := h.buildFilter(p, o)
	if err != nil {
		h.t.Fatalf("Build = %v", err)
	}
	return f
}

// inService returns the instances of the pool of f, the oldest first.
func inService(f *pwFilter) []*pwInstance {
	f.pool.mu.Lock()
	defer f.pool.mu.Unlock()
	var out []*pwInstance
	for pi := range f.pool.pw.all {
		out = append(out, pi)
	}
	slices.SortFunc(out, func(a, b *pwInstance) int { return a.number - b.number })
	return out
}

// sole returns the only instance of the pool of f.
func sole(t *testing.T, f *pwFilter) *pwInstance {
	t.Helper()
	all := inService(f)
	if len(all) != 1 {
		t.Fatalf("the pool has %d instances, want 1", len(all))
	}
	return all[0]
}

// mem returns the memory of pi.
func (pi *pwInstance) mem() ht.Memory { return pi.inst.mod.Memory() }

// run runs Phase ph of f for x.
func run(f *pwFilter, ph phase.Phase, x filter.Exchange) filter.Result {
	return f.Handle(context.Background(), ph, x)
}

// pass runs Phase ph of f for x, in which the filter goes on.
func pass(t *testing.T, f *pwFilter, ph phase.Phase, x filter.Exchange) {
	t.Helper()
	if r := run(f, ph, x); r.Outcome != filter.Continue {
		t.Fatalf("%s: Handle = %+v (%v), want Continue", ph, r, r.Err)
	}
}

// refusedWith runs Phase ph of f for x, in which the filter cannot decide, with code.
func refusedWith(t *testing.T, f *pwFilter, ph phase.Phase, x filter.Exchange, code string) filter.Result {
	t.Helper()
	r := run(f, ph, x)
	if r.Outcome != filter.CannotDecide || r.Code != code {
		t.Fatalf("%s: Handle = %+v (%v), want CannotDecide with %s", ph, r, r.Err, code)
	}
	return r
}

// posted is exchange for a request with a body.
func posted(hdr http.Header, body string) *filtertest.Exchange {
	x := exchange(hdr)
	x.MethodV = http.MethodPost
	x.ReceivedV = filter.Received{Authority: "api.example", ContentLength: int64(len(body)), Version: "HTTP/1.1"}
	x.Msg = &filtertest.Message{Hdr: x.Hdr, Raw: []byte(body)}
	return x
}

// answered gives x the response of its onResponse and onLog Phases.
func answered(x *filtertest.Exchange, status int, hdr http.Header, body string) *filtertest.Exchange {
	x.Msg = &filtertest.Message{Hdr: hdr, Code: status, Raw: []byte(body)}
	return x
}

// attempt gives x attempt n of the leg to the Upstream orders, for onUpstreamRequest.
func attempt(x *filtertest.Exchange, n int, hdr http.Header, length int64) *filtertest.Exchange {
	u := &url.URL{Scheme: "http", Host: "10.0.0.7:8080", Path: "/v1/orders", RawQuery: "q=1"}
	x.LegV = &filter.Leg{
		Upstream: "orders", Attempt: n, Endpoint: "10.0.0.7:8080",
		Request: &http.Request{Method: http.MethodPost, URL: u, Host: "orders.internal", Header: hdr, ContentLength: length},
	}
	x.Msg = &filtertest.Message{Hdr: hdr, Unavailable: true}
	return x
}

// arrived gives the attempt of x a response.
func arrived(x *filtertest.Exchange, status int, hdr http.Header, body string) *filtertest.Exchange {
	x.LegV.Response = &http.Response{StatusCode: status, Header: hdr, ContentLength: int64(len(body)), Body: http.NoBody}
	if body != "" {
		x.LegV.Response.Body = readCloser{strings.NewReader(body)}
	}
	x.Msg = &filtertest.Message{Hdr: hdr, Code: status, Raw: []byte(body)}
	return x
}

// readCloser is a body.
type readCloser struct{ *strings.Reader }

func (readCloser) Close() error { return nil }

// wantTrace fails unless the host has made the calls of want into pi, behind those of
// its start, and nothing else.
func wantTrace(t *testing.T, version string, pi *pwInstance, want ...string) {
	t.Helper()
	got := ht.Trace(version, pi.mem())
	start := slices.IndexFunc(got, func(s string) bool { return strings.HasPrefix(s, "proxy_on_configure(") })
	if got = got[start+1:]; !slices.Equal(got, want) {
		t.Errorf("calls into the filter =\n  %s\nwant\n  %s", strings.Join(got, "\n  "), strings.Join(want, "\n  "))
	}
}

// TestFilterPhases: the callbacks of a request at Gateway and Route scope, for every
// version: its context, its headers with the number of entries of the map and, from
// 0.2.0 on, whether the message ends there, its body as a whole, and after the
// response the three last callbacks in onLog.
func TestFilterPhases(t *testing.T) {
	for _, v := range filterVersions() {
		t.Run(v, func(t *testing.T) {
			h := newHarness(t)
			g := ht.NewFilter(v)
			g.All()
			f := h.filter(filterPlugin(g, v1alpha1.PhaseOnRequestHeaders, v1alpha1.PhaseOnRequestBody, v1alpha1.PhaseOnResponse, v1alpha1.PhaseOnLog), buildOpts{})
			pi := sole(t, f)
			if got, want := ht.Trace(v, pi.mem()), []string{"proxy_on_context_create(1,0)", "proxy_on_vm_start(1,0)", "proxy_on_configure(1,2)"}; !slices.Equal(got, want) {
				t.Errorf("start of the filter = %q, want %q", got, want)
			}
			x := posted(http.Header{"A": {"1"}, "B": {"2", "3"}}, "body")
			pass(t, f, phase.OnRequestHeaders, x)
			pass(t, f, phase.OnRequestBody, x)
			answered(x, 200, http.Header{"Content-Length": {"5"}}, "")
			pass(t, f, phase.OnResponse, x)
			pass(t, f, phase.OnLog, x)
			f.Finish(t.Context(), x)
			request, response := "proxy_on_request_headers(2,7,0)", "proxy_on_response_headers(2,2,0)"
			if v == "0.1.0" {
				request, response = "proxy_on_request_headers(2,7)", "proxy_on_response_headers(2,2)"
			}
			wantTrace(t, v, pi, "proxy_on_context_create(2,1)", request, "proxy_on_request_body(2,4,1)", response,
				"proxy_on_done(2)", "proxy_on_log(2)", "proxy_on_delete(2)")
			if x.State != nil || len(pi.contexts) != 0 || pi.pinned != 0 {
				t.Errorf("after the request: state %v, %d contexts, %d pinned, want none", x.State, len(pi.contexts), pi.pinned)
			}
			rec := h.rec("pol")
			for _, ph := range []phase.Phase{phase.OnRequestHeaders, phase.OnRequestBody, phase.OnResponse, phase.OnLog} {
				if got := rec.callCount(ph); got != 1 {
					t.Errorf("calls recorded in %s = %d, want 1", ph, got)
				}
			}
			if got := rec.allFailures(); len(got) > 0 {
				t.Errorf("failures = %v, want none", got)
			}
		})
	}
}

// TestFilterAttempts: at Upstream scope every attempt is a request of its own to the
// filter, which learns of one without a response only that it is over; the response has
// its headers and its body as a whole.
func TestFilterAttempts(t *testing.T) {
	h := newHarness(t)
	g := ht.NewFilter(newest)
	g.All()
	f := h.filter(filterPlugin(g, v1alpha1.PhaseOnUpstreamRequest, v1alpha1.PhaseOnUpstreamResponseHeaders, v1alpha1.PhaseOnUpstreamResponseBody), buildOpts{scope: phase.ScopeUpstream})
	pi := sole(t, f)
	x := posted(nil, "body")
	pass(t, f, phase.OnUpstreamRequest, attempt(x, 1, http.Header{"A": {"1"}}, 4))
	x.LegV.ErrorKind = "connect"
	pass(t, f, phase.OnUpstreamResponseHeaders, x)
	pass(t, f, phase.OnUpstreamRequest, attempt(x, 2, http.Header{}, 0))
	pass(t, f, phase.OnUpstreamResponseHeaders, arrived(x, 200, http.Header{"C": {"1"}}, "hello"))
	pass(t, f, phase.OnUpstreamResponseBody, x)
	f.Finish(t.Context(), x)
	wantTrace(t, newest, pi,
		"proxy_on_context_create(2,1)", "proxy_on_request_headers(2,5,0)", "proxy_on_done(2)", "proxy_on_delete(2)",
		"proxy_on_context_create(3,1)", "proxy_on_request_headers(3,4,1)", "proxy_on_response_headers(3,2,0)", "proxy_on_response_body(3,5,1)",
		"proxy_on_done(3)", "proxy_on_delete(3)")
}

// TestFilterMessagesWithoutBody: a message without a body ends with its headers, and the
// filter gets no callback for the body, whatever says that there is none.
func TestFilterMessagesWithoutBody(t *testing.T) {
	route := []v1alpha1.Phase{v1alpha1.PhaseOnRequestHeaders, v1alpha1.PhaseOnRequestBody, v1alpha1.PhaseOnResponse}
	leg := []v1alpha1.Phase{v1alpha1.PhaseOnUpstreamRequest, v1alpha1.PhaseOnUpstreamResponseHeaders, v1alpha1.PhaseOnUpstreamResponseBody}
	response := func(x *filtertest.Exchange, status int, hdr http.Header) *filtertest.Exchange {
		return answered(x, status, hdr, "")
	}
	for _, tc := range []struct {
		name string
		leg  bool
		// request has the request, and respond gives it its response.
		request *filtertest.Exchange
		respond func(x *filtertest.Exchange) *filtertest.Exchange
		want    []string
	}{
		{
			name: "a request without a body, and a response with one", request: posted(nil, ""),
			respond: func(x *filtertest.Exchange) *filtertest.Exchange { return response(x, 200, nil) },
			want:    []string{"proxy_on_request_headers(2,4,1)", "proxy_on_response_headers(2,1,0)"},
		},
		{
			name: "a response of length 0", request: posted(nil, "body"),
			respond: func(x *filtertest.Exchange) *filtertest.Exchange {
				return response(x, 200, http.Header{"Content-Length": {"0"}})
			},
			want: []string{"proxy_on_request_headers(2,4,0)", "proxy_on_request_body(2,4,1)", "proxy_on_response_headers(2,2,1)"},
		},
		{
			name: "a 204", request: posted(nil, ""),
			respond: func(x *filtertest.Exchange) *filtertest.Exchange { return response(x, 204, nil) },
			want:    []string{"proxy_on_request_headers(2,4,1)", "proxy_on_response_headers(2,1,1)"},
		},
		{
			name: "a 304", request: posted(nil, ""),
			respond: func(x *filtertest.Exchange) *filtertest.Exchange { return response(x, 304, nil) },
			want:    []string{"proxy_on_request_headers(2,4,1)", "proxy_on_response_headers(2,1,1)"},
		},
		{
			name: "the response to a HEAD", request: func() *filtertest.Exchange {
				x := posted(nil, "")
				x.MethodV = http.MethodHead
				return x
			}(),
			respond: func(x *filtertest.Exchange) *filtertest.Exchange {
				return response(x, 200, http.Header{"Content-Length": {"5"}})
			},
			want: []string{"proxy_on_request_headers(2,4,1)", "proxy_on_response_headers(2,2,1)"},
		},
		{
			name: "a body of an unknown length that is empty", request: func() *filtertest.Exchange {
				x := posted(nil, "")
				x.ReceivedV.ContentLength = -1
				return x
			}(),
			respond: func(x *filtertest.Exchange) *filtertest.Exchange { return response(x, 204, nil) },
			want:    []string{"proxy_on_request_headers(2,4,0)", "proxy_on_request_body(2,0,1)", "proxy_on_response_headers(2,1,1)"},
		},
		{
			name: "an Upstream's response without a body", leg: true, request: attempt(posted(nil, ""), 1, http.Header{}, 0),
			respond: func(x *filtertest.Exchange) *filtertest.Exchange { return arrived(x, 200, nil, "") },
			want:    []string{"proxy_on_request_headers(2,4,1)", "proxy_on_response_headers(2,1,1)"},
		},
		{
			name: "an Upstream's 304", leg: true, request: attempt(posted(nil, ""), 1, http.Header{}, 0),
			respond: func(x *filtertest.Exchange) *filtertest.Exchange { return arrived(x, 304, nil, "odd") },
			want:    []string{"proxy_on_request_headers(2,4,1)", "proxy_on_response_headers(2,1,1)"},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			h := newHarness(t)
			g := ht.NewFilter(newest)
			g.All()
			phases, o := route, buildOpts{}
			if tc.leg {
				phases, o = leg, buildOpts{scope: phase.ScopeUpstream}
			}
			f := h.filter(filterPlugin(g, phases...), o)
			for i, ph := range phases {
				if i == len(phases)-1 && !tc.leg || i == 1 && tc.leg {
					tc.respond(tc.request)
				}
				p, _ := phase.Parse(ph)
				pass(t, f, p, tc.request)
			}
			wantTrace(t, newest, sole(t, f), append([]string{"proxy_on_context_create(2,1)"}, tc.want...)...)
		})
	}
}

// TestFilterPhasesOfThePlugin: a filter has the callbacks of the Phases that
// spec.phases lists, and its context from the first of them on, be that onResponse or
// onLog; a response that the filter never saw the request of is none of its.
func TestFilterPhasesOfThePlugin(t *testing.T) {
	for _, tc := range []struct {
		name   string
		phases []v1alpha1.Phase
		// runs are the Phases that the request comes to: a Policy before this one may have
		// answered it.
		runs []phase.Phase
		want []string
	}{
		{
			name: "onResponse alone", phases: []v1alpha1.Phase{v1alpha1.PhaseOnResponse}, runs: []phase.Phase{phase.OnResponse},
			want: []string{"proxy_on_context_create(2,1)", "proxy_on_response_headers(2,1,0)", "proxy_on_done(2)", "proxy_on_delete(2)"},
		},
		{
			name: "onLog alone", phases: []v1alpha1.Phase{v1alpha1.PhaseOnLog}, runs: []phase.Phase{phase.OnLog},
			want: []string{"proxy_on_context_create(2,1)", "proxy_on_done(2)", "proxy_on_log(2)", "proxy_on_delete(2)"},
		},
		{
			name:   "the response to a request that another Policy answered",
			phases: []v1alpha1.Phase{v1alpha1.PhaseOnRequestHeaders, v1alpha1.PhaseOnResponse}, runs: []phase.Phase{phase.OnResponse},
		},
		{
			name:   "onLog of a request that another Policy answered",
			phases: []v1alpha1.Phase{v1alpha1.PhaseOnRequestHeaders, v1alpha1.PhaseOnResponse, v1alpha1.PhaseOnLog}, runs: []phase.Phase{phase.OnResponse, phase.OnLog},
			want: []string{"proxy_on_context_create(2,1)", "proxy_on_done(2)", "proxy_on_log(2)", "proxy_on_delete(2)"},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			h := newHarness(t)
			g := ht.NewFilter(newest)
			g.All()
			f := h.filter(filterPlugin(g, tc.phases...), buildOpts{})
			x := answered(posted(nil, ""), 200, nil, "")
			for _, ph := range tc.runs {
				pass(t, f, ph, x)
			}
			f.Finish(t.Context(), x)
			wantTrace(t, newest, sole(t, f), tc.want...)
		})
	}
}

// TestFilterWithoutCallbacks: what a filter does not export is not called, and a filter
// that exports the callbacks of its Phases alone runs.
func TestFilterWithoutCallbacks(t *testing.T) {
	h := newHarness(t)
	g := ht.NewFilter(newest)
	g.On("proxy_on_request_headers", nil, ht.I32Const(0))
	f := h.filter(filterPlugin(g, v1alpha1.PhaseOnRequestHeaders), buildOpts{})
	x := exchange(nil)
	pass(t, f, phase.OnRequestHeaders, x)
	f.Finish(t.Context(), x)
	if got, want := ht.Trace(newest, sole(t, f).mem()), []string{"proxy_on_request_headers(2,4,1)"}; !slices.Equal(got, want) {
		t.Errorf("calls into the filter = %q, want %q", got, want)
	}
}

// TestFilterRequestsHaveTheirOwnContext: requests that are in the filter at the same
// time have contexts of their own, whose numbers the host does not give out again while
// they are in use.
func TestFilterRequestsHaveTheirOwnContext(t *testing.T) {
	h := newHarness(t)
	g := ht.NewFilter(newest)
	g.All()
	f := h.filter(filterPlugin(g, v1alpha1.PhaseOnRequestHeaders, v1alpha1.PhaseOnLog), buildOpts{})
	pi := sole(t, f)
	a, b := exchange(nil), exchange(nil)
	pass(t, f, phase.OnRequestHeaders, a)
	pass(t, f, phase.OnRequestHeaders, b)
	pass(t, f, phase.OnLog, a)
	pi.last = 1<<32 - 2 // The next number is the last one, and those behind it start over.
	c, d := exchange(nil), exchange(nil)
	pass(t, f, phase.OnRequestHeaders, c)
	pass(t, f, phase.OnRequestHeaders, d)
	pi.last = 1<<32 - 1
	e := exchange(nil)
	pass(t, f, phase.OnRequestHeaders, e)
	wantTrace(t, newest, pi,
		"proxy_on_context_create(2,1)", "proxy_on_request_headers(2,4,1)",
		"proxy_on_context_create(3,1)", "proxy_on_request_headers(3,4,1)",
		"proxy_on_done(2)", "proxy_on_log(2)", "proxy_on_delete(2)",
		"proxy_on_context_create(4294967295,1)", "proxy_on_request_headers(4294967295,4,1)",
		"proxy_on_context_create(2,1)", "proxy_on_request_headers(2,4,1)",
		"proxy_on_context_create(4,1)", "proxy_on_request_headers(4,4,1)")
}

// probe is the body of a callback that calls host functions one after the other, with
// what each has to answer.
type probe struct {
	g     *ht.Filter
	code  []byte
	wants []func(t *testing.T, m ht.Memory)
}

// status adds the call of fn with args, which answers the status want.
func (p *probe) status(want int32, fn string, args ...any) {
	to := p.g.Cell()
	p.code = append(p.code, p.g.Do(to, fn, args...)...)
	p.wants = append(p.wants, func(t *testing.T, m ht.Memory) {
		t.Helper()
		if got := to.Int(m); got != want {
			t.Errorf("%s(%s) = status %d, want %d", fn, argsText(args), got, want)
		}
	})
}

// ok adds the call of fn with args, which succeeds.
func (p *probe) ok(fn string, args ...any) { p.status(proxywasm.StatusOK, fn, args...) }

// gives adds the call of fn with args and then the place of its answer, which is want.
func (p *probe) gives(want, fn string, args ...any) {
	out := p.g.Out()
	p.ok(fn, append(slices.Clone(args), out)...)
	p.reads(out, want, fn, args)
}

// reads adds that the call of fn with args left want in out.
func (p *probe) reads(out ht.Out, want, fn string, args []any) {
	p.wants = append(p.wants, func(t *testing.T, m ht.Memory) {
		t.Helper()
		if got, ok := out.Value(m); !ok || got != want {
			t.Errorf("%s(%s) gives %q (written %t), want %q", fn, argsText(args), got, ok, want)
		}
	})
}

// fails adds the call of fn with args and then the place of an answer, which has the
// status want and writes nothing there.
func (p *probe) fails(want int32, fn string, args ...any) {
	out := p.g.Out()
	p.status(want, fn, append(slices.Clone(args), out)...)
	p.wants = append(p.wants, func(t *testing.T, m ht.Memory) {
		t.Helper()
		if got, ok := out.Value(m); ok {
			t.Errorf("%s(%s) fails and gives %q", fn, argsText(args), got)
		}
	})
}

// number adds the call of fn with args and then the place of a number, which is want.
// wide tells that it has 64 bits.
func (p *probe) number(want uint64, wide bool, fn string, args ...any) {
	to := p.g.Cell()
	p.ok(fn, append(slices.Clone(args), to)...)
	p.wants = append(p.wants, func(t *testing.T, m ht.Memory) {
		t.Helper()
		got := to.Long(m)
		if !wide {
			got = uint64(uint32(to.Int(m))) //nolint:gosec // G115: an i32 is its bit pattern.
		}
		if got != want {
			t.Errorf("%s(%s) gives %d, want %d", fn, argsText(args), got, want)
		}
	})
}

// check compares the answers in the memory of pi.
func (p *probe) check(t *testing.T, pi *pwInstance) {
	t.Helper()
	for _, want := range p.wants {
		want(t, pi.mem())
	}
}

// argsText writes the arguments of a call for a failure.
func argsText(args []any) string {
	var out []string
	for _, a := range args {
		switch v := a.(type) {
		case string:
			out = append(out, fmt.Sprintf("%q", v))
		case []byte, ht.Out, ht.Cell:
		default:
			out = append(out, fmt.Sprint(v))
		}
	}
	return strings.Join(out, ", ")
}
