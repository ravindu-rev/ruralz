// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package grpc_test

import (
	"context"
	"errors"
	"io"
	"slices"
	"strings"
	"testing"

	"connectrpc.com/connect"

	"github.com/ravindu-rev/ruralz/internal/filter"
	"github.com/ravindu-rev/ruralz/internal/phase"
	"github.com/ravindu-rev/ruralz/internal/testkit/mockgrpc"
)

// TestJSONCalls: a client of any protocol may send and get its messages in JSON.
// The Upstream gets the messages, whatever the type of the method is
// (docs/architecture/07-multi-protocol.md "JSON calls and edited messages").
func TestJSONCalls(t *testing.T) {
	var got notes
	s := serve(t, func(c *mockgrpc.Call) error {
		for {
			m, err := c.Recv()
			if errors.Is(err, io.EOF) {
				break
			}
			if err != nil {
				return err
			}
			got.add(string(m))
			if c.Procedure != cartUpload {
				if err := c.Send(m); err != nil {
					return err
				}
			}
		}
		if c.Procedure == cartUpload {
			return c.Send([]byte(item("sum", 3)))
		}
		return nil
	})
	n := newNode(t, cart(t, "", s.Addr()))
	const sent, text = ` { "count" : 2 , "name" : "p\u0065n", "blob":"AP_8"} `, `{"count":"2","name":"pen","blob":"AP/8"}`
	pen := item("", 2) + item("pen", 0) + "\x1a\x03\x00\xff\xfc"
	for _, w := range n.wires() {
		for _, p := range every() {
			if p == nativeGRPC && w.major == 3 {
				continue
			}
			for _, m := range []struct {
				name, path string
				kind       connect.StreamType
				sent, got  []string
				msgs       []string
			}{
				{"unary", cartPut, unaryKind, []string{sent}, []string{pen}, []string{text}},
				{"unary without fields", cartPut, unaryKind, []string{"{}"}, []string{""}, []string{"{}"}},
				{"server stream", cartWatch, connect.StreamTypeServer, []string{sent}, []string{pen}, []string{text}},
				{"client stream", cartUpload, connect.StreamTypeClient, []string{sent}, []string{pen}, []string{`{"name":"sum","count":"3"}`}},
				{"bidirectional", cartChat, connect.StreamTypeBidi, []string{sent, "{}", sent}, []string{pen, "", pen}, []string{text, "{}", text}},
			} {
				if m.kind == connect.StreamTypeBidi && w.major == 1 {
					continue
				}
				t.Run(w.name+" "+string(p)+" "+m.name, func(t *testing.T) {
					r := w.client(p).json().call(within(t), m.path, m.kind, nil, m.sent...)
					if r.err != nil || !slices.Equal(r.msgs, m.msgs) {
						t.Errorf("the call ended with %v, want %q", r, m.msgs)
					}
					if g := got.take(); !slices.Equal(g, m.got) {
						t.Errorf("the Upstream got %q, want %q", g, m.got)
					}
				})
			}
		}
	}
}

// TestJSONWithoutDescriptors: a call in JSON to a method that the descriptors do not
// have, or whose Upstream pins none, ends with UNIMPLEMENTED, and the Upstream gets
// nothing. The same call with the messages themselves goes through.
func TestJSONWithoutDescriptors(t *testing.T) {
	s := serve(t, mockgrpc.Echo)
	for _, b := range []struct {
		name, path string
		bundle     bundle
	}{
		{"no descriptors", cartWatch, opaque("", s.Addr())},
		{"another method", cartNew, cart(t, "", s.Addr())},
	} {
		n := newNode(t, b.bundle)
		for _, p := range every() {
			for _, kind := range []connect.StreamType{unaryKind, connect.StreamTypeServer} {
				t.Run(b.name+" "+string(p)+" "+kind.String(), func(t *testing.T) {
					before := s.Calls()
					r := n.plain(2).client(p).json().call(within(t), b.path, kind, nil, `{"name":"pen"}`)
					if want := titled("RZ-RT-001") + ": a JSON call needs descriptors of its method"; r.code != connect.CodeUnimplemented || r.message != want || s.Calls() != before {
						t.Errorf("the call ended with %v after %d calls of the Upstream, want UNIMPLEMENTED, %q and none", r, s.Calls()-before, want)
					}
					if r := n.plain(2).client(p).call(within(t), b.path, kind, nil, item("pen", 1)); r.err != nil || !slices.Equal(r.msgs, []string{item("pen", 1)}) {
						t.Errorf("the call with the message ended with %v", r)
					}
				})
			}
		}
	}
}

// TestMessagesWithoutTheOtherForm: text that is no message of the method ends a call
// with INVALID_ARGUMENT, and the client learns which field is wrong. A message of the
// Upstream without a JSON form is a failure of its. A stream ends so behind the
// messages before.
func TestMessagesWithoutTheOtherForm(t *testing.T) {
	s := serve(t, func(c *mockgrpc.Call) error {
		for {
			m, err := c.Recv()
			if errors.Is(err, io.EOF) {
				return nil
			}
			if err != nil {
				return err
			}
			switch string(m) {
			case item("bad", 0):
				m = []byte("\x0a\x02\xff\xff")
			case item("cut", 0):
				m = []byte("\x0a\x05a")
			case item("long", 0):
				// Its text is twice as long.
				m = []byte(item(strings.Repeat("\x01", 20<<10), 1))
			}
			if err := c.Send(m); err != nil {
				return err
			}
		}
	})
	b := cart(t, "", s.Addr())
	b.gateway = "  limits: {maxRequestBodyBytes: 40Ki, maxResponseBodyBytes: 40Ki, maxChunkBytes: 40Ki}\n"
	n := newNode(t, b)
	for _, tc := range []struct {
		name, text    string
		code          connect.Code
		unary, stream string
	}{
		{"no JSON", `{"name":`, connect.CodeInvalidArgument, "RZ-RT-028", "RZ-RT-028"},
		{"nothing", ``, connect.CodeInvalidArgument, "RZ-RT-028", "RZ-RT-028"},
		{"a member twice", `{"name":"a","name":"b"}`, connect.CodeInvalidArgument, "RZ-RT-028", "RZ-RT-028"},
		{"no object", `[]`, connect.CodeInvalidArgument, "RZ-RT-029", "RZ-RT-029"},
		{"another type", `{"count":"many"}`, connect.CodeInvalidArgument, "RZ-RT-029", "RZ-RT-029"},
		{"an unknown field", `{"price":1}`, connect.CodeInvalidArgument, "RZ-RT-029", "RZ-RT-029"},
		{"too long", `{"name":"` + strings.Repeat("p", 48<<10) + `"}`, connect.CodeResourceExhausted, "RZ-RT-003", "RZ-RT-013"},
		{"a reply with invalid text", `{"name":"bad"}`, connect.CodeUnavailable, "RZ-UP-004", "RZ-UP-004"},
		{"a reply that is cut", `{"name":"cut"}`, connect.CodeUnavailable, "RZ-UP-004", "RZ-UP-004"},
		{"a reply whose text is too long", `{"name":"long"}`, connect.CodeResourceExhausted, "RZ-UP-010", "RZ-RT-013"},
	} {
		for _, p := range every() {
			t.Run(tc.name+" "+string(p), func(t *testing.T) {
				r := n.plain(2).client(p).json().call(within(t), cartPut, unaryKind, nil, tc.text)
				if r.code != tc.code || !strings.HasPrefix(r.message, titled(tc.unary)) {
					t.Errorf("the unary call ended with %v, want %v %s", r, tc.code, titled(tc.unary))
				}
				if field := map[string]string{"another type": "count", "a reply with invalid text": "name"}[tc.name]; !strings.Contains(r.message, field) {
					t.Errorf("the message %q does not name the field %s", r.message, field)
				}
				if strings.Contains(r.message, "many") {
					t.Errorf("the message %q holds content of the call", r.message)
				}
				if last := n.lastRecord(); last.Status != int(tc.code) || last.Code != tc.unary {
					t.Errorf("the access record has the status %d and the code %s", last.Status, last.Code)
				}
				r = n.plain(2).client(p).json().call(within(t), cartChat, connect.StreamTypeBidi, nil, `{"name":"pen"}`, tc.text)
				if r.code != tc.code || !strings.HasPrefix(r.message, titled(tc.stream)) {
					t.Errorf("the stream ended with %v, want %v %s", r, tc.code, titled(tc.stream))
				}
				if len(r.msgs) > 1 || len(r.msgs) == 1 && r.msgs[0] != `{"name":"pen"}` {
					t.Errorf("the messages before the end are %q", r.msgs)
				}
				if last := n.lastRecord(); last.Status != int(tc.code) || last.Code != tc.stream {
					t.Errorf("the access record of the stream has the status %d and the code %s", last.Status, last.Code)
				}
			})
		}
	}
}

// TestPoliciesOfJSONCalls: the Policies of a call see the same text of a message
// whether its client speaks JSON or not, on a unary call, and the message itself on
// a stream.
func TestPoliciesOfJSONCalls(t *testing.T) {
	var saw notes
	s := serve(t, mockgrpc.Echo)
	b := cart(t, "", s.Addr())
	b.docs[1] = routeDoc("cart", "Put", "shop", attached("body"))
	b = b.with(routeDoc("watch", "Watch", "shop", attached("chunk")))
	b = b.hooked("body", "", func(ctx context.Context, _ phase.Phase, x filter.Exchange) filter.Result {
		text, err := x.Message().Body(ctx)
		if err != nil {
			return filter.Undecided("", err)
		}
		saw.add(string(text))
		return filter.Next()
	}, phase.OnRequestBody).hooked("chunk", "", func(_ context.Context, _ phase.Phase, x filter.Exchange) filter.Result {
		saw.add(string(x.Chunk().Data()))
		return filter.Next()
	}, phase.OnChunk)
	n := newNode(t, b)
	for _, p := range every() {
		for _, c := range []struct {
			name, msg string
			client    client
		}{
			{"proto", item("pen", 2), n.plain(2).client(p)},
			{"json", ` {"name": "pen", "count": 2}`, n.plain(2).client(p).json()},
		} {
			t.Run(string(p)+" "+c.name, func(t *testing.T) {
				if r := c.client.call(within(t), cartPut, unaryKind, nil, c.msg); r.err != nil {
					t.Errorf("the call ended with %v", r)
				}
				if g, want := saw.take(), []string{`{"name":"pen","count":"2"}`}; !slices.Equal(g, want) {
					t.Errorf("the Policy of the unary call saw %q, want %q", g, want)
				}
				if r := c.client.call(within(t), cartWatch, connect.StreamTypeServer, nil, c.msg); r.err != nil {
					t.Errorf("the stream ended with %v", r)
				}
				if g, want := saw.take(), []string{item("pen", 2), item("pen", 2)}; !slices.Equal(g, want) {
					t.Errorf("the Policy of the stream saw %q, want %q", g, want)
				}
			})
		}
	}
}
