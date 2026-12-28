// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package grpc_test

import (
	"io"
	"maps"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"google.golang.org/protobuf/encoding/protowire"

	"github.com/ravindu-rev/ruralz/internal/grpc/descriptor/descriptortest"
	"github.com/ravindu-rev/ruralz/internal/problem"
)

// storeProto declares the service of the tests that transcode, whose methods have
// requests of an HTTP API but for the last one.
const storeProto = `
	syntax = "proto3";
	package shop.v1;
	import "google/api/annotations.proto";
	import "google/api/httpbody.proto";
	import "google/protobuf/any.proto";
	message Item {
		string name = 1;
		int64 count = 2;
		bytes blob = 3;
		repeated string tags = 4;
		repeated Item parts = 5;
		google.protobuf.Any extra = 6;
	}
	message File {
		string name = 1;
		google.api.HttpBody content = 2;
	}
	service Store {
		rpc Get(Item) returns (Item) {
			option idempotency_level = NO_SIDE_EFFECTS;
			option (google.api.http) = {get: "/v1/items/{name}" additional_bindings {get: "/v1/stock/{name}/{count}"}};
		}
		rpc Add(Item) returns (Item) { option (google.api.http) = {post: "/v1/items" body: "*"}; }
		rpc Set(Item) returns (Item) { option (google.api.http) = {put: "/v1/items/{name}" body: "*"}; }
		rpc Drop(Item) returns (Item) { option (google.api.http) = {delete: "/v1/items/{name}"}; }
		rpc Pack(Item) returns (Item) { option (google.api.http) = {patch: "/v1/items/{name}/parts" body: "parts" response_body: "parts"}; }
		rpc Read(Item) returns (google.api.HttpBody) { option (google.api.http) = {get: "/v1/files/{name=**}"}; }
		rpc Write(File) returns (Item) { option (google.api.http) = {post: "/v1/files/{name}" body: "content"}; }
		rpc Watch(Item) returns (stream Item) { option (google.api.http) = {get: "/v1/items/{name}/events"}; }
		rpc Try(Item) returns (Item) { option (google.api.http) = {custom: {kind: "*" path: "/v1/try/{name}"}}; }
		rpc Find(Item) returns (Item) {
			option (google.api.http) = {get: "/v1/{name=shelves/*}" additional_bindings {post: "/v1/find" body: "*"}};
		}
		rpc Count(Item) returns (Item);
	}
`

// Paths of the methods of the service.
const (
	storeGet   = "/shop.v1.Store/Get"
	storeAdd   = "/shop.v1.Store/Add"
	storeSet   = "/shop.v1.Store/Set"
	storeDrop  = "/shop.v1.Store/Drop"
	storePack  = "/shop.v1.Store/Pack"
	storeRead  = "/shop.v1.Store/Read"
	storeWrite = "/shop.v1.Store/Write"
	storeWatch = "/shop.v1.Store/Watch"
	storeTry   = "/shop.v1.Store/Try"
	storeFind  = "/shop.v1.Store/Find"
	storeCount = "/shop.v1.Store/Count"
)

// storeOf returns the descriptors of the service in the source text.
func storeOf(tb testing.TB, text string) []byte {
	tb.Helper()
	return descriptortest.Compile(tb, descriptortest.Source{Name: "store.proto", Text: text})
}

// rest is the bundle of one Route, rest, that makes calls of the service of the
// requests below /v1, to one Upstream at the addresses given, with more fields of the
// Route.
func rest(tb testing.TB, more string, addresses ...string) bundle {
	tb.Helper()
	set := storeOf(tb, storeProto)
	return bundle{
		docs:  []string{upstreamDoc("shop", described(set), addresses...), restRoute("rest", "{path: {prefix: /v1}}", "shop", more)},
		files: map[string][]byte{shopFile: set},
	}
}

// restRoute returns the Route name with the match match to the Upstream upstream, with
// more fields of its spec.
func restRoute(name, match, upstream, more string) string {
	return doc("Route", name, "  match: "+match+"\n  upstreams: [{name: "+upstream+"}]\n"+more)
}

// calls is the bundle of one Route, calls, that makes requests of the API at the
// addresses given of the calls of the service, with more fields of the Route.
func calls(tb testing.TB, more string, addresses ...string) bundle {
	tb.Helper()
	set := storeOf(tb, storeProto)
	return bundle{
		docs:  []string{apiDoc("api", described(set), addresses...), restRoute("calls", "{grpc: {service: shop.v1.Store}}", "api", more)},
		files: map[string][]byte{shopFile: set},
	}
}

// apiDoc is upstreamDoc for an http Upstream.
func apiDoc(name, more string, addresses ...string) string {
	return strings.Replace(upstreamDoc(name, more, addresses...), "protocol: grpc", "protocol: http", 1)
}

// api starts an HTTP API until the test ends and returns its address.
func api(tb testing.TB, h http.HandlerFunc) string {
	tb.Helper()
	s := httptest.NewServer(h)
	tb.Cleanup(s.Close)
	return s.Listener.Addr().String()
}

// request notes the request line of r, its content type and its body.
func (n *notes) request(tb testing.TB, r *http.Request) {
	tb.Helper()
	b, err := io.ReadAll(r.Body)
	if err != nil {
		tb.Errorf("the body of %s %s breaks off: %v", r.Method, r.RequestURI, err)
	}
	n.add(r.Method+" "+r.RequestURI, r.Header.Get("Content-Type"), string(b))
}

// answers returns the handler of an API whose answers are all the same.
func answers(status int, header http.Header, body string) http.HandlerFunc {
	return func(w http.ResponseWriter, _ *http.Request) {
		maps.Copy(w.Header(), header)
		w.WriteHeader(status)
		_, _ = io.WriteString(w, body) //nolint:gosec // G705: the answer of a test's server.
	}
}

// pairs returns the wires and the protocols of clients that go together. Native gRPC
// needs HTTP/2.
func (n *node) pairs() []pair {
	var out []pair
	for _, w := range []wire{n.plain(1), n.plain(2), n.secure(3)} {
		for _, p := range every() {
			if p != nativeGRPC || w.major == 2 {
				out = append(out, pair{w, p})
			}
		}
	}
	return out
}

// pair is a protocol of clients over a version of HTTP.
type pair struct {
	w wire
	p speaks
}

// String returns the name of the pair.
func (p pair) String() string { return string(p.p) + " over " + p.w.name }

// get sends a GET of target with the fields given.
func (w wire) get(tb testing.TB, target string, fields http.Header) *answer {
	tb.Helper()
	if fields == nil {
		fields = http.Header{}
	}
	return w.send(tb, http.MethodGet, target, nil, fields)
}

// content sends a request to target whose body is text of the type media.
func (w wire) content(tb testing.TB, method, target, media, text string) *answer {
	tb.Helper()
	h := http.Header{}
	if media != "" {
		h.Set("Content-Type", media)
	}
	var body io.Reader
	if text != "" {
		body = strings.NewReader(text)
	}
	return w.send(tb, method, target, body, h)
}

// httpBody returns a google.api.HttpBody.
func httpBody(media, data string) string {
	var b []byte
	if media != "" {
		b = protowire.AppendString(protowire.AppendTag(b, 1, protowire.BytesType), media)
	}
	if data != "" {
		b = protowire.AppendString(protowire.AppendTag(b, 2, protowire.BytesType), data)
	}
	return string(b)
}

// file returns a File without a name.
func file(content string) string {
	return string(protowire.AppendString(protowire.AppendTag(nil, 2, protowire.BytesType), content))
}

// problem reads the problem document that a holds.
func (a *answer) problem(tb testing.TB) problem.Document {
	tb.Helper()
	if media := a.header.Get("Content-Type"); media != problem.ContentType {
		tb.Fatalf("the answer %+v is no problem document", a)
	}
	d, err := problem.Decode([]byte(a.body))
	if err != nil {
		tb.Fatal(err)
	}
	return d
}
