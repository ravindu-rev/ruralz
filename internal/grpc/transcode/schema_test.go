// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package transcode_test

import (
	"strings"
	"testing"

	"google.golang.org/protobuf/encoding/prototext"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/reflect/protodesc"
	"google.golang.org/protobuf/reflect/protoreflect"
	"google.golang.org/protobuf/types/dynamicpb"

	"github.com/ravindu-rev/ruralz/internal/errcode"
	"github.com/ravindu-rev/ruralz/internal/grpc/descriptor"
	"github.com/ravindu-rev/ruralz/internal/grpc/descriptor/descriptortest"
	"github.com/ravindu-rev/ruralz/internal/grpc/httprule"
	"github.com/ravindu-rev/ruralz/internal/grpc/transcode"
	"github.com/ravindu-rev/ruralz/internal/routematch"
)

// noLimit is a limit that no test reaches.
const noLimit = 64 << 20

// imports are the files that the services of the tests use.
const imports = `
	syntax = "proto3";
	package t;
	import "google/api/annotations.proto";
	import "google/api/httpbody.proto";
	import "google/protobuf/any.proto";
	import "google/protobuf/duration.proto";
	import "google/protobuf/empty.proto";
	import "google/protobuf/field_mask.proto";
	import "google/protobuf/struct.proto";
	import "google/protobuf/timestamp.proto";
	import "google/protobuf/wrappers.proto";`

// service is a descriptor set with its Transcoder and the table of its rules,
// beside the same types as the protobuf library knows them.
type service struct {
	set   *descriptor.Set
	t     *transcode.Transcoder
	table *httprule.Table
	types *dynamicpb.Types
}

// newService compiles text, the declarations of a file with imports.
func newService(tb testing.TB, text string) *service {
	tb.Helper()
	return serviceOf(tb, descriptortest.Text(imports+text))
}

// serviceOf compiles source.
func serviceOf(tb testing.TB, source descriptortest.Source) *service {
	tb.Helper()
	files := descriptortest.Files(tb, source)
	registry, err := protodesc.NewFiles(files)
	if err != nil {
		tb.Fatal(err)
	}
	set, err := descriptor.Parse(tb.Context(), descriptortest.Encode(tb, files), descriptor.Limits{})
	if err != nil {
		tb.Fatal(err)
	}
	t, err := transcode.New(tb.Context(), set)
	if err != nil {
		tb.Fatal(err)
	}
	table, err := httprule.NewTable(t.Bindings())
	if err != nil {
		tb.Fatal(err)
	}
	return &service{set: set, t: t, table: table, types: dynamicpb.NewTypes(registry)}
}

// oracle returns an empty message of the protobuf library.
func (s *service) oracle(tb testing.TB, typ string) *dynamicpb.Message {
	tb.Helper()
	m, err := s.types.FindMessageByName(protoreflect.FullName(typ))
	if err != nil {
		tb.Fatal(err)
	}
	return dynamicpb.NewMessage(m.Descriptor())
}

// wire encodes the message of a type that the text format of protobuf has as
// text.
func (s *service) wire(tb testing.TB, typ, text string) []byte {
	tb.Helper()
	m := s.oracle(tb, typ)
	if err := (prototext.UnmarshalOptions{Resolver: s.types}).Unmarshal([]byte(text), m); err != nil {
		tb.Fatalf("the message %s of type %s: %v", text, typ, err)
	}
	data, err := proto.MarshalOptions{Deterministic: true}.Marshal(m)
	if err != nil {
		tb.Fatal(err)
	}
	return data
}

// same reports whether data is the message of a type that wire makes of text.
func (s *service) same(tb testing.TB, typ string, data []byte, text string) bool {
	tb.Helper()
	got, want := s.oracle(tb, typ), s.oracle(tb, typ)
	if err := (proto.UnmarshalOptions{Resolver: s.types}).Unmarshal(data, got); err != nil {
		tb.Fatalf("the message %x of type %s: %v", data, typ, err)
	}
	if err := (proto.UnmarshalOptions{Resolver: s.types}).Unmarshal(s.wire(tb, typ, text), want); err != nil {
		tb.Fatal(err)
	}
	return proto.Equal(got, want)
}

// text writes a message of a type for a failure.
func (s *service) text(tb testing.TB, typ string, data []byte) string {
	tb.Helper()
	m := s.oracle(tb, typ)
	if err := (proto.UnmarshalOptions{Resolver: s.types}).Unmarshal(data, m); err != nil {
		return err.Error()
	}
	return prototext.MarshalOptions{Resolver: s.types}.Format(m)
}

// twoSource is a service with a proto2 message.
func twoSource() descriptortest.Source {
	return descriptortest.Text(`
		syntax = "proto2";
		package t.two;
		import "google/api/annotations.proto";
		service S { rpc Do(Old) returns (Old) { option (google.api.http) = { get: "/" }; } }
		message Old { required string id = 1; optional int32 size = 2 [default = 5]; }`)
}

// request makes a request from its request line, such as "GET /v1/a?b=c", and
// its body, which is JSON unless it has a content type of its own before a
// line break, or several field lines of one with "\r" between them.
func request(tb testing.TB, line, body string) *transcode.Request {
	tb.Helper()
	method, target, _ := strings.Cut(line, " ")
	path, query, _ := strings.Cut(target, "?")
	normalized, err := routematch.NormalizePath(path)
	if err != nil {
		tb.Fatal(err)
	}
	req := &transcode.Request{Method: method, Path: normalized, Query: query}
	if contentType, content, own := strings.Cut(body, "\n"); own {
		req.ContentType, req.Body = strings.Split(contentType, "\r"), []byte(content)
	} else if body != "" {
		req.ContentType, req.Body = []string{"application/json"}, []byte(body)
	}
	return req
}

// call finds the rule of a request and reads its message.
func (s *service) call(tb testing.TB, line, body string) (*httprule.Binding, []byte, error) {
	tb.Helper()
	req := request(tb, line, body)
	b, answer := s.table.Find(req.Method, req.Path)
	if answer != httprule.Found {
		tb.Fatalf("no rule has %s: %v", line, answer)
	}
	data, err := readRequest(tb, s.t, nil, b, req, noLimit)
	return b, data, err
}

// checkError holds err to its sentence and its code.
func checkError(tb testing.TB, err error, code, want string) {
	tb.Helper()
	if err == nil {
		tb.Errorf("no error, want %s: %s", code, want)
		return
	}
	if got, _ := errcode.CodeOf(err); got != code || strings.TrimPrefix(err.Error(), code+": ") != want {
		tb.Errorf("the error is\n%v, want\n%s: %s", err, code, want)
	}
}
