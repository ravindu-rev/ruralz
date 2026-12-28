// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package transcode_test

import (
	"bytes"
	"net/http"
	"slices"
	"strings"
	"testing"

	"github.com/ravindu-rev/ruralz/internal/grpc/transcode"
)

// replies is a service whose rules take every part of a reply as the body of
// the response.
const replies = `
	service S {
		rpc Whole(Reply) returns (Reply) { option (google.api.http) = { get: "/whole" }; }
		rpc Item(Reply) returns (Reply) { option (google.api.http) = { get: "/item" response_body: "item" }; }
		rpc Items(Reply) returns (Reply) { option (google.api.http) = { get: "/items" response_body: "items" }; }
		rpc Labels(Reply) returns (Reply) { option (google.api.http) = { get: "/labels" response_body: "labels" }; }
		rpc Name(Reply) returns (Reply) { option (google.api.http) = { get: "/name" response_body: "name" }; }
		rpc Time(Reply) returns (Reply) { option (google.api.http) = { get: "/time" response_body: "time" }; }
		rpc RawField(Reply) returns (Reply) { option (google.api.http) = { get: "/raw-field" response_body: "raw" }; }
		rpc Raw(Reply) returns (google.api.HttpBody) { option (google.api.http) = { get: "/raw" }; }
		rpc Data(Reply) returns (google.api.HttpBody) { option (google.api.http) = { get: "/data" response_body: "data" }; }
		rpc Empty(Reply) returns (google.protobuf.Empty) { option (google.api.http) = { get: "/empty" }; }
		rpc Wrapped(Reply) returns (google.protobuf.StringValue) { option (google.api.http) = { get: "/wrapped" }; }
		rpc Streams(Reply) returns (stream Reply) { option (google.api.http) = { get: "/streams" }; }
	}
	enum Color { COLOR_UNSPECIFIED = 0; RED = 1; }
	message Item { string item_id = 1; optional int32 size = 2; }
	message Reply {
		string name = 1;
		Item item = 2;
		repeated Item items = 3;
		map<string, int64> labels = 4;
		google.protobuf.Timestamp time = 5;
		google.api.HttpBody raw = 6;
		Color color = 7;
		google.protobuf.Any any = 8;
	}`

// TestResponses writes replies as responses and reads them back.
func TestResponses(t *testing.T) {
	s := newService(t, replies)
	json := []string{"application/json"}
	for _, tt := range []struct {
		name, path, reply string
		contentType       []string
		body              string
		// back is the reply that the response reads back as, when it is another
		// one: a rule with response_body leaves out all but one field.
		back string
	}{
		{
			"a message", "/whole", `name: "a" item { item_id: "b" size: 0 } color: RED labels { key: "k" value: 5 }`, json,
			`{"name":"a","item":{"itemId":"b","size":0},"labels":{"k":"5"},"color":"RED"}`, "",
		},
		{"a message without a field", "/whole", ``, json, `{}`, ""},
		{"a message with a number that is no enum value", "/whole", `color: 7`, json, `{"color":7}`, ""},
		{"an Any of a type of the set", "/whole", `any { [x/t.Item] { item_id: "a" } }`, json, `{"any":{"@type":"x/t.Item","itemId":"a"}}`, ""},
		{"an Any of another type", "/whole", `any { type_url: "x/y.Z" value: "\xff" }`, json, `{"any":{"@type":"x/y.Z","value":"/w=="}}`, ""},
		{"a field", "/item", `name: "a" item { item_id: "b" }`, json, `{"itemId":"b"}`, `item { item_id: "b" }`},
		{"a field that is not set", "/item", `name: "a"`, json, `null`, ``},
		{"a list", "/items", `items {} items { size: 5 }`, json, `[{},{"size":5}]`, ""},
		{"a list without elements", "/items", `name: "a"`, json, `[]`, ``},
		{"a map", "/labels", `labels { key: "k" value: 5 }`, json, `{"k":"5"}`, ""},
		{"a map without entries", "/labels", ``, json, `{}`, ""},
		{"a string", "/name", `name: "a\"b"`, json, `"a\"b"`, ""},
		{"a string that is not set", "/name", ``, json, `""`, ""},
		{"a time", "/time", `time { seconds: 5 }`, json, `"1970-01-01T00:00:05Z"`, ""},
		{"raw content", "/raw", `content_type: "image/png" data: "\x00\xff"`, []string{"image/png"}, "\x00\xff", ""},
		{"raw content without a type", "/raw", `data: "\x00\xff"`, []string{"application/octet-stream"}, "\x00\xff", `content_type: "application/octet-stream" data: "\x00\xff"`},
		{"raw content that is empty", "/raw", `content_type: "a/b"`, []string{"a/b"}, "", ""},
		{"no raw content", "/raw", ``, nil, "", ""},
		{"raw content with extensions", "/raw", `content_type: "a/b" extensions { type_url: "x/y" }`, []string{"a/b"}, "", `content_type: "a/b"`},
		{"raw content in a field", "/raw-field", `name: "a" raw { content_type: "image/png" data: "\x00\xff" }`, []string{"image/png"}, "\x00\xff", `raw { content_type: "image/png" data: "\x00\xff" }`},
		{"a field for raw content that is not set", "/raw-field", `name: "a"`, nil, "", ``},
		{"the bytes of raw content", "/data", `content_type: "image/png" data: "\x00\xff"`, json, `"AP8="`, `data: "\x00\xff"`},
		{"an empty message", "/empty", ``, json, `{}`, ""},
		{"a string value", "/wrapped", `value: "a"`, json, `"a"`, ""},
	} {
		t.Run(tt.name, func(t *testing.T) {
			b, _ := s.table.Find("GET", tt.path)
			typ := b.Method().Output().Name()
			res, err := writeResponse(t, s.t, b, s.wire(t, typ, tt.reply), noLimit)
			if err != nil {
				t.Fatal(err)
			}
			if res.Status != 200 || !slices.Equal(res.ContentType, tt.contentType) || string(res.Body) != tt.body {
				t.Errorf("WriteResponse(%s) = %d %q %s, want 200 %q %s", tt.reply, res.Status, res.ContentType, res.Body, tt.contentType, tt.body)
			}
			if raw := strings.HasPrefix(tt.path, "/raw"); res.Raw != raw {
				t.Errorf("WriteResponse(%s) says %t that the body is the content of a google.api.HttpBody, want %t", tt.reply, res.Raw, raw)
			}
			back := tt.back
			if back == "" && !strings.Contains(tt.name, "not set") && !strings.Contains(tt.name, "without") {
				back = tt.reply
			}
			data, status, err := readResponse(t, s.t, nil, b, res, noLimit)
			if err != nil || status != nil || !s.same(t, typ, data, back) {
				t.Errorf("ReadResponse(%s) = %s, %v, %v, want %s", res.Body, s.text(t, typ, data), status, err, back)
			}
		})
	}
}

// TestRepliesThatHaveNoResponse refuses the replies that no response has.
func TestRepliesThatHaveNoResponse(t *testing.T) {
	s := newService(t, replies)
	for _, tt := range []struct{ name, path, reply, code, want string }{
		{"a time out of range", "/whole", `time { seconds: 253402300800 }`, "RZ-UP-004", `field "time" is a google.protobuf.Timestamp outside the years 1 to 9999, or with nanoseconds that are no part of a second at byte 2`},
		{"a content type that no header has", "/raw", `content_type: "a/b\r\nx: y"`, "RZ-UP-004", `field "content_type" is no value that a header field can have at byte 2`},
	} {
		t.Run(tt.name, func(t *testing.T) {
			b, _ := s.table.Find("GET", tt.path)
			_, err := writeResponse(t, s.t, b, s.wire(t, b.Method().Output().Name(), tt.reply), noLimit)
			checkError(t, err, tt.code, tt.want)
		})
	}
	whole, _ := s.table.Find("GET", "/whole")
	_, err := writeResponse(t, s.t, whole, []byte{0x0a}, noLimit)
	checkError(t, err, "RZ-UP-004", "the message ends inside a record at byte 0")
	_, err = writeResponse(t, s.t, whole, []byte("\x0a\x05hello"), 8)
	checkError(t, err, "RZ-UP-010", `field "name" is over the limit when it is converted at byte 2`)
	raw, _ := s.table.Find("GET", "/raw")
	_, err = writeResponse(t, s.t, raw, []byte("\x12\x05hello"), 4)
	checkError(t, err, "RZ-UP-010", "the message is over the limit when it is converted at byte 0")
}

// TestResponsesToMessages reads responses that WriteResponse does not write.
func TestResponsesToMessages(t *testing.T) {
	s := newService(t, replies)
	json := []string{"application/json; charset=utf-8"}
	for _, tt := range []struct {
		name, path string
		res        transcode.Response
		reply      string
		code, want string
	}{
		{"members that the message does not declare", "/whole", transcode.Response{Status: 201, ContentType: json, Body: []byte(`{"name":"a","new":[{}],"item":{"itemId":"b","new":1},"color":"PINK"}`)}, `name: "a" item { item_id: "b" }`, "", ""},
		{"a response without content", "/whole", transcode.Response{Status: 204}, ``, "", ""},
		{"a response without content, for a field", "/items", transcode.Response{Status: 200, ContentType: json}, ``, "", ""},
		{"raw content without a type", "/raw", transcode.Response{Status: 200, Body: []byte("a")}, `data: "a"`, "", ""},
		{"JSON of another type", "/whole", transcode.Response{Status: 200, ContentType: []string{"text/html"}, Body: []byte(`{}`)}, "", "RZ-UP-004", "the response has a body without one Content-Type of a JSON media type"},
		{"JSON of two types", "/whole", transcode.Response{Status: 200, ContentType: []string{"application/json", "application/json"}, Body: []byte(`{}`)}, "", "RZ-UP-004", "the response has a body without one Content-Type of a JSON media type"},
		{"no JSON", "/whole", transcode.Response{Status: 200, ContentType: json, Body: []byte(`{`)}, "", "RZ-UP-004", "the JSON text is not strict JSON: unexpected end of input at byte 1"},
		{"another JSON value", "/whole", transcode.Response{Status: 200, ContentType: json, Body: []byte(`[]`)}, "", "RZ-UP-004", "the message is no object at byte 0"},
		{"a value that does not fit", "/item", transcode.Response{Status: 200, ContentType: json, Body: []byte(`{"size":"x"}`)}, "", "RZ-UP-004", `field "item.size" is no integer at byte 8`},
		{"raw content of two types", "/raw", transcode.Response{Status: 200, ContentType: []string{"a/b", "a/b"}}, "", "RZ-UP-004", "the body has more than one Content-Type"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			b, _ := s.table.Find("GET", tt.path)
			typ := b.Method().Output().Name()
			data, status, err := readResponse(t, s.t, []byte("before "), b, &tt.res, noLimit)
			if status != nil {
				t.Fatalf("ReadResponse() = %v, want no status", status)
			}
			if tt.want != "" {
				checkError(t, err, tt.code, tt.want)
				return
			}
			if msg, behind := bytes.CutPrefix(data, []byte("before ")); err != nil || !behind || !s.same(t, typ, msg, tt.reply) {
				t.Errorf("ReadResponse() = %q, %v, want %s", data, err, tt.reply)
			}
		})
	}
	b, _ := s.table.Find("GET", "/name")
	_, _, err := readResponse(t, s.t, nil, b, &transcode.Response{Status: 200, ContentType: json, Body: []byte(`"hello"`)}, 4)
	checkError(t, err, "RZ-UP-010", `field "name" is over the limit when it is converted at byte 0`)
}

// TestContentCodings has bodies in a content coding, which no rule takes, in
// both directions.
func TestContentCodings(t *testing.T) {
	json := []string{"application/json"}
	t.Run("requests", func(t *testing.T) {
		s := newService(t, refusing)
		for _, tt := range []struct {
			name, path  string
			contentType []string
			body        string
			code, want  string
		}{
			{"JSON", "/all/a", json, `{"n":1}`, "RZ-RT-028", "the JSON text is in a content coding"},
			{"JSON where the rule takes no body", "/none", json, `{}`, "RZ-RT-028", "the JSON text is in a content coding"},
			{"another type", "/all/a", []string{"text/plain"}, `{}`, "RZ-RT-029", "the request has a body without one Content-Type of a JSON media type"},
			{"raw content", "/raw", []string{"image/png"}, "a", "RZ-RT-029", "the body is in a content coding, which a google.api.HttpBody has no field for"},
			{"no body", "/all/a", json, "", "", ""},
			{"no raw content", "/raw", nil, "", "", ""},
		} {
			t.Run(tt.name, func(t *testing.T) {
				b, _ := s.table.Find(http.MethodPost, tt.path)
				_, err := readRequest(t, s.t, nil, b, &transcode.Request{
					Method: http.MethodPost, Path: tt.path, ContentType: tt.contentType, Body: []byte(tt.body), Coded: true,
				}, noLimit)
				if tt.want != "" {
					checkError(t, err, tt.code, tt.want)
				} else if err != nil {
					t.Error(err)
				}
			})
		}
	})
	t.Run("responses", func(t *testing.T) {
		s := newService(t, replies)
		for _, tt := range []struct{ name, path, body, want string }{
			{"JSON", "/whole", `{}`, "the JSON text is in a content coding"},
			{"raw content", "/raw", "a", "the body is in a content coding, which a google.api.HttpBody has no field for"},
			{"no body", "/whole", "", ""},
			{"no raw content", "/raw", "", ""},
		} {
			t.Run(tt.name, func(t *testing.T) {
				b, _ := s.table.Find(http.MethodGet, tt.path)
				_, _, err := readResponse(t, s.t, nil, b, &transcode.Response{Status: 200, ContentType: json, Body: []byte(tt.body), Coded: true}, noLimit)
				if tt.want != "" {
					checkError(t, err, "RZ-UP-004", tt.want)
				} else if err != nil {
					t.Error(err)
				}
			})
		}
	})
	t.Run("a status", func(t *testing.T) {
		s := newService(t, replies)
		b, _ := s.table.Find(http.MethodGet, "/whole")
		_, status, err := readResponse(t, s.t, nil, b, &transcode.Response{Status: 409, ContentType: json, Body: []byte(`{"code":6,"message":"m"}`), Coded: true}, noLimit)
		if err != nil || status == nil || status.Code != transcode.Aborted || status.Message == "m" {
			t.Errorf("ReadResponse() = %+v, %v, want the status of the HTTP status alone", status, err)
		}
	})
}

// TestRequiredFieldsOfAReply refuses a response without a field that a proto2
// message requires, with content and without.
func TestRequiredFieldsOfAReply(t *testing.T) {
	s := serviceOf(t, twoSource())
	b, _ := s.table.Find("GET", "/")
	for _, body := range []string{"", "{}"} {
		_, _, err := readResponse(t, s.t, nil, b, &transcode.Response{Status: 200, ContentType: []string{"application/json"}, Body: []byte(body)}, noLimit)
		checkError(t, err, "RZ-UP-004", `field "id" is required, and is not set`)
	}
	_, _, err := s.call(t, "GET /", "")
	checkError(t, err, "RZ-RT-029", `field "id" is required, and is not set`)
	_, data, err := s.call(t, "GET /?id=", "")
	if err != nil || !s.same(t, "t.two.Old", data, `id: ""`) {
		t.Errorf("a request with an empty id gives %x, %v", data, err)
	}
}
