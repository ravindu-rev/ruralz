// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package transcode_test

import (
	"bytes"
	"fmt"
	"slices"
	"strings"
	"testing"

	"github.com/ravindu-rev/ruralz/internal/grpc/transcode"
)

// describe writes a request as its request line, its content types and its
// body.
func describe(req *transcode.Request) string {
	s := req.Method + " " + req.Path
	if req.Query != "" {
		s += "?" + req.Query
	}
	return strings.TrimRight(s+" "+strings.Join(req.ContentType, ", ")+" "+string(req.Body), " ")
}

// TestMessagesToRequests makes requests from messages, by the first rule that
// carries them, and reads the messages back.
func TestMessagesToRequests(t *testing.T) {
	const messages = `
		message Inner { int64 id = 1; string text = 2; repeated Inner more = 3; optional string note = 4; }
		message Request {
			string name = 1;
			Inner inner = 2;
			repeated string tags = 3;
			repeated Inner list = 4;
			map<string, string> labels = 5;
			google.protobuf.Timestamp time = 6;
			google.protobuf.Any any = 7;
			bytes data = 8;
			google.api.HttpBody raw = 9;
			optional string note = 10;
			google.protobuf.Empty empty = 11;
			google.protobuf.BoolValue flag = 12;
		}`
	for _, tt := range []struct{ name, rule, message, want string }{
		{"a segment", `get: "/v1/{name}"`, `name: "a/b c?é"`, "GET /v1/a%2Fb%20c%3F%C3%A9"},
		{"several segments", `get: "/v1/{name=**}"`, `name: "a/b c?%2F"`, "GET /v1/a/b%20c%3F%252F"},
		{"no segments", `get: "/v1/{name=**}"`, ``, "GET /v1"},
		{"a verb", `get: "/v1/{name=a/*}:run"`, `name: "a/b"`, "GET /v1/a/b:run"},
		{
			"nested and repeated parameters", `get: "/v1"`, `name: "a&b" inner { id: 5 text: "é+" note: "" } tags: "x" tags: "" time { seconds: 5 } data: "\xff\xfe" flag {}`,
			"GET /v1?name=a%26b&inner.id=5&inner.text=%C3%A9%2B&inner.note=&tags=x&tags=&time=1970-01-01T00%3A00%3A05Z&data=__4%3D&flag=false",
		},
		{"a field of a message in the path, the rest in the query", `get: "/v1/{inner.id}"`, `inner { id: 5 text: "a" } name: "b"`, "GET /v1/5?name=b&inner.text=a"},
		{"a field of the body in the path", `post: "/v1/{inner.id}" body: "inner"`, `inner { id: 5 text: "a" } name: "b"`, `POST /v1/5?name=b application/json {"text":"a"}`},
		{"every other field in the body", `post: "/v1/{inner.id}" body: "*"`, `inner { id: 5 } labels { key: "k" value: "v" } list {}`, `POST /v1/5 application/json {"list":[{}],"labels":{"k":"v"}}`},
		{"no other field for the body", `post: "/v1/{name}" body: "*"`, `name: "a"`, `POST /v1/a application/json {}`},
		{"a body that is not set", `post: "/v1" body: "inner"`, `name: "a"`, "POST /v1?name=a"},
		{"a body that is a list", `put: "/v1" body: "list"`, `list { id: 1 } list {}`, `PUT /v1 application/json [{"id":"1"},{}]`},
		{"a body that is an empty list", `put: "/v1" body: "list"`, ``, `PUT /v1 application/json []`},
		{"a body that is an empty map", `put: "/v1" body: "labels"`, ``, `PUT /v1 application/json {}`},
		{"a body that is a scalar", `put: "/v1" body: "name"`, `name: "a"`, `PUT /v1 application/json "a"`},
		{"raw content", `post: "/v1" body: "raw"`, `raw { content_type: "image/png" data: "\x00\xff" } name: "a"`, "POST /v1?name=a image/png \x00\xff"},
		{"raw content without a type", `post: "/v1" body: "raw"`, `raw { data: "x" }`, "POST /v1  x"},
		{"raw content that is not set", `post: "/v1" body: "raw"`, ``, "POST /v1"},
		{"a method of its own", `custom { kind: "PURGE" path: "/v1/{name}" }`, `name: "a"`, "PURGE /v1/a"},
		{"any method", `custom { kind: "*" path: "/v1/{name}" }`, `name: "a"`, "POST /v1/a"},
		{"any method, with a body", `custom { kind: "*" path: "/v1" } body: "*"`, `name: "a"`, `POST /v1 application/json {"name":"a"}`},
		{"the first rule whose path has the value", `get: "/a/{name=x/*}" additional_bindings { get: "/b/{name=y/*}" } additional_bindings { get: "/c/{name}" }`, `name: "y/1"`, "GET /b/y/1"},
		{"a rule after one whose field is not set", `get: "/a/{note}" additional_bindings { get: "/b/{name}" }`, `name: "a"`, "GET /b/a"},
		{"a rule after one whose value is too long", `get: "/a/{name}" additional_bindings { post: "/b" body: "*" }`, `name: "` + strings.Repeat("a", 9000) + `"`, `POST /b application/json {"name":"` + strings.Repeat("a", 9000) + `"}`},
		{"a rule after one whose query lacks room for a map", `get: "/a/{name}" additional_bindings { post: "/b/{name}" body: "*" }`, `name: "a" labels { key: "k" value: "v" }`, `POST /b/a application/json {"labels":{"k":"v"}}`},
		{"a rule after one with a wildcard of its own", `get: "/a/*/{name}" additional_bindings { get: "/b/{name}" }`, `name: "a"`, "GET /b/a"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			s := newService(t, `service S { rpc Do(Request) returns (Request) { option (google.api.http) = { `+tt.rule+` }; } }`+messages)
			m := s.set.Method("t.S", "Do")
			b, req, err := writeRequest(t, s.t, m, s.wire(t, "t.Request", tt.message), noLimit)
			if err != nil {
				t.Fatal(err)
			}
			if got := describe(req); got != tt.want {
				t.Errorf("WriteRequest(%.100s) = %.300s, want %.300s", tt.message, got, tt.want)
			}
			if !strings.Contains(tt.name, "any method") {
				if found, _ := s.table.Find(req.Method, req.Path); found != b {
					t.Fatalf("the request %s is one of rule %v, want %v", describe(req), found, b)
				}
			}
			if back, err := readRequest(t, s.t, nil, b, req, noLimit); err != nil || !s.same(t, "t.Request", back, tt.message) {
				t.Errorf("%s reads back as %s, %v", describe(req), s.text(t, "t.Request", back), err)
			}
		})
	}
	for _, tt := range []struct{ name, rule, message, want string }{
		{"a field of the path that is not set", `get: "/v1/{note}"`, `name: "a"`, `field "note" is in the path of the request, and is not set`},
		{"a field of the path without a value", `get: "/v1/{name}"`, ``, `field "name" has a value that the path template of the request does not take`},
		{"a value that the template does not take", `get: "/v1/{name=a/*}"`, `name: "b/c"`, `field "name" has a value that the path template of the request does not take`},
		{"a value that no path holds", `get: "/v1/{name=**}"`, `name: "a/../b"`, `field "name" has a value that the path template of the request does not take`},
		{"a value that is too long", `get: "/v1/{name}"`, `name: "` + strings.Repeat("a", 9000) + `"`, `field "name" has a value that the path template of the request does not take`},
		{"the second of two variables", `get: "/v1/{name}/{inner.text}"`, `name: "a" inner {}`, `field "inner.text" has a value that the path template of the request does not take`},
		{"a map for the query", `get: "/v1"`, `labels { key: "k" value: "v" }`, `field "labels" is a map or a list of messages, which no query carries`},
		{"a list of messages for the query", `get: "/v1"`, `list {}`, `field "list" is a map or a list of messages, which no query carries`},
		{"a message without a field for the query", `get: "/v1"`, `empty {}`, `field "empty" is a message without a field that is set, which no query carries`},
		{"raw content with extensions", `post: "/v1" body: "raw"`, `raw { extensions {} }`, `field "raw" is a google.api.HttpBody with extensions, which no request carries at byte 2`},
		{"no rule at all, by the first whose path fits", `get: "/a/{name=x}" additional_bindings { get: "/b/{name}" } additional_bindings { get: "/c/{name}" }`, `name: "a" empty {}`, `field "empty" is a message without a field that is set, which no query carries`},
		{"no path at all, by the first", `get: "/a/{name=x}" additional_bindings { get: "/b/{note}" }`, `name: "a"`, `field "name" has a value that the path template of the request does not take`},
	} {
		t.Run(tt.name, func(t *testing.T) {
			s := newService(t, `service S { rpc Do(Request) returns (Request) { option (google.api.http) = { `+tt.rule+` }; } }`+messages)
			_, req, err := writeRequest(t, s.t, s.set.Method("t.S", "Do"), s.wire(t, "t.Request", tt.message), noLimit)
			checkError(t, err, "RZ-RT-029", tt.want)
			if req != nil {
				t.Errorf("WriteRequest() = %s beside an error", describe(req))
			}
		})
	}
}

// TestWhatARequestAsksFor: a request takes JSON, or anything where the reply is a
// google.api.HttpBody, and says of its own body whether it is memory of the message.
func TestWhatARequestAsksFor(t *testing.T) {
	s := newService(t, `
		service S {
			rpc JSON(M) returns (M) { option (google.api.http) = { post: "/json" body: "*" }; }
			rpc Upload(M) returns (M) { option (google.api.http) = { post: "/upload" body: "raw" response_body: "text" }; }
			rpc Download(M) returns (google.api.HttpBody) { option (google.api.http) = { get: "/download" }; }
			rpc Part(M) returns (M) { option (google.api.http) = { post: "/part" body: "text" response_body: "raw" }; }
		}
		message M { string text = 1; google.api.HttpBody raw = 2; }`)
	for _, tt := range []struct {
		method, message, accept string
		raw                     bool
	}{
		{"JSON", `text: "a"`, "application/json", false},
		{"Upload", `raw { data: "abc" }`, "application/json", true},
		{"Upload", ``, "application/json", false},
		{"Download", `text: "a"`, "", false},
		{"Part", `text: "a"`, "", false},
	} {
		msg := s.wire(t, "t.M", tt.message)
		_, req, err := writeRequest(t, s.t, s.set.Method("t.S", tt.method), msg, noLimit)
		if err != nil {
			t.Fatal(err)
		}
		if req.Accept != tt.accept || req.Raw != tt.raw {
			t.Errorf("the request of %s {%s} accepts %q and is raw: %t, want %q and %t", tt.method, tt.message, req.Accept, req.Raw, tt.accept, tt.raw)
		}
		if tt.raw && &req.Body[0] != &msg[bytes.Index(msg, req.Body)] {
			t.Errorf("the body of %s is a copy, and Raw says that it is memory of the message", tt.method)
		}
	}
}

// TestMessagesThatAreNone refuses what is no message, and one that has no JSON
// form or is over the limit.
func TestMessagesThatAreNone(t *testing.T) {
	s := newService(t, `
		service S {
			rpc One(Request) returns (Request) { option (google.api.http) = { post: "/one/{name}" body: "*" }; }
			rpc Two(Request) returns (Request) { option (google.api.http) = { post: "/two/{name}" body: "*" additional_bindings { get: "/three/{name}" } }; }
		}
		message Request { string name = 1; string text = 2; google.protobuf.Timestamp time = 3; }`)
	for _, method := range []string{"One", "Two"} {
		m := s.set.Method("t.S", method)
		for _, tt := range []struct {
			name, data string
			limit      int
			code, want string
		}{
			{"no message", "\x0a", noLimit, "RZ-RT-029", "the message ends inside a record at byte 0"},
			{"a string that is no UTF-8", "\x0a\x01a\x12\x01\xff", noLimit, "RZ-RT-029", `field "text" is a string that is no valid UTF-8 at byte 5`},
			{"a time out of range", "\x0a\x01a\x1a\x06\x10\xff\xff\xff\xff\x07", noLimit, "RZ-RT-029", `field "time" is a google.protobuf.Timestamp outside the years 1 to 9999, or with nanoseconds that are no part of a second at byte 5`},
			{"a message over the limit", "\x0a\x01a\x12\x05hello", 12, "RZ-RT-003", `field "text" is over the limit when it is converted at byte 5`},
		} {
			t.Run(method+" "+tt.name, func(t *testing.T) {
				_, _, err := writeRequest(t, s.t, m, []byte(tt.data), tt.limit)
				checkError(t, err, tt.code, tt.want)
			})
		}
	}
}

// TestRulesThatAreTried tries no more rules than it says, whatever a set
// declares.
func TestRulesThatAreTried(t *testing.T) {
	// The query of the first rules has no room for the map, and the last one
	// has a body.
	rules := func(n int, path string) string {
		var b strings.Builder
		fmt.Fprintf(&b, `get: "/%s0"`, path)
		for i := range n - 1 {
			fmt.Fprintf(&b, ` additional_bindings { get: "/%s%d" }`, path, i+1)
		}
		return b.String() + ` additional_bindings { post: "/last" body: "*" }`
	}
	message := `message Request { string name = 1; map<string, string> labels = 2; }`
	for _, tt := range []struct {
		name, rules, message, want string
	}{
		{"7 rules that fit before the last", rules(7, "{name}/"), `name: "a" labels { key: "k" value: "v" }`, "POST /last application/json {\"name\":\"a\",\"labels\":{\"k\":\"v\"}}"},
		{"8 rules that fit before the last", rules(8, "{name}/"), `name: "a" labels { key: "k" value: "v" }`, ""},
		{"255 rules that do not fit before the last", rules(255, "{name=x}/"), `name: "a" labels { key: "k" value: "v" }`, "POST /last application/json {\"name\":\"a\",\"labels\":{\"k\":\"v\"}}"},
		{"256 rules that do not fit before the last", rules(256, "{name=x}/"), `name: "a" labels { key: "k" value: "v" }`, ""},
	} {
		t.Run(tt.name, func(t *testing.T) {
			s := newService(t, `service S { rpc Do(Request) returns (Request) { option (google.api.http) = { `+tt.rules+` }; } }`+message)
			_, req, err := writeRequest(t, s.t, s.set.Method("t.S", "Do"), s.wire(t, "t.Request", tt.message), noLimit)
			switch {
			case tt.want == "" && err == nil:
				t.Errorf("WriteRequest() = %s, want an error", describe(req))
			case tt.want != "" && err != nil:
				t.Error(err)
			case tt.want != "" && describe(req) != tt.want:
				t.Errorf("WriteRequest() = %s, want %s", describe(req), tt.want)
			}
		})
	}
}

// TestUnknownFieldsOfARequest leaves out the records that the type does not
// declare, for which a request has no name.
func TestUnknownFieldsOfARequest(t *testing.T) {
	s := newService(t, `
		service S { rpc Do(Request) returns (Request) { option (google.api.http) = { post: "/{name}" body: "*" }; } }
		message Request { string name = 1; Request inner = 2; }`)
	data := slices.Concat([]byte("\x0a\x01a"), []byte("\x98\x06\x01"), embed(2, []byte("\x98\x06\x01")))
	_, req, err := writeRequest(t, s.t, s.set.Method("t.S", "Do"), data, noLimit)
	if err != nil || describe(req) != `POST /a application/json {"inner":{}}` {
		t.Errorf("WriteRequest() = %v, %v", req, err)
	}
}
