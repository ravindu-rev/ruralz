// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package descriptor_test

import (
	"errors"
	"strings"
	"testing"

	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/reflect/protodesc"
	"google.golang.org/protobuf/types/descriptorpb"

	"github.com/ravindu-rev/ruralz/internal/errcode"
	"github.com/ravindu-rev/ruralz/internal/grpc/descriptor"
	"github.com/ravindu-rev/ruralz/internal/grpc/descriptor/descriptortest"
)

// judges reports whether the protobuf library can say what files mean. It
// ends the process on an edition below proto2, panics on some others, and
// follows every public import of every file.
func judges(files *descriptorpb.FileDescriptorSet) bool {
	if len(files.GetFile()) > 12 {
		return false
	}
	for _, f := range files.GetFile() {
		if f.GetSyntax() == "editions" && (f.GetEdition() < descriptorpb.Edition_EDITION_PROTO2 || f.GetEdition() > descriptorpb.Edition_EDITION_2024) {
			return false
		}
		if len(f.GetDependency()) > 12 {
			return false
		}
	}
	return true
}

// stricter reports whether e refuses what the protobuf library lets pass: a
// set over a limit, a type or label of a later protobuf, which the library
// drops, a well-known type of another shape, and two extensions or fields that
// the wire or JSON could not tell apart.
func stricter(e *descriptor.Error) bool {
	return e.Reason == descriptor.ReasonLimit ||
		strings.Contains(e.Msg, "has the unknown type") ||
		strings.Contains(e.Msg, "has the unknown label") ||
		strings.HasPrefix(e.Msg, "the extensions ") ||
		strings.Contains(e.Msg, "otherwise than the protobuf library does") ||
		strings.Contains(e.Msg, "share the JSON name") ||
		strings.Contains(e.Msg, "has a json_name that is no text")
}

// FuzzParse holds Parse to its promises on any bytes: it returns a set or one
// sentence under RZ-CFG-061, it costs memory and steps in proportion to the
// bytes, a set reports at least the memory it holds, and it takes every set
// the protobuf library takes and reads it alike.
func FuzzParse(f *testing.F) {
	whole := descriptortest.Compile(f, schema()...)
	f.Add(whole)
	for _, n := range []int{1, 100, len(whole) / 2, len(whole) - 1} {
		f.Add(whole[:n])
	}
	for _, text := range []string{
		`syntax = "proto3"; package p; message M { string a = 1; map<string, M> b = 2; } service S { rpc Do (M) returns (stream M); }`,
		`syntax = "proto2"; message M { required group G = 1 { extensions 1 to max; } extend G { optional M m = 7; } }`,
		`syntax = "proto2"; message M { extensions 1 to 9; extend M { optional M a = 7; } } extend M { optional M b = 7; }`,
		`edition = "2024"; package a.b; enum E { Z = 0; Y = -1; } message M { E e = 1 [json_name = "f"]; repeated E f = 2; }`,
	} {
		f.Add(descriptortest.Compile(f, descriptortest.Text(text)))
	}
	f.Fuzz(func(t *testing.T, data []byte) {
		limits := descriptor.Limits{Bytes: 1 << 20, Files: 256, Messages: 4096, Fields: 16384, EnumValues: 16384, Methods: 4096, Rules: 4096}
		set, err := checkCost(t, data, limits)
		var refusal *descriptor.Error
		if err != nil {
			code, _ := errcode.CodeOf(err)
			if !errors.As(err, &refusal) || code != descriptor.CodeUnusable || set != nil {
				t.Fatalf("Parse = %v, %v, want an error under %s", set, err, descriptor.CodeUnusable)
			}
			if refusal.Msg == "" || len(refusal.Msg) > 2048 || strings.ContainsAny(refusal.Msg, "\n\r") {
				t.Errorf("Parse says %q, which is no sentence", refusal.Msg)
			}
		}
		files := &descriptorpb.FileDescriptorSet{}
		if proto.Unmarshal(data, files) != nil || !judges(files) {
			return
		}
		linked, linkErr := protodesc.NewFiles(files)
		if linkErr != nil || linked.NumFiles() == 0 {
			return
		}
		if refusal != nil {
			if !stricter(refusal) {
				t.Errorf("Parse refuses a set the protobuf library takes: %s", refusal.Msg)
			}
			return
		}
		checkSame(t, set, linked)
	})
}
