// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package message_test

import (
	"errors"
	"math"
	"slices"
	"strings"
	"testing"

	"google.golang.org/protobuf/encoding/protowire"

	"github.com/ravindu-rev/ruralz/internal/grpc/message"
)

// varint, fixed32, fixed64, data and group are the records of a field.
func varint(n protowire.Number, v int64) []byte {
	return protowire.AppendVarint(protowire.AppendTag(nil, n, protowire.VarintType), uint64(v)) //nolint:gosec // G115: the bits of the number.
}

func fixed32(n protowire.Number, v uint32) []byte {
	return protowire.AppendFixed32(protowire.AppendTag(nil, n, protowire.Fixed32Type), v)
}

func fixed64(n protowire.Number, v uint64) []byte {
	return protowire.AppendFixed64(protowire.AppendTag(nil, n, protowire.Fixed64Type), v)
}

func data[T string | []byte](n protowire.Number, v T) []byte {
	return protowire.AppendBytes(protowire.AppendTag(nil, n, protowire.BytesType), []byte(v))
}

func group(n protowire.Number, content ...[]byte) []byte {
	b := protowire.AppendTag(nil, n, protowire.StartGroupType)
	return protowire.AppendTag(append(b, cat(content...)...), n, protowire.EndGroupType)
}

// embed is the record of a message of the records content.
func embed(n protowire.Number, content ...[]byte) []byte { return data(n, cat(content...)) }

// cat joins records to a message.
func cat(records ...[]byte) []byte { return slices.Concat(records...) }

func TestMessageToJSON(t *testing.T) {
	s := newSchema(t)
	const (
		inf32, nan32 = 0x7F800000, 0x7FC00000
		inf64, nan64 = 0x7FF0000000000000, 0x7FF8000000000000
	)
	packed := func(url string, content ...[]byte) []byte { return cat(data(1, url), embed(2, content...)) }
	tests := []struct {
		name, typ string
		data      []byte
		want      string
	}{
		{"no field", "t.Scalars", nil, `{}`},
		{"a double", "t.Scalars", fixed64(1, math.Float64bits(1.5)), `{"fDouble":1.5}`},
		{"the shortest double", "t.Scalars", fixed64(1, math.Float64bits(0.1)), `{"fDouble":0.1}`},
		{"the largest double", "t.Scalars", fixed64(1, math.Float64bits(math.MaxFloat64)), `{"fDouble":1.7976931348623157e+308}`},
		{"the smallest double", "t.Scalars", fixed64(1, 1), `{"fDouble":5e-324}`},
		{"a negative zero, which is no default", "t.Scalars", fixed64(1, 1<<63), `{"fDouble":-0}`},
		{"a double that is no number", "t.Scalars", fixed64(1, nan64), `{"fDouble":"NaN"}`},
		{"an infinite double", "t.Scalars", fixed64(1, inf64), `{"fDouble":"Infinity"}`},
		{"a negative infinite double", "t.Scalars", fixed64(1, inf64|1<<63), `{"fDouble":"-Infinity"}`},
		{
			"doubles about the bounds of plain digits", "t.Lists", cat(fixed64(1, math.Float64bits(1e21)), fixed64(1, math.Float64bits(1e20)), fixed64(1, math.Float64bits(1e-6)), fixed64(1, math.Float64bits(1e-7))),
			`{"fDouble":[1e+21,100000000000000000000,0.000001,1e-7]}`,
		},
		{"a float has the digits of a float", "t.Scalars", fixed32(2, math.Float32bits(1.1)), `{"fFloat":1.1}`},
		{"the largest float", "t.Scalars", fixed32(2, math.Float32bits(math.MaxFloat32)), `{"fFloat":3.4028235e+38}`},
		{
			"floats about the bounds of plain digits", "t.Lists", cat(fixed32(2, math.Float32bits(1e21)), fixed32(2, math.Float32bits(1e-6)), fixed32(2, math.Float32bits(1e-7)), fixed32(2, math.Float32bits(16777216))),
			`{"fFloat":[1e+21,0.000001,1e-7,16777216]}`,
		},
		{"floats that are no numbers", "t.Lists", cat(fixed32(2, nan32), fixed32(2, inf32), fixed32(2, inf32|1<<31)), `{"fFloat":["NaN","Infinity","-Infinity"]}`},
		{"the edges of an int32", "t.Lists", cat(varint(3, math.MaxInt32), varint(3, math.MinInt32)), `{"fInt32":[2147483647,-2147483648]}`},
		{"the edges of an int64", "t.Lists", cat(varint(4, math.MaxInt64), varint(4, math.MinInt64)), `{"fInt64":["9223372036854775807","-9223372036854775808"]}`},
		{"the edges of a uint32", "t.Lists", cat(varint(5, math.MaxUint32), varint(5, 0)), `{"fUint32":[4294967295,0]}`},
		{"the edges of a uint64", "t.Lists", cat(varint(6, -1), varint(6, 0)), `{"fUint64":["18446744073709551615","0"]}`},
		{"the edges of a sint32", "t.Lists", cat(varint(7, math.MaxUint32-1), varint(7, math.MaxUint32), varint(7, 1)), `{"fSint32":[2147483647,-2147483648,-1]}`},
		{"the edges of a sint64", "t.Lists", cat(varint(8, -2), varint(8, -1), varint(8, 1)), `{"fSint64":["9223372036854775807","-9223372036854775808","-1"]}`},
		{"the edges of a fixed32", "t.Lists", cat(fixed32(9, math.MaxUint32), fixed32(9, 0)), `{"fFixed32":[4294967295,0]}`},
		{"the edges of a fixed64", "t.Lists", cat(fixed64(10, math.MaxUint64), fixed64(10, 0)), `{"fFixed64":["18446744073709551615","0"]}`},
		{"the edges of an sfixed32", "t.Lists", cat(fixed32(11, 1<<31-1), fixed32(11, 1<<31)), `{"fSfixed32":[2147483647,-2147483648]}`},
		{"the edges of an sfixed64", "t.Lists", cat(fixed64(12, 1<<63-1), fixed64(12, 1<<63)), `{"fSfixed64":["9223372036854775807","-9223372036854775808"]}`},
		{"an int32 keeps the low 32 bits of its record", "t.Scalars", varint(3, 1<<32+5), `{"fInt32":5}`},
		{"an int32 whose low 32 bits are zero", "t.Scalars", varint(3, 1<<32), `{}`},
		{"booleans, of which every number but zero is true", "t.Lists", cat(varint(13, 1), varint(13, 0), varint(13, 7)), `{"fBool":[true,false,true]}`},
		{"a string with every character that JSON escapes", "t.Scalars", data(14, "\"\\/\b\f\n\r\t\x01\x1f\x7f é\u2028😀<&>"), `{"fString":"\"\\/\b\f\n\r\t\u0001\u001f` + "\x7f é\u2028😀<&>" + `"}`},
		{"bytes have the standard alphabet and padding", "t.Scalars", data(15, "\xfb\xff\xbf>"), `{"fBytes":"+/+/Pg=="}`},
		{"a value of an enum", "t.Scalars", varint(16, 1), `{"fColor":"RED"}`},
		{"the first name of a number that has two", "t.Scalars", varint(16, 2), `{"fColor":"BLUE"}`},
		{"a negative value of an enum", "t.Scalars", varint(16, -1), `{"fColor":"MINUS"}`},
		{"a number that the enum does not declare", "t.Scalars", varint(16, 99), `{"fColor":99}`},
		{"a field with a json_name", "t.Scalars", data(17, "x"), `{"other-name":"x"}`},

		{"defaults without presence are left out", "t.Scalars", cat(varint(3, 0), data(14, ""), fixed64(1, 0), varint(13, 0), varint(16, 0), data(15, "")), `{}`},
		{
			"defaults with presence are written", "t.Optionals", cat(varint(3, 0), data(14, ""), fixed64(1, 0), varint(13, 0), varint(16, 0), data(15, "")),
			`{"fInt32":0,"fString":"","fDouble":0,"fBool":false,"fColor":"COLOR_UNSPECIFIED","fBytes":""}`,
		},
		{"the last value of a scalar counts", "t.Scalars", cat(varint(3, 1), data(14, "x"), varint(3, 2)), `{"fInt32":2,"fString":"x"}`},
		{"the last value of a scalar counts, a default too", "t.Scalars", cat(varint(3, 1), varint(3, 0)), `{}`},

		{"a packed list", "t.Lists", data(3, cat(protowire.AppendVarint(nil, 1), protowire.AppendVarint(nil, 300))), `{"fInt32":[1,300]}`},
		{"a list in packed and other records, apart", "t.Lists", cat(varint(3, 1), varint(17, 9), data(3, "\x02\x03"), data(3, ""), varint(3, 4)), `{"fInt32":[1,2,3,4],"loose":[9]}`},
		{"a field that is not declared packed comes packed", "t.Lists", data(17, "\x02\x03"), `{"loose":[2,3]}`},
		{"a packed list without elements", "t.Lists", data(3, ""), `{}`},
		{
			"packed numbers of every size", "t.Lists", cat(data(2, "\x00\x00\x80\x3f"), data(1, "\x00\x00\x00\x00\x00\x00\xf0\x3f"), data(13, "\x01\x00"), data(16, "\x01\x02")),
			`{"fFloat":[1],"fDouble":[1],"fBool":[true,false],"fColor":["RED","BLUE"]}`,
		},
		{"a list of messages", "t.Lists", cat(embed(18, data(1, "a")), embed(18), embed(18, varint(2, 5))), `{"fTree":[{"name":"a"},{},{"size":"5"}]}`},
		{
			"the pieces of a message count as one", "t.Tree", cat(embed(3, data(1, "a"), embed(3, data(1, "b"))), varint(2, 1), embed(3, varint(2, 7), embed(3, varint(2, 8)))),
			`{"left":{"name":"a","left":{"name":"b","size":"8"},"size":"7"},"size":"1"}`,
		},

		{"the last field of a oneof counts", "t.Choice", cat(data(1, "x"), varint(2, 0)), `{"number":0}`},
		{"a field of a oneof that comes again", "t.Choice", cat(data(1, "x"), varint(2, 5), data(1, "y")), `{"text":"y"}`},
		{"a message of a oneof that comes again begins anew", "t.Choice", cat(embed(3, data(1, "a")), varint(2, 1), embed(3, varint(2, 9))), `{"tree":{"size":"9"}}`},
		{"the pieces of a message of a oneof", "t.Choice", cat(embed(3, data(1, "a")), embed(3, varint(2, 9))), `{"tree":{"name":"a","size":"9"}}`},
		{"two oneofs do not meet", "t.Choice", cat(data(1, "x"), data(9, "y")), `{"text":"x","first":"y"}`},

		{"a map", "t.Maps", cat(embed(1, data(1, "a"), data(2, "x")), embed(1, data(1, "b"), data(2, ""))), `{"fString":{"a":"x","b":""}}`},
		{"the last entry of a key counts", "t.Maps", cat(embed(1, data(1, "a"), data(2, "1")), embed(1, data(1, "b"), data(2, "2")), embed(1, data(1, "a"), data(2, "3"))), `{"fString":{"b":"2","a":"3"}}`},
		{"an entry without a key and one without a value", "t.Maps", cat(embed(1, data(2, "x")), embed(2, varint(1, 5))), `{"fString":{"":"x"},"fInt32":{"5":0}}`},
		{"an entry without a message", "t.Maps", cat(embed(15, data(1, "a")), embed(16, data(1, "b"))), `{"fTree":{"a":{}},"fTime":{"b":"1970-01-01T00:00:00Z"}}`},
		{"an entry with its fields twice and the wrong way round", "t.Maps", embed(1, data(2, "old"), data(1, "no"), data(1, "a"), data(2, "x")), `{"fString":{"a":"x"}}`},
		{"the message of an entry in pieces", "t.Maps", embed(15, data(1, "a"), embed(2, data(1, "x")), embed(2, varint(2, 3))), `{"fTree":{"a":{"name":"x","size":"3"}}}`},
		{
			"keys of every kind", "t.Maps", cat(embed(2, varint(1, -1), varint(2, 1)), embed(3, varint(1, -2), varint(2, 1)), embed(4, varint(1, 3), varint(2, 1)), embed(5, varint(1, -1), varint(2, 1)),
				embed(6, varint(1, 1), varint(2, 1)), embed(7, varint(1, 1), varint(2, 1)), embed(8, fixed32(1, 8), fixed32(2, 1)), embed(9, fixed64(1, 9), fixed64(2, 1)),
				embed(10, fixed32(1, math.MaxUint32), fixed32(2, 1)), embed(11, fixed64(1, math.MaxUint64), fixed64(2, 1)), embed(12, varint(1, 1), varint(2, 0)), embed(12)),
			`{"fInt32":{"-1":1},"fInt64":{"-2":"1"},"fUint32":{"3":1},"fUint64":{"18446744073709551615":"1"},"fSint32":{"-1":-1},"fSint64":{"-1":"-1"},"fFixed32":{"8":1},"fFixed64":{"9":"1"},"fSfixed32":{"-1":1},"fSfixed64":{"-1":"1"},"fBool":{"true":false,"false":false}}`,
		},

		{"records of no field are left out", "t.Tree", cat(data(1, "a"), varint(99, 1), group(98, varint(1, 1)), data(97, "x")), `{"name":"a"}`},
		{"a record of another type is that of no field", "t.Tree", cat(varint(1, 5), data(2, "x"), fixed32(2, 1), data(1, "a")), `{"name":"a"}`},
		{"a packed record of a field that is no list", "t.Scalars", data(3, "\x01"), `{}`},

		{
			"groups", "t.two.Old", cat(data(1, "x"), group(3, data(1, "l"), embed(2, data(1, "y"))), group(4, varint(1, 1)), group(4), group(3, data(1, "m"))),
			`{"id":"x","box":{"label":"m","inner":{"id":"y"}},"item":[{"n":1},{}]}`,
		},
		{
			"extensions have their full name in brackets", "t.two.Old", cat(data(1, "x"), data(100, "n"), varint(101, 1), varint(101, 2), embed(102, data(1, "y"))),
			`{"id":"x","[t.two.note]":"n","[t.two.marks]":["1","2"],"[t.two.sub]":{"id":"y"}}`,
		},
		{"a required field that is not set", "t.two.Old", nil, `{}`},
		{"a number that a closed enum does not declare", "t.two.Old", cat(varint(7, 5), varint(9, 5), varint(9, 3), embed(8, data(1, "a"), varint(2, 9))), `{"closed":"FIVE","closeds":["FIVE",3],"byName":{"a":9}}`},
		{"delimited messages of an edition", "t.edition.Mixed", cat(group(4, data(1, "a")), group(5, data(2, "")), group(5, data(1, ""))), `{"delimited":{"explicit":"a"},"delimiteds":[{},{"explicit":""}]}`},

		{"a timestamp", "t.Known", embed(2, varint(1, 1), varint(2, 500_000_000)), `{"time":"1970-01-01T00:00:01.500Z"}`},
		{"a timestamp of no record", "t.Known", embed(2), `{"time":"1970-01-01T00:00:00Z"}`},
		{
			"the digits of a second", "t.Lists", cat(embed(19, varint(2, 120_000_000)), embed(19, varint(2, 1000)), embed(19, varint(2, 1)), embed(19, varint(2, 999_999_999))),
			`{"fTime":["1970-01-01T00:00:00.120Z","1970-01-01T00:00:00.000001Z","1970-01-01T00:00:00.000000001Z","1970-01-01T00:00:00.999999999Z"]}`,
		},
		{
			"the first and the last timestamp", "t.Lists", cat(embed(19, varint(1, -62135596800)), embed(19, varint(1, 253402300799), varint(2, 999999999))),
			`{"fTime":["0001-01-01T00:00:00Z","9999-12-31T23:59:59.999999999Z"]}`,
		},
		{"a duration", "t.Known", embed(3, varint(1, 90), varint(2, 10_000_000)), `{"span":"90.010s"}`},
		{"a negative duration", "t.Known", embed(3, varint(1, -1), varint(2, -500_000_000)), `{"span":"-1.500s"}`},
		{"a negative duration of less than a second", "t.Known", embed(3, varint(2, -1)), `{"span":"-0.000000001s"}`},
		{"the longest duration", "t.Known", embed(3, varint(1, 315576000000)), `{"span":"315576000000s"}`},
		{"a field mask", "t.Known", embed(4, data(1, "user.display_name"), data(1, "photo")), `{"mask":"user.displayName,photo"}`},
		{"a field mask of a name that JSON escapes", "t.Known", embed(4, data(1, "a\"b"), data(1, "*")), `{"mask":"a\"b,*"}`},
		{"a field mask without a path", "t.Known", embed(4), `{"mask":""}`},
		{"a struct", "t.Known", embed(5, embed(1, data(1, "a"), embed(2, varint(1, 0))), embed(1, data(1, "b"), embed(2, fixed64(2, math.Float64bits(1.5)))), embed(1, data(1, "a"), embed(2, varint(4, 1)))), `{"object":{"b":1.5,"a":true}}`},
		{"a struct without a member", "t.Known", embed(5), `{"object":{}}`},
		{
			"values of every kind", "t.Lists", cat(embed(20, varint(1, 0)), embed(20, fixed64(2, 0)), embed(20, data(3, "")), embed(20, varint(4, 0)), embed(20, embed(5)), embed(20, embed(6)), embed(20, embed(6, embed(1, data(3, "x"))))),
			`{"fValue":[null,0,"",false,{},[],["x"]]}`,
		},
		{"a list value", "t.Known", embed(7, embed(1, varint(1, 0)), embed(1, varint(4, 1))), `{"list":[null,true]}`},
		{"a list value without elements", "t.Known", embed(7), `{"list":[]}`},
		{"null in fields of every presence", "t.Optionals", cat(varint(17, 0), embed(18, varint(1, 0))), `{"fNull":null,"fValue":null}`},
		{"null without presence is left out", "t.Known", varint(8, 0), `{}`},
		{"null in a list and a map", "t.Lists", cat(varint(21, 0), varint(21, 0)), `{"fNull":[null,null]}`},
		{"a number that is no null", "t.Lists", varint(21, 4), `{"fNull":[4]}`},
		{"an empty message", "t.Known", embed(9), `{"empty":{}}`},
		{
			"wrappers", "t.Known", cat(embed(10, fixed64(1, math.Float64bits(1.5))), embed(11, fixed32(1, math.Float32bits(1.1))), embed(12, varint(1, 5)), embed(13, varint(1, 6)), embed(14, varint(1, 7)), embed(15, varint(1, 8)), embed(16, varint(1, 1)), embed(17, data(1, "x")), embed(18, data(1, "y"))),
			`{"wDouble":1.5,"wFloat":1.1,"wInt64":"5","wUint64":"6","wInt32":7,"wUint32":8,"wBool":true,"wString":"x","wBytes":"eQ=="}`,
		},
		{
			"wrappers without a value", "t.Known", cat(embed(10), embed(11), embed(12), embed(13), embed(14), embed(15), embed(16), embed(17), embed(18)),
			`{"wDouble":0,"wFloat":0,"wInt64":"0","wUint64":"0","wInt32":0,"wUint32":0,"wBool":false,"wString":"","wBytes":""}`,
		},
		{"an HTTP body inside a message", "t.Known", embed(19, data(1, "text/html"), data(2, "<p>")), `{"body":{"contentType":"text/html","data":"PHA+"}}`},

		{"a message in an Any", "t.Known", embed(1, packed("type.googleapis.com/t.Tree", data(1, "a"), varint(2, 5))), `{"any":{"@type":"type.googleapis.com/t.Tree","name":"a","size":"5"}}`},
		{"a message of no field in an Any", "t.Known", embed(1, packed("type.googleapis.com/t.Tree")), `{"any":{"@type":"type.googleapis.com/t.Tree"}}`},
		{"a type with a JSON form of its own in an Any", "t.Known", embed(1, packed("type.googleapis.com/google.protobuf.Duration", varint(1, 5))), `{"any":{"@type":"type.googleapis.com/google.protobuf.Duration","value":"5s"}}`},
		{"an empty message in an Any", "t.Known", embed(1, packed("type.googleapis.com/google.protobuf.Empty")), `{"any":{"@type":"type.googleapis.com/google.protobuf.Empty"}}`},
		{"an Any in an Any", "t.Known", embed(1, packed("x/google.protobuf.Any", packed("y/t.Tree", data(1, "a")))), `{"any":{"@type":"x/google.protobuf.Any","value":{"@type":"y/t.Tree","name":"a"}}}`},
		{"a type that no set declares in an Any", "t.Known", embed(1, packed("example.com/x.Y", varint(1, 5))), `{"any":{"@type":"example.com/x.Y","value":"CAU="}}`},
		{"a type that no set declares without content", "t.Known", embed(1, data(1, "example.com/x.Y")), `{"any":{"@type":"example.com/x.Y"}}`},
		{"an Any without a type", "t.Known", embed(1, data(2, "\x01")), `{"any":{"@type":"","value":"AQ=="}}`},
		{"an Any without anything", "t.Known", embed(1), `{"any":{}}`},
		{"an Any is the message itself", "google.protobuf.Any", packed("t.Tree", data(1, "a")), `{"@type":"t.Tree","name":"a"}`},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := s.json(t, tt.typ, tt.data); got != tt.want {
				t.Errorf("AppendJSON(%s, %x)\n got %s\nwant %s", tt.typ, tt.data, got, tt.want)
			}
		})
	}
}

// checkError compares an error of the package with the kind and the sentence
// that a test wants.
func checkError(t *testing.T, err error, kind message.Kind, want string) {
	t.Helper()
	var e *message.Error
	if !errors.As(err, &e) {
		t.Fatalf("error %v, want %s: %s", err, kind, want)
	}
	if e.Kind != kind || e.Error() != want {
		t.Errorf("error %s: %s\nwant  %s: %s", e.Kind, e, kind, want)
	}
}

func TestMessageWithoutJSON(t *testing.T) {
	s := newSchema(t)
	tests := []struct {
		name, typ string
		data      []byte
		kind      message.Kind
		want      string
	}{
		{"a tag that breaks off", "t.Tree", []byte{0x80}, message.NotMessage, "the message ends inside a record at byte 0"},
		{"a record that breaks off", "t.Tree", []byte("\x0a\x05abc"), message.NotMessage, "the message ends inside a record at byte 0"},
		{"a number that breaks off in a message", "t.Tree", cat(varint(2, 1), embed(3, []byte{0x10, 0x80})), message.NotMessage, `field "left" ends inside a record at byte 4`},
		{"a packed number that breaks off", "t.Lists", data(3, "\x01\x80"), message.NotMessage, `field "f_int32" ends inside a number at byte 3`},
		{"a field number of zero", "t.Tree", []byte{0x00, 0x00}, message.NotMessage, "the message holds bytes that are no protobuf record at byte 0"},
		{"the end of a group that did not begin", "t.Tree", []byte{0x0c}, message.NotMessage, "the message holds bytes that are no protobuf record at byte 0"},
		{"a string that is no UTF-8", "t.Tree", embed(3, data(1, "a\xff")), message.NoJSON, `field "left.name" is a string that is no valid UTF-8 at byte 4`},
		{"a key that is no UTF-8", "t.Maps", embed(1, data(1, "\xff")), message.NoJSON, `field "f_string{0}" is a string that is no valid UTF-8 at byte 4`},
		{"a type URL that is no UTF-8", "t.Known", embed(1, data(1, "\xff")), message.NoJSON, `field "any" has a type URL that is no valid UTF-8 at byte 4`},
		{
			"a timestamp before the year 1", "t.Known", embed(2, varint(1, -62135596801)), message.NoJSON,
			`field "time" is a google.protobuf.Timestamp outside the years 1 to 9999, or with nanoseconds that are no part of a second at byte 2`,
		},
		{
			"a timestamp after the year 9999", "t.Lists", embed(19, varint(1, 253402300800)), message.NoJSON,
			`field "f_time[0]" is a google.protobuf.Timestamp outside the years 1 to 9999, or with nanoseconds that are no part of a second at byte 3`,
		},
		{
			"a timestamp with negative nanoseconds", "t.Known", embed(2, varint(1, 1), varint(2, -1)), message.NoJSON,
			`field "time" is a google.protobuf.Timestamp outside the years 1 to 9999, or with nanoseconds that are no part of a second at byte 2`,
		},
		{
			"a timestamp with a second of nanoseconds", "t.Known", embed(2, varint(2, 1_000_000_000)), message.NoJSON,
			`field "time" is a google.protobuf.Timestamp outside the years 1 to 9999, or with nanoseconds that are no part of a second at byte 2`,
		},
		{
			"a duration that is too long", "t.Known", embed(3, varint(1, 315576000001)), message.NoJSON,
			`field "span" is a google.protobuf.Duration over 10,000 years, or with nanoseconds that are no part of its last second at byte 2`,
		},
		{
			"a duration that is too long the other way", "t.Known", embed(3, varint(1, -315576000001)), message.NoJSON,
			`field "span" is a google.protobuf.Duration over 10,000 years, or with nanoseconds that are no part of its last second at byte 2`,
		},
		{
			"a duration of two signs", "t.Known", embed(3, varint(1, 1), varint(2, -1)), message.NoJSON,
			`field "span" is a google.protobuf.Duration over 10,000 years, or with nanoseconds that are no part of its last second at byte 2`,
		},
		{
			"a duration of two signs the other way", "t.Known", embed(3, varint(1, -1), varint(2, 1)), message.NoJSON,
			`field "span" is a google.protobuf.Duration over 10,000 years, or with nanoseconds that are no part of its last second at byte 2`,
		},
		{
			"a mask path in upper case", "t.Known", embed(4, data(1, "ok"), data(1, "displayName")), message.NoJSON,
			`field "mask" is a google.protobuf.FieldMask with a path that is empty or does not read back from its lowerCamelCase form at byte 8`,
		},
		{
			"a mask path with two underscores", "t.Known", embed(4, data(1, "a__b")), message.NoJSON,
			`field "mask" is a google.protobuf.FieldMask with a path that is empty or does not read back from its lowerCamelCase form at byte 4`,
		},
		{
			"a mask path with an underscore before a digit", "t.Known", embed(4, data(1, "a_1")), message.NoJSON,
			`field "mask" is a google.protobuf.FieldMask with a path that is empty or does not read back from its lowerCamelCase form at byte 4`,
		},
		{
			"a mask path that ends with an underscore", "t.Known", embed(4, data(1, "a_")), message.NoJSON,
			`field "mask" is a google.protobuf.FieldMask with a path that is empty or does not read back from its lowerCamelCase form at byte 4`,
		},
		{
			"a mask path with a comma", "t.Known", embed(4, data(1, "a,b")), message.NoJSON,
			`field "mask" is a google.protobuf.FieldMask with a path that is empty or does not read back from its lowerCamelCase form at byte 4`,
		},
		{
			"a mask path with a space", "t.Known", embed(4, data(1, "a b")), message.NoJSON,
			`field "mask" is a google.protobuf.FieldMask with a path that is empty or does not read back from its lowerCamelCase form at byte 4`,
		},
		{
			"a mask path with a line break", "t.Known", embed(4, data(1, "a\n")), message.NoJSON,
			`field "mask" is a google.protobuf.FieldMask with a path that is empty or does not read back from its lowerCamelCase form at byte 4`,
		},
		{
			"a mask path that is no UTF-8", "t.Known", embed(4, data(1, "a\xff")), message.NoJSON,
			`field "mask" is a google.protobuf.FieldMask with a path that is empty or does not read back from its lowerCamelCase form at byte 4`,
		},
		{
			"a mask path that is empty", "t.Known", embed(4, data(1, "")), message.NoJSON,
			`field "mask" is a google.protobuf.FieldMask with a path that is empty or does not read back from its lowerCamelCase form at byte 4`,
		},
		{"a value of nothing", "t.Known", embed(6), message.NoJSON, `field "value" is a google.protobuf.Value without a value at byte 2`},
		{"a value of nothing in a map entry", "t.Maps", embed(17, data(1, "a")), message.NoJSON, `field "f_value{0}" is a google.protobuf.Value without a value`},
		{"a value that is no number", "t.Known", embed(6, fixed64(2, math.Float64bits(math.NaN()))), message.NoJSON, `field "value" is a google.protobuf.Value of a number that is not finite at byte 2`},
		{"a value that is infinite", "t.Known", embed(7, embed(1, fixed64(2, math.Float64bits(math.Inf(-1))))), message.NoJSON, `field "list[0]" is a google.protobuf.Value of a number that is not finite at byte 4`},
		{"an Any whose content breaks off", "t.Known", embed(1, data(1, "x/t.Tree"), data(2, "\x0a")), message.NotMessage, `field "any" ends inside a record at byte 14`},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			before := []byte("before")
			got, err := s.codec.AppendJSON(before, s.message(t, tt.typ), tt.data, noLimit)
			checkError(t, err, tt.kind, tt.want)
			if string(got) != "before" {
				t.Errorf("AppendJSON leaves %q in dst, want what was there", got)
			}
		})
	}
}

// nest returns the encoded message whose JSON form nests n objects.
func nest(n int) []byte {
	var b []byte
	for range n - 1 {
		b = embed(3, b)
	}
	return b
}

func TestDepthOfTheJSONForm(t *testing.T) {
	s := newSchema(t)
	if got, want := s.json(t, "t.Tree", nest(64)), strings.Repeat(`{"left":`, 63)+"{}"+strings.Repeat("}", 63); got != want {
		t.Errorf("64 levels are %s, want %s", got, want)
	}
	_, err := s.codec.AppendJSON(nil, s.message(t, "t.Tree"), nest(65), noLimit)
	checkError(t, err, message.NoJSON, `field "left.left.left.left.left.left.....left.left.left.left.left.left" nests deeper than the 64 levels of a JSON text`)
}

// TestLimitOfTheJSONForm gives a JSON form exactly the bytes it needs, and one
// less, for a value of every kind at the end.
func TestLimitOfTheJSONForm(t *testing.T) {
	s := newSchema(t)
	tests := []struct {
		name, typ string
		data      []byte
	}{
		{"a number", "t.Scalars", varint(3, 12345)},
		{"a 64-bit number", "t.Scalars", varint(4, 12345)},
		{"an enum", "t.Scalars", varint(16, 1)},
		{"a string", "t.Scalars", data(14, strings.Repeat("x", 100))},
		{"a string of escapes", "t.Scalars", data(14, strings.Repeat("\x01", 100))},
		{"bytes", "t.Scalars", data(15, strings.Repeat("x", 100))},
		{"a list", "t.Lists", data(3, strings.Repeat("\x01", 100))},
		{"a map", "t.Maps", cat(embed(1, data(1, "a")), embed(1, data(1, "b")))},
		{"messages", "t.Lists", cat(embed(18), embed(18))},
		{"a time", "t.Known", embed(2, varint(1, 1))},
		{"a mask", "t.Known", embed(4, data(1, "a_b"), data(1, "c"))},
		{"an Any", "t.Known", embed(1, data(1, "x/t.Tree"), embed(2, data(1, "a")))},
		{"an opaque Any", "t.Known", embed(1, data(1, "x/t.Nothing"), data(2, "abc"))},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			want := s.json(t, tt.typ, tt.data)
			got, err := s.codec.AppendJSON([]byte("before"), s.message(t, tt.typ), tt.data, len(want))
			if err != nil || string(got) != "before"+want {
				t.Errorf("with a limit of %d bytes: %s, %v", len(want), got, err)
			}
			_, err = s.codec.AppendJSON([]byte("before"), s.message(t, tt.typ), tt.data, len(want)-1)
			var e *message.Error
			if !errors.As(err, &e) || e.Kind != message.TooLarge {
				t.Errorf("with a limit of %d bytes: %v, want an error that it is too large", len(want)-1, err)
			}
		})
	}
}

func TestFieldToJSON(t *testing.T) {
	s := newSchema(t)
	tests := []struct {
		name, typ, field string
		data             []byte
		want             string
	}{
		{"a message", "t.Tree", "left", cat(data(1, "x"), embed(3, data(1, "a"))), `{"name":"a"}`},
		{"a scalar", "t.Tree", "name", cat(data(1, "x"), embed(3, data(1, "a"))), `"x"`},
		{"a list", "t.Tree", "nodes", cat(embed(5, data(1, "a")), data(1, "x"), embed(5)), `[{"name":"a"},{}]`},
		{"a map", "t.Tree", "named", embed(6, data(1, "k"), embed(2)), `{"k":{}}`},
		{"a well-known type", "t.Known", "time", embed(2), `"1970-01-01T00:00:00Z"`},
		{"null", "t.Known", "value", embed(6, varint(1, 0)), `null`},
		{"a message that is not set", "t.Tree", "left", data(1, "x"), `null`},
		{"a string that is not set", "t.Tree", "name", nil, `""`},
		{"a number that is not set", "t.Tree", "size", nil, `"0"`},
		{"a number with its default value", "t.Tree", "size", varint(2, 0), `"0"`},
		{"an enum that is not set", "t.Scalars", "f_color", nil, `"COLOR_UNSPECIFIED"`},
		{"a boolean that is not set", "t.Scalars", "f_bool", nil, `false`},
		{"bytes that are not set", "t.Scalars", "f_bytes", nil, `""`},
		{"an optional field that is not set", "t.Optionals", "f_int32", nil, `null`},
		{"an optional field with its default value", "t.Optionals", "f_int32", varint(3, 0), `0`},
		{"a list that is not set", "t.Tree", "nodes", nil, `[]`},
		{"a list that is empty", "t.Lists", "f_int32", data(3, ""), `[]`},
		{"a map that is not set", "t.Tree", "named", nil, `{}`},
		{"a field of a oneof that another one took", "t.Choice", "text", cat(data(1, "x"), varint(2, 1)), `null`},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			m := s.message(t, tt.typ)
			got, err := s.codec.AppendFieldJSON([]byte("before "), m, m.ByName(tt.field), tt.data, noLimit)
			if err != nil || string(got) != "before "+tt.want {
				t.Errorf("AppendFieldJSON(%s.%s) = %s, %v, want %s", tt.typ, tt.field, got, err, tt.want)
			}
		})
	}
	m := s.message(t, "t.Tree")
	_, err := s.codec.AppendFieldJSON(nil, m, m.ByName("left"), embed(3, data(1, "\xff")), noLimit)
	checkError(t, err, message.NoJSON, `field "left.name" is a string that is no valid UTF-8 at byte 4`)
}
