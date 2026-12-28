// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

// Package descriptortest builds the descriptor sets that the tests of the
// packages under internal/grpc read. It compiles the part of the .proto
// language those tests need, in Go, so that a test shows its schema as text
// and no test calls protoc.
package descriptortest

import (
	"slices"
	"testing"

	"google.golang.org/protobuf/encoding/protowire"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/reflect/protodesc"
	"google.golang.org/protobuf/reflect/protoreflect"
	"google.golang.org/protobuf/types/descriptorpb"
	"google.golang.org/protobuf/types/known/anypb"
	"google.golang.org/protobuf/types/known/durationpb"
	"google.golang.org/protobuf/types/known/emptypb"
	"google.golang.org/protobuf/types/known/fieldmaskpb"
	"google.golang.org/protobuf/types/known/structpb"
	"google.golang.org/protobuf/types/known/timestamppb"
	"google.golang.org/protobuf/types/known/wrapperspb"

	"github.com/ravindu-rev/ruralz/internal/grpc/descriptor"
	"github.com/ravindu-rev/ruralz/internal/testkit/allocs"
)

// Source is a .proto file.
type Source struct {
	// Name is the name other files import it by.
	Name string
	// Text is the source.
	Text string
}

// apiSources are the files of google/api that the tests import, cut to what
// transcoding reads
// (https://github.com/googleapis/googleapis/tree/master/google/api).
func apiSources() []Source {
	return []Source{
		{Name: "google/api/http.proto", Text: `
			syntax = "proto3";
			package google.api;
			message Http {
				repeated HttpRule rules = 1;
				bool fully_decode_reserved_expansion = 2;
			}
			message HttpRule {
				string selector = 1;
				oneof pattern {
					string get = 2;
					string put = 3;
					string post = 4;
					string delete = 5;
					string patch = 6;
					CustomHttpPattern custom = 8;
				}
				string body = 7;
				string response_body = 12;
				repeated HttpRule additional_bindings = 11;
			}
			message CustomHttpPattern {
				string kind = 1;
				string path = 2;
			}`},
		{Name: "google/api/annotations.proto", Text: `
			syntax = "proto3";
			package google.api;
			import "google/api/http.proto";
			import "google/protobuf/descriptor.proto";
			extend google.protobuf.MethodOptions {
				HttpRule http = 72295728;
			}`},
		{Name: "google/api/httpbody.proto", Text: `
			syntax = "proto3";
			package google.api;
			import "google/protobuf/any.proto";
			message HttpBody {
				string content_type = 1;
				bytes data = 2;
				repeated google.protobuf.Any extensions = 3;
			}`},
	}
}

// protobufFiles are the files of google/protobuf that a source can import.
func protobufFiles() []protoreflect.FileDescriptor {
	return []protoreflect.FileDescriptor{
		anypb.File_google_protobuf_any_proto,
		descriptorpb.File_google_protobuf_descriptor_proto,
		durationpb.File_google_protobuf_duration_proto,
		emptypb.File_google_protobuf_empty_proto,
		fieldmaskpb.File_google_protobuf_field_mask_proto,
		structpb.File_google_protobuf_struct_proto,
		timestamppb.File_google_protobuf_timestamp_proto,
		wrapperspb.File_google_protobuf_wrappers_proto,
	}
}

// Files compiles sources and returns their descriptors after those of the
// files they import, from google/protobuf, google/api or sources, as
// protoc --include_imports orders them.
func Files(tb testing.TB, sources ...Source) *descriptorpb.FileDescriptorSet {
	tb.Helper()
	known := map[string]*descriptorpb.FileDescriptorProto{}
	for _, f := range protobufFiles() {
		known[f.Path()] = protodesc.ToFileDescriptorProto(f)
	}
	for _, s := range slices.Concat(apiSources(), sources) {
		if _, ok := known[s.Name]; ok {
			tb.Fatalf("source %s is given twice", s.Name)
		}
		f, err := compile(s)
		if err != nil {
			tb.Fatal(err)
		}
		known[s.Name] = f
	}
	set := &descriptorpb.FileDescriptorSet{}
	added := map[string]bool{}
	var add func(name, from string)
	add = func(name, from string) {
		f, ok := known[name]
		if !ok {
			tb.Fatalf("%s imports %s, which is no known file", from, name)
		}
		if added[name] {
			return
		}
		added[name] = true
		for _, dep := range f.GetDependency() {
			add(dep, name)
		}
		set.File = append(set.File, f)
	}
	for _, s := range sources {
		add(s.Name, "the test")
	}
	if err := link(set); err != nil {
		tb.Fatal(err)
	}
	return set
}

// Encode returns the bytes of set.
func Encode(tb testing.TB, set *descriptorpb.FileDescriptorSet) []byte {
	tb.Helper()
	data, err := proto.MarshalOptions{Deterministic: true}.Marshal(set)
	if err != nil {
		tb.Fatal(err)
	}
	return data
}

// Compile compiles sources into the bytes of a set.
func Compile(tb testing.TB, sources ...Source) []byte {
	tb.Helper()
	return Encode(tb, Files(tb, sources...))
}

// Parse compiles sources and reads the set back with descriptor.Parse.
func Parse(tb testing.TB, sources ...Source) *descriptor.Set {
	tb.Helper()
	set, err := descriptor.Parse(tb.Context(), Compile(tb, sources...), descriptor.Limits{})
	if err != nil {
		tb.Fatal(err)
	}
	return set
}

// Text returns a source named "test.proto" with the text.
func Text(text string) Source { return Source{Name: "test.proto", Text: text} }

// Named returns the bytes of a small set that descriptor.Parse takes, for a test
// that pins one and calls no method of it: the name of its file, which is name,
// tells it from the set of another name. Like most sets it is no UTF-8 text.
func Named(name string) string {
	field := protowire.AppendTag(nil, 1, protowire.BytesType) // FieldDescriptorProto.name
	field = protowire.AppendString(field, "f")
	field = protowire.AppendTag(field, 3, protowire.VarintType) // .number
	field = protowire.AppendVarint(field, 200)                  // the bytes c8 01, which break UTF-8
	field = protowire.AppendTag(field, 4, protowire.VarintType) // .label
	field = protowire.AppendVarint(field, uint64(descriptorpb.FieldDescriptorProto_LABEL_OPTIONAL))
	field = protowire.AppendTag(field, 5, protowire.VarintType) // .type
	field = protowire.AppendVarint(field, uint64(descriptorpb.FieldDescriptorProto_TYPE_INT32))
	message := protowire.AppendTag(nil, 1, protowire.BytesType) // DescriptorProto.name
	message = protowire.AppendString(message, "M")
	message = protowire.AppendTag(message, 2, protowire.BytesType) // .field
	message = protowire.AppendBytes(message, field)
	file := protowire.AppendTag(nil, 1, protowire.BytesType) // FileDescriptorProto.name
	file = protowire.AppendString(file, name)
	file = protowire.AppendTag(file, 4, protowire.BytesType) // .message_type
	file = protowire.AppendBytes(file, message)
	set := protowire.AppendTag(nil, 1, protowire.BytesType) // FileDescriptorSet.file
	return string(protowire.AppendBytes(set, file))
}

// Allocated returns the bytes that f allocates, with those of whatever runs
// beside it, which is nothing in a test that is not parallel.
func Allocated(f func()) int64 {
	return int64(allocs.Bytes(f)) //nolint:gosec // G115: no test allocates 2^63 bytes.
}
