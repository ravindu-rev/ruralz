// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package message_test

import (
	"bytes"
	"errors"
	"fmt"
	"math"
	"math/rand/v2"
	"strings"
	"testing"

	"google.golang.org/protobuf/encoding/protojson"
	"google.golang.org/protobuf/proto"

	"github.com/ravindu-rev/ruralz/internal/grpc/message"
)

func TestJSONToMessage(t *testing.T) {
	s := newSchema(t)
	packed := func(url string, content ...[]byte) []byte { return cat(data(1, url), embed(2, content...)) }
	number := func(v float64) []byte { return fixed64(2, math.Float64bits(v)) }
	tests := []struct {
		name, typ, text string
		want            []byte
	}{
		{"no member", "t.Scalars", ` { } `, nil},
		{"every name of a field", "t.Lists", `{"fInt32":[1],"f_int64":["2"]}`, cat(data(3, "\x01"), data(4, "\x02"))},
		{"a json_name and the name beside it", "t.Scalars", `{"other-name":"x"}`, data(17, "x")},
		{"the name of a field with a json_name", "t.Scalars", `{"renamed":"x"}`, data(17, "x")},
		{"a name with escapes", "t.Scalars", `{"\u0066Int32":7}`, varint(3, 7)},

		{
			"an integer in every form", "t.Lists", `{"loose":[1,"2",3.0,"4.0",5e0,"60e-1",0.7e1,-0,"-0",800e-2]}`,
			cat(varint(17, 1), varint(17, 2), varint(17, 3), varint(17, 4), varint(17, 5), varint(17, 6), varint(17, 7), varint(17, 0), varint(17, 0), varint(17, 8)),
		},
		{"the edges of an int32", "t.Lists", `{"loose":[2147483647,-2147483648,2.147483647e9]}`, cat(varint(17, math.MaxInt32), varint(17, math.MinInt32), varint(17, math.MaxInt32))},
		{
			"the edges of an int64, as strings and as numbers", "t.Lists", `{"fInt64":["9223372036854775807",-9223372036854775808,9007199254740993]}`,
			data(4, cat(varint(4, math.MaxInt64)[1:], varint(4, math.MinInt64)[1:], varint(4, 1<<53+1)[1:])),
		},
		{"the edges of a uint32", "t.Lists", `{"fUint32":[4294967295,"0",-0]}`, data(5, cat(varint(5, math.MaxUint32)[1:], []byte{0, 0}))},
		{"the edges of a uint64", "t.Lists", `{"fUint64":["18446744073709551615",18446744073709551615,0]}`, data(6, cat(varint(6, -1)[1:], varint(6, -1)[1:], []byte{0}))},
		{"the edges of a sint32", "t.Scalars", `{"fSint32":-2147483648}`, varint(7, math.MaxUint32)},
		{"the edges of a sint64", "t.Scalars", `{"fSint64":"-9223372036854775808"}`, varint(8, -1)},
		{"the edges of a fixed32", "t.Scalars", `{"fFixed32":4294967295}`, fixed32(9, math.MaxUint32)},
		{"the edges of a fixed64", "t.Scalars", `{"fFixed64":"18446744073709551615"}`, fixed64(10, math.MaxUint64)},
		{"the edges of an sfixed32", "t.Scalars", `{"fSfixed32":-2147483648}`, fixed32(11, 1<<31)},
		{"the edges of an sfixed64", "t.Scalars", `{"fSfixed64":"-9223372036854775808"}`, fixed64(12, 1<<63)},
		{"a double in every form", "t.Lists", `{"fDouble":[1.5,"1.5",15e-1,"0.15e1"]}`, data(1, strings.Repeat(string(fixed64(1, math.Float64bits(1.5))[1:]), 4))},
		{
			"doubles that are no numbers", "t.Lists", `{"fDouble":["NaN","Infinity","-Infinity"]}`,
			data(1, cat(fixed64(1, math.Float64bits(math.NaN()))[1:], fixed64(1, math.Float64bits(math.Inf(1)))[1:], fixed64(1, math.Float64bits(math.Inf(-1)))[1:])),
		},
		{"a double too small for one", "t.Optionals", `{"fDouble":1e-400}`, fixed64(1, 0)},
		{"a negative zero", "t.Scalars", `{"fDouble":-0.0}`, fixed64(1, 1<<63)},
		{"the edges of a double", "t.Lists", `{"fDouble":[1.7976931348623157e308,5e-324]}`, data(1, cat(fixed64(1, math.Float64bits(math.MaxFloat64))[1:], fixed64(1, 1)[1:]))},
		{
			"the edges of a float", "t.Lists", `{"fFloat":[3.4028235e38,1.4e-45,0.1,"NaN","-Infinity"]}`,
			data(2, cat(fixed32(2, math.Float32bits(math.MaxFloat32))[1:], fixed32(2, 1)[1:], fixed32(2, math.Float32bits(0.1))[1:], fixed32(2, 0x7FC00000)[1:], fixed32(2, 0xFF800000)[1:])),
		},
		{"booleans", "t.Lists", `{"fBool":[true,false]}`, data(13, "\x01\x00")},
		{"a string with escapes", "t.Scalars", `{"fString":"\"\\\/\b\f\n\r\t\u00e9\ud83d\ude00\u0000"}`, data(14, "\"\\/\b\f\n\r\té😀\x00")},
		{"a long string with escapes", "t.Scalars", `{"fString":"\n` + strings.Repeat("x", 200) + `"}`, data(14, "\n"+strings.Repeat("x", 200))},
		{"bytes in the standard alphabet", "t.Lists", `{"fBytes":["+/+/Pg==","+/+/Pg","","\u002b\/+/"]}`, cat(data(15, "\xfb\xff\xbf>"), data(15, "\xfb\xff\xbf>"), data(15, ""), data(15, "\xfb\xff\xbf"))},
		{"bytes in the alphabet of URLs", "t.Lists", `{"fBytes":["-_-_Pg==","-_-_Pg"]}`, cat(data(15, "\xfb\xff\xbf>"), data(15, "\xfb\xff\xbf>"))},
		{"enum values by name and number", "t.Lists", `{"fColor":["RED","NAVY","BLUE",-1,77,1.0]}`, data(16, cat([]byte{1, 2, 2}, varint(1, -1)[1:], []byte{77, 1}))},

		{"defaults without presence are left out", "t.Scalars", `{"fInt32":0,"fString":"","fDouble":0,"fBool":false,"fColor":0,"fBytes":"","fInt64":"0","fFixed32":0}`, nil},
		{"defaults with presence are kept", "t.Optionals", `{"fInt32":0,"fString":"","fColor":"COLOR_UNSPECIFIED"}`, cat(varint(3, 0), data(14, ""), varint(16, 0))},
		{"null leaves a field unset", "t.Optionals", `{"fInt32":null,"fString":null,"fDouble":1}`, fixed64(1, math.Float64bits(1))},
		{"null leaves a list, a map and a message unset", "t.Tree", `{"nodes":null,"named":null,"left":null,"name":"a"}`, data(1, "a")},
		{"a list as it is declared", "t.Lists", `{"fInt32":[1,2],"loose":[1,2]}`, cat(data(3, "\x01\x02"), varint(17, 1), varint(17, 2))},
		{"an empty list and an empty map", "t.Tree", `{"nodes":[],"named":{}}`, nil},
		{"an empty list that is packed", "t.Lists", `{"fInt32":[]}`, nil},
		{"a long packed list", "t.Lists", `{"fInt32":[` + strings.TrimSuffix(strings.Repeat("1,", 200), ",") + `]}`, data(3, strings.Repeat("\x01", 200))},
		{"messages", "t.Tree", `{"left":{"name":"a","left":{}},"nodes":[{},{"size":"5"}]}`, cat(embed(3, data(1, "a"), embed(3)), embed(5), embed(5, varint(2, 5)))},
		{
			"a message of more bytes than its length had room for", "t.Tree", `{"left":{"left":{"name":"` + strings.Repeat("x", 20000) + `"},"size":1},"name":"y"}`,
			cat(embed(3, embed(3, data(1, strings.Repeat("x", 20000))), varint(2, 1)), data(1, "y")),
		},
		{"a oneof", "t.Choice", `{"tree":{"name":"a"},"text":null,"first":"","other":"o"}`, cat(embed(3, data(1, "a")), data(9, ""), data(8, "o"))},
		{"null in a oneof where it is a value", "t.Choice", `{"nothing":null}`, varint(4, 0)},
		{"a value of a oneof that is null", "t.Choice", `{"anything":null}`, embed(5, varint(1, 0))},

		{"a map", "t.Maps", `{"fString":{"a":"x","":""},"fInt32":{"5":0}}`, cat(embed(1, data(1, "a"), data(2, "x")), embed(1, data(1, ""), data(2, "")), embed(2, varint(1, 5), varint(2, 0)))},
		{
			"keys of every kind", "t.Maps", `{"fInt32":{"-1":1},"fInt64":{"-9223372036854775808":1},"fUint32":{"4294967295":1},"fUint64":{"18446744073709551615":1},"fSint32":{"-1":1},"fSint64":{"-1":1},"fFixed32":{"8":1},"fFixed64":{"9":1},"fSfixed32":{"-1":1},"fSfixed64":{"-1":1},"fBool":{"true":true,"false":false}}`,
			cat(embed(2, varint(1, -1), varint(2, 1)), embed(3, varint(1, math.MinInt64), varint(2, 1)), embed(4, varint(1, math.MaxUint32), varint(2, 1)), embed(5, varint(1, -1), varint(2, 1)),
				embed(6, varint(1, 1), varint(2, 2)), embed(7, varint(1, 1), varint(2, 2)), embed(8, fixed32(1, 8), fixed32(2, 1)), embed(9, fixed64(1, 9), fixed64(2, 1)),
				embed(10, fixed32(1, math.MaxUint32), fixed32(2, 1)), embed(11, fixed64(1, math.MaxUint64), fixed64(2, 1)), embed(12, varint(1, 1), varint(2, 1)), embed(12, varint(1, 0), varint(2, 0))),
		},
		{
			"a map of messages", "t.Maps", `{"fTree":{"a":{"name":"x"}},"fTime":{"b":"1970-01-01T00:00:01Z"},"fNull":{"c":null},"fValue":{"d":null}}`,
			cat(embed(15, data(1, "a"), embed(2, data(1, "x"))), embed(16, data(1, "b"), embed(2, varint(1, 1))), embed(20, data(1, "c"), varint(2, 0)), embed(17, data(1, "d"), embed(2, varint(1, 0)))),
		},

		{"groups", "t.two.Old", `{"id":"x","box":{"label":"l","inner":{"id":"y"}},"item":[{"n":1},{}]}`, cat(data(1, "x"), group(3, data(1, "l"), embed(2, data(1, "y"))), group(4, varint(1, 1)), group(4))},
		{"extensions", "t.two.Old", `{"id":"x","[t.two.note]":"n","[t.two.marks]":["1",2],"[t.two.sub]":{"id":"y"}}`, cat(data(1, "x"), data(100, "n"), varint(101, 1), varint(101, 2), embed(102, data(1, "y")))},
		{"a number that a closed enum does not declare", "t.two.Old", `{"id":"","closed":9}`, cat(data(1, ""), varint(7, 9))},
		{
			"delimited messages of an edition", "t.edition.Mixed", `{"needed":"n","delimited":{"needed":""},"delimiteds":[{"needed":"m"}],"loose":[1],"tight":[1],"implicit":""}`,
			cat(data(3, "n"), group(4, data(3, "")), group(5, data(3, "m")), varint(6, 1), data(7, "\x01")),
		},

		{
			"times in every form", "t.Lists", `{"fTime":["1970-01-01T00:00:01Z","1970-01-01T00:00:01.5Z","1970-01-01T00:00:01.000000001Z","1970-01-01T01:00:01+01:00","1969-12-31T18:30:01-05:30","1970-01-01T00:00:01.10+00:00","1970-01-01T00:00:01-00:00"]}`,
			cat(embed(19, varint(1, 1)), embed(19, varint(1, 1), varint(2, 500_000_000)), embed(19, varint(1, 1), varint(2, 1)), embed(19, varint(1, 1)), embed(19, varint(1, 1)), embed(19, varint(1, 1), varint(2, 100_000_000)), embed(19, varint(1, 1))),
		},
		{
			"the edges of a time", "t.Lists", `{"fTime":["0001-01-01T00:00:00Z","9999-12-31T23:59:59.999999999Z","2000-02-29T00:00:00Z","1969-12-31T23:59:59.5Z"]}`,
			cat(embed(19, varint(1, -62135596800)), embed(19, varint(1, 253402300799), varint(2, 999999999)), embed(19, varint(1, 951782400)), embed(19, varint(1, -1), varint(2, 500_000_000))),
		},
		{"a time with an escape", "t.Known", `{"time":"1970-01-01T00\u003a00:00Z"}`, embed(2)},
		{"durations", "t.Known", `{"span":"-1.5s"}`, embed(3, varint(1, -1), varint(2, -500_000_000))},
		{"a duration of less than a second", "t.Known", `{"span":"-0.000000001s"}`, embed(3, varint(2, -1))},
		{"the longest duration", "t.Known", `{"span":"315576000000.999999999s"}`, embed(3, varint(1, 315576000000), varint(2, 999999999))},
		{"no duration", "t.Known", `{"span":"0s"}`, embed(3)},
		{"a field mask", "t.Known", `{"mask":"user.displayName,photo,*"}`, embed(4, data(1, "user.display_name"), data(1, "photo"), data(1, "*"))},
		{"a field mask without a path", "t.Known", `{"mask":""}`, embed(4)},
		{
			"a struct", "t.Known", `{"object":{"a":null,"b":[1,"x",true,{"c":{}}]}}`,
			embed(5, embed(1, data(1, "a"), embed(2, varint(1, 0))), embed(1, data(1, "b"), embed(2, embed(6, embed(1, number(1)), embed(1, data(3, "x")), embed(1, varint(4, 1)), embed(1, embed(5, embed(1, data(1, "c"), embed(2, embed(5))))))))),
		},
		{"values of every kind", "t.Lists", `{"fValue":[null,0,"",false,{},[]]}`, cat(embed(20, varint(1, 0)), embed(20, number(0)), embed(20, data(3, "")), embed(20, varint(4, 0)), embed(20, embed(5)), embed(20, embed(6)))},
		{"an integer in a value is a double", "t.Known", `{"value":9007199254740993}`, embed(6, number(9007199254740992))},
		{"a list value", "t.Known", `{"list":[null,[]]}`, embed(7, embed(1, varint(1, 0)), embed(1, embed(6)))},
		{"nulls in a list", "t.Lists", `{"fNull":[null,"NULL_VALUE",0,5]}`, data(21, "\x00\x00\x00\x05")},
		{"null is a value of its enum with presence", "t.Optionals", `{"fNull":null}`, varint(17, 0)},
		{
			"wrappers", "t.Known", `{"wDouble":1.5,"wFloat":"NaN","wInt64":"5","wUint64":6,"wInt32":"7","wUint32":8,"wBool":true,"wString":"x","wBytes":"eQ"}`,
			cat(embed(10, fixed64(1, math.Float64bits(1.5))), embed(11, fixed32(1, 0x7FC00000)), embed(12, varint(1, 5)), embed(13, varint(1, 6)), embed(14, varint(1, 7)), embed(15, varint(1, 8)), embed(16, varint(1, 1)), embed(17, data(1, "x")), embed(18, data(1, "y"))),
		},
		{"wrappers of defaults", "t.Known", `{"wInt64":0,"wString":"","wBool":false,"wInt32":null}`, cat(embed(12), embed(17), embed(16))},
		{"an HTTP body inside a message", "t.Known", `{"body":{"contentType":"a/b","data":"eA=="}}`, embed(19, data(1, "a/b"), data(2, "x"))},

		{"a message in an Any", "t.Known", `{"any":{"@type":"x/t.Tree","name":"a"}}`, embed(1, packed("x/t.Tree", data(1, "a")))},
		{
			"the type of an Any after its members, inside others", "t.Known", `{"any":{"name":"a","left":{"name":"@type"},"@type":"x/t.Tree"},"value":{"@type":5}}`,
			cat(embed(1, packed("x/t.Tree", data(1, "a"), embed(3, data(1, "@type")))), embed(6, embed(5, embed(1, data(1, "@type"), embed(2, number(5)))))),
		},
		{
			"an Any in an Any, the types last", "t.Known", `{"any":{"value":{"value":{"name":"a","@type":"x/t.Tree"},"@type":"y/google.protobuf.Any"},"@type":"z/google.protobuf.Any"}}`,
			embed(1, packed("z/google.protobuf.Any", packed("y/google.protobuf.Any", packed("x/t.Tree", data(1, "a"))))),
		},
		{"the name @type with an escape", "t.Known", `{"any":{"\u0040type":"x\/t.Tree","name":"a"}}`, embed(1, packed("x/t.Tree", data(1, "a")))},
		{"a type with a JSON form of its own in an Any", "t.Known", `{"any":{"value":"5s","@type":"x/google.protobuf.Duration"}}`, embed(1, packed("x/google.protobuf.Duration", varint(1, 5)))},
		{"a null value in an Any", "t.Known", `{"any":{"value":null,"@type":"x/google.protobuf.Value"}}`, embed(1, packed("x/google.protobuf.Value", varint(1, 0)))},
		{"an empty message in an Any", "t.Lists", `{"fAny":[{"@type":"x/google.protobuf.Empty"},{"@type":"x/google.protobuf.Empty","value":{}}]}`, cat(embed(22, data(1, "x/google.protobuf.Empty")), embed(22, data(1, "x/google.protobuf.Empty")))},
		{"a message of no field in an Any", "t.Known", `{"any":{"@type":"x/t.Tree"}}`, embed(1, data(1, "x/t.Tree"))},
		{"a type that no set declares in an Any", "t.Known", `{"any":{"@type":"x/a.B","value":"CAU="}}`, embed(1, packed("x/a.B", varint(1, 5)))},
		{"an Any without a type", "t.Known", `{"any":{"@type":"","value":"AQ=="}}`, embed(1, data(2, "\x01"))},
		{"an Any without anything", "t.Known", `{"any":{}}`, embed(1)},
		{"an Any with a long message", "t.Known", `{"any":{"@type":"x/t.Tree","name":"` + strings.Repeat("a", 300) + `"}}`, embed(1, packed("x/t.Tree", data(1, strings.Repeat("a", 300))))},
		{"an Any is the message itself", "google.protobuf.Any", `{"@type":"t.Tree","name":"a"}`, packed("t.Tree", data(1, "a"))},
		{"a message in an Any that lacks a required field", "t.Known", `{"any":{"@type":"x/t.two.Old","size":1}}`, embed(1, packed("x/t.two.Old", varint(2, 1)))},
		{
			"a message in an Any that lacks required fields deep inside", "t.Known", `{"any":{"@type":"x/google.protobuf.Any","value":{"olds":[{},{"size":1}],"@type":"x/t.two.Needs"}}}`,
			embed(1, packed("x/google.protobuf.Any", packed("x/t.two.Needs", embed(2), embed(2, varint(2, 1))))),
		},
		{"a struct is the message itself", "google.protobuf.Struct", `{"@type":"t.Tree"}`, embed(1, data(1, "@type"), embed(2, data(3, "t.Tree")))},
		{"a wrapper is the message itself", "google.protobuf.StringValue", `"x"`, data(1, "x")},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := s.wire(t, tt.typ, tt.text); !bytes.Equal(got, tt.want) {
				t.Errorf("AppendWire(%s, %s)\n got %x\nwant %x", tt.typ, tt.text, got, tt.want)
			}
		})
	}
}

func TestJSONThatDoesNotFit(t *testing.T) {
	s := newSchema(t)
	const time = `is no time of RFC 3339 such as 2006-01-02T15:04:05.5Z of the years 1 to 9999`
	const span = `is no duration in seconds such as 1.5s of at most 10,000 years`
	const mask = `is no list of field paths in lowerCamelCase, separated by commas`
	tests := []struct {
		name, typ, text string
		kind            message.Kind
		want            string
	}{
		{"no text", "t.Tree", ``, message.NotJSON, "the JSON text is not strict JSON: unexpected end of input at byte 0"},
		{"a text that breaks off", "t.Tree", `{"name":"a"`, message.NotJSON, "the JSON text is not strict JSON: unexpected end of input at byte 11"},
		{"a member twice", "t.Tree", `{"name":"a","name":"b"}`, message.NotJSON, "the JSON text is not strict JSON: duplicate object member name at byte 12"},
		{"a member twice in a struct", "t.Known", `{"object":{"a":1,"\u0061":2}}`, message.NotJSON, "the JSON text is not strict JSON: duplicate object member name at byte 17"},
		{"a string that is no UTF-8", "t.Tree", "{\"name\":\"\xff\"}", message.NotJSON, "the JSON text is not strict JSON: invalid UTF-8 at byte 9"},
		{"half a surrogate pair", "t.Tree", `{"name":"\ud800"}`, message.NotJSON, "the JSON text is not strict JSON: unpaired surrogate escape at byte 9"},
		{"more than 64 levels", "t.Known", `{"value":` + strings.Repeat("[", 64) + strings.Repeat("]", 64) + `}`, message.NotJSON, "the JSON text is not strict JSON: nesting too deep at byte 72"},
		{"what is no JSON comes before what does not fit", "t.Tree", `{"nothing":1,"name":}`, message.NotJSON, "the JSON text is not strict JSON: invalid character at start of value at byte 20"},

		{"no object", "t.Tree", `[]`, message.Mismatch, "the message is no object at byte 0"},
		{"null is no message", "t.Tree", `null`, message.Mismatch, "the message is no object at byte 0"},
		{"a member of no field", "t.Tree", `{"left":{"color":1}}`, message.Mismatch, `field "left" has a member that is no field of message "t.Tree" at byte 9`},
		{"a member of no field that is null", "t.Tree", `{"color":null}`, message.Mismatch, `the message has a member that is no field of message "t.Tree" at byte 1`},
		{"names compare with their case", "t.Tree", `{"Name":"x"}`, message.Mismatch, `the message has a member that is no field of message "t.Tree" at byte 1`},
		{"a field by both of its names", "t.Lists", `{"fInt32":[1],"fInt64":[1],"f_int32":[2]}`, message.Mismatch, `field "f_int32" occurs twice, by two of its names at byte 27`},
		{"a field by both of its names, once null", "t.Lists", `{"fInt32":null,"f_int32":[2]}`, message.Mismatch, `field "f_int32" occurs twice, by two of its names at byte 15`},
		{"a field of a nested message by both of its names", "t.Known", `{"body":{"contentType":"","content_type":""}}`, message.Mismatch, `field "body.content_type" occurs twice, by two of its names at byte 26`},
		{"two fields of a oneof", "t.Choice", `{"text":"","first":"","number":0}`, message.Mismatch, `field "number" is the second field of oneof "kind", which holds one at byte 22`},
		{"two fields of a oneof, one a null", "t.Choice", `{"nothing":null,"anything":null}`, message.Mismatch, `field "anything" is the second field of oneof "kind", which holds one at byte 16`},

		{"a string for a message", "t.Tree", `{"left":"x"}`, message.Mismatch, `field "left" is no object at byte 8`},
		{"an object for a list", "t.Tree", `{"nodes":{}}`, message.Mismatch, `field "nodes" is no list at byte 9`},
		{"a value for a list", "t.Lists", `{"fInt32":1}`, message.Mismatch, `field "f_int32" is no list at byte 10`},
		{"a list for a map", "t.Tree", `{"named":[]}`, message.Mismatch, `field "named" is no object at byte 9`},
		{"null in a list", "t.Lists", `{"fInt32":[1,null]}`, message.Mismatch, `field "f_int32[1]" is null, which stands for a field that is not set at byte 13`},
		{"null in a list of messages", "t.Tree", `{"nodes":[null]}`, message.Mismatch, `field "nodes[0]" is null, which stands for a field that is not set at byte 10`},
		{"null in a map", "t.Tree", `{"named":{"a":{},"b":null}}`, message.Mismatch, `field "named{1}" is null, which stands for a field that is not set at byte 21`},

		{"a string for an integer", "t.Scalars", `{"fInt32":"x"}`, message.Mismatch, `field "f_int32" is no integer at byte 10`},
		{"an empty string for an integer", "t.Scalars", `{"fInt32":""}`, message.Mismatch, `field "f_int32" is no integer at byte 10`},
		{"a string with a space for an integer", "t.Scalars", `{"fInt32":" 1"}`, message.Mismatch, `field "f_int32" is no integer at byte 10`},
		{"a string with a plus for an integer", "t.Scalars", `{"fInt32":"+1"}`, message.Mismatch, `field "f_int32" is no integer at byte 10`},
		{"a string with a leading zero for an integer", "t.Scalars", `{"fInt32":"01"}`, message.Mismatch, `field "f_int32" is no integer at byte 10`},
		{"a hexadecimal string for an integer", "t.Scalars", `{"fInt32":"0x1"}`, message.Mismatch, `field "f_int32" is no integer at byte 10`},
		{"a boolean for an integer", "t.Scalars", `{"fInt32":true}`, message.Mismatch, `field "f_int32" is no number at byte 10`},
		{"a fraction for an integer", "t.Scalars", `{"fInt32":1.5}`, message.Mismatch, `field "f_int32" is no integer at byte 10`},
		{"a fraction by its exponent", "t.Scalars", `{"fInt32":15e-1}`, message.Mismatch, `field "f_int32" is no integer at byte 10`},
		{"beyond an int32", "t.Scalars", `{"fInt32":2147483648}`, message.Mismatch, `field "f_int32" is outside the range of a 32-bit integer at byte 10`},
		{"below an int32", "t.Scalars", `{"fSint32":-2147483649}`, message.Mismatch, `field "f_sint32" is outside the range of a 32-bit integer at byte 11`},
		{"beyond an sfixed32", "t.Scalars", `{"fSfixed32":1e10}`, message.Mismatch, `field "f_sfixed32" is outside the range of a 32-bit integer at byte 13`},
		{"beyond a uint32", "t.Scalars", `{"fUint32":4294967296}`, message.Mismatch, `field "f_uint32" is outside the range of an unsigned 32-bit integer at byte 11`},
		{"below a uint32", "t.Scalars", `{"fFixed32":-1}`, message.Mismatch, `field "f_fixed32" is outside the range of an unsigned 32-bit integer at byte 12`},
		{"beyond an int64", "t.Scalars", `{"fInt64":"9223372036854775808"}`, message.Mismatch, `field "f_int64" is outside the range of a 64-bit integer at byte 10`},
		{"below an int64", "t.Scalars", `{"fSint64":-9223372036854775809}`, message.Mismatch, `field "f_sint64" is outside the range of a 64-bit integer at byte 11`},
		{"far beyond an int64", "t.Scalars", `{"fSfixed64":1e999999999999999999999}`, message.Mismatch, `field "f_sfixed64" is outside the range of a 64-bit integer at byte 13`},
		{"beyond a uint64", "t.Scalars", `{"fUint64":18446744073709551616}`, message.Mismatch, `field "f_uint64" is outside the range of an unsigned 64-bit integer at byte 11`},
		{"below a uint64", "t.Scalars", `{"fFixed64":"-1"}`, message.Mismatch, `field "f_fixed64" is outside the range of an unsigned 64-bit integer at byte 12`},
		{"beyond a double", "t.Scalars", `{"fDouble":1e309}`, message.Mismatch, `field "f_double" is outside the range of a 64-bit float at byte 11`},
		{"beyond a double, as a string", "t.Scalars", `{"fDouble":"-1e309"}`, message.Mismatch, `field "f_double" is outside the range of a 64-bit float at byte 11`},
		{"beyond a float", "t.Scalars", `{"fFloat":3.5e38}`, message.Mismatch, `field "f_float" is outside the range of a 32-bit float at byte 10`},
		{"a word for a double", "t.Scalars", `{"fDouble":"nan"}`, message.Mismatch, `field "f_double" is no number at byte 11`},
		{"another word for an infinite double", "t.Scalars", `{"fDouble":"+Infinity"}`, message.Mismatch, `field "f_double" is no number at byte 11`},
		{"null in a list of doubles", "t.Lists", `{"fDouble":[null]}`, message.Mismatch, `field "f_double[0]" is null, which stands for a field that is not set at byte 12`},
		{"a string for a boolean", "t.Scalars", `{"fBool":"true"}`, message.Mismatch, `field "f_bool" is neither true nor false at byte 9`},
		{"a number for a boolean", "t.Scalars", `{"fBool":1}`, message.Mismatch, `field "f_bool" is neither true nor false at byte 9`},
		{"a number for a string", "t.Scalars", `{"fString":1}`, message.Mismatch, `field "f_string" is no string at byte 11`},
		{"a number for bytes", "t.Scalars", `{"fBytes":1}`, message.Mismatch, `field "f_bytes" is no string at byte 10`},
		{"a character outside both alphabets", "t.Scalars", `{"fBytes":"a*=="}`, message.Mismatch, `field "f_bytes" is no base64 text at byte 10`},
		{"two alphabets at once", "t.Scalars", `{"fBytes":"-/=="}`, message.Mismatch, `field "f_bytes" is no base64 text at byte 10`},
		{"half a byte", "t.Scalars", `{"fBytes":"a"}`, message.Mismatch, `field "f_bytes" is no base64 text at byte 10`},
		{"too much padding", "t.Scalars", `{"fBytes":"a==="}`, message.Mismatch, `field "f_bytes" is no base64 text at byte 10`},
		{"too little padding", "t.Scalars", `{"fBytes":"eA="}`, message.Mismatch, `field "f_bytes" is no base64 text at byte 10`},
		{"a line break in bytes", "t.Scalars", `{"fBytes":"eA\n=="}`, message.Mismatch, `field "f_bytes" is no base64 text at byte 10`},
		{"a name that the enum does not declare", "t.Scalars", `{"fColor":"GREEN"}`, message.Mismatch, `field "f_color" is no name of a value of enum "t.Color" at byte 10`},
		{"the name of an enum value in another case", "t.Scalars", `{"fColor":"red"}`, message.Mismatch, `field "f_color" is no name of a value of enum "t.Color" at byte 10`},
		{"the number of an enum value as a string", "t.Scalars", `{"fColor":"1"}`, message.Mismatch, `field "f_color" is no name of a value of enum "t.Color" at byte 10`},
		{"an enum value beyond 32 bits", "t.Scalars", `{"fColor":4294967296}`, message.Mismatch, `field "f_color" is outside the range of a 32-bit integer at byte 10`},
		{"a boolean for an enum value", "t.Scalars", `{"fColor":true}`, message.Mismatch, `field "f_color" is neither the name nor the number of an enum value at byte 10`},

		{"a key that is no integer", "t.Maps", `{"fInt32":{"x":1}}`, message.Mismatch, `field "f_int32{0}" has a key that is no integer in decimal digits at byte 11`},
		{"a key with a leading zero", "t.Maps", `{"fInt32":{"1":1,"01":1}}`, message.Mismatch, `field "f_int32{1}" has a key that is no integer in decimal digits at byte 17`},
		{"a key of a negative zero", "t.Maps", `{"fInt32":{"-0":1}}`, message.Mismatch, `field "f_int32{0}" has a key that is no integer in decimal digits at byte 11`},
		{"a key with an exponent", "t.Maps", `{"fInt32":{"1e0":1}}`, message.Mismatch, `field "f_int32{0}" has a key that is no integer in decimal digits at byte 11`},
		{"an empty key", "t.Maps", `{"fInt32":{"":1}}`, message.Mismatch, `field "f_int32{0}" has a key that is no integer in decimal digits at byte 11`},
		{"a key beyond its type", "t.Maps", `{"fInt32":{"2147483648":1}}`, message.Mismatch, `field "f_int32{0}" has a key that is outside the range of a 32-bit integer at byte 11`},
		{"a key that is no boolean", "t.Maps", `{"fBool":{"1":true}}`, message.Mismatch, `field "f_bool{0}" has a key that is neither true nor false at byte 10`},

		{"a required field that is not set", "t.two.Old", `{"size":1}`, message.Mismatch, `field "id" is required, and is not set`},
		{"a required field that is null", "t.two.Needs", `{"olds":[{"id":""},{"id":null}]}`, message.Mismatch, `field "olds[1].id" is required, and is not set`},
		{"a required field of an edition", "t.edition.Mixed", `{"needed":"","delimited":{}}`, message.Mismatch, `field "delimited.needed" is required, and is not set`},
		{"a required field that is not set behind an Any that lacks one", "t.two.Holder", `{"any":{"@type":"x/t.two.Old"},"old":{}}`, message.Mismatch, `field "old.id" is required, and is not set`},

		{"a number for a time", "t.Known", `{"time":1}`, message.Mismatch, `field "time" is no string at byte 8`},
		{"an object for a time", "t.Known", `{"time":{"seconds":1}}`, message.Mismatch, `field "time" is no string at byte 8`},
		{"a time without a zone", "t.Known", `{"time":"2020-01-01T00:00:00"}`, message.Mismatch, `field "time" ` + time + ` at byte 8`},
		{"a time without a T", "t.Known", `{"time":"2020-01-01 00:00:00Z"}`, message.Mismatch, `field "time" ` + time + ` at byte 8`},
		{"a time in lower case", "t.Known", `{"time":"2020-01-01t00:00:00z"}`, message.Mismatch, `field "time" ` + time + ` at byte 8`},
		{"a time with ten digits of a second", "t.Known", `{"time":"2020-01-01T00:00:00.0000000001Z"}`, message.Mismatch, `field "time" ` + time + ` at byte 8`},
		{"a time with a point and no digit", "t.Known", `{"time":"2020-01-01T00:00:00.Z"}`, message.Mismatch, `field "time" ` + time + ` at byte 8`},
		{"a time with a comma", "t.Known", `{"time":"2020-01-01T00:00:00,5Z"}`, message.Mismatch, `field "time" ` + time + ` at byte 8`},
		{"a day that the month does not have", "t.Known", `{"time":"2021-02-29T00:00:00Z"}`, message.Mismatch, `field "time" ` + time + ` at byte 8`},
		{"a month of zero", "t.Known", `{"time":"2021-00-01T00:00:00Z"}`, message.Mismatch, `field "time" ` + time + ` at byte 8`},
		{"a day of zero", "t.Known", `{"time":"2021-01-00T00:00:00Z"}`, message.Mismatch, `field "time" ` + time + ` at byte 8`},
		{"an hour of 24", "t.Known", `{"time":"2021-01-01T24:00:00Z"}`, message.Mismatch, `field "time" ` + time + ` at byte 8`},
		{"a leap second", "t.Known", `{"time":"2016-12-31T23:59:60Z"}`, message.Mismatch, `field "time" ` + time + ` at byte 8`},
		{"a zone of 24 hours", "t.Known", `{"time":"2021-01-01T00:00:00+24:00"}`, message.Mismatch, `field "time" ` + time + ` at byte 8`},
		{"a zone without a colon", "t.Known", `{"time":"2021-01-01T00:00:00+0100"}`, message.Mismatch, `field "time" ` + time + ` at byte 8`},
		{"the year 0", "t.Known", `{"time":"0000-01-01T00:00:00Z"}`, message.Mismatch, `field "time" ` + time + ` at byte 8`},
		{"before the year 1 by the zone", "t.Known", `{"time":"0001-01-01T00:00:00+00:01"}`, message.Mismatch, `field "time" ` + time + ` at byte 8`},
		{"after the year 9999 by the zone", "t.Known", `{"time":"9999-12-31T23:59:59-00:01"}`, message.Mismatch, `field "time" ` + time + ` at byte 8`},
		{"a duration without its unit", "t.Known", `{"span":"5"}`, message.Mismatch, `field "span" ` + span + ` at byte 8`},
		{"a duration in minutes", "t.Known", `{"span":"5m"}`, message.Mismatch, `field "span" ` + span + ` at byte 8`},
		{"a duration without digits", "t.Known", `{"span":"s"}`, message.Mismatch, `field "span" ` + span + ` at byte 8`},
		{"a duration of a point", "t.Known", `{"span":".5s"}`, message.Mismatch, `field "span" ` + span + ` at byte 8`},
		{"a duration that ends with a point", "t.Known", `{"span":"5.s"}`, message.Mismatch, `field "span" ` + span + ` at byte 8`},
		{"a duration with a plus", "t.Known", `{"span":"+5s"}`, message.Mismatch, `field "span" ` + span + ` at byte 8`},
		{"a duration with ten digits of a second", "t.Known", `{"span":"0.0000000001s"}`, message.Mismatch, `field "span" ` + span + ` at byte 8`},
		{"a duration that is too long", "t.Known", `{"span":"315576000001s"}`, message.Mismatch, `field "span" ` + span + ` at byte 8`},
		{"a duration that is far too long", "t.Known", `{"span":"-99999999999999999999999s"}`, message.Mismatch, `field "span" ` + span + ` at byte 8`},
		{"a mask with an underscore", "t.Known", `{"mask":"display_name"}`, message.Mismatch, `field "mask" ` + mask + ` at byte 8`},
		{"a mask with a space", "t.Known", `{"mask":"a, b"}`, message.Mismatch, `field "mask" ` + mask + ` at byte 8`},
		{"a mask with an empty path", "t.Known", `{"mask":"a,,b"}`, message.Mismatch, `field "mask" is a list of field paths of which one is empty at byte 8`},
		{"a mask that ends with a comma", "t.Known", `{"mask":"a,"}`, message.Mismatch, `field "mask" is a list of field paths of which one is empty at byte 8`},
		{"a list for a mask", "t.Known", `{"mask":["a"]}`, message.Mismatch, `field "mask" is no string at byte 8`},
		{"a list for a struct", "t.Known", `{"object":[]}`, message.Mismatch, `field "object" is no object at byte 10`},
		{"an object for a list value", "t.Known", `{"list":{}}`, message.Mismatch, `field "list" is no list at byte 8`},
		{"a number in a value that no double holds", "t.Known", `{"value":[1e999]}`, message.Mismatch, `field "value[0]" is outside the range of a 64-bit float at byte 10`},
		{"an object for a wrapper", "t.Known", `{"wInt32":{"value":1}}`, message.Mismatch, `field "w_int32" is no number at byte 10`},
		{"null for a wrapper that is the message itself", "google.protobuf.StringValue", `null`, message.Mismatch, `the message is null at byte 0`},

		{"an Any that is no object", "t.Known", `{"any":"x"}`, message.Mismatch, `field "any" is no object at byte 7`},
		{"an Any without a type", "t.Known", `{"any":{"name":"a"}}`, message.Mismatch, `field "any" is a google.protobuf.Any without the member @type at byte 8`},
		{"an Any without a type around one with it", "t.Known", `{"any":{"value":{"@type":"x/t.Tree"}}}`, message.Mismatch, `field "any" is a google.protobuf.Any without the member @type at byte 8`},
		{"a type that is no string", "t.Known", `{"any":{"@type":5}}`, message.Mismatch, `field "any" is a google.protobuf.Any whose member @type is no string at byte 16`},
		{"a type that is null", "t.Known", `{"any":{"@type":null}}`, message.Mismatch, `field "any" is a google.protobuf.Any whose member @type is no string at byte 16`},
		{"a type with a JSON form of its own without its value", "t.Known", `{"any":{"@type":"x/google.protobuf.Duration"}}`, message.Mismatch, `field "any" is a google.protobuf.Any without the member value at byte 7`},
		{"a type with a JSON form of its own with another member", "t.Known", `{"any":{"@type":"x/google.protobuf.Duration","value":"1s","seconds":1}}`, message.Mismatch, `field "any" is a google.protobuf.Any of a type that has only the member value at byte 58`},
		{"a value of a type with a JSON form of its own that does not fit", "t.Known", `{"any":{"@type":"x/google.protobuf.Duration","value":null}}`, message.Mismatch, `field "any" is no string at byte 53`},
		{"a type that no set declares, with its members", "t.Known", `{"any":{"@type":"x/a.B","name":"a"}}`, message.Mismatch, `field "any" is a google.protobuf.Any of a type that the descriptor set does not declare, which has only the member value at byte 24`},
		{"a type that no set declares, with another value", "t.Known", `{"any":{"@type":"x/a.B","value":{}}}`, message.Mismatch, `field "any" is a google.protobuf.Any of a type that the descriptor set does not declare, whose value is no base64 text at byte 32`},
		{"a member of no field in an Any", "t.Known", `{"any":{"@type":"x/t.Tree","color":1}}`, message.Mismatch, `field "any" has a member that is no field of message "t.Tree" at byte 27`},
		{"an empty message with a value of something", "t.Known", `{"any":{"@type":"x/google.protobuf.Empty","value":{"a":1}}}`, message.Mismatch, `field "any" has a member that is no field of message "google.protobuf.Empty" at byte 51`},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got, err := s.codec.AppendWire([]byte("before"), s.message(t, tt.typ), []byte(tt.text), noLimit, message.Refuse)
			checkError(t, err, tt.kind, tt.want)
			if string(got) != "before" {
				t.Errorf("AppendWire leaves %q in dst, want what was there", got)
			}
		})
	}
}

// TestJSONOfANewerVersion reads what the types do not know and leaves it out.
// TestNamesOfAnObject reads objects of any number of members, with one that
// comes again and without it.
func TestNamesOfAnObject(t *testing.T) {
	s := newSchema(t)
	m := s.message(t, "t.Known")
	r := rand.New(rand.NewPCG(3, 1)) //nolint:gosec // G404: a fixed seed, no secret.
	// spell writes a name with escapes in some places.
	spell := func(name string) string {
		var b strings.Builder
		for _, c := range name {
			if r.IntN(4) == 0 {
				fmt.Fprintf(&b, `\u%04x`, c)
			} else {
				b.WriteRune(c)
			}
		}
		return `"` + b.String() + `"`
	}
	for n := range 200 {
		var members []string
		for i := range n {
			// Objects inside have the same names, before and after the one that
			// grows.
			members = append(members, spell(fmt.Sprintf("k%d", i))+`:{"k0":{"k0":[{"k1":0},{"k1":0}]},"k1":0}`)
		}
		object := func(members ...string) []byte {
			return []byte(`{"object":{"in":{` + strings.Join(members, ",") + `},"k0":{}}}`)
		}
		if _, err := s.codec.AppendWire(nil, m, object(members...), noLimit, message.Refuse); err != nil {
			t.Fatalf("an object of %d members: %v", n, err)
		}
		if n == 0 {
			continue
		}
		again := object(append(members, spell(fmt.Sprintf("k%d", r.IntN(n)))+":0")...)
		_, err := s.codec.AppendWire(nil, m, again, noLimit, message.Refuse)
		at := len(object(members...)) - len(`},"k0":{}}}`) + 1
		checkError(t, err, message.NotJSON, fmt.Sprintf("the JSON text is not strict JSON: duplicate object member name at byte %d", at))
	}
}

func TestJSONOfANewerVersion(t *testing.T) {
	s := newSchema(t)
	tests := []struct {
		name, typ, text string
		want            []byte
	}{
		{"members of no field", "t.Tree", `{"color":{"name":[{"x":1}]},"name":"a","left":{"shape":[[]],"name":"b"},"size":"1"}`, cat(data(1, "a"), embed(3, data(1, "b")), varint(2, 1))},
		{"the name of a value that the enum does not declare", "t.Scalars", `{"fInt32":1,"fColor":"GREEN"}`, varint(3, 1)},
		{"the same with presence", "t.Optionals", `{"fColor":"GREEN"}`, nil},
		{"the same in a oneof, beside another field of it", "t.Choice", `{"color":"GREEN","text":"x"}`, data(1, "x")},
		{"the same in a list", "t.Lists", `{"fColor":["RED","GREEN","BLUE"]}`, data(16, "\x01\x02")},
		{"the same alone in a packed list", "t.Lists", `{"fColor":["GREEN"]}`, nil},
		{"the same in a list that is not packed", "t.two.Old", `{"id":"","closeds":["SIX","FIVE"]}`, cat(data(1, ""), varint(9, 5))},
		{"the same in a map", "t.Maps", `{"fColor":{"a":"GREEN","b":"RED"}}`, embed(14, data(1, "b"), varint(2, 1))},
		{"members of no field in an Any", "t.Known", `{"any":{"shape":{"@type":"q"},"@type":"x/t.Tree","name":"a"}}`, embed(1, data(1, "x/t.Tree"), embed(2, data(1, "a")))},
		{"members beside the value in an Any", "t.Known", `{"any":{"@type":"x/google.protobuf.Duration","more":[1],"value":"5s"}}`, embed(1, data(1, "x/google.protobuf.Duration"), embed(2, varint(1, 5)))},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got, err := s.codec.AppendWire(nil, s.message(t, tt.typ), []byte(tt.text), noLimit, message.Ignore)
			if err != nil || !bytes.Equal(got, tt.want) {
				t.Errorf("AppendWire(%s, %s)\n got %x, %v\nwant %x", tt.typ, tt.text, got, err, tt.want)
			}
		})
	}
	refused := []struct{ name, typ, text, want string }{
		{"a value that does not fit", "t.Scalars", `{"fInt32":"x"}`, `field "f_int32" is no integer at byte 10`},
		{"members of a type that no set declares", "t.Known", `{"any":{"@type":"x/a.B","name":"a"}}`, `field "any" is a google.protobuf.Any of a type that the descriptor set does not declare, which has only the member value at byte 24`},
		{"a required field whose value is not known", "t.edition.Mixed", `{"more":1}`, `field "needed" is required, and is not set`},
	}
	for _, tt := range refused {
		t.Run(tt.name, func(t *testing.T) {
			_, err := s.codec.AppendWire(nil, s.message(t, tt.typ), []byte(tt.text), noLimit, message.Ignore)
			checkError(t, err, message.Mismatch, tt.want)
		})
	}
}

// TestUnknownMember checks that the error of a member that the message does not
// declare says where its name is, and that no other error of a member claims
// that.
func TestUnknownMember(t *testing.T) {
	s := newSchema(t)
	for _, tt := range []struct {
		name, typ, text string
		unknown         bool
		field           string
		offset          int
	}{
		{"of the message", "t.Tree", `{"name":"a", "color":1}`, true, "", 13},
		{"of a message inside", "t.Tree", `{"nodes":[{},{"left":{"c\u006flor":1}}]}`, true, "nodes[1].left", 22},
		{"of a message in an Any", "t.Known", `{"any":{"@type":"x/t.Tree","color":1}}`, true, "any", 27},
		{"twice, by two names", "t.Scalars", `{"fInt32":1,"f_int32":2}`, false, "f_int32", 12},
		{"the second of a oneof", "t.Choice", `{"text":"a","number":1}`, false, "number", 12},
	} {
		t.Run(tt.name, func(t *testing.T) {
			_, err := s.codec.AppendWire(nil, s.message(t, tt.typ), []byte(tt.text), noLimit, message.Refuse)
			e, ok := errors.AsType[*message.Error](err)
			if !ok {
				t.Fatalf("error %v, want a *message.Error", err)
			}
			if e.Unknown != tt.unknown || e.Field != tt.field || e.Offset != tt.offset {
				t.Errorf("error %+v, want unknown %t of %q at %d", e, tt.unknown, tt.field, tt.offset)
			}
		})
	}
}

// TestPartialCodec reads texts that lack required fields. The codec refuses each
// of them, and a partial one takes it for the message without the fields. What
// else is wrong with a text is an error for both, and so it is for a codec that
// is tolerant as well.
func TestPartialCodec(t *testing.T) {
	s := newSchema(t)
	for _, tt := range []struct {
		name, typ, text string
		want            []byte
	}{
		{"the message", "t.two.Old", `{"size":1}`, varint(2, 1)},
		{"a message without anything", "t.two.Old", `{}`, nil},
		{"a field that is null", "t.two.Old", `{"id":null,"size":1}`, varint(2, 1)},
		{"messages inside", "t.two.Needs", `{"old":{},"olds":[{"size":1}],"byName":{"a":{}}}`, cat(embed(1), embed(2, varint(2, 1)), embed(3, data(1, "a"), embed(2)))},
		{"a group", "t.two.Old", `{"box":{"inner":{}}}`, group(3, embed(2))},
		{"an extension", "t.two.Old", `{"[t.two.sub]":{}}`, embed(102)},
		{"a message of an edition", "t.edition.Mixed", `{"delimited":{}}`, group(4)},
	} {
		t.Run(tt.name, func(t *testing.T) {
			m := s.message(t, tt.typ)
			if got, err := s.codec.AppendWire(nil, m, []byte(tt.text), noLimit, message.Refuse); err == nil {
				t.Errorf("the codec reads %s as %x", tt.text, got)
			}
			for _, codec := range []*message.Codec{s.codec.Partial(), s.codec.Partial().Tolerant(), s.codec.Tolerant().Partial()} {
				got, err := codec.AppendWire([]byte("before"), m, []byte(tt.text), noLimit, message.Refuse)
				if err != nil || !bytes.Equal(got, cat([]byte("before"), tt.want)) {
					t.Errorf("a partial codec reads %s as %x, %v, want %x", tt.text, got, err, tt.want)
				}
			}
		})
	}
	for _, tt := range []struct {
		name, typ, text string
		kind            message.Kind
		want            string
	}{
		{"a member of no field", "t.two.Old", `{"color":1}`, message.Mismatch, `the message has a member that is no field of message "t.two.Old" at byte 1`},
		{"a value that does not fit", "t.two.Old", `{"size":"x"}`, message.Mismatch, `field "size" is no integer at byte 8`},
		{"two fields of a oneof", "t.Choice", `{"text":"a","number":1}`, message.Mismatch, `field "number" is the second field of oneof "kind", which holds one at byte 12`},
	} {
		t.Run(tt.name, func(t *testing.T) {
			_, err := s.codec.Partial().AppendWire(nil, s.message(t, tt.typ), []byte(tt.text), noLimit, message.Refuse)
			checkError(t, err, tt.kind, tt.want)
		})
	}
}

// TestRequiredFields reads the JSON forms of messages at random that lack some
// of their required fields, beside the protobuf library. Both refuse the same
// ones, neither looks into a google.protobuf.Any, and a partial codec reads
// every one as the message that it was.
func TestRequiredFields(t *testing.T) {
	s := newSchema(t)
	r := newFiller(s, 3)
	r.Partial = true
	read := protojson.UnmarshalOptions{Resolver: s.files}
	refused, total := 0, 0
	for _, typ := range []string{"t.Known", "t.Lists", "t.two.Old", "t.two.Needs", "t.two.Holder", "t.edition.Mixed"} {
		for range 300 {
			m := s.oracle(t, typ)
			r.Fill(m, 3)
			text := s.json(t, typ, marshal(t, m))
			total++
			want := read.Unmarshal([]byte(text), s.oracle(t, typ))
			_, err := s.codec.AppendWire(nil, s.message(t, typ), []byte(text), noLimit, message.Refuse)
			if (err != nil) != (want != nil) || (err != nil && !strings.Contains(err.Error(), "is required, and is not set")) {
				t.Fatalf("AppendWire(%s) = %v, and the library says %v", text, err, want)
			}
			if err != nil {
				refused++
			}
			got, err := s.codec.Partial().AppendWire(nil, s.message(t, typ), []byte(text), noLimit, message.Refuse)
			if err != nil || !proto.Equal(s.unmarshal(t, typ, got), m) {
				t.Fatalf("a partial codec reads %s as %x, %v, want %v", text, got, err, m)
			}
		}
	}
	if refused < total/5 || refused > total*4/5 {
		t.Errorf("%d of %d messages lack a required field, which shows little", refused, total)
	}
}

// TestLimitOfTheMessage gives a message exactly the bytes it needs, and one
// less, for a value of every kind at the end.
func TestLimitOfTheMessage(t *testing.T) {
	s := newSchema(t)
	for _, tt := range []struct{ name, typ, text string }{
		{"a number", "t.Scalars", `{"fInt32":12345}`},
		{"a double", "t.Scalars", `{"fDouble":1}`},
		{"a string", "t.Scalars", `{"fString":"` + strings.Repeat("x", 200) + `"}`},
		{"a string of escapes", "t.Scalars", `{"fString":"` + strings.Repeat(`\u0001`, 200) + `"}`},
		{"bytes", "t.Scalars", `{"fBytes":"` + strings.Repeat("abcd", 50) + `"}`},
		{"a packed list", "t.Lists", `{"fInt32":[1,2,3]}`},
		{"a list", "t.Lists", `{"loose":[1,2,3]}`},
		{"messages", "t.Lists", `{"fTree":[{},{}]}`},
		{"a group", "t.two.Old", `{"id":"","box":{}}`},
		{"a map", "t.Maps", `{"fInt32":{"1":1,"2":2}}`},
		{"a time", "t.Known", `{"time":"2020-01-01T00:00:00Z"}`},
		{"a mask", "t.Known", `{"mask":"aB,c"}`},
		{"an Any", "t.Known", `{"any":{"@type":"x/t.Tree","name":"a"}}`},
		{"an opaque Any", "t.Known", `{"any":{"@type":"x/a.B","value":"AAAA"}}`},
		{"a member at the end that has no bytes", "t.Tree", `{"name":"a","size":0}`},
	} {
		t.Run(tt.name, func(t *testing.T) {
			want := s.wire(t, tt.typ, tt.text)
			got, err := s.codec.AppendWire([]byte("before"), s.message(t, tt.typ), []byte(tt.text), len(want), message.Refuse)
			if err != nil || !bytes.Equal(got, cat([]byte("before"), want)) {
				t.Errorf("with a limit of %d bytes: %x, %v", len(want), got, err)
			}
			_, err = s.codec.AppendWire([]byte("before"), s.message(t, tt.typ), []byte(tt.text), len(want)-1, message.Refuse)
			var e *message.Error
			if !errors.As(err, &e) || e.Kind != message.TooLarge {
				t.Errorf("with a limit of %d bytes: %v, want an error that it is too large", len(want)-1, err)
			}
		})
	}
}

func TestFieldFromJSON(t *testing.T) {
	s := newSchema(t)
	tests := []struct {
		name, typ, field, text string
		want                   []byte
	}{
		{"a message", "t.Tree", "left", `{"name":"a"}`, embed(3, data(1, "a"))},
		{"a scalar", "t.Tree", "name", `"a"`, data(1, "a")},
		{"a scalar with its default value", "t.Tree", "size", `"0"`, nil},
		{"a list", "t.Tree", "nodes", `[{},{}]`, cat(embed(5), embed(5))},
		{"a map", "t.Tree", "named", `{"a":{}}`, embed(6, data(1, "a"), embed(2))},
		{"null", "t.Tree", "left", `null`, nil},
		{"a value that is null", "t.Known", "value", `null`, embed(6, varint(1, 0))},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			m := s.message(t, tt.typ)
			got, err := s.codec.AppendFieldWire([]byte("before"), m, m.ByName(tt.field), []byte(tt.text), noLimit, message.Refuse)
			if err != nil || !bytes.Equal(got, cat([]byte("before"), tt.want)) {
				t.Errorf("AppendFieldWire(%s.%s, %s) = %x, %v, want %x", tt.typ, tt.field, tt.text, got, err, tt.want)
			}
		})
	}
	m := s.message(t, "t.two.Old")
	_, err := s.codec.AppendFieldWire(nil, m, m.ByName("size"), []byte(`1`), noLimit, message.Refuse)
	checkError(t, err, message.Mismatch, `field "id" is required, and is not set`)
	_, err = s.codec.AppendFieldWire(nil, m, m.ByName("size"), []byte(`"x"`), noLimit, message.Refuse)
	checkError(t, err, message.Mismatch, `field "size" is no integer at byte 0`)
}
