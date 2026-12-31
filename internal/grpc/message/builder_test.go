// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package message_test

import (
	"bytes"
	"errors"
	"fmt"
	"math"
	"strings"
	"testing"

	"github.com/ravindu-rev/ruralz/internal/grpc/descriptor"
	"github.com/ravindu-rev/ruralz/internal/grpc/message"
)

// call is an HTTP request as the tests write it: the paths of the fields that
// its path binds with their values, its query and its body.
type call struct {
	typ   string
	path  [][2]string
	query [][2]string
	// body is "*", the name of a field, or "" for a request without a body.
	body string
	text string
}

// shape returns the shape of the call.
func (c call) shape(tb testing.TB, s *schema) *message.Shape {
	tb.Helper()
	names := make([]string, len(c.path))
	for i, p := range c.path {
		names[i] = p[0]
	}
	return newShape(tb, s, c.typ, names, c.body)
}

// newShape returns the shape of a request that binds the fields paths, with
// the body "*", the name of a field or "".
func newShape(tb testing.TB, s *schema, typ string, paths []string, body string) *message.Shape {
	tb.Helper()
	m := s.message(tb, typ)
	fields := make([][]*descriptor.Field, len(paths))
	for i, path := range paths {
		at := m
		for name := range strings.SplitSeq(path, ".") {
			f := at.ByName(name)
			if f == nil {
				tb.Fatalf("message %s has no field %s", at.Name(), name)
			}
			fields[i] = append(fields[i], f)
			at = f.Message()
		}
	}
	shape, err := message.NewShape(m, fields, body == "*", m.ByName(body))
	if err != nil {
		tb.Fatal(err)
	}
	return shape
}

// build returns the message of the call.
func (c call) build(tb testing.TB, s *schema, limit int) ([]byte, error) {
	tb.Helper()
	b := newBuilder(tb, s.codec, c.shape(tb, s), limit)
	for i, p := range c.path {
		if err := b.Bind(i, []byte(p[1])); err != nil {
			return nil, err
		}
	}
	for _, p := range c.query {
		if err := b.Add([]byte(p[0]), []byte(p[1])); err != nil {
			return nil, err
		}
	}
	return b.AppendJSON([]byte("before"), []byte(c.text))
}

func TestMessageOfARequest(t *testing.T) {
	s := newSchema(t)
	type kv = [][2]string
	many := func(n int) (query kv, want []byte) {
		for i := range n {
			query = append(query, [2]string{"fInt32", fmt.Sprint(i)})
			want = append(want, byte(i))
		}
		return query, data(3, want)
	}
	hundred, packedHundred := many(100)
	tests := []struct {
		name string
		call call
		want []byte
	}{
		{"nothing", call{typ: "t.Tree"}, nil},
		{"a field of the path", call{typ: "t.Tree", path: kv{{"name", "a/b"}}}, data(1, "a/b")},
		{"an empty value in the path", call{typ: "t.Tree", path: kv{{"name", ""}}}, nil},
		{
			"nested fields of the path",
			call{typ: "t.Tree", path: kv{{"left.left.name", "a"}, {"left.size", "5"}, {"name", "b"}}},
			cat(embed(3, embed(3, data(1, "a")), varint(2, 5)), data(1, "b")),
		},

		{
			"numbers",
			call{typ: "t.Scalars", query: kv{
				{"fDouble", "1.5"},
				{"f_float", "-0.5"},
				{"fInt32", "-2147483648"},
				{"fInt64", "9223372036854775807"},
				{"fUint32", "4294967295"},
				{"fUint64", "18446744073709551615"},
				{"fSint32", "-1"},
				{"fSint64", "-1"},
				{"fFixed32", "7"},
				{"fFixed64", "7"},
				{"fSfixed32", "-1"},
				{"fSfixed64", "-1"},
			}},
			cat(fixed64(1, math.Float64bits(1.5)), fixed32(2, math.Float32bits(-0.5)), varint(3, math.MinInt32), varint(4, math.MaxInt64), varint(5, math.MaxUint32), varint(6, -1),
				varint(7, 1), varint(8, 1), fixed32(9, 7), fixed64(10, 7), fixed32(11, math.MaxUint32), fixed64(12, math.MaxUint64)),
		},
		{
			"numbers with an exponent",
			call{typ: "t.Scalars", query: kv{{"fDouble", "NaN"}, {"fFloat", "-Infinity"}, {"fInt32", "1.5e3"}, {"fUint64", "1e19"}}},
			cat(fixed64(1, math.Float64bits(math.NaN())), fixed32(2, 0xFF800000), varint(3, 1500), varint(6, -8446744073709551616)),
		},
		{"text", call{typ: "t.Scalars", query: kv{{"fString", "a=b&c \"é\""}, {"fBool", "true"}, {"fColor", "RED"}, {"other-name", "x"}}}, cat(data(14, "a=b&c \"é\""), varint(13, 1), varint(16, 1), data(17, "x"))},
		{"bytes in both alphabets, with padding and without", call{typ: "t.Lists", query: kv{{"fBytes", "-_-_Pg"}, {"fBytes", "+/+/Pg=="}, {"fBytes", ""}}}, cat(data(15, "\xfb\xff\xbf>"), data(15, "\xfb\xff\xbf>"), data(15, ""))},
		{"enum values by name and number", call{typ: "t.Lists", query: kv{{"fColor", "NAVY"}, {"fColor", "-1"}, {"fColor", "9"}}}, data(16, cat([]byte{2}, varint(1, -1)[1:], []byte{9}))},
		{"defaults without presence are left out", call{typ: "t.Scalars", query: kv{{"fInt32", "0"}, {"fString", ""}, {"fDouble", "0"}, {"fBool", "false"}, {"fColor", "0"}}}, nil},
		{"defaults with presence are kept", call{typ: "t.Optionals", query: kv{{"fInt32", "0"}, {"fString", ""}, {"fColor", "COLOR_UNSPECIFIED"}, {"fNull", "NULL_VALUE"}}}, cat(varint(3, 0), data(14, ""), varint(16, 0), varint(17, 0))},
		{
			"a list as it is declared",
			call{typ: "t.Lists", query: kv{{"fInt32", "1"}, {"loose", "3"}, {"f_int32", "2"}, {"loose", "4"}, {"fString", "a"}, {"fString", "b"}}},
			cat(data(3, "\x01\x02"), varint(17, 3), varint(17, 4), data(14, "a"), data(14, "b")),
		},
		{"a long list", call{typ: "t.Lists", query: hundred}, packedHundred},
		{"nested fields", call{typ: "t.Tree", query: kv{{"left.right.size", "5"}, {"name", "a"}, {"left.name", "b"}, {"left.right.name", "c"}}}, cat(embed(3, embed(4, varint(2, 5), data(1, "c")), data(1, "b")), data(1, "a"))},
		{"a list in a message", call{typ: "t.two.Needs", query: kv{{"old.id", "a"}, {"old.loose", "1"}, {"old.loose", "2"}}}, embed(1, data(1, "a"), varint(5, 1), varint(5, 2))},
		{"a message with nothing but defaults", call{typ: "t.Tree", query: kv{{"left.name", ""}}}, embed(3)},
		{"a group", call{typ: "t.two.Old", query: kv{{"id", "a"}, {"box.label", "l"}, {"box.inner.id", "b"}}}, cat(data(1, "a"), group(3, data(1, "l"), embed(2, data(1, "b"))))},
		{"an extension", call{typ: "t.two.Old", query: kv{{"id", "a"}, {"[t.two.note]", "n"}, {"[t.two.sub].id", "b"}}}, cat(data(1, "a"), data(100, "n"), embed(102, data(1, "b")))},

		{
			"times",
			call{typ: "t.Known", query: kv{{"time", "1970-01-01T00:00:01.5Z"}, {"span", "-1.5s"}, {"mask", "user.displayName,photo"}}},
			cat(embed(2, varint(1, 1), varint(2, 500_000_000)), embed(3, varint(1, -1), varint(2, -500_000_000)), embed(4, data(1, "user.display_name"), data(1, "photo"))),
		},
		{"a time, a duration and a mask of nothing", call{typ: "t.Known", query: kv{{"time", "1970-01-01T00:00:00Z"}, {"span", "0s"}, {"mask", ""}}}, cat(embed(2), embed(3), embed(4))},
		{"times by their fields", call{typ: "t.Known", query: kv{{"time.seconds", "1"}, {"span.nanos", "5"}, {"mask.paths", "a_b"}, {"mask.paths", "c"}}}, cat(embed(2, varint(1, 1)), embed(3, varint(2, 5)), embed(4, data(1, "a_b"), data(1, "c")))},
		{
			"wrappers",
			call{typ: "t.Known", query: kv{{"wDouble", "1.5"}, {"wFloat", "0"}, {"wInt64", "5"}, {"wUint64", "6"}, {"wInt32", "0"}, {"wUint32", "8"}, {"wBool", "false"}, {"wString", ""}, {"wBytes", "eQ"}}},
			cat(embed(10, fixed64(1, math.Float64bits(1.5))), embed(11), embed(12, varint(1, 5)), embed(13, varint(1, 6)), embed(14), embed(15, varint(1, 8)), embed(16), embed(17), embed(18, data(1, "y"))),
		},
		{"wrappers by their field", call{typ: "t.Known", query: kv{{"wInt64.value", "5"}, {"wString.value", ""}}}, cat(embed(12, varint(1, 5)), embed(17))},
		{"an Any and a value by their fields", call{typ: "t.Known", query: kv{{"any.typeUrl", "x/y.Z"}, {"any.value", "AQ"}, {"value.stringValue", "v"}}}, cat(embed(1, data(1, "x/y.Z"), data(2, "\x01")), embed(6, data(3, "v")))},
		{"an HTTP body by its fields", call{typ: "t.Known", query: kv{{"body.contentType", "a/b"}, {"body.data", "eA"}}}, embed(19, data(1, "a/b"), data(2, "x"))},
		{"one field of each oneof", call{typ: "t.Choice", query: kv{{"tree.name", "a"}, {"tree.size", "1"}, {"second", ""}, {"other", "o"}}}, cat(embed(3, data(1, "a"), varint(2, 1)), data(10, ""), data(8, "o"))},

		{"a body of every field", call{typ: "t.Tree", path: kv{{"name", "a"}}, body: "*", text: `{"size":"5","left":{"name":"b"}}`}, cat(varint(2, 5), embed(3, data(1, "b")), data(1, "a"))},
		{"a body that is empty", call{typ: "t.Tree", path: kv{{"name", "a"}}, body: "*"}, data(1, "a")},
		{"a body with the field of the path, the same value", call{typ: "t.Tree", path: kv{{"name", "a"}, {"size", "5"}}, body: "*", text: `{"name":"a","size":5.0}`}, cat(data(1, "a"), varint(2, 5))},
		{"a body with the field of the path as null", call{typ: "t.Tree", path: kv{{"name", "a"}}, body: "*", text: `{"name":null}`}, data(1, "a")},
		{
			"a body with the message of the path",
			call{typ: "t.Tree", path: kv{{"left.left.name", "a"}, {"right.name", "r"}}, body: "*", text: `{"left":{"left":{"size":"1"},"size":"2"}}`},
			cat(embed(3, embed(3, varint(2, 1), data(1, "a")), varint(2, 2)), embed(4, data(1, "r"))),
		},
		{"a body with the group of the path", call{typ: "t.two.Old", path: kv{{"box.label", "l"}, {"id", "a"}}, body: "*", text: `{"box":{"inner":{"id":"b"}}}`}, cat(group(3, embed(2, data(1, "b")), data(1, "l")), data(1, "a"))},
		{"a required field in the path", call{typ: "t.two.Old", path: kv{{"id", "a"}}, body: "*", text: `{"size":1}`}, cat(varint(2, 1), data(1, "a"))},
		{"a body of one field", call{typ: "t.Tree", path: kv{{"name", "a"}}, query: kv{{"size", "5"}}, body: "left", text: `{"name":"b"}`}, cat(embed(3, data(1, "b")), data(1, "a"), varint(2, 5))},
		{"a body of one field of which the path has a part", call{typ: "t.Tree", path: kv{{"left.name", "a"}}, body: "left", text: `{"size":"5"}`}, embed(3, varint(2, 5), data(1, "a"))},
		{"a body of one field that is empty", call{typ: "t.Tree", path: kv{{"left.name", "a"}}, body: "left"}, embed(3, data(1, "a"))},
		{"a body that is a list", call{typ: "t.Lists", body: "f_int32", text: `[1,2]`, query: kv{{"loose", "1"}}}, cat(data(3, "\x01\x02"), varint(17, 1))},
		{"a body that is a list of messages", call{typ: "t.Tree", body: "nodes", text: `[{"name":"a"},{}]`}, cat(embed(5, data(1, "a")), embed(5))},
		{"a body that is a map", call{typ: "t.Tree", body: "named", text: `{"a":{}}`}, embed(6, data(1, "a"), embed(2))},
		{"a body that is a scalar", call{typ: "t.Tree", body: "name", text: `"a"`}, data(1, "a")},
		{"a body that is null", call{typ: "t.Tree", body: "left", text: `null`, query: kv{{"name", "a"}}}, data(1, "a")},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got, err := tt.call.build(t, s, noLimit)
			if err != nil || !bytes.Equal(got, cat([]byte("before"), tt.want)) {
				t.Errorf("the message of %+v\n got %x, %v\nwant %x", tt.call, got, err, tt.want)
			}
		})
	}
}

func TestRequestThatDoesNotFit(t *testing.T) {
	s := newSchema(t)
	type kv = [][2]string
	const last = `field "name" is set twice in query parameter 21`
	var names kv
	for i := range 20 {
		names = append(names, [2]string{strings.Repeat("left.", i) + "name", "x"})
	}
	tests := []struct {
		name string
		call call
		kind message.Kind
		want string
	}{
		{"a parameter of no field", call{typ: "t.Tree", query: kv{{"name", "a"}, {"color", "b"}}}, message.Mismatch, `the message has no field of the name in query parameter 2`},
		{"a parameter without a name", call{typ: "t.Tree", query: kv{{"", ""}}}, message.Mismatch, `the message has no field of the name in query parameter 1`},
		{"a parameter with a point at its end", call{typ: "t.Tree", query: kv{{"left.", ""}}}, message.Mismatch, `field "left" has no field of the name in query parameter 1`},
		{"a parameter of no field of a message", call{typ: "t.Tree", query: kv{{"left.color", ""}}}, message.Mismatch, `field "left" has no field of the name in query parameter 1`},
		{"an extension without its brackets", call{typ: "t.two.Old", query: kv{{"t.two.note", ""}}}, message.Mismatch, `the message has no field of the name in query parameter 1`},
		{"a bracket that does not close", call{typ: "t.two.Old", query: kv{{"[t.two.note", ""}}}, message.Mismatch, `the message has no field of the name in query parameter 1`},
		{"a map", call{typ: "t.Tree", query: kv{{"named", "{}"}}}, message.Mismatch, `field "named" is a map, which no parameter sets in query parameter 1`},
		{"an entry of a map", call{typ: "t.Tree", query: kv{{"named.a", "x"}}}, message.Mismatch, `field "named" is a map, which no parameter sets in query parameter 1`},
		{"a list of messages", call{typ: "t.Tree", query: kv{{"nodes", "x"}}}, message.Mismatch, `field "nodes" is a list of messages, which no parameter sets in query parameter 1`},
		{"a list of times", call{typ: "t.Lists", query: kv{{"fTime", "1970-01-01T00:00:01Z"}}}, message.Mismatch, `field "f_time" is a list of messages, which no parameter sets in query parameter 1`},
		{"a field in a list of messages", call{typ: "t.Tree", query: kv{{"nodes.name", "x"}}}, message.Mismatch, `field "nodes" is a list, whose elements have no name in query parameter 1`},
		{"a message as a whole", call{typ: "t.Tree", query: kv{{"left", "{}"}}}, message.Mismatch, `field "left" is a message, which parameters set by its fields in query parameter 1`},
		{"a struct as a whole", call{typ: "t.Known", query: kv{{"object", "{}"}}}, message.Mismatch, `field "object" is a message, which parameters set by its fields in query parameter 1`},
		{"a field of a struct", call{typ: "t.Known", query: kv{{"object.fields.a", "x"}}}, message.Mismatch, `field "object.fields" is a map, which no parameter sets in query parameter 1`},
		{"a value as a whole", call{typ: "t.Known", query: kv{{"value", "x"}}}, message.Mismatch, `field "value" is a message, which parameters set by its fields in query parameter 1`},
		{"a field of a scalar", call{typ: "t.Tree", query: kv{{"name.first", "x"}}}, message.Mismatch, `field "name" is no message, and has no field in query parameter 1`},
		{"a field twice", call{typ: "t.Tree", query: kv{{"name", "a"}, {"name", "a"}}}, message.Mismatch, `field "name" is set twice in query parameter 2`},
		{"a field twice, by two names", call{typ: "t.Scalars", query: kv{{"fInt32", "1"}, {"f_int32", "1"}}}, message.Mismatch, `field "f_int32" is set twice in query parameter 2`},
		{"a nested field twice", call{typ: "t.Tree", query: kv{{"left.name", "a"}, {"size", "1"}, {"left.name", "a"}}}, message.Mismatch, `field "left.name" is set twice in query parameter 3`},
		{"a field twice among many", call{typ: "t.Tree", query: append(names[:len(names):len(names)], [2]string{"name", "y"})}, message.Mismatch, last},
		{"a field of the path", call{typ: "t.Tree", path: kv{{"left.name", "a"}}, query: kv{{"left.name", "a"}}}, message.Mismatch, `field "left.name" is bound by the path in query parameter 1`},
		{"two fields of a oneof", call{typ: "t.Choice", query: kv{{"first", ""}, {"text", ""}, {"number", "0"}}}, message.Mismatch, `field "number" is the second field of oneof "kind", which holds one in query parameter 3`},
		{"two fields of a oneof, one in the path", call{typ: "t.Choice", path: kv{{"text", "a"}}, query: kv{{"tree.name", "a"}}}, message.Mismatch, `field "tree" is the second field of oneof "kind", which holds one in query parameter 1`},
		{"a time by its text and its fields", call{typ: "t.Known", query: kv{{"time", "1970-01-01T00:00:01Z"}, {"time.nanos", "1"}}}, message.Mismatch, `field "time" is set as a whole and by its fields in query parameter 2`},
		{"a time by its fields and its text", call{typ: "t.Known", query: kv{{"time.nanos", "1"}, {"time", "1970-01-01T00:00:01Z"}}}, message.Mismatch, `field "time" is set as a whole and by its fields in query parameter 2`},
		{
			"more than 64 levels",
			call{typ: "t.Tree", query: kv{{strings.Repeat("left.", 64) + "name", "a"}}},
			message.Mismatch,
			`field "left.left.left.left.left.left.....left.left.left.left.left.left" nests deeper than the 64 levels of a JSON text in query parameter 1`,
		},
		{"any parameter beside a whole body", call{typ: "t.Tree", body: "*", query: kv{{"name", "a"}}}, message.Mismatch, `the message has every field that the path does not bind in the body, and none in query parameter 1`},
		{"a parameter for the body", call{typ: "t.Tree", body: "left", query: kv{{"left.name", "a"}}}, message.Mismatch, `field "left" is the body of the request, and no parameter sets it in query parameter 1`},

		{"a value that is no integer", call{typ: "t.Scalars", query: kv{{"fInt32", "x"}}}, message.Mismatch, `field "f_int32" is no integer in query parameter 1`},
		{"an empty value for an integer", call{typ: "t.Scalars", query: kv{{"fInt32", ""}}}, message.Mismatch, `field "f_int32" is no integer in query parameter 1`},
		{"an integer with a leading zero", call{typ: "t.Scalars", query: kv{{"fInt32", "01"}}}, message.Mismatch, `field "f_int32" is no integer in query parameter 1`},
		{"an integer beyond its type", call{typ: "t.Scalars", query: kv{{"fInt32", "2147483648"}}}, message.Mismatch, `field "f_int32" is outside the range of a 32-bit integer in query parameter 1`},
		{"a boolean as a number", call{typ: "t.Scalars", query: kv{{"fBool", "1"}}}, message.Mismatch, `field "f_bool" is neither true nor false in query parameter 1`},
		{"a boolean in upper case", call{typ: "t.Scalars", query: kv{{"fBool", "True"}}}, message.Mismatch, `field "f_bool" is neither true nor false in query parameter 1`},
		{"no value of an enum", call{typ: "t.Scalars", query: kv{{"fColor", "GREEN"}}}, message.Mismatch, `field "f_color" is neither the name of a value of enum "t.Color" nor a number in query parameter 1`},
		{"an enum value beyond 32 bits", call{typ: "t.Scalars", query: kv{{"fColor", "4294967296"}}}, message.Mismatch, `field "f_color" is neither the name of a value of enum "t.Color" nor a number in query parameter 1`},
		{"no UTF-8", call{typ: "t.Scalars", query: kv{{"fString", "\xff"}}}, message.Mismatch, `field "f_string" is no valid UTF-8 in query parameter 1`},
		{"a mask that is no UTF-8", call{typ: "t.Known", query: kv{{"mask", "a\xff"}}}, message.Mismatch, `field "mask" is no valid UTF-8 in query parameter 1`},
		{"no base64 text", call{typ: "t.Scalars", query: kv{{"fBytes", "*"}}}, message.Mismatch, `field "f_bytes" is no base64 text in query parameter 1`},
		{"no time", call{typ: "t.Known", query: kv{{"time", "today"}}}, message.Mismatch, `field "time" is no time of RFC 3339 such as 2006-01-02T15:04:05.5Z of the years 1 to 9999 in query parameter 1`},
		{"no value of a wrapper", call{typ: "t.Known", query: kv{{"wInt32", "x"}}}, message.Mismatch, `field "w_int32" is no integer in query parameter 1`},
		{"a path that does not fit", call{typ: "t.Tree", path: kv{{"left.size", "x"}}}, message.Mismatch, `field "left.size" is no integer`},
		{"a path that is no UTF-8", call{typ: "t.Tree", path: kv{{"name", "\xc3"}}}, message.Mismatch, `field "name" is no valid UTF-8`},

		{"a body with another value for a field of the path", call{typ: "t.Tree", path: kv{{"left.name", "a"}}, body: "*", text: `{"left":{"name":"b"}}`}, message.Mismatch, `field "left.name" has another value in the path at byte 16`},
		{"a body with a default for a field of the path", call{typ: "t.Tree", path: kv{{"name", "a"}}, body: "*", text: `{"name":""}`}, message.Mismatch, `field "name" has another value in the path at byte 8`},
		{"a body with another field of a oneof in the path", call{typ: "t.Choice", path: kv{{"text", "a"}}, body: "*", text: `{"number":1}`}, message.Mismatch, `field "text" is the second field of oneof "kind", which holds one`},
		{"a body that is no strict JSON", call{typ: "t.Tree", path: kv{{"name", "a"}}, body: "*", text: `{"size":1,}`}, message.NotJSON, `the JSON text is not strict JSON: expected object member name at byte 10`},
		{"a body of white space", call{typ: "t.Tree", body: "*", text: ` `}, message.NotJSON, `the JSON text is not strict JSON: unexpected end of input at byte 1`},
		{"a time in the body with a field in the path", call{typ: "t.Known", path: kv{{"time.seconds", "1"}}, body: "*", text: `{"time":"1970-01-01T00:00:01Z"}`}, message.Mismatch, `field "time" has a value here and fields in the path at byte 8`},
		{"a required field that nothing sets", call{typ: "t.two.Needs", query: kv{{"old.size", "1"}}}, message.Mismatch, `field "old.id" is required, and is not set`},
		{"a required field beside a body", call{typ: "t.two.Old", body: "box", text: `{}`}, message.Mismatch, `field "id" is required, and is not set`},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got, err := tt.call.build(t, s, noLimit)
			checkError(t, err, tt.kind, tt.want)
			if len(got) > len("before") {
				t.Errorf("the message is %x beside the error", got)
			}
		})
	}
}

// TestHTTPBodyOfARequest puts the bytes of a body into a google.api.HttpBody.
// TestOneField: a path of names that OneField takes is read as those names, each on its
// own. A name with a point is read as several, and one that begins with a bracket together
// with the names up to the bracket that closes it.
func TestOneField(t *testing.T) {
	taken := []string{"name", "first_name", "other-name", "\u00e9", "a b", "a[b", "a]", "]", ""}
	for _, a := range taken {
		if !message.OneField(a) {
			t.Errorf("OneField(%q) = false, want true", a)
		}
		for _, b := range taken {
			path := a + "." + b
			if name, rest, more := message.CutName([]byte(path)); string(name) != a || string(rest) != b || !more {
				t.Errorf("the path %q is read as %q and %q, %t, want %q and %q", path, name, rest, more, a, b)
			}
		}
	}
	for _, a := range []string{".", "a.b", "a.", ".a", "[", "[a", "[a]", "[t.two.note]"} {
		if message.OneField(a) {
			t.Errorf("OneField(%q) = true, want false", a)
		}
	}
	for path, want := range map[string]string{"a.b.c": "a", "[a.b]": "[a.b]", "[a.b].c": "[a.b]"} {
		if name, _, _ := message.CutName([]byte(path)); string(name) != want {
			t.Errorf("the first name of the path %q is %q, want %q", path, name, want)
		}
	}
}

func TestHTTPBodyOfARequest(t *testing.T) {
	s := newSchema(t)
	const binary = "\x00\xff{"
	t.Run("the whole message", func(t *testing.T) {
		shape := newShape(t, s, "google.api.HttpBody", nil, "*")
		if !shape.HTTPBody() {
			t.Error("HTTPBody() = false")
		}
		got, err := newBuilder(t, s.codec, shape, noLimit).AppendRaw(nil, "a/b", []byte(binary))
		if want := cat(data(1, "a/b"), data(2, binary)); err != nil || !bytes.Equal(got, want) {
			t.Errorf("AppendRaw() = %x, %v, want %x", got, err, want)
		}
		got, err = newBuilder(t, s.codec, shape, noLimit).AppendRaw(nil, "", nil)
		if err != nil || len(got) > 0 {
			t.Errorf("AppendRaw() of nothing = %x, %v", got, err)
		}
	})
	t.Run("a field", func(t *testing.T) {
		shape := newShape(t, s, "t.Known", []string{"w_string.value"}, "body")
		if !shape.HTTPBody() {
			t.Error("HTTPBody() = false")
		}
		b := newBuilder(t, s.codec, shape, noLimit)
		if err := errors.Join(b.Bind(0, []byte("p")), b.Add([]byte("wInt32"), []byte("5"))); err != nil {
			t.Fatal(err)
		}
		got, err := b.AppendRaw(nil, "a/b", []byte(binary))
		if want := cat(embed(19, data(1, "a/b"), data(2, binary)), embed(17, data(1, "p")), embed(14, varint(1, 5))); err != nil || !bytes.Equal(got, want) {
			t.Errorf("AppendRaw() = %x, %v, want %x", got, err, want)
		}
	})
	t.Run("a content type that is no UTF-8", func(t *testing.T) {
		_, err := newBuilder(t, s.codec, newShape(t, s, "google.api.HttpBody", nil, "*"), noLimit).AppendRaw(nil, "a/\xff", nil)
		checkError(t, err, message.Mismatch, `field "content_type" is no valid UTF-8`)
	})
	t.Run("over the limit", func(t *testing.T) {
		shape := newShape(t, s, "google.api.HttpBody", nil, "*")
		want := cat(data(1, "a/b"), data(2, binary))
		if got, err := newBuilder(t, s.codec, shape, len(want)).AppendRaw(nil, "a/b", []byte(binary)); err != nil || !bytes.Equal(got, want) {
			t.Errorf("AppendRaw() with a limit of %d bytes = %x, %v", len(want), got, err)
		}
		_, err := newBuilder(t, s.codec, shape, len(want)-1).AppendRaw(nil, "a/b", []byte(binary))
		checkError(t, err, message.TooLarge, `the message is over the limit when it is converted`)
	})
	for _, tt := range []struct {
		typ, body string
		want      bool
	}{
		{"t.Known", "", false}, {"t.Known", "*", false}, {"t.Known", "any", false}, {"t.Known", "null", false}, {"t.Lists", "f_tree", false},
	} {
		if got := newShape(t, s, tt.typ, nil, tt.body).HTTPBody(); got != tt.want {
			t.Errorf("HTTPBody() of %s with the body %q = %v, want %v", tt.typ, tt.body, got, tt.want)
		}
	}
}

// TestBuilderThatGoesOn appends the message of a request again and again, and
// goes on after an error.
func TestBuilderThatGoesOn(t *testing.T) {
	s := newSchema(t)
	shape := newShape(t, s, "t.Known", []string{"w_string.value"}, "body")
	build := func() *message.Builder {
		b := newBuilder(t, s.codec, shape, noLimit)
		if err := errors.Join(b.Bind(0, []byte("p")), b.Add([]byte("wInt32"), []byte("5")), b.Add([]byte("empty"), nil)); err == nil {
			t.Fatal("a parameter sets a message as a whole")
		}
		b = newBuilder(t, s.codec, shape, noLimit)
		if err := errors.Join(b.Bind(0, []byte("p")), b.Add([]byte("wInt32"), []byte("5"))); err != nil {
			t.Fatal(err)
		}
		return b
	}
	fields := cat(embed(17, data(1, "p")), embed(14, varint(1, 5)))
	raw := cat(embed(19, data(1, "a/b"), data(2, "c")), fields)
	b := build()
	for range 2 {
		if got, err := b.Append(nil); err != nil || !bytes.Equal(got, fields) {
			t.Errorf("Append() = %x, %v, want %x", got, err, fields)
		}
		if got, err := b.AppendRaw([]byte("before"), "a/b", []byte("c")); err != nil || string(got) != "before"+string(raw) {
			t.Errorf("AppendRaw() = %x, %v, want %x after what was there", got, err, raw)
		}
	}
	whole := newBuilder(t, s.codec, newShape(t, s, "t.Tree", []string{"left.name"}, "*"), noLimit)
	if err := whole.Bind(0, []byte("a")); err != nil {
		t.Fatal(err)
	}
	for range 2 {
		_, err := whole.AppendJSON(nil, []byte(`{"left":{"name":"b"}}`))
		checkError(t, err, message.Mismatch, `field "left.name" has another value in the path at byte 16`)
		got, err := whole.AppendJSON(nil, []byte(`{"left":{"name":"a","size":"1"},"size":"2"}`))
		if want := cat(embed(3, data(1, "a"), varint(2, 1)), varint(2, 2)); err != nil || !bytes.Equal(got, want) {
			t.Errorf("AppendJSON() after an error = %x, %v, want %x", got, err, want)
		}
	}

	b = build()
	first := b.Add([]byte("wInt32"), []byte("6"))
	checkError(t, first, message.Mismatch, `field "w_int32" is set twice in query parameter 2`)
	_, plain := b.Append(nil)
	_, text := b.AppendJSON(nil, []byte(`{}`))
	_, body := b.AppendRaw(nil, "a/b", nil)
	for name, err := range map[string]error{
		"Bind": b.Bind(0, []byte("q")), "Add": b.Add([]byte("wBool"), []byte("true")), "Append": plain, "AppendJSON": text, "AppendRaw": body,
	} {
		if err != first { //nolint:errorlint // The very same error comes back.
			t.Errorf("%s after an error = %v, want %v", name, err, first)
		}
	}
}

// TestLimitOfARequest gives a message exactly the bytes it needs, and one
// less, with its fields in the path, the query and the body.
func TestLimitOfARequest(t *testing.T) {
	s := newSchema(t)
	type kv = [][2]string
	for _, tt := range []struct {
		name string
		call call
	}{
		{"a path", call{typ: "t.Tree", path: kv{{"left.name", "abc"}}}},
		{"a query", call{typ: "t.Tree", query: kv{{"left.name", "abc"}, {"size", "300"}}}},
		{"a packed list", call{typ: "t.Lists", query: kv{{"fInt32", "300"}, {"fInt32", "300"}}}},
		{"a list", call{typ: "t.Lists", query: kv{{"loose", "300"}, {"loose", "300"}}}},
		{"a time", call{typ: "t.Known", query: kv{{"time", "2020-01-01T00:00:00Z"}}}},
		{"a group", call{typ: "t.two.Old", query: kv{{"id", ""}, {"box.label", "l"}}}},
		{"a body", call{typ: "t.Tree", path: kv{{"name", "a"}}, body: "*", text: `{"left":{}}`}},
	} {
		t.Run(tt.name, func(t *testing.T) {
			want, err := tt.call.build(t, s, noLimit)
			if err != nil {
				t.Fatal(err)
			}
			n := len(want) - len("before")
			if got, err := tt.call.build(t, s, n); err != nil || !bytes.Equal(got, want) {
				t.Errorf("with a limit of %d bytes: %x, %v, want %x", n, got, err, want)
			}
			var e *message.Error
			if _, err := tt.call.build(t, s, n-1); !errors.As(err, &e) || e.Kind != message.TooLarge {
				t.Errorf("with a limit of %d bytes: %v, want an error that it is too large", n-1, err)
			}
		})
	}
}
