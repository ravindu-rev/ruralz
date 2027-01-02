// Copyright 2027 Revington
// SPDX-License-Identifier: Apache-2.0

package pluginhost

import (
	"maps"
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

// The numbers of the header maps, as the specification has them.
const (
	mapRequest          = 0
	mapRequestTrailers  = 1
	mapResponse         = 2
	mapResponseTrailers = 3
)

// The functions that read and write header maps.
const (
	fnMapSize    = "proxy_get_header_map_size"
	fnMapPairs   = "proxy_get_header_map_pairs"
	fnSetPairs   = "proxy_set_header_map_pairs"
	fnMapValue   = "proxy_get_header_map_value"
	fnAddValue   = "proxy_add_header_map_value"
	fnReplace    = "proxy_replace_header_map_value"
	fnRemove     = "proxy_remove_header_map_value"
	onHeaders    = "proxy_on_request_headers"
	onBody       = "proxy_on_request_body"
	onAnswer     = "proxy_on_response_headers"
	onAnswerBody = "proxy_on_response_body"
)

// mapFunctions are all of them.
func mapFunctions() []string {
	return []string{fnMapSize, fnMapPairs, fnSetPairs, fnMapValue, fnAddValue, fnReplace, fnRemove}
}

// newProbe returns a probe of a new filter that imports the functions named.
func newProbe(version string, imports ...string) *probe {
	return &probe{g: ht.NewFilter(version, imports...)}
}

// in makes the probe the body of callback, which then goes on, and adds the other
// callbacks.
func (p *probe) in(callback string) *ht.Filter {
	p.g.On(callback, nil, p.code, ht.I32Const(0))
	p.g.All()
	return p.g
}

// TestFilterReadsRequestHeaders: a filter finds the pseudo-headers and every field of
// the request in the map, under names in lower case, sorted, each line by itself in the
// list and the lines of a name joined in a single value; a name that is not there is
// empty to a filter of 0.1.0 and NotFound to a later one; trailers are empty, and there
// is no response yet.
func TestFilterReadsRequestHeaders(t *testing.T) {
	for _, v := range filterVersions() {
		t.Run(v, func(t *testing.T) {
			h := newHarness(t)
			p := newProbe(v, mapFunctions()...)
			pairs := ht.Pairs(":method", "POST", ":path", "/orders?q=1", ":authority", "api.example:8443", ":scheme", "https",
				"accept", "a/b", "x-many", "1", "x-many", "2")
			p.gives(pairs, fnMapPairs, mapRequest)
			p.number(uint64(len(pairs)), false, fnMapSize, mapRequest)
			for name, want := range map[string]string{
				":method": "POST", ":path": "/orders?q=1", ":authority": "api.example:8443", ":scheme": "https", "host": "api.example:8443", "Host": "api.example:8443",
				"accept": "a/b", "Accept": "a/b", "ACCEPT": "a/b", "x-many": "1, 2",
			} {
				p.gives(want, fnMapValue, mapRequest, name)
			}
			for _, name := range []string{"x-none", ":status", ":protocol", "", "bad name", "acceptx"} {
				if v == "0.1.0" {
					p.gives("", fnMapValue, mapRequest, name)
				} else {
					p.fails(proxywasm.StatusNotFound, fnMapValue, mapRequest, name)
				}
			}
			for _, id := range []int{mapRequestTrailers, mapResponseTrailers} {
				p.gives(ht.Pairs(), fnMapPairs, id)
				p.number(4, false, fnMapSize, id)
				if v == "0.1.0" {
					p.gives("", fnMapValue, id, "x-many")
				} else {
					p.fails(proxywasm.StatusNotFound, fnMapValue, id, "x-many")
				}
			}
			for _, id := range []int{mapResponse, 4, 5, 6, 7, 8, -1} {
				p.fails(proxywasm.StatusBadArgument, fnMapPairs, id)
				p.fails(proxywasm.StatusBadArgument, fnMapValue, id, "accept")
				p.status(proxywasm.StatusBadArgument, fnMapSize, id, p.g.Cell())
			}
			f := h.filter(filterPlugin(p.in(onHeaders), v1alpha1.PhaseOnRequestHeaders), buildOpts{})
			x := posted(http.Header{"X-Many": {"1", "2"}, "Accept": {"a/b"}}, "")
			x.ReceivedV.Authority, x.ReceivedV.RawQuery = "api.example:8443", "q=1"
			pass(t, f, phase.OnRequestHeaders, x)
			p.check(t, sole(t, f))
		})
	}
}

// TestFilterLongHeaderName: the Node takes no copy of a name that is longer than any in a
// map, such as one that fills the memory of the filter.
func TestFilterLongHeaderName(t *testing.T) {
	c := &call{b: &binding{caps: 1<<numCapabilities - 1}, x: posted(http.Header{"X-A": {"1"}}, "")}
	name := []byte(":" + strings.Repeat("a", 1<<20))
	if n := testing.AllocsPerRun(10, func() {
		if v, found, status := c.field(fnMapValue, headerMap{}, name); found || status != proxywasm.StatusOK {
			t.Errorf("the field = %q, %t with status %d, want none", v, found, status)
		}
	}); n != 0 {
		t.Errorf("%v allocations for a name of 1 MiB, want none", n)
	}
}

// TestFilterReadsTheOutgoingRequest: at Upstream scope the map of the request is that of
// the attempt, its path, host and scheme included.
func TestFilterReadsTheOutgoingRequest(t *testing.T) {
	h := newHarness(t)
	p := newProbe(newest, fnMapPairs, fnMapValue)
	p.gives(ht.Pairs(":method", "POST", ":path", "/v1/orders?q=1", ":authority", "orders.internal", ":scheme", "http", "x-out", "1"), fnMapPairs, mapRequest)
	p.gives("orders.internal", fnMapValue, mapRequest, "host")
	f := h.filter(filterPlugin(p.in(onHeaders), v1alpha1.PhaseOnUpstreamRequest), buildOpts{scope: phase.ScopeUpstream})
	x := attempt(posted(http.Header{"X-Client": {"1"}}, ""), 1, http.Header{"X-Out": {"1"}}, 0)
	pass(t, f, phase.OnUpstreamRequest, x)
	p.check(t, sole(t, f))

	// Without a Host of its own the request goes to that of its URL.
	h = newHarness(t)
	p = newProbe(newest, fnMapValue)
	p.gives("10.0.0.7:8080", fnMapValue, mapRequest, ":authority")
	f = h.filter(filterPlugin(p.in(onHeaders), v1alpha1.PhaseOnUpstreamRequest), buildOpts{scope: phase.ScopeUpstream})
	x = attempt(posted(nil, ""), 1, http.Header{}, 0)
	x.LegV.Request.Host = ""
	pass(t, f, phase.OnUpstreamRequest, x)
	p.check(t, sole(t, f))
}

// TestFilterReadsResponseHeaders: the map of a response has its status and its fields,
// in every Phase that has a response; that of the request stays to be read.
func TestFilterReadsResponseHeaders(t *testing.T) {
	for _, tc := range []struct {
		name     string
		phase    v1alpha1.Phase
		scope    phase.Scope
		callback string
	}{
		{"onResponse", v1alpha1.PhaseOnResponse, phase.ScopeRoute, onAnswer},
		{"onUpstreamResponseHeaders", v1alpha1.PhaseOnUpstreamResponseHeaders, phase.ScopeUpstream, onAnswer},
		{"onUpstreamResponseBody", v1alpha1.PhaseOnUpstreamResponseBody, phase.ScopeUpstream, onAnswerBody},
		{"onLog", v1alpha1.PhaseOnLog, phase.ScopeRoute, "proxy_on_log"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			h := newHarness(t)
			p := newProbe(newest, fnMapPairs, fnMapValue)
			p.gives(ht.Pairs(":status", "201", "content-type", "text/plain", "x-b", "2", "x-b", "1"), fnMapPairs, mapResponse)
			p.gives("201", fnMapValue, mapResponse, ":status")
			p.gives("2, 1", fnMapValue, mapResponse, "X-B")
			p.fails(proxywasm.StatusNotFound, fnMapValue, mapResponse, ":method")
			p.fails(proxywasm.StatusNotFound, fnMapValue, mapResponse, "host")
			p.gives("POST", fnMapValue, mapRequest, ":method")
			p.gives("1", fnMapValue, mapRequest, "x-req")
			if tc.callback == "proxy_on_log" {
				p.g.On(tc.callback, nil, p.code)
				p.g.All()
			} else {
				p.in(tc.callback)
			}
			f := h.filter(filterPlugin(p.g, tc.phase), buildOpts{scope: tc.scope})
			x := posted(http.Header{"X-Req": {"1"}}, "")
			hdr := http.Header{"X-B": {"2", "1"}, "Content-Type": {"text/plain"}}
			if tc.scope == phase.ScopeUpstream {
				arrived(attempt(x, 1, http.Header{"X-Req": {"1"}}, 0), 201, hdr, "body")
			} else {
				answered(x, 201, hdr, "body")
			}
			ph, _ := phase.Parse(tc.phase)
			pass(t, f, ph, x)
			p.check(t, sole(t, f))
		})
	}
}

// TestFilterDoesNotSeeCredentials: without credentials.read no map has a credential, in
// no function, and the number of entries that a callback gets leaves it out; with the
// Capability the filter reads all but the Authorization that an upstream-auth Policy of
// the same Upstream sets.
func TestFilterDoesNotSeeCredentials(t *testing.T) {
	hdr := func() http.Header {
		return http.Header{"Authorization": {"Bearer t"}, "Cookie": {"a=b"}, "X-A": {"1"}}
	}
	const pseudo = 4
	t.Run("without credentials.read", func(t *testing.T) {
		h := newHarness(t)
		p := newProbe(newest, fnMapPairs, fnMapValue, "proxy_get_property")
		p.gives(ht.Pairs(":method", "POST", ":path", "/orders", ":authority", "api.example", ":scheme", "https", "x-a", "1"), fnMapPairs, mapRequest)
		for _, name := range []string{"authorization", "Authorization", "cookie"} {
			p.fails(proxywasm.StatusNotFound, fnMapValue, mapRequest, name)
			p.fails(proxywasm.StatusNotFound, "proxy_get_property", "request\x00headers\x00"+name)
		}
		opts := filterPlugin(p.in(onHeaders), v1alpha1.PhaseOnRequestHeaders)
		opts.caps = everyCapability(v1alpha1.CapabilityCredentialsRead)
		f := h.filter(opts, buildOpts{})
		pass(t, f, phase.OnRequestHeaders, posted(hdr(), ""))
		p.check(t, sole(t, f))
		if got, want := ht.Trace(newest, sole(t, f).mem()), "proxy_on_request_headers(2,5,1)"; !slices.Contains(got, want) {
			t.Errorf("calls into the filter = %q, want %s: %d pseudo-headers and one field", got, want, pseudo)
		}
	})
	t.Run("with credentials.read", func(t *testing.T) {
		h := newHarness(t)
		p := newProbe(newest, fnMapValue)
		p.gives("Bearer t", fnMapValue, mapRequest, "authorization")
		p.gives("a=b", fnMapValue, mapRequest, "cookie")
		f := h.filter(filterPlugin(p.in(onHeaders), v1alpha1.PhaseOnRequestHeaders), buildOpts{})
		pass(t, f, phase.OnRequestHeaders, posted(hdr(), ""))
		p.check(t, sole(t, f))
	})
	t.Run("the credential of the Upstream", func(t *testing.T) {
		h := newHarness(t)
		p := newProbe(newest, fnMapValue)
		p.fails(proxywasm.StatusNotFound, fnMapValue, mapRequest, "authorization")
		p.gives("a=b", fnMapValue, mapRequest, "cookie")
		f := h.filter(filterPlugin(p.in(onHeaders), v1alpha1.PhaseOnUpstreamRequest), buildOpts{scope: phase.ScopeUpstream})
		f.b.hideAuthorization = true // An auth.upstream-oauth2 Policy of the Upstream.
		pass(t, f, phase.OnUpstreamRequest, attempt(posted(nil, ""), 1, hdr(), 0))
		p.check(t, sole(t, f))
	})
}

// TestFilterWritesHeaders: what each function makes of the fields of a request, and the
// status that it answers: a name of any case is one field, the fields of the connection
// and of the framing stay those of the Node though the write succeeds, and a write that
// cannot be done changes nothing.
func TestFilterWritesHeaders(t *testing.T) {
	const ok, bad = proxywasm.StatusOK, proxywasm.StatusBadArgument
	long := strings.Repeat("v", 8<<10)
	for _, tc := range []struct {
		name   string
		fn     string
		args   []any
		status int32
		want   http.Header // nil for the header as it was
	}{
		{"a new field", fnAddValue, []any{mapRequest, "x-new", "1"}, ok, http.Header{"X-A": {"1", "2"}, "Content-Length": {"4"}, "Traceparent": {"00-t"}, "X-New": {"1"}}},
		{"one more line", fnAddValue, []any{mapRequest, "X-a", "3"}, ok, http.Header{"X-A": {"1", "2", "3"}, "Content-Length": {"4"}, "Traceparent": {"00-t"}}},
		{"an empty value", fnAddValue, []any{mapRequest, "x-new", ""}, ok, http.Header{"X-A": {"1", "2"}, "Content-Length": {"4"}, "Traceparent": {"00-t"}, "X-New": {""}}},
		{"a value without the space around it", fnAddValue, []any{mapRequest, "x-new", " 1\t"}, ok, http.Header{"X-A": {"1", "2"}, "Content-Length": {"4"}, "Traceparent": {"00-t"}, "X-New": {"1"}}},
		{"the longest value", fnAddValue, []any{mapRequest, "x-new", long}, ok, http.Header{"X-A": {"1", "2"}, "Content-Length": {"4"}, "Traceparent": {"00-t"}, "X-New": {long}}},
		{"a value over the longest", fnAddValue, []any{mapRequest, "x-new", long + "v"}, bad, nil},
		{"a value with a line break", fnAddValue, []any{mapRequest, "x-new", "1\r\nx-more: 1"}, bad, nil},
		{"a name that is none", fnAddValue, []any{mapRequest, "x new", "1"}, bad, nil},
		{"an empty name", fnAddValue, []any{mapRequest, "", "1"}, bad, nil},
		{"a name over the longest", fnAddValue, []any{mapRequest, strings.Repeat("x", 300), "1"}, bad, nil},
		{"a field of the connection", fnAddValue, []any{mapRequest, "Connection", "close"}, ok, nil},
		{"the length of the body", fnReplace, []any{mapRequest, "content-length", "999"}, ok, nil},
		{"the length of the body, removed", fnRemove, []any{mapRequest, "content-length"}, ok, nil},
		{"a field of the trace", fnAddValue, []any{mapRequest, "traceparent", "00-t"}, bad, nil},
		{"the trace as it is", fnReplace, []any{mapRequest, "traceparent", "00-t"}, ok, nil},
		{"another trace", fnReplace, []any{mapRequest, "traceparent", "00-u"}, bad, nil},
		{"the trace, removed", fnRemove, []any{mapRequest, "traceparent"}, bad, nil},
		{"a replaced field", fnReplace, []any{mapRequest, "x-A", "9"}, ok, http.Header{"X-A": {"9"}, "Content-Length": {"4"}, "Traceparent": {"00-t"}}},
		{"a field to replace that is not there", fnReplace, []any{mapRequest, "x-new", "9"}, ok, http.Header{"X-A": {"1", "2"}, "Content-Length": {"4"}, "Traceparent": {"00-t"}, "X-New": {"9"}}},
		{"a removed field", fnRemove, []any{mapRequest, "x-a"}, ok, http.Header{"Content-Length": {"4"}, "Traceparent": {"00-t"}}},
		{"a field to remove that is not there", fnRemove, []any{mapRequest, "x-none"}, ok, nil},
		{"a name to remove that is none", fnRemove, []any{mapRequest, "x none"}, bad, nil},
		{"the method", fnReplace, []any{mapRequest, ":method", "GET"}, bad, nil},
		{"the method as it is", fnReplace, []any{mapRequest, ":method", "POST"}, ok, nil},
		{"the host", fnReplace, []any{mapRequest, "host", "other.example"}, bad, nil},
		{"the host as it is", fnReplace, []any{mapRequest, "Host", "api.example"}, ok, nil},
		{"the authority", fnReplace, []any{mapRequest, ":authority", "other.example"}, bad, nil},
		{"the scheme", fnReplace, []any{mapRequest, ":scheme", "http"}, bad, nil},
		{"one more path", fnAddValue, []any{mapRequest, ":path", "/other"}, bad, nil},
		{"the path, removed", fnRemove, []any{mapRequest, ":path"}, bad, nil},
		{"a status of a request", fnReplace, []any{mapRequest, ":status", "200"}, bad, nil},
		{"the trailers", fnAddValue, []any{mapRequestTrailers, "x-new", "1"}, bad, nil},
		{"the response that is not there", fnAddValue, []any{mapResponse, "x-new", "1"}, bad, nil},
		{"a map that there is none of", fnRemove, []any{9, "x-a"}, bad, nil},
		{
			"every field", fnSetPairs,
			[]any{mapRequest, ht.Pairs(":method", "POST", ":path", "/orders", ":authority", "api.example", ":scheme", "https", "x-b", "1", "X-B", "2", "traceparent", "00-t", "content-length", "7", "te", "x")},
			ok,
			http.Header{"Content-Length": {"4"}, "Traceparent": {"00-t"}, "X-B": {"1", "2"}},
		},
		{"no field at all", fnSetPairs, []any{mapRequest, ""}, ok, http.Header{"Content-Length": {"4"}, "Traceparent": {"00-t"}}},
		{"every field, with one that is none", fnSetPairs, []any{mapRequest, ht.Pairs("x-b", "1", "x c", "1")}, bad, nil},
		{"every field, with a value that is none", fnSetPairs, []any{mapRequest, ht.Pairs("x-b", "1\n")}, bad, nil},
		{"every field, with another method", fnSetPairs, []any{mapRequest, ht.Pairs(":method", "GET", "x-b", "1")}, bad, nil},
		{"every field, with a path that is none", fnSetPairs, []any{mapRequest, ht.Pairs(":path", "orders", "x-b", "1")}, bad, nil},
		{"a map that is cut off", fnSetPairs, []any{mapRequest, ht.Pairs("x-b", "1")[:9]}, bad, nil},
		{"more entries than a map has", fnSetPairs, []any{mapRequest, ht.Pairs(slices.Repeat([]string{"x-b", "1"}, mapEntries+1)...)}, bad, nil},
		{"the trailers as a whole", fnSetPairs, []any{mapRequestTrailers, ht.Pairs("x-b", "1")}, bad, nil},
	} {
		t.Run(tc.name, func(t *testing.T) {
			h := newHarness(t)
			p := newProbe(newest, tc.fn)
			p.status(tc.status, tc.fn, tc.args...)
			f := h.filter(filterPlugin(p.in(onHeaders), v1alpha1.PhaseOnRequestHeaders), buildOpts{})
			x := posted(http.Header{"X-A": {"1", "2"}, "Content-Length": {"4"}, "Traceparent": {"00-t"}}, "body")
			was := x.Hdr.Clone()
			pass(t, f, phase.OnRequestHeaders, x)
			p.check(t, sole(t, f))
			want := tc.want
			if want == nil {
				want = was
			}
			if !maps.EqualFunc(x.Hdr, want, slices.Equal) {
				t.Errorf("header = %v, want %v", x.Hdr, want)
			}
			if m := x.Msg.(*filtertest.Message); m.PathV != "" || m.Query != "" {
				t.Errorf("the request goes on with %q?%q, want its own target", m.PathV, m.Query)
			}
		})
	}
}

// TestFilterKeepsCredentialsItCannotRead: a filter that puts back the map that it read
// does not take away the credentials that were hidden from it, and one that writes a
// credential of its own puts it in the place of the old one.
func TestFilterKeepsCredentialsItCannotRead(t *testing.T) {
	h := newHarness(t)
	p := newProbe(newest, fnSetPairs)
	p.ok(fnSetPairs, mapRequest, ht.Pairs("x-a", "2", "cookie", "c=d"))
	opts := filterPlugin(p.in(onHeaders), v1alpha1.PhaseOnRequestHeaders)
	opts.caps = everyCapability(v1alpha1.CapabilityCredentialsRead)
	f := h.filter(opts, buildOpts{})
	x := posted(http.Header{"X-A": {"1"}, "Authorization": {"Bearer t"}, "Cookie": {"a=b"}}, "")
	pass(t, f, phase.OnRequestHeaders, x)
	p.check(t, sole(t, f))
	if want := (http.Header{"X-A": {"2"}, "Authorization": {"Bearer t"}, "Cookie": {"c=d"}}); !maps.EqualFunc(x.Hdr, want, slices.Equal) {
		t.Errorf("header = %v, want %v", x.Hdr, want)
	}
}

// TestFilterWritesThePath: :path gives the request another path and query, under the
// rules of a transform.request that rewrites a path; a path that breaks one changes
// nothing. The filter then reads the new one.
func TestFilterWritesThePath(t *testing.T) {
	for _, tc := range []struct {
		value, path, query string // path "" for a value that is refused
	}{
		{"/new", "/new", ""},
		{"/new/?a=1&b=2", "/new/", "a=1&b=2"},
		{"/a%7eb", "/a~b", ""},
		{"/new?", "/new", ""},
		{"new", "", ""},
		{"", "", ""},
		{"*", "", ""},
		{"/a/../b", "", ""},
		{"/a/%2e%2e/b", "", ""},
		{"/a%zz", "", ""},
		{"/a#b", "", ""},
		{"http://other.example/", "", ""},
	} {
		t.Run(tc.value, func(t *testing.T) {
			for _, fn := range []string{fnReplace, fnSetPairs} {
				h := newHarness(t)
				p := newProbe(newest, fn, fnMapValue)
				status := proxywasm.StatusOK
				if tc.path == "" {
					status = proxywasm.StatusBadArgument
				}
				if fn == fnReplace {
					p.status(status, fn, mapRequest, ":path", tc.value)
				} else {
					p.status(status, fn, mapRequest, ht.Pairs(":path", tc.value))
				}
				want := "/orders?q=1"
				if tc.path != "" {
					if want = tc.path; tc.query != "" {
						want += "?" + tc.query
					}
				}
				p.gives(want, fnMapValue, mapRequest, ":path")
				f := h.filter(filterPlugin(p.in(onHeaders), v1alpha1.PhaseOnRequestHeaders), buildOpts{})
				x := posted(nil, "")
				m := &filtertest.Message{Hdr: x.Hdr, PathV: "/orders", Query: "q=1"}
				x.Msg = m
				pass(t, f, phase.OnRequestHeaders, x)
				p.check(t, sole(t, f))
				if got := m.PathV + "?" + m.Query; tc.path != "" && got != tc.path+"?"+tc.query || tc.path == "" && got != "/orders?q=1" {
					t.Errorf("%s: the request goes on with %q", fn, got)
				}
			}
		})
	}
}

// TestFilterWritesResponseHeaders: a response has its fields written in every Phase
// before it goes to the client, and its status stays what it is; onLog has the map to
// read alone.
func TestFilterWritesResponseHeaders(t *testing.T) {
	for _, ph := range []v1alpha1.Phase{v1alpha1.PhaseOnResponse, v1alpha1.PhaseOnUpstreamResponseHeaders, v1alpha1.PhaseOnUpstreamResponseBody} {
		t.Run(string(ph), func(t *testing.T) {
			h := newHarness(t)
			p := newProbe(newest, mapFunctions()...)
			p.ok(fnAddValue, mapResponse, "x-a", "2")
			p.ok(fnReplace, mapResponse, "x-b", "2")
			p.ok(fnRemove, mapResponse, "x-c")
			p.ok(fnReplace, mapResponse, ":status", "200")
			p.status(proxywasm.StatusBadArgument, fnReplace, mapResponse, ":status", "500")
			p.status(proxywasm.StatusBadArgument, fnReplace, mapResponse, ":path", "/")
			p.status(proxywasm.StatusBadArgument, fnReplace, mapResponse, "host", "a")
			p.status(proxywasm.StatusBadArgument, fnAddValue, mapRequest, "x-a", "2")
			p.status(proxywasm.StatusBadArgument, fnSetPairs, mapRequest, ht.Pairs("x-a", "2"))
			p.status(proxywasm.StatusBadArgument, fnAddValue, mapResponseTrailers, "x-a", "2")
			callback := onAnswer
			if ph == v1alpha1.PhaseOnUpstreamResponseBody {
				callback = onAnswerBody
			}
			scope := phase.ScopeUpstream
			if ph == v1alpha1.PhaseOnResponse {
				scope = phase.ScopeRoute
			}
			f := h.filter(filterPlugin(p.in(callback), ph), buildOpts{scope: scope})
			x := posted(http.Header{"X-A": {"1"}}, "")
			hdr := http.Header{"X-A": {"1"}, "X-B": {"1"}, "X-C": {"1"}}
			if scope == phase.ScopeUpstream {
				arrived(attempt(x, 1, http.Header{}, 0), 200, hdr, "body")
			} else {
				answered(x, 200, hdr, "body")
			}
			parsed, _ := phase.Parse(ph)
			pass(t, f, parsed, x)
			p.check(t, sole(t, f))
			if want := (http.Header{"X-A": {"1", "2"}, "X-B": {"2"}}); !maps.EqualFunc(hdr, want, slices.Equal) {
				t.Errorf("header = %v, want %v", hdr, want)
			}
		})
	}
	t.Run("onLog", func(t *testing.T) {
		h := newHarness(t)
		p := newProbe(newest, fnAddValue, fnSetPairs)
		p.status(proxywasm.StatusBadArgument, fnAddValue, mapResponse, "x-a", "2")
		p.status(proxywasm.StatusBadArgument, fnAddValue, mapRequest, "x-a", "2")
		p.status(proxywasm.StatusBadArgument, fnSetPairs, mapResponse, "")
		p.g.On("proxy_on_log", nil, p.code)
		p.g.All()
		f := h.filter(filterPlugin(p.g, v1alpha1.PhaseOnLog), buildOpts{})
		pass(t, f, phase.OnLog, answered(posted(nil, ""), 200, http.Header{"X-A": {"1"}}, ""))
		p.check(t, sole(t, f))
	})
}

// TestFilterWritesTheOutgoingRequest: at Upstream scope a write changes the attempt and
// never the request of the client.
func TestFilterWritesTheOutgoingRequest(t *testing.T) {
	h := newHarness(t)
	p := newProbe(newest, fnAddValue, fnReplace)
	p.ok(fnAddValue, mapRequest, "x-new", "1")
	p.ok(fnReplace, mapRequest, ":path", "/v2/orders")
	f := h.filter(filterPlugin(p.in(onHeaders), v1alpha1.PhaseOnUpstreamRequest), buildOpts{scope: phase.ScopeUpstream})
	x := attempt(posted(http.Header{}, ""), 1, http.Header{}, 0)
	m := &targetMessage{u: x.LegV.Request.URL}
	x.Msg = m
	pass(t, f, phase.OnUpstreamRequest, x)
	p.check(t, sole(t, f))
	if x.LegV.Request.Header.Get("X-New") != "1" || x.Hdr.Get("X-New") != "" {
		t.Errorf("header of the attempt %v and of the client's request %v, want X-New on the attempt alone", x.LegV.Request.Header, x.Hdr)
	}
	if got := x.LegV.Request.URL.String(); got != "http://10.0.0.7:8080/v2/orders" {
		t.Errorf("URL of the attempt = %s", got)
	}
}

// targetMessage is the message of an attempt, whose path and query are those of its URL.
type targetMessage struct {
	filtertest.Message
	u *url.URL
}

func (m *targetMessage) SetPath(p string)     { m.u.Path = p }
func (m *targetMessage) SetRawQuery(q string) { m.u.RawQuery = q }

var _ filter.Message = (*targetMessage)(nil)

// TestFilterHeaderPointers: a pointer outside the filter's memory is
// InvalidMemoryAccess, for a name, for a value, for a map and for the place of an
// answer, and the filter goes on.
func TestFilterHeaderPointers(t *testing.T) {
	const invalid = proxywasm.StatusInvalidMemoryAccess
	const out = 1 << 30 // far behind the end of the memory
	h := newHarness(t)
	p := newProbe(newest, mapFunctions()...)
	p.status(invalid, fnMapSize, mapRequest, out)
	p.status(invalid, fnMapPairs, mapRequest, out, 64)
	p.status(invalid, fnMapPairs, mapRequest, 64, out)
	p.status(invalid, fnMapValue, mapRequest, out, 1, 64, 68)
	p.status(invalid, fnMapValue, mapRequest, 0, -1, 64, 68)
	p.status(invalid, fnMapValue, mapRequest, "x-a", out, 64)
	p.status(invalid, fnMapValue, mapRequest, "x-a", 64, out)
	for _, fn := range []string{fnAddValue, fnReplace} {
		p.status(invalid, fn, mapRequest, out, 1, "1")
		p.status(invalid, fn, mapRequest, "x-a", out, 1)
	}
	p.status(invalid, fnRemove, mapRequest, out, 1)
	p.status(invalid, fnSetPairs, mapRequest, out, 8)
	f := h.filter(filterPlugin(p.in(onHeaders), v1alpha1.PhaseOnRequestHeaders), buildOpts{})
	x := posted(http.Header{"X-A": {"1"}}, "")
	pass(t, f, phase.OnRequestHeaders, x)
	p.check(t, sole(t, f))
	if x.Hdr.Get("X-A") != "1" {
		t.Errorf("header = %v, want it as it was", x.Hdr)
	}
}
