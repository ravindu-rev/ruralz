// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package grpc

import (
	"encoding/base64"
	"net/http"
	"net/http/httptest"
	"net/url"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/ravindu-rev/ruralz/internal/gateway/grpc/protocol"
)

// Tests for what a call says of itself: in its header section, by the names of the
// client's protocol, and in the query of a Connect GET.

// The content types that the clients of the tests send.
const (
	mediaGRPC    = "application/grpc"
	mediaWeb     = "application/grpc-web+proto"
	mediaConnect = "application/connect+proto"
	mediaUnary   = "application/proto"
)

// callOf returns a POST of the content type with the header fields, given as names
// and values, and the call that it is.
func callOf(tb testing.TB, media string, fields ...string) (protocol.Call, *http.Request) {
	tb.Helper()
	h := http.Header{"Content-Type": {media}}
	for i := 0; i+1 < len(fields); i += 2 {
		h.Add(fields[i], fields[i+1])
	}
	r := &http.Request{Method: http.MethodPost, URL: &url.URL{Path: "/shop.v1.Cart/Get"}, Header: h}
	c, ok := protocol.Of(r)
	if !ok {
		tb.Fatalf("a request with %v is no call", h)
	}
	return c, r
}

// getOf returns a Connect GET with the query and the call that it is.
func getOf(tb testing.TB, query string) (protocol.Call, *http.Request) {
	tb.Helper()
	r := &http.Request{Method: http.MethodGet, URL: &url.URL{Path: "/shop.v1.Cart/Get", RawQuery: query}, Header: http.Header{}}
	c, ok := protocol.Of(r)
	if !ok {
		tb.Fatalf("a request with the query %q is no call", query)
	}
	return c, r
}

// TestTermsOfHeaders: each protocol has names of its own for the time of a call,
// the compression of its messages and the compressions that its client takes, and a
// field of another protocol says nothing
// (docs/architecture/07-multi-protocol.md "Compression").
func TestTermsOfHeaders(t *testing.T) {
	const (
		badTimeout = codeMalformed + ": the timeout of the call is malformed"
		badVersion = codeMalformed + ": the version of the Connect protocol is unknown"
		badCoding  = codeNoProcedure + ": the compression of the call is not supported, only gzip is"
	)
	type want struct {
		timeout time.Duration
		timed   bool
		gzip    bool
		accepts string
		fault   string
	}
	for _, tc := range []struct {
		name, media string
		fields      []string
		want        want
	}{
		{"gRPC with nothing", mediaGRPC, nil, want{}},
		{"gRPC with all", mediaGRPC, []string{"Grpc-Timeout", "1500m", "Grpc-Encoding", "gzip", "Grpc-Accept-Encoding", "br,gzip"}, want{1500 * time.Millisecond, true, true, "br,gzip", ""}},
		{"gRPC with the names of Connect", mediaGRPC, []string{"Connect-Timeout-Ms", "5", "Connect-Content-Encoding", "br", "Content-Encoding", "br", "Accept-Encoding", "gzip", "Connect-Protocol-Version", "7"}, want{}},
		{"gRPC-Web with all", mediaWeb, []string{"Grpc-Timeout", "2S", "Grpc-Encoding", "gzip", "Grpc-Accept-Encoding", "gzip"}, want{2 * time.Second, true, true, "gzip", ""}},
		{"Connect with all", mediaConnect, []string{"Connect-Timeout-Ms", "2500", "Connect-Content-Encoding", "gzip", "Connect-Accept-Encoding", "gzip", "Connect-Protocol-Version", "1"}, want{2500 * time.Millisecond, true, true, "gzip", ""}},
		{"Connect with the names of the others", mediaConnect, []string{"Grpc-Timeout", "x", "Grpc-Encoding", "br", "Content-Encoding", "br", "Accept-Encoding", "gzip"}, want{}},
		{"unary Connect with all", mediaUnary, []string{"Connect-Timeout-Ms", "1", "Content-Encoding", "gzip", "Accept-Encoding", "gzip, br", "Connect-Protocol-Version", "1"}, want{time.Millisecond, true, true, "gzip, br", ""}},
		{"unary Connect with the names of streams", mediaUnary, []string{"Connect-Content-Encoding", "br", "Connect-Accept-Encoding", "gzip"}, want{}},
		{"several lists of what the client takes", mediaGRPC, []string{"Grpc-Accept-Encoding", "br", "Grpc-Accept-Encoding", "gzip"}, want{accepts: "br,gzip"}},
		{"no compression, by its name", mediaGRPC, []string{"Grpc-Encoding", "Identity"}, want{}},
		{"no compression, by nothing", mediaUnary, []string{"Content-Encoding", ""}, want{}},
		{"gzip in other letters", mediaUnary, []string{"Content-Encoding", "GZIP"}, want{gzip: true}},
		{"another compression", mediaGRPC, []string{"Grpc-Encoding", "br"}, want{fault: badCoding}},
		{"another compression of a unary call", mediaUnary, []string{"Content-Encoding", "zstd", "Connect-Timeout-Ms", "9"}, want{timeout: 9 * time.Millisecond, timed: true, fault: badCoding}},
		{"no time at all", mediaGRPC, []string{"Grpc-Timeout", "0n"}, want{timed: true}},
		{"a time without a unit", mediaGRPC, []string{"Grpc-Timeout", "15"}, want{fault: badTimeout}},
		{"an empty time", mediaGRPC, []string{"Grpc-Timeout", ""}, want{fault: badTimeout}},
		{"two times", mediaGRPC, []string{"Grpc-Timeout", "1S", "Grpc-Timeout", "2S"}, want{fault: badTimeout}},
		{"a time with a unit in Connect", mediaUnary, []string{"Connect-Timeout-Ms", "15m"}, want{fault: badTimeout}},
		{"another version", mediaConnect, []string{"Connect-Protocol-Version", "2"}, want{fault: badVersion}},
		{"two versions", mediaUnary, []string{"Connect-Protocol-Version", "1", "Connect-Protocol-Version", "1"}, want{fault: badVersion}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			c, r := callOf(t, tc.media, tc.fields...)
			got, err := termsOf(c, r)
			w := want{got.timeout, got.timed, got.gzip, got.accepts, ""}
			if err != nil {
				w.fault = says(err)
			}
			if w != tc.want || got.call != c || got.message != nil {
				t.Errorf("termsOf() = %+v, want %+v", w, tc.want)
			}
		})
	}
}

// TestTermsOfGet: a Connect GET has its message, its codec and its compression in
// the query, where a parameter that repeats counts once. The header section has the
// time that the client gives, and what it takes compressed.
func TestTermsOfGet(t *testing.T) {
	const (
		badVersion = codeMalformed + ": the version of the Connect protocol is unknown"
		badBase64  = codeMalformed + ": the message in the query is no base64"
		badCoding  = codeNoProcedure + ": the compression of the call is not supported, only gzip is"
	)
	// The bytes \xfb\xff\xfe are ones that both alphabets of base64 write in
	// letters of their own.
	const letters = "\xfb\xff\xfe"
	for _, tc := range []struct {
		name, query, message string
		gzip                 bool
		fault                string
	}{
		{"JSON", "connect=v1&encoding=json&message=%7B%22a%22%3A1%7D", `{"a":1}`, false, ""},
		{"bytes", "connect=v1&encoding=proto&message=%0A%01a", "\n\x01a", false, ""},
		{"no content", "connect=v1&encoding=proto&message=", "", false, ""},
		{"base64", "connect=v1&encoding=proto&base64=1&message=" + base64.RawURLEncoding.EncodeToString([]byte(letters+"a")), letters + "a", false, ""},
		{"base64 with padding", "connect=v1&encoding=proto&base64=1&message=" + url.QueryEscape(base64.URLEncoding.EncodeToString([]byte(letters+"a"))), letters + "a", false, ""},
		{"base64 of nothing", "connect=v1&encoding=proto&base64=1&message=", "", false, ""},
		{"base64 that is not said to be so", "encoding=proto&base64=0&message=aGk&connect=v1", "aGk", false, ""},
		{"compressed", "connect=v1&encoding=proto&compression=gzip&message=abc", "abc", true, ""},
		{"not compressed, by its name", "connect=v1&encoding=proto&compression=identity&message=abc", "abc", false, ""},
		{"a parameter twice", "connect=v1&encoding=proto&message=one&message=two&base64=0&base64=1", "one", false, ""},
		{"no version", "encoding=proto&message=abc", "abc", false, ""},
		{"another version", "connect=v2&encoding=proto&message=abc", "", false, badVersion},
		{"no codec", "connect=v1&message=abc", "", false, codeMalformed + ": the query has no parameter encoding"},
		{"no message", "connect=v1&encoding=proto", "", false, codeMalformed + ": the query has no parameter message"},
		{"the other alphabet of base64", "connect=v1&encoding=proto&base64=1&message=" + url.QueryEscape(base64.StdEncoding.EncodeToString([]byte(letters))), "", false, badBase64},
		{"no base64", "connect=v1&encoding=proto&base64=1&message=a", "", false, badBase64},
		{"another compression", "connect=v1&encoding=proto&compression=br&message=abc", "abc", false, badCoding},
	} {
		t.Run(tc.name, func(t *testing.T) {
			c, r := getOf(t, tc.query)
			r.Header = http.Header{"Accept-Encoding": {"gzip"}, "Connect-Timeout-Ms": {"40"}, "Content-Encoding": {"br"}}
			got, err := termsOf(c, r)
			fault := ""
			if err != nil {
				fault = says(err)
			}
			if fault != tc.fault || got.gzip != tc.gzip || got.accepts != "gzip" || got.timeout != 40*time.Millisecond {
				t.Errorf("termsOf() = %+v, %q, want %+v", got, fault, tc)
			}
			if tc.fault == "" && string(got.message) != tc.message {
				t.Errorf("the message is %q, want %q", got.message, tc.message)
			}
		})
	}
}

// TestZips: a client gets messages compressed that sends them so, or that says it takes
// them, and connect-go says so in the header section of each of those answers and of no
// other.
func TestZips(t *testing.T) {
	l := NewLibrary(nil, nil)
	for _, tc := range []struct {
		// sent and accepted are the fields of the client.
		sent, accepted []string
		want           bool
	}{
		{nil, nil, false},
		{nil, []string{"gzip"}, true},
		{nil, []string{"br, gzip"}, true},
		{nil, []string{"br", "gzip"}, true},
		{nil, []string{"br gzip"}, true},
		{nil, []string{"identity,br"}, false},
		{nil, []string{"xgzip"}, false},
		{nil, []string{"GZIP"}, false},
		{[]string{"gzip"}, nil, true},
		{[]string{"gzip"}, []string{"br"}, true},
		{[]string{"identity"}, nil, false},
		{[]string{"identity"}, []string{"gzip"}, true},
	} {
		for _, media := range []string{mediaGRPC, mediaWeb, mediaConnect} {
			c, r := callOf(t, media)
			sent, accepted := codings(c.Protocol)
			r.Header[sent], r.Header[accepted] = tc.sent, tc.accepted
			got, err := termsOf(c, r)
			if err != nil || got.zips() != tc.want {
				t.Errorf("a client with %q and %q: zips() = %t, %v, want %t", tc.sent, tc.accepted, got.zips(), err, tc.want)
			}
			w := httptest.NewRecorder()
			l.write(t.Context(), w, got, &answer{stream: func(out *outlet) error { return out.open() }})
			if said := w.Header().Get(sent) == gzipCoding; said != tc.want {
				t.Errorf("a client with %q and %q: the answer in %s says that it is compressed: %t, want %t", tc.sent, tc.accepted, media, said, tc.want)
			}
		}
	}
}

// FuzzTermsOf: whatever a client says of its call, the Node understands it or has
// words for what is wrong with it, in which nothing of the client's stands. A
// message in a query is what the query has, or its base64.
func FuzzTermsOf(f *testing.F) {
	for _, s := range []struct{ query, timeout, coding, version string }{
		{"connect=v1&encoding=json&message=%7B%7D", "", "", ""},
		{"connect=v1&encoding=proto&base64=1&message=aGk%3D&compression=gzip", "1", "", ""},
		{"connect=v1&encoding=proto&base64=1&message=%zz", "-1", "br", "1"},
		{"encoding=&message=\x00", "10000000000", "gzip", "2"},
		{"", "1S", "identity", ""},
		{"", "99999999H", "GZIP", "v1"},
	} {
		f.Add(s.query, s.timeout, s.coding, s.version)
	}
	words := []string{
		codeMalformed + ": the timeout of the call is malformed",
		codeMalformed + ": the version of the Connect protocol is unknown",
		codeMalformed + ": the query has no parameter encoding",
		codeMalformed + ": the query has no parameter message",
		codeMalformed + ": the message in the query is no base64",
		codeNoProcedure + ": the compression of the call is not supported, only gzip is",
	}
	f.Fuzz(func(t *testing.T, query, timeout, coding, version string) {
		check := func(got *terms, err error) {
			t.Helper()
			if got == nil {
				t.Fatal("no terms at all")
			}
			if got.timeout < 0 || !got.timed && got.timeout != 0 {
				t.Errorf("the time of the call is %v, %t", got.timeout, got.timed)
			}
			if err != nil && !slices.Contains(words, says(err)) {
				t.Errorf("the fault says %q", says(err))
			}
		}
		for _, media := range []string{mediaGRPC, mediaWeb, mediaConnect, mediaUnary} {
			c, r := callOf(t, media)
			sent, accepted := codings(c.Protocol)
			r.Header["Grpc-Timeout"], r.Header["Connect-Timeout-Ms"] = []string{timeout}, []string{timeout}
			r.Header[sent], r.Header[accepted] = []string{coding}, []string{coding}
			r.Header["Connect-Protocol-Version"] = []string{version}
			check(termsOf(c, r))
		}
		r := &http.Request{Method: http.MethodGet, URL: &url.URL{Path: "/", RawQuery: query}, Header: http.Header{}}
		c, ok := protocol.Of(r)
		if !ok {
			return
		}
		got, err := termsOf(c, r)
		check(got, err)
		if err != nil {
			return
		}
		q := r.URL.Query()
		if q.Get("base64") != "1" {
			if string(got.message) != q.Get("message") {
				t.Errorf("the message is %q, want %q", got.message, q.Get("message"))
			}
			return
		}
		in := strings.NewReplacer("-", "+", "_", "/", "\r", "", "\n", "").Replace(strings.TrimRight(q.Get("message"), "="))
		if want, err := base64.RawStdEncoding.DecodeString(in); err != nil || string(want) != string(got.message) {
			t.Errorf("the message is %q, want %q, %v", got.message, want, err)
		}
	})
}
