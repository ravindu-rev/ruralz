// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package argschema_test

import (
	"encoding/json"
	"errors"
	"fmt"
	"reflect"
	"strings"
	"testing"

	"github.com/ravindu-rev/ruralz/internal/grpc/argschema"
	"github.com/ravindu-rev/ruralz/internal/grpc/descriptor/descriptortest"
	"github.com/ravindu-rev/ruralz/internal/grpc/httprule"
	"github.com/ravindu-rev/ruralz/internal/routematch"
	"github.com/ravindu-rev/ruralz/internal/testkit/allocs"
)

// imports starts every source of the tests.
const imports = `
	package t;
	import "google/api/annotations.proto";
	import "google/api/httpbody.proto";
	import "google/protobuf/any.proto";
	import "google/protobuf/duration.proto";
	import "google/protobuf/empty.proto";
	import "google/protobuf/field_mask.proto";
	import "google/protobuf/struct.proto";
	import "google/protobuf/timestamp.proto";
	import "google/protobuf/wrappers.proto";
`

// ruleOf returns the rule of a method that takes the message type in, whose types are
// declared by types: proto3, but for a source that starts with proto2.
func ruleOf(tb testing.TB, rule, in, types string) *httprule.Binding {
	tb.Helper()
	syntax := `syntax = "proto3";`
	if rest, ok := strings.CutPrefix(types, "proto2"); ok {
		syntax, types = `syntax = "proto2";`, rest
	}
	set := descriptortest.Parse(tb, descriptortest.Text(syntax+imports+types+`
		message Out {}
		service S { rpc Do (`+in+`) returns (Out) { option (google.api.http) = {`+rule+`}; } }`))
	list, err := httprule.Compile(set.Method("t.S", "Do"))
	if err != nil {
		tb.Fatal(err)
	}
	return list[0]
}

// segmentsOf returns the segments of a path template.
func segmentsOf(tb testing.TB, template string) []routematch.Segment {
	tb.Helper()
	p, err := routematch.ParseTemplate(template)
	if err != nil {
		tb.Fatal(err)
	}
	return p.Segments
}

// decode returns the value of a JSON text, whose numbers keep their digits.
func decode(tb testing.TB, text string) any {
	tb.Helper()
	d := json.NewDecoder(strings.NewReader(text))
	d.UseNumber()
	var v any
	if err := d.Decode(&v); err != nil {
		tb.Fatalf("%s: %v", text, err)
	}
	return v
}

// object returns the schema of an object with the properties, JSON text, and no other.
// more are further members of the schema, each with a comma after it.
func object(more, properties string) string {
	return `{"type":"object","additionalProperties":false,` + more + `"properties":{` + properties + `}}`
}

// The schemas of the fields that most cases have.
const (
	str       = `{"type":"string"}`
	boolean   = `{"type":"boolean"}`
	kind      = `{"type":"string","enum":["ANY","NEW","OLD"]}`
	int32s    = `{"type":"integer","minimum":-2147483648,"maximum":2147483647}`
	uint32s   = `{"type":"integer","minimum":0,"maximum":4294967295}`
	int64s    = `{"type":["integer","string"],"pattern":"^-?[0-9]+$"}`
	uint64s   = `{"type":["integer","string"],"pattern":"^[0-9]+$","minimum":0}`
	timestamp = `{"type":"string","format":"date-time"}`
	duration  = `{"type":"string","pattern":"^-?[0-9]+(\\.[0-9]{1,9})?s$","description":"A time in seconds, such as 1.5s."}`
	mask      = `{"type":"string","description":"Names of fields, such as user.displayName, separated by commas."}`
	anyValue  = `{"type":"object","required":["@type"],"properties":{"@type":{"type":"string","description":"The type of the message, such as type.googleapis.com/google.protobuf.Duration."}}}`
)

// scalars is a message with a field of every scalar type. The names of the values of an
// enum are in the order of its declaration, each number once.
const (
	scalars = `
		enum Kind { option allow_alias = true; ANY = 0; NEW = 5; FRESH = 5; OLD = 1; }
		message In {
			string text = 1; bytes data = 2; bool ok = 3; float ratio = 4; double weight = 5; Kind kind = 6;
			int32 i32 = 7; sint32 s32 = 8; sfixed32 f32 = 9; uint32 u32 = 10; fixed32 x32 = 11;
			int64 i64 = 12; sint64 s64 = 13; sfixed64 f64 = 14; uint64 u64 = 15; fixed64 x64 = 16;
		}`
	scalarProperties = `"text":` + str + `,"data":{"type":"string","contentEncoding":"base64"},"ok":` + boolean + `,"ratio":{"type":"number"},"weight":{"type":"number"},
		"kind":` + kind + `,"i32":` + int32s + `,"s32":` + int32s + `,"f32":` + int32s + `,"u32":` + uint32s + `,"x32":` + uint32s + `,
		"i64":` + int64s + `,"s64":` + int64s + `,"f64":` + int64s + `,"u64":` + uint64s + `,"x64":` + uint64s
)

// known is a message with a field of every type that has a JSON form of its own.
const known = `
	message In {
		google.protobuf.Timestamp at = 1; google.protobuf.Duration wait = 2; google.protobuf.FieldMask mask = 3;
		google.protobuf.Struct extra = 4; google.protobuf.ListValue list = 5; google.protobuf.Value value = 6;
		google.protobuf.Any any = 7; google.protobuf.StringValue name = 8; google.protobuf.Int64Value size = 9;
		google.protobuf.NullValue none = 10; google.protobuf.Empty empty = 11;
		repeated google.protobuf.Timestamp times = 12; repeated google.protobuf.Value values = 13;
	}`

// TestOf: the schema has a member for each capture of the Route's path and one for each
// field that the rest of a request sets, in the form that the request has it in.
func TestOf(t *testing.T) {
	for _, tt := range []struct {
		name string
		// rule is the annotation of a method that takes in, and types what the source
		// declares.
		rule, in, types string
		// method and path are those of the requests.
		method, path string
		want         string
	}{
		{"scalars in a query", `get: "/v1"`, "In", scalars, "GET", "/v1", object("", scalarProperties)},
		{"scalars in a body", `post: "/v1" body: "*"`, "In", scalars, "POST", "/v1", object("", scalarProperties)},
		{
			"scalars in the path", `get: "/{text}/{data}/{ok}/{weight}/{kind}/{i32}/{u32}/{i64}/{u64}/{ratio}/{s32}/{f32}/{x32}/{s64}/{f64}/{x64}"`, "In", scalars,
			"GET", "/{a}/{b}/{c}/{d}/{e}/{f}/{g}/{h}/{i}/1/1/1/1/1/1/1",
			object(`"required":["a","b","c","d","e","f","g","h","i"],`, `"a":`+str+`,"b":{"type":"string","contentEncoding":"base64"},"c":`+boolean+`,"d":{"type":"number"},
				"e":`+kind+`,"f":`+int32s+`,"g":`+uint32s+`,"h":`+int64s+`,"i":`+uint64s),
		},
		{
			"captures beside a query", `get: "/v1/shelves/{shelf}/books/{book}"`, "In", `message In { string shelf = 1; int64 book = 2; string view = 3; }`,
			"GET", "/v1/shelves/{shelf}/books/{id}", object(`"required":["shelf","id"],`, `"shelf":`+str+`,"id":`+int64s+`,"view":`+str),
		},
		{
			"HEAD of a rule for GET", `get: "/v1/{id}"`, "In", `message In { string id = 1; bool full = 2; }`,
			"HEAD", "/v1/{id}", object(`"required":["id"],`, `"id":`+str+`,"full":`+boolean),
		},
		{
			"a POST without a body", `post: "/v1/{id}/run"`, "In", `message In { string id = 1; repeated string tags = 2; repeated google.protobuf.Duration waits = 3; }`,
			"POST", "/v1/{id}/run", object(`"required":["id"],`, `"id":`+str+`,"tags":{"type":"array","items":`+str+`}`),
		},
		{
			"a variable of several segments", `get: "/v1/{name=shelves/*/books/*}"`, "In", `message In { string name = 1; string view = 2; }`,
			"GET", "/v1/shelves/{shelf}/books/{book}", object(`"required":["shelf","book"],`, `"shelf":`+str+`,"book":`+str+`,"view":`+str),
		},
		{
			"a variable of the rest", `get: "/v1/{path=**}"`, "In", `message In { bytes path = 1; }`,
			"GET", "/v1/{dir}/{file}", object(`"required":["dir","file"],`, `"dir":`+str+`,"file":`+str),
		},
		{
			"a wildcard that binds nothing", `get: "/v1/*/books/{id}"`, "In", `message In { bool id = 1; }`,
			"GET", "/v1/{region}/books/{id}", object(`"required":["region","id"],`, `"region":`+str+`,"id":`+boolean),
		},
		{
			// The path of the Route says what the variable holds.
			"a path without a capture", `get: "/v1/books/{id}"`, "In", `message In { string id = 1; string view = 2; }`,
			"GET", "/v1/books/first", object("", `"view":`+str),
		},
		{
			"nothing to say", `get: "/v1/books/{id}"`, "In", `message In { string id = 1; }`,
			"GET", "/v1/books/first", `{"type":"object","additionalProperties":false}`,
		},
		{
			"lists and maps in a body", `post: "/v1" body: "*"`, "In", `
			message In {
				repeated string tags = 1; repeated google.protobuf.Duration waits = 2; map<string, string> labels = 3; map<int32, bytes> numbers = 4;
				map<fixed64, bool> flags = 5; map<bool, google.protobuf.Timestamp> times = 6; map<sint64, Item> items = 7; map<string, google.protobuf.NullValue> nulls = 8;
			}
			message Item { string sku = 1; }`,
			"POST", "/v1", object("", `
				"tags":{"type":"array","items":`+str+`},"waits":{"type":"array","items":`+duration+`},"labels":{"type":"object","additionalProperties":`+str+`},
				"numbers":{"type":"object","propertyNames":{"pattern":"^(0|-?[1-9][0-9]*)$"},"additionalProperties":{"type":"string","contentEncoding":"base64"}},
				"flags":{"type":"object","propertyNames":{"pattern":"^(0|[1-9][0-9]*)$"},"additionalProperties":`+boolean+`},
				"times":{"type":"object","propertyNames":{"enum":["true","false"]},"additionalProperties":`+timestamp+`},
				"items":{"type":"object","propertyNames":{"pattern":"^(0|-?[1-9][0-9]*)$"},"additionalProperties":`+object("", `"sku":`+str)+`},
				"nulls":{"type":"object","additionalProperties":{"type":"null"}}`),
		},
		{
			"lists and maps in a query", `get: "/v1"`, "In", `
			message In { repeated string tags = 1; repeated google.protobuf.Duration waits = 2; map<string, string> labels = 3; repeated Item items = 4; Item item = 5; }
			message Item { repeated int32 sizes = 1; map<int32, string> names = 2; }`,
			"GET", "/v1", object("", `"tags":{"type":"array","items":`+str+`},"item":`+object("", `"sizes":{"type":"array","items":`+int32s+`}`)),
		},
		{
			"types with a JSON form of their own in a body", `post: "/v1" body: "*"`, "In", known, "POST", "/v1", object("", `
				"at":`+timestamp+`,"wait":`+duration+`,"mask":`+mask+`,"extra":{"type":"object"},"list":{"type":"array"},"value":{},"any":`+anyValue+`,
				"name":`+str+`,"size":`+int64s+`,"none":{"type":"null"},"empty":{"type":"object","additionalProperties":false},
				"times":{"type":"array","items":`+timestamp+`},"values":{"type":"array","items":{}}`),
		},
		{
			// A value and a message of any type are set by their fields, and an object, a
			// list and an empty message hold nothing that a parameter sets.
			"types with a JSON form of their own in a query", `get: "/v1"`, "In", known, "GET", "/v1", object("", `
				"at":`+timestamp+`,"wait":`+duration+`,"mask":`+mask+`,"name":`+str+`,"size":`+int64s+`,"none":{"type":"string","enum":["NULL_VALUE"]},
				"any":`+object("", `"typeUrl":`+str+`,"value":{"type":"string","contentEncoding":"base64"}`)+`,
				"value":`+object(`"description":"At most one of nullValue, numberValue, stringValue, boolValue may be set.",`,
				`"nullValue":{"type":"string","enum":["NULL_VALUE"]},"numberValue":{"type":"number"},"stringValue":`+str+`,"boolValue":`+boolean)),
		},
		{
			"the body is one field", `patch: "/v1/books/{id}" body: "book"`, "In", `
			message In { string id = 1; Book book = 2; google.protobuf.FieldMask update_mask = 3; Book other = 4; }
			message Book { string title = 1; repeated Book sequels = 2; google.protobuf.Struct extra = 3; }`,
			"PATCH", "/v1/books/{id}", `{"type":"object","additionalProperties":false,"required":["id"],"properties":{"id":` + str + `,"book":{"$ref":"#/$defs/t.Book"},
				"updateMask":` + mask + `,"other":` + object("", `"title":`+str) + `},
				"$defs":{"t.Book":` + object("", `"title":`+str+`,"sequels":{"type":"array","items":{"$ref":"#/$defs/t.Book"}},"extra":{"type":"object"}`) + `}}`,
		},
		{
			"the body is a list", `post: "/v1/books" body: "books"`, "In", `message In { repeated Book books = 1; bool dry_run = 2; } message Book { string title = 1; }`,
			"POST", "/v1/books", object("", `"books":{"type":"array","items":`+object("", `"title":`+str)+`},"dryRun":`+boolean),
		},
		{
			"the path sets a part of the body", `patch: "/v1/{book.name=shelves/*}" body: "book"`, "In", `
			message In { Book book = 1; } message Book { string name = 1; string title = 2; Book sequel = 3; }`,
			"PATCH", "/v1/shelves/{shelf}", `{"type":"object","additionalProperties":false,"required":["shelf"],"properties":{"shelf":` + str + `,
				"book":` + object("", `"title":`+str+`,"sequel":{"$ref":"#/$defs/t.Book"}`) + `},
				"$defs":{"t.Book":` + object("", `"name":`+str+`,"title":`+str+`,"sequel":{"$ref":"#/$defs/t.Book"}`) + `}}`,
		},
		{
			"the path sets fields deep inside", `post: "/v1/{a.b.id}/{a.name}" body: "*"`, "In", `
			message In { A a = 1; A c = 2; } message A { B b = 1; string name = 2; int32 n = 3; } message B { string id = 1; }`,
			"POST", "/v1/{id}/{name}", object(`"required":["id","name"],`, `"id":`+str+`,"name":`+str+`,"a":`+object("", `"n":`+int32s)+`,
				"c":`+object("", `"b":`+object("", `"id":`+str)+`,"name":`+str+`,"n":`+int32s)),
		},
		{
			// JSON has the time as one text, so its other field has no place in a body.
			"the path sets a part of a time", `put: "/v1/{at.seconds}" body: "*"`, "In", `message In { google.protobuf.Timestamp at = 1; }`,
			"PUT", "/v1/{second}", object(`"required":["second"],`, `"second":`+int64s),
		},
		{
			"the path sets a part of a time beside the query", `get: "/v1/{at.seconds}"`, "In", `message In { google.protobuf.Timestamp at = 1; }`,
			"GET", "/v1/{second}", object(`"required":["second"],`, `"second":`+int64s+`,"at":`+object("", `"nanos":`+int32s)),
		},
		{
			"a rule for every method, with a body", `custom { kind: "*" path: "/v1/{id}" } body: "*"`, "In", `message In { string id = 1; string note = 2; }`,
			"PUT", "/v1/{id}", object(`"required":["id"],`, `"id":`+str+`,"note":`+str),
		},
		{
			"a rule for every method, without its body", `custom { kind: "*" path: "/v1/{id}" } body: "*"`, "In", `message In { string id = 1; string note = 2; }`,
			"DELETE", "/v1/{id}", object(`"required":["id"],`, `"id":`+str),
		},
		{
			"a rule for every method, without the field of its body", `custom { kind: "*" path: "/v1/{id}" } body: "note"`, "In",
			`message In { string id = 1; oneof of { string note = 2; string line = 3; string text = 4; } }`,
			"GET", "/v1/{id}", object(`"required":["id"],"description":"At most one of line, text may be set.",`, `"id":`+str+`,"line":`+str+`,"text":`+str),
		},
		{
			"oneofs", `post: "/v1" body: "*"`, "In", `
			message In { oneof pay { string card = 1; bool cash = 2; } optional string note = 3; oneof alone { string one = 4; } oneof to { Place home = 5; Place work = 6; } }
			message Place { oneof by { string city = 1; string zip = 2; } }`,
			"POST", "/v1", `{"type":"object","additionalProperties":false,"description":"At most one of card, cash may be set. At most one of home, work may be set.",
				"properties":{"card":` + str + `,"cash":` + boolean + `,"note":` + str + `,"one":` + str + `,"home":{"$ref":"#/$defs/t.Place"},"work":{"$ref":"#/$defs/t.Place"}},
				"$defs":{"t.Place":` + object(`"description":"At most one of city, zip may be set.",`, `"city":`+str+`,"zip":`+str) + `}}`,
		},
		{
			"the path sets one of a oneof", `get: "/v1/{card}"`, "In", `message In { oneof pay { string card = 1; bool cash = 2; } string note = 3; }`,
			"GET", "/v1/{card}", object(`"required":["card"],`, `"card":`+str+`,"note":`+str),
		},
		{
			"one type in a body and in a query", `post: "/v1" body: "first"`, "In", `
			message In { Node first = 1; Node second = 2; } message Node { string name = 1; Node next = 2; map<string, string> labels = 3; }`,
			"POST", "/v1", `{"type":"object","additionalProperties":false,"properties":{"first":{"$ref":"#/$defs/t.Node"},"second":{"$ref":"#/$defs/t.Node-query"}},
				"$defs":{"t.Node":` + object("", `"name":`+str+`,"next":{"$ref":"#/$defs/t.Node"},"labels":{"type":"object","additionalProperties":`+str+`}`) + `,
				"t.Node-query":` + object("", `"name":`+str+`,"next":{"$ref":"#/$defs/t.Node-query"}`) + `}}`,
		},
		{
			"types that name each other", `post: "/v1" body: "*"`, "In", `
			message In { A a = 1; In again = 2; } message A { B b = 1; } message B { A a = 1; string end = 2; }`,
			"POST", "/v1", `{"type":"object","additionalProperties":false,"properties":{"a":{"$ref":"#/$defs/t.A"},"again":{"$ref":"#/$defs/t.In"}},
				"$defs":{"t.A":` + object("", `"b":`+object("", `"a":{"$ref":"#/$defs/t.A"},"end":`+str)) + `,
				"t.In":` + object("", `"a":{"$ref":"#/$defs/t.A"},"again":{"$ref":"#/$defs/t.In"}`) + `}}`,
		},
		{
			"required fields and a group", `post: "/v1/{book.id}" body: "*"`, "In", `proto2
			message In { required string name = 1; required Book book = 2; optional group Extra = 3 { required int32 size = 1; } optional Book other = 4; }
			message Book { required string id = 1; required string title = 2; }`,
			"POST", "/v1/{id}", object(`"required":["id","name","book"],`, `"id":`+str+`,"name":`+str+`,"book":`+object(`"required":["title"],`, `"title":`+str)+`,
				"extra":`+object(`"required":["size"],`, `"size":`+int32s)+`,"other":`+object(`"required":["id","title"],`, `"id":`+str+`,"title":`+str)),
		},
		{
			// A name with a point leads into a message in a query, and one with a bracket
			// may be that of an extension. So the field has its other name, in a body too,
			// unless that one is the name of another field.
			"names", `post: "/v1" body: "deep"`, "In", `proto2
			message In {
				extensions 100 to 200;
				optional string plain_name = 1; optional string own = 2 [json_name = "with.point"]; optional string lost = 3 [json_name = "x.y"]; optional string other = 4 [json_name = "lost"];
				optional Deep deep = 5; optional bool bracket = 6 [json_name = "[c"];
			}
			message Deep {
				extensions 100 to 200;
				optional string own = 1 [json_name = "with.point"]; optional string lost = 2 [json_name = "x.y"]; optional string other = 3 [json_name = "lost"]; optional bool bracket = 4 [json_name = "[c"];
			}
			extend In { optional string more = 100; } extend Deep { optional string more_deep = 100; }`,
			"POST", "/v1", object("", `"plainName":`+str+`,"own":`+str+`,"lost":`+str+`,"bracket":`+boolean+`,
				"deep":`+object("", `"own":`+str+`,"lost":`+str+`,"bracket":`+boolean)),
		},
		{"an object as the body", `post: "/v1" body: "*"`, "google.protobuf.Struct", "", "POST", "/v1", `{"type":"object"}`},
		{
			"a value as the body", `post: "/v1/*" body: "*"`, "google.protobuf.Value", "",
			"POST", "/v1/{region}", `{"type":"object","required":["region"],"properties":{"region":` + str + `}}`,
		},
		{"a message of any type as the body", `post: "/v1" body: "*"`, "google.protobuf.Any", "", "POST", "/v1", anyValue},
		{
			"a message of raw content beside the body", `post: "/v1" body: "name"`, "In", `message In { string name = 1; google.api.HttpBody raw = 2; }`,
			"POST", "/v1", object("", `"name":`+str+`,"raw":`+object("", `"contentType":`+str+`,"data":{"type":"string","contentEncoding":"base64"}`)),
		},
		{
			"a message of raw content inside the body", `post: "/v1" body: "*"`, "In", `message In { google.api.HttpBody raw = 1; }`,
			"POST", "/v1", object("", `"raw":`+object("", `"contentType":`+str+`,"data":{"type":"string","contentEncoding":"base64"},"extensions":{"type":"array","items":`+anyValue+`}`)),
		},
		{"a time in the query of a body of none", `get: "/v1"`, "google.protobuf.Timestamp", "", "GET", "/v1", object("", `"seconds":`+int64s+`,"nanos":`+int32s)},
	} {
		t.Run(tt.name, func(t *testing.T) {
			got, size, err := argschema.Of(ruleOf(t, tt.rule, tt.in, tt.types), tt.method, segmentsOf(t, tt.path))
			if err != nil {
				t.Fatal(err)
			}
			text, err := json.Marshal(got)
			if err != nil {
				t.Fatal(err)
			}
			if !reflect.DeepEqual(decode(t, string(text)), decode(t, tt.want)) || size != len(text) {
				want, _ := json.Marshal(decode(t, tt.want))
				t.Errorf("Of() has %d bytes:\n%s\nwant\n%s", size, text, want)
			}
		})
	}
}

// TestOfRefuses: a request that no object describes has no schema, and the error says
// what to do about it. A schema that is too large has the bytes of the limit.
func TestOfRefuses(t *testing.T) {
	const writeOwn = "write the tool's inputSchema"
	chain := func(n int) string {
		var b strings.Builder
		b.WriteString("message In { M0 m = 1; }")
		for i := range n {
			fmt.Fprintf(&b, " message M%d { M%d m = 1; string id = 2; }", i, i+1)
		}
		fmt.Fprintf(&b, " message M%d { string id = 1; }", n)
		return b.String()
	}
	for _, tt := range []struct {
		name            string
		rule, in, types string
		method, path    string
		msg, hint       string
	}{
		{
			"raw content as the body", `post: "/v1" body: "*"`, "google.api.HttpBody", "", "POST", "/v1",
			"its body is a google.api.HttpBody, which takes any content", writeOwn,
		},
		{
			"raw content as the field of the body", `post: "/v1" body: "raw"`, "In", `message In { google.api.HttpBody raw = 1; }`, "POST", "/v1",
			"its body is a google.api.HttpBody, which takes any content", writeOwn,
		},
		{
			"a list as the body", `post: "/v1" body: "*"`, "google.protobuf.ListValue", "", "POST", "/v1",
			"its body is a google.protobuf.ListValue, which is no object in JSON", "",
		},
		{
			"a capture with the name of another field", `get: "/v1/{id}"`, "In", `message In { string id = 1; string book_name = 2; }`, "GET", "/v1/{bookName}",
			`a field of its request message is named like the capture "bookName" of match.path, which does not set it`, "give the capture another name, or " + writeOwn,
		},
		{
			"a field very deep in the path", `get: "/v1/{` + strings.Repeat("m.", 16) + `id}"`, "In", chain(16), "GET", "/v1/{id}",
			"its path binds a field more than 16 messages deep", writeOwn,
		},
		{
			"too many fields", `post: "/v1" body: "*"`, "In", fields(20_000), "POST", "/v1",
			"the schema of its request message has more than 262144 bytes", writeOwn,
		},
		{
			// The schema of each field is short, and the names are not.
			"long names", `post: "/v1" body: "*"`, "In", "message " + strings.Repeat("M", 900) + " { string a = 1; } message In { " + references(300, strings.Repeat("M", 900)) + " }", "POST", "/v1",
			"the schema of its request message has more than 262144 bytes", writeOwn,
		},
	} {
		t.Run(tt.name, func(t *testing.T) {
			doc, size, err := argschema.Of(ruleOf(t, tt.rule, tt.in, tt.types), tt.method, segmentsOf(t, tt.path))
			want := 0
			if strings.Contains(tt.msg, "262144") {
				want = argschema.MaxBytes
			}
			var e *argschema.Error
			if doc != nil || size != want || !errors.As(err, &e) || e.Error() != tt.msg || e.Hint != tt.hint {
				t.Errorf("Of() = %d bytes, %v with %+v, want no schema and %d bytes, %q with the hint %q", size, err, e, want, tt.msg, tt.hint)
			}
		})
	}
}

// fields returns a message type with n fields.
func fields(n int) string {
	var b strings.Builder
	b.WriteString("message In {")
	for i := range n {
		fmt.Fprintf(&b, " string f%d = %d;", i, i+1)
	}
	return b.String() + " }"
}

// references returns n fields of a message type.
func references(n int, name string) string {
	var b strings.Builder
	for i := range n {
		fmt.Fprintf(&b, " %s f%d = %d;", name, i, i+1)
	}
	return b.String()
}

// TestObject: an object is no body of a method that takes a text or a list, and the
// question does not come up where the request has no such body.
func TestObject(t *testing.T) {
	for _, tt := range []struct {
		rule, in, method string
		want             bool
	}{
		{`post: "/v1" body: "*"`, "In", "POST", true},
		{`post: "/v1" body: "*"`, "google.protobuf.Struct", "POST", true},
		{`post: "/v1" body: "*"`, "google.protobuf.Value", "POST", true},
		{`post: "/v1" body: "*"`, "google.protobuf.Any", "POST", true},
		{`post: "/v1" body: "*"`, "google.protobuf.Empty", "POST", true},
		{`post: "/v1" body: "*"`, "google.api.HttpBody", "POST", true},
		{`post: "/v1" body: "*"`, "google.protobuf.ListValue", "POST", false},
		{`post: "/v1" body: "*"`, "google.protobuf.Timestamp", "POST", false},
		{`post: "/v1" body: "*"`, "google.protobuf.Duration", "POST", false},
		{`post: "/v1" body: "*"`, "google.protobuf.FieldMask", "POST", false},
		{`post: "/v1" body: "*"`, "google.protobuf.BoolValue", "POST", false},
		{`post: "/v1" body: "values"`, "google.protobuf.ListValue", "POST", true},
		{`post: "/v1"`, "google.protobuf.BoolValue", "POST", true},
		{`custom { kind: "*" path: "/v1" } body: "*"`, "google.protobuf.ListValue", "PATCH", false},
		{`custom { kind: "*" path: "/v1" } body: "*"`, "google.protobuf.ListValue", "GET", true},
	} {
		if got := argschema.Object(ruleOf(t, tt.rule, tt.in, "message In {}"), tt.method); got != tt.want {
			t.Errorf("Object(%s of %s, %s) = %v, want %v", tt.rule, tt.in, tt.method, got, tt.want)
		}
	}
}

// depth returns how deep a decoded JSON value nests.
func depth(v any) int {
	most := 0
	switch v := v.(type) {
	case map[string]any:
		for _, e := range v {
			most = max(most, depth(e))
		}
	case []any:
		for _, e := range v {
			most = max(most, depth(e))
		}
	default:
		return 0
	}
	return most + 1
}

// TestOfNestsShallow: a schema nests less deep than a Bundle may, however deep the
// messages do: at some depth a message is a definition of its own.
func TestOfNestsShallow(t *testing.T) {
	var b strings.Builder
	const levels = 200
	for i := range levels {
		fmt.Fprintf(&b, "message M%d { repeated M%d m = 1; string at%d = 2; }\n", i, i+1, i)
	}
	fmt.Fprintf(&b, "message M%d { string at%d = 1; }", levels, levels)
	doc, _, err := argschema.Of(ruleOf(t, `post: "/v1" body: "*"`, "M0", b.String()), "POST", nil)
	if err != nil {
		t.Fatal(err)
	}
	// A Bundle nests 128 levels at the most, and holds the schema some levels down.
	if got := depth(doc); got > 100 {
		t.Errorf("the schema nests %d levels deep", got)
	}
	text, err := json.Marshal(doc)
	if err != nil {
		t.Fatal(err)
	}
	for i := range levels + 1 {
		if got := strings.Count(string(text), fmt.Sprintf(`"at%d":`, i)); got != 1 {
			t.Errorf("the field of message %d stands in the schema %d times", i, got)
		}
	}
}

// TestOfStopsEarly: the memory of a schema that turns out too large has a bound, whatever
// is left to write.
func TestOfStopsEarly(t *testing.T) {
	var b strings.Builder
	b.WriteString("enum Kind { ANY = 0;")
	for i := range 20_000 {
		fmt.Fprintf(&b, " V%d = %d;", i, i+1)
	}
	b.WriteString(" } message Leaf { Kind kind = 1; }")
	for _, tt := range []struct{ name, types string }{
		{"many fields", fields(60_000)},
		{"a long enum again and again", b.String() + " message In { " + references(500, "Kind") + " }"},
		{"a long enum in many types", b.String() + " message In { map<string, Kind> a = 1; map<string, Kind> b = 2; repeated Kind c = 3; Leaf d = 4; }"},
	} {
		rule := ruleOf(t, `post: "/v1" body: "*"`, "In", tt.types)
		var err error
		took := allocs.Least(3, func() { _, _, err = argschema.Of(rule, "POST", nil) })
		if err == nil || took > 16<<20 {
			t.Errorf("%s: Of() takes %d bytes for the error %v", tt.name, took, err)
		}
	}
}
