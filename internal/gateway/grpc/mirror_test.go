// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package grpc_test

import (
	"net/http"
	"slices"
	"strings"
	"testing"
	"time"

	"connectrpc.com/connect"

	"github.com/ravindu-rev/ruralz/internal/config/diag"
	"github.com/ravindu-rev/ruralz/internal/config/pipeline"
	"github.com/ravindu-rev/ruralz/internal/grpc/descriptor/descriptortest"
	"github.com/ravindu-rev/ruralz/internal/telemetry/catalog"
	"github.com/ravindu-rev/ruralz/internal/testkit/mockgrpc"
	"github.com/ravindu-rev/ruralz/internal/testkit/promtext"
)

// mirrored is the field of a Route whose requests go to the Upstream shadow, too.
const mirrored = "  mirrors: [{upstream: shadow}]\n"

// echoes returns a handler of unary calls that sends the message back. It notes the
// procedure, the message and the metadata x-tenant of each call.
func echoes(of *notes) mockgrpc.Handler {
	return mockgrpc.Unary(func(c *mockgrpc.Call, m []byte) ([]byte, error) {
		of.add(c.Procedure, string(m), strings.Join(c.Metadata["x-tenant"], ","))
		return m, nil
	})
}

// settled waits until no copy for a mirror is under way. One is from before its Upstream
// gets the call, so a client that has its answer misses none.
func (n *node) settled() {
	n.t.Helper()
	n.eventually("the end of the copies", func() bool {
		for _, rt := range n.holder.Active().Routes {
			for _, m := range rt.Mirrors {
				if m.InFlight.Load() != 0 {
					return false
				}
			}
		}
		return true
	})
}

// wantCopies checks how many copies the Node has sent to its mirrors, and that it
// counts no others.
func (n *node) wantCopies(sent int) {
	n.t.Helper()
	m := n.metrics()
	got, all := m.Sum(catalog.UpstreamMirrorsTotal, promtext.L("upstream", "shadow", "result", "sent")), m.Sum(catalog.UpstreamMirrorsTotal, promtext.L())
	if got != float64(sent) || all != got {
		n.t.Errorf("%v of %v copies were sent, want %d and no others", got, all, sent)
	}
}

// TestMirroredCalls: a unary call goes to the mirror of its Route, too, in every client
// protocol over every version of HTTP, and a call that streams in either direction never
// does. Without descriptors only the unary calls of Connect say that they are unary, so
// the others count as streams, and validation warns of exactly the bundles that miss them
// (docs/architecture/09-traffic-management-and-resilience.md "Mirroring").
func TestMirroredCalls(t *testing.T) {
	var got notes
	s, shadow := serve(t, mockgrpc.Echo), serve(t, echoes(&got))
	pen, ink := item("pen", 2), item("ink", 1)
	desk := descriptortest.Compile(t, descriptortest.Source{Name: "desk.proto", Text: deskProto})
	half := cart(t, mirrored, s.Addr()).with(upstreamDoc("mart", "", s.Addr()))
	half.docs[1] = doc("Route", "cart", "  match: {grpc: {service: shop.v1.Cart}}\n  upstreams: [{name: shop, weight: 1}, {name: mart, weight: 1}]\n"+mirrored)
	for _, b := range []struct {
		name   string
		bundle bundle
		// known tells that the Node knows the type of each method.
		known bool
	}{
		{"with descriptors", cart(t, mirrored, s.Addr()), true},
		{"without descriptors", opaque(mirrored, s.Addr()), false},
		{"with descriptors of another service", bundle{
			docs:  []string{upstreamDoc("shop", described(desk), s.Addr()), routeDoc("cart", "", "shop", mirrored)},
			files: map[string][]byte{shopFile: desk},
		}, false},
		{"with descriptors of one of two Upstreams", half, false},
	} {
		t.Run(b.name, func(t *testing.T) {
			n, copies := newNode(t, b.bundle.with(upstreamDoc("shadow", "", shadow.Addr()))), 0
			if warned := slices.ContainsFunc(n.said, func(d diag.Diagnostic) bool {
				return d.Code == pipeline.CodeMissedCalls && d.Resource.Name == "cart"
			}); warned == b.known {
				t.Errorf("validation warns of the mirrors that miss calls: %t, want %t; it says %v", warned, !b.known, n.said)
			}
			for _, p := range n.pairs() {
				for _, m := range []struct {
					name, path string
					kind       connect.StreamType
					msgs       []string
				}{
					{"a unary call", cartPut, unaryKind, []string{pen}},
					{"a unary call without fields", cartPut, unaryKind, []string{""}},
					{"a server stream", cartWatch, connect.StreamTypeServer, []string{pen}},
					{"a client stream", cartUpload, connect.StreamTypeClient, []string{pen}},
					{"a bidirectional stream", cartChat, connect.StreamTypeBidi, []string{pen, ink}},
				} {
					if m.kind == connect.StreamTypeBidi && p.w.major == 1 {
						continue
					}
					if r := p.w.client(p.p).call(within(t), m.path, m.kind, nil, m.msgs...); r.err != nil || !slices.Equal(r.msgs, m.msgs) {
						t.Errorf("%s in %s ended with %v, want %q and OK", m.name, p, r, m.msgs)
					}
					n.settled()
					var want []string
					if m.kind == unaryKind && (b.known || p.p == connectRPC) {
						want = []string{m.path, m.msgs[0], ""}
						copies++
					}
					if g := got.take(); !slices.Equal(g, want) {
						t.Errorf("of %s in %s the mirror got %q, want %q", m.name, p, g, want)
					}
				}
			}
			n.wantCopies(copies)
		})
	}
}

// TestMirrorGetsTheAttempt: the copy is the call that the first attempt makes, after the
// Policies of the Route and of its Upstream, in protobuf whatever the client speaks, and
// within the time that the client gives its call. The Policies of the Upstream of the
// mirror do not run.
func TestMirrorGetsTheAttempt(t *testing.T) {
	var got, copied notes
	times := make(chan time.Duration, 1)
	s := serve(t, echoes(&got))
	shadow := serve(t, func(c *mockgrpc.Call) error {
		times <- c.Timeout
		return echoes(&copied)(c)
	})
	set, more := shopSet(t), "  timeout: 60s\n"+mirrored+attached("seven")
	n := newNode(t, bundle{
		docs: []string{
			upstreamDoc("shop", described(set)+attached("tenant", "plural"), s.Addr()),
			upstreamDoc("shadow", attached("other"), shadow.Addr()),
			routeDoc("put", "Put", "shop", more),
			routeDoc("get", "Get", "shop", more),
			policyDoc("seven", "transform.request", `{set: [{target: body, name: count, valueExpression: '"7"'}]}`, ""),
			policyDoc("plural", "transform.request", `{set: [{target: body, name: name, valueExpression: 'request.body.name + "s"'}]}`, ""),
			policyDoc("tenant", "headers", "{request: {set: [{name: x-tenant, value: acme}]}}", ""),
			policyDoc("other", "headers", "{request: {set: [{name: x-tenant, value: other}]}}", ""),
		},
		files: map[string][]byte{shopFile: set},
	})
	check := func(what, path string) {
		t.Helper()
		n.settled()
		want := []string{path, item("pens", 7), "acme"}
		if g, c := got.take(), copied.take(); !slices.Equal(g, want) || !slices.Equal(c, want) {
			t.Errorf("of %s the Upstream got %q and the mirror %q, want %q of both", what, g, c, want)
		}
		if d := <-times; d <= 0 || d > patience {
			t.Errorf("the mirror has %v for %s, want the time of the client", d, what)
		}
	}
	for _, p := range n.pairs() {
		c := p.w.client(p.p)
		if r := c.call(within(t), cartPut, unaryKind, nil, item("pen", 2)); r.err != nil {
			t.Fatalf("the call in %s ended with %v", p, r)
		}
		check(p.String(), cartPut)
		if r := c.json().call(within(t), cartPut, unaryKind, nil, `{"name": "pen"}`); r.err != nil {
			t.Fatalf("the call in %s with JSON ended with %v", p, r)
		}
		check(p.String()+" with JSON", cartPut)
	}
	if a := n.plain(1).get(t, getPath(cartGet, "proto", item("pen", 2)), http.Header{"Connect-Timeout-Ms": {"20000"}}); a.status != http.StatusOK {
		t.Fatalf("the answer to a GET is %+v", a)
	}
	check("a Connect GET", cartGet)
}

// TestMirrorOfCallsFailsAlone: a mirror that nobody answers for changes nothing for the
// client, nor in the access record of its call.
func TestMirrorOfCallsFailsAlone(t *testing.T) {
	s := serve(t, mockgrpc.Echo)
	n := newNode(t, cart(t, mirrored, s.Addr()).with(upstreamDoc("shadow", "", closedAddr(t))))
	pen, pairs := item("pen", 2), n.pairs()
	for _, p := range pairs {
		if r := p.w.client(p.p).call(within(t), cartPut, unaryKind, nil, pen); r.err != nil || !slices.Equal(r.msgs, []string{pen}) {
			t.Errorf("the call in %s ended with %v, want %q and OK", p, r, pen)
		}
		if rec := n.lastRecord(); rec.Status != 0 || rec.Code != "" || rec.Upstream != "shop" || rec.Attempts != 1 {
			t.Errorf("the access record of the call in %s is %+v, want OK of shop after one attempt", p, rec)
		}
	}
	n.settled()
	if failed := n.metrics().Sum(catalog.UpstreamMirrorsTotal, promtext.L("route", "cart", "upstream", "shadow", "result", "failed")); failed != float64(len(pairs)) {
		t.Errorf("%v copies failed, want %d", failed, len(pairs))
	}
}

// TestMirroredTranscodedRequests: the call that the Node makes of a request goes to the
// mirror of its Route as it goes to the Upstream. A request that is no call goes to
// neither.
func TestMirroredTranscodedRequests(t *testing.T) {
	var got, copied notes
	s, shadow := serve(t, echoes(&got)), serve(t, echoes(&copied))
	n, copies := newNode(t, rest(t, mirrored, s.Addr()).with(upstreamDoc("shadow", "", shadow.Addr()))), 0
	for _, tc := range []struct {
		name, method, target, body string
		status                     int
		want                       []string
	}{
		{"path and query", http.MethodGet, "/v1/items/pen?count=7", "", http.StatusOK, []string{storeGet, item("pen", 7), ""}},
		{"a body", http.MethodPost, "/v1/items", `{"name":"pen","count":7}`, http.StatusOK, []string{storeAdd, item("pen", 7), ""}},
		{"a message without fields", http.MethodPost, "/v1/items", `{}`, http.StatusOK, []string{storeAdd, "", ""}},
		{"a method that streams", http.MethodGet, "/v1/items/pen/events", "", http.StatusNotFound, nil},
		{"no JSON", http.MethodPost, "/v1/items", `{"name":`, http.StatusBadRequest, nil},
	} {
		for _, w := range n.wires() {
			media := ""
			if tc.body != "" {
				media = mediaJSON
			}
			if a := w.content(t, tc.method, tc.target, media, tc.body); a.status != tc.status {
				t.Errorf("the answer to %s over %s is %+v, want %d", tc.name, w.name, a, tc.status)
			}
			n.settled()
			if tc.want != nil {
				copies++
			}
			if g, c := got.take(), copied.take(); !slices.Equal(g, tc.want) || !slices.Equal(c, tc.want) {
				t.Errorf("of %s over %s the Upstream got %q and the mirror %q, want %q of both", tc.name, w.name, g, c, tc.want)
			}
		}
	}
	n.wantCopies(copies)
}

// TestMirroredRequestsOfCalls: the request that the Node makes of a call goes to the
// mirror of its Route as it goes to the API, after the Policies of the API's Upstream, in
// every client protocol, and the client has the reply of the API. A call that becomes no
// request goes to neither.
func TestMirroredRequestsOfCalls(t *testing.T) {
	var got, copied notes
	serves := func(of *notes, status int, body string) string {
		return api(t, func(w http.ResponseWriter, r *http.Request) {
			of.request(t, r)
			of.add(r.Header.Get("X-Tenant"))
			answers(status, http.Header{"Content-Type": {mediaJSON}}, body)(w, r)
		})
	}
	b := calls(t, mirrored)
	b.docs[0] = apiDoc("api", described(b.files[shopFile])+attached("tenant"), serves(&got, http.StatusOK, `{"name":"ink"}`))
	n, copies := newNode(t, b.with(
		apiDoc("shadow", "", serves(&copied, http.StatusInternalServerError, `{"name":"cap"}`)),
		policyDoc("tenant", "headers", "{request: {set: [{name: x-tenant, value: acme}]}}", ""),
	)), 0
	for _, tc := range []struct {
		name, path, message string
		code                connect.Code
		want                []string
	}{
		{name: "path and query", path: storeGet, message: item("pen", 7), want: []string{"GET /v1/items/pen?count=7", "", "", "acme"}},
		{name: "a body", path: storeAdd, message: item("pen", 7), want: []string{"POST /v1/items", mediaJSON, `{"name":"pen","count":"7"}`, "acme"}},
		{name: "a message that no rule carries", path: storeGet, code: connect.CodeInvalidArgument},
		{name: "a method without a rule", path: storeCount, message: item("pen", 7), code: connect.CodeUnimplemented},
	} {
		for _, p := range n.pairs() {
			r := p.w.client(p.p).call(within(t), tc.path, unaryKind, nil, tc.message)
			if tc.want == nil {
				if r.code != tc.code {
					t.Errorf("the call with %s in %s ended with %v, want %v", tc.name, p, r, tc.code)
				}
			} else if copies++; r.err != nil || !slices.Equal(r.msgs, []string{item("ink", 0)}) {
				t.Errorf("the call with %s in %s ended with %v, want the reply of the API", tc.name, p, r)
			}
			n.settled()
			if g, c := got.take(), copied.take(); !slices.Equal(g, tc.want) || !slices.Equal(c, tc.want) {
				t.Errorf("of the call with %s in %s the API got %q and the mirror %q, want %q of both", tc.name, p, g, c, tc.want)
			}
		}
	}
	n.wantCopies(copies)
}
