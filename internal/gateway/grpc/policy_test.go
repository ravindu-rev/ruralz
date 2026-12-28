// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package grpc_test

import (
	"context"
	"net/http"
	"slices"
	"strings"
	"sync"
	"testing"

	"connectrpc.com/connect"
	"google.golang.org/protobuf/encoding/protowire"

	"github.com/ravindu-rev/ruralz/internal/filter"
	"github.com/ravindu-rev/ruralz/internal/phase"
	"github.com/ravindu-rev/ruralz/internal/testkit/mockgrpc"
)

// notes is what the Policies and the Upstream of a test saw, in order.
type notes struct {
	mu sync.Mutex
	of []string
}

// add notes v.
func (n *notes) add(v ...string) {
	n.mu.Lock()
	defer n.mu.Unlock()
	n.of = append(n.of, v...)
}

// take returns what was noted since the last take.
func (n *notes) take() []string {
	n.mu.Lock()
	defer n.mu.Unlock()
	of := n.of
	n.of = nil
	return of
}

// undeclared returns msg with a field that the descriptors do not declare.
func undeclared(msg string) string {
	b := protowire.AppendTag([]byte(msg), 99, protowire.BytesType)
	return string(protowire.AppendString(b, "x"))
}

// parts returns an Item with the parts given.
func parts(of ...string) string {
	var b []byte
	for _, m := range of {
		b = protowire.AppendTag(b, 5, protowire.BytesType)
		b = protowire.AppendString(b, m)
	}
	return string(b)
}

// unaryKind is the kind of client that each protocol of the tests calls a unary
// method with.
const unaryKind = connect.StreamTypeUnary

// TestMessagePolicies: the Policies of a call with one message each way read and
// change its messages in their JSON form. A message that none of them changes
// passes byte for byte, and a changed one is a message again, with the fields that
// the descriptors do not declare
// (docs/architecture/07-multi-protocol.md "JSON calls and edited messages").
func TestMessagePolicies(t *testing.T) {
	// The fields of odd stand in another order than their numbers, one is there
	// twice and one is not declared. A changed message keeps the order.
	odd := undeclared(item("", 2) + item("ink", 0) + item("pen", 0))
	counts := func(n int64) string { return undeclared(item("", n) + item("pen", 0)) }
	var saw notes
	read := func(ctx context.Context, ph phase.Phase, x filter.Exchange) filter.Result {
		b, err := x.Message().Body(ctx)
		if err != nil {
			return filter.Undecided("", err)
		}
		saw.add(ph.String() + " " + x.Message().Header().Get("Content-Type") + " " + string(b))
		return filter.Next()
	}
	write := func(ctx context.Context, _ phase.Phase, x filter.Exchange) filter.Result {
		if err := x.Message().SetBody(ctx, []byte(`{"name": "book", "count": "9007199254740993"}`)); err != nil {
			return filter.Undecided("", err)
		}
		return filter.Next()
	}
	for _, tc := range []struct {
		name string
		docs []string
		// hook runs as the Policy hook in the Phases.
		hook     hook
		phases   []phase.Phase
		attach   []string
		upstream string
		// request is what the Upstream gets for odd and reply what the client gets for
		// it, and saw what hook notes.
		request, reply string
		saw            []string
	}{
		{
			name: "none reads it", attach: []string{"mark"}, docs: []string{policyDoc("mark", "headers", "{request: {set: [{name: x-a, value: b}]}}", "")},
			request: odd, reply: odd,
		},
		{
			name: "read", hook: read, phases: []phase.Phase{phase.OnRequestBody}, attach: []string{"hook"},
			request: odd, reply: odd, saw: []string{`onRequestBody application/json {"count":"2","name":"pen"}`},
		},
		{
			name: "read on the Upstream", hook: read, phases: []phase.Phase{phase.OnUpstreamResponseBody}, upstream: attached("hook"),
			request: odd, reply: odd, saw: []string{`onUpstreamResponseBody application/json {"count":"2","name":"pen"}`},
		},
		{
			name: "read in a rule", attach: []string{"rule"}, docs: []string{policyDoc("rule", "authz.cel", `{rule: 'request.body.count == "2" && request.body.name == "pen"'}`, "")},
			request: odd, reply: odd,
		},
		{
			name: "checked", attach: []string{"schema"}, docs: []string{policyDoc("schema", "validation.json-schema", `{schema: {type: object, required: [name], properties: {count: {type: string}}}}`, "")},
			request: odd, reply: odd,
		},
		{
			name: "written by a Plugin", hook: write, phases: []phase.Phase{phase.OnRequestBody}, attach: []string{"hook"},
			request: undeclared(item("book", 9007199254740993)), reply: undeclared(item("book", 9007199254740993)),
		},
		{
			name: "transform.request", attach: []string{"change"},
			docs:    []string{policyDoc("change", "transform.request", `{set: [{target: body, name: count, valueExpression: '"7"'}]}`, "")},
			request: counts(7), reply: counts(7),
		},
		{
			name: "transform.request removes", attach: []string{"change"},
			docs:    []string{policyDoc("change", "transform.request", `{remove: [{target: body, name: name}]}`, "")},
			request: undeclared(item("", 2)), reply: undeclared(item("", 2)),
		},
		{
			name: "transform.request on the Upstream", upstream: attached("change"),
			docs:    []string{policyDoc("change", "transform.request", `{body: '{"name": request.body.name + "s"}'}`, "")},
			request: undeclared(item("pens", 0)), reply: undeclared(item("pens", 0)),
		},
		{
			name: "transform.response", attach: []string{"change"},
			docs:    []string{policyDoc("change", "transform.response", `{set: [{target: body, name: count, valueExpression: '"8"'}]}`, "")},
			request: odd, reply: counts(8),
		},
		{
			name: "transform.response on the Upstream", upstream: attached("change"),
			docs:    []string{policyDoc("change", "transform.response", `{body: '{"name": response.body.name + "s"}'}`, "")},
			request: odd, reply: undeclared(item("pens", 0)),
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var got notes
			s := serve(t, mockgrpc.Unary(func(_ *mockgrpc.Call, m []byte) ([]byte, error) {
				got.add(string(m))
				return m, nil
			}))
			set := shopSet(t)
			var route string
			if tc.attach != nil {
				route = attached(tc.attach...)
			}
			b := bundle{
				docs:  append([]string{upstreamDoc("shop", described(set)+tc.upstream, s.Addr()), routeDoc("cart", "Put", "shop", route)}, tc.docs...),
				files: map[string][]byte{shopFile: set},
			}
			if tc.hook != nil {
				b = b.hooked("hook", "", tc.hook, tc.phases...)
			}
			n := newNode(t, b)
			for _, p := range every() {
				t.Run(string(p), func(t *testing.T) {
					r := n.plain(2).client(p).call(within(t), cartPut, unaryKind, nil, odd)
					if r.err != nil || !slices.Equal(r.msgs, []string{tc.reply}) {
						t.Errorf("the call ended with %v, want %q", r, tc.reply)
					}
					if g := got.take(); !slices.Equal(g, []string{tc.request}) {
						t.Errorf("the Upstream got %q, want %q", g, tc.request)
					}
					if g := saw.take(); !slices.Equal(g, tc.saw) {
						t.Errorf("the Policy saw %q, want %q", g, tc.saw)
					}
					if media := r.header.Get("Content-Type"); !strings.HasPrefix(media, "application/") || strings.Contains(media, "json") {
						t.Errorf("the content type of the answer is %q", media)
					}
				})
			}
		})
	}
}

// TestRefusedMessage: a Policy refuses a message by its JSON form, and the client
// learns where it does not hold.
func TestRefusedMessage(t *testing.T) {
	s := serve(t, mockgrpc.Echo)
	b := cart(t, "", s.Addr())
	b.docs[1] = routeDoc("cart", "Put", "shop", attached("schema"))
	n := newNode(t, b.with(policyDoc("schema", "validation.json-schema", `{schema: {type: object, properties: {count: {const: "1"}}}}`, "")))
	for _, p := range every() {
		t.Run(string(p), func(t *testing.T) {
			r := n.plain(2).client(p).call(within(t), cartPut, unaryKind, nil, item("pen", 2))
			if want := "RZ-RT-009: Request body failed validation: "; r.code != connect.CodeInvalidArgument || !strings.HasPrefix(r.message, want) || !strings.Contains(r.message, "/properties/count/const") {
				t.Errorf("the call ended with %v, want INVALID_ARGUMENT and %q with the place in the schema", r, want)
			}
		})
	}
	if c := s.Calls(); c != 0 {
		t.Errorf("the Upstream got %d calls, want none", c)
	}
}

// TestUnplacedEdit: an edit after which nothing says which message has the fields
// that the descriptors do not declare is none that the Policy could decide on: under
// failureMode open the message passes as it was, else the call ends.
func TestUnplacedEdit(t *testing.T) {
	var got notes
	s := serve(t, mockgrpc.Unary(func(_ *mockgrpc.Call, m []byte) ([]byte, error) {
		got.add(string(m))
		return m, nil
	}))
	msg := parts(undeclared(item("pen", 1)), item("ink", 1))
	for _, tc := range []struct{ mode, code string }{{"open", ""}, {"closed", "RZ-RT-011"}} {
		b := cart(t, "", s.Addr())
		b.docs[1] = routeDoc("cart", "Put", "shop", attached("change"))
		n := newNode(t, b.with(policyDoc("change", "transform.request", `{body: '{"parts": [{"name": "cap"}]}'}`, "  failureMode: "+tc.mode+"\n")))
		for _, p := range every() {
			t.Run(tc.mode+" "+string(p), func(t *testing.T) {
				r := n.plain(2).client(p).call(within(t), cartPut, unaryKind, nil, msg)
				g := got.take()
				if tc.code == "" {
					if r.err != nil || !slices.Equal(g, []string{msg}) || !slices.Equal(r.msgs, []string{msg}) {
						t.Errorf("the call ended with %v after the Upstream got %q, want the message as it was", r, g)
					}
					return
				}
				if r.code != connect.CodeUnavailable || r.message != titled(tc.code) || len(g) > 0 {
					t.Errorf("the call ended with %v after the Upstream got %q, want UNAVAILABLE and %s", r, g, titled(tc.code))
				}
			})
		}
	}
}

// TestPolicyAnswers: a Policy that answers a call itself does it in HTTP and in
// JSON, and each client gets that as an answer of its protocol: a message or a
// status, with the header fields as metadata.
func TestPolicyAnswers(t *testing.T) {
	s := serve(t, mockgrpc.Echo)
	for _, tc := range []struct {
		name string
		res  filter.Response
		// msgs are the messages the client gets, of a unary call and of a stream, and
		// code and message its status.
		unary, stream []string
		code          connect.Code
		message       string
		// broken tells that the Policy gives no answer that the client could get.
		broken bool
	}{
		{name: "a message", res: filter.Response{Status: 200, Body: []byte(` {"name": "pen", "count": 3}`)}, unary: []string{item("pen", 3)}, stream: []string{item("pen", 3)}},
		{name: "no body", res: filter.Response{Status: 204, Body: []byte{}}, unary: []string{""}, stream: []string{""}},
		{
			name: "another body", res: filter.Response{Status: 200, Body: []byte("<html>")}, code: connect.CodeUnavailable,
			message: titled("RZ-RT-011") + ": a Policy answers with a body that is no reply of the method", broken: true,
		},
		{name: "a refusal", res: filter.Response{Status: 409, Body: []byte("no")}, code: connect.CodeAborted, message: http.StatusText(http.StatusConflict)},
		{name: "a redirect", res: filter.Response{Status: 302, Header: http.Header{"Location": {"/a"}}, Body: []byte{}}, code: connect.CodeUnknown, message: http.StatusText(http.StatusFound)},
		{
			name: "a status of gRPC", code: connect.CodeOutOfRange, message: "too far",
			res: filter.Response{Status: 200, Header: http.Header{"Grpc-Status": {"11"}, "Grpc-Message": {"too%20far"}}, Body: []byte{}},
		},
		{name: "a code", res: filter.Response{Status: 429, Code: "RZ-RL-001"}, code: connect.CodeResourceExhausted, message: titled("RZ-RL-001")},
		{name: "a code with a detail", res: filter.Response{Status: 400, Code: "RZ-RT-009", Detail: "at /name"}, code: connect.CodeInvalidArgument, message: titled("RZ-RT-009") + ": at /name"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			n := newNode(t, cart(t, attached("hook"), s.Addr()).hooked("hook", "", func(context.Context, phase.Phase, filter.Exchange) filter.Result {
				res := tc.res
				res.Header = http.Header{"X-Policy": {"hook"}}
				for k, v := range tc.res.Header {
					res.Header[k] = v
				}
				return filter.Reply(&res)
			}, phase.OnRequestHeaders))
			for _, p := range every() {
				for _, m := range []struct {
					name, path string
					kind       connect.StreamType
					msgs       []string
				}{
					{"unary", cartPut, unaryKind, tc.unary},
					{"stream", cartWatch, connect.StreamTypeServer, tc.stream},
				} {
					t.Run(string(p)+" "+m.name, func(t *testing.T) {
						r := n.plain(2).client(p).call(within(t), m.path, m.kind, nil, item("ink", 1))
						if r.code != tc.code || r.message != tc.message || !slices.Equal(r.msgs, m.msgs) {
							t.Errorf("the call ended with %v, want %q, %v %q", r, m.msgs, tc.code, tc.message)
						}
						got, want := r.header, []string{"hook"}
						if r.err != nil {
							got = r.trailer
						}
						if tc.broken {
							// The answer is the Node's own.
							want = nil
						}
						if !slices.Equal(got["X-Policy"], want) {
							t.Errorf("the metadata of the answer is %v, want %q of the Policy", got, want)
						}
						if last := n.lastRecord(); last.Status != int(tc.code) || last.Code != tc.res.Code && tc.res.Code != "" {
							t.Errorf("the access record has the status %d and the code %q", last.Status, last.Code)
						}
					})
				}
			}
		})
	}
	if c := s.Calls(); c != 0 {
		t.Errorf("the Upstream got %d calls, want none", c)
	}
}
