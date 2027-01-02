// Copyright 2027 Revington
// SPDX-License-Identifier: Apache-2.0

package pluginhost

import (
	"context"
	"encoding/binary"
	"log/slog"
	"maps"
	"net/http"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/ravindu-rev/ruralz/internal/filter"
	"github.com/ravindu-rev/ruralz/internal/filter/filtertest"
	"github.com/ravindu-rev/ruralz/internal/jsonval"
	"github.com/ravindu-rev/ruralz/internal/phase"
	ht "github.com/ravindu-rev/ruralz/internal/pluginhost/pluginhosttest"
	"github.com/ravindu-rev/ruralz/internal/pluginhost/proxywasm"
	"github.com/ravindu-rev/ruralz/pkg/config/v1alpha1"
)

// The functions that the tests of this file call.
const (
	fnGetBuffer    = "proxy_get_buffer_bytes"
	fnSetBuffer    = "proxy_set_buffer_bytes"
	fnBufferStatus = "proxy_get_buffer_status"
	fnRespond      = "proxy_send_local_response"
	fnClose        = "proxy_close_stream"
	fnContinue     = "proxy_continue_stream"
	fnLog          = "proxy_log"
	fnSetShared    = "proxy_set_shared_data"
	fnGetShared    = "proxy_get_shared_data"
	fnDefine       = "proxy_define_metric"
	fnIncrement    = "proxy_increment_metric"
	fnRecord       = "proxy_record_metric"
	fnGetMetric    = "proxy_get_metric"
	fnEffective    = "proxy_set_effective_context"
	fnProperty     = "proxy_get_property"
	fnSetProperty  = "proxy_set_property"
	fnTick         = "proxy_set_tick_period_milliseconds"
)

// TestFilterReadsBuffers: a body callback reads any part of its body, and nothing behind
// its end; the configuration is there in every callback, and that of the VM is empty; a
// body of another callback, and what this host never has, is not found.
func TestFilterReadsBuffers(t *testing.T) {
	const missing, bad = proxywasm.StatusNotFound, proxywasm.StatusBadArgument
	h := newHarness(t)
	body, headers := newProbe(newest, fnGetBuffer, fnBufferStatus), &probe{}
	headers.g = body.g
	for _, tc := range []struct {
		start, most int
		want        string
	}{
		{0, -1, "hello world"},
		{0, 11, "hello world"},
		{6, 100, "world"},
		{6, 3, "wor"},
		{3, 0, ""},
		{11, 5, ""},
		{50, 5, ""},
		{-1, -1, ""},
	} {
		body.gives(tc.want, fnGetBuffer, proxywasm.BufferRequestBody, tc.start, tc.most)
	}
	for _, p := range []*probe{body, headers} {
		p.gives("", fnGetBuffer, proxywasm.BufferVMConfiguration, 0, -1)
		p.gives(`{"a":1}`, fnGetBuffer, proxywasm.BufferPluginConfiguration, 0, -1)
		for _, id := range []uint32{
			proxywasm.BufferResponseBody, proxywasm.BufferDownstreamData, proxywasm.BufferUpstreamData,
			proxywasm.BufferHTTPCallResponseBody, proxywasm.BufferGRPCCallMessage, proxywasm.BufferForeignFunctionArguments,
		} {
			p.fails(missing, fnGetBuffer, id, 0, -1)
			p.status(missing, fnBufferStatus, id, p.g.Cell(), p.g.Cell())
		}
		p.fails(bad, fnGetBuffer, 9, 0, -1)
		p.fails(bad, fnGetBuffer, -1, 0, -1)
	}
	headers.fails(missing, fnGetBuffer, proxywasm.BufferRequestBody, 0, -1)
	size, flags := body.g.Cell(), body.g.Cell()
	body.ok(fnBufferStatus, proxywasm.BufferRequestBody, size, flags)
	body.wants = append(body.wants, func(t *testing.T, m ht.Memory) {
		if size.Int(m) != 11 || flags.Int(m) != 0 {
			t.Errorf("the body has %d bytes and the flags %d, want 11 and none", size.Int(m), flags.Int(m))
		}
	})
	headers.g.On(onHeaders, nil, headers.code, ht.I32Const(0))
	p := filterPlugin(body.in(onBody), v1alpha1.PhaseOnRequestHeaders, v1alpha1.PhaseOnRequestBody)
	p.config = map[string]any{"a": 1}
	f := h.filter(p, buildOpts{})
	x := posted(nil, "hello world")
	pass(t, f, phase.OnRequestHeaders, x)
	pass(t, f, phase.OnRequestBody, x)
	body.check(t, sole(t, f))
	headers.check(t, sole(t, f))
}

// TestFilterReadsAnUnreadableBody: a body that the Node cannot give to the Phase is not
// found, and a body that it fails to read is its own failure, for which the filter is
// not asked.
func TestFilterReadsAnUnreadableBody(t *testing.T) {
	h := newHarness(t)
	g := ht.NewFilter(newest)
	g.All()
	f := h.filter(filterPlugin(g, v1alpha1.PhaseOnRequestBody), buildOpts{})
	x := posted(nil, "body")
	x.Msg = &filtertest.Message{Unavailable: true}
	r := run(f, phase.OnRequestBody, x)
	if r.Outcome != filter.CannotDecide || r.Code != "" {
		t.Errorf("Handle without a body = %+v, want CannotDecide without a code of the Plugin host", r)
	}
	wantTrace(t, newest, sole(t, f))
}

// TestFilterWritesBuffers: the bytes of a write take the place of a part of the body, go
// ahead of it or behind it; the rest of the callback reads the new body.
func TestFilterWritesBuffers(t *testing.T) {
	for _, tc := range []struct {
		name        string
		start, size int
		value       string
		want        string
	}{
		{"the whole body", 0, -1, "new", "new"},
		{"nothing in its place", 0, -1, "", ""},
		{"ahead of it", 0, 0, "new ", "new hello"},
		{"behind it", 5, 0, " new", "hello new"},
		{"behind it, as the SDKs do it", -1, 0, " new", "hello new"},
		{"behind it, with a size", 100, 7, " new", "hello new"},
		{"a part of it", 1, 3, "EY", "hEYo"},
		{"the end of it", 3, 100, "p", "help"},
	} {
		for _, side := range []struct {
			name     string
			phase    v1alpha1.Phase
			scope    phase.Scope
			callback string
			buffer   uint32
		}{
			{"request", v1alpha1.PhaseOnRequestBody, phase.ScopeRoute, onBody, proxywasm.BufferRequestBody},
			{"response", v1alpha1.PhaseOnUpstreamResponseBody, phase.ScopeUpstream, onAnswerBody, proxywasm.BufferResponseBody},
		} {
			t.Run(tc.name+" of a "+side.name, func(t *testing.T) {
				h := newHarness(t)
				p := newProbe(newest, fnSetBuffer, fnGetBuffer)
				p.ok(fnSetBuffer, side.buffer, tc.start, tc.size, tc.value)
				p.gives(tc.want, fnGetBuffer, side.buffer, 0, -1)
				f := h.filter(filterPlugin(p.in(side.callback), side.phase), buildOpts{scope: side.scope})
				x := posted(nil, "hello")
				if side.scope == phase.ScopeUpstream {
					arrived(attempt(x, 1, http.Header{}, 0), 200, nil, "hello")
				}
				m := x.Msg.(*filtertest.Message)
				m.Budget = &x.Budget
				ph, _ := phase.Parse(side.phase)
				pass(t, f, ph, x)
				p.check(t, sole(t, f))
				if string(m.Raw) != tc.want {
					t.Errorf("body = %q, want %q", m.Raw, tc.want)
				}
				if want := jsonval.AllocSize(int64(len(m.Raw)), false); x.Budget.Reserved != want {
					t.Errorf("%d bytes reserved for a body of %d, want %d", x.Budget.Reserved, len(m.Raw), want)
				}
			})
		}
	}
}

// TestFilterBufferWriteRefused: a write that the Node cannot take changes nothing and
// leaves nothing reserved: past the limit of the body, without room in the buffer
// budget, and to a buffer that the callback does not change.
func TestFilterBufferWriteRefused(t *testing.T) {
	const missing, bad, failed = proxywasm.StatusNotFound, proxywasm.StatusBadArgument, proxywasm.StatusInternalFailure
	for _, tc := range []struct {
		name   string
		leg    bool
		limits filter.Limits
		// of is the limit of the Upstream itself, 0 for none.
		of     int64
		full   bool
		buffer uint32
		value  string
		want   int32
	}{
		{name: "past the limit of a request", limits: filter.Limits{MaxRequestBodyBytes: 7}, value: "12345678", want: failed},
		{name: "past the limit of a response", leg: true, limits: filter.Limits{MaxResponseBodyBytes: 7}, buffer: proxywasm.BufferResponseBody, value: "12345678", want: failed},
		{name: "past the limit of the Upstream", leg: true, limits: filter.Limits{MaxResponseBodyBytes: 100}, of: 7, buffer: proxywasm.BufferResponseBody, value: "12345678", want: failed},
		{name: "without room", full: true, value: "1", want: failed},
		{name: "a response body of a request", buffer: proxywasm.BufferResponseBody, value: "1", want: missing},
		{name: "the configuration", buffer: proxywasm.BufferPluginConfiguration, value: "1", want: bad},
		{name: "the configuration of the VM", buffer: proxywasm.BufferVMConfiguration, value: "1", want: bad},
		{name: "a buffer that there is none of", buffer: 9, value: "1", want: bad},
		{name: "the data of a connection", buffer: proxywasm.BufferDownstreamData, value: "1", want: missing},
	} {
		t.Run(tc.name, func(t *testing.T) {
			h := newHarness(t)
			p := newProbe(newest, fnSetBuffer)
			p.status(tc.want, fnSetBuffer, tc.buffer, 0, -1, tc.value)
			ph, scope, callback := v1alpha1.PhaseOnRequestBody, phase.ScopeRoute, onBody
			if tc.leg {
				ph, scope, callback = v1alpha1.PhaseOnUpstreamResponseBody, phase.ScopeUpstream, onAnswerBody
			}
			f := h.filter(filterPlugin(p.in(callback), ph), buildOpts{scope: scope, limits: tc.limits})
			x := posted(nil, "hello")
			if tc.leg {
				arrived(attempt(x, 1, http.Header{}, 0), 200, nil, "hello")
				x.LegV.MaxBodyBytes = tc.of
			}
			x.Budget.Exhausted = tc.full
			parsed, _ := phase.Parse(ph)
			pass(t, f, parsed, x)
			p.check(t, sole(t, f))
			if got := string(x.Msg.(*filtertest.Message).Raw); got != "hello" || x.Budget.Reserved != 0 {
				t.Errorf("body = %q with %d bytes reserved, want it as it was", got, x.Budget.Reserved)
			}
		})
	}
	t.Run("up to the limit", func(t *testing.T) {
		h := newHarness(t)
		p := newProbe(newest, fnSetBuffer)
		p.ok(fnSetBuffer, proxywasm.BufferRequestBody, 0, -1, "1234567")
		f := h.filter(filterPlugin(p.in(onBody), v1alpha1.PhaseOnRequestBody), buildOpts{limits: filter.Limits{MaxRequestBodyBytes: 7}})
		pass(t, f, phase.OnRequestBody, posted(nil, "hello"))
		p.check(t, sole(t, f))
	})
	t.Run("by a message that does not take it", func(t *testing.T) {
		h := newHarness(t)
		p := newProbe(newest, fnSetBuffer)
		p.status(failed, fnSetBuffer, proxywasm.BufferRequestBody, 0, -1, "1")
		f := h.filter(filterPlugin(p.in(onBody), v1alpha1.PhaseOnRequestBody), buildOpts{})
		x := posted(nil, "hello")
		x.Msg = &refusing{filtertest.Message{Raw: []byte("hello")}}
		pass(t, f, phase.OnRequestBody, x)
		p.check(t, sole(t, f))
		if x.Budget.Reserved != 0 {
			t.Errorf("%d bytes stay reserved, want none", x.Budget.Reserved)
		}
	})
}

// TestFilterLogs: a filter writes guest log lines under the levels of the Node, with the
// limits and the redaction of every guest, and a level that there is none of is a wrong
// argument.
func TestFilterLogs(t *testing.T) {
	h := newHarness(t)
	p := newProbe(newest, fnLog)
	for level, name := range []string{"trace", "debug", "info", "warn", "error", "critical"} {
		p.ok(fnLog, level, "a "+name+" line")
	}
	p.ok(fnLog, 2, "the token Bearer abcdef")
	p.ok(fnLog, 2, strings.Repeat("x", logMessageBytes+1))
	p.ok(fnLog, 2, "")
	p.status(proxywasm.StatusBadArgument, fnLog, 6, "no such level")
	p.status(proxywasm.StatusBadArgument, fnLog, -1, "no such level")
	opts := filterPlugin(p.in(onHeaders), v1alpha1.PhaseOnRequestHeaders)
	opts.caps = everyCapability(v1alpha1.CapabilityCredentialsRead)
	f := h.filter(opts, buildOpts{})
	pass(t, f, phase.OnRequestHeaders, posted(http.Header{"Authorization": {"Bearer abcdef"}}, ""))
	p.check(t, sole(t, f))
	lines := strings.Split(h.logs.String(), "\n")
	for text, level := range map[string]string{
		`"a trace line"`: "DEBUG", `"a debug line"`: "DEBUG", `"a info line"`: "INFO", `"a warn line"`: "WARN",
		`"a error line"`: "ERROR", `"a critical line"`: "ERROR", `"the token [REDACTED]"`: "INFO",
	} {
		i := slices.IndexFunc(lines, func(s string) bool { return strings.Contains(s, text) })
		if i < 0 || !strings.Contains(lines[i], "level="+level+" ") || !strings.Contains(lines[i], "policy=pol plugin=p truncated=false phase=onRequestHeaders") {
			t.Errorf("no log line of level %s with %s in\n%s", level, text, h.logs.String())
		}
	}
	if strings.Contains(h.logs.String(), "no such level") {
		t.Error("a line with a level that there is none of is in the log")
	}
	rec := h.rec("pol")
	if rec.logs != [3]int{8, 1, 0} {
		t.Errorf("lines written, truncated and dropped = %v, want 8, 1 and 0", rec.logs)
	}
}

// TestFilterLogLevel: a filter learns the lowest level that the Node writes.
func TestFilterLogLevel(t *testing.T) {
	for want, level := range map[uint64]slog.Level{1: slog.LevelDebug, 2: slog.LevelInfo, 3: slog.LevelWarn, 4: slog.LevelError} {
		t.Run(level.String(), func(t *testing.T) {
			h := newHarnessWith(t, func(o *Options) {
				o.Logger = slog.New(slog.NewTextHandler(&logBuffer{}, &slog.HandlerOptions{Level: level}))
			})
			p := newProbe(newest, "proxy_get_log_level")
			p.number(want, false, "proxy_get_log_level")
			f := h.filter(filterPlugin(p.in(onHeaders), v1alpha1.PhaseOnRequestHeaders), buildOpts{})
			pass(t, f, phase.OnRequestHeaders, posted(nil, ""))
			p.check(t, sole(t, f))
		})
	}
}

// TestFilterTime: the time of a filter is that of the Node's clock.
func TestFilterTime(t *testing.T) {
	const fn = "proxy_get_current_time_nanoseconds"
	h := newHarness(t)
	p := newProbe(newest, fn)
	now := epoch().Add(3 * time.Second)
	p.number(uint64(now.UnixNano()), true, fn)
	f := h.filter(filterPlugin(p.in(onHeaders), v1alpha1.PhaseOnRequestHeaders), buildOpts{})
	h.clk.Advance(3 * time.Second)
	pass(t, f, phase.OnRequestHeaders, posted(nil, ""))
	p.check(t, sole(t, f))
}

// answerPhases are the Phases in which a filter may answer, with what a test needs to
// run one of them.
func answerPhases() []struct {
	phase    v1alpha1.Phase
	scope    phase.Scope
	callback string
} {
	return []struct {
		phase    v1alpha1.Phase
		scope    phase.Scope
		callback string
	}{
		{v1alpha1.PhaseOnRequestHeaders, phase.ScopeRoute, onHeaders},
		{v1alpha1.PhaseOnRequestBody, phase.ScopeRoute, onBody},
		{v1alpha1.PhaseOnUpstreamRequest, phase.ScopeUpstream, onHeaders},
		{v1alpha1.PhaseOnUpstreamResponseHeaders, phase.ScopeUpstream, onAnswer},
		{v1alpha1.PhaseOnUpstreamResponseBody, phase.ScopeUpstream, onAnswerBody},
		{v1alpha1.PhaseOnResponse, phase.ScopeRoute, onAnswer},
	}
}

// inPhaseOf returns an Exchange in Phase ph, with a body on both sides.
func inPhaseOf(ph v1alpha1.Phase, hdr http.Header) *filtertest.Exchange {
	x := posted(hdr, "hello")
	switch ph {
	case v1alpha1.PhaseOnUpstreamRequest:
		attempt(x, 1, x.Hdr, 5)
	case v1alpha1.PhaseOnUpstreamResponseHeaders, v1alpha1.PhaseOnUpstreamResponseBody:
		arrived(attempt(x, 1, x.Hdr, 5), 200, http.Header{}, "world")
	case v1alpha1.PhaseOnResponse, v1alpha1.PhaseOnLog:
		answered(x, 200, http.Header{}, "world")
	default:
	}
	return x
}

// TestFilterAnswers: proxy_send_local_response answers the request in every Phase before
// the response is committed, whatever the callback returns, and once; the fields that
// the Node makes itself are left out of the header, and the body is reserved.
func TestFilterAnswers(t *testing.T) {
	for _, tc := range answerPhases() {
		for _, action := range []int32{0, 1} {
			t.Run(string(tc.phase), func(t *testing.T) {
				h := newHarness(t)
				p := newProbe(newest, fnRespond)
				p.ok(fnRespond, 403, "details for a log", "denied", ht.Pairs("x-a", "1", "X-A", "2", "content-length", "99", "connection", "close"), -1)
				p.status(proxywasm.StatusBadArgument, fnRespond, 200, "", "", "", -1)
				p.g.On(tc.callback, nil, p.code, ht.I32Const(action))
				p.g.All()
				f := h.filter(filterPlugin(p.g, tc.phase), buildOpts{scope: tc.scope})
				ph, _ := phase.Parse(tc.phase)
				x := inPhaseOf(tc.phase, nil)
				r := run(f, ph, x)
				p.check(t, sole(t, f))
				if r.Outcome != filter.Respond || r.Response == nil {
					t.Fatalf("Handle = %+v (%v), want an answer", r, r.Err)
				}
				if r.Response.Status != 403 || string(r.Response.Body) != "denied" ||
					!maps.EqualFunc(r.Response.Header, http.Header{"X-A": {"1", "2"}}, slices.Equal) {
					t.Errorf("answer = %d %v %q", r.Response.Status, r.Response.Header, r.Response.Body)
				}
				if want := jsonval.AllocSize(int64(len("denied")), false); x.Budget.Reserved != want {
					t.Errorf("%d bytes reserved for the body, want %d", x.Budget.Reserved, want)
				}
				if got := h.rec("pol").allFailures(); len(got) > 0 {
					t.Errorf("failures = %v, want none", got)
				}
			})
		}
	}
}

// TestFilterAnswerRefused: an answer that the Node cannot give is a wrong argument, or a
// failure when its body has no room; the request goes on and nothing stays reserved.
func TestFilterAnswerRefused(t *testing.T) {
	const bad, failed, invalid = proxywasm.StatusBadArgument, proxywasm.StatusInternalFailure, proxywasm.StatusInvalidMemoryAccess
	const out = 1 << 30
	for _, tc := range []struct {
		name string
		args []any
		want int32
	}{
		{"an informational status", []any{199, "", "", "", -1}, bad},
		{"no status", []any{0, "", "", "", -1}, bad},
		{"a status over 599", []any{600, "", "", "", -1}, bad},
		{"a negative status", []any{-1, "", "", "", -1}, bad},
		{"a name that is none", []any{200, "", "", ht.Pairs("x a", "1"), -1}, bad},
		{"a value that is none", []any{200, "", "", ht.Pairs("x-a", "1\n"), -1}, bad},
		{"a status among the fields", []any{200, "", "", ht.Pairs(":status", "404"), -1}, bad},
		{"a map that is cut off", []any{200, "", "", "\x01\x00\x00\x00", -1}, bad},
		{"a body without room", []any{200, "", "body", "", -1}, failed},
		{"details outside the memory", []any{200, out, 1, "", "", -1}, invalid},
		{"a body outside the memory", []any{200, "", out, 1, "", -1}, invalid},
		{"fields outside the memory", []any{200, "", "", out, 1, -1}, invalid},
	} {
		t.Run(tc.name, func(t *testing.T) {
			h := newHarness(t)
			p := newProbe(newest, fnRespond)
			p.status(tc.want, fnRespond, tc.args...)
			f := h.filter(filterPlugin(p.in(onHeaders), v1alpha1.PhaseOnRequestHeaders), buildOpts{})
			x := posted(nil, "")
			x.Budget.Exhausted = true
			pass(t, f, phase.OnRequestHeaders, x)
			p.check(t, sole(t, f))
			if x.Budget.Reserved != 0 {
				t.Errorf("%d bytes stay reserved, want none", x.Budget.Reserved)
			}
		})
	}
	t.Run("in onLog", func(t *testing.T) {
		h := newHarness(t)
		p := newProbe(newest, fnRespond, fnClose)
		p.status(bad, fnRespond, 200, "", "", "", -1)
		p.status(bad, fnClose, proxywasm.StreamRequest)
		p.status(bad, fnClose, proxywasm.StreamResponse)
		p.g.On("proxy_on_log", nil, p.code)
		p.g.All()
		f := h.filter(filterPlugin(p.g, v1alpha1.PhaseOnLog), buildOpts{})
		pass(t, f, phase.OnLog, answered(posted(nil, ""), 200, nil, ""))
		p.check(t, sole(t, f))
	})
	t.Run("of a call that fails", func(t *testing.T) {
		h := newHarness(t)
		p := newProbe(newest, fnRespond)
		p.ok(fnRespond, 403, "", "denied", "", -1)
		p.g.On(onHeaders, nil, p.code, ht.Op(ht.OpUnreachable))
		p.g.All()
		f := h.filter(filterPlugin(p.g, v1alpha1.PhaseOnRequestHeaders), buildOpts{})
		x := posted(nil, "")
		refusedWith(t, f, phase.OnRequestHeaders, x, CodeTrap)
		if x.Budget.Reserved != 0 {
			t.Errorf("%d bytes stay reserved, want none", x.Budget.Reserved)
		}
	})
}

// TestFilterAnswersGRPC: the status of a gRPC call takes the place of the one of HTTP in
// an answer that is all header, with the body as its message; a request that is no gRPC
// call, or an answer without such a status, is an answer as any other.
func TestFilterAnswersGRPC(t *testing.T) {
	for _, tc := range []struct {
		name, contentType, body string
		status                  int
		want                    filter.Response
	}{
		{
			"a gRPC call", "application/grpc", "no entry: 100%", 7,
			filter.Response{Status: 200, Header: http.Header{"X-A": {"1"}, "Content-Type": {"application/grpc"}, "Grpc-Status": {"7"}, "Grpc-Message": {"no entry: 100%25"}}},
		},
		{
			"a gRPC call with a codec", "Application/GRPC+proto; x=1", "naïve\n", 16,
			filter.Response{Status: 200, Header: http.Header{"X-A": {"1"}, "Content-Type": {"application/grpc+proto"}, "Grpc-Status": {"16"}, "Grpc-Message": {"na%C3%AFve%0A"}}},
		},
		{
			"a gRPC-Web call", "application/grpc-web-text", "denied", 7,
			filter.Response{Status: 200, Header: http.Header{"X-A": {"1"}, "Content-Type": {"application/grpc-web-text"}, "Grpc-Status": {"7"}, "Grpc-Message": {"denied"}}},
		},
		{
			"a gRPC call without a message", "application/grpc", "", 0,
			filter.Response{Status: 200, Header: http.Header{"X-A": {"1"}, "Content-Type": {"application/grpc"}, "Grpc-Status": {"0"}}},
		},
		{"a gRPC call without a status", "application/grpc", "denied", -1, filter.Response{Status: 403, Header: http.Header{"X-A": {"1"}}, Body: []byte("denied")}},
		{"no gRPC call", "application/grpcx", "denied", 7, filter.Response{Status: 403, Header: http.Header{"X-A": {"1"}}, Body: []byte("denied")}},
		{"another content type", "application/json", "denied", 7, filter.Response{Status: 403, Header: http.Header{"X-A": {"1"}}, Body: []byte("denied")}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			h := newHarness(t)
			p := newProbe(newest, fnRespond)
			p.ok(fnRespond, 403, "", tc.body, ht.Pairs("x-a", "1"), tc.status)
			f := h.filter(filterPlugin(p.in(onHeaders), v1alpha1.PhaseOnRequestHeaders), buildOpts{})
			r := run(f, phase.OnRequestHeaders, posted(http.Header{"Content-Type": {tc.contentType}}, ""))
			if r.Outcome != filter.Respond {
				t.Fatalf("Handle = %+v (%v), want an answer", r, r.Err)
			}
			if got := r.Response; got.Status != tc.want.Status || string(got.Body) != string(tc.want.Body) || !maps.EqualFunc(got.Header, tc.want.Header, slices.Equal) {
				t.Errorf("answer = %d %v %q, want %d %v %q", got.Status, got.Header, got.Body, tc.want.Status, tc.want.Header, tc.want.Body)
			}
		})
	}
	t.Run("a long message", func(t *testing.T) {
		h := newHarness(t)
		p := newProbe(newest, fnRespond)
		p.ok(fnRespond, 403, "", strings.Repeat("%", 4<<10), "", 7)
		f := h.filter(filterPlugin(p.in(onHeaders), v1alpha1.PhaseOnRequestHeaders), buildOpts{})
		r := run(f, phase.OnRequestHeaders, posted(http.Header{"Content-Type": {"application/grpc"}}, ""))
		v := r.Response.Header.Get("Grpc-Message")
		if n := len(v); n > 8<<10 || n < 8<<10-5 || strings.Trim(v, "%25") != "" || n%3 != 0 {
			t.Errorf("the message has %d bytes, want whole escapes up to the longest value of a field", n)
		}
	})
}

// TestFilterClosesStreams: proxy_close_stream is an answer without a body, of its own
// direction alone.
func TestFilterClosesStreams(t *testing.T) {
	const bad = proxywasm.StatusBadArgument
	for _, tc := range answerPhases() {
		t.Run(string(tc.phase), func(t *testing.T) {
			own, other, status := proxywasm.StreamRequest, proxywasm.StreamResponse, 403
			if tc.callback == onAnswer || tc.callback == onAnswerBody {
				own, other, status = other, own, 502
			}
			h := newHarness(t)
			p := newProbe(newest, fnClose)
			p.status(bad, fnClose, other)
			p.status(bad, fnClose, 4)
			p.ok(fnClose, own)
			p.status(bad, fnClose, own)
			f := h.filter(filterPlugin(p.in(tc.callback), tc.phase), buildOpts{scope: tc.scope})
			ph, _ := phase.Parse(tc.phase)
			r := run(f, ph, inPhaseOf(tc.phase, nil))
			p.check(t, sole(t, f))
			if r.Outcome != filter.Respond || r.Response.Status != status || len(r.Response.Body) > 0 || len(r.Response.Header) > 0 {
				t.Errorf("Handle = %+v with %+v, want an empty answer of %d", r, r.Response, status)
			}
		})
	}
}

// TestFilterStreamsOfAConnection: a request has no stream of a connection, so to go on
// with one or to close it is done at once and changes nothing: it is no answer, and it
// ends no pause.
func TestFilterStreamsOfAConnection(t *testing.T) {
	for _, tc := range []struct {
		name   string
		action int
		want   string
	}{{"of a request that goes on", 0, ""}, {"of a request that the filter pauses", 1, CodeUndecided}} {
		t.Run(tc.name, func(t *testing.T) {
			h := newHarness(t)
			p := newProbe(newest, fnContinue, fnClose)
			for _, stream := range []uint32{proxywasm.StreamDownstream, proxywasm.StreamUpstream} {
				p.ok(fnContinue, stream)
				p.ok(fnClose, stream)
			}
			p.g.On(onHeaders, nil, p.code, ht.I32Const(int32(tc.action))) //nolint:gosec // G115: a test number.
			p.g.All()
			f := h.filter(filterPlugin(p.g, v1alpha1.PhaseOnRequestHeaders), buildOpts{})
			r := run(f, phase.OnRequestHeaders, posted(nil, ""))
			p.check(t, sole(t, f))
			if r.Code != tc.want || r.Response != nil {
				t.Errorf("Handle = %+v (%v), want the code %q and no answer", r, r.Err, tc.want)
			}
		})
	}
}

// TestFilterSharedData: a value is there for every later call with its number, a write
// with another number than that changes nothing, and the numbers never repeat.
func TestFilterSharedData(t *testing.T) {
	const fn = fnGetShared
	h := newHarness(t)
	p := newProbe(newest, fnSetShared, fn)
	value, cas := p.g.Out(), p.g.Cell()
	p.fails(proxywasm.StatusNotFound, fn, "key") // without a place for the number: see below
	p.code, p.wants = nil, nil
	p.status(proxywasm.StatusNotFound, fn, "key", value, cas)
	p.ok(fnSetShared, "key", "one", 0)
	p.ok(fn, "key", value, cas)
	p.reads(value, "one", fn, []any{"key"})
	p.wants = append(p.wants, func(t *testing.T, m ht.Memory) {
		if got := cas.Int(m); got <= 0 {
			t.Errorf("the number of the value is %d, want one above 0", got)
		}
	})
	p.status(proxywasm.StatusCASMismatch, fnSetShared, "key", "two", 99)
	again := p.g.Out()
	p.ok(fn, "key", again, p.g.Cell())
	p.reads(again, "one", fn, []any{"key"})
	p.ok(fnSetShared, "key", "", ht.Code(ht.Addr(uint32(cas)), ht.I32Load(0)))
	empty, next := p.g.Out(), p.g.Cell()
	p.ok(fn, "key", empty, next)
	p.reads(empty, "", fn, []any{"key"})
	p.wants = append(p.wants, func(t *testing.T, m ht.Memory) {
		if next.Int(m) == cas.Int(m) {
			t.Errorf("the next value has the number %d of the one before", next.Int(m))
		}
	})
	p.status(proxywasm.StatusCASMismatch, fnSetShared, "key", "three", ht.Code(ht.Addr(uint32(cas)), ht.I32Load(0)))
	f := h.filter(filterPlugin(p.in(onHeaders), v1alpha1.PhaseOnRequestHeaders), buildOpts{})
	pass(t, f, phase.OnRequestHeaders, posted(nil, ""))
	p.check(t, sole(t, f))
}

// TestFilterSharedDataFull: a write past the limit fails and changes nothing, and the
// Node says once in its log that it happened.
func TestFilterSharedDataFull(t *testing.T) {
	h := newHarness(t)
	p := newProbe(newest, fnSetShared)
	p.status(proxywasm.StatusInternalFailure, fnSetShared, "key", "1234", 0)
	p.status(proxywasm.StatusInternalFailure, fnSetShared, "key", "1234", 0)
	f := h.filter(filterPlugin(p.in(onHeaders), v1alpha1.PhaseOnRequestHeaders), buildOpts{})
	shared := &f.pool.pw.shared.data
	if got := shared.Set([]byte("big"), make([]byte, proxywasm.SharedDataBytes-5), 0); got != proxywasm.StatusOK {
		t.Fatalf("Set = %d, want OK", got)
	}
	pass(t, f, phase.OnRequestHeaders, posted(nil, ""))
	p.check(t, sole(t, f))
	if keys, size := shared.Len(); keys != 1 || size != proxywasm.SharedDataBytes-2 {
		t.Errorf("the shared data has %d keys and %d bytes, want it as it was", keys, size)
	}
	if got := strings.Count(h.logs.String(), "plugin shared data is full"); got != 1 {
		t.Errorf("%d log lines about the limit, want 1 in\n%s", got, h.logs.String())
	}
}

// TestFilterMetrics: a counter of a filter is counted as an event of the Policy under a
// name that the Node allows; gauges, histograms and the 17th event stay inside the
// filter, which reads back what it has written.
func TestFilterMetrics(t *testing.T) {
	const counter, gauge, histogram = proxywasm.MetricCounter, proxywasm.MetricGauge, proxywasm.MetricHistogram
	h := newHarness(t)
	p := newProbe(newest, fnDefine, fnIncrement, fnRecord, fnGetMetric)
	p.number(1, false, fnDefine, counter, "wasm.Requests-total")
	p.number(2, false, fnDefine, gauge, "level")
	p.number(3, false, fnDefine, histogram, "latency")
	p.number(1, false, fnDefine, counter, "wasm.Requests-total")
	p.status(proxywasm.StatusBadArgument, fnDefine, 3, "odd", p.g.Cell())
	p.ok(fnIncrement, 1, int64(2))
	p.ok(fnRecord, 1, int64(3))
	p.status(proxywasm.StatusBadArgument, fnIncrement, 1, int64(-1))
	p.ok(fnRecord, 2, int64(10))
	p.ok(fnIncrement, 2, int64(-4))
	p.ok(fnRecord, 3, int64(7))
	p.status(proxywasm.StatusBadArgument, fnIncrement, 3, int64(1))
	p.number(5, true, fnGetMetric, 1)
	p.number(6, true, fnGetMetric, 2)
	p.status(proxywasm.StatusBadArgument, fnGetMetric, 3, p.g.Cell())
	for _, fn := range []string{fnIncrement, fnRecord} {
		p.status(proxywasm.StatusNotFound, fn, 99, int64(1))
	}
	p.status(proxywasm.StatusNotFound, fnGetMetric, 99, p.g.Cell())
	for i := range metricNames { // One is there already: the last of these is the 17th.
		p.number(uint64(i)+4, false, fnDefine, counter, "c"+string(rune('a'+i)))
		p.ok(fnIncrement, i+4, int64(1))
		p.number(1, true, fnGetMetric, i+4)
	}
	f := h.filter(filterPlugin(p.in(onHeaders), v1alpha1.PhaseOnRequestHeaders), buildOpts{})
	pass(t, f, phase.OnRequestHeaders, posted(nil, ""))
	p.check(t, sole(t, f))
	rec := h.rec("pol")
	rec.mu.Lock()
	defer rec.mu.Unlock()
	if rec.events["wasm_requests_total"] != 5 || len(rec.events) != metricNames || rec.events["cp"] != 0 {
		t.Errorf("events = %v, want wasm_requests_total with 5 and 15 more", rec.events)
	}
}

// TestFilterServesNothingElse: a filter reads that there is no status of an outbound
// call and no foreign function. An outbound call cannot be made, what would go on with
// one finds none, nobody has a shared queue, and one that the filter registers itself
// stays empty. Each answer is one that the SDKs know of the function, with which the
// call goes on.
func TestFilterServesNothingElse(t *testing.T) {
	const status, foreign, register = "proxy_get_status", "proxy_call_foreign_function", "proxy_register_shared_queue"
	unserved := []struct {
		fn     string
		params int
		want   int32
	}{
		{"proxy_http_call", 10, proxywasm.StatusInternalFailure},
		{"proxy_grpc_call", 12, proxywasm.StatusInternalFailure},
		{"proxy_grpc_stream", 9, proxywasm.StatusInternalFailure},
		{"proxy_grpc_send", 4, proxywasm.StatusNotFound},
		{"proxy_grpc_cancel", 1, proxywasm.StatusNotFound},
		{"proxy_grpc_close", 1, proxywasm.StatusNotFound},
		{"proxy_resolve_shared_queue", 5, proxywasm.StatusNotFound},
		{"proxy_enqueue_shared_queue", 3, proxywasm.StatusNotFound},
		{"proxy_dequeue_shared_queue", 3, proxywasm.StatusEmpty},
	}
	imports := []string{status, foreign, register}
	for _, u := range unserved {
		imports = append(imports, u.fn)
	}
	h := newHarness(t)
	p := newProbe(newest, imports...)
	code, text := p.g.Cell(), p.g.Out()
	p.ok(status, code, text)
	p.reads(text, "", status, nil)
	p.wants = append(p.wants, func(t *testing.T, m ht.Memory) {
		if got := code.Int(m); got != 0 {
			t.Errorf("the status of an outbound call is %d, want 0", got)
		}
	})
	p.fails(proxywasm.StatusNotFound, foreign, "expr_create", "args")
	for _, u := range unserved {
		args := make([]any, u.params)
		for i := range args {
			args[i] = 1
		}
		p.status(u.want, u.fn, args...)
	}
	p.number(emptyQueue, false, register, "a queue")
	p.status(proxywasm.StatusInvalidMemoryAccess, register, "a queue", -4)
	p.status(proxywasm.StatusInvalidMemoryAccess, register, -4, 8, p.g.Cell())
	f := h.filter(filterPlugin(p.in(onHeaders), v1alpha1.PhaseOnRequestHeaders), buildOpts{})
	pass(t, f, phase.OnRequestHeaders, posted(nil, ""))
	p.check(t, sole(t, f))
}

// TestFilterEffectiveContext: a callback may act for the root context, which has no
// request, and for its own one again; the request of another context is out of its
// reach while that does not wait for it, and an unknown number is a wrong argument.
func TestFilterEffectiveContext(t *testing.T) {
	const bad, missing = proxywasm.StatusBadArgument, proxywasm.StatusNotFound
	h := newHarness(t)
	p := newProbe(newest, fnEffective, fnMapValue, fnGetBuffer, fnProperty, fnSetProperty, fnContinue, fnRespond, fnClose)
	p.gives("1", fnMapValue, mapRequest, "x-a")
	for _, id := range []int{0, 1, 2} { // The VM, the root context, and the context of the request before.
		p.ok(fnEffective, id)
		p.fails(bad, fnMapValue, mapRequest, "x-a")
		p.fails(missing, fnGetBuffer, proxywasm.BufferRequestBody, 0, -1)
		p.fails(missing, fnProperty, "request\x00path")
		p.gives("p", fnProperty, "plugin_name")
		p.status(bad, fnRespond, 403, "", "", "", -1)
		p.status(bad, fnClose, proxywasm.StreamRequest)
		if id == 2 {
			p.ok(fnContinue, proxywasm.StreamRequest)
			p.ok(fnSetProperty, "mine", "1")
		} else {
			p.status(bad, fnContinue, proxywasm.StreamRequest)
			p.status(missing, fnSetProperty, "mine", "1")
		}
	}
	p.status(bad, fnEffective, 99)
	p.ok(fnEffective, 3)
	p.gives("1", fnMapValue, mapRequest, "x-a")
	p.fails(missing, fnProperty, "mine")
	// The first request has nothing to ask: it only stays.
	again := p.g.Cell()
	p.g.On(onHeaders, nil,
		ht.LocalGet(0), ht.I32Const(3), ht.Op(ht.OpI32Eq), ht.If(ht.BlockEmpty), p.code, ht.End(),
		p.g.Do(again, fnEffective, 2), ht.I32Const(0))
	p.g.All()
	f := h.filter(filterPlugin(p.g, v1alpha1.PhaseOnRequestHeaders), buildOpts{})
	pass(t, f, phase.OnRequestHeaders, posted(http.Header{"X-A": {"0"}}, ""))
	pass(t, f, phase.OnRequestHeaders, posted(http.Header{"X-A": {"1"}}, ""))
	p.check(t, sole(t, f))
}

// TestFilterDone: a filter that returns false from proxy_on_done ends the context with
// proxy_done, which the host did not wait for; without that there is nothing to end.
func TestFilterDone(t *testing.T) {
	const fn = "proxy_done"
	h := newHarness(t)
	headers := newProbe(newest, fn)
	headers.status(proxywasm.StatusNotFound, fn)
	last := &probe{g: headers.g}
	last.ok(fn)
	last.status(proxywasm.StatusNotFound, fn)
	headers.g.On("proxy_on_done", nil, ht.I32Const(0))
	headers.g.On("proxy_on_log", nil, last.code)
	f := h.filter(filterPlugin(headers.in(onHeaders), v1alpha1.PhaseOnRequestHeaders, v1alpha1.PhaseOnLog), buildOpts{})
	x := posted(nil, "")
	pass(t, f, phase.OnRequestHeaders, x)
	pass(t, f, phase.OnLog, x)
	headers.check(t, sole(t, f))
	last.check(t, sole(t, f))
	wantTrace(t, newest, sole(t, f), "proxy_on_context_create(2,1)", "proxy_on_request_headers(2,4,1)", "proxy_on_done(2)", "proxy_on_log(2)", "proxy_on_delete(2)")
	if n := len(sole(t, f).contexts); n != 0 {
		t.Errorf("%d contexts stay in the filter, want none", n)
	}
}

// TestFilterOldFunctions: the functions of 0.1.0 alone: the configuration without a
// buffer, and the three that end a pause or clear a cache that this host does not have.
func TestFilterOldFunctions(t *testing.T) {
	const fn = "proxy_get_configuration"
	h := newHarness(t)
	p := newProbe("0.1.0", fn, "proxy_continue_request", "proxy_continue_response", "proxy_clear_route_cache")
	start, configured := &probe{g: p.g}, &probe{g: p.g}
	start.gives("", fn)
	configured.gives(`{"a":1}`, fn)
	p.gives(`{"a":1}`, fn)
	for _, name := range []string{"proxy_continue_request", "proxy_continue_response", "proxy_clear_route_cache"} {
		p.ok(name)
	}
	p.g.On("proxy_on_vm_start", nil, start.code, ht.I32Const(1))
	p.g.On("proxy_on_configure", nil, configured.code, ht.I32Const(1))
	opts := filterPlugin(p.in(onHeaders), v1alpha1.PhaseOnRequestHeaders)
	opts.config = map[string]any{"a": 1}
	f := h.filter(opts, buildOpts{})
	pass(t, f, phase.OnRequestHeaders, posted(nil, ""))
	for _, q := range []*probe{start, configured, p} {
		q.check(t, sole(t, f))
	}
}

// TestFilterPointers: a pointer outside the filter's memory is InvalidMemoryAccess in
// every function that takes one, and the filter goes on.
func TestFilterPointers(t *testing.T) {
	const invalid = proxywasm.StatusInvalidMemoryAccess
	const out = 1 << 30
	h := newHarness(t)
	p := newProbe(newest, ht.FilterFunctions()...)
	body := &probe{g: p.g}
	for _, call := range []struct {
		fn   string
		args []any
	}{
		{fnLog, []any{2, out, 1}},
		{fnLog, []any{2, 0, -1}},
		{"proxy_get_log_level", []any{out}},
		{"proxy_get_current_time_nanoseconds", []any{out}},
		{"proxy_get_current_time_nanoseconds", []any{4<<16 - 4}}, // Eight bytes do not fit there.
		{"proxy_get_configuration", []any{out, 64}},
		{"proxy_get_configuration", []any{64, out}},
		{"proxy_get_status", []any{out, 64, 68}},
		{"proxy_get_status", []any{64, out, 68}},
		{fnSetShared, []any{out, 1, "v", 0}},
		{fnSetShared, []any{"k", out, 1, 0}},
		{fnGetShared, []any{out, 1, 64, 68, 72}},
		{fnGetShared, []any{"k", 64, 68, out}},
		{fnDefine, []any{0, out, 1, 64}},
		{fnDefine, []any{0, "m", out}},
		{fnGetMetric, []any{1, out}},
		{fnProperty, []any{out, 1, 64, 68}},
		{fnProperty, []any{"plugin_name", out, 68}},
		{fnSetProperty, []any{out, 1, "v"}},
		{fnSetProperty, []any{"p", out, 1}},
		{"proxy_call_foreign_function", []any{out, 1, "", 64, 68}},
	} {
		p.status(invalid, call.fn, call.args...)
	}
	body.status(invalid, fnGetBuffer, 0, 0, -1, out, 64)
	body.status(invalid, fnGetBuffer, 0, 0, -1, 64, out)
	body.status(invalid, fnBufferStatus, 0, out, 64)
	body.status(invalid, fnBufferStatus, 0, 64, out)
	body.status(invalid, fnSetBuffer, 0, 0, 0, out, 1)
	p.g.On(onBody, nil, body.code, ht.I32Const(0))
	f := h.filter(filterPlugin(p.in(onHeaders), v1alpha1.PhaseOnRequestHeaders, v1alpha1.PhaseOnRequestBody), buildOpts{})
	x := posted(nil, "body")
	pass(t, f, phase.OnRequestHeaders, x)
	pass(t, f, phase.OnRequestBody, x)
	p.check(t, sole(t, f))
	body.check(t, sole(t, f))
}

// TestFilterAllocator: an answer that the filter has no memory for is
// InvalidMemoryAccess: its allocator returned 0 or an address outside, or runs already;
// one that traps ends the call as a trap of the filter.
func TestFilterAllocator(t *testing.T) {
	for _, tc := range []struct {
		name string
		body [][]byte
		want int32
	}{
		{"no memory", [][]byte{ht.I32Const(0)}, proxywasm.StatusInvalidMemoryAccess},
		{"an address outside", [][]byte{ht.I32Const(4<<16 - 2)}, proxywasm.StatusInvalidMemoryAccess},
	} {
		t.Run(tc.name, func(t *testing.T) {
			h := newHarness(t)
			p := newProbe(newest, fnMapValue)
			p.fails(tc.want, fnMapValue, mapRequest, "x-a")
			p.gives("", fnMapValue, mapRequest, "x-empty") // needs no memory
			p.g.Alloc(tc.body...)
			f := h.filter(filterPlugin(p.in(onHeaders), v1alpha1.PhaseOnRequestHeaders), buildOpts{})
			pass(t, f, phase.OnRequestHeaders, posted(http.Header{"X-A": {"12345"}, "X-Empty": {""}}, ""))
			p.check(t, sole(t, f))
		})
	}
	t.Run("one that asks the host", func(t *testing.T) {
		h := newHarness(t)
		p := newProbe(newest, fnMapValue)
		inner, status := p.g.Out(), p.g.Cell()
		p.g.Alloc(p.g.Do(status, fnMapValue, mapRequest, "x-a", inner), ht.I32Const(int32(3<<16)))
		p.gives("12345", fnMapValue, mapRequest, "x-a")
		p.wants = append(p.wants, func(t *testing.T, m ht.Memory) {
			if got := status.Int(m); got != proxywasm.StatusInvalidMemoryAccess {
				t.Errorf("the call of the allocator itself = status %d, want InvalidMemoryAccess", got)
			}
		})
		f := h.filter(filterPlugin(p.in(onHeaders), v1alpha1.PhaseOnRequestHeaders), buildOpts{})
		pass(t, f, phase.OnRequestHeaders, posted(http.Header{"X-A": {"12345"}}, ""))
		p.check(t, sole(t, f))
	})
	t.Run("a trap", func(t *testing.T) {
		h := newHarness(t)
		p := newProbe(newest, fnMapValue)
		p.gives("12345", fnMapValue, mapRequest, "x-a")
		p.g.Alloc(ht.Op(ht.OpUnreachable))
		f := h.filter(filterPlugin(p.in(onHeaders), v1alpha1.PhaseOnRequestHeaders), buildOpts{})
		r := refusedWith(t, f, phase.OnRequestHeaders, posted(http.Header{"X-A": {"12345"}}, ""), CodeTrap)
		if !strings.Contains(r.Err.Error(), errAllocator.Error()) {
			t.Errorf("the failure is %v, want one that names the allocator", r.Err)
		}
	})
	t.Run("malloc", func(t *testing.T) {
		h := newHarness(t)
		p := newProbe(newest, fnMapValue)
		p.gives("12345", fnMapValue, mapRequest, "x-a")
		p.g.Allocator = "malloc"
		f := h.filter(filterPlugin(p.in(onHeaders), v1alpha1.PhaseOnRequestHeaders), buildOpts{})
		pass(t, f, phase.OnRequestHeaders, posted(http.Header{"X-A": {"12345"}}, ""))
		p.check(t, sole(t, f))
	})
	t.Run("both", func(t *testing.T) { // proxy_on_memory_allocate goes first.
		h := newHarness(t)
		p := newProbe(newest, fnMapValue)
		p.gives("12345", fnMapValue, mapRequest, "x-a")
		p.g.Typed("malloc", ht.Sig(ht.Params(ht.I32), ht.I32), ht.Op(ht.OpUnreachable))
		f := h.filter(filterPlugin(p.in(onHeaders), v1alpha1.PhaseOnRequestHeaders), buildOpts{})
		pass(t, f, phase.OnRequestHeaders, posted(http.Header{"X-A": {"12345"}}, ""))
		p.check(t, sole(t, f))
	})
}

// TestFilterWASI: the functions of WASI that the runtimes of the SDKs call: an output
// can be looked at, closed and written to, and nothing else is there; sleeping and
// giving the turn away return at once; proc_exit is a fault.
func TestFilterWASI(t *testing.T) {
	const success, badf = wasiSuccess, wasiBadf
	h := newHarness(t)
	p := newProbe(newest, "wasi.fd_close", "wasi.fd_seek", "wasi.fd_fdstat_get", "wasi.fd_write", "wasi.poll_oneoff", "wasi.sched_yield",
		"wasi.clock_time_get", "wasi.random_get", "wasi.environ_sizes_get", "wasi.environ_get", "wasi.args_sizes_get", "wasi.args_get",
		"emscripten_notify_memory_growth", "pthread_equal")
	g := p.g
	for fd, want := range map[int]int32{0: badf, 1: success, 2: success, 3: badf} {
		p.status(want, "wasi.fd_close", fd)
		p.status(want, "wasi.fd_seek", fd, int64(0), 1, g.Cell())
		stat := []ht.Cell{g.Cell(), g.Cell(), g.Cell()}
		p.status(want, "wasi.fd_fdstat_get", fd, stat[0])
		if want == success {
			p.wants = append(p.wants, func(t *testing.T, m ht.Memory) {
				if stat[0].Long(m) != 0 || stat[1].Long(m) != 1<<6 || stat[2].Long(m) != 0 {
					t.Errorf("fd_fdstat_get(%d) = %x %x %x, want the right to write alone", fd, stat[0].Long(m), stat[1].Long(m), stat[2].Long(m))
				}
			})
		}
	}
	at := g.Cell()
	p.ok("wasi.fd_seek", 1, int64(7), 0, at)
	events, line, now, entries, size, written := g.Cell(), g.Out(), g.Cell(), g.Cell(), g.Cell(), g.Cell()
	p.ok("wasi.poll_oneoff", 64, 64, 1, events)
	p.ok("wasi.sched_yield")
	p.ok("wasi.clock_time_get", 0, int64(1), now)
	p.ok("wasi.environ_sizes_get", entries, size)
	p.ok("wasi.environ_get", 64, 64)
	p.ok("wasi.args_sizes_get", entries, size)
	p.ok("wasi.args_get", 64, 64)
	p.ok("wasi.random_get", g.Cell(), 8)
	// fd_write takes the addresses and the lengths of the parts of a line.
	p.code = append(p.code, ht.Code(
		ht.Addr(uint32(line)), ht.Addr(g.Text("a line\n")), ht.I32Store(0),
		ht.Addr(uint32(line)+4), ht.I32Const(7), ht.I32Store(0))...)
	p.ok("wasi.fd_write", 2, uint32(line), 1, written)
	p.wants = append(p.wants, func(t *testing.T, m ht.Memory) {
		if at.Long(m) != 0 || events.Int(m) != 0 || now.Long(m) != uint64(epoch().UnixNano()) || entries.Int(m) != 0 || size.Int(m) != 0 || written.Int(m) != 7 {
			t.Errorf("seek %d, events %d, now %d, entries %d, size %d, written %d", at.Long(m), events.Int(m), now.Long(m), entries.Int(m), size.Int(m), written.Int(m))
		}
	})
	p.code = append(p.code, g.Call("emscripten_notify_memory_growth", 0)...)
	p.status(1, "pthread_equal", 7, 7)
	p.status(0, "pthread_equal", 7, 8)
	f := h.filter(filterPlugin(p.in(onHeaders), v1alpha1.PhaseOnRequestHeaders), buildOpts{})
	pass(t, f, phase.OnRequestHeaders, posted(nil, ""))
	p.check(t, sole(t, f))
	if !strings.Contains(h.logs.String(), `level=ERROR msg="plugin log" policy=pol plugin=p truncated=false phase=onRequestHeaders`) {
		t.Errorf("the line of the standard error is not in the log:\n%s", h.logs.String())
	}

	t.Run("proc_exit", func(t *testing.T) {
		h := newHarness(t)
		g := ht.NewFilter(newest, "wasi.proc_exit")
		g.On(onHeaders, nil, g.Call("wasi.proc_exit", 0), ht.I32Const(0))
		g.All()
		f := h.filter(filterPlugin(g, v1alpha1.PhaseOnRequestHeaders), buildOpts{})
		refusedWith(t, f, phase.OnRequestHeaders, posted(nil, ""), CodeTrap)
	})
}

// TestFilterWASIPointers: a pointer outside the filter's memory is EFAULT in every function
// of WASI that takes one, and the filter goes on with all the requests of its instance.
// Nothing of such a write is in the guest log.
func TestFilterWASIPointers(t *testing.T) {
	const out = 1 << 30
	h := newHarness(t)
	p := newProbe(newest, "wasi.args_sizes_get", "wasi.environ_sizes_get", "wasi.clock_res_get", "wasi.clock_time_get", "wasi.random_get",
		"wasi.fd_write", "wasi.fd_seek", "wasi.fd_fdstat_get", "wasi.poll_oneoff")
	room, line := p.g.Cell(), p.g.Text("never written\n")
	parts := func(words ...uint32) uint32 { // each an address and a length
		var b []byte
		for _, w := range words {
			b = binary.LittleEndian.AppendUint32(b, w)
		}
		return p.g.Text(string(b))
	}
	for _, call := range []struct {
		fn   string
		args []any
	}{
		{"wasi.args_sizes_get", []any{out, room}},
		{"wasi.args_sizes_get", []any{room, out}},
		{"wasi.environ_sizes_get", []any{out, room}},
		{"wasi.environ_sizes_get", []any{room, out}},
		{"wasi.clock_res_get", []any{0, out}},
		{"wasi.clock_time_get", []any{0, int64(1), out}},
		{"wasi.clock_time_get", []any{1, int64(1), 4<<16 - 4}}, // Eight bytes do not fit there.
		{"wasi.random_get", []any{out, 1}},
		{"wasi.random_get", []any{room, -1}},
		{"wasi.fd_write", []any{1, out, 1, room}},
		{"wasi.fd_write", []any{1, parts(line, 14), -1, room}},
		{"wasi.fd_write", []any{2, parts(line, 14, out, 1), 2, room}},
		{"wasi.fd_write", []any{2, parts(line, 14), 1, out}},
		{"wasi.fd_seek", []any{1, int64(0), 1, out}},
		{"wasi.fd_fdstat_get", []any{1, 4<<16 - 16}},
		{"wasi.poll_oneoff", []any{room, room, 1, out}},
	} {
		p.status(wasiFault, call.fn, call.args...)
	}
	f := h.filter(filterPlugin(p.in(onHeaders), v1alpha1.PhaseOnRequestHeaders), buildOpts{})
	pass(t, f, phase.OnRequestHeaders, posted(nil, ""))
	p.check(t, sole(t, f))
	if log := h.logs.String(); strings.Contains(log, "never written") {
		t.Errorf("a write that failed is in the log:\n%s", log)
	}
}

// TestFilterCallBudget: the host function calls of one callback have the limit of every
// guest call.
func TestFilterCallBudget(t *testing.T) {
	h := newHarness(t)
	g := ht.NewFilter(newest, "proxy_get_log_level")
	cell, last := g.Cell(), g.Cell()
	g.On(onHeaders, []ht.Locals{{N: 1, Type: ht.I32}},
		ht.Loop(ht.BlockEmpty),
		g.Do(last, "proxy_get_log_level", cell),
		ht.LocalGet(3), ht.I32Const(1), ht.Op(ht.OpI32Add), ht.LocalSet(3),
		ht.LocalGet(3), ht.I32Const(callBudget+1), ht.Op(ht.OpI32LtU), ht.BrIf(0),
		ht.End(), ht.I32Const(0))
	g.All()
	f := h.filter(filterPlugin(g, v1alpha1.PhaseOnRequestHeaders), buildOpts{})
	pi := sole(t, f)
	refusedWith(t, f, phase.OnRequestHeaders, posted(nil, ""), CodeMisuse)
	if got := last.Int(pi.mem()); got != proxywasm.StatusInternalFailure {
		t.Errorf("the call past the limit = status %d, want InternalFailure", got)
	}
	if pi != sole(t, f) {
		t.Error("the instance was replaced, want it kept: nothing trapped")
	}
}

// TestFilterHostFunctionsWithoutARequest: while the filter starts there is no request,
// and while it forgets one that is over there is none any more: what would read, change
// or answer it says so.
func TestFilterHostFunctionsWithoutARequest(t *testing.T) {
	const bad, missing = proxywasm.StatusBadArgument, proxywasm.StatusNotFound
	ask := func(p *probe) {
		p.fails(bad, fnMapPairs, mapRequest)
		p.fails(bad, fnMapValue, mapResponse, "x-a")
		p.status(bad, fnAddValue, mapRequest, "x-a", "1")
		p.fails(missing, fnGetBuffer, proxywasm.BufferRequestBody, 0, -1)
		p.status(missing, fnSetBuffer, proxywasm.BufferRequestBody, 0, 0, "a")
		p.fails(missing, fnProperty, "request\x00path")
		p.fails(missing, fnProperty, "request\x00headers\x00x-a")
		p.gives("p", fnProperty, "plugin_name")
		p.status(bad, fnRespond, 403, "", "", "", -1)
		p.status(bad, fnClose, proxywasm.StreamRequest)
	}
	h := newHarness(t)
	start := newProbe(newest, fnMapPairs, fnMapValue, fnAddValue, fnGetBuffer, fnSetBuffer, fnProperty, fnRespond, fnClose, fnContinue)
	over := &probe{g: start.g}
	ask(start)
	start.status(bad, fnContinue, proxywasm.StreamRequest)
	ask(over)
	over.ok(fnContinue, proxywasm.StreamRequest)
	start.g.On("proxy_on_configure", nil, start.code, ht.I32Const(1))
	start.g.On("proxy_on_delete", nil, ht.LocalGet(0), ht.I32Const(2), ht.Op(ht.OpI32Eq), ht.If(ht.BlockEmpty), over.code, ht.End())
	start.g.All()
	f := h.filter(filterPlugin(start.g, v1alpha1.PhaseOnRequestHeaders), buildOpts{})
	x := posted(http.Header{"X-A": {"1"}}, "")
	pass(t, f, phase.OnRequestHeaders, x)
	f.Finish(context.Background(), x)
	start.check(t, sole(t, f))
	over.check(t, sole(t, f))
}
