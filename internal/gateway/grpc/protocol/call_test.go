// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package protocol

import (
	"cmp"
	"net/http"
	"net/url"
	"strings"
	"testing"
)

// asking returns r with the Accept fields given.
func asking(r *http.Request, accept ...string) *http.Request {
	r.Header["Accept"] = accept
	return r
}

// request returns a request over HTTP/1.1 with the method, the raw query and the
// content types given, and with the version of the Connect protocol when versioned.
func request(method, query string, versioned bool, media ...string) *http.Request {
	h := http.Header{}
	if len(media) > 0 {
		h["Content-Type"] = media
	}
	if versioned {
		h["Connect-Protocol-Version"] = []string{"1"}
	}
	return &http.Request{Method: method, URL: &url.URL{Path: "/shop.v1.Cart/Get", RawQuery: query}, ProtoMajor: 1, ProtoMinor: 1, Header: h}
}

// TestOf: the content type of a POST and the query of a GET tell which protocol a
// request of a Route for calls speaks, and in which codec. A client of gRPC-Web gets
// its answer in the form that its Accept field names, and in the form of its request
// when that names none. Where no Route for calls took the request, only what names a
// protocol of calls is one: JSON alone may be anything
// (docs/architecture/03-data-plane.md "Error response format").
func TestOf(t *testing.T) {
	const post, get = http.MethodPost, http.MethodGet
	call := func(p Protocol, codec, media string) Call { return Call{Protocol: p, Codec: codec, media: media} }
	// web returns a call of gRPC-Web that has text in the request, the answer or both.
	web := func(text, answer bool, codec, media string) Call {
		return Call{Protocol: Web, Codec: codec, Text: text, TextAnswer: answer, media: media}
	}
	inQuery := func(codec string) Call {
		return Call{Protocol: ConnectUnary, Codec: codec, Get: true, media: "application/" + codec}
	}
	old := request(post, "", false, "application/grpc")
	old.ProtoMinor = 0
	for _, tc := range []struct {
		name string
		r    *http.Request
		want Call
		// ok is what Of says and sure what Sure does.
		ok, sure bool
		// binary is what Binary returns, empty for the same as Media.
		binary string
	}{
		{"gRPC", request(post, "", false, "application/grpc"), call(GRPC, "proto", "application/grpc"), true, true, ""},
		{"gRPC over HTTP/1.0", old, Call{Protocol: GRPC, Codec: "proto", media: "application/grpc", noTrailers: true}, true, true, ""},
		{"gRPC with a codec", request(post, "", false, "application/grpc+json"), call(GRPC, "json", "application/grpc+json"), true, true, ""},
		{"gRPC with an empty codec", request(post, "", false, "application/grpc+"), call(GRPC, "proto", "application/grpc+"), true, true, ""},
		{"gRPC with a codec of its own", request(post, "", false, "application/grpc+thrift"), call(GRPC, "thrift", "application/grpc+thrift"), true, true, ""},
		{"gRPC in other letters and with a parameter", request(post, "", false, " Application/GRPC+Proto ; charset=utf-8"), call(GRPC, "proto", "application/grpc+proto"), true, true, ""},
		{"gRPC-Web", request(post, "", false, "application/grpc-web"), call(Web, "proto", "application/grpc-web"), true, true, ""},
		{"gRPC-Web with a codec", request(post, "", false, "application/grpc-web+json"), call(Web, "json", "application/grpc-web+json"), true, true, ""},
		{"gRPC-Web in text", request(post, "", false, "application/grpc-web-text"), web(true, true, "proto", "application/grpc-web-text"), true, true, "application/grpc-web"},
		{"gRPC-Web in text with a codec", request(post, "", false, "application/grpc-web-text+proto"), web(true, true, "proto", "application/grpc-web-text+proto"), true, true, "application/grpc-web+proto"},
		{"gRPC-Web in text of JSON, in other letters", request(post, "", false, "Application/gRPC-Web-Text+JSON"), web(true, true, "json", "application/grpc-web-text+json"), true, true, "application/grpc-web+json"},
		{"gRPC-Web in text that asks for text", asking(request(post, "", false, "application/grpc-web-text"), "application/grpc-web-text"), web(true, true, "proto", "application/grpc-web-text"), true, true, "application/grpc-web"},
		{"gRPC-Web in text that asks for bytes", asking(request(post, "", false, "application/grpc-web-text+proto"), "application/grpc-web+proto"), web(true, false, "proto", "application/grpc-web+proto"), true, true, ""},
		{"gRPC-Web in text that takes anything", asking(request(post, "", false, "application/grpc-web-text"), "*/*"), web(true, true, "proto", "application/grpc-web-text"), true, true, "application/grpc-web"},
		{"gRPC-Web that asks for text", asking(request(post, "", false, "application/grpc-web+proto"), "*/*", "text/plain, Application/gRPC-Web-Text+Proto;q=0.5"), web(false, true, "proto", "application/grpc-web-text+proto"), true, true, "application/grpc-web+proto"},
		{"gRPC-Web that asks for either", asking(request(post, "", false, "application/grpc-web"), "application/grpc-web-text, application/grpc-web"), web(false, true, "proto", "application/grpc-web-text"), true, true, "application/grpc-web"},
		{"gRPC-Web that asks for bytes", asking(request(post, "", false, "application/grpc-web"), "application/grpc-web, */*"), web(false, false, "proto", "application/grpc-web"), true, true, ""},
		{"gRPC that asks for the text of gRPC-Web", asking(request(post, "", false, "application/grpc"), "application/grpc-web-text"), call(GRPC, "proto", "application/grpc"), true, true, ""},
		{"Connect with envelopes", request(post, "", false, "application/connect+proto"), call(Connect, "proto", "application/connect+proto"), true, true, ""},
		{"Connect with envelopes of JSON", request(post, "", true, "application/connect+json"), call(Connect, "json", "application/connect+json"), true, true, ""},
		{"unary Connect", request(post, "", false, "application/proto"), call(ConnectUnary, "proto", "application/proto"), true, true, ""},
		{"unary Connect in JSON", request(post, "", true, "application/json; charset=utf-8"), call(ConnectUnary, "json", "application/json"), true, true, ""},
		{"JSON", request(post, "", false, "application/json"), call(ConnectUnary, "json", "application/json"), true, false, ""},
		{"unary Connect with a codec of its own", request(post, "", true, "application/x-thrift"), call(ConnectUnary, "x-thrift", "application/x-thrift"), true, true, ""},
		{"unary Connect with a suffix", request(post, "", true, "application/proto+zip"), call(ConnectUnary, "proto+zip", "application/proto+zip"), true, true, ""},
		{"another content type", request(post, "", false, "application/x-thrift"), Call{}, false, false, ""},
		{"Connect without a codec", request(post, "", false, "application/connect"), Call{}, false, false, ""},
		{"a form", request(post, "", false, "application/x-www-form-urlencoded"), Call{}, false, false, ""},
		{"text", request(post, "", true, "text/plain"), Call{}, false, false, ""},
		{"no subtype", request(post, "", true, "application/"), Call{}, false, false, ""},
		{"no content type", request(post, "", true), Call{}, false, false, ""},
		{"two content types", request(post, "", true, "application/grpc", "application/grpc"), Call{}, false, false, ""},
		{"a GET", request(get, "connect=v1&encoding=proto&base64=1&message=", false), inQuery("proto"), true, true, ""},
		{"a GET in JSON", request(get, "message=%7B%7D&encoding=js%6Fn&connect=v1", false), inQuery("json"), true, true, ""},
		{"a GET without a codec", request(get, "connect=v1&message=", false), inQuery(""), true, true, ""},
		{"a GET without a version", request(get, "encoding=proto&message=", false), inQuery("proto"), true, false, ""},
		{"a GET of another version", request(get, "connect=v2&encoding=proto&message=", false), inQuery("proto"), true, false, ""},
		{"a GET with a broken escape", request(get, "encoding=%zz&connect=v1", false), inQuery(""), true, true, ""},
		{"a GET with neither", request(get, "message=x&connected=v1", false), Call{}, false, false, ""},
		{"a GET without a query", request(get, "", true, "application/grpc"), Call{}, false, false, ""},
		{"a PUT", request(http.MethodPut, "connect=v1&encoding=proto", true, "application/grpc"), Call{}, false, false, ""},
		{"an OPTIONS", request(http.MethodOptions, "", false, "application/grpc"), Call{}, false, false, ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got, ok := Of(tc.r)
			if ok != tc.ok || ok && got != tc.want {
				t.Errorf("Of = %+v, %t, want %+v, %t", got, ok, tc.want, tc.ok)
			}
			if ok && got.Media() != tc.want.media {
				t.Errorf("Media = %q, want %q", got.Media(), tc.want.media)
			}
			if binary := cmp.Or(tc.binary, tc.want.media); ok && got.Binary() != binary {
				t.Errorf("Binary = %q, want %q", got.Binary(), binary)
			}
			got, ok = Sure(tc.r)
			if ok != tc.sure || ok && got != tc.want {
				t.Errorf("Sure = %+v, %t, want %+v, %t", got, ok, tc.want, tc.sure)
			}
		})
	}
}

// FuzzOf: whatever a client sends for a content type and a query, Sure takes nothing
// for a call that Of does not, a call has a protocol, and its answer is a header
// section that can be sent.
func FuzzOf(f *testing.F) {
	for _, s := range []struct {
		get          bool
		media, query string
	}{
		{false, "application/grpc", ""},
		{false, "application/grpc-web-text+proto", ""},
		{false, "application/connect+json", ""},
		{false, "application/json; charset=utf-8", ""},
		{false, "application/\x00;", ""},
		{true, "", "connect=v1&encoding=json&message=%7B%7D"},
		{true, "", "encoding=%0d%0aSet-Cookie:x"},
		{true, "", "%zz&=&&encoding"},
	} {
		f.Add(s.get, s.media, s.query, true)
		f.Add(s.get, s.media, s.query, false)
	}
	errs := NewErrors()
	f.Fuzz(func(t *testing.T, get bool, media, query string, versioned bool) {
		method := http.MethodPost
		if get {
			method = http.MethodGet
		}
		r := request(method, query, versioned, media)
		c, ok := Of(r)
		sure, isSure := Sure(r)
		if isSure && (!ok || sure != c) {
			t.Fatalf("Sure = %+v and Of = %+v, %t", sure, c, ok)
		}
		if !ok {
			return
		}
		if c.Protocol < GRPC || c.Protocol > ConnectUnary || c.Get != get {
			t.Fatalf("Of = %+v", c)
		}
		st := Refused(http.StatusServiceUnavailable, "RZ-RT-005", "")
		a := errs.Answer(c, &st, nil)
		if a.Status != http.StatusOK && (c.Protocol != ConnectUnary || a.Status != http.StatusServiceUnavailable) {
			t.Errorf("the answer to %+v has the status %d", c, a.Status)
		}
		for k, vs := range a.Header {
			// The content type of a POST came in a header section, so it can go out
			// in one. The codec of a GET did not, and no answer to one repeats it.
			if get && strings.ContainsAny(k+strings.Join(vs, ""), "\r\n\x00") {
				t.Errorf("the answer to %+v has the field %q: %q", c, k, vs)
			}
		}
	})
}
