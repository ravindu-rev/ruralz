// Copyright 2027 Revington
// SPDX-License-Identifier: Apache-2.0

package pluginhost

import (
	"net/http"
	"slices"
	"strings"
	"testing"

	"github.com/ravindu-rev/ruralz/internal/phase"
	ht "github.com/ravindu-rev/ruralz/internal/pluginhost/pluginhosttest"
	"github.com/ravindu-rev/ruralz/internal/pluginhost/proxywasm"
	"github.com/ravindu-rev/ruralz/pkg/config/v1alpha1"
)

// capabilityCase is a call of a host function in a Phase and the Capabilities without
// one of which the Policy must not make it.
type capabilityCase struct {
	fn    string
	args  []any
	phase v1alpha1.Phase
	needs []v1alpha1.Capability
}

// capabilityCases has a call of every host function with a Capability, and for the
// functions that serve several things one for each of them.
func capabilityCases() []capabilityCase {
	const (
		headers, body, answer, answerBody = v1alpha1.PhaseOnRequestHeaders, v1alpha1.PhaseOnRequestBody, v1alpha1.PhaseOnResponse, v1alpha1.PhaseOnUpstreamResponseBody
		metadata, readHeaders             = v1alpha1.CapabilityRequestMetadataRead, v1alpha1.CapabilityRequestHeadersRead
		writeHeaders, readBody, writeBody = v1alpha1.CapabilityRequestHeadersWrite, v1alpha1.CapabilityRequestBodyRead, v1alpha1.CapabilityRequestBodyWrite
		readAnswer, writeAnswer           = v1alpha1.CapabilityResponseHeadersRead, v1alpha1.CapabilityResponseHeadersWrite
		readAnswerBody, writeAnswerBody   = v1alpha1.CapabilityResponseBodyRead, v1alpha1.CapabilityResponseBodyWrite
		metrics                           = v1alpha1.CapabilityMetricsWrite
	)
	const place, far = 64, 72 // addresses for answers that nobody reads
	one := func(c ...v1alpha1.Capability) []v1alpha1.Capability { return c }
	return []capabilityCase{
		{fnLog, []any{2, "a line"}, headers, one(v1alpha1.CapabilityLogWrite)},
		{"proxy_get_current_time_nanoseconds", []any{place}, headers, one(v1alpha1.CapabilityClockRead)},
		{fnTick, []any{1000}, headers, one(v1alpha1.CapabilityClockRead)},

		{fnGetBuffer, []any{0, 0, -1, place, far}, body, one(readBody)},
		{fnBufferStatus, []any{0, place, far}, body, one(readBody)},
		{fnSetBuffer, []any{0, 0, -1, "b"}, body, one(writeBody)},
		{fnGetBuffer, []any{1, 0, -1, place, far}, answerBody, one(readAnswerBody)},
		{fnBufferStatus, []any{1, place, far}, answerBody, one(readAnswerBody)},
		{fnSetBuffer, []any{1, 0, -1, "b"}, answerBody, one(writeAnswerBody)},

		{fnMapSize, []any{mapRequest, place}, headers, one(metadata, readHeaders)},
		{fnMapPairs, []any{mapRequest, place, far}, headers, one(metadata, readHeaders)},
		{fnMapValue, []any{mapRequest, "x-a", place, far}, headers, one(readHeaders)},
		{fnMapValue, []any{mapRequest, ":path", place, far}, headers, one(metadata)},
		{fnMapValue, []any{mapRequest, "host", place, far}, headers, one(metadata)},
		{fnMapSize, []any{mapResponse, place}, answer, one(readAnswer)},
		{fnMapPairs, []any{mapResponse, place, far}, answer, one(readAnswer)},
		{fnMapValue, []any{mapResponse, "x-a", place, far}, answer, one(readAnswer)},
		{fnMapValue, []any{mapResponse, ":status", place, far}, answer, one(readAnswer)},
		{fnSetPairs, []any{mapRequest, ht.Pairs("x-b", "1")}, headers, one(writeHeaders)},
		{fnAddValue, []any{mapRequest, "x-b", "1"}, headers, one(writeHeaders)},
		{fnReplace, []any{mapRequest, "x-b", "1"}, headers, one(writeHeaders)},
		{fnReplace, []any{mapRequest, ":path", "/b"}, headers, one(writeHeaders)},
		{fnRemove, []any{mapRequest, "x-b"}, headers, one(writeHeaders)},
		{fnSetPairs, []any{mapResponse, ht.Pairs("x-b", "1")}, answer, one(writeAnswer)},
		{fnAddValue, []any{mapResponse, "x-b", "1"}, answer, one(writeAnswer)},
		{fnReplace, []any{mapResponse, "x-b", "1"}, answer, one(writeAnswer)},
		{fnRemove, []any{mapResponse, "x-b"}, answer, one(writeAnswer)},

		{fnRespond, []any{200, "", "", "", -1}, headers, one(v1alpha1.CapabilityResponseSend)},
		{fnClose, []any{0}, headers, one(v1alpha1.CapabilityResponseSend)},

		{fnSetShared, []any{"k", "v", 0}, headers, one(v1alpha1.CapabilityStateWrite)},
		{fnGetShared, []any{"k", place, far, 80}, headers, one(v1alpha1.CapabilityStateRead)},

		{fnDefine, []any{0, "m", place}, headers, one(metrics)},
		{fnIncrement, []any{1, int64(1)}, headers, one(metrics)},
		{fnRecord, []any{1, int64(1)}, headers, one(metrics)},
		{fnGetMetric, []any{1, place}, headers, one(metrics)},

		{fnProperty, []any{path("request.path"), place, far}, headers, one(metadata)},
		{fnProperty, []any{path("source.address"), place, far}, headers, one(metadata)},
		{fnProperty, []any{path("route_name"), place, far}, headers, one(metadata)},
		{fnProperty, []any{path("request.referer"), place, far}, headers, one(readHeaders)},
		{fnProperty, []any{path("request.headers.x-a"), place, far}, headers, one(readHeaders)},
		{fnProperty, []any{path("request.headers.:path"), place, far}, headers, one(metadata)},
		{fnProperty, []any{path("request.headers"), place, far}, headers, one(metadata, readHeaders)},
		{fnProperty, []any{path("response.code"), place, far}, answer, one(readAnswer)},
		{fnProperty, []any{path("response.headers.x-a"), place, far}, answer, one(readAnswer)},
		{fnSetProperty, []any{"mine", "1"}, headers, one(v1alpha1.CapabilityContextUse)},

		{"wasi.fd_write", []any{1, 0, 0, place}, headers, one(v1alpha1.CapabilityLogWrite)},
		{"wasi.clock_time_get", []any{0, int64(1), place}, headers, one(v1alpha1.CapabilityClockRead)},
		{"wasi.random_get", []any{place, 8}, headers, one(v1alpha1.CapabilityRandomRead)},

		// What needs none.
		{"proxy_get_log_level", []any{place}, headers, nil},
		{"proxy_get_configuration", []any{place, far}, headers, nil},
		{fnGetBuffer, []any{7, 0, -1, place, far}, headers, nil},
		{fnMapPairs, []any{mapRequestTrailers, place, far}, headers, nil},
		{fnContinue, []any{0}, headers, nil},
		{"proxy_get_status", []any{80, place, far}, headers, nil},
		{fnProperty, []any{"plugin_name", place, far}, headers, nil},
		{"proxy_call_foreign_function", []any{"f", "", place, far}, headers, nil},
		{fnEffective, []any{1}, headers, nil},
		{"proxy_done", nil, headers, nil},
		{"proxy_http_call", []any{0, 0, 0, 0, 0, 0, 0, 0, 0, 0}, headers, nil},
		{"wasi.fd_close", []any{1}, headers, nil},
		{"wasi.sched_yield", nil, headers, nil},
	}
}

// TestFilterCapabilities: a host function works with the Capabilities of what it is asked
// for and no other one; without one of them the callback fails with RZ-PLG-006, whatever
// the filter makes of the answer, InternalFailure, and the instance goes on.
func TestFilterCapabilities(t *testing.T) {
	build := func(t *testing.T, tc capabilityCase, caps []v1alpha1.Capability) (*pwFilter, ht.Cell, phase.Phase) {
		t.Helper()
		h := newHarness(t)
		p := newProbe(newest, tc.fn)
		status := p.g.Cell()
		p.code = p.g.Do(status, tc.fn, tc.args...)
		ph, _ := phase.Parse(tc.phase)
		opts := filterPlugin(p.in(filterCallback(ph)), tc.phase)
		opts.caps = caps
		o := buildOpts{}
		if tc.phase == v1alpha1.PhaseOnUpstreamResponseBody {
			o.scope = phase.ScopeUpstream
		}
		return h.filter(opts, o), status, ph
	}
	for _, tc := range capabilityCases() {
		name := tc.fn + "(" + argsText(tc.args) + ") in " + string(tc.phase)
		t.Run(name, func(t *testing.T) {
			f, _, ph := build(t, tc, tc.needs)
			if r := run(f, ph, inPhaseOf(tc.phase, http.Header{"X-A": {"1"}})); r.Code != "" {
				t.Errorf("with %v: Handle = %+v (%v), want no failure", tc.needs, r, r.Err)
			}
			for _, without := range tc.needs {
				f, status, ph := build(t, tc, everyCapability(without))
				pi := sole(t, f)
				r := refusedWith(t, f, ph, inPhaseOf(tc.phase, http.Header{"X-A": {"1"}}), CodeMisuse)
				want := strings.TrimPrefix(tc.fn, "wasi.") + " needs the Capability " + string(without) + ", which the Plugin does not have"
				if r.Err == nil || !strings.Contains(r.Err.Error(), want) {
					t.Errorf("the failure is %v, want %q", r.Err, want)
				}
				if got := status.Int(pi.mem()); got != proxywasm.StatusInternalFailure && !strings.HasPrefix(tc.fn, "wasi.") {
					t.Errorf("the function answers %d, want InternalFailure", got)
				}
				if pi != sole(t, f) {
					t.Error("the instance was replaced, want it kept: nothing trapped")
				}
			}
		})
	}
	tested := map[string]bool{}
	for _, tc := range capabilityCases() {
		tested[tc.fn] = true
	}
	for _, f := range filterFuncs() {
		if !tested[f.name] && !f.unserved && !f.maybeVoid && f.name != "emscripten_notify_memory_growth" && f.name != "pthread_equal" {
			t.Errorf("no case for %s", f.name)
		}
	}
}

// TestFilterTrapBehindADenial: an SDK that does not know the answer to a function that the
// Plugin may not use panics. The failure still says what the Plugin lacks, and the
// instance is lost as after any trap.
func TestFilterTrapBehindADenial(t *testing.T) {
	h := newHarness(t)
	g := ht.NewFilter(newest, fnSetShared)
	g.On(onHeaders, nil,
		ht.LocalGet(0), ht.I32Const(3), ht.Op(ht.OpI32Eq), ht.If(ht.BlockEmpty),
		g.Call(fnSetShared, "k", "v", 0), ht.If(ht.BlockEmpty), ht.Op(ht.OpUnreachable), ht.End(), ht.End(),
		ht.I32Const(0))
	g.All()
	opts := filterPlugin(g, v1alpha1.PhaseOnRequestHeaders, v1alpha1.PhaseOnResponse)
	opts.caps = everyCapability(v1alpha1.CapabilityStateWrite)
	f := h.filter(opts, buildOpts{})
	pi := sole(t, f)
	other, x := posted(nil, ""), posted(nil, "")
	pass(t, f, phase.OnRequestHeaders, other)
	r := refusedWith(t, f, phase.OnRequestHeaders, x, CodeMisuse)
	if !strings.Contains(r.Err.Error(), fnSetShared) {
		t.Errorf("the failure is %v, want one that names the function", r.Err)
	}
	// The other request of the instance did nothing of that kind.
	refusedWith(t, f, phase.OnResponse, answered(other, 200, nil, ""), CodeTrap)
	eventually(t, "a new instance", func() bool { return slices.ContainsFunc(inService(f), func(o *pwInstance) bool { return o != pi }) })
	if got := h.rec("pol").allFailures(); got[CodeMisuse] != 1 || got[CodeTrap] != 1 || len(got) != 2 {
		t.Errorf("failures = %v, want one of each", got)
	}
}
