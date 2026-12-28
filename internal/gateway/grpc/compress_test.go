// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package grpc_test

import (
	"compress/gzip"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"slices"
	"strings"
	"sync"
	"testing"

	"connectrpc.com/connect"

	"github.com/ravindu-rev/ruralz/internal/testkit/mockgrpc"
)

// inflatedOf returns what the gzip data holds.
func inflatedOf(tb testing.TB, data string) string {
	tb.Helper()
	z, err := gzip.NewReader(strings.NewReader(data))
	if err != nil {
		tb.Fatal(err)
	}
	b, err := io.ReadAll(z)
	if err != nil {
		tb.Fatal(err)
	}
	return string(b)
}

// codingFields returns the names of the fields in which a client of s says how it
// compresses its messages and what it takes compressed.
func codingFields(s speaks, unary bool) (sent, accepted string) {
	switch {
	case s != connectRPC:
		return "Grpc-Encoding", "Grpc-Accept-Encoding"
	case unary:
		return "Content-Encoding", "Accept-Encoding"
	default:
		return "Connect-Content-Encoding", "Connect-Accept-Encoding"
	}
}

// TestCompression: a client compresses its messages with gzip if it likes, and the
// Upstream and the Policies get them as they were. The Node compresses a message of
// the answer for a client that takes it so, when it has 1 KiB at least, and tells
// what it takes itself (docs/architecture/07-multi-protocol.md "Compression").
func TestCompression(t *testing.T) {
	var got notes
	s := serve(t, func(c *mockgrpc.Call) error {
		if v := c.Metadata["grpc-encoding"]; len(v) > 0 {
			got.add("compressed with " + v[0])
		}
		for {
			m, err := c.Recv()
			if errors.Is(err, io.EOF) {
				return nil
			}
			if err != nil {
				return err
			}
			got.add(string(m))
			if err := c.Send(m); err != nil {
				return err
			}
		}
	})
	n := newNode(t, cart(t, "", s.Addr()))
	small, large := item("pen", 2), item(strings.Repeat("p", 2<<10), 2)
	for _, w := range []wire{n.plain(1), n.plain(2)} {
		for _, p := range every() {
			for _, m := range []struct {
				name, path string
				unary      bool
			}{{"unary", cartPut, true}, {"stream", cartWatch, false}} {
				short := p == connectRPC && m.unary
				sent, accepted := codingFields(p, short)
				for _, tc := range []struct {
					name           string
					sends, accepts string
					msg            string
					zipped         bool
				}{
					{"nothing said", "", "", large, false},
					{"identity", "identity", "identity", large, false},
					{"sent", "gzip", "", large, true},
					{"accepted", "", "br, gzip", large, true},
					{"another accepted", "", "br", large, false},
					{"both", "gzip", "gzip", large, true},
					{"a small message", "gzip", "gzip", small, false},
				} {
					t.Run(fmt.Sprintf("%s in %s over %s, %s", m.name, p, w.name, tc.name), func(t *testing.T) {
						fields := http.Header{}
						if tc.sends != "" {
							fields.Set(sent, tc.sends)
						}
						if tc.accepts != "" {
							fields.Set(accepted, tc.accepts)
						}
						body, flags := tc.msg, byte(0)
						if tc.sends == "gzip" {
							body, flags = gzipped(t, tc.msg), 1
						}
						if !short {
							body = enveloped(flags, body)
						}
						a := w.post(t, m.path, p.media("proto", short), body, fields)
						if g := got.take(); !slices.Equal(g, []string{tc.msg}) {
							t.Errorf("the Upstream got %d messages, want the one of the client as it was", len(g))
						}
						var data string
						var zipped bool
						if short {
							data, zipped = a.body, a.header.Get(sent) == "gzip"
							if a.status != http.StatusOK {
								t.Fatalf("the call ended with %+v", a)
							}
						} else {
							if code, message, msgs := a.ended(t, p, false); code != 0 || len(msgs) != 1 {
								t.Fatalf("the call ended with %v %q after %d messages", code, message, len(msgs))
							}
							e := a.envelopes(t)[0]
							data, zipped = e.data, e.flags&1 != 0
							if zipped && a.header.Get(sent) != "gzip" {
								t.Errorf("the answer has a compressed message and says %q", a.header.Get(sent))
							}
						}
						if zipped {
							data = inflatedOf(t, data)
						}
						if data != tc.msg || zipped != tc.zipped {
							t.Errorf("the answer has %d bytes, compressed %t, want the message, compressed %t", len(data), zipped, tc.zipped)
						}
						if v := a.header.Get(accepted); v != "gzip" {
							t.Errorf("%s = %q, want gzip", accepted, v)
						}
					})
				}
			}
		}
	}
}

// TestCompressedGet: the message of a Connect GET may be compressed as well, and its
// answer varies with what the client takes, which a cache on its way learns.
func TestCompressedGet(t *testing.T) {
	s := serve(t, mockgrpc.Echo)
	n := newNode(t, cart(t, "", s.Addr()))
	pen := item(strings.Repeat("p", 2<<10), 2)
	target := getPath(cartGet, "proto", gzipped(t, pen)) + "&" + url.Values{"compression": {"gzip"}}.Encode()
	for _, tc := range []struct{ accepts, coding string }{{"gzip", "gzip"}, {"br", ""}} {
		a := n.plain(2).send(t, http.MethodGet, target, nil, http.Header{"Accept-Encoding": {tc.accepts}})
		body := a.body
		if a.header.Get("Content-Encoding") == "gzip" {
			body = inflatedOf(t, body)
		}
		// The compression of a message in the query says that the client can take one.
		if a.status != http.StatusOK || body != pen || !slices.Contains(a.header["Vary"], "Accept-Encoding") {
			t.Errorf("the answer to a client that takes %s is %d with %d bytes and Vary %q", tc.accepts, a.status, len(body), a.header["Vary"])
		}
	}
	a := n.plain(2).send(t, http.MethodGet, getPath(cartGet, "proto", pen), nil, http.Header{"Accept-Encoding": {"identity"}})
	if a.status != http.StatusOK || a.body != pen || a.header.Get("Content-Encoding") != "" {
		t.Errorf("the answer to a client that takes nothing compressed is %+v", a)
	}
}

// TestUnknownCompression: a call that is compressed with anything but gzip gets
// UNIMPLEMENTED, with the compression that the Node takes, and no Upstream sees it
// (https://github.com/grpc/grpc/blob/master/doc/compression.md).
func TestUnknownCompression(t *testing.T) {
	s := serve(t, mockgrpc.Echo)
	n := newNode(t, cart(t, "", s.Addr()))
	const want = "RZ-RT-001: No matching Route: the compression of the call is not supported, only gzip is"
	for _, p := range every() {
		for _, m := range []struct {
			name, path string
			unary      bool
		}{{"unary", cartPut, true}, {"stream", cartWatch, false}} {
			t.Run(m.name+" in "+string(p), func(t *testing.T) {
				short := p == connectRPC && m.unary
				sent, accepted := codingFields(p, short)
				body := item("pen", 2)
				if !short {
					body = enveloped(1, body)
				}
				a := n.plain(2).post(t, m.path, p.media("proto", short), body, http.Header{sent: {"br"}})
				if code, message, _ := a.ended(t, p, short); code != connect.CodeUnimplemented || message != want {
					t.Errorf("the call ended with %v %q, want UNIMPLEMENTED %q", code, message, want)
				}
				if v := a.header.Get(accepted); v != "gzip" {
					t.Errorf("%s = %q, want gzip", accepted, v)
				}
			})
		}
	}
	if s.Calls() > 0 {
		t.Errorf("the Upstream got %d calls", s.Calls())
	}
}

// TestMalformedCalls: a call that breaks its protocol gets INVALID_ARGUMENT with
// RZ-RT-017 and what is wrong with it. Where the header section says so already, no
// byte of the call goes to an Upstream.
func TestMalformedCalls(t *testing.T) {
	// reached holds the names of the calls that the Upstream got. It may hear of a
	// stream only once the client has the answer.
	var reached sync.Map
	s := serve(t, func(c *mockgrpc.Call) error {
		for _, name := range c.Metadata["name"] {
			reached.Store(name, true)
		}
		// A stream whose client breaks the protocol ends for the Upstream with that.
		for {
			if _, err := c.Recv(); err != nil {
				return err
			}
		}
	})
	n := newNode(t, cart(t, "", s.Addr()))
	pen := item("pen", 2)
	const prefix = "RZ-RT-017: Request rejected: "
	for _, tc := range []struct {
		name string
		// body is that of an enveloped call, and connect that of a unary call of
		// Connect, for which the fault may not exist.
		body, connect string
		fields        func(p speaks, unary bool) http.Header
		detail        string
	}{
		{
			name: "unknown flags", body: enveloped(4, pen), connect: "-",
			detail: "a message has flags that the protocol does not define",
		},
		{
			name: "a message compressed without a word", body: enveloped(1, gzipped(t, pen)), connect: "-",
			detail: "a message is compressed, and the call does not say how",
		},
		{name: "the end inside a prefix", body: enveloped(0, pen)[:3], connect: "-", detail: "the request ends inside a message"},
		{name: "the end inside a message", body: enveloped(0, pen)[:7], connect: "-", detail: "the request ends inside a message"},
		{
			name: "no gzip", body: enveloped(1, "no gzip at all"), connect: "no gzip at all",
			fields: func(p speaks, unary bool) http.Header {
				sent, _ := codingFields(p, unary)
				return http.Header{sent: {"gzip"}}
			},
			detail: "message is no gzip, as the call says it is",
		},
		{
			name: "gzip that is cut off", body: enveloped(1, gzipped(t, pen)[:20]), connect: gzipped(t, pen)[:20],
			fields: func(p speaks, unary bool) http.Header {
				sent, _ := codingFields(p, unary)
				return http.Header{sent: {"gzip"}}
			},
			detail: "message is no gzip, as the call says it is",
		},
		{
			name: "a malformed timeout", body: enveloped(0, pen), connect: pen,
			fields: func(p speaks, _ bool) http.Header {
				if p == connectRPC {
					return http.Header{"Connect-Timeout-Ms": {"soon"}}
				}
				return http.Header{"Grpc-Timeout": {"5"}}
			},
			detail: "the timeout of the call is malformed",
		},
		{
			name: "two timeouts", body: enveloped(0, pen), connect: pen,
			fields: func(p speaks, _ bool) http.Header {
				if p == connectRPC {
					return http.Header{"Connect-Timeout-Ms": {"5", "6"}}
				}
				return http.Header{"Grpc-Timeout": {"5S", "6S"}}
			},
			detail: "the timeout of the call is malformed",
		},
	} {
		for _, p := range every() {
			for _, m := range []struct {
				name, path string
				unary      bool
			}{{"unary", cartPut, true}, {"stream", cartWatch, false}} {
				short := p == connectRPC && m.unary
				if short && tc.connect == "-" {
					continue
				}
				t.Run(fmt.Sprintf("%s, %s in %s", tc.name, m.name, p), func(t *testing.T) {
					body, fields := tc.body, http.Header{}
					if short {
						body = tc.connect
					}
					if tc.fields != nil {
						fields = tc.fields(p, short)
					}
					fields.Set("Name", t.Name())
					code, message, msgs := n.plain(2).post(t, m.path, p.media("proto", short), body, fields).ended(t, p, short)
					if code != connect.CodeInvalidArgument || !strings.HasPrefix(message, prefix) || !strings.HasSuffix(message, tc.detail) || len(msgs) > 0 {
						t.Errorf("the call ended with %v %q after %q, want INVALID_ARGUMENT %q", code, message, msgs, tc.detail)
					}
					if _, ok := reached.Load(t.Name()); ok && (m.unary || strings.Contains(tc.name, "timeout")) {
						t.Error("the call reached the Upstream")
					}
					if rec := n.lastRecord(); rec.Status != int(connect.CodeInvalidArgument) || rec.Code != "RZ-RT-017" {
						t.Errorf("the access record has the status %d and the code %q", rec.Status, rec.Code)
					}
				})
			}
		}
	}

	t.Run("a version of Connect that nobody knows", func(t *testing.T) {
		for _, unary := range []bool{true, false} {
			body := pen
			if !unary {
				body = enveloped(0, pen)
			}
			a := n.plain(2).post(t, cartPut, connectRPC.media("proto", unary), body, http.Header{"Connect-Protocol-Version": {"2"}})
			if code, message, _ := a.ended(t, connectRPC, unary); code != connect.CodeInvalidArgument || message != prefix+"the version of the Connect protocol is unknown" {
				t.Errorf("the call ended with %v %q", code, message)
			}
		}
	})
	t.Run("a GET", func(t *testing.T) {
		whole := getPath(cartGet, "proto", pen)
		for _, tc := range []struct{ name, target, detail string }{
			{"without a message", strings.Replace(whole, "message=", "massage=", 1), "the query has no parameter message"},
			{"without a codec", strings.Replace(whole, "encoding=", "encodings=", 1), "the query has no parameter encoding"},
			{"with no base64", strings.Replace(whole, "message=", "message=*", 1), "the message in the query is no base64"},
			{"in another version", strings.Replace(whole, "connect=v1", "connect=v2", 1), "the version of the Connect protocol is unknown"},
		} {
			a := n.plain(2).send(t, http.MethodGet, tc.target, nil, http.Header{})
			if code, message, _ := a.ended(t, connectRPC, true); a.status != http.StatusBadRequest || code != connect.CodeInvalidArgument || message != prefix+tc.detail {
				t.Errorf("a GET %s ended with %d %v %q, want 400 INVALID_ARGUMENT %q", tc.name, a.status, code, message, prefix+tc.detail)
			}
		}
	})
}

// TestAuthBeforeDecompression: the auth Policies of a Route reject a call before a
// byte of its message is read, however it is compressed.
func TestAuthBeforeDecompression(t *testing.T) {
	s := serve(t, mockgrpc.Echo)
	n := newNode(t, cart(t, attached("key"), s.Addr()).with(policyDoc("key", "auth.api-key", "{header: x-api-key}", "")))
	for _, p := range every() {
		for _, m := range []struct {
			name, path string
			unary      bool
		}{{"unary", cartPut, true}, {"stream", cartWatch, false}} {
			t.Run(m.name+" in "+string(p), func(t *testing.T) {
				short := p == connectRPC && m.unary
				sent, _ := codingFields(p, short)
				// The client holds its message back, which no answer may wait for.
				r, w := io.Pipe()
				defer func() { _ = w.Close() }()
				a := n.plain(2).send(t, http.MethodPost, m.path, r, http.Header{"Content-Type": {p.media("proto", short)}, sent: {"gzip"}})
				if code, message, _ := a.ended(t, p, short); code != connect.CodeUnauthenticated || message != titled("RZ-AUTH-001") {
					t.Errorf("the call ended with %v %q, want UNAUTHENTICATED %q", code, message, titled("RZ-AUTH-001"))
				}
			})
		}
	}
	if s.Calls() > 0 {
		t.Errorf("the Upstream got %d calls", s.Calls())
	}
}
