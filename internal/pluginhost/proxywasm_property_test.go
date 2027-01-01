// Copyright 2027 Revington
// SPDX-License-Identifier: Apache-2.0

package pluginhost

import (
	"crypto/tls"
	"encoding/binary"
	"net/http"
	"net/netip"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/ravindu-rev/ruralz/internal/expr"
	"github.com/ravindu-rev/ruralz/internal/filter"
	"github.com/ravindu-rev/ruralz/internal/filter/filtertest"
	"github.com/ravindu-rev/ruralz/internal/phase"
	ht "github.com/ravindu-rev/ruralz/internal/pluginhost/pluginhosttest"
	"github.com/ravindu-rev/ruralz/internal/pluginhost/proxywasm"
	"github.com/ravindu-rev/ruralz/pkg/config/v1alpha1"
)

// path is a property path as a filter writes it, of names with dots between them.
func path(name string) string { return strings.ReplaceAll(name, ".", "\x00") }

// integer is the value of a property that is a number.
func integer(n int64) string {
	return string(binary.LittleEndian.AppendUint64(nil, uint64(n))) //nolint:gosec // G115: a number travels as its bits.
}

// described returns an Exchange in Phase ph of which everything is known that a
// property tells.
func described(ph v1alpha1.Phase) *filtertest.Exchange {
	x := posted(http.Header{"Referer": {"https://shop.example/"}, "User-Agent": {"curl/8"}, "X-Many": {"1", "2"}}, "hello")
	x.ID, x.Start = "req-1", epoch()
	x.ReceivedV.Authority, x.ReceivedV.RawQuery = "api.example:8443", "q=1"
	x.SourceV = filter.Source{IP: netip.MustParseAddr("192.0.2.1"), Port: 4711}
	x.TLSV = &filter.ConnTLS{State: &tls.ConnectionState{Version: tls.VersionTLS13, ServerName: "api.example"}}
	x.VarsV = &expr.Vars{Duration: 12 * time.Millisecond}
	hdr := http.Header{"Content-Length": {"42"}, "X-B": {"1"}}
	switch ph {
	case v1alpha1.PhaseOnUpstreamRequest, v1alpha1.PhaseOnUpstreamResponseHeaders, v1alpha1.PhaseOnUpstreamResponseBody:
		attempt(x, 1, x.Hdr, 5)
		if ph != v1alpha1.PhaseOnUpstreamRequest {
			arrived(x, 201, hdr, "world")
		}
	case v1alpha1.PhaseOnResponse, v1alpha1.PhaseOnLog:
		answered(x, 201, hdr, "world")
	default:
	}
	return x
}

// TestFilterProperties: the properties that the Node serves, in each Phase with what that
// Phase knows, and no other.
func TestFilterProperties(t *testing.T) {
	always := map[string]string{
		"plugin_name": "p", "plugin_root_id": "", "plugin_vm_id": "",
		"request.method": "POST", "request.protocol": "HTTP/1.1", "request.id": "req-1", "request.time": integer(epoch().UnixNano()),
		"request.size": integer(5), "request.referer": "https://shop.example/", "request.useragent": "curl/8",
		"request.headers.x-many": "1, 2", "request.headers.X-Many": "1, 2",
		"source.address": "192.0.2.1:4711", "source.port": integer(4711),
		"connection.requested_server_name": "api.example", "connection.tls_version": "TLSv1.3", "route_name": "orders",
	}
	client := map[string]string{
		"request.path": "/orders?q=1", "request.url_path": "/orders", "request.query": "q=1", "request.host": "api.example:8443", "request.scheme": "https",
		"request.headers": ht.Pairs(":method", "POST", ":path", "/orders?q=1", ":authority", "api.example:8443", ":scheme", "https",
			"referer", "https://shop.example/", "user-agent", "curl/8", "x-many", "1", "x-many", "2"),
		"request.headers.:path": "/orders?q=1", "request.headers.host": "api.example:8443",
	}
	leg := map[string]string{
		"request.path": "/v1/orders?q=1", "request.url_path": "/v1/orders", "request.query": "q=1", "request.host": "orders.internal", "request.scheme": "http",
		"cluster_name": "orders", "upstream.address": "10.0.0.7:8080", "upstream.port": integer(8080),
	}
	response := map[string]string{
		"response.code": integer(201), "response.size": integer(42), "response.headers.x-b": "1", "response.headers.:status": "201",
		"response.headers": ht.Pairs(":status", "201", "content-length", "42", "x-b", "1"),
	}
	log := map[string]string{"request.duration": integer(int64(12 * time.Millisecond))}
	never := []string{
		"", "request", "response", "request.nothing", "request.headers.x-none", "response.headers.x-none", "request.total_size", "response.total_size",
		"response.flags", "response.code_details", "response.grpc_status", "response.trailers", "destination.address", "destination.port", "connection.id",
		"connection.mtls", "connection.subject_peer_certificate", "upstream.tls_version", "node", "node.id", "cluster_metadata", "route_metadata",
		"listener_direction", "listener_metadata", "filter_state", "xds.route_name", "plugin_name.more", "source.address.more", "other.headers.x-many",
	}
	var all []string
	for _, m := range []map[string]string{always, client, leg, response, log} {
		for name := range m {
			all = append(all, name)
		}
	}
	slices.Sort(all)
	for _, tc := range []struct {
		phase v1alpha1.Phase
		scope phase.Scope
		has   []map[string]string
	}{
		{v1alpha1.PhaseOnRequestHeaders, phase.ScopeRoute, []map[string]string{always, client}},
		{v1alpha1.PhaseOnRequestBody, phase.ScopeRoute, []map[string]string{always, client}},
		{v1alpha1.PhaseOnUpstreamRequest, phase.ScopeUpstream, []map[string]string{always, leg}},
		{v1alpha1.PhaseOnUpstreamResponseHeaders, phase.ScopeUpstream, []map[string]string{always, leg, response}},
		{v1alpha1.PhaseOnUpstreamResponseBody, phase.ScopeUpstream, []map[string]string{always, leg, response}},
		{v1alpha1.PhaseOnResponse, phase.ScopeRoute, []map[string]string{always, client, response}},
		{v1alpha1.PhaseOnLog, phase.ScopeRoute, []map[string]string{always, client, response, log}},
	} {
		t.Run(string(tc.phase), func(t *testing.T) {
			h := newHarness(t)
			p := newProbe(newest, fnProperty)
			for _, name := range slices.Compact(all) {
				i := slices.IndexFunc(tc.has, func(m map[string]string) bool { _, ok := m[name]; return ok })
				switch {
				case i >= 0:
					p.gives(tc.has[i][name], fnProperty, path(name))
				case name != "request.headers" && !strings.HasPrefix(name, "request.headers."): // Others than at Upstream scope, but there.
					p.fails(proxywasm.StatusNotFound, fnProperty, path(name))
				}
			}
			for _, name := range never {
				p.fails(proxywasm.StatusNotFound, fnProperty, path(name))
			}
			p.gives("p", fnProperty, "plugin_name\x00") // As the C++ SDK writes a path.
			ph, _ := phase.Parse(tc.phase)
			callback := filterCallback(ph)
			if tc.phase == v1alpha1.PhaseOnLog {
				p.g.On(callback, nil, p.code)
				p.g.All()
			} else {
				p.in(callback)
			}
			f := h.filter(filterPlugin(p.g, tc.phase), buildOpts{scope: tc.scope})
			pass(t, f, ph, described(tc.phase))
			p.check(t, sole(t, f))
		})
	}
}

// TestFilterPropertiesUnknown: what the Node does not know of a request is not found,
// where an empty value would look like one that the client sent.
func TestFilterPropertiesUnknown(t *testing.T) {
	h := newHarness(t)
	p := newProbe(newest, fnProperty)
	for _, name := range []string{
		"request.protocol", "request.id", "request.size", "request.referer", "request.useragent", "source.address", "source.port",
		"connection.requested_server_name", "connection.tls_version", "route_name",
	} {
		p.fails(proxywasm.StatusNotFound, fnProperty, path(name))
	}
	p.gives("", fnProperty, path("request.query"))
	p.gives("/orders", fnProperty, path("request.path"))
	f := h.filter(filterPlugin(p.in(onHeaders), v1alpha1.PhaseOnRequestHeaders), buildOpts{})
	x := exchange(nil)
	x.ID, x.RouteV, x.ReceivedV = "", nil, filter.Received{ContentLength: -1}
	x.TLSV = &filter.ConnTLS{State: &tls.ConnectionState{}}
	pass(t, f, phase.OnRequestHeaders, x)
	p.check(t, sole(t, f))

	// A source behind a proxy has no port, and a response need not say its length.
	h = newHarness(t)
	p = newProbe(newest, fnProperty)
	p.gives("192.0.2.1:0", fnProperty, path("source.address"))
	p.fails(proxywasm.StatusNotFound, fnProperty, path("source.port"))
	p.fails(proxywasm.StatusNotFound, fnProperty, path("response.size"))
	f = h.filter(filterPlugin(p.in(onAnswer), v1alpha1.PhaseOnResponse), buildOpts{})
	x = answered(posted(nil, ""), 200, nil, "")
	x.SourceV = filter.Source{IP: netip.MustParseAddr("192.0.2.1")}
	pass(t, f, phase.OnResponse, x)
	p.check(t, sole(t, f))
}

// TestFilterSetsProperties: a property that a filter sets is there for the later
// callbacks of the same request, in the place of one that the Node serves as well, and
// for no other request; together they take no more than the context of a Policy.
func TestFilterSetsProperties(t *testing.T) {
	const missing, full = proxywasm.StatusNotFound, proxywasm.StatusInternalFailure
	h := newHarness(t)
	p := newProbe(newest, fnProperty, fnSetProperty)
	later := &probe{g: p.g}
	p.fails(missing, fnProperty, path("mine.a"))
	p.ok(fnSetProperty, path("mine.a"), "1")
	p.ok(fnSetProperty, path("mine.a")+"\x00", "2")
	p.ok(fnSetProperty, path("request.path"), "/other")
	p.gives("2", fnProperty, path("mine.a"))
	p.gives("/other", fnProperty, path("request.path"))
	p.ok(fnSetProperty, "big", strings.Repeat("v", contextBytes-len("big")-len("mine.a2")-len("request.path/other")))
	p.status(full, fnSetProperty, "b", "")
	p.status(full, fnSetProperty, path("mine.a"), "23")
	p.ok(fnSetProperty, path("mine.a"), "3")
	p.status(full, fnSetProperty, strings.Repeat("n", contextBytes+1), "")
	p.fails(missing, fnProperty, strings.Repeat("n", contextBytes+1))
	later.gives("3", fnProperty, path("mine.a"))
	later.gives("/other", fnProperty, path("request.path"))
	other := p.g.Cell()
	p.g.On(onHeaders, nil,
		ht.LocalGet(0), ht.I32Const(2), ht.Op(ht.OpI32Eq), ht.If(ht.BlockEmpty), p.code, ht.End(),
		ht.LocalGet(0), ht.I32Const(3), ht.Op(ht.OpI32Eq), ht.If(ht.BlockEmpty), p.g.Do(other, fnProperty, path("mine.a"), 64, 68), ht.End(),
		ht.I32Const(0))
	p.g.On(onBody, nil, later.code, ht.I32Const(0))
	p.g.All()
	f := h.filter(filterPlugin(p.g, v1alpha1.PhaseOnRequestHeaders, v1alpha1.PhaseOnRequestBody), buildOpts{})
	x := posted(nil, "body")
	pass(t, f, phase.OnRequestHeaders, x)
	pass(t, f, phase.OnRequestHeaders, posted(nil, "body"))
	pass(t, f, phase.OnRequestBody, x)
	p.check(t, sole(t, f))
	later.check(t, sole(t, f))
	if got := other.Int(sole(t, f).mem()); got != missing {
		t.Errorf("another request reads the property = status %d, want NotFound", got)
	}
	if got := x.Msg.(*filtertest.Message).PathV; got != "" {
		t.Errorf("the request goes on to %q: a property changes nothing of it", got)
	}
}
