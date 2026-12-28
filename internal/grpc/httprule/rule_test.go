// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package httprule_test

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
	"testing"

	"google.golang.org/protobuf/encoding/protowire"
	"google.golang.org/protobuf/types/descriptorpb"

	"github.com/ravindu-rev/ruralz/internal/errcode"
	"github.com/ravindu-rev/ruralz/internal/grpc/descriptor"
	"github.com/ravindu-rev/ruralz/internal/grpc/descriptor/descriptortest"
	"github.com/ravindu-rev/ruralz/internal/grpc/httprule"
)

// library is the schema of the rules under test.
const library = `
	syntax = "proto3";
	package p;
	import "google/api/annotations.proto";
	import "google/api/httpbody.proto";
	import "google/protobuf/struct.proto";
	import "google/protobuf/timestamp.proto";
	import "google/protobuf/wrappers.proto";
	message Book { string name = 1; string text = 2; Book sequel = 3; Shelf shelf = 4; oneof by { string author = 5; string editor = 6; } }
	message Shelf { string id = 1; Book first = 2; }
	enum Kind { ANY = 0; NOVEL = 1; }
	message Request {
		string name = 1;
		string id = 2;
		int64 revision = 3;
		bool draft = 4;
		bytes token = 5;
		double weight = 6;
		Kind kind = 7;
		optional string note = 8;
		Book book = 9;
		repeated string tags = 10;
		repeated Book books = 11;
		map<string, string> labels = 12;
		google.protobuf.Timestamp at = 13;
		google.protobuf.StringValue wrapped = 14;
		google.protobuf.Struct extra = 15;
		google.api.HttpBody raw = 16;
		oneof target { string left = 17; string right = 18; Book whole = 19; }
	}
	message Response { string text = 1; Book book = 2; repeated Book books = 3; }`

// method compiles a set with one method p.S.Do whose annotation is rule, and
// returns the method.
func method(tb testing.TB, rule string) *descriptor.Method {
	tb.Helper()
	set := descriptortest.Parse(tb, descriptortest.Text(library+`
		service S { rpc Do (Request) returns (Response) { option (google.api.http) = {`+rule+`}; } }`))
	return set.Method("p.S", "Do")
}

// describe writes a binding as one line.
func describe(b *httprule.Binding) string {
	var s strings.Builder
	fmt.Fprintf(&s, "%d %s %s", b.Index(), b.HTTPMethod(), b.Template())
	for i := range b.Template().Variables() {
		s.WriteString(" ")
		for n, f := range b.Fields(i) {
			if n > 0 {
				s.WriteByte('.')
			}
			s.WriteString(f.Name())
		}
	}
	switch b.Body() {
	case httprule.BodyNone:
	case httprule.BodyAll:
		s.WriteString(" body *")
	case httprule.BodyField:
		s.WriteString(" body " + b.BodyField().Name())
	}
	if f := b.ResponseField(); f != nil {
		s.WriteString(" response " + f.Name())
	}
	return s.String()
}

func TestCompile(t *testing.T) {
	for _, tt := range []struct {
		name, rule string
		want       []string
	}{
		{"GET", `get: "/v1/{name=books/*}"`, []string{"0 GET /v1/{name=books/*} name"}},
		{"PUT", `put: "/v1/{name}" body: "*"`, []string{"0 PUT /v1/{name} name body *"}},
		{"POST", `post: "/v1/books" body: "book"`, []string{"0 POST /v1/books body book"}},
		{"POST without a body", `post: "/v1/books"`, []string{"0 POST /v1/books"}},
		{"DELETE", `delete: "/v1/{name}"`, []string{"0 DELETE /v1/{name} name"}},
		{"PATCH", `patch: "/v1/{book.name}" body: "book"`, []string{"0 PATCH /v1/{book.name} book.name body book"}},
		{"a custom method", `custom { kind: "REPORT" path: "/v1/{name}" } body: "*"`, []string{"0 REPORT /v1/{name} name body *"}},
		{"HEAD as a custom method", `custom { kind: "HEAD" path: "/v1/{name}" }`, []string{"0 HEAD /v1/{name} name"}},
		{"every method", `custom { kind: "*" path: "/v1/{name}" } body: "*"`, []string{"0 * /v1/{name} name body *"}},
		{"the root path", `get: "/"`, []string{"0 GET /"}},
		{"a repeated body", `post: "/v1/books" body: "books"`, []string{"0 POST /v1/books body books"}},
		{"a scalar body", `post: "/v1/books" body: "name"`, []string{"0 POST /v1/books body name"}},
		{"a map body", `post: "/v1/books" body: "labels"`, []string{"0 POST /v1/books body labels"}},
		{"a body of raw bytes", `post: "/v1/books" body: "raw"`, []string{"0 POST /v1/books body raw"}},
		{"a response body", `get: "/v1/books" response_body: "book"`, []string{"0 GET /v1/books response book"}},
		{"a repeated response body", `get: "/v1/books" response_body: "books"`, []string{"0 GET /v1/books response books"}},
		{"every scalar in the path", `get: "/{id}/{revision}/{draft}/{token}/{weight}/{kind}/{note}"`, []string{
			"0 GET /{id}/{revision}/{draft}/{token}/{weight}/{kind}/{note} id revision draft token weight kind note",
		}},
		{"two fields of one message", `get: "/{book.name}/{book.text}"`, []string{"0 GET /{book.name}/{book.text} book.name book.text"}},
		{"a field of a message in a message", `get: "/{book.shelf.id}"`, []string{"0 GET /{book.shelf.id} book.shelf.id"}},
		{"a field of a oneof", `get: "/{left}/{book.author}"`, []string{"0 GET /{left}/{book.author} left book.author"}},
		{"fields of the oneofs of two messages", `get: "/{book.author}/{whole.editor}"`, []string{"0 GET /{book.author}/{whole.editor} book.author whole.editor"}},
		{"a field of the chosen message of a oneof and that message", `post: "/{whole.name}" body: "whole"`, []string{"0 POST /{whole.name} whole.name body whole"}},
		{"additional bindings", `
			get: "/v1/{name=books/*}"
			additional_bindings { get: "/v1/shelves/{id}/{name=books/*}" }
			additional_bindings { post: "/v1/books:get" body: "*" response_body: "text" }`, []string{
			"0 GET /v1/{name=books/*} name",
			"1 GET /v1/shelves/{id}/{name=books/*} id name",
			"2 POST /v1/books:get body * response text",
		}},
	} {
		t.Run(tt.name, func(t *testing.T) {
			m := method(t, tt.rule)
			bindings, err := httprule.Compile(m)
			if err != nil {
				t.Fatal(err)
			}
			if len(bindings) != len(tt.want) {
				t.Fatalf("Compile returns %d bindings, want %d", len(bindings), len(tt.want))
			}
			for i, b := range bindings {
				if got := describe(b); got != tt.want[i] || b.Method() != m {
					t.Errorf("binding %d is %q of %v, want %q", i, got, b.Method(), tt.want[i])
				}
			}
		})
	}
	t.Run("no annotation", func(t *testing.T) {
		set := descriptortest.Parse(t, descriptortest.Text(library+` service S { rpc Do (Request) returns (Response); }`))
		if bindings, err := httprule.Compile(set.Method("p.S", "Do")); bindings != nil || err != nil {
			t.Errorf("Compile = %v, %v, want nothing", bindings, err)
		}
	})
}

func TestCompileRefuses(t *testing.T) {
	const at = `the google.api.http rule of method "p.S.Do" `
	const second = `entry 2 of the additional_bindings of method "p.S.Do" `
	deep := "book" + strings.Repeat(".sequel", 64) + ".name"
	for _, tt := range []struct{ name, rule, want, hint string }{
		{"no pattern", `body: "*"`, at + "has no pattern", ""},
		{"a custom pattern without kind", `custom { path: "/v1" }`, at + "has a custom pattern without a kind", `"*" for all`},
		{"a custom kind that is no token", `custom { kind: "GET /" path: "/v1" }`, at + `has the custom kind "GET /", which is no HTTP method`, ""},
		{"CONNECT", `custom { kind: "CONNECT" path: "/v1" }`, at + "has the custom kind CONNECT, whose requests have no path", ""},
		{"no path", `get: ""`, at + `has the path template "", which does not begin with /`, ""},
		{"a bad template", `get: "/v1/{name"`, at + `has the path template "/v1/{name", which has a variable without its closing brace`, ""},
		{"an unknown field", `get: "/v1/{nme}"`, at + `binds the field "nme" in the path, and message "p.Request" has no field "nme"`, ""},
		{"a field by its JSON name", `get: "/v1/{book.Name}"`, at + `binds the field "book.Name" in the path, and message "p.Book" has no field "Name"`, ""},
		{"a repeated field", `get: "/v1/{tags}"`, at + `binds the field "tags" in the path, and "tags" is repeated`, ""},
		{"a field of a repeated message", `get: "/v1/{books.name}"`, at + `binds the field "books.name" in the path, and "books" is repeated`, ""},
		{"a map", `get: "/v1/{labels}"`, at + `binds the field "labels" in the path, and "labels" is a map`, ""},
		{"a value of a map", `get: "/v1/{labels.value}"`, at + `binds the field "labels.value" in the path, and "labels" is a map`, ""},
		{"a message", `get: "/v1/{book}"`, at + `binds the field "book" in the path, which is a message, "p.Book", and no single value`, "bind a field of the message"},
		{"a timestamp", `get: "/v1/{at}"`, at + `binds the field "at" in the path, which is a message, "google.protobuf.Timestamp"`, "bind a field of the message"},
		{"a wrapper", `get: "/v1/{wrapped}"`, at + `binds the field "wrapped" in the path, which is a message, "google.protobuf.StringValue"`, ""},
		{"a field of a scalar", `get: "/v1/{name.x}"`, at + `binds the field "name.x" in the path, and "name" is no message`, ""},
		{"a cycle", `get: "/v1/{book.sequel.name}"`, at + `binds the field "book.sequel.name" in the path, which enters message "p.Book" a second time`, ""},
		{"a cycle through another message", `get: "/v1/{book.shelf.first.name}"`, at + `binds the field "book.shelf.first.name" in the path, which enters message "p.Book" a second time`, ""},
		{"a path over the depth", `get: "/v1/{` + deep + `}"`, "in the path, more than 64 messages deep", ""},
		{"a field twice", `get: "/v1/{name}/{name}"`, at + `binds the field "name" twice in the path`, ""},
		{"a nested field twice", `get: "/v1/{book.name}/{id}/{book.name=x/*}"`, at + `binds the field "book.name" twice in the path`, ""},
		{"two fields of a oneof", `get: "/v1/{left}/{right}"`, at + `binds the fields "left" and "right" in the path, of one oneof`, ""},
		{"two fields of a oneof of a message", `get: "/v1/{book.author}/{book.editor}"`, at + `binds the fields "book.author" and "book.editor" in the path, of one oneof`, ""},
		{"a field of a oneof and one of its message", `get: "/v1/{left}/{whole.name}"`, at + `binds the fields "left" and "whole" in the path, of one oneof`, ""},
		{"a body on GET", `get: "/v1" body: "*"`, at + "has a body on GET, whose requests carry none", "query parameters"},
		{"a body on DELETE", `delete: "/v1/{name}" body: "book"`, at + "has a body on DELETE", "use another HTTP method"},
		{"a body on HEAD", `custom { kind: "HEAD" path: "/v1" } body: "*"`, at + "has a body on HEAD", ""},
		{"a body on TRACE", `custom { kind: "TRACE" path: "/v1" } body: "*"`, at + "has a body on TRACE", ""},
		{"an unknown body", `post: "/v1" body: "bok"`, at + `has the body "bok", which is no field of message "p.Request"`, ""},
		{"a nested body", `post: "/v1" body: "book.text"`, at + `has the body "book.text", which is no top-level field of message "p.Request"`, "the request message itself"},
		{"a body that the path binds", `post: "/v1/{name}" body: "name"`, at + `binds the field "name" both in the path and as the body`, ""},
		{"a body of a oneof that the path binds", `post: "/v1/{left}" body: "whole"`, at + `binds the field "left" in the path and "whole" as the body, of one oneof`, ""},
		{"a body of raw bytes that the path has a part of", `post: "/v1/{name}/{raw.content_type}" body: "raw"`, at + `binds the field "raw.content_type" in the path, and its body is a google.api.HttpBody, which has no parts`, ""},
		{"an unknown response body", `get: "/v1" response_body: "txt"`, at + `has the response_body "txt", which is no field of message "p.Response"`, ""},
		{"a nested response body", `get: "/v1" response_body: "book.text"`, at + `has the response_body "book.text", which is no field of message`, ""},
		{"the whole response by an asterisk", `get: "/v1" response_body: "*"`, at + `has the response_body "*", which is no field of message`, ""},
		{"an additional binding", `get: "/v1" additional_bindings { get: "/v2" } additional_bindings { get: "/v3" body: "*" }`, second + "has a body on GET", ""},
		{"an additional binding without pattern", `get: "/v1" additional_bindings { get: "/v2" } additional_bindings { body: "*" }`, second + "has no pattern", ""},
		{"additional bindings of an additional binding", `get: "/v1" additional_bindings { get: "/v2" } additional_bindings { get: "/v3" additional_bindings { get: "/v4" } }`, second + "has additional_bindings itself, which only the outermost rule may have", ""},
	} {
		t.Run(tt.name, func(t *testing.T) {
			bindings, err := httprule.Compile(method(t, tt.rule))
			var e *httprule.Error
			if !errors.As(err, &e) || bindings != nil {
				t.Fatalf("Compile = %v, %v, want an *Error", bindings, err)
			}
			if code, _ := errcode.CodeOf(err); code != descriptor.CodeUnusable {
				t.Errorf("the code is %q, want %q", code, descriptor.CodeUnusable)
			}
			if !strings.Contains(e.Msg, tt.want) || e.Method != "p.S.Do" || !strings.Contains(e.Msg, "p.S.Do") {
				t.Errorf("Compile says %q of method %q, want %q", e.Msg, e.Method, tt.want)
			}
			if !strings.Contains(e.Hint, tt.hint) {
				t.Errorf("the hint is %q, want %q", e.Hint, tt.hint)
			}
		})
	}
}

// TestRawRequestMessage compiles rules of a method whose request is a
// google.api.HttpBody.
func TestRawRequestMessage(t *testing.T) {
	compile := func(rule string) ([]*httprule.Binding, error) {
		set := descriptortest.Parse(t, descriptortest.Text(library+`
			service S { rpc Do (google.api.HttpBody) returns (Response) { option (google.api.http) = {`+rule+`}; } }`))
		return httprule.Compile(set.Method("p.S", "Do"))
	}
	bindings, err := compile(`post: "/v1/raw" body: "*" additional_bindings { post: "/v1/{content_type}" } additional_bindings { put: "/v1/{content_type}" body: "data" }`)
	if err != nil {
		t.Fatal(err)
	}
	for i, want := range []string{"0 POST /v1/raw body *", "1 POST /v1/{content_type} content_type", "2 PUT /v1/{content_type} content_type body data"} {
		if got := describe(bindings[i]); got != want {
			t.Errorf("binding %d is %q, want %q", i, got, want)
		}
	}
	const want = `the google.api.http rule of method "p.S.Do" binds the field "content_type" in the path, and its body is a google.api.HttpBody, which has no parts`
	var e *httprule.Error
	if _, err := compile(`post: "/v1/{content_type}" body: "*"`); !errors.As(err, &e) || e.Msg != want {
		t.Errorf("Compile = %v, want %q", err, want)
	}
}

func TestCompileAll(t *testing.T) {
	parse := func(methods string) *descriptor.Set {
		return descriptortest.Parse(t, descriptortest.Text(library+` service S { `+methods+` } service T { rpc Last (Request) returns (Response) {
			option (google.api.http) = { get: "/last" }; } }`))
	}
	const plain = `rpc Plain (Request) returns (Response); `
	annotated := func(name, rule string) string {
		return `rpc ` + name + ` (Request) returns (Response) { option (google.api.http) = {` + rule + `}; } `
	}
	bindings, err := httprule.CompileAll(t.Context(), parse(annotated("A", `get: "/a" additional_bindings { get: "/b" }`)+plain+annotated("C", `get: "/c"`)))
	if err != nil {
		t.Fatal(err)
	}
	var got []string
	for _, b := range bindings {
		got = append(got, b.Method().FullName()+" "+b.Template().String())
	}
	if want := []string{"p.S.A /a", "p.S.A /b", "p.S.C /c", "p.T.Last /last"}; !slices.Equal(got, want) {
		t.Errorf("CompileAll returns %q, want %q", got, want)
	}

	var e *httprule.Error
	if bindings, err := httprule.CompileAll(t.Context(), parse(annotated("A", `get: "/a"`)+annotated("B", `get: "b"`)+annotated("C", `get: "c"`))); !errors.As(err, &e) || e.Method != "p.S.B" || bindings != nil {
		t.Errorf("CompileAll = %d bindings, %v, want the error of p.S.B", len(bindings), err)
	}

	ended, end := context.WithCancel(t.Context())
	end()
	if bindings, err := httprule.CompileAll(ended, parse(annotated("A", `get: "/a"`))); !errors.Is(err, context.Canceled) || bindings != nil {
		t.Errorf("CompileAll = %d bindings, %v after the end of its context", len(bindings), err)
	}

	// 511 templates of 512 segments each, and one that ends with a field beside
	// the one of Last, have 262,144 parts.
	var most strings.Builder
	for i := range 511 {
		most.WriteString(annotated(fmt.Sprintf("M%d", i), `get: "`+strings.Repeat("/a", 512)+`"`))
	}
	if _, err := httprule.CompileAll(t.Context(), parse(most.String()+annotated("X", `get: "`+strings.Repeat("/a", 509)+`/{id}"`))); err != nil {
		t.Errorf("CompileAll of the most path segments and fields: %v", err)
	}
	_, err = httprule.CompileAll(t.Context(), parse(most.String()+annotated("X", `get: "`+strings.Repeat("/a", 512)+`"`)))
	const want = "the google.api.http rules of the descriptor set have more than 262144 path segments and field names"
	if code, _ := errcode.CodeOf(err); !errors.As(err, &e) || e.Msg != want || code != descriptor.CodeUnusable {
		t.Errorf("CompileAll = %v, want %q under %s", err, want, descriptor.CodeUnusable)
	}
}

// TestCompileCostsInProportion compiles the rule that takes the most work
// for its bytes: a template full of variables, each as deep as may be.
func TestCompileCostsInProportion(t *testing.T) {
	var fields, path strings.Builder
	for i := range 64 {
		fmt.Fprintf(&fields, "message M%d { M%d a = 1; string s = 2; string t = 3; } ", i, i+1)
	}
	deep := strings.Repeat("a.", 63)
	for i := range 7 {
		fmt.Fprintf(&path, "/{%s%c}", deep[:2*(63-i)], 's')
	}
	set := descriptortest.Parse(t, descriptortest.Text(`syntax = "proto3"; package p; import "google/api/annotations.proto";
		`+fields.String()+` message M64 { string s = 2; }
		service S { rpc Do (M0) returns (M0) { option (google.api.http) = { get: "`+path.String()+`" }; } }`))
	m := set.Method("p.S", "Do")
	bindings, err := httprule.Compile(m)
	if err != nil {
		t.Fatal(err)
	}
	if n := len(bindings[0].Fields(0)); n != 64 {
		t.Fatalf("the first variable is %d fields deep, want 64", n)
	}
	// Each of the 7 variables has a list of fields, and the table of places
	// has an entry for each of the 64 + 6 places at the most.
	allocated := descriptortest.Allocated(func() {
		if _, err := httprule.Compile(m); err != nil {
			t.Error(err)
		}
	})
	if limit := int64(64 * path.Len()); allocated > limit {
		t.Errorf("Compile allocates %d bytes for a template of %d, want at most %d", allocated, path.Len(), limit)
	}
}

// TestHTTPRuleOfRawOptions compiles rules that no .proto source states: the
// second pattern of a oneof hides the first, as protobuf merges it.
func TestHTTPRuleOfRawOptions(t *testing.T) {
	files := descriptortest.Files(t, descriptortest.Text(library+` service S { rpc Do (Request) returns (Response); }`))
	field := func(b []byte, number protowire.Number, s string) []byte {
		return protowire.AppendString(protowire.AppendTag(b, number, protowire.BytesType), s)
	}
	rule := field(field(nil, 2, "/v1/{nope}"), 4, "/v1/{name}")
	options := protowire.AppendBytes(protowire.AppendTag(nil, 72295728, protowire.BytesType), rule)
	last := files.GetFile()[len(files.GetFile())-1].GetService()[0].GetMethod()[0]
	last.Options = &descriptorpb.MethodOptions{}
	last.GetOptions().ProtoReflect().SetUnknown(options)
	set, err := descriptor.Parse(t.Context(), descriptortest.Encode(t, files), descriptor.Limits{})
	if err != nil {
		t.Fatal(err)
	}
	bindings, err := httprule.Compile(set.Method("p.S", "Do"))
	if err != nil {
		t.Fatal(err)
	}
	if got, want := describe(bindings[0]), "0 POST /v1/{name} name"; got != want {
		t.Errorf("the binding is %q, want %q", got, want)
	}
}
