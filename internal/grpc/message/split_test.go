// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package message_test

import (
	"bytes"
	"errors"
	"fmt"
	"math"
	"slices"
	"strings"
	"testing"

	"google.golang.org/protobuf/encoding/protowire"
	"google.golang.org/protobuf/proto"

	"github.com/ravindu-rev/ruralz/internal/grpc/descriptor"
	"github.com/ravindu-rev/ruralz/internal/grpc/descriptor/descriptortest"
	"github.com/ravindu-rev/ruralz/internal/grpc/message"
)

// checkParts reports whether got are the parts want.
func checkParts(tb testing.TB, got *message.Parts, want message.Parts) {
	tb.Helper()
	if !slices.Equal(got.Values, want.Values) || !bytes.Equal(got.Query, want.Query) || !bytes.Equal(got.Body, want.Body) ||
		got.HasBody != want.HasBody || got.ContentType != want.ContentType {
		tb.Errorf("Split() is\n%s, want\n%s", describe(got), describe(&want))
	}
}

// describe writes the parts of a request for a message of a test.
func describe(p *message.Parts) string {
	return fmt.Sprintf("path %q, query %q, body %t %q, content type %q", p.Values, p.Query, p.HasBody, p.Body, p.ContentType)
}

// TestPathOfARequest splits messages with fields that the path binds, at every
// depth and with every presence, by a shape without a body, one whose body is
// a field, and one whose body is the rest of the message.
func TestPathOfARequest(t *testing.T) {
	s := newSchema(t)
	needs := func(content ...[]byte) []byte { return embed(1, cat(data(1, "i"), cat(content...))) }
	tests := []struct {
		name, typ string
		paths     []string
		data      []byte
		// values are those of the path. want is the error instead when a field
		// of the path is not set.
		values []string
		want   string
		// query is what a request without a body has in its query. field is a
		// field for the body, and rest is the query beside it.
		query       string
		field, rest string
		fieldBody   string
		whole       string
	}{
		{
			"at the top, set", "t.Tree",
			[]string{"name"},
			cat(data(1, "a"), varint(2, 5), embed(4, data(1, "r"))),
			[]string{"a"},
			"",
			"size=5&right.name=r", "right", "size=5", `{"name":"r"}`, `{"size":"5","right":{"name":"r"}}`,
		},
		{
			"at the top, its default without presence", "t.Tree",
			[]string{"name", "size"},
			cat(data(1, ""), varint(2, 0), embed(4, data(1, "r"))),
			[]string{"", "0"},
			"",
			"right.name=r", "right", "", `{"name":"r"}`, `{"right":{"name":"r"}}`,
		},
		{
			"at the top, missing without presence", "t.Tree",
			[]string{"size"},
			embed(4, data(1, "r")),
			[]string{"0"},
			"",
			"right.name=r", "right", "", `{"name":"r"}`, `{"right":{"name":"r"}}`,
		},
		{
			"at the top, alone and missing without presence", "t.Scalars",
			[]string{"f_bool", "f_color", "f_double", "f_bytes"},
			nil,
			[]string{"false", "COLOR_UNSPECIFIED", "0", ""},
			"",
			"", "f_string", "", `""`, `{}`,
		},
		{
			"at the top, set with presence", "t.Optionals",
			[]string{"f_int32"},
			cat(data(14, "x"), varint(3, 7)),
			[]string{"7"},
			"",
			"fString=x", "f_string", "", `"x"`, `{"fString":"x"}`,
		},
		{
			"at the top, its default with presence", "t.Optionals",
			[]string{"f_string", "f_int32"},
			cat(varint(3, 0), data(14, ""), varint(4, 0)),
			[]string{"", "0"},
			"",
			"fInt64=0", "f_int64", "", `"0"`, `{"fInt64":"0"}`,
		},
		{
			"at the top, missing with presence", "t.Optionals",
			[]string{"f_int32"},
			data(14, "x"), nil, `field "f_int32" is in the path of the request, and is not set`,
			"", "f_string", "", "", "",
		},

		{
			"one level down, set", "t.Tree",
			[]string{"left.name"},
			cat(embed(3, data(1, "a"), varint(2, 5)), data(1, "b"), embed(4, data(1, "r"))),
			[]string{"a"},
			"",
			"left.size=5&name=b&right.name=r", "right", "left.size=5&name=b", `{"name":"r"}`, `{"left":{"size":"5"},"name":"b","right":{"name":"r"}}`,
		},
		{
			"one level down, in the message that is the body", "t.Tree",
			[]string{"left.name"},
			cat(embed(3, data(1, "a"), varint(2, 5)), data(1, "b")),
			[]string{"a"},
			"",
			"left.size=5&name=b", "left", "name=b", `{"size":"5"}`, `{"left":{"size":"5"},"name":"b"}`,
		},
		{
			"one level down, and nothing else in the message", "t.Tree",
			[]string{"left.name"},
			cat(embed(3, data(1, "a")), data(1, "b")),
			[]string{"a"},
			"",
			"name=b", "left", "name=b", `{}`, `{"name":"b"}`,
		},
		{
			"one level down, its default without presence", "t.Tree",
			[]string{"left.name", "left.size"},
			embed(3, varint(2, 0), embed(4, data(1, "r"))),
			[]string{"", "0"},
			"",
			"left.right.name=r", "left", "", `{"right":{"name":"r"}}`, `{"left":{"right":{"name":"r"}}}`,
		},
		{
			"one level down, missing without presence", "t.Tree",
			[]string{"left.name"},
			embed(3, varint(2, 5)),
			[]string{""},
			"",
			"left.size=5", "left", "", `{"size":"5"}`, `{"left":{"size":"5"}}`,
		},
		{
			"one level down, its message missing", "t.Tree",
			[]string{"left.name"},
			data(1, "b"), nil, `field "left.name" is in the path of the request, and is not set`,
			"", "left", "", "", "",
		},
		{
			"one level down, set with presence", "t.two.Needs",
			[]string{"old.size"},
			needs(varint(2, 7)),
			[]string{"7"},
			"",
			"old.id=i", "old", "", `{"id":"i"}`, `{"old":{"id":"i"}}`,
		},
		{
			"one level down, its default with presence", "t.two.Needs",
			[]string{"old.size"},
			needs(varint(2, 0)),
			[]string{"0"},
			"",
			"old.id=i", "old", "", `{"id":"i"}`, `{"old":{"id":"i"}}`,
		},
		{
			"one level down, missing with presence", "t.two.Needs",
			[]string{"old.size"},
			needs(), nil, `field "old.size" is in the path of the request, and is not set`,
			"", "old", "", "", "",
		},
		{
			"one level down in a group", "t.two.Needs",
			[]string{"old.box.label"},
			needs(group(3, data(1, "l"), embed(2, data(1, "j")))),
			[]string{"l"},
			"",
			"old.id=i&old.box.inner.id=j", "old", "", `{"id":"i","box":{"inner":{"id":"j"}}}`, `{"old":{"id":"i","box":{"inner":{"id":"j"}}}}`,
		},
		{
			"one level down, the message in two pieces", "t.Tree",
			[]string{"left.name"},
			cat(embed(3, data(1, "a"), varint(2, 5)), data(1, "b"), embed(3, data(1, "c"))),
			[]string{"c"},
			"",
			"left.size=5&name=b", "left", "name=b", `{"size":"5"}`, `{"left":{"size":"5"},"name":"b"}`,
		},

		{
			"three levels down, beside others of each level", "t.Tree",
			[]string{"left.right.left.name", "left.right.size", "name"},
			cat(embed(3, varint(2, 1), embed(4, varint(2, 2), data(1, "x"), embed(3, data(1, "deep"), varint(2, 3)))), data(1, "top"), varint(2, 4)),
			[]string{"deep", "2", "top"},
			"",
			"left.size=1&left.right.name=x&left.right.left.size=3&size=4", "left", "size=4", `{"size":"1","right":{"name":"x","left":{"size":"3"}}}`,
			`{"left":{"size":"1","right":{"name":"x","left":{"size":"3"}}},"size":"4"}`,
		},
		{
			"three levels down, and nothing else on the way", "t.Tree",
			[]string{"left.right.left.name"},
			embed(3, embed(4, embed(3, data(1, "deep")))),
			[]string{"deep"},
			"",
			"", "left", "", `{}`, `{}`,
		},
		{
			"three levels down, one message on the way missing", "t.Tree",
			[]string{"left.right.left.name"},
			embed(3, embed(4, data(1, "x"))), nil, `field "left.right.left.name" is in the path of the request, and is not set`,
			"", "left", "", "", "",
		},

		{
			"a field of a oneof, set", "t.Choice",
			[]string{"text"},
			cat(data(1, "a"), data(8, "o")),
			[]string{"a"},
			"",
			"other=o", "other", "", `"o"`, `{"other":"o"}`,
		},
		{
			"a field of a oneof, set to its default", "t.Choice",
			[]string{"number"},
			cat(varint(2, 0), data(8, "o")),
			[]string{"0"},
			"",
			"other=o", "other", "", `"o"`, `{"other":"o"}`,
		},
		{
			"a field of a oneof, missing", "t.Choice",
			[]string{"text"},
			data(8, "o"), nil, `field "text" is in the path of the request, and is not set`,
			"", "other", "", "", "",
		},
		{
			"a field of a oneof that another one replaced", "t.Choice",
			[]string{"text"},
			cat(data(1, "a"), varint(2, 5)), nil, `field "text" is in the path of the request, and is not set`,
			"", "other", "", "", "",
		},
		{
			"a field of a message in a oneof", "t.Choice",
			[]string{"tree.name", "first"},
			cat(embed(3, data(1, "a"), varint(2, 5)), data(9, "f")),
			[]string{"a", "f"},
			"",
			"tree.size=5", "tree", "", `{"size":"5"}`, `{"tree":{"size":"5"}}`,
		},
		{
			"the value of a wrapper", "t.Known",
			[]string{"w_string.value"},
			cat(embed(17, data(1, "a")), embed(2, varint(1, 1))),
			[]string{"a"},
			"",
			"time=1970-01-01T00%3A00%3A01Z", "time", "", `"1970-01-01T00:00:01Z"`, `{"time":"1970-01-01T00:00:01Z"}`,
		},
		{
			"every field of a time", "t.Known",
			[]string{"time.nanos", "time.seconds"},
			cat(embed(2, varint(1, 1), varint(2, 5)), embed(17, data(1, "a"))),
			[]string{"5", "1"},
			"",
			"wString=a", "w_string", "", `"a"`, `{"wString":"a"}`,
		},
		{
			"a field of a time whose other one is its default", "t.Known",
			[]string{"time.nanos"},
			cat(embed(2, varint(1, 0), varint(2, 5)), embed(17, data(1, "a"))),
			[]string{"5"},
			"",
			"wString=a", "w_string", "", `"a"`, `{"wString":"a"}`,
		},
		{
			"the type of an Any without a value", "t.Known",
			[]string{"any.type_url"},
			cat(embed(1, data(1, "x/y")), embed(17, data(1, "a"))),
			[]string{"x/y"},
			"",
			"wString=a", "w_string", "", `"a"`, `{"wString":"a"}`,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			for _, body := range []string{"", tt.field, "*"} {
				want := message.Parts{Values: tt.values, Query: []byte(tt.query)}
				switch body {
				case "":
				case "*":
					want.Query, want.Body, want.HasBody = nil, []byte(tt.whole), true
				default:
					want.Query, want.Body, want.HasBody = []byte(tt.rest), []byte(tt.fieldBody), true
				}
				shape := newShape(t, s, tt.typ, tt.paths, body)
				got, err := split(t, s.codec, shape, tt.data, noLimit)
				switch {
				case tt.want != "":
					checkError(t, err, message.NoRequest, tt.want)
				case err != nil:
					t.Errorf("Split() with the body %q = %v", body, err)
				default:
					checkParts(t, got, want)
				}
				values := pathValues(t, s, shape, tt.data)
				if tt.want == "" && !slices.Equal(values, tt.values) || tt.want != "" && values != nil {
					t.Errorf("PathValues() with the body %q = %q, want %q", body, values, tt.values)
				}
			}
		})
	}
}

// pathValues returns the values of the fields that the path of a request
// binds, or nil when the message lacks one of them.
func pathValues(tb testing.TB, s *schema, shape *message.Shape, data []byte) []string {
	tb.Helper()
	values, err := boundValues(tb, s.codec, shape, data, noLimit, noLimit)
	if err != nil {
		tb.Fatalf("PathValues(%x) = %v", data, err)
	}
	texts := make([]string, len(values))
	for i, v := range values {
		if v.Long || (!v.Set && v.Text != "") {
			tb.Errorf("PathValues(%x) has the value %+v", data, v)
		}
		if !v.Set {
			return nil
		}
		texts[i] = v.Text
	}
	return texts
}

// TestPathValuesThatAreTooLong leaves out the values that no path holds,
// however long they are.
func TestPathValuesThatAreTooLong(t *testing.T) {
	s := newSchema(t)
	shape := newShape(t, s, "t.Scalars", []string{"f_string", "f_bytes", "f_int32", "f_int64"}, "")
	value := func(n int, long bool) message.PathValue {
		if long {
			return message.PathValue{Set: true, Long: true}
		}
		return message.PathValue{Text: strings.Repeat("a", n), Set: true}
	}
	for _, tt := range []struct {
		name          string
		text, bytes   int
		longest       int
		wantText      message.PathValue
		wantBytesLong bool
	}{
		{"as long as one may be", 8, 6, 8, value(8, false), false},
		{"a string of one byte more", 9, 6, 8, value(0, true), false},
		{"bytes whose text has more", 8, 7, 8, value(8, false), true},
		{"a long string", 1 << 20, 6, 8, value(0, true), false},
	} {
		t.Run(tt.name, func(t *testing.T) {
			data := cat(data(14, strings.Repeat("a", tt.text)), data(15, strings.Repeat("\x00", tt.bytes)), varint(3, 7))
			got, err := boundValues(t, s.codec, shape, data, tt.longest, 64)
			if err != nil {
				t.Fatal(err)
			}
			wantBytes := message.PathValue{Text: strings.Repeat("A", 8), Set: true}
			if tt.wantBytesLong {
				wantBytes = value(0, true)
			}
			want := []message.PathValue{tt.wantText, wantBytes, {Text: "7", Set: true}, {Text: "0", Set: true}}
			if !slices.Equal(got, want) {
				t.Errorf("PathValues() = %+v, want %+v", got, want)
			}
		})
	}
	t.Run("no message", func(t *testing.T) {
		_, err := boundValues(t, s.codec, shape, []byte{0x08}, 8, 64)
		checkError(t, err, message.NotMessage, "the message ends inside a record at byte 0")
	})
	t.Run("a shape without a path", func(t *testing.T) {
		if got, err := boundValues(t, s.codec, newShape(t, s, "t.Scalars", nil, "*"), data(14, "a"), 8, 64); err != nil || len(got) > 0 {
			t.Errorf("PathValues() = %+v, %v, want nothing", got, err)
		}
	})
}

// TestShapesThatCannotBe refuses the shapes that no rule has.
func TestShapesThatCannotBe(t *testing.T) {
	s := newSchema(t)
	tree, known, body := s.message(t, "t.Tree"), s.message(t, "t.Known"), s.message(t, "google.api.HttpBody")
	field := func(m *descriptor.Message, name string) *descriptor.Field { return m.ByName(name) }
	name, left, nodes := field(tree, "name"), field(tree, "left"), field(tree, "nodes")
	type paths = [][]*descriptor.Field
	for _, tt := range []struct {
		name  string
		m     *descriptor.Message
		paths paths
		whole bool
		body  *descriptor.Field
		want  string
	}{
		{"a path without a field", tree, paths{{name}, {}}, false, nil, `path 2 leads to no field`},
		{"a field of another message", tree, paths{{field(known, "null")}}, false, nil, `path 1 leads to no field at "null"`},
		{"a field after a scalar", tree, paths{{name, name}}, false, nil, `path 1 leads to "name", which is no single value`},
		{"a message", tree, paths{{left}}, false, nil, `path 1 leads to "left", which is no single value`},
		{"a list", tree, paths{{nodes, name}}, false, nil, `path 1 leads to "nodes", which is no single value`},
		{"a field twice", tree, paths{{left, name}, {name}, {left, name}}, false, nil, `the paths 1 and 3 lead to one field`},
		{"a body of another message", tree, nil, false, field(known, "null"), `the body "null" is no field of message "t.Tree"`},
		{"a body that is in the path", tree, paths{{name}}, false, name, `the field "name" is both in the path and the body`},
		{"an HTTP body with a field in the path", body, paths{{field(body, "content_type")}}, true, nil, `the body is a google.api.HttpBody, and has fields in the path`},
		{"a field that is an HTTP body with a field in the path", known, paths{{field(known, "body"), field(body, "content_type")}}, false, field(known, "body"), `the body is a google.api.HttpBody, and has fields in the path`},
	} {
		t.Run(tt.name, func(t *testing.T) {
			if shape, err := message.NewShape(tt.m, tt.paths, tt.whole, tt.body); err == nil || err.Error() != tt.want {
				t.Errorf("NewShape() = %v, %v, want the error %q", shape, err, tt.want)
			}
		})
	}
}

// TestHTTPBodyInARequest splits messages whose body is a google.api.HttpBody.
func TestHTTPBodyInARequest(t *testing.T) {
	s := newSchema(t)
	const binary = "\x00\xff{"
	content := cat(data(1, "a/b"), data(2, binary))
	tests := []struct {
		name, typ string
		paths     []string
		body      string
		data      []byte
		want      message.Parts
	}{
		{"the whole message", "google.api.HttpBody", nil, "*", content, message.Parts{Body: []byte(binary), HasBody: true, ContentType: "a/b"}},
		{"the whole message, empty", "google.api.HttpBody", nil, "*", nil, message.Parts{HasBody: true}},
		{"a field", "t.Known", nil, "body", cat(embed(17, data(1, "x")), embed(19, content)), message.Parts{Query: []byte("wString=x"), Body: []byte(binary), HasBody: true, ContentType: "a/b"}},
		{"a field in two pieces", "t.Known", nil, "body", cat(embed(19, data(1, "a/b")), embed(17, data(1, "x")), embed(19, data(2, binary))), message.Parts{Query: []byte("wString=x"), Body: []byte(binary), HasBody: true, ContentType: "a/b"}},
		{
			"a field beside the path", "t.Known",
			[]string{"w_string.value", "span.seconds"},
			"body", cat(embed(3, varint(1, 5), varint(2, 6)), embed(17, data(1, "x")), embed(19, content)),
			message.Parts{Values: []string{"x", "5"}, Query: []byte("span.nanos=6"), Body: []byte(binary), HasBody: true, ContentType: "a/b"},
		},
		{"a field that is not set", "t.Known", []string{"w_string.value"}, "body", embed(17, data(1, "x")), message.Parts{Values: []string{"x"}}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got, err := split(t, s.codec, newShape(t, s, tt.typ, tt.paths, tt.body), tt.data, noLimit)
			if err != nil {
				t.Fatal(err)
			}
			checkParts(t, got, tt.want)
		})
	}
}

func TestRawBody(t *testing.T) {
	s := newSchema(t)
	const binary = "\x00\xff{"
	content := cat(data(1, "a/b"), data(2, binary), embed(3, data(1, "x/y")))
	for _, tt := range []struct {
		name, typ, field  string
		data              []byte
		contentType, body string
	}{
		{"the whole message", "google.api.HttpBody", "", content, "a/b", binary},
		{"the whole message, empty", "google.api.HttpBody", "", nil, "", ""},
		{"a field", "t.Known", "body", cat(embed(17, data(1, "x")), embed(19, content)), "a/b", binary},
		{"a field in two pieces", "t.Known", "body", cat(embed(19, data(1, "a/b"), data(2, "x")), embed(17), embed(19, data(2, binary))), "a/b", binary},
		{"a field that is not set", "t.Known", "body", embed(17, data(1, "x")), "", ""},
		{"a member of a oneof", "t.Answer", "raw", cat(data(2, "x"), embed(1, content)), "a/b", binary},
		{"a member of a oneof that another one took", "t.Answer", "raw", cat(embed(1, content), data(2, "x")), "", ""},
		{"a member of a oneof that comes again", "t.Answer", "raw", cat(embed(1, data(1, "x")), data(2, "x"), embed(1, data(2, binary))), "", binary},
	} {
		t.Run(tt.name, func(t *testing.T) {
			m := s.message(t, tt.typ)
			contentType, body, err := rawBody(t, s.codec, m, m.ByName(tt.field), tt.data, noLimit)
			if err != nil || contentType != tt.contentType || string(body) != tt.body {
				t.Errorf("RawBody() = %q, %q, %v, want %q, %q", contentType, body, err, tt.contentType, tt.body)
			}
		})
	}
	known := s.message(t, "t.Known")
	_, _, err := rawBody(t, s.codec, known, known.ByName("body"), embed(19, data(1, "a/b\n")), noLimit)
	checkError(t, err, message.NoJSON, `field "body.content_type" is no value that a header field can have at byte 5`)
	_, _, err = rawBody(t, s.codec, known, known.ByName("body"), embed(19, []byte{0x0a}), noLimit)
	checkError(t, err, message.NotMessage, `field "body" ends inside a record at byte 3`)
}

func TestRequestOfAMessage(t *testing.T) {
	s := newSchema(t)
	tests := []struct {
		name, typ, body string
		data            []byte
		want            message.Parts
	}{
		{"nothing", "t.Tree", "", nil, message.Parts{}},
		{"text", "t.Tree", "", cat(data(1, "a&b=c d+é"), varint(2, -5), embed(3, data(1, "x"), embed(4, varint(2, 1)))), message.Parts{Query: []byte("name=a%26b%3Dc%20d%2B%C3%A9&size=-5&left.name=x&left.right.size=1")}},
		{
			"scalars", "t.Scalars", "", cat(fixed64(1, math.Float64bits(math.NaN())), fixed32(2, math.Float32bits(0.1)), varint(5, 7), varint(7, 1), fixed32(9, 8), fixed64(12, math.MaxUint64), varint(13, 1), data(15, "\xff"), varint(16, 1), data(17, "x")),
			message.Parts{Query: []byte("fDouble=NaN&fFloat=0.1&fUint32=7&fSint32=-1&fFixed32=8&fSfixed64=-1&fBool=true&fBytes=_w%3D%3D&fColor=RED&other-name=x")},
		},
		{"defaults without presence", "t.Scalars", "", cat(varint(3, 0), data(14, ""), varint(16, 0), varint(4, 1)), message.Parts{Query: []byte("fInt64=1")}},
		{"defaults with presence", "t.Optionals", "", cat(varint(3, 0), data(14, ""), varint(16, 0), varint(17, 0)), message.Parts{Query: []byte("fInt32=0&fString=&fColor=COLOR_UNSPECIFIED&fNull=NULL_VALUE")}},
		{"a value that the enum does not declare", "t.Scalars", "", varint(16, 9), message.Parts{Query: []byte("fColor=9")}},
		{
			"lists", "t.Lists", "", cat(data(3, "\x01\x02"), varint(17, 3), data(17, "\x04\x05"), data(14, ""), data(14, "b"), data(16, "\x01\x09"), data(1, "")),
			message.Parts{Query: []byte("fInt32=1&fInt32=2&loose=3&loose=4&loose=5&fString=&fString=b&fColor=RED&fColor=9")},
		},
		{
			"times and wrappers", "t.Known", "", cat(embed(2, varint(1, 1)), embed(3, varint(2, 5_000_000)), embed(4, data(1, "a_b"), data(1, "c")), embed(14, varint(1, 5)), embed(14), embed(17), embed(18, data(1, "x"))),
			message.Parts{Query: []byte("time=1970-01-01T00%3A00%3A01Z&span=0.005s&mask=aB%2Cc&wInt32=5&wString=&wBytes=eA%3D%3D")},
		},
		{"an Any and a value by their fields", "t.Known", "", cat(embed(1, data(1, "x/y"), data(2, "\x01")), embed(6, data(3, "v"))), message.Parts{Query: []byte("any.typeUrl=x%2Fy&any.value=AQ%3D%3D&value.stringValue=v")}},
		{"a group and extensions", "t.two.Old", "", cat(data(1, "a"), group(3, data(1, "l")), data(100, "n"), varint(101, 1), varint(101, 2)), message.Parts{Query: []byte("id=a&box.label=l&%5Bt.two.note%5D=n&%5Bt.two.marks%5D=1&%5Bt.two.marks%5D=2")}},
		{"the last fields of the oneofs", "t.Choice", "", cat(data(1, "a"), varint(2, 5), data(9, "f"), data(10, "")), message.Parts{Query: []byte("number=5&second=")}},
		{"a message in pieces", "t.Tree", "", cat(embed(3, data(1, "a")), embed(3, varint(2, 1))), message.Parts{Query: []byte("left.name=a&left.size=1")}},
		{"what the type does not declare", "t.Tree", "", cat(data(1, "a"), varint(99, 1)), message.Parts{Query: []byte("name=a")}},
		{"JSON names that a query reads otherwise", "t.Odd", "", cat(data(1, "a"), data(2, "b"), embed(6, data(2, "c"))), message.Parts{Query: []byte("dotted=a&bracket=b&inner.bracket=c")}},

		{"a body of every field", "t.Tree", "*", cat(data(1, "a"), varint(2, 5), embed(3)), message.Parts{Body: []byte(`{"name":"a","size":"5","left":{}}`), HasBody: true}},
		{"a body of nothing", "t.Tree", "*", nil, message.Parts{Body: []byte(`{}`), HasBody: true}},
		{"a body with presence that is not set", "t.Tree", "left", data(1, "a"), message.Parts{Query: []byte("name=a")}},
		{"a body that is a list", "t.Tree", "nodes", cat(embed(5, data(1, "a")), embed(5)), message.Parts{Body: []byte(`[{"name":"a"},{}]`), HasBody: true}},
		{"a body that is a list of nothing", "t.Tree", "nodes", data(1, "a"), message.Parts{Query: []byte("name=a"), Body: []byte(`[]`), HasBody: true}},
		{"a body that is a packed list of nothing", "t.Lists", "f_int32", data(3, ""), message.Parts{Body: []byte(`[]`), HasBody: true}},
		{"a body that is a map of nothing", "t.Tree", "named", nil, message.Parts{Body: []byte(`{}`), HasBody: true}},
		{"a body that is a scalar", "t.Tree", "name", data(1, "a"), message.Parts{Body: []byte(`"a"`), HasBody: true}},
		{"a body that is the default of a scalar", "t.Tree", "size", cat(varint(2, 0), data(1, "a")), message.Parts{Query: []byte("name=a"), Body: []byte(`"0"`), HasBody: true}},
		{"a body that is a scalar which is not set", "t.Tree", "size", data(1, "a"), message.Parts{Query: []byte("name=a"), Body: []byte(`"0"`), HasBody: true}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got, err := split(t, s.codec, newShape(t, s, tt.typ, nil, tt.body), tt.data, noLimit)
			if err != nil {
				t.Fatal(err)
			}
			checkParts(t, got, tt.want)
		})
	}
}

func TestMessageWithoutARequest(t *testing.T) {
	s := newSchema(t)
	tests := []struct {
		name, typ string
		paths     []string
		body      string
		data      []byte
		kind      message.Kind
		want      string
	}{
		{"a map in the query", "t.Tree", nil, "", embed(3, embed(6, data(1, "a"))), message.NoRequest, `field "left.named" is a map or a list of messages, which no query carries`},
		{"a list of messages in the query", "t.Tree", nil, "", embed(5), message.NoRequest, `field "nodes" is a map or a list of messages, which no query carries`},
		{"a list of times in the query", "t.Lists", nil, "", embed(19), message.NoRequest, `field "f_time" is a map or a list of messages, which no query carries`},
		{"an empty message in the query", "t.Tree", nil, "", cat(data(1, "a"), embed(3, embed(4))), message.NoRequest, `field "left.right" is a message without a field that is set, which no query carries`},
		{"a message of defaults in the query", "t.Tree", nil, "", embed(3, data(1, "")), message.NoRequest, `field "left" is a message without a field that is set, which no query carries`},
		{"an empty message in the query beside the path", "t.Tree", []string{"left.name"}, "", embed(3, data(1, "a"), embed(4)), message.NoRequest, `field "left.right" is a message without a field that is set, which no query carries`},
		{"a field without a name for the query", "t.Odd", nil, "", embed(6, data(3, "a")), message.NoRequest, `field "inner.hidden" has no name that a query can carry`},
		{"a struct in the query", "t.Known", nil, "", embed(5, embed(1, data(1, "a"))), message.NoRequest, `field "object.fields" is a map or a list of messages, which no query carries`},
		{"a query over 64 levels", "t.Tree", nil, "", deep(65, 3, data(1, "a")), message.NoRequest, `field "left.left.left.left.left.left.....left.left.left.left.left.left" nests deeper than the 64 levels of a JSON text`},
		{"a time that is in the path in part", "t.Known", []string{"time.seconds"}, "*", embed(2, varint(1, 1), varint(2, 5)), message.NoRequest, `field "time" is in the path in part, and its JSON form has no parts at byte 2`},
		{"an HTTP body with extensions", "google.api.HttpBody", nil, "*", cat(data(1, "a/b"), embed(3)), message.NoRequest, `the message is a google.api.HttpBody with extensions, which no request carries at byte 0`},
		{"an HTTP body whose type is no UTF-8", "google.api.HttpBody", nil, "*", data(1, "a/\xff"), message.NoJSON, `field "content_type" is no value that a header field can have at byte 2`},
		{"an HTTP body whose type ends its header field", "t.Known", nil, "body", embed(19, data(1, "a/b\r\nX: y")), message.NoJSON, `field "body.content_type" is no value that a header field can have at byte 5`},
		{"a string that is no UTF-8 in the path", "t.Tree", []string{"name"}, "", data(1, "\xff"), message.NoJSON, `field "name" is a string that is no valid UTF-8 at byte 2`},
		{"a string that is no UTF-8 in the query", "t.Tree", nil, "", data(1, "\xff"), message.NoJSON, `field "name" is a string that is no valid UTF-8 at byte 2`},
		{"a time that has no text in the query", "t.Known", nil, "", embed(2, varint(2, -1)), message.NoJSON, `field "time" is a google.protobuf.Timestamp outside the years 1 to 9999, or with nanoseconds that are no part of a second at byte 2`},
		{"no message", "t.Tree", nil, "", []byte("\x0a"), message.NotMessage, `the message ends inside a record at byte 0`},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			_, err := split(t, s.codec, newShape(t, s, tt.typ, tt.paths, tt.body), tt.data, noLimit)
			checkError(t, err, tt.kind, tt.want)
		})
	}
}

// deep returns content inside n messages, each the field f of the one around
// it.
func deep(n int, f protowire.Number, content []byte) []byte {
	for range n {
		content = embed(f, content)
	}
	return content
}

// TestLimitOfTheParts gives the parts of a request exactly the bytes they
// need, and one less.
func TestLimitOfTheParts(t *testing.T) {
	s := newSchema(t)
	for _, tt := range []struct {
		name, typ string
		paths     []string
		body      string
		data      []byte
	}{
		{"a path", "t.Tree", []string{"name"}, "", data(1, "abc")},
		{"a path of defaults", "t.Tree", []string{"size"}, "", nil},
		{"a query", "t.Tree", nil, "", cat(data(1, "a b"), varint(2, 5))},
		{"a list in the query", "t.Lists", nil, "", data(3, "\x01\x02")},
		{"a time in the query", "t.Known", nil, "", embed(2)},
		{"a body", "t.Tree", nil, "*", data(1, "abc")},
		{"a path, a query and a body", "t.Tree", []string{"name"}, "left", cat(data(1, "abc"), varint(2, 5), embed(3))},
		{"an HTTP body", "google.api.HttpBody", nil, "*", cat(data(1, "a/b"), data(2, "abc"))},
	} {
		t.Run(tt.name, func(t *testing.T) {
			shape := newShape(t, s, tt.typ, tt.paths, tt.body)
			parts, err := split(t, s.codec, shape, tt.data, noLimit)
			if err != nil {
				t.Fatal(err)
			}
			n := len(strings.Join(parts.Values, "")) + len(parts.Query) + len(parts.Body) + len(parts.ContentType)
			if _, err := split(t, s.codec, shape, tt.data, n); err != nil {
				t.Errorf("with a limit of %d bytes: %v", n, err)
			}
			if n == 1 {
				// A limit of nothing is none.
				return
			}
			var e *message.Error
			if _, err := split(t, s.codec, shape, tt.data, n-1); !errors.As(err, &e) || e.Kind != message.TooLarge {
				t.Errorf("with a limit of %d bytes: %v, want an error that it is too large", n-1, err)
			}
		})
	}
}

// TestLongestQuery makes queries of exactly MaxQuery bytes, and of one more.
func TestLongestQuery(t *testing.T) {
	s := newSchema(t)
	// Each element of the list takes "fString=" and a separator but for the
	// last one, which has as much text as makes up the rest.
	const each = len("fString=&")
	elements := message.MaxQuery / each
	list := func(more int) []byte {
		last := strings.Repeat("a", message.MaxQuery-(elements*each-1)+more)
		return cat(times(elements-1, func(int) []byte { return data(14, "") }), data(14, last))
	}
	name := func(more int) []byte { return data(1, strings.Repeat("a", message.MaxQuery-len("name=")+more)) }
	escapes := func(more int) []byte {
		// Of the 65,531 bytes that the name leaves, 65,529 are escapes.
		return data(1, strings.Repeat("%", 21_843)+strings.Repeat("a", 2+more))
	}
	for _, tt := range []struct {
		name, typ string
		data      func(more int) []byte
		want      string
	}{
		{"one value", "t.Tree", name, `field "name" takes the query of the request over 65536 bytes at byte 4`},
		{"a value of escapes", "t.Tree", escapes, `field "name" takes the query of the request over 65536 bytes at byte 4`},
		{"many elements", "t.Lists", list, `field "f_string" takes the query of the request over 65536 bytes at byte 14562`},
	} {
		t.Run(tt.name, func(t *testing.T) {
			shape := newShape(t, s, tt.typ, nil, "")
			parts, err := split(t, s.codec, shape, tt.data(0), noLimit)
			if err != nil {
				t.Fatal(err)
			}
			if len(parts.Query) != message.MaxQuery {
				t.Errorf("the query has %d bytes, want %d", len(parts.Query), message.MaxQuery)
			}
			_, err = split(t, s.codec, shape, tt.data(1), noLimit)
			checkError(t, err, message.NoRequest, tt.want)
		})
	}
}

// TestPathsInAnyOrder binds the fields of a message to a path in every order,
// where the oneofs of the message lie in another order than their fields. A
// field of a oneof is not set when another one of it comes later.
func TestPathsInAnyOrder(t *testing.T) {
	files := descriptortest.Files(t, descriptortest.Source{Name: "a.proto", Text: `
		syntax = "proto3";
		package t;
		message M {
			oneof one { string a = 1; string b = 2; }
			oneof two { string c = 3; string d = 4; }
			oneof three { string e = 5; string f = 6; }
			string g = 7;
		}`})
	// The fields of one lie in the last oneof of the message, and those of three
	// in the first one.
	fields := files.GetFile()[len(files.GetFile())-1].GetMessageType()[0].GetField()
	for i, oneof := range []int32{2, 2, 1, 1, 0, 0} {
		fields[i].OneofIndex = proto.Int32(oneof)
	}
	set, err := descriptor.Parse(t.Context(), descriptortest.Encode(t, files), descriptor.DefaultLimits())
	if err != nil {
		t.Fatal(err)
	}
	s := &schema{set: set, codec: message.NewCodec(set)}
	type binding struct {
		name string
		want message.PathValue
	}
	// b and f take the place of a and e, and c the place of d.
	content := cat(data(1, "a"), data(2, "b"), data(4, "d"), data(3, "c"), data(5, "e"), data(6, "f"), data(7, "g"))
	bindings := []binding{
		{"a", message.PathValue{}},
		{"c", message.PathValue{Text: "c", Set: true}},
		{"e", message.PathValue{}},
		{"g", message.PathValue{Text: "g", Set: true}},
	}
	for order := range 4 * 3 * 2 {
		var names []string
		var want []message.PathValue
		for rest := slices.Clone(bindings); len(rest) > 0; {
			i := order % len(rest)
			order /= len(rest)
			names, want = append(names, rest[i].name), append(want, rest[i].want)
			rest = slices.Delete(rest, i, i+1)
		}
		got, err := boundValues(t, s.codec, newShape(t, s, "t.M", names, ""), content, 16, noLimit)
		if err != nil || !slices.Equal(got, want) {
			t.Errorf("PathValues() of the paths %q = %+v, %v, want %+v", names, got, err, want)
		}
	}
}

// TestManyPathValues binds more fields to a path than there is room for beside
// the first 64 KiB, whether the message holds them or not.
func TestManyPathValues(t *testing.T) {
	const n = 1 << 13
	var text strings.Builder
	text.WriteString(`syntax = "proto3"; package t; message M {`)
	names := make([]string, n)
	for i := range n {
		names[n-1-i] = fmt.Sprintf("f%d", i+1)
		fmt.Fprintf(&text, "optional string f%d = %d;", i+1, i+1)
	}
	text.WriteString("}")
	set := descriptortest.Parse(t, descriptortest.Source{Name: "a.proto", Text: text.String()})
	s := &schema{set: set, codec: message.NewCodec(set)}
	shape := newShape(t, s, "t.M", names, "")
	content := cat(data(1, "one"), data(n, "last"))
	values, err := boundValues(t, s.codec, shape, content, 16, noLimit)
	if err != nil {
		t.Fatal(err)
	}
	for i, v := range values {
		want := message.PathValue{}
		switch i {
		case 0:
			want = message.PathValue{Text: "last", Set: true}
		case n - 1:
			want = message.PathValue{Text: "one", Set: true}
		}
		if v != want {
			t.Errorf("the value of path %d is %+v, want %+v", i+1, v, want)
		}
	}
	for name, read := range map[string]func() error{
		"PathValues": func() error {
			_, err := boundValues(t, s.codec, shape, nil, 16, 1000)
			return err
		},
		"Split": func() error {
			_, err := split(t, s.codec, shape, nil, 1000)
			return err
		},
	} {
		if err := read(); err == nil || kindOf(t, err) != message.TooLarge {
			t.Errorf("%s with a limit of 1000 bytes returns %v, want an error that it is too large", name, err)
		}
		if got := descriptortest.Allocated(func() { _ = read() }); got > 4<<10 {
			t.Errorf("%s with a limit of 1000 bytes takes %d bytes of memory", name, got)
		}
	}
}
