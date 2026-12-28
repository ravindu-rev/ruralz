// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

//go:build integration

package protocol

import (
	"bytes"
	"compress/gzip"
	"context"
	"encoding/base64"
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"golang.org/x/net/http2"
	"google.golang.org/grpc/codes"
	"google.golang.org/protobuf/encoding/protowire"
)

// speaker is a protocol of the clients of a match.grpc Route
// (docs/architecture/07-multi-protocol.md "gRPC"). The suite writes and reads
// each of them itself, so a case sees what no client library shows.
type speaker int

// Protocols of the clients.
const (
	// inGRPC is native gRPC.
	inGRPC speaker = iota
	// inWeb is gRPC-Web.
	inWeb
	// inConnect is Connect, with its unary form for the methods that take and
	// give one message.
	inConnect
)

// speakers returns the protocols of the clients.
func speakers() []speaker { return []speaker{inGRPC, inWeb, inConnect} }

// String names the protocol.
func (s speaker) String() string {
	switch s {
	case inGRPC:
		return "gRPC"
	case inWeb:
		return "gRPC-Web"
	case inConnect:
		return "Connect"
	default:
		return "speaker(" + strconv.Itoa(int(s)) + ")"
	}
}

// over reports whether the Node serves calls in s over p: native gRPC needs
// HTTP/2, or HTTP/1.1 for a call with one request message.
func (s speaker) over(p proto) bool { return s != inGRPC || p != h3 }

// eachCall runs f as a subtest per protocol of ps and per protocol of the clients
// that the Node serves over it.
func eachCall(t *testing.T, ps []proto, f func(t *testing.T, p proto, by speaker)) {
	t.Helper()
	for _, p := range ps {
		for _, by := range speakers() {
			if !by.over(p) {
				continue
			}
			t.Run(by.String()+" over "+p.String(), func(t *testing.T) {
				p.need(t)
				f(t, p, by)
			})
		}
	}
}

// rpc is one call as its client sends it.
type rpc struct {
	by speaker
	// service is the service of the suite's shop that is called, without its
	// package, and method the method.
	service, method string
	// header holds the metadata and the other fields that the client adds to those
	// of its protocol.
	header [][2]string
	// msgs are the messages of the client.
	msgs []string
	// json says that the messages are JSON.
	json bool
	// gzip compresses the messages and asks for compressed ones.
	gzip bool
	// get puts the message of a unary call in Connect into the query of a GET.
	get bool
}

// String names the call for a failure.
func (c rpc) String() string { return c.service + "/" + c.method + " in " + c.by.String() }

// unary reports a method with one message each way.
func (c rpc) unary() bool {
	return !slices.Contains([]string{mUpload, mWatch, mChat}, c.method)
}

// bare reports a call in the unary form of Connect, whose message is the whole
// content of its request and its response.
func (c rpc) bare() bool { return c.by == inConnect && c.unary() }

// with returns c with more fields.
func (c rpc) with(header ...[2]string) rpc {
	c.header = append(c.header[:len(c.header):len(c.header)], header...)
	return c
}

// within returns c with the time d that the client gives it.
func (c rpc) within(d time.Duration) rpc {
	ms := strconv.FormatInt(d.Milliseconds(), 10)
	if c.by == inConnect {
		return c.with([2]string{"Connect-Timeout-Ms", ms})
	}
	return c.with([2]string{"Grpc-Timeout", ms + "m"})
}

// codec returns the name of the form of the messages.
func (c rpc) codec() string {
	if c.json {
		return "json"
	}
	return "proto"
}

// media returns the content type of the call.
func (c rpc) media() string {
	switch {
	case c.by == inGRPC:
		return "application/grpc+" + c.codec()
	case c.by == inWeb:
		return "application/grpc-web+" + c.codec()
	case c.bare():
		return "application/" + c.codec()
	default:
		return "application/connect+" + c.codec()
	}
}

// encodings returns the names of the field that says how the messages of one side
// are compressed, and of the one that says what the client takes.
func (c rpc) encodings() (sent, taken string) {
	switch {
	case c.bare():
		return "Content-Encoding", "Accept-Encoding"
	case c.by == inConnect:
		return "Connect-Content-Encoding", "Connect-Accept-Encoding"
	default:
		return "Grpc-Encoding", "Grpc-Accept-Encoding"
	}
}

// request returns the request of the call, with every message in its content.
func (c rpc) request(t testing.TB) request {
	t.Helper()
	r := c.head(t)
	if c.get {
		return r
	}
	// Without a message, or with an empty one in the unary form of Connect, the
	// request has no content.
	for _, m := range c.msgs {
		r.Body = append(r.Body, c.frame(t, m)...)
	}
	r.Chunked = !c.bare()
	return r
}

// head returns the request of the call without its content.
func (c rpc) head(t testing.TB) request {
	t.Helper()
	path := "/" + shopPackage + "." + c.service + "/" + c.method
	sent, taken := c.encodings()
	if c.get {
		q := url.Values{"connect": {"v1"}, "encoding": {c.codec()}, "base64": {"1"}}
		msg := c.msgs[0]
		header := c.header
		if c.gzip {
			msg = packed(t, msg)
			q.Set("compression", "gzip")
			header = c.with([2]string{taken, "gzip"}).header
		}
		q.Set("message", base64.RawURLEncoding.EncodeToString([]byte(msg)))
		return request{Method: http.MethodGet, Target: path + "?" + q.Encode(), Header: header}
	}
	header := [][2]string{{"Content-Type", c.media()}}
	switch c.by {
	case inGRPC:
		header = append(header, [2]string{"Te", "trailers"})
	case inWeb:
		header = append(header, [2]string{"X-Grpc-Web", "1"})
	default:
		header = append(header, [2]string{"Connect-Protocol-Version", "1"})
	}
	if c.gzip {
		header = append(header, [2]string{sent, "gzip"}, [2]string{taken, "gzip"})
	}
	return request{Method: http.MethodPost, Target: path, Header: append(header, c.header...)}
}

// Flags of the prefix of a message: one that is compressed, and one that is no
// message but the end of the answer, in Connect and in gRPC-Web.
const (
	flagPacked  = 0x01
	flagEnd     = 0x02
	flagTrailer = 0x80
	// prefixBytes is the length of the prefix: the flags and four bytes of length.
	prefixBytes = 5
)

// frame returns the message m as the call carries it.
func (c rpc) frame(t testing.TB, m string) []byte {
	t.Helper()
	var flags byte
	if c.gzip {
		m, flags = packed(t, m), flagPacked
	}
	if c.bare() {
		return []byte(m)
	}
	return framed(flags, m)
}

// framed returns data behind a prefix with the flags given.
func framed(flags byte, data string) []byte {
	b := binary.BigEndian.AppendUint32([]byte{flags}, uint32(len(data))) //nolint:gosec // G115: the messages of the suite are short.
	return append(b, data...)
}

// unframed returns the first message of b with its flags, and what follows it. ok
// is false when b does not hold the whole of it.
func unframed(b []byte) (flags byte, data string, rest []byte, ok bool) {
	if len(b) < prefixBytes {
		return 0, "", b, false
	}
	end := uint64(prefixBytes) + uint64(binary.BigEndian.Uint32(b[1:]))
	if uint64(len(b)) < end {
		return 0, "", b, false
	}
	return b[0], string(b[prefixBytes:end]), b[end:], true
}

// packed returns data compressed with gzip.
func packed(t testing.TB, data string) string {
	t.Helper()
	var b bytes.Buffer
	z := gzip.NewWriter(&b)
	_, err := io.WriteString(z, data)
	if err = errors.Join(err, z.Close()); err != nil {
		t.Fatal(err)
	}
	return b.String()
}

// unpacked returns what packed made data of.
func unpacked(t testing.TB, data string) string {
	t.Helper()
	z, err := gzip.NewReader(strings.NewReader(data))
	if err != nil {
		t.Fatalf("a message of %d bytes that is no gzip: %v", len(data), err)
	}
	b, err := io.ReadAll(z)
	if err != nil {
		t.Fatalf("a message of %d bytes that is no gzip: %v", len(data), err)
	}
	return string(b)
}

// outcome is what the client of a call has once it is over.
type outcome struct {
	// status is the HTTP status, header the header section, and trailer the
	// trailers of the call, wherever its protocol carries them.
	status          int
	header, trailer http.Header
	// msgs are the messages, as they are without compression, and gzip tells of
	// each whether it came compressed.
	msgs []string
	gzip []bool
	// code, message and details are the status of the call.
	code    codes.Code
	message string
	details []detail
}

// detail is one detail of a status: the name of its type, and its bytes.
type detail struct{ typ, value string }

// String prints the end of the call for a failure.
func (o *outcome) String() string {
	return fmt.Sprintf("HTTP %d, %v %q with %d details behind %s, trailers %v", o.status, o.code, o.message, len(o.details), brief([]byte(strings.Join(o.msgs, "|"))), o.trailer)
}

// invoke makes the call c over p and returns how it ended.
func (g *gateway) invoke(t testing.TB, p proto, c rpc) *outcome {
	t.Helper()
	return c.read(t, g.do(t, p, c.request(t)))
}

// read reads the response r of the call as a client of its protocol does, and
// fails the test where the response breaks a rule of that protocol.
func (c rpc) read(t testing.TB, r *response) *outcome {
	t.Helper()
	if r.Status == 0 || r.Broken != nil || r.WasReset {
		t.Fatalf("%v: the response is %v, want a whole one", c, r)
	}
	o := &outcome{status: r.Status, header: r.Header}
	if c.bare() {
		c.readBare(t, r, o)
		return o
	}
	if got := r.Header.Get("Content-Type"); r.Status != http.StatusOK || got != c.media() {
		t.Fatalf("%v: the response is %v of type %q, want 200 and the type of the request, %q", c, r, got, c.media())
	}
	sent, _ := c.encodings()
	last := byte(0)
	var end string
	for rest := r.Body; len(rest) > 0; {
		flags, data, more, ok := unframed(rest)
		if !ok || last != 0 {
			t.Fatalf("%v: %s behind %d messages of the response is no whole message, or stands behind the end of the call", c, brief(rest), len(o.msgs))
		}
		if rest = more; flags&flagPacked != 0 {
			if r.Header.Get(sent) != "gzip" {
				t.Fatalf("%v: a compressed message, and %s is %q", c, sent, r.Header.Get(sent))
			}
			data = unpacked(t, data)
		}
		switch kind := flags &^ flagPacked; {
		case kind == 0:
			o.msgs, o.gzip = append(o.msgs, data), append(o.gzip, flags&flagPacked != 0)
		case kind == flagTrailer && c.by == inWeb, kind == flagEnd && c.by == inConnect:
			last, end = kind, data
		default:
			t.Fatalf("%v: a message with the flags %#x", c, flags)
		}
	}
	// A response without any message may have the status of gRPC in its header
	// section.
	short := len(r.Body) == 0 && r.Header.Get("Grpc-Status") != ""
	switch {
	case c.by == inGRPC && short:
		o.trailer = http.Header{}
		c.readStatus(t, o, r.Header)
	case c.by == inGRPC:
		o.trailer = r.Trailer
		c.readStatus(t, o, r.Trailer)
	case len(r.Trailer) > 0:
		t.Fatalf("%v: the response has the trailer section %v, which this protocol does not use", c, r.Trailer)
	case c.by == inWeb && short:
		o.trailer = http.Header{}
		c.readStatus(t, o, r.Header)
	case last == 0:
		t.Fatalf("%v: the response %v ends without the end of the call", c, r)
	case c.by == inWeb:
		o.trailer = http.Header{}
		for line := range strings.SplitSeq(strings.TrimSuffix(end, "\r\n"), "\r\n") {
			name, value, ok := strings.Cut(line, ":")
			if !ok || name != strings.ToLower(name) {
				t.Fatalf("%v: the line %q in the trailers %q", c, line, end)
			}
			o.trailer.Add(name, strings.TrimSpace(value))
		}
		c.readStatus(t, o, o.trailer)
	default:
		var v struct {
			Error    json.RawMessage     `json:"error"`
			Metadata map[string][]string `json:"metadata"`
		}
		if err := json.Unmarshal([]byte(end), &v); err != nil {
			t.Fatalf("%v: the end of the call %q: %v", c, end, err)
		}
		o.trailer = http.Header{}
		for name, values := range v.Metadata {
			for _, value := range values {
				o.trailer.Add(name, value)
			}
		}
		if v.Error != nil {
			c.readError(t, o, v.Error)
		}
	}
	return o
}

// readStatus reads the status of gRPC in the fields h, whose details are those of
// the google.rpc.Status in grpc-status-details-bin.
func (c rpc) readStatus(t testing.TB, o *outcome, h http.Header) {
	t.Helper()
	n, err := strconv.ParseUint(h.Get("Grpc-Status"), 10, 32)
	if err != nil || len(h["Grpc-Status"]) != 1 {
		t.Fatalf("%v: the call has the status %q", c, h["Grpc-Status"])
	}
	o.code = codes.Code(n)
	if o.message, err = url.PathUnescape(h.Get("Grpc-Message")); err != nil {
		t.Fatalf("%v: the message %q: %v", c, h.Get("Grpc-Message"), err)
	}
	b := []byte(binaryValue(t, h.Get("Grpc-Status-Details-Bin")))
	if len(b) == 0 {
		return
	}
	code, message := codes.OK, ""
	for len(b) > 0 {
		num, typ, n := protowire.ConsumeTag(b)
		if n < 0 {
			t.Fatalf("%v: details that are no google.rpc.Status", c)
		}
		b = b[n:]
		switch {
		case num == 1 && typ == protowire.VarintType:
			v, n := protowire.ConsumeVarint(b)
			code, b = codes.Code(v), b[max(n, 0):] //nolint:gosec // G115: a code that does not fit differs from the status, which fails the test.
		case typ == protowire.BytesType:
			v, n := protowire.ConsumeBytes(b)
			if n < 0 {
				t.Fatalf("%v: details that are no google.rpc.Status", c)
			}
			if b = b[n:]; num == 2 {
				message = string(v)
			} else {
				o.details = append(o.details, anyOf(t, v))
			}
		default:
			t.Fatalf("%v: field %d of type %d in the details", c, num, typ)
		}
	}
	if code != o.code || message != o.message {
		t.Errorf("%v: the details name the status %v %q, and the fields %v %q", c, code, message, o.code, o.message)
	}
}

// anyOf reads a google.protobuf.Any.
func anyOf(t testing.TB, b []byte) detail {
	t.Helper()
	var d detail
	for len(b) > 0 {
		num, typ, n := protowire.ConsumeTag(b)
		if n < 0 || typ != protowire.BytesType {
			t.Fatalf("a detail that is no google.protobuf.Any: %q", b)
		}
		v, m := protowire.ConsumeBytes(b[n:])
		if m < 0 {
			t.Fatalf("a detail that is no google.protobuf.Any: %q", b)
		}
		if b = b[n+m:]; num == 1 {
			_, d.typ, _ = strings.Cut(string(v), "/")
		} else {
			d.value = string(v)
		}
	}
	return d
}

// connectCodes returns, by the numbers of gRPC, the names that Connect gives the
// codes and the HTTP status that each means for a unary call.
func connectCodes() []struct {
	name   string
	status int
} {
	return []struct {
		name   string
		status int
	}{
		{"", 200},
		{"canceled", 499},
		{"unknown", 500},
		{"invalid_argument", 400},
		{"deadline_exceeded", 504},
		{"not_found", 404},
		{"already_exists", 409},
		{"permission_denied", 403},
		{"resource_exhausted", 429},
		{"failed_precondition", 400},
		{"aborted", 409},
		{"out_of_range", 400},
		{"unimplemented", 501},
		{"internal", 500},
		{"unavailable", 503},
		{"data_loss", 500},
		{"unauthenticated", 401},
	}
}

// readError reads an error of Connect.
func (c rpc) readError(t testing.TB, o *outcome, text []byte) {
	t.Helper()
	var v struct {
		Code    string `json:"code"`
		Message string `json:"message"`
		Details []struct {
			Type  string `json:"type"`
			Value string `json:"value"`
		} `json:"details"`
	}
	if err := json.Unmarshal(text, &v); err != nil {
		t.Fatalf("%v: the error %q: %v", c, text, err)
	}
	for n, known := range connectCodes() {
		if n > 0 && known.name == v.Code {
			o.code = codes.Code(n)
		}
	}
	if o.code == codes.OK {
		t.Fatalf("%v: the error %q has no code of Connect", c, text)
	}
	o.message = v.Message
	for _, d := range v.Details {
		o.details = append(o.details, detail{d.Type, binaryValue(t, d.Value)})
	}
}

// readBare reads the unary form of Connect: the message or the error is the whole
// content, the status is that of HTTP, and the trailers are fields of the header
// section under names that begin with "Trailer-".
func (c rpc) readBare(t testing.TB, r *response, o *outcome) {
	t.Helper()
	if len(r.Trailer) > 0 {
		t.Fatalf("%v: the response has the trailer section %v, which this protocol does not use", c, r.Trailer)
	}
	o.trailer = http.Header{}
	for name, values := range r.Header {
		if name, ok := strings.CutPrefix(name, "Trailer-"); ok {
			o.trailer[name] = values
		}
	}
	body, media := string(r.Body), r.Header.Get("Content-Type")
	coded := r.Header.Get("Content-Encoding")
	if coded == "gzip" {
		body = unpacked(t, body)
	}
	if r.Status != http.StatusOK {
		if media != "application/json" {
			t.Fatalf("%v: the error %v is of type %q", c, r, media)
		}
		c.readError(t, o, []byte(body))
		if want := connectCodes()[o.code].status; r.Status != want {
			t.Errorf("%v: the HTTP status is %d with the code %v, want %d", c, r.Status, o.code, want)
		}
		return
	}
	if media != c.media() {
		t.Fatalf("%v: the response is of type %q, want %q", c, media, c.media())
	}
	o.msgs, o.gzip = []string{body}, []bool{coded == "gzip"}
}

// binaryValue returns the bytes of a binary value, whose base64 may lack the
// padding.
func binaryValue(t testing.TB, text string) string {
	t.Helper()
	b, err := base64.RawStdEncoding.DecodeString(strings.TrimRight(text, "="))
	if err != nil {
		t.Fatalf("the binary value %q: %v", text, err)
	}
	return string(b)
}

// liveCall is a call whose client sends and gets its messages one at a time, on a
// connection of its own.
type liveCall struct {
	t testing.TB
	g *gateway
	p proto
	c rpc

	// h1, h2 or h3 is the connection, on the HTTP/2 stream, str the HTTP/3 one,
	// and res the response over HTTP/1.1.
	h1  *h1Conn
	h2  *h2Conn
	h3  *h3Conn
	on  uint32
	str *h3Stream
	res *http.Response

	// r is what arrived, its content without the messages that hear took, and over
	// tells that nothing more does.
	r    response
	over bool
	// goAways are the codes of the GOAWAY frames that arrived on HTTP/2.
	goAways []http2.ErrCode
}

// openCall sends the header section of the call c over p, whose messages the case
// sends with say.
func (g *gateway) openCall(ctx context.Context, t testing.TB, p proto, c rpc) *liveCall {
	t.Helper()
	l := &liveCall{t: t, g: g, p: p, c: c}
	req := c.head(t)
	req.Chunked = true
	switch {
	case p.isH1():
		l.h1 = g.dialH1(t, p) //nolint:contextcheck // the connection is the test's.
		t.Cleanup(l.h1.close)
		l.h1.write(req.h1Head(g.addr(p)))
	case p.isH2():
		l.h2 = g.dialH2(t, p) //nolint:contextcheck // the connection is the test's.
		l.on = l.h2.newStream()
		l.must(l.h2.writeHeaders(l.on, req.fieldList(p, g.addr(p)), false))
	default:
		l.h3 = g.dialH3(t) //nolint:contextcheck // the connection is the test's.
		l.str = l.h3.mustOpen(ctx)
		l.must(l.str.writeHead(req))
	}
	return l
}

// String names the call for a failure.
func (l *liveCall) String() string { return l.c.String() + " over " + l.p.String() }

// must fails the test on a write that failed.
func (l *liveCall) must(err error) {
	l.t.Helper()
	if err != nil {
		l.t.Fatalf("%v: write: %v", l, err)
	}
}

// say sends the message m.
func (l *liveCall) say(m string) {
	l.t.Helper()
	l.write(l.c.frame(l.t, m))
}

// write sends b, a part of the content that is short enough for every window of
// flow control.
func (l *liveCall) write(b []byte) {
	l.t.Helper()
	switch {
	case l.h1 != nil:
		l.h1.write(fmt.Appendf(nil, "%x\r\n%s\r\n", len(b), b))
	case l.h2 != nil:
		l.must(l.h2.writeData(l.on, false, b))
	default:
		l.must(l.str.writeFrame(h3FrameData, b))
	}
}

// finish ends the messages of the client.
func (l *liveCall) finish() {
	l.t.Helper()
	switch {
	case l.h1 != nil:
		l.h1.write([]byte("0\r\n\r\n"))
	case l.h2 != nil:
		l.must(l.h2.writeData(l.on, true, nil))
	default:
		l.must(l.str.str.Close())
	}
}

// read takes what arrives next.
func (l *liveCall) read(ctx context.Context) {
	switch {
	case l.h1 != nil:
		l.readH1(ctx)
	case l.h2 != nil:
		l.readH2(ctx)
	default:
		l.readH3(ctx)
	}
}

func (l *liveCall) readH1(ctx context.Context) {
	if l.res == nil {
		res, err := l.h1.readOne(ctx, http.MethodPost)
		if err != nil {
			l.r.Broken, l.over = err, true
			return
		}
		// Closing the body reads on to its end, so the connection goes first.
		l.t.Cleanup(func() { l.h1.close(); _ = res.Body.Close() })
		l.res, l.r.Status, l.r.Header, l.r.Close = res, res.StatusCode, res.Header, res.Close
		return
	}
	buf := make([]byte, 32<<10)
	n, err := l.res.Body.Read(buf)
	l.r.Body = append(l.r.Body, buf[:n]...)
	if err != nil {
		l.over = true
		if l.r.Trailer = l.res.Trailer; !errors.Is(err, io.EOF) {
			l.r.Broken = err
		}
	}
}

func (l *liveCall) readH2(ctx context.Context) {
	ev, ok := l.h2.next(ctx)
	switch {
	case !ok:
		l.r.Broken, l.over = ev.Err, true
	case ev.Type == http2.FrameGoAway:
		l.goAways = append(l.goAways, ev.Code)
	case ev.StreamID != l.on:
	case ev.Type == http2.FrameRSTStream:
		l.r.WasReset, l.r.Reset, l.over = true, ev.Code, true
	case ev.Type == http2.FrameHeaders && l.r.Status == 0:
		l.r.Status, l.r.Header, l.over = ev.status(), ev.header(), ev.EndStream
	case ev.Type == http2.FrameHeaders:
		l.r.Trailer, l.over = ev.header(), ev.EndStream
	case ev.Type == http2.FrameData:
		l.r.Body, l.over = append(l.r.Body, ev.Data...), ev.EndStream
	}
}

func (l *liveCall) readH3(ctx context.Context) {
	typ, payload, err := l.str.next(ctx)
	if typ == h3FrameData {
		l.r.Body = append(l.r.Body, payload...)
	}
	if typ == h3FrameHeaders && err == nil {
		var fields [][2]string
		if fields, err = decodeSection(payload); err == nil && l.r.Status == 0 {
			l.r.Status, l.r.Header = splitStatus(fields)
		} else if err == nil {
			_, l.r.Trailer = splitStatus(fields)
		}
	}
	if err != nil {
		if l.over = true; !errors.Is(err, io.EOF) {
			l.r.fail(err)
		}
	}
}

// began reads the header section of the response and fails the test unless it is
// that of an answer whose messages may follow.
func (l *liveCall) began(ctx context.Context) {
	l.t.Helper()
	for l.r.Status == 0 && !l.over {
		l.read(ctx)
	}
	if l.r.Status != http.StatusOK || l.over || l.r.Header.Get("Grpc-Status") != "" {
		l.t.Fatalf("%v: the response begins with %v %v, want the header section of a stream", l, &l.r, l.r.Header)
	}
}

// hear fails the test unless m is the next message that arrives.
func (l *liveCall) hear(ctx context.Context, m string) {
	l.t.Helper()
	for {
		flags, data, rest, ok := unframed(l.r.Body)
		switch {
		case ok && (flags != 0 || data != m):
			l.t.Fatalf("%v: the client got %s with the flags %#x, want the message %s", l, brief([]byte(data)), flags, brief([]byte(m)))
		case ok:
			l.r.Body = rest
			return
		case l.over:
			l.t.Fatalf("%v: the call ends with %v, want the message %s", l, &l.r, brief([]byte(m)))
		}
		l.read(ctx)
	}
}

// ended reads the call to its end and returns it, with the messages that hear did
// not take.
func (l *liveCall) ended(ctx context.Context) *outcome {
	l.t.Helper()
	for !l.over {
		l.read(ctx)
	}
	l.g.capture(&l.r)
	return l.c.read(l.t, &l.r)
}

// leave ends the call from the side of its client, which wants nothing more of it:
// with RST_STREAM CANCEL on HTTP/2, a reset with the code that HTTP/3 has for it and the end of
// the connection on HTTP/1.1.
func (l *liveCall) leave() {
	l.t.Helper()
	switch {
	case l.h1 != nil:
		l.h1.close()
	case l.h2 != nil:
		l.must(l.h2.writeFrames(func(fr *http2.Framer) error { return fr.WriteRSTStream(l.on, http2.ErrCodeCancel) }))
	default:
		l.str.cancel()
	}
}
