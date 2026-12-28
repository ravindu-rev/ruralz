// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package grpc_test

import (
	"bytes"
	"compress/gzip"
	"context"
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"testing"
	"time"

	"connectrpc.com/connect"
	"google.golang.org/protobuf/encoding/protowire"
	"google.golang.org/protobuf/proto"

	"github.com/ravindu-rev/ruralz/internal/clock"
	"github.com/ravindu-rev/ruralz/internal/gateway/upstream/h3"
)

// item returns an Item with the fields given, those without a value left out.
func item(name string, count int64) string {
	var b []byte
	if name != "" {
		b = protowire.AppendTag(b, 1, protowire.BytesType)
		b = protowire.AppendString(b, name)
	}
	if count != 0 {
		b = protowire.AppendTag(b, 2, protowire.VarintType)
		b = protowire.AppendVarint(b, uint64(count)) //nolint:gosec // G115: a negative count has the same bits.
	}
	return string(b)
}

// raw is a message by its bytes.
type raw struct{ b []byte }

// rawCodec passes the bytes of raw messages on under a codec's name.
type rawCodec string

// Name implements connect.Codec.
func (c rawCodec) Name() string { return string(c) }

// Marshal implements connect.Codec.
func (rawCodec) Marshal(v any) ([]byte, error) {
	switch m := v.(type) {
	case *raw:
		return m.b, nil
	case proto.Message:
		return proto.Marshal(m)
	default:
		return nil, fmt.Errorf("no message: %T", v)
	}
}

// MarshalStable has connect-go send a message in the query of a GET.
func (c rawCodec) MarshalStable(v any) ([]byte, error) { return c.Marshal(v) }

// IsBinary has it do so in base64.
func (c rawCodec) IsBinary() bool { return c != "json" }

// Unmarshal implements connect.Codec.
func (rawCodec) Unmarshal(b []byte, v any) error {
	switch m := v.(type) {
	case *raw:
		m.b = bytes.Clone(b)
		return nil
	case proto.Message:
		return proto.Unmarshal(b, m)
	default:
		return fmt.Errorf("no message: %T", v)
	}
}

// wire is a version of HTTP on a listener of a Node.
type wire struct {
	name  string
	base  string
	major int
	http  *http.Client
}

// plain returns the wire over the listener in cleartext with HTTP/1.1 or, with
// prior knowledge, HTTP/2.
func (n *node) plain(major int) wire {
	var p http.Protocols
	p.SetHTTP1(major == 1)
	p.SetUnencryptedHTTP2(major == 2)
	name := "HTTP/1.1"
	if major == 2 {
		name = "HTTP/2"
	}
	return n.wire(name, "http://127.0.0.1:"+strconv.Itoa(n.ports[0]), major, &http.Transport{Protocols: &p, DisableCompression: true})
}

// secure returns the wire over the listener with TLS.
func (n *node) secure(major int) wire {
	base := "https://127.0.0.1:" + strconv.Itoa(n.ports[1])
	if major == 3 {
		return n.wire("HTTP/3", base, major, n.quic())
	}
	var p http.Protocols
	p.SetHTTP1(major == 1)
	p.SetHTTP2(major == 2)
	name := "HTTP/1.1 over TLS"
	if major == 2 {
		name = "HTTP/2 over TLS"
	}
	return n.wire(name, base, major, &http.Transport{Protocols: &p, TLSClientConfig: n.clientTLS(), DisableCompression: true})
}

// wire returns the wire whose requests rt sends.
func (n *node) wire(name, base string, major int, rt interface {
	http.RoundTripper
	CloseIdleConnections()
},
) wire {
	n.t.Cleanup(rt.CloseIdleConnections)
	return wire{name: name, base: base, major: major, http: &http.Client{Transport: rt}}
}

// quic returns a client of the Node's HTTP/3.
func (n *node) quic() *h3.Pool {
	cfg := h3.Config{
		Clock: clock.Real(), TLS: n.clientTLS(), HandshakeTimeout: patience, PingAfter: patience, PingTimeout: 3 * patience,
		MaxResponseHeaderBytes: 1 << 20,
	}
	return h3.NewPool(h3.Options{
		Clock: clock.Real(), IdleTimeout: time.Minute, Track: func(c net.Conn) net.Conn { return c },
		Dial: func(ctx context.Context) (*h3.Conn, error) {
			sock, err := (&net.Dialer{}).DialContext(ctx, "udp", "127.0.0.1:"+strconv.Itoa(n.ports[1]))
			if err != nil {
				return nil, err
			}
			return h3.Dial(ctx, sock, cfg)
		},
	})
}

// wires returns every wire of the Node.
func (n *node) wires() []wire {
	return []wire{n.plain(1), n.plain(2), n.secure(1), n.secure(2), n.secure(3)}
}

// speaks is a protocol of clients.
type speaks string

// The protocols, with the two forms of gRPC-Web.
const (
	nativeGRPC speaks = "gRPC"
	webGRPC    speaks = "gRPC-Web"
	webText    speaks = "gRPC-Web in text"
	connectRPC speaks = "Connect"
)

// every returns the protocols.
func every() []speaks { return []speaks{nativeGRPC, webGRPC, webText, connectRPC} }

// web reports whether s is a form of gRPC-Web.
func (s speaks) web() bool { return s == webGRPC || s == webText }

// options returns the options of a connect-go client of the protocol.
func (s speaks) options() []connect.ClientOption {
	switch s {
	case nativeGRPC:
		return []connect.ClientOption{connect.WithGRPC()}
	case webGRPC, webText:
		return []connect.ClientOption{connect.WithGRPCWeb()}
	default:
		return nil
	}
}

// client calls methods of the service over a wire.
type client struct {
	w     wire
	s     speaks
	codec string
	more  []connect.ClientOption
	// heard runs at each message of a server stream, unless it is nil.
	heard func()
}

// client returns a client that speaks s over w.
func (w wire) client(s speaks, more ...connect.ClientOption) client {
	return client{w: w, s: s, codec: "proto", more: more}
}

// json returns c with messages in JSON.
func (c client) json() client {
	c.codec = "json"
	return c
}

// of returns the client of connect-go for the method at path.
func (c client) of(path string) *connect.Client[raw, raw] {
	opts := append([]connect.ClientOption{connect.WithCodec(rawCodec(c.codec))}, c.s.options()...)
	sends := c.w.http
	if c.s == webText {
		sends = &http.Client{Transport: textWeb{sends.Transport}}
	}
	return connect.NewClient[raw, raw](sends, c.w.base+path, append(opts, c.more...)...)
}

// reply is what a client learned of a call when it was over.
type reply struct {
	msgs            []string
	header, trailer http.Header
	// code is the status of the call, 0 for OK, and message its text.
	code    connect.Code
	message string
	details []*connect.ErrorDetail
	err     error
}

// ended sets how the call ended.
func (r *reply) ended(err error) {
	if err == nil || errors.Is(err, io.EOF) {
		return
	}
	r.err, r.code = err, connect.CodeOf(err)
	r.message = err.Error()
	var ce *connect.Error
	if errors.As(err, &ce) {
		r.message, r.details = ce.Message(), ce.Details()
		r.trailer = ce.Meta()
	}
}

// String returns the reply for the messages of a failed test.
func (r *reply) String() string {
	return fmt.Sprintf("%q, code %v %q, headers %v, trailers %v", r.msgs, r.code, r.message, r.header, r.trailer)
}

// call calls a method of the kind given with msgs as the client of its kind does,
// and md as metadata.
func (c client) call(ctx context.Context, path string, kind connect.StreamType, md http.Header, msgs ...string) *reply {
	r := &reply{}
	cl := c.of(path)
	switch kind {
	case connect.StreamTypeUnary:
		req := connect.NewRequest(&raw{[]byte(msgs[0])})
		add(req.Header(), md)
		res, err := cl.CallUnary(ctx, req)
		if err != nil {
			r.ended(err)
			return r
		}
		r.msgs, r.header, r.trailer = []string{string(res.Msg.b)}, res.Header(), res.Trailer()
	case connect.StreamTypeServer:
		req := connect.NewRequest(&raw{[]byte(msgs[0])})
		add(req.Header(), md)
		s, err := cl.CallServerStream(ctx, req)
		if err != nil {
			r.ended(err)
			return r
		}
		for s.Receive() {
			r.msgs = append(r.msgs, string(s.Msg().b))
			if c.heard != nil {
				c.heard()
			}
		}
		r.header, r.trailer = s.ResponseHeader(), s.ResponseTrailer()
		r.ended(s.Err())
		_ = s.Close()
	case connect.StreamTypeClient:
		s := cl.CallClientStream(ctx)
		add(s.RequestHeader(), md)
		for _, m := range msgs {
			if s.Send(&raw{[]byte(m)}) != nil {
				break
			}
		}
		res, err := s.CloseAndReceive()
		if err != nil {
			r.ended(err)
			return r
		}
		r.msgs, r.header, r.trailer = []string{string(res.Msg.b)}, res.Header(), res.Trailer()
	default:
		s := cl.CallBidiStream(ctx)
		add(s.RequestHeader(), md)
		for _, m := range msgs {
			if s.Send(&raw{[]byte(m)}) != nil {
				break
			}
		}
		_ = s.CloseRequest()
		for {
			m, err := s.Receive()
			if err != nil {
				r.header, r.trailer = s.ResponseHeader(), s.ResponseTrailer()
				r.ended(err)
				break
			}
			r.msgs = append(r.msgs, string(m.b))
		}
		_ = s.CloseResponse()
	}
	return r
}

// add adds the fields of md to h.
func add(h, md http.Header) {
	for k, v := range md {
		h[http.CanonicalHeaderKey(k)] = v
	}
}

// within returns a context that ends a call that hangs.
func within(tb testing.TB) context.Context {
	tb.Helper()
	ctx, cancel := context.WithTimeout(tb.Context(), patience)
	tb.Cleanup(cancel)
	return ctx
}

// answer is an HTTP response as it came, for the requests that no library sends.
type answer struct {
	status          int
	header, trailer http.Header
	body            string
}

// send sends a request to path, which may have a query, with the fields given.
func (w wire) send(tb testing.TB, method, path string, body io.Reader, fields http.Header) *answer {
	tb.Helper()
	req, err := http.NewRequestWithContext(within(tb), method, w.base+path, body)
	if err != nil {
		tb.Fatal(err)
	}
	req.Header = fields
	res, err := w.http.Do(req)
	if err != nil {
		tb.Fatal(err)
	}
	defer func() { _ = res.Body.Close() }()
	b, err := io.ReadAll(res.Body)
	if err != nil {
		tb.Fatalf("the response %d of %s %s breaks off after %d bytes: %v", res.StatusCode, method, path, len(b), err)
	}
	return &answer{status: res.StatusCode, header: res.Header, trailer: res.Trailer, body: string(b)}
}

// post sends the POST of a call with the content type media, whose body has body in
// the form of that.
func (w wire) post(tb testing.TB, path, media, body string, fields http.Header) *answer {
	tb.Helper()
	h := http.Header{"Content-Type": {media}}
	add(h, fields)
	return w.send(tb, http.MethodPost, path, strings.NewReader(written(media, body)), h)
}

// enveloped returns data as a message of an enveloped call.
func enveloped(flags byte, data string) string {
	return string(binary.BigEndian.AppendUint32([]byte{flags}, uint32(len(data)))) + data //nolint:gosec // G115: the messages of tests are short.
}

// envelope is one message of an enveloped answer.
type envelope struct {
	flags byte
	data  string
}

// envelopes returns what the body of an answer holds.
func (a *answer) envelopes(tb testing.TB) []envelope {
	tb.Helper()
	var out []envelope
	for b := read(tb, a.header, a.body); b != ""; {
		if len(b) < 5 {
			tb.Fatalf("the body %q ends inside a prefix", a.body)
		}
		n := int(binary.BigEndian.Uint32([]byte(b[1:5])))
		if len(b) < 5+n {
			tb.Fatalf("the body %q ends inside a message", a.body)
		}
		out = append(out, envelope{b[0], b[5 : 5+n]})
		b = b[5+n:]
	}
	return out
}

// Flags of an envelope that holds no message but the end of the answer.
const (
	flagTrailer = 0x80
	flagEnd     = 0x02
)

// ended returns the status that a gives a call in the protocol s, of the unary
// form of Connect when unary, and the messages before it.
func (a *answer) ended(tb testing.TB, s speaks, unary bool) (connect.Code, string, []string) {
	tb.Helper()
	if s == connectRPC && unary {
		if a.status == http.StatusOK {
			return 0, "", []string{a.body}
		}
		code, message := connectError(tb, a.body)
		return code, message, nil
	}
	if a.status != http.StatusOK {
		tb.Fatalf("an answer of %s with the HTTP status %d", s, a.status)
	}
	var msgs []string
	fields := a.header
	if v := a.trailer["Grpc-Status"]; len(v) > 0 {
		fields = a.trailer
	}
	for _, e := range a.envelopes(tb) {
		switch {
		case s.web() && e.flags&flagTrailer != 0:
			fields = http.Header{}
			for line := range strings.SplitSeq(strings.TrimSuffix(e.data, "\r\n"), "\r\n") {
				k, v, _ := strings.Cut(line, ":")
				fields.Add(k, strings.TrimSpace(v))
			}
		case s == connectRPC && e.flags&flagEnd != 0:
			var end struct {
				Error json.RawMessage `json:"error"`
			}
			if err := json.Unmarshal([]byte(e.data), &end); err != nil {
				tb.Fatalf("the end of the stream %q: %v", e.data, err)
			}
			if end.Error == nil {
				return 0, "", msgs
			}
			code, message := connectError(tb, string(end.Error))
			return code, message, msgs
		default:
			msgs = append(msgs, e.data)
		}
	}
	n, err := strconv.ParseUint(fields.Get("Grpc-Status"), 10, 32)
	if err != nil {
		tb.Fatalf("the answer has no status: %+v", a)
	}
	message, err := url.PathUnescape(fields.Get("Grpc-Message"))
	if err != nil {
		tb.Fatal(err)
	}
	return connect.Code(n), message, msgs
}

// connectError reads the JSON of an error of Connect.
func connectError(tb testing.TB, text string) (connect.Code, string) {
	tb.Helper()
	var e struct {
		Code    string `json:"code"`
		Message string `json:"message"`
	}
	if err := json.Unmarshal([]byte(text), &e); err != nil {
		tb.Fatalf("the error %q: %v", text, err)
	}
	var code connect.Code
	if err := code.UnmarshalText([]byte(e.Code)); err != nil {
		tb.Fatal(err)
	}
	return code, e.Message
}

// media returns the content type of a call in the protocol s with messages in
// codec.
func (s speaks) media(codec string, unary bool) string {
	switch {
	case s == nativeGRPC:
		return "application/grpc+" + codec
	case s == webGRPC:
		return "application/grpc-web+" + codec
	case s == webText:
		return mediaText + codec
	case unary:
		return "application/" + codec
	default:
		return "application/connect+" + codec
	}
}

// gzipped returns data compressed.
func gzipped(tb testing.TB, data string) string {
	tb.Helper()
	var b bytes.Buffer
	z := gzip.NewWriter(&b)
	if _, err := z.Write([]byte(data)); err != nil {
		tb.Fatal(err)
	}
	if err := z.Close(); err != nil {
		tb.Fatal(err)
	}
	return b.String()
}
