// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package testrun

import (
	"bytes"
	"compress/gzip"
	"crypto/tls"
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"testing"

	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/credentials"
	_ "google.golang.org/grpc/encoding/gzip" // the server compresses with it once a case accepts it
	"google.golang.org/grpc/metadata"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/types/descriptorpb"
	"google.golang.org/protobuf/types/dynamicpb"
)

// call is a gRPC call as the server of a test sees it, once the case has sent
// all of its messages.
type call struct {
	grpc.ServerStream
	*method
	// name is the method's own name, in are the messages, in the JSON form of
	// Protocol Buffers, and header is the metadata of the call.
	name   string
	in     []string
	header metadata.MD
}

// reply sends the message text, in the JSON form of Protocol Buffers.
func (c *call) reply(text string) error {
	v, ok := oneJSON([]byte(text))
	if !ok {
		return fmt.Errorf("%s is not one JSON value", text)
	}
	msg, err := c.fromJSON(c.desc.Output(), v, false)
	if err != nil {
		return err
	}
	return c.SendMsg(msg.Interface())
}

// serveShop is serveSet with the services of shopSet.
func serveShop(t *testing.T, cfg *tls.Config, answer func(*call) error) string {
	t.Helper()
	return serveSet(t, shopSet(), cfg, answer)
}

// serveSet serves the services of descriptors with answer, on a gRPC server of
// its own, over TLS when cfg is set, and returns the server's address.
func serveSet(t *testing.T, descriptors *descriptorpb.FileDescriptorSet, cfg *tls.Config, answer func(*call) error) string {
	t.Helper()
	set, err := parseDescriptors([]byte(marshal(t, descriptors)))
	if err != nil {
		t.Fatal(err)
	}
	opts := []grpc.ServerOption{grpc.UnknownServiceHandler(func(_ any, stream grpc.ServerStream) error {
		path, _ := grpc.MethodFromServerStream(stream)
		m, ok := set.method(path)
		if !ok {
			return status.Error(codes.Unimplemented, "unknown method "+path)
		}
		c := &call{ServerStream: stream, method: m, name: string(m.desc.Name())}
		c.header, _ = metadata.FromIncomingContext(stream.Context())
		for {
			msg := dynamicpb.NewMessage(m.desc.Input())
			err := stream.RecvMsg(msg)
			if errors.Is(err, io.EOF) {
				return answer(c)
			}
			if err != nil {
				return err
			}
			c.in = append(c.in, secrets(nil).text(m.ownForm(msg)))
		}
	})}
	if cfg != nil {
		opts = append(opts, grpc.Creds(credentials.NewTLS(cfg)))
	}
	ln, err := (&net.ListenConfig{}).Listen(t.Context(), "tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	srv := grpc.NewServer(opts...)
	served := make(chan struct{})
	go func() {
		defer close(served)
		_ = srv.Serve(ln)
	}()
	t.Cleanup(func() {
		srv.Stop()
		<-served
	})
	return ln.Addr().String()
}

// answerShop answers the methods of shop.cart.v1.CartService.
func answerShop(c *call) error {
	switch c.name {
	case "GetCart":
		if len(c.in) != 1 || c.in[0] != `{"cartId":"42"}` {
			return status.Error(codes.NotFound, "no such cart: "+strings.Join(c.in, ", "))
		}
		if err := c.SetHeader(metadata.Pairs("x-served-by", "shop")); err != nil {
			return err
		}
		c.SetTrailer(metadata.Pairs("x-cost", "3", "x-cost", "4"))
		return c.reply(`{"id": "42", "items": [{"sku": "a", "quantity": 1}, {"sku": "b", "quantity": 2}], "totalCents": "1050", "state": "OPEN"}`)
	case "ListItems":
		for _, sku := range []string{"a", "b", "c"} {
			if err := c.reply(`{"sku": "` + sku + `"}`); err != nil {
				return err
			}
		}
		return nil
	case "AddItems":
		return c.reply(fmt.Sprintf(`{"id": "new", "totalCents": %d}`, len(c.in)))
	case "Watch":
		for range c.in {
			if err := c.reply(`{"state": "PAID"}`); err != nil {
				return err
			}
		}
		return status.Error(codes.ResourceExhausted, "enough")
	default:
		return c.reply(c.in[0])
	}
}

// shopCase returns a case file with a grpc case of a method of
// shop.cart.v1.CartService, described by shop.binpb beside it.
func shopCase(name, messages, expect string) string {
	return caseFileOf("{name: c, protocol: grpc, request: {path: /shop.cart.v1.CartService/" + name +
		", descriptors: {file: shop.binpb}, messages: " + messages + "}, expect: " + expect + "}")
}

// shopDir returns a directory with shop.binpb, the descriptor set of shopSet.
func shopDir(t *testing.T) string {
	t.Helper()
	dir := t.TempDir()
	write(t, dir, "shop.binpb", marshal(t, shopSet()))
	return dir
}

// TestCalls checks a case against a gRPC server: calls of every kind, and the
// comparison of the status, the headers, the messages and the trailers.
func TestCalls(t *testing.T) {
	addr := serveShop(t, nil, answerShop)
	dir := shopDir(t)
	for _, tc := range []struct {
		name, content string
		want          []string
	}{
		{"unary", shopCase("GetCart", `[{cartId: "42"}]`,
			`{status: 200, headers: {x-served-by: shop}, grpcStatus: 0, messages: [{id: "42", totalCents: 1050, items: [{sku: a}, {quantity: 2}]}], trailers: {x-cost: "3, 4"}}`), nil},
		{"server streaming", shopCase("ListItems", "[{}]", "{messages: [{sku: a}, {}, {sku: c}]}"), nil},
		{"client streaming", shopCase("AddItems", "[{sku: a}, {sku: b}, {sku: c}]", "{messages: [{id: new, totalCents: 3}]}"), nil},
		{"streaming both ways", shopCase("Watch", "[{}, {}]", "{grpcStatus: 8, messages: [{state: 2}, {state: PAID}]}"), nil},
		{"no message of a client stream", shopCase("AddItems", "[]", "{messages: [{totalCents: 0}]}"), nil},
		{"a message of a well-known type", shopCase("Name", "[a]", "{messages: [a]}"), nil},
		{"no message expected", shopCase("GetCart", `[{cartId: "43"}]`, "{grpcStatus: 5, messages: []}"), nil},
		{"status alone", shopCase("GetCart", `[{cartId: "43"}]`, "{grpcStatus: 5}"), nil},

		{
			"status 0 unless expect says otherwise", caseFileOf("{name: c, protocol: grpc, request: {path: /shop.cart.v1.CartService/GetCart}}"),
			[]string{`grpc-status 5 with message "no such cart: ", want 0`},
		},
		{"another status", shopCase("GetCart", `[{cartId: "42"}]`, "{grpcStatus: 5}"), []string{"grpc-status 0, want 5"}},
		{"status, messages and trailers together", shopCase("GetCart", `[{cartId: "43"}]`, `{headers: {x-served-by: shop}, messages: [{}], trailers: {x-cost: "3"}}`), []string{
			`header x-served-by missing, want "shop"`, `grpc-status 5 with message "no such cart: {\"cartId\":\"43\"}", want 0`, "no message came back, want 1", `trailer x-cost missing, want "3"`,
		}},
		{"other values", shopCase("GetCart", `[{cartId: "42"}]`, `{headers: {x-served-by: cart}, messages: [{id: "43", items: [{sku: a}, {sku: c}], state: PAID}], trailers: {x-cost: "3"}}`), []string{
			`header x-served-by is "shop", want "cart"`, `messages[0].id is "42", want "43"`, `messages[0].items[1].sku is "b", want "c"`, `messages[0].state is "OPEN", want "PAID"`, `trailer x-cost is "3, 4", want "3"`,
		}},
		{"too many messages", shopCase("ListItems", "[{}]", "{messages: [{}, {}]}"), []string{"3 messages came back, want 2"}},
		{"too few messages", shopCase("AddItems", "[{}]", "{messages: [{}, {}]}"), []string{"1 message came back, want 2"}},
		{"a later message", shopCase("ListItems", "[{}]", "{messages: [{sku: a}, {sku: b}, {sku: d}]}"), []string{`messages[2].sku is "c", want "d"`}},
		{"a method that nothing serves", caseFileOf("{name: c, protocol: grpc, request: {path: /shop.cart.v1.CartService/DropCart}, expect: {grpcStatus: 12}}"), nil},
	} {
		t.Run(tc.name, func(t *testing.T) {
			check(t, failures(t, targetAt(t, "http://"+addr, still()), dir, tc.content), tc.want...)
		})
	}
}

// TestCallMetadata checks that the headers of a grpc case are the metadata of
// its call, a value from a file included, and what the case sends by itself.
func TestCallMetadata(t *testing.T) {
	var got metadata.MD
	addr := serveShop(t, nil, func(c *call) error {
		got = c.header
		return nil
	})
	dir := shopDir(t)
	write(t, dir, "token", "Bearer s3cr3t\n")
	check(t, failures(t, targetAt(t, "http://"+addr, still()), dir, caseFileOf(
		"{name: c, protocol: grpc, request: {path: /shop.cart.v1.CartService/GetCart, headers: {X-Tenant: a, authorization: {file: token}, host: cart.shop.example}}}")))
	for name, want := range map[string]string{
		"x-tenant": "a", "authorization": "Bearer s3cr3t", ":authority": "cart.shop.example", "content-type": "application/grpc",
	} {
		if v := got.Get(name); !slices.Equal(v, []string{want}) {
			t.Errorf("%s = %q, want %q", name, v, want)
		}
	}
}

// TestBinaryMetadata checks that a header and a trailer whose name ends in
// -bin hold base64 in a case, as gRPC sends them: the server sees and sets
// their bytes.
func TestBinaryMetadata(t *testing.T) {
	addr := serveShop(t, nil, func(c *call) error {
		c.SetTrailer(metadata.Pairs("x-trace-bin", strings.Join(c.header.Get("x-trace-bin"), ",")+"\xff"))
		return nil
	})
	content := caseFileOf("{name: c, protocol: grpc, request: {path: /shop.cart.v1.CartService/GetCart, headers: {x-trace-bin: AAEC}}, expect: {trailers: {x-trace-bin: %s}}}")
	tg := targetAt(t, "http://"+addr, still())
	check(t, failures(t, tg, t.TempDir(), fmt.Sprintf(content, "AAEC/w")))
	check(t, failures(t, tg, t.TempDir(), fmt.Sprintf(content, "AAEC")), `trailer x-trace-bin is "AAEC/w", want "AAEC"`)
}

// TestCallRequest checks the request of a call: a POST over HTTP/2 whose body
// is the framed messages, without a length, and which headers a case may
// change.
func TestCallRequest(t *testing.T) {
	var got *http.Request
	var body []byte
	srv := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		got = r
		body, _ = io.ReadAll(r.Body)
		w.Header().Set("Content-Type", typeGRPC)
		w.Header().Set("Grpc-Status", "0")
	}))
	base := startHTTP2(t, srv)
	dir := shopDir(t)
	check(t, failures(t, targetAt(t, base+"/base/", still()), dir, shopCase("GetCart", `[{cartId: "42"}, {}]`, "{grpcStatus: 0}")))
	if want := "\x00\x00\x00\x00\x04\x0a\x0242\x00\x00\x00\x00\x00"; string(body) != want {
		t.Errorf("body %q, want %q", body, want)
	}
	if got.Method != http.MethodPost || got.URL.Path != "/base/shop.cart.v1.CartService/GetCart" || got.ProtoMajor != 2 || got.ContentLength != -1 ||
		got.Header.Get("Content-Type") != "application/grpc" || got.Header.Get("Te") != "trailers" || got.Header.Get("Accept-Encoding") != "" {
		t.Errorf("request %s %s over %s with length %d and %v", got.Method, got.URL.Path, got.Proto, got.ContentLength, got.Header)
	}
	check(t, failures(t, targetAt(t, base, still()), dir, caseFileOf(
		"{name: c, protocol: grpc, request: {path: /a.B/C, headers: {Content-Type: application/grpc+proto, grpc-timeout: 1S}}}")))
	if len(body) != 0 || got.Header.Get("Content-Type") != "application/grpc+proto" || got.Header.Get("Grpc-Timeout") != "1S" {
		t.Errorf("request with %v and body %q", got.Header, body)
	}
}

// startHTTP2 starts srv, which then speaks HTTP/2 without TLS and HTTP/1.1,
// and returns its URL.
func startHTTP2(t *testing.T, srv *httptest.Server) string {
	t.Helper()
	srv.Config.Protocols = new(http.Protocols)
	srv.Config.Protocols.SetHTTP1(true)
	srv.Config.Protocols.SetUnencryptedHTTP2(true)
	srv.Start()
	t.Cleanup(srv.Close)
	return srv.URL
}

// framed returns b as a message of a call, with flag before it.
func framed(flag byte, b string) string {
	return string(binary.BigEndian.AppendUint32([]byte{flag}, uint32(len(b)))) + b //nolint:gosec // G115: a message of a test
}

// gzipped returns b compressed.
func gzipped(t *testing.T, b string) string {
	t.Helper()
	var buf bytes.Buffer
	w := gzip.NewWriter(&buf)
	if _, err := io.WriteString(w, b); err != nil {
		t.Fatal(err)
	}
	if err := w.Close(); err != nil {
		t.Fatal(err)
	}
	return buf.String()
}

// TestCallAnswers checks what a case says of an answer that no gRPC server
// gives, that ends early, or whose status and trailers come in another place.
func TestCallAnswers(t *testing.T) {
	cart := marshalJSON(t, "/shop.cart.v1.CartService/GetCart", `{"id": "42"}`)
	long := marshalJSON(t, "/shop.cart.v1.CartService/GetCart", `{"id": "`+strings.Repeat("x", 100)+`"}`)
	const bound = 32
	type answer struct {
		status int
		// header and trailer are "name: value" lines.
		header, trailer string
		body            string
		// reset breaks the stream after the body.
		reset bool
	}
	const isGRPC, ok = "content-type: application/grpc", "grpc-status: 0"
	for _, tc := range []struct {
		name, expect string
		answer       answer
		want         []string
	}{
		{"a message", `{messages: [{id: "42"}]}`, answer{header: isGRPC, body: framed(0, cart), trailer: ok}, nil},
		{"a type with its coding", `{messages: [{id: "42"}]}`, answer{header: "content-type: Application/GRPC+proto; x=1", body: framed(0, cart), trailer: ok}, nil},
		{"trailers alone", `{grpcStatus: 7, messages: [], trailers: {x-reason: none}}`, answer{header: isGRPC + "\ngrpc-status: 7\ngrpc-message: no%20access\nx-reason: none"}, nil},
		{"trailers alone with another status", `{grpcStatus: 0}`, answer{header: isGRPC + "\ngrpc-status: 7\ngrpc-message: caf%C3%A9 100%25 %zz%4"}, []string{`grpc-status 7 with message "café 100% %zz%4", want 0`}},
		{"a status in the header of an answer with messages", `{grpcStatus: 0}`, answer{header: isGRPC + "\n" + ok, body: framed(0, cart)}, []string{"grpc-status missing, want 0"}},
		{"no status", `{messages: [{}]}`, answer{header: isGRPC, body: framed(0, cart)}, []string{"grpc-status missing, want 0"}},
		{"a status by name", `{grpcStatus: 0}`, answer{header: isGRPC, trailer: "grpc-status: OK"}, []string{`grpc-status "OK", want 0`}},

		{"another HTTP status", `{messages: [{}]}`, answer{status: 503, header: "content-type: text/plain", body: "busy"}, []string{"status 503, want 200"}},
		{"an expected HTTP status", `{status: 503, headers: {content-type: text/plain}}`, answer{status: 503, header: "content-type: text/plain", body: "busy"}, nil},
		{"no gRPC", `{messages: [{}]}`, answer{header: "content-type: application/json", body: "{}"}, []string{`content-type is "application/json", want application/grpc`}},
		{"gRPC-Web", `{grpcStatus: 0}`, answer{header: "content-type: application/grpc-web+proto", trailer: ok}, []string{`content-type is "application/grpc-web+proto", want application/grpc`}},
		{"no type", `{grpcStatus: 0}`, answer{header: "content-type: ", trailer: ok}, []string{`content-type is "", want application/grpc`}},

		{"a cut frame header", `{messages: [{}]}`, answer{header: isGRPC, body: framed(0, cart) + "\x00\x00", trailer: ok}, []string{"the response was cut off after 1 message"}},
		{"a cut message", `{messages: [{}]}`, answer{header: isGRPC, body: framed(0, cart)[:7], trailer: ok}, []string{"the response was cut off after no message"}},
		{"a cut message that nothing expects", `{grpcStatus: 0}`, answer{header: isGRPC, body: framed(0, cart) + framed(0, cart) + framed(0, cart)[:7], trailer: ok}, []string{"the response was cut off after 2 messages"}},
		{"a broken stream", `{messages: [{}]}`, answer{header: isGRPC, body: framed(0, cart), reset: true}, []string{"reading the response failed after 1 message: stream error: stream ID N; INTERNAL_ERROR; received from peer"}},

		{"an undefined flag", `{messages: [{}, {}]}`, answer{header: isGRPC, body: framed(0, cart) + framed(2, cart), trailer: ok}, []string{"messages[1] has the flag 2, which gRPC does not define"}},
		{"no message of its type", `{messages: [{}, {}]}`, answer{header: isGRPC, body: framed(0, "\x0a\x05a") + framed(0, cart), trailer: ok}, []string{"messages[0] is no shop.cart.v1.Cart: cannot parse invalid wire-format data"}},

		{"gzip", `{messages: [{id: "42"}, {id: "42"}]}`, answer{header: isGRPC + "\ngrpc-encoding: gzip", body: framed(1, gzipped(t, cart)) + framed(0, cart), trailer: ok}, nil},
		{"compressed without a coding", `{messages: [{}]}`, answer{header: isGRPC, body: framed(1, gzipped(t, cart)), trailer: ok}, []string{"messages[0] is compressed, and the response names no grpc-encoding"}},
		{"compressed as identity", `{messages: [{}]}`, answer{header: isGRPC + "\ngrpc-encoding: identity", body: framed(1, cart), trailer: ok}, []string{"messages[0] is compressed, and the response names no grpc-encoding"}},
		{"another coding", `{messages: [{}]}`, answer{header: isGRPC + "\ngrpc-encoding: br", body: framed(1, cart), trailer: ok}, []string{`messages[0] is compressed with "br", and a case reads gzip alone`}},
		{"another coding that nothing expects", `{grpcStatus: 0}`, answer{header: isGRPC + "\ngrpc-encoding: br", body: framed(1, cart), trailer: ok}, nil},
		{"no gzip", `{messages: [{}]}`, answer{header: isGRPC + "\ngrpc-encoding: gzip", body: framed(1, "no gzip here"), trailer: ok}, []string{"messages[0] is not gzip: gzip: invalid header"}},
		{"cut gzip", `{messages: [{}]}`, answer{header: isGRPC + "\ngrpc-encoding: gzip", body: framed(1, gzipped(t, cart)[:15]), trailer: ok}, []string{"messages[0] is not gzip: unexpected EOF"}},

		{"a message past the bound", `{messages: [{}]}`, answer{header: isGRPC, body: framed(0, long), trailer: ok}, []string{"messages[0] is larger than 32 bytes"}},
		{"messages past the bound together", `{messages: [{}, {}, {}, {}, {}, {}, {}, {}, {}, {}]}`, answer{header: isGRPC, body: strings.Repeat(framed(0, cart), 10), trailer: ok}, []string{"messages[0] to messages[8] are larger than 32 bytes together"}},
		{"messages past the bound that nothing expects", `{messages: [{id: "42"}]}`, answer{header: isGRPC, body: framed(0, cart) + strings.Repeat(framed(0, long), 10), trailer: ok}, []string{"11 messages came back, want 1"}},
		{"a message past the bound once decompressed", `{messages: [{}]}`, answer{header: isGRPC + "\ngrpc-encoding: gzip", body: framed(1, gzipped(t, long)), trailer: ok}, []string{"messages[0] is larger than 32 bytes"}},
		{"a length past the bound", `{messages: [{}]}`, answer{header: isGRPC, body: "\x00\xff\xff\xff\xff", trailer: ok}, []string{"messages[0] is larger than 32 bytes"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			srv := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				_, _ = io.Copy(io.Discard, r.Body)
				set := func(prefix, lines string) {
					for line := range strings.Lines(lines) {
						name, value, _ := strings.Cut(strings.TrimSuffix(line, "\n"), ": ")
						w.Header().Add(prefix+name, value)
					}
				}
				set("", tc.answer.header)
				if tc.answer.status != 0 {
					w.WriteHeader(tc.answer.status)
				}
				_, _ = io.WriteString(w, tc.answer.body)
				if tc.answer.reset {
					_ = http.NewResponseController(w).Flush()
					panic(http.ErrAbortHandler)
				}
				set(http.TrailerPrefix, tc.answer.trailer)
			}))
			tg := targetAt(t, startHTTP2(t, srv), still())
			// The messages of the case are smaller than the bound, and so are
			// those that the rows expect to read.
			tg.held = bound
			got := failures(t, tg, shopDir(t), shopCase("GetCart", "[{}]", tc.expect))
			for i := range got {
				got[i] = strings.Replace(got[i], "stream ID 1;", "stream ID N;", 1)
			}
			check(t, got, tc.want...)
		})
	}
}

// marshalJSON returns the binary form of text, a message that the method path
// returns, in the JSON form of Protocol Buffers.
func marshalJSON(t *testing.T, path, text string) string {
	t.Helper()
	m := shopMethod(t, path)
	msg, err := m.fromJSON(m.desc.Output(), decoded(t, text), false)
	if err != nil {
		t.Fatal(err)
	}
	return marshal(t, msg.Interface())
}

// TestCallsAreCompressedOnRequest checks that a case reads the gzip messages
// that its grpc-accept-encoding asks for.
func TestCallsAreCompressedOnRequest(t *testing.T) {
	addr := serveShop(t, nil, func(c *call) error {
		if err := grpc.SetSendCompressor(c.Context(), "gzip"); err != nil {
			return status.Error(codes.FailedPrecondition, err.Error())
		}
		return c.reply(`{"id": "` + strings.Repeat("4", 1000) + `"}`)
	})
	dir := shopDir(t)
	tg := targetAt(t, "http://"+addr, still())
	const one = "{name: c, protocol: grpc, request: {path: /shop.cart.v1.CartService/GetCart, descriptors: {file: shop.binpb}, messages: [{}]%s}, expect: {headers: {grpc-encoding: gzip}, messages: [{id: '%s'}]}}"
	check(t, failures(t, tg, dir, caseFileOf(fmt.Sprintf(one, ", headers: {grpc-accept-encoding: gzip}", strings.Repeat("4", 1000)))))
	got := failures(t, tg, dir, caseFileOf(fmt.Sprintf(one, "", "4")))
	if len(got) != 3 || !strings.HasPrefix(got[1], "grpc-status 9 ") {
		t.Errorf("failures %q, want the target's refusal to compress for a case that accepts no coding", got)
	}
}

// listen hands every connection to a port of its own to serve, one after
// another until the test ends, closes it once serve returns, and returns the
// URL of the port.
func listen(t *testing.T, serve func(c net.Conn)) string {
	t.Helper()
	ln, err := (&net.ListenConfig{}).Listen(t.Context(), "tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	served := make(chan struct{})
	go func() {
		defer close(served)
		for {
			c, err := ln.Accept()
			if err != nil {
				return
			}
			serve(c)
			_ = c.Close()
		}
	}()
	t.Cleanup(func() {
		_ = ln.Close()
		<-served
	})
	return "http://" + ln.Addr().String()
}

// TestCallsNeedHTTP2 checks that a target without HTTP/2 fails each case with
// that reason, whether or not TLS negotiates a protocol.
func TestCallsNeedHTTP2(t *testing.T) {
	const want = "the target answered in HTTP/1.1, and gRPC needs HTTP/2"
	one := caseFileOf("{name: c, protocol: grpc, request: {path: /a.B/C}}")
	tg := targetAt(t, listen(t, func(c net.Conn) {
		_, _ = io.ReadFull(c, make([]byte, len(preface)))
		_, _ = io.WriteString(c, "HTTP/1.1 400 Bad Request\r\nConnection: close\r\n\r\n")
		_, _ = io.Copy(io.Discard, c)
	}), still())
	check(t, failures(t, tg, t.TempDir(), one), want)
	check(t, failures(t, tg, t.TempDir(), one), want)
	tg = targetAt(t, "http://gateway.example", still()).through(roundTripper(func(r *http.Request) (*http.Response, error) {
		return &http.Response{StatusCode: http.StatusOK, Proto: "HTTP/1.1", ProtoMajor: 1, ProtoMinor: 1, Header: http.Header{}, Body: http.NoBody, Request: r}, nil
	}))
	check(t, failures(t, tg, t.TempDir(), one), want)
}

// TestCallsConnectAnew checks that a case whose connection the target closed
// leaves nothing of it to the next one, which connects by itself.
func TestCallsConnectAnew(t *testing.T) {
	srv := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", typeGRPC)
		w.Header().Set("Grpc-Status", "0")
	}))
	srv.Listener = &refusing{Listener: srv.Listener}
	tg := targetAt(t, startHTTP2(t, srv), still())
	one := caseFileOf("{name: c, protocol: grpc, request: {path: /a.B/C}}")
	if got := failures(t, tg, t.TempDir(), one); len(got) != 1 || !strings.HasPrefix(got[0], "request failed: ") {
		t.Errorf("failures %q, want that of the connection", got)
	}
	check(t, failures(t, tg, t.TempDir(), one))
}

// refusing is a listener that closes the first connection that comes.
type refusing struct {
	net.Listener
	refused bool
}

func (l *refusing) Accept() (net.Conn, error) {
	c, err := l.Listener.Accept()
	if err != nil || l.refused {
		return c, err
	}
	l.refused = true
	_ = c.Close()
	return l.Listener.Accept()
}

// frame returns a frame of HTTP/2 (RFC 9113 section 4.1).
func frame(kind, flags byte, stream uint32, payload string) string {
	head := binary.BigEndian.AppendUint32(nil, uint32(len(payload))<<8|uint32(kind)) //nolint:gosec // G115: a frame of a test
	return string(binary.BigEndian.AppendUint32(append(head, flags), stream)) + payload
}

// readFrame reads the next frame of r and returns its type and its flags.
func readFrame(r io.Reader) (kind, flags byte, err error) {
	var head [9]byte
	if _, err := io.ReadFull(r, head[:]); err != nil {
		return 0, 0, err
	}
	_, err = io.CopyN(io.Discard, r, int64(binary.BigEndian.Uint32(head[:4])>>8))
	return head[3], head[4], err
}

// TestCallsEndWithTheirAnswer checks that a call which the target answers
// before it has read the messages ends with that answer, and that nothing of
// it outlasts the target's clients: their transport is still sending then, and
// keeps such a connection open.
func TestCallsEndWithTheirAnswer(t *testing.T) {
	const (
		headers, settings, ping, windowUpdate = 1, 4, 6, 8
		ack, endStream, endHeaders            = 1, 1, 4
	)
	closed, ended := make(chan struct{}), make(chan error, 1)
	base := listen(t, func(c net.Conn) {
		ended <- func() error {
			// Little of the call fits in the buffers on its way, though the
			// windows of the connection and of its stream take all of it.
			if err := c.(*net.TCPConn).SetReadBuffer(1 << 12); err != nil {
				return err
			}
			if _, err := io.WriteString(c, frame(settings, 0, 0, "\x00\x04\x7f\xff\xff\xff")+frame(windowUpdate, 0, 0, "\x7f\xff\x00\x00")); err != nil {
				return err
			}
			if _, err := io.ReadFull(c, make([]byte, len(preface))); err != nil {
				return err
			}
			for kind := byte(0); kind != headers; {
				var err error
				if kind, _, err = readFrame(c); err != nil {
					return err
				}
			}
			// :status 200, content-type and grpc-status, in the literal
			// form of HPACK (RFC 7541 section 6.2.2).
			answer := "\x88" + "\x00\x0ccontent-type\x10application/grpc" + "\x00\x0bgrpc-status\x015"
			if _, err := io.WriteString(c, frame(headers, endStream|endHeaders, 1, answer)); err != nil {
				return err
			}
			<-closed
			// A client that still has the connection answers a ping.
			_, _ = io.WriteString(c, frame(ping, 0, 0, "whocares"))
			for {
				kind, flags, err := readFrame(c)
				if err != nil {
					return nil //nolint:nilerr // a client that is gone is what the test wants.
				}
				if kind == ping && flags == ack {
					return errors.New("the client still answers on the connection")
				}
			}
		}()
	})
	tg := targetAt(t, base, still())
	p, err := tg.prepare(load(t, t.TempDir(), caseFileOf("{name: c, protocol: grpc, request: {path: /a.B/C}, expect: {grpcStatus: 5}}"))[0].cases[0])
	if err != nil {
		t.Fatal(err)
	}
	p.body = make([]byte, 64<<20)
	check(t, p.once(t.Context()))
	tg.close()
	close(closed)
	if err := <-ended; err != nil {
		t.Error(err)
	}
}

// TestRepeatedCalls checks that a grpc case with repeat sends all of its
// messages in every run, and names the run that ends it.
func TestRepeatedCalls(t *testing.T) {
	calls := 0
	addr := serveShop(t, nil, func(c *call) error {
		// Cases run one after another, so no two calls come together.
		if calls++; calls > 3 {
			return status.Error(codes.ResourceExhausted, "slow down")
		}
		return c.reply(fmt.Sprintf(`{"totalCents": %d}`, len(c.in)))
	})
	got := failures(t, targetAt(t, "http://"+addr, still()), shopDir(t), caseFileOf(
		"{name: c, protocol: grpc, repeat: 5, request: {path: /shop.cart.v1.CartService/AddItems, descriptors: {file: shop.binpb}, messages: [{}, {}]}, expect: {messages: [{totalCents: 2}]}}"))
	check(t, got, `run 4 of 5: grpc-status 8 with message "slow down", want 0`, "run 4 of 5: no message came back, want 1")
	if calls != 4 {
		t.Errorf("the case called %d times, want 4", calls)
	}
}

// TestSecretsStayOutOfCalls checks that nothing which a call returns shows what
// a request header read from a file, wherever the target repeats it: in the
// status, in the headers and trailers, and in a message, as text, as a number
// or as bytes, which JSON shows in base64.
func TestSecretsStayOutOfCalls(t *testing.T) {
	addr := serveShop(t, nil, func(c *call) error {
		pin := c.header.Get("x-pin")[0]
		quoted, _ := json.Marshal([]byte("pin " + pin))
		c.SetTrailer(metadata.Pairs("x-echo", pin))
		if err := c.SetHeader(metadata.Pairs("x-echo", "pin "+pin)); err != nil {
			return err
		}
		if err := c.reply(fmt.Sprintf(`{"text": "pin %[1]s", "i32": %[1]s, "i64": "%[1]s", "f64": %[1]s, "blob": %[2]s, "parts": [%[2]s], "blobs": {"true": %[2]s},
			"labels": {"a": "%[1]s"}, "textValue": "%[1]s", "i64Value": "%[1]s", "blobValue": %[2]s, "details": {"%[1]s": %[1]s}, "mask": "a%[1]s",
			"detail": {"@type": "type.googleapis.com/google.protobuf.BytesValue", "value": %[2]s}, "item": {"sku": "%[1]s", "quantity": %[1]s}}`, pin, quoted)); err != nil {
			return err
		}
		return status.Error(codes.PermissionDenied, "pin "+pin)
	})
	dir := shopDir(t)
	write(t, dir, "pin", "123456\r\n")
	// base64 of the text that stands for the value.
	const hidden = `"cGluIHtmaWxlOiBwaW59"`
	check(t, failures(t, targetAt(t, "http://"+addr, still()), dir, caseFileOf(
		"{name: c, protocol: grpc, request: {path: /shop.cart.v1.CartService/Echo, descriptors: {file: shop.binpb}, headers: {x-pin: {file: pin}}, messages: [{}]}, "+
			`expect: {headers: {x-echo: a}, trailers: {x-echo: b}, messages: [{text: a, i32: 1, i64: 2, f64: 3, blob: "", parts: [""], blobs: {"true": ""}, `+
			`labels: {a: b}, textValue: a, i64Value: 4, blobValue: "", details: null, mask: b, item: null, `+
			`detail: {"@type": type.googleapis.com/google.protobuf.BytesValue, value: ""}}]}}`)),
		`header x-echo is "pin {file: pin}", want "a"`,
		`grpc-status 7 with message "pin {file: pin}", want 0`,
		`messages[0].blob is `+hidden+`, want ""`,
		`messages[0].blobValue is `+hidden+`, want ""`,
		`messages[0].blobs.true is `+hidden+`, want ""`,
		`messages[0].detail.value is `+hidden+`, want ""`,
		`messages[0].details is {"{file: pin}":"{file: pin}"}, want null`,
		`messages[0].f64 is "{file: pin}", want 3`,
		`messages[0].i32 is "{file: pin}", want 1`,
		`messages[0].i64 is "{file: pin}", want 2`,
		`messages[0].i64Value is "{file: pin}", want 4`,
		`messages[0].item is {"quantity":"{file: pin}","sku":"{file: pin}"}, want null`,
		`messages[0].labels.a is "{file: pin}", want "b"`,
		`messages[0].mask is "a{file: pin}", want "b"`,
		`messages[0].parts[0] is `+hidden+`, want ""`,
		`messages[0].text is "pin {file: pin}", want "a"`,
		`messages[0].textValue is "{file: pin}", want "a"`,
		`trailer x-echo is "{file: pin}", want "b"`)
}

// TestSecretsInAGRPCStatus checks that a target which puts the value into the
// status itself does not get it into the failure.
func TestSecretsInAGRPCStatus(t *testing.T) {
	srv := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", typeGRPC)
		w.Header().Set("Grpc-Status", r.Header.Get("X-Pin"))
	}))
	dir := t.TempDir()
	write(t, dir, "pin", "123456")
	check(t, failures(t, targetAt(t, startHTTP2(t, srv), still()), dir, caseFileOf(
		"{name: c, protocol: grpc, request: {path: /a.B/C, headers: {x-pin: {file: pin}}}}")), `grpc-status "{file: pin}", want 0`)
}
