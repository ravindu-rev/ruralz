// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package argschema_test

import (
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"slices"
	"strings"
	"testing"

	"github.com/ravindu-rev/ruralz/internal/grpc/argschema"
	"github.com/ravindu-rev/ruralz/internal/grpc/httprule"
	"github.com/ravindu-rev/ruralz/internal/testkit/allocs"
)

// pathOf returns the segments of a path whose wildcards are asterisks.
func pathOf(path string) []httprule.Segment {
	var segments []httprule.Segment
	for text := range strings.SplitSeq(path[1:], "/") {
		s := httprule.Segment{Text: text}
		if text == "*" {
			s = httprule.Segment{Kind: httprule.One}
		}
		segments = append(segments, s)
	}
	return segments
}

// compact returns the JSON text of v, whose objects have their members by name.
func compact(tb testing.TB, v any) string {
	tb.Helper()
	text, err := json.Marshal(v)
	if err != nil {
		tb.Fatal(err)
	}
	return string(text)
}

// want returns text, a line for each part with a JSON text behind the last space of its
// name, as [tell] writes it.
func want(tb testing.TB, lines ...string) string {
	tb.Helper()
	for i, line := range lines {
		if name, schema, ok := strings.Cut(line, " {"); ok {
			lines[i] = name + " " + compact(tb, decode(tb, "{"+schema))
		}
	}
	return strings.Join(lines, "\n")
}

// tell writes the parts of a request and the types that they refer to, a line for each. A
// mark is behind what no request goes without.
func tell(tb testing.TB, p *argschema.Parts, types *argschema.Types) string {
	tb.Helper()
	mark := map[bool]string{true: "!"}
	var lines []string
	for _, s := range p.Path {
		lines = append(lines, "path "+compact(tb, s))
	}
	for _, q := range p.Query {
		lines = append(lines, "query "+q.Name+mark[q.Needed]+" "+compact(tb, q.Schema))
	}
	if p.Body != nil {
		lines = append(lines, "body"+mark[p.Needed]+" "+compact(tb, p.Body))
	}
	if p.Content {
		lines = append(lines, "content"+mark[p.Needed])
	}
	if p.Choices != "" {
		lines = append(lines, p.Choices)
	}
	schemas := types.Schemas()
	for _, name := range slices.Sorted(maps.Keys(schemas)) {
		lines = append(lines, "type "+name+" "+compact(tb, schemas[name]))
	}
	return strings.Join(lines, "\n")
}

// TestParts: a request has a schema for each wildcard of its path, a parameter for each
// value that its query holds, the schema of its body, and each type once.
func TestParts(t *testing.T) {
	const kindType = `type t.Kind ` + kind
	for _, tt := range []struct {
		name string
		// rule is the annotation of a method that takes in, and types what the source
		// declares.
		rule, in, types string
		// method and path are those of the requests.
		method, path string
		want         []string
	}{
		{
			"scalars in a query", `get: "/v1"`, "In", scalars, "GET", "/v1", []string{
				`query data {"type":"string","contentEncoding":"base64"}`, "query f32 " + int32s, "query f64 " + int64s, "query i32 " + int32s, "query i64 " + int64s,
				`query kind {"$ref":"#/types/t.Kind"}`, "query ok " + boolean, `query ratio {"type":"number"}`, "query s32 " + int32s, "query s64 " + int64s, "query text " + str,
				"query u32 " + uint32s, "query u64 " + uint64s, `query weight {"type":"number"}`, "query x32 " + uint32s, "query x64 " + uint64s, kindType,
			},
		},
		{
			"scalars in a body", `post: "/v1" body: "*"`, "In", scalars, "POST", "/v1",
			[]string{`body {"$ref":"#/types/t.In"}`, "type t.In " + object("", strings.Replace(scalarProperties, kind, `{"$ref":"#/types/t.Kind"}`, 1)), kindType},
		},
		{
			"wildcards", `get: "/v1/{kind}/{name=shelves/*}/*/{id}/{size}"`, "In", `
			enum Kind { ANY = 0; NEW = 5; OLD = 6; } message In { Kind kind = 1; string name = 2; int64 id = 3; int32 size = 4; }`, "GET", "/v1/*/shelves/*/*/*/12",
			[]string{`path {"$ref":"#/types/t.Kind"}`, "path " + str, "path " + str, "path " + int64s, kindType},
		},
		{
			"messages in a query", `get: "/v1/{filter.id}"`, "In", `
			message In { Filter filter = 1; google.protobuf.Timestamp since = 2; repeated string tags = 3; repeated Filter more = 4; map<string, string> labels = 5; int32 size = 6; }
			message Filter { string id = 1; Range range = 2; google.protobuf.StringValue text = 3; } message Range { int32 low = 1; int32 high = 2; }`, "GET", "/v1/*",
			[]string{
				"path " + str, "query filter.range.high " + int32s, "query filter.range.low " + int32s, "query filter.text " + str,
				"query since " + timestamp, "query size " + int32s, `query tags {"type":"array","items":` + str + `}`,
			},
		},
		{
			// A message of its own type would lead to parameters without an end.
			"types inside themselves in a query", `get: "/v1"`, "In", `
			message In { Node node = 1; In again = 2; Pair a = 3; } message Node { string name = 1; Node next = 2; Pair pair = 3; } message Pair { Node node = 1; bool ok = 2; }`,
			"GET", "/v1",
			[]string{"query a.node.name " + str, "query a.ok " + boolean, "query node.name " + str, "query node.pair.ok " + boolean},
		},
		{
			"types with a JSON form of their own in a query", `get: "/v1"`, "In", known, "GET", "/v1", []string{
				"query any.typeUrl " + str, `query any.value {"type":"string","contentEncoding":"base64"}`, "query at " + timestamp, "query mask " + mask, "query name " + str,
				`query none {"$ref":"#/types/google.protobuf.NullValue"}`, "query size " + int64s, "query value.boolValue " + boolean, `query value.nullValue {"$ref":"#/types/google.protobuf.NullValue"}`,
				`query value.numberValue {"type":"number"}`, "query value.stringValue " + str, "query wait " + duration,
				"At most one of value.nullValue, value.numberValue, value.stringValue, value.boolValue may be set.",
				`type google.protobuf.NullValue {"type":"string","enum":["NULL_VALUE"]}`,
			},
		},
		{
			"types with a JSON form of their own in a body", `post: "/v1" body: "*"`, "In", known, "POST", "/v1", []string{
				`body {"$ref":"#/types/t.In"}`, `type google.protobuf.Empty {"type":"object","additionalProperties":false}`, "type t.In " + object("", `
				"at":`+timestamp+`,"wait":`+duration+`,"mask":`+mask+`,"extra":{"type":"object"},"list":{"type":"array"},"value":{},"any":`+anyValue+`,
				"name":`+str+`,"size":`+int64s+`,"none":{"type":"null"},"empty":{"$ref":"#/types/google.protobuf.Empty"},
				"times":{"type":"array","items":`+timestamp+`},"values":{"type":"array","items":{}}`),
			},
		},
		{
			"the body is one field", `patch: "/v1/books/{id}" body: "book"`, "In", `
			message In { string id = 1; Book book = 2; google.protobuf.FieldMask update_mask = 3; Book other = 4; }
			message Book { string title = 1; repeated Book sequels = 2; }`, "PATCH", "/v1/books/*",
			[]string{
				"path " + str, "query other.title " + str, "query updateMask " + mask, `body {"$ref":"#/types/t.Book"}`,
				"type t.Book " + object("", `"title":`+str+`,"sequels":{"type":"array","items":{"$ref":"#/types/t.Book"}}`),
			},
		},
		{
			"the body is a list", `post: "/v1" body: "books"`, "In", `message In { repeated Book books = 1; } message Book { string title = 1; }`, "POST", "/v1",
			[]string{`body {"type":"array","items":{"$ref":"#/types/t.Book"}}`, "type t.Book " + object("", `"title":`+str)},
		},
		{
			"the body is a text", `post: "/v1" body: "note"`, "In", `message In { string note = 1; }`, "POST", "/v1", []string{"body " + str},
		},
		{
			// The message without what the path sets is no type of its own.
			"the path sets parts of the body", `post: "/v1/{a.b.id}/{a.name}" body: "*"`, "In", `
			message In { A a = 1; A c = 2; } message A { B b = 1; string name = 2; int32 n = 3; } message B { string id = 1; }`, "POST", "/v1/*/*",
			[]string{
				"path " + str, "path " + str, "body " + object("", `"a":`+object("", `"n":`+int32s)+`,"c":{"$ref":"#/types/t.A"}`),
				"type t.A " + object("", `"b":{"$ref":"#/types/t.B"},"name":`+str+`,"n":`+int32s), "type t.B " + object("", `"id":`+str),
			},
		},
		{
			"the path sets a part of the field that is the body", `patch: "/v1/{book.name=shelves/*}" body: "book"`, "In", `
			message In { Book book = 1; string note = 2; } message Book { string name = 1; string title = 2; }`, "PATCH", "/v1/shelves/*",
			[]string{"path " + str, "query note " + str, "body " + object("", `"title":`+str)},
		},
		{
			"the path sets all of the body", `post: "/v1/{id}:run" body: "*"`, "In", `message In { string id = 1; }`, "POST", "/v1/*", []string{"path " + str},
		},
		{
			"the path sets all of the field that is the body", `post: "/v1/{book.id}" body: "book"`, "In", `message In { Book book = 1; } message Book { string id = 1; }`,
			"POST", "/v1/*",
			[]string{"path " + str},
		},
		{
			// JSON has the time as one text, so its other field has no place in a body.
			"the path sets a part of a time that is the body", `put: "/v1/{at.seconds}" body: "at"`, "In", `message In { google.protobuf.Timestamp at = 1; bool ok = 2; }`,
			"PUT", "/v1/*",
			[]string{"path " + int64s, "query ok " + boolean},
		},
		{
			"the path sets a part of a time beside the query", `get: "/v1/{at.seconds}"`, "In", `message In { google.protobuf.Timestamp at = 1; }`,
			"GET", "/v1/*",
			[]string{"path " + int64s, "query at.nanos " + int32s},
		},
		{"nothing to put in a body", `post: "/v1" body: "*"`, "google.protobuf.Empty", "", "POST", "/v1", nil},
		{
			"extensions alone", `post: "/v1" body: "*"`, "In", `proto2
			message In { extensions 100 to 200; } extend In { optional string more = 100; }`, "POST", "/v1", nil,
		},
		{"a rule without a body", `post: "/v1"`, "In", `message In { string id = 1; }`, "POST", "/v1", []string{"query id " + str}},
		{
			"a rule for every method, with a body", `custom { kind: "*" path: "/v1/{id}" } body: "note"`, "In", `message In { string id = 1; string note = 2; bool ok = 3; }`,
			"PUT", "/v1/*",
			[]string{"path " + str, "query ok " + boolean, "body " + str},
		},
		{
			"a rule for every method, without its body", `custom { kind: "*" path: "/v1/{id}" } body: "note"`, "In", `message In { string id = 1; string note = 2; bool ok = 3; }`,
			"DELETE", "/v1/*",
			[]string{"path " + str, "query ok " + boolean},
		},
		{
			"a rule for every method, without a body of all fields", `custom { kind: "*" path: "/v1/{id}" } body: "*"`, "In", `message In { string id = 1; string note = 2; }`,
			"GET", "/v1/*",
			[]string{"path " + str},
		},
		{"raw content", `post: "/v1" body: "*"`, "google.api.HttpBody", "", "POST", "/v1", []string{"content"}},
		{
			"raw content in a field", `post: "/v1/{id}" body: "raw"`, "In", `message In { string id = 1; google.api.HttpBody raw = 2; bool ok = 3; }`,
			"POST", "/v1/*",
			[]string{"path " + str, "query ok " + boolean, "content"},
		},
		{
			"raw content beside the query", `get: "/v1"`, "google.api.HttpBody", "", "GET", "/v1",
			[]string{"query contentType " + str, `query data {"type":"string","contentEncoding":"base64"}`},
		},
		{"a list as the message", `post: "/v1" body: "*"`, "google.protobuf.ListValue", "", "POST", "/v1", []string{`body {"type":"array"}`}},
		{"a time as the message", `post: "/v1" body: "*"`, "google.protobuf.Timestamp", "", "POST", "/v1", []string{"body " + timestamp}},
		{"any value as the message", `post: "/v1" body: "*"`, "google.protobuf.Value", "", "POST", "/v1", []string{"body {}"}},
		{
			"required fields in a query", `get: "/v1/{book.id}"`, "In", `proto2
			message In { required string name = 1; required Book book = 2; required Book next = 3; optional Book other = 4; }
			message Book { required string id = 1; required int32 size = 2; optional string note = 3; }`, "GET", "/v1/*",
			[]string{
				"path " + str, "query book.note " + str, "query book.size! " + int32s, "query name! " + str, "query next.id! " + str, "query next.note " + str, "query next.size! " + int32s,
				"query other.id " + str, "query other.note " + str, "query other.size " + int32s,
			},
		},
		{
			"required fields in a body", `post: "/v1" body: "*"`, "In", `proto2
			message In { required string name = 1; }`, "POST", "/v1", []string{`body! {"$ref":"#/types/t.In"}`, "type t.In " + object(`"required":["name"],`, `"name":`+str)},
		},
		{
			"a required field that is the body", `post: "/v1" body: "book"`, "In", `proto2
			message In { required Book book = 1; } message Book { optional string id = 1; }`, "POST", "/v1",
			[]string{`body! {"$ref":"#/types/t.Book"}`, "type t.Book " + object("", `"id":`+str)},
		},
		{
			// The path sets the message in the body, whose other field is required.
			"required fields in the rest of a body", `post: "/v1/{book.id}" body: "book"`, "In", `proto2
			message In { optional Book book = 1; } message Book { required string id = 1; required string title = 2; }`, "POST", "/v1/*",
			[]string{"path " + str, "body! " + object(`"required":["title"],`, `"title":`+str)},
		},
		{
			"oneofs", `post: "/v1" body: "note"`, "In", `
			message In { oneof of { string note = 1; string line = 2; Place place = 3; } oneof alone { bool ok = 4; } Place home = 5; }
			message Place { oneof by { string city = 1; string zip = 2; } }`, "POST", "/v1",
			[]string{
				"query home.city " + str, "query home.zip " + str, "query line " + str, "query ok " + boolean, "query place.city " + str, "query place.zip " + str, "body " + str,
				"At most one of the body, line, place may be set. At most one of place.city, place.zip may be set. At most one of home.city, home.zip may be set.",
			},
		},
		{
			"the path sets one of a oneof", `get: "/v1/{card}"`, "In", `message In { oneof pay { string card = 1; bool cash = 2; } string note = 3; }`,
			"GET", "/v1/*",
			[]string{"path " + str, "query note " + str},
		},
		{
			"names", `get: "/v1"`, "In", `proto2
			message In {
				extensions 100 to 200;
				optional string plain_name = 1; optional string own = 2 [json_name = "with.point"]; optional string lost = 3 [json_name = "x.y"]; optional string other = 4 [json_name = "lost"];
				optional In2 deep_er = 5; optional bool bracket = 6 [json_name = "[c"];
			}
			message In2 { optional string own_name = 1; } extend In { optional string more = 100; }`,
			"GET", "/v1",
			[]string{"query bracket " + boolean, "query deepEr.ownName " + str, "query lost " + str, "query own " + str, "query plainName " + str},
		},
	} {
		t.Run(tt.name, func(t *testing.T) {
			types := argschema.NewTypes("#/types/")
			parts, err := types.Parts(ruleOf(t, tt.rule, tt.in, tt.types), tt.method, pathOf(tt.path))
			if err != nil {
				t.Fatal(err)
			}
			if got, want := tell(t, parts, types), want(t, tt.want...); got != want {
				t.Errorf("Parts() tells\n%s\nwant\n%s", got, want)
			}
		})
	}
}

// TestPartsShareTypes: the operations of one set have each type once, and one that cannot
// be told adds none.
func TestPartsShareTypes(t *testing.T) {
	const types = `message In { Book book = 1; string id = 2; } message Book { string title = 1; }`
	shared := argschema.NewTypes("#/types/")
	for _, rule := range []string{`post: "/v1" body: "book"`, `put: "/v1" body: "*"`} {
		if _, err := shared.Parts(ruleOf(t, rule, "In", types), "PUT", pathOf("/v1")); err != nil {
			t.Fatal(err)
		}
	}
	names := slices.Sorted(maps.Keys(shared.Schemas()))
	if !slices.Equal(names, []string{"t.Book", "t.In"}) {
		t.Errorf("the types are %q", names)
	}
	var large strings.Builder
	large.WriteString("message Leaf { string id = 1; } message Large { string id = 1; Leaf leaf = 2; ")
	for i := range 20_000 {
		fmt.Fprintf(&large, "bool f%d = %d; ", i, i+3)
	}
	large.WriteString("}")
	_, err := shared.Parts(ruleOf(t, `post: "/v1/{id}" body: "*"`, "Large", large.String()), "POST", pathOf("/v1/*"))
	if e := (*argschema.Error)(nil); !errors.As(err, &e) || e.Msg != "the parameters and the body of its requests have more than 262144 bytes" || len(shared.Schemas()) != 2 {
		t.Errorf("Parts() of a large message = %v, and the types are %d", err, len(shared.Schemas()))
	}
}

// TestPartsEnd: the parameters of a query have an end, whatever messages stand inside one
// another: at 64 names, which is what a Node follows, and at the limit of a schema.
func TestPartsEnd(t *testing.T) {
	var deep strings.Builder
	for i := range 80 {
		fmt.Fprintf(&deep, "message M%d { M%d m = 1; string id = 2; }\n", i, i+1)
	}
	deep.WriteString("message M80 { string id = 1; }")
	parts, err := argschema.NewTypes("#/").Parts(ruleOf(t, `get: "/v1"`, "M0", deep.String()), "GET", pathOf("/v1"))
	if err != nil {
		t.Fatal(err)
	}
	longest := parts.Query[len(parts.Query)-1].Name
	if len(parts.Query) != 64 || longest != strings.Repeat("m.", 63)+"id" {
		t.Errorf("a query has %d parameters, the longest %s", len(parts.Query), longest)
	}
	// Two fields of each type lead to the next one, so the parameters double with each.
	var wide strings.Builder
	for i := range 40 {
		fmt.Fprintf(&wide, "message W%d { W%d a = 1; W%d b = 2; }\n", i, i+1, i+1)
	}
	wide.WriteString("message W40 { map<string, string> nothing = 1; }")
	rule := ruleOf(t, `get: "/v1"`, "W0", wide.String())
	took := allocs.Least(3, func() { _, err = argschema.NewTypes("#/").Parts(rule, "GET", pathOf("/v1")) })
	if e := (*argschema.Error)(nil); !errors.As(err, &e) || took > 64<<20 {
		t.Errorf("Parts() takes %d bytes for the error %v", took, err)
	}
	if _, err := argschema.NewTypes("#/").Parts(ruleOf(t, `get: "/v1/{`+strings.Repeat("m.", 16)+`id}"`, "M0", deep.String()), "GET", pathOf("/v1/*")); err == nil ||
		err.Error() != "its path binds a field more than 16 messages deep" {
		t.Errorf("Parts() of a path that binds a field very deep = %v", err)
	}
}
