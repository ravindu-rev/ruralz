// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package transcode_test

import (
	"fmt"
	"net/http"
	"net/url"
	"strings"
	"testing"

	"github.com/ravindu-rev/ruralz/internal/grpc/transcode"
)

// checkCall holds the message of a request to want, in the text format, and
// the request that is made from the message to the request.
func checkCall(t *testing.T, s *service, line, body, method, want string) {
	t.Helper()
	b, data, err := s.call(t, line, body)
	if err != nil {
		t.Errorf("%s: %v", line, err)
		return
	}
	m := b.Method()
	if m.Name() != method || !s.same(t, m.Input().Name(), data, want) {
		t.Errorf("%s calls %s with\n%s, want %s with %s", line, m.Name(), s.text(t, m.Input().Name(), data), method, want)
	}
	back, req, err := s.t.WriteRequest(m, data, noLimit)
	if err != nil {
		t.Errorf("%s does not come back: %v", line, err)
		return
	}
	target := req.Path
	if req.Query != "" {
		target += "?" + req.Query
	}
	if got := req.Method + " " + target; got != line || string(req.Body) != body {
		t.Errorf("%s %s comes back as %s %s by rule %d", line, body, got, req.Body, back.Index())
	}
}

// TestExamplesOfTheSpecification has a case for each example in the comment of
// google/api/http.proto, both ways.
func TestExamplesOfTheSpecification(t *testing.T) {
	t.Run("a variable with a template", func(t *testing.T) {
		s := newService(t, `
			service Messaging {
				rpc GetMessage(GetMessageRequest) returns (Message) {
					option (google.api.http) = { get: "/v1/{name=messages/*}" };
				}
			}
			message GetMessageRequest { string name = 1; }
			message Message { string text = 1; }`)
		checkCall(t, s, "GET /v1/messages/123456", "", "GetMessage", `name: "messages/123456"`)
	})
	t.Run("query parameters", func(t *testing.T) {
		s := newService(t, `
			service Messaging {
				rpc GetMessage(GetMessageRequest) returns (Message) {
					option (google.api.http) = { get:"/v1/messages/{message_id}" };
				}
			}
			message GetMessageRequest {
				message SubMessage { string subfield = 1; }
				string message_id = 1;
				int64 revision = 2;
				SubMessage sub = 3;
			}
			message Message { string text = 1; }`)
		checkCall(t, s, "GET /v1/messages/123456?revision=2&sub.subfield=foo", "", "GetMessage",
			`message_id: "123456" revision: 2 sub { subfield: "foo" }`)
	})
	t.Run("a repeated parameter", func(t *testing.T) {
		s := newService(t, `
			service S { rpc Do(Request) returns (Request) { option (google.api.http) = { get: "/v1" }; } }
			message Request { repeated string param = 1; }`)
		checkCall(t, s, "GET /v1?param=A&param=B", "", "Do", `param: "A" param: "B"`)
	})
	t.Run("a message in parameters", func(t *testing.T) {
		s := newService(t, `
			service S { rpc Do(Request) returns (Request) { option (google.api.http) = { get: "/v1" }; } }
			message Foo { string a = 1; string b = 2; string c = 3; }
			message Request { Foo foo = 1; }`)
		checkCall(t, s, "GET /v1?foo.a=A&foo.b=B&foo.c=C", "", "Do", `foo { a: "A" b: "B" c: "C" }`)
	})
	t.Run("a body that is a field", func(t *testing.T) {
		s := newService(t, `
			service Messaging {
				rpc UpdateMessage(UpdateMessageRequest) returns (Message) {
					option (google.api.http) = { patch: "/v1/messages/{message_id}" body: "message" };
				}
			}
			message UpdateMessageRequest { string message_id = 1; Message message = 2; }
			message Message { string text = 1; }`)
		checkCall(t, s, "PATCH /v1/messages/123456", `{"text":"Hi!"}`, "UpdateMessage", `message_id: "123456" message { text: "Hi!" }`)
	})
	t.Run("a body with every other field", func(t *testing.T) {
		s := newService(t, `
			service Messaging {
				rpc UpdateMessage(Message) returns (Message) {
					option (google.api.http) = { patch: "/v1/messages/{message_id}" body: "*" };
				}
			}
			message Message { string message_id = 1; string text = 2; }`)
		checkCall(t, s, "PATCH /v1/messages/123456", `{"text":"Hi!"}`, "UpdateMessage", `message_id: "123456" text: "Hi!"`)
	})
	t.Run("additional bindings", func(t *testing.T) {
		s := newService(t, `
			service Messaging {
				rpc GetMessage(GetMessageRequest) returns (Message) {
					option (google.api.http) = {
						get: "/v1/messages/{message_id}"
						additional_bindings { get: "/v1/users/{user_id}/messages/{message_id}" }
					};
				}
			}
			message GetMessageRequest { string message_id = 1; string user_id = 2; }
			message Message { string text = 1; }`)
		checkCall(t, s, "GET /v1/messages/123456", "", "GetMessage", `message_id: "123456"`)
		// The first rule has a parameter for the user.
		b, data, err := s.call(t, "GET /v1/users/me/messages/123456", "")
		if err != nil || b.Index() != 1 || !s.same(t, "t.GetMessageRequest", data, `user_id: "me" message_id: "123456"`) {
			t.Errorf("rule %d gives %s, %v", b.Index(), s.text(t, "t.GetMessageRequest", data), err)
		}
	})
	t.Run("two variables", func(t *testing.T) {
		s := newService(t, `
			service Messaging {
				rpc GetMessage(GetMessageRequest) returns (Message) {
					option (google.api.http) = { get: "/v1/messages/{message_id}/{sub.subfield}" };
				}
			}
			message GetMessageRequest {
				message SubMessage { string subfield = 1; }
				string message_id = 1;
				SubMessage sub = 3;
			}
			message Message { string text = 1; }`)
		checkCall(t, s, "GET /v1/messages/123456/foo", "", "GetMessage", `message_id: "123456" sub { subfield: "foo" }`)
	})
}

// TestPaths reads and writes paths: what a variable holds of them, escapes, and
// a custom verb.
func TestPaths(t *testing.T) {
	s := newService(t, `
		service S {
			rpc One(Request) returns (Request) { option (google.api.http) = { get: "/one/{name}" }; }
			rpc Many(Request) returns (Request) { option (google.api.http) = { get: "/many/{name=**}" }; }
			rpc Some(Request) returns (Request) { option (google.api.http) = { get: "/{name=some/*/of/*}" }; }
			rpc Verb(Request) returns (Request) { option (google.api.http) = { get: "/v/{name}:play" }; }
			rpc NoVerb(Request) returns (Request) { option (google.api.http) = { get: "/v/{name}" }; }
			rpc Colon(Request) returns (Request) { option (google.api.http) = { get: "/c/a:b:play" }; }
			rpc Inner(Request) returns (Request) { option (google.api.http) = { get: "/c/a:b/{name}" }; }
			rpc Root(Request) returns (Request) { option (google.api.http) = { get: "/" }; }
		}
		message Request { string name = 1; }`)
	for _, tt := range []struct{ line, method, name string }{
		{"GET /one/a", "One", "a"},
		{"GET /one/a%20b", "One", "a b"},
		{"GET /one/%C3%A9%F0%9F%98%80", "One", "é😀"},
		{"GET /one/a%2Fb", "One", "a/b"},
		{"GET /one/%252F", "One", "%2F"},
		{"GET /one/%3A%3B%3F%23%5B%5D%40%21%24%26%27%28%29%2A%2B%2C%3D", "One", ":;?#[]@!$&'()*+,="},
		{"GET /many", "Many", ""},
		{"GET /many/a", "Many", "a"},
		{"GET /many/a/b/c", "Many", "a/b/c"},
		{"GET /many/a%20b/c%3Ad", "Many", "a b/c:d"},
		{"GET /some/x/of/y", "Some", "some/x/of/y"},
		{"GET /v/a:play", "Verb", "a"},
		{"GET /v/a", "NoVerb", "a"},
		{"GET /v/a%3Aplay", "NoVerb", "a:play"},
		{"GET /c/a:b:play", "Colon", ""},
		{"GET /c/a:b/x", "Inner", "x"},
		{"GET /", "Root", ""},
	} {
		t.Run(tt.line, func(t *testing.T) {
			checkCall(t, s, tt.line, "", tt.method, fmt.Sprintf("name: %q", tt.name))
		})
	}
	// What the client may spell otherwise, and what a value of several segments
	// holds an escaped slash as.
	for _, tt := range []struct{ line, method, name string }{
		{"GET /one/a%2fb", "One", "a/b"},
		{"GET /one/%61;b=c@d", "One", "a;b=c@d"},
		{"GET /one/a+b", "One", "a+b"},
		{"GET /many/a%2Fb/c", "Many", "a%2Fb/c"},
		{"GET /many/a%2fb", "Many", "a%2Fb"},
		{"GET /many/a//b/", "Many", "a//b/"},
		{"GET /some/x%2Fz/of/y", "Some", "some/x%2Fz/of/y"},
		{"GET /v/x:y:play", "Verb", "x:y"},
		{"GET /v/x:y", "NoVerb", "x:y"},
	} {
		t.Run(tt.line, func(t *testing.T) {
			b, data, err := s.call(t, tt.line, "")
			if err != nil || b.Method().Name() != tt.method || !s.same(t, "t.Request", data, fmt.Sprintf("name: %q", tt.name)) {
				t.Errorf("%s calls %s with %s, %v, want %s with the name %q", tt.line, b.Method().Name(), s.text(t, "t.Request", data), err, tt.method, tt.name)
			}
		})
	}
}

// parts is a service whose methods read the fields of a message in each part of
// a request.
const parts = `
	service S {
		rpc Do(All) returns (All) {
			option (google.api.http) = {
				get: "/query"
				additional_bindings { post: "/body" body: "*" }
				additional_bindings { get: "/f_double/{f_double}" }
				additional_bindings { get: "/f_float/{f_float}" }
				additional_bindings { get: "/f_int32/{f_int32}" }
				additional_bindings { get: "/f_int64/{f_int64}" }
				additional_bindings { get: "/f_uint32/{f_uint32}" }
				additional_bindings { get: "/f_uint64/{f_uint64}" }
				additional_bindings { get: "/f_sint32/{f_sint32}" }
				additional_bindings { get: "/f_sint64/{f_sint64}" }
				additional_bindings { get: "/f_fixed32/{f_fixed32}" }
				additional_bindings { get: "/f_fixed64/{f_fixed64}" }
				additional_bindings { get: "/f_sfixed32/{f_sfixed32}" }
				additional_bindings { get: "/f_sfixed64/{f_sfixed64}" }
				additional_bindings { get: "/f_bool/{f_bool}" }
				additional_bindings { get: "/f_string/{f_string}" }
				additional_bindings { get: "/f_bytes/{f_bytes}" }
				additional_bindings { get: "/f_color/{f_color}" }
				additional_bindings { get: "/any/{any.type_url}/{any.value}" }
				additional_bindings { get: "/time/{time.seconds}/{time.nanos}" }
				additional_bindings { get: "/span/{span.seconds}/{span.nanos}" }
				additional_bindings { get: "/value/number/{value.number_value}" }
				additional_bindings { get: "/value/string/{value.string_value}" }
				additional_bindings { get: "/value/bool/{value.bool_value}" }
				additional_bindings { get: "/value/null/{value.null_value}" }
				additional_bindings { get: "/null/{null}" }
				additional_bindings { get: "/w_double/{w_double.value}" }
				additional_bindings { get: "/w_float/{w_float.value}" }
				additional_bindings { get: "/w_int64/{w_int64.value}" }
				additional_bindings { get: "/w_uint64/{w_uint64.value}" }
				additional_bindings { get: "/w_int32/{w_int32.value}" }
				additional_bindings { get: "/w_uint32/{w_uint32.value}" }
				additional_bindings { get: "/w_bool/{w_bool.value}" }
				additional_bindings { get: "/w_string/{w_string.value}" }
				additional_bindings { get: "/w_bytes/{w_bytes.value}" }
				additional_bindings { get: "/raw/{raw.content_type}/{raw.data}" }
			};
		}
	}
	enum Color { COLOR_UNSPECIFIED = 0; RED = 1; MINUS = -1; }
	message All {
		double f_double = 1;
		float f_float = 2;
		int32 f_int32 = 3;
		int64 f_int64 = 4;
		uint32 f_uint32 = 5;
		uint64 f_uint64 = 6;
		sint32 f_sint32 = 7;
		sint64 f_sint64 = 8;
		fixed32 f_fixed32 = 9;
		fixed64 f_fixed64 = 10;
		sfixed32 f_sfixed32 = 11;
		sfixed64 f_sfixed64 = 12;
		bool f_bool = 13;
		string f_string = 14;
		bytes f_bytes = 15;
		Color f_color = 16;
		google.protobuf.Any any = 17;
		google.protobuf.Timestamp time = 18;
		google.protobuf.Duration span = 19;
		google.protobuf.FieldMask mask = 20;
		google.protobuf.Struct object = 21;
		google.protobuf.Value value = 22;
		google.protobuf.ListValue list = 23;
		google.protobuf.NullValue null = 24;
		google.protobuf.Empty empty = 25;
		google.protobuf.DoubleValue w_double = 26;
		google.protobuf.FloatValue w_float = 27;
		google.protobuf.Int64Value w_int64 = 28;
		google.protobuf.UInt64Value w_uint64 = 29;
		google.protobuf.Int32Value w_int32 = 30;
		google.protobuf.UInt32Value w_uint32 = 31;
		google.protobuf.BoolValue w_bool = 32;
		google.protobuf.StringValue w_string = 33;
		google.protobuf.BytesValue w_bytes = 34;
		google.api.HttpBody raw = 35;
		repeated google.protobuf.Timestamp times = 36;
		repeated google.protobuf.Duration spans = 37;
	}`

// TestScalars has every scalar at its edges and beyond them, in the path, the
// query and the body, which take the same texts.
func TestScalars(t *testing.T) {
	s := newService(t, parts)
	const (
		none      = "is no integer"
		beyond32  = "is outside the range of a 32-bit integer"
		beyondU32 = "is outside the range of an unsigned 32-bit integer"
		beyond64  = "is outside the range of a 64-bit integer"
		beyondU64 = "is outside the range of an unsigned 64-bit integer"
		noEnum    = `is neither the name of a value of enum "t.Color" nor a number`
	)
	for _, tt := range []struct {
		field string
		// texts are texts of the field, each with its value in the text format.
		texts [][2]string
		// wrong are texts that do not fit, with what the error says.
		wrong [][2]string
	}{
		{
			"f_int32",
			[][2]string{{"2147483647", "2147483647"}, {"-2147483648", "-2147483648"}, {"0", "0"}, {"1.0", "1"}, {"1e3", "1000"}, {"10e-1", "1"}},
			[][2]string{{"2147483648", beyond32}, {"-2147483649", beyond32}, {"1.5", none}, {"", none}, {"x", none}, {" 1", none}, {"0x1", none}, {"+1", none}, {"01", none}, {"NaN", none}},
		},
		{"f_sint32", [][2]string{{"2147483647", "2147483647"}, {"-2147483648", "-2147483648"}}, [][2]string{{"2147483648", beyond32}, {"-2147483649", beyond32}}},
		{"f_sfixed32", [][2]string{{"2147483647", "2147483647"}, {"-2147483648", "-2147483648"}}, [][2]string{{"2147483648", beyond32}, {"-2147483649", beyond32}}},
		{"f_uint32", [][2]string{{"4294967295", "4294967295"}, {"0", "0"}, {"-0", "0"}}, [][2]string{{"4294967296", beyondU32}, {"-1", beyondU32}}},
		{"f_fixed32", [][2]string{{"4294967295", "4294967295"}, {"0", "0"}}, [][2]string{{"4294967296", beyondU32}, {"-1", beyondU32}}},
		{
			"f_int64",
			[][2]string{{"9223372036854775807", "9223372036854775807"}, {"-9223372036854775808", "-9223372036854775808"}, {"9007199254740993", "9007199254740993"}},
			[][2]string{{"9223372036854775808", beyond64}, {"-9223372036854775809", beyond64}, {"1e400", beyond64}, {"9223372036854775807.5", none}},
		},
		{"f_sint64", [][2]string{{"9223372036854775807", "9223372036854775807"}, {"-9223372036854775808", "-9223372036854775808"}}, [][2]string{{"9223372036854775808", beyond64}, {"-9223372036854775809", beyond64}}},
		{"f_sfixed64", [][2]string{{"9223372036854775807", "9223372036854775807"}, {"-9223372036854775808", "-9223372036854775808"}}, [][2]string{{"9223372036854775808", beyond64}, {"-9223372036854775809", beyond64}}},
		{"f_uint64", [][2]string{{"18446744073709551615", "18446744073709551615"}}, [][2]string{{"18446744073709551616", beyondU64}, {"-1", beyondU64}}},
		{"f_fixed64", [][2]string{{"18446744073709551615", "18446744073709551615"}}, [][2]string{{"18446744073709551616", beyondU64}, {"-1", beyondU64}}},
		{
			"f_float",
			[][2]string{{"3.4028235e38", "3.4028235e38"}, {"-3.4028235e+38", "-3.4028235e38"}, {"1e-45", "1e-45"}, {"NaN", "nan"}, {"Infinity", "inf"}, {"-Infinity", "-inf"}, {"-0", "-0"}, {"0.1", "0.1"}},
			[][2]string{{"3.5e38", "is outside the range of a 32-bit float"}, {"-1e39", "is outside the range of a 32-bit float"}, {"nan", "is no number"}, {"inf", "is no number"}, {"", "is no number"}},
		},
		{
			"f_double",
			[][2]string{{"1.7976931348623157e308", "1.7976931348623157e308"}, {"5e-324", "5e-324"}, {"NaN", "nan"}, {"Infinity", "inf"}, {"-Infinity", "-inf"}, {"-0", "-0"}},
			[][2]string{{"1.8e308", "is outside the range of a 64-bit float"}, {"-1.8e308", "is outside the range of a 64-bit float"}, {"+Infinity", "is no number"}, {".5", "is no number"}, {"1.", "is no number"}},
		},
		{"f_bool", [][2]string{{"true", "true"}, {"false", "false"}}, [][2]string{{"1", "is neither true nor false"}, {"TRUE", "is neither true nor false"}, {"", "is neither true nor false"}}},
		{"f_string", [][2]string{{"a", `"a"`}, {"é\u2028😀\x00\x1f\"\\", `"é\u2028😀\x00\x1f\"\\"`}, {"&=?#%+ ", `"&=?#%+ "`}}, nil},
		{
			"f_bytes",
			[][2]string{{"AP8=", `"\x00\xff"`}, {"AP8", `"\x00\xff"`}, {"-_-_", `"\xfb\xff\xbf"`}, {"+/+/", `"\xfb\xff\xbf"`}},
			[][2]string{{"a", "is no base64 text"}, {"+_+/", "is no base64 text"}, {"AP8==", "is no base64 text"}, {"AP 8", "is no base64 text"}},
		},
		{
			"f_color",
			[][2]string{{"RED", "RED"}, {"1", "RED"}, {"-1", "MINUS"}, {"COLOR_UNSPECIFIED", "COLOR_UNSPECIFIED"}, {"7", "7"}, {"2147483647", "2147483647"}},
			[][2]string{{"red", noEnum}, {"2147483648", noEnum}, {"PINK", noEnum}, {"", noEnum}},
		},
	} {
		json := s.set.Message("t.All").ByName(tt.field).JSONName()
		calls := func(text string) map[string][2]string {
			value := `"` + strings.NewReplacer(`\`, `\\`, `"`, `\"`, "\x00", `\u0000`, "\x1f", `\u001f`).Replace(text) + `"`
			if text == "true" || text == "false" || (tt.field == "f_color" && strings.Trim(text, "-0123456789") == "" && text != "") {
				// JSON has values of their own for them.
				value = text
			}
			m := map[string][2]string{
				"query": {"GET /query?" + tt.field + "=" + url.QueryEscape(text), ""},
				"body":  {"POST /body", `{"` + json + `":` + value + `}`},
			}
			if text != "" && !strings.ContainsAny(text, "\\\x00\x1f") {
				m["path"] = [2]string{"GET /" + tt.field + "/" + url.PathEscape(text), ""}
			}
			return m
		}
		for _, text := range tt.texts {
			for where, call := range calls(text[0]) {
				t.Run(fmt.Sprintf("%s %q in the %s", tt.field, text[0], where), func(t *testing.T) {
					_, data, err := s.call(t, call[0], call[1])
					if err != nil {
						t.Fatal(err)
					}
					if want := tt.field + ": " + text[1]; !s.same(t, "t.All", data, want) {
						t.Errorf("%s %s gives %s, want %s", call[0], call[1], s.text(t, "t.All", data), want)
					}
				})
			}
		}
		for _, wrong := range tt.wrong {
			for where, call := range calls(wrong[0]) {
				t.Run(fmt.Sprintf("%s %q in the %s", tt.field, wrong[0], where), func(t *testing.T) {
					msg, at := wrong[1], ""
					switch where {
					case "query":
						at = " in query parameter 1"
					case "body":
						at = fmt.Sprintf(" at byte %d", len(json)+4)
						if msg == noEnum && wrong[0] == "2147483648" {
							msg = beyond32
						} else if msg == noEnum {
							msg = `is no name of a value of enum "t.Color"`
						}
					}
					_, _, err := s.call(t, call[0], call[1])
					checkError(t, err, "RZ-RT-029", fmt.Sprintf("field %q %s%s", tt.field, msg, at))
				})
			}
		}
	}
}

// TestWellKnownTypes has every well-known type in the path, the query and the
// body.
func TestWellKnownTypes(t *testing.T) {
	s := newService(t, parts)
	for _, tt := range []struct{ line, body, want string }{
		{"GET /any/t.All/CAE%3D", "", `any { type_url: "t.All" value: "\x08\x01" }`},
		{"GET /query?any.type_url=t.All&any.value=CAE", "", `any { type_url: "t.All" value: "\x08\x01" }`},
		{"POST /body", `{"any":{"@type":"x/t.All","fInt32":5}}`, `any { type_url: "x/t.All" value: "\x18\x05" }`},
		{"GET /time/5/6", "", `time { seconds: 5 nanos: 6 }`},
		{"GET /query?time=1970-01-01T00:00:05.000000006Z", "", `time { seconds: 5 nanos: 6 }`},
		{"GET /query?time=1970-01-01T01:00:05%2B01:00", "", `time { seconds: 5 }`},
		{"GET /query?time.seconds=5&time.nanos=6", "", `time { seconds: 5 nanos: 6 }`},
		{"POST /body", `{"time":"1970-01-01T00:00:05Z"}`, `time { seconds: 5 }`},
		{"GET /span/-5/-6", "", `span { seconds: -5 nanos: -6 }`},
		{"GET /query?span=-5.000000006s", "", `span { seconds: -5 nanos: -6 }`},
		{"GET /query?span.seconds=5", "", `span { seconds: 5 }`},
		{"POST /body", `{"span":"1.5s"}`, `span { seconds: 1 nanos: 500000000 }`},
		{"GET /query?mask=fInt32,any.typeUrl", "", `mask { paths: "f_int32" paths: "any.type_url" }`},
		{"GET /query?mask.paths=f_int32&mask.paths=a", "", `mask { paths: "f_int32" paths: "a" }`},
		{"POST /body", `{"mask":"a,bC"}`, `mask { paths: "a" paths: "b_c" }`},
		{"POST /body", `{"object":{"a":[null,1,"b",true,{}]}}`, `object { fields { key: "a" value { list_value {
			values { null_value: NULL_VALUE } values { number_value: 1 } values { string_value: "b" } values { bool_value: true } values { struct_value {} } } } } }`},
		{"GET /value/number/1.5", "", `value { number_value: 1.5 }`},
		{"GET /value/string/a", "", `value { string_value: "a" }`},
		{"GET /value/bool/true", "", `value { bool_value: true }`},
		{"GET /value/null/NULL_VALUE", "", `value { null_value: NULL_VALUE }`},
		{"GET /query?value.string_value=a", "", `value { string_value: "a" }`},
		{"GET /query?value.numberValue=0", "", `value { number_value: 0 }`},
		{"POST /body", `{"value":null}`, `value { null_value: NULL_VALUE }`},
		{"POST /body", `{"list":[]}`, `list {}`},
		{"GET /null/NULL_VALUE", "", ``},
		{"GET /query?null=0", "", ``},
		{"POST /body", `{"null":null}`, ``},
		{"POST /body", `{"empty":{}}`, `empty {}`},
		{"GET /w_double/-0.5", "", `w_double { value: -0.5 }`},
		{"GET /query?w_double=0", "", `w_double {}`},
		{"GET /query?wDouble.value=2", "", `w_double { value: 2 }`},
		{"POST /body", `{"wDouble":0.5}`, `w_double { value: 0.5 }`},
		{"GET /w_float/0.5", "", `w_float { value: 0.5 }`},
		{"GET /query?w_float=NaN", "", `w_float { value: nan }`},
		{"POST /body", `{"wFloat":"-Infinity"}`, `w_float { value: -inf }`},
		{"GET /w_int64/-9223372036854775808", "", `w_int64 { value: -9223372036854775808 }`},
		{"GET /query?w_int64=9223372036854775807", "", `w_int64 { value: 9223372036854775807 }`},
		{"POST /body", `{"wInt64":"5"}`, `w_int64 { value: 5 }`},
		{"GET /w_uint64/18446744073709551615", "", `w_uint64 { value: 18446744073709551615 }`},
		{"GET /query?w_uint64=5", "", `w_uint64 { value: 5 }`},
		{"POST /body", `{"wUint64":5}`, `w_uint64 { value: 5 }`},
		{"GET /w_int32/-5", "", `w_int32 { value: -5 }`},
		{"GET /query?w_int32=-5", "", `w_int32 { value: -5 }`},
		{"POST /body", `{"wInt32":-5}`, `w_int32 { value: -5 }`},
		{"GET /w_uint32/5", "", `w_uint32 { value: 5 }`},
		{"GET /query?w_uint32=5", "", `w_uint32 { value: 5 }`},
		{"POST /body", `{"wUint32":5}`, `w_uint32 { value: 5 }`},
		{"GET /w_bool/true", "", `w_bool { value: true }`},
		{"GET /query?w_bool=false", "", `w_bool {}`},
		{"POST /body", `{"wBool":true}`, `w_bool { value: true }`},
		{"GET /w_string/a%20b", "", `w_string { value: "a b" }`},
		{"GET /query?w_string=", "", `w_string {}`},
		{"POST /body", `{"wString":"a"}`, `w_string { value: "a" }`},
		{"GET /w_bytes/_w", "", `w_bytes { value: "\xff" }`},
		{"GET /query?w_bytes=/w==", "", `w_bytes { value: "\xff" }`},
		{"POST /body", `{"wBytes":"/w=="}`, `w_bytes { value: "\xff" }`},
		{"GET /raw/text%2Fplain/aGk", "", `raw { content_type: "text/plain" data: "hi" }`},
		{"GET /query?raw.content_type=a/b&raw.data=aGk=", "", `raw { content_type: "a/b" data: "hi" }`},
		{"POST /body", `{"raw":{"contentType":"a/b","data":"aGk="}}`, `raw { content_type: "a/b" data: "hi" }`},
	} {
		t.Run(tt.line+" "+tt.body, func(t *testing.T) {
			_, data, err := s.call(t, tt.line, tt.body)
			if err != nil || !s.same(t, "t.All", data, tt.want) {
				t.Errorf("%s %s gives %s, %v, want %s", tt.line, tt.body, s.text(t, "t.All", data), err, tt.want)
			}
		})
	}
}

// refusing is a service whose rules have a body of every sort.
const refusing = `
	service S {
		rpc Get(Request) returns (Request) { option (google.api.http) = { get: "/get/{id}" }; }
		rpc Field(Request) returns (Request) { option (google.api.http) = { post: "/field/{inner.id}" body: "inner" }; }
		rpc All(Request) returns (Request) { option (google.api.http) = { post: "/all/{id}" body: "*" }; }
		rpc None(Request) returns (Request) { option (google.api.http) = { post: "/none" }; }
		rpc Raw(Request) returns (Request) { option (google.api.http) = { post: "/raw" body: "raw" }; }
		rpc Streams(stream Request) returns (Request) { option (google.api.http) = { post: "/streams" body: "*" }; }
	}
	message Inner { int64 id = 1; string text = 2; repeated Inner more = 3; }
	message Request {
		string id = 1;
		int32 n = 2;
		Inner inner = 3;
		repeated Inner list = 4;
		map<string, string> labels = 5;
		repeated int32 numbers = 6;
		oneof choice { string left = 7; string right = 8; Inner middle = 9; }
		google.api.HttpBody raw = 10;
		google.protobuf.Timestamp time = 11;
	}`

// TestRequestsThatDoNotFit refuses the requests that are no message of their
// method, and says where the fault is without a value of the request.
func TestRequestsThatDoNotFit(t *testing.T) {
	s := newService(t, refusing)
	for _, tt := range []struct{ name, line, body, code, want string }{
		{"an unknown parameter", "GET /get/a?n=1&secret=1", "", "RZ-RT-029", "the message has no field of the name in query parameter 2"},
		{"an unknown field of a message", "GET /get/a?inner.secret=1", "", "RZ-RT-029", `field "inner" has no field of the name in query parameter 1`},
		{"a parameter of a field of a scalar", "GET /get/a?n.x=1", "", "RZ-RT-029", `field "n" is no message, and has no field in query parameter 1`},
		{"a parameter for the field of the path", "GET /get/a?id=a", "", "RZ-RT-029", `field "id" is bound by the path in query parameter 1`},
		{"a parameter for the field of the body", "POST /field/1?inner.text=a", `{}`, "RZ-RT-029", `field "inner" is the body of the request, and no parameter sets it in query parameter 1`},
		{"a parameter beside a body with every field", "POST /all/a?n=1", `{}`, "RZ-RT-029", "the message has every field that the path does not bind in the body, and none in query parameter 1"},
		{"a parameter twice", "GET /get/a?n=1&&n=2", "", "RZ-RT-029", `field "n" is set twice in query parameter 2`},
		{"a parameter with a message", "GET /get/a?inner=1", "", "RZ-RT-029", `field "inner" is a message, which parameters set by its fields in query parameter 1`},
		{"a parameter with a map", "GET /get/a?labels=1", "", "RZ-RT-029", `field "labels" is a map, which no parameter sets in query parameter 1`},
		{"a parameter with an entry of a map", "GET /get/a?labels[x]=1", "", "RZ-RT-029", `the message has no field of the name in query parameter 1`},
		{"a parameter with a list of messages", "GET /get/a?list.id=1", "", "RZ-RT-029", `field "list" is a list, whose elements have no name in query parameter 1`},
		{"a oneof twice", "GET /get/a?left=1&right=1", "", "RZ-RT-029", `field "right" is the second field of oneof "choice", which holds one in query parameter 2`},
		{"a parameter that is no number", "GET /get/a?n=secret", "", "RZ-RT-029", `field "n" is no integer in query parameter 1`},
		{"a parameter that is no UTF-8", "GET /get/a?left=%FF", "", "RZ-RT-029", `field "left" is no valid UTF-8 in query parameter 1`},
		{"a broken escape", "GET /get/a?n=1&left=%zz", "", "RZ-RT-029", "query parameter 2 has a percent sign without two hexadecimal digits after it"},
		{"a broken escape in a name", "GET /get/a?%=1", "", "RZ-RT-029", "query parameter 1 has a percent sign without two hexadecimal digits after it"},
		{"a path that is no UTF-8", "GET /get/%FF", "", "RZ-RT-029", `field "id" is no valid UTF-8`},
		{"a path that is no number", "POST /field/secret", `{}`, "RZ-RT-029", `field "inner.id" is no integer`},
		{"a body where there is none", "GET /get/a", `{"n":1}`, "RZ-RT-029", "the request has a body, and the rule of the method takes none"},
		{"a body where there is none, of another type", "POST /none", "text/plain\nsecret", "RZ-RT-029", "the request has a body without one Content-Type of a JSON media type"},
		{"no JSON where there is no body", "POST /none", `{`, "RZ-RT-028", "the JSON text is not strict JSON: unexpected end of input at byte 1"},
		{"a body of another type", "POST /all/a", "text/plain\n{}", "RZ-RT-029", "the request has a body without one Content-Type of a JSON media type"},
		{"a body without a type", "POST /all/a", "\n{}", "RZ-RT-029", "the request has a body without one Content-Type of a JSON media type"},
		{"a member twice", "POST /all/a", `{"n":1,"n":1}`, "RZ-RT-028", "the JSON text is not strict JSON: duplicate object member name at byte 7"},
		{"no JSON", "POST /all/a", `{"secret`, "RZ-RT-028", "the JSON text is not strict JSON: unexpected end of input at byte 8"},
		{"another JSON value", "POST /all/a", `[]`, "RZ-RT-029", "the message is no object at byte 0"},
		{"an unknown member", "POST /all/a", `{"secret":1}`, "RZ-RT-029", `the message has a member that is no field of message "t.Request" at byte 1`},
		{"a member that does not fit", "POST /all/a", `{"inner":{"more":[{"id":"secret"}]}}`, "RZ-RT-029", `field "inner.more[0].id" is no integer at byte 24`},
		{"the field of the path with another value", "POST /all/a", `{"id":"b"}`, "RZ-RT-029", `field "id" has another value in the path at byte 6`},
		{"a oneof twice in the body", "POST /all/a", `{"left":"","right":""}`, "RZ-RT-029", `field "right" is the second field of oneof "choice", which holds one at byte 11`},
		{"JSON of two types", "POST /all/a", "application/json, application/json\n{}", "RZ-RT-028", "the JSON text has a Content-Type that names JSON and is not one media type"},
		{"JSON of two field lines", "POST /all/a", "text/plain\rapplication/json\n{}", "RZ-RT-028", "the JSON text has a Content-Type that names JSON and is not one media type"},
		{"JSON of a malformed type", "POST /none", "application/json; charset\n{}", "RZ-RT-028", "the JSON text has a Content-Type that names JSON and is not one media type"},
		{"two types without JSON", "POST /all/a", "text/plain\rtext/html\n{}", "RZ-RT-029", "the request has a body without one Content-Type of a JSON media type"},
		{"raw content of two types", "POST /raw", "a/b\rc/d\nc", "RZ-RT-029", "the body has more than one Content-Type"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			_, data, err := s.call(t, tt.line, tt.body)
			checkError(t, err, tt.code, tt.want)
			if len(data) > 0 {
				t.Errorf("ReadRequest() returns %x beside an error", data)
			}
			if strings.Contains(fmt.Sprint(err), "secret") {
				t.Errorf("the error %v repeats the request", err)
			}
		})
	}
}

// TestRequestsThatFit has what the specification leaves open, and what a client
// may write in more than one way.
func TestRequestsThatFit(t *testing.T) {
	s := newService(t, refusing)
	for _, tt := range []struct{ name, line, body, want string }{
		{"names of the .proto file and of JSON", "GET /get/a?time=1970-01-01T00:00:00Z&inner.text=b", "", `id: "a" time {} inner { text: "b" }`},
		{"a plus sign and escapes", "GET /get/a?left=a+b%2Bc%26", "", `id: "a" left: "a b+c&"`},
		{"an escaped name", "GET /get/a?%6e=1&inner%2Etext=b", "", `id: "a" n: 1 inner { text: "b" }`},
		{"a semicolon", "GET /get/a?left=a;n=1", "", `id: "a" left: "a;n=1"`},
		{"empty parameters", "GET /get/a?&&n=1&", "", `id: "a" n: 1`},
		{"a parameter without a value", "GET /get/a?left", "", `id: "a" left: ""`},
		{"a parameter with a default value", "GET /get/a?n=0", "", `id: "a"`},
		{"a list in parameters", "GET /get/a?numbers=1&n=5&numbers=-2", "", `id: "a" n: 5 numbers: 1 numbers: -2`},
		{"a field of a message in a oneof", "GET /get/a?middle.id=1&middle.text=b", "", `id: "a" middle { id: 1 text: "b" }`},
		{"no body, with every field", "POST /all/a", "", `id: "a"`},
		{"no body, with one field", "POST /field/5", "", `inner { id: 5 }`},
		{"the field of the path in the body as well", "POST /field/5", `{"id":"5","text":"b"}`, `inner { id: 5 text: "b" }`},
		{"null in the body", "POST /all/a", `{"n":null,"inner":null}`, `id: "a"`},
		{"an empty object where there is no body", "POST /none", ` { } `, ``},
		{"no body where there is none", "POST /none?n=1", "", `n: 1`},
		{"a type with parameters", "POST /all/a", "Application/JSON; charset=utf-8\n{\"n\":1}", `id: "a" n: 1`},
		{"a type that builds on JSON", "POST /all/a", "application/merge-patch+json\n{\"n\":1}", `id: "a" n: 1`},
		{"raw content", "POST /raw?n=1", "image/png\n\x00\xff{", `n: 1 raw { content_type: "image/png" data: "\x00\xff{" }`},
		{"raw content that is JSON", "POST /raw", "application/json\n{\"a\":1,\"a\":1}", `raw { content_type: "application/json" data: "{\"a\":1,\"a\":1}" }`},
		{"no raw content but a type", "POST /raw", "image/png\n", `raw { content_type: "image/png" }`},
		{"no raw content", "POST /raw", "", ``},
	} {
		t.Run(tt.name, func(t *testing.T) {
			_, data, err := s.call(t, tt.line, tt.body)
			if err != nil || !s.same(t, "t.Request", data, tt.want) {
				t.Errorf("%s %s gives %s, %v, want %s", tt.line, tt.body, s.text(t, "t.Request", data), err, tt.want)
			}
		})
	}
	t.Run("raw content without a type", func(t *testing.T) {
		req := &transcode.Request{Method: http.MethodPost, Path: "/raw", Body: []byte("a")}
		b, _ := s.table.Find(req.Method, req.Path)
		data, err := s.t.ReadRequest([]byte("before "), b, req, noLimit)
		if err != nil || string(data[:7]) != "before " || !s.same(t, "t.Request", data[7:], `raw { data: "a" }`) {
			t.Errorf("ReadRequest() = %q, %v", data, err)
		}
	})
}
