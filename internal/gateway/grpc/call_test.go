// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package grpc_test

import (
	"bufio"
	"encoding/base64"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"slices"
	"strconv"
	"testing"
	"time"

	"connectrpc.com/connect"

	"github.com/ravindu-rev/ruralz/internal/testkit/mockgrpc"
)

// needsHTTP2 is what a client of native gRPC learns over HTTP/3 and over HTTP/1.0.
const needsHTTP2 = "RZ-RT-001: No matching Route: gRPC needs HTTP/2"

// TestCalls: a call reaches the Upstream and its answer the client, in every client
// protocol, for every type of method, over every version of HTTP that the protocol
// has, whether the Node knows the methods by descriptors or not
// (docs/architecture/07-multi-protocol.md "Method types, retries and balancing").
// Metadata passes both ways, and native gRPC over HTTP/3 is refused.
func TestCalls(t *testing.T) {
	s := serve(t, func(c *mockgrpc.Call) error {
		c.SetTrailer(map[string][]string{"spent": {"3"}, "sum-bin": {"\x01\x02\xff"}})
		return mockgrpc.Echo(c)
	})
	pen, ink := item("pen", 2), item("ink", 1)
	for _, b := range []struct {
		name   string
		bundle bundle
	}{
		{"with descriptors", cart(t, "", s.Addr())},
		{"without descriptors", opaque("", s.Addr())},
	} {
		t.Run(b.name, func(t *testing.T) {
			n := newNode(t, b.bundle)
			for _, w := range n.wires() {
				for _, p := range every() {
					for _, m := range []struct {
						name, path string
						kind       connect.StreamType
						msgs       []string
					}{
						{"unary", cartPut, connect.StreamTypeUnary, []string{pen}},
						{"unary without fields", cartPut, connect.StreamTypeUnary, []string{""}},
						{"server stream", cartWatch, connect.StreamTypeServer, []string{pen}},
						{"client stream", cartUpload, connect.StreamTypeClient, []string{pen}},
						{"bidirectional", cartChat, connect.StreamTypeBidi, []string{pen, ink, ""}},
					} {
						if m.kind == connect.StreamTypeBidi && w.major == 1 {
							// Over HTTP/1.x a call has one message.
							m.kind, m.msgs = connect.StreamTypeServer, m.msgs[:1]
						}
						t.Run(w.name+" "+string(p)+" "+m.name, func(t *testing.T) {
							before := s.Calls()
							r := w.client(p).call(within(t), m.path, m.kind, http.Header{"Shop": {"north", "south"}, "Key-Bin": {"AQL/"}}, m.msgs...)
							if p == nativeGRPC && w.major == 3 {
								if r.code != connect.CodeUnimplemented || r.message != needsHTTP2 || s.Calls() != before {
									t.Errorf("the call ended with %v after %d calls of the Upstream, want UNIMPLEMENTED and none", r, s.Calls()-before)
								}
								return
							}
							if r.err != nil || !slices.Equal(r.msgs, m.msgs) {
								t.Fatalf("the call ended with %v, want %q and OK", r, m.msgs)
							}
							if !slices.Equal(r.header["Shop"], []string{"north", "south"}) || !slices.Equal(r.header["Key-Bin"], []string{"AQL/"}) {
								t.Errorf("the response headers are %v, want the metadata of the call", r.header)
							}
							if !slices.Equal(r.trailer["Spent"], []string{"3"}) || !slices.Equal(r.trailer["Sum-Bin"], []string{"AQL/"}) {
								t.Errorf("the trailers are %v, want those of the Upstream", r.trailer)
							}
						})
					}
				}
			}
		})
	}
}

// TestHTTP10: a response over HTTP/1.0 has no trailers, in which native gRPC says how a
// call ended, so its calls are refused there, and the client finds that in the header
// section. The protocols that end a call in the body are served.
func TestHTTP10(t *testing.T) {
	s := serve(t, mockgrpc.Echo)
	n := newNode(t, cart(t, "", s.Addr()))
	pen := item("pen", 2)
	for _, p := range every() {
		for _, m := range []struct {
			name, path string
			unary      bool
		}{{"unary", cartPut, true}, {"stream", cartWatch, false}, {"no Route", "/shop.v1.Nowhere/Put", true}} {
			t.Run(m.name+" in "+string(p), func(t *testing.T) {
				before := s.Calls()
				short := p == connectRPC && m.unary
				media, body := p.media("proto", short), pen
				if !short {
					body = written(media, enveloped(0, body))
				}
				conn, err := (&net.Dialer{}).DialContext(within(t), "tcp", "127.0.0.1:"+strconv.Itoa(n.ports[0]))
				if err != nil {
					t.Fatal(err)
				}
				defer func() { _ = conn.Close() }()
				if err := conn.SetDeadline(time.Now().Add(patience)); err != nil {
					t.Fatal(err)
				}
				if _, err := fmt.Fprintf(conn, "POST %s HTTP/1.0\r\nHost: shop\r\nContent-Type: %s\r\nContent-Length: %d\r\n\r\n%s", m.path, media, len(body), body); err != nil {
					t.Fatal(err)
				}
				res, err := http.ReadResponse(bufio.NewReader(conn), nil)
				if err != nil {
					t.Fatal(err)
				}
				defer func() { _ = res.Body.Close() }()
				b, err := io.ReadAll(res.Body)
				if err != nil {
					t.Fatal(err)
				}
				code, message, msgs := (&answer{status: res.StatusCode, header: res.Header, body: string(b)}).ended(t, p, short)
				switch {
				case m.name == "no Route":
					if code != connect.CodeUnimplemented || message != titled("RZ-RT-001") {
						t.Errorf("the call ended with %v %q, want UNIMPLEMENTED %q", code, message, titled("RZ-RT-001"))
					}
				case p == nativeGRPC:
					if code != connect.CodeUnimplemented || message != needsHTTP2 || s.Calls() != before {
						t.Errorf("the call ended with %v %q after %d calls of the Upstream, want UNIMPLEMENTED %q and none", code, message, s.Calls()-before, needsHTTP2)
					}
				case code != 0 || !slices.Equal(msgs, []string{pen}):
					t.Errorf("the call ended with %v %q behind %q, want the message and OK", code, message, msgs)
				}
			})
		}
	}
}

// TestStreamsInterleave: the messages of a stream pass while they come, in both
// directions at once, and each side ends its own half. The Upstream still answers
// after the client ended its messages.
func TestStreamsInterleave(t *testing.T) {
	s := serve(t, func(c *mockgrpc.Call) error {
		for {
			m, err := c.Recv()
			if errors.Is(err, io.EOF) {
				break
			}
			if err != nil {
				return err
			}
			if err := c.Send(m); err != nil {
				return err
			}
		}
		for i := range 2 {
			if err := c.Send([]byte(item("late", int64(i+1)))); err != nil {
				return err
			}
		}
		return nil
	})
	n := newNode(t, cart(t, "", s.Addr()))
	for _, w := range []wire{n.plain(2), n.secure(2), n.secure(3)} {
		for _, p := range every() {
			if p == nativeGRPC && w.major == 3 {
				continue
			}
			t.Run(w.name+" "+string(p), func(t *testing.T) {
				st := w.client(p).of(cartChat).CallBidiStream(within(t))
				for i := range 3 {
					want := item("turn", int64(i+1))
					if err := st.Send(&raw{[]byte(want)}); err != nil {
						t.Fatal(err)
					}
					if m, err := st.Receive(); err != nil || string(m.b) != want {
						t.Fatalf("message %d came back as %v, %v", i+1, m, err)
					}
				}
				if err := st.CloseRequest(); err != nil {
					t.Fatal(err)
				}
				for i := range 2 {
					if m, err := st.Receive(); err != nil || string(m.b) != item("late", int64(i+1)) {
						t.Fatalf("message %d after the client's last is %v, %v", i+1, m, err)
					}
				}
				if m, err := st.Receive(); !errors.Is(err, io.EOF) {
					t.Errorf("the stream ends with %v, %v, want io.EOF", m, err)
				}
			})
		}
	}
	rec := n.lastRecord()
	if rec.MessagesIn != 3 || rec.MessagesOut != 5 {
		t.Errorf("the access record has %d messages in and %d out, want 3 and 5", rec.MessagesIn, rec.MessagesOut)
	}
}

// TestStreamEndsBeforeItsClient: a status of the Upstream ends the call, whatever
// the client still wants to send.
func TestStreamEndsBeforeItsClient(t *testing.T) {
	s := serve(t, func(c *mockgrpc.Call) error {
		if _, err := c.Recv(); err != nil {
			return err
		}
		if err := c.Send([]byte(item("only", 1))); err != nil {
			return err
		}
		return mockgrpc.Status(uint32(connect.CodeFailedPrecondition), "closed for today")
	})
	n := newNode(t, cart(t, "", s.Addr()))
	for _, p := range every() {
		t.Run(string(p), func(t *testing.T) {
			st := n.plain(2).client(p).of(cartChat).CallBidiStream(within(t))
			if err := st.Send(&raw{[]byte(item("pen", 2))}); err != nil {
				t.Fatal(err)
			}
			if m, err := st.Receive(); err != nil || string(m.b) != item("only", 1) {
				t.Fatalf("the first message is %v, %v", m, err)
			}
			_, err := st.Receive()
			if connect.CodeOf(err) != connect.CodeFailedPrecondition {
				t.Errorf("the stream ends with %v, want FAILED_PRECONDITION", err)
			}
			_ = st.CloseRequest()
			_ = st.CloseResponse()
		})
	}
}

// TestOneRequestMessage: a call that takes one request message gets UNIMPLEMENTED
// for none and for a second, by the gRPC specification: an enveloped call to a
// method that the descriptors prove unary, over any version of HTTP, and every
// enveloped call over HTTP/1.x, where the request ends before the response begins.
func TestOneRequestMessage(t *testing.T) {
	s := serve(t, mockgrpc.Echo)
	pen := item("pen", 2)
	known, unknown := newNode(t, cart(t, "", s.Addr())), newNode(t, opaque("", s.Addr()))
	for _, tc := range []struct {
		name string
		w    wire
		path string
	}{
		{"unary over HTTP/1.1", known.plain(1), cartPut},
		{"unary over HTTP/2", known.plain(2), cartPut},
		{"server stream over HTTP/1.1", known.plain(1), cartWatch},
		{"without descriptors over HTTP/1.1", unknown.plain(1), cartPut},
	} {
		for _, p := range every() {
			for _, m := range []struct {
				name, body, detail string
			}{
				{"none", "", "the method takes one message, and the call has none"},
				{"two", enveloped(0, pen) + enveloped(0, pen), "the method takes one message"},
			} {
				t.Run(tc.name+" "+string(p)+" "+m.name, func(t *testing.T) {
					before := s.Calls()
					code, message, msgs := tc.w.post(t, tc.path, p.media("proto", false), m.body, nil).ended(t, p, false)
					if want := "RZ-RT-001: No matching Route: " + m.detail; code != connect.CodeUnimplemented || message != want || len(msgs) > 0 {
						t.Errorf("the call ended with %v %q after %q, want UNIMPLEMENTED %q", code, message, msgs, want)
					}
					if s.Calls() != before {
						t.Error("the call reached the Upstream")
					}
				})
			}
		}
	}
}

// TestConnectGet: a unary method that is marked NO_SIDE_EFFECTS takes the message
// of a Connect call in the query of a GET, in either codec, in base64 and
// compressed, and the Upstream gets the message as from a POST.
func TestConnectGet(t *testing.T) {
	var got notes
	s := serve(t, mockgrpc.Unary(func(c *mockgrpc.Call, m []byte) ([]byte, error) {
		got.add(c.Procedure + " " + string(m))
		return m, nil
	}))
	n := newNode(t, cart(t, "", s.Addr()))
	pen := item("pen", 2)
	text := `{"name":"pen","count":"2"}`
	b64 := base64.RawURLEncoding.EncodeToString
	for _, tc := range []struct {
		name  string
		query url.Values
		media string
		reply string
	}{
		{"proto", url.Values{"connect": {"v1"}, "encoding": {"proto"}, "base64": {"1"}, "message": {b64([]byte(pen))}}, "application/proto", pen},
		{"proto with padding", url.Values{"encoding": {"proto"}, "base64": {"1"}, "message": {base64.URLEncoding.EncodeToString([]byte(pen))}}, "application/proto", pen},
		{"proto without base64", url.Values{"encoding": {"proto"}, "message": {pen}}, "application/proto", pen},
		{"JSON", url.Values{"connect": {"v1"}, "encoding": {"json"}, "message": {text}}, "application/json", text},
		{"compressed", url.Values{"encoding": {"proto"}, "base64": {"1"}, "compression": {"gzip"}, "message": {b64([]byte(gzipped(t, pen)))}}, "application/proto", pen},
	} {
		for _, w := range n.wires() {
			t.Run(tc.name+" "+w.name, func(t *testing.T) {
				a := w.send(t, http.MethodGet, cartGet+"?"+tc.query.Encode(), nil, http.Header{})
				if a.status != http.StatusOK || a.body != tc.reply || a.header.Get("Content-Type") != tc.media {
					t.Errorf("the answer is %d %q of the type %q, want 200 %q of the type %q", a.status, a.body, a.header.Get("Content-Type"), tc.reply, tc.media)
				}
				if v := a.header.Values("Vary"); !slices.Equal(v, []string{"Accept-Encoding"}) {
					t.Errorf("Vary is %q, want Accept-Encoding", v)
				}
				if at := got.take(); !slices.Equal(at, []string{cartGet + " " + pen}) {
					t.Errorf("the Upstream got %q", at)
				}
			})
		}
	}
	t.Run("connect-go", func(t *testing.T) {
		c := n.plain(1).client(connectRPC, connect.WithHTTPGet(), connect.WithIdempotency(connect.IdempotencyNoSideEffects))
		if r := c.call(within(t), cartGet, connect.StreamTypeUnary, nil, pen); r.err != nil || !slices.Equal(r.msgs, []string{pen}) {
			t.Errorf("the call ended with %v", r)
		}
	})
}

// TestConnectGetRefused: a GET that names no message, or whose method may have side
// effects or is not known, gets an error of Connect and never reaches the Upstream.
func TestConnectGetRefused(t *testing.T) {
	s := serve(t, mockgrpc.Echo)
	known, unknown := newNode(t, cart(t, "", s.Addr())), newNode(t, opaque("", s.Addr()))
	const sideEffects = "RZ-RT-001: No matching Route: the method is not known to be free of side effects, so it takes no GET"
	malformed := func(detail string) string {
		return "RZ-RT-017: Request rejected: " + detail
	}
	for _, tc := range []struct {
		name    string
		n       *node
		path    string
		query   string
		status  int
		code    connect.Code
		message string
	}{
		{"side effects", known, cartPut, "connect=v1&encoding=proto&message=", http.StatusNotImplemented, connect.CodeUnimplemented, sideEffects},
		{"streaming method", known, cartWatch, "connect=v1&encoding=proto&message=", http.StatusNotImplemented, connect.CodeUnimplemented, sideEffects},
		{"without descriptors", unknown, cartGet, "connect=v1&encoding=proto&message=", http.StatusNotImplemented, connect.CodeUnimplemented, sideEffects},
		{"no message", known, cartGet, "connect=v1&encoding=proto", http.StatusBadRequest, connect.CodeInvalidArgument, malformed("the query has no parameter message")},
		{"no codec", known, cartGet, "connect=v1&message=", http.StatusBadRequest, connect.CodeInvalidArgument, malformed("the query has no parameter encoding")},
		{"another version", known, cartGet, "connect=v2&encoding=proto&message=", http.StatusBadRequest, connect.CodeInvalidArgument, malformed("the version of the Connect protocol is unknown")},
		{"no base64", known, cartGet, "connect=v1&encoding=proto&base64=1&message=!", http.StatusBadRequest, connect.CodeInvalidArgument, malformed("the message in the query is no base64")},
		{"no gzip", known, cartGet, "connect=v1&encoding=proto&compression=gzip&message=pen", http.StatusBadRequest, connect.CodeInvalidArgument, malformed("the message is no gzip, as the call says it is")},
		{"another compression", known, cartGet, "connect=v1&encoding=proto&compression=br&message=", http.StatusNotImplemented, connect.CodeUnimplemented, "RZ-RT-001: No matching Route: the compression of the call is not supported, only gzip is"},
		{"another codec", known, cartGet, "connect=v1&encoding=thrift&message=", http.StatusNotImplemented, connect.CodeUnimplemented, "RZ-RT-001: No matching Route: the codec of the call is not supported, only proto and json are"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			before := s.Calls()
			a := tc.n.plain(1).send(t, http.MethodGet, tc.path+"?"+tc.query, nil, http.Header{})
			code, message, _ := a.ended(t, connectRPC, true)
			if a.status != tc.status || code != tc.code || message != tc.message {
				t.Errorf("the answer is %d %v %q, want %d %v %q", a.status, code, message, tc.status, tc.code, tc.message)
			}
			if a.header.Get("Content-Type") != "application/json" {
				t.Errorf("the error has the type %q", a.header.Get("Content-Type"))
			}
			if s.Calls() != before {
				t.Error("the call reached the Upstream")
			}
		})
	}
}

// TestNoCall: a request to a Route for calls that is none in any of the protocols
// matches no procedure, and gets the problem document of HTTP.
func TestNoCall(t *testing.T) {
	s := serve(t, mockgrpc.Echo)
	n := newNode(t, cart(t, "", s.Addr()))
	for _, tc := range []struct {
		name, method, path string
		fields             http.Header
	}{
		{"a GET without parameters", http.MethodGet, cartGet, http.Header{}},
		{"a PUT", http.MethodPut, cartPut, http.Header{"Content-Type": {"application/grpc"}}},
		{"another content type", http.MethodPost, cartPut, http.Header{"Content-Type": {"text/plain"}}},
		{"no content type", http.MethodPost, cartPut, http.Header{}},
		{"an OPTIONS that is no preflight", http.MethodOptions, cartPut, http.Header{}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			a := n.plain(1).send(t, tc.method, tc.path, nil, tc.fields)
			if a.status != http.StatusNotFound || a.header.Get("Content-Type") != "application/problem+json" {
				t.Errorf("the answer is %d of the type %q, want the problem document of 404: %s", a.status, a.header.Get("Content-Type"), a.body)
			}
			if s.Calls() != 0 {
				t.Error("the request reached the Upstream")
			}
		})
	}
}

// TestUnmatchedCalls: a call that no Route matches gets UNIMPLEMENTED in the
// protocol of its client.
func TestUnmatchedCalls(t *testing.T) {
	s := serve(t, mockgrpc.Echo)
	n := newNode(t, cart(t, "", s.Addr()))
	for _, w := range n.wires() {
		for _, p := range every() {
			for _, unary := range []bool{true, false} {
				t.Run(w.name+" "+string(p)+" unary "+strconv.FormatBool(unary), func(t *testing.T) {
					a := w.post(t, "/shop.v1.Nothing/Get", p.media("proto", unary), enveloped(0, ""), nil)
					code, message, msgs := a.ended(t, p, unary)
					if code != connect.CodeUnimplemented || message != "RZ-RT-001: No matching Route" || len(msgs) > 0 {
						t.Errorf("the call ended with %v %q", code, message)
					}
					if p == connectRPC && unary && a.status != http.StatusNotImplemented {
						t.Errorf("the HTTP status is %d, want 501", a.status)
					}
				})
			}
		}
	}
	if s.Calls() != 0 {
		t.Error("a call reached the Upstream")
	}
}
