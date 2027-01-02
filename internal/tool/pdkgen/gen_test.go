// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package main

import (
	"regexp"
	"strings"
	"testing"

	"google.golang.org/protobuf/compiler/protogen"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/reflect/protodesc"
	"google.golang.org/protobuf/types/descriptorpb"
	"google.golang.org/protobuf/types/known/structpb"
	"google.golang.org/protobuf/types/pluginpb"

	pluginv1 "github.com/ravindu-rev/ruralz/internal/gen/proto/ruralz/plugin/v1"
)

// run runs the plugin on abi.proto, with comments on the first enum and
// its second value, and returns the generated files by name.
func run(t *testing.T) map[string]string {
	t.Helper()
	fd := protodesc.ToFileDescriptorProto(pluginv1.File_ruralz_plugin_v1_abi_proto)
	fd.SourceCodeInfo = &descriptorpb.SourceCodeInfo{Location: []*descriptorpb.SourceCodeInfo_Location{
		{Path: []int32{5, 0}, Span: []int32{0, 0, 0}, LeadingComments: proto.String(" Err is the error results.\n Second line.\n")},
		{Path: []int32{5, 0, 2, 1}, Span: []int32{0, 0, 0}, LeadingComments: proto.String(" Advisory: absent.\n")},
		{Path: []int32{5, 0, 2, 2}, Span: []int32{0, 0, 0}, LeadingComments: proto.String(" Sticky: a < b & c.\n Not <c>here</c>.\n")},
	}}
	req := &pluginpb.CodeGeneratorRequest{
		FileToGenerate: []string{abiProto},
		ProtoFile:      []*descriptorpb.FileDescriptorProto{fd},
	}
	p, err := protogen.Options{}.New(req)
	if err != nil {
		t.Fatal(err)
	}
	if err := generate(p); err != nil {
		t.Fatal(err)
	}
	resp := p.Response()
	if resp.Error != nil {
		t.Fatal(resp.GetError())
	}
	out := map[string]string{}
	for _, f := range resp.GetFile() {
		out[f.GetName()] = f.GetContent()
	}
	return out
}

// TestGenerate covers every PDK's constants: one type per enum, its values
// named after the enum without the proto prefix (Go keeping the SHA
// initialism), the proto comments as doc comments, Rust's from_i32,
// TypeScript's object and type of the same name, and C#'s enum with its
// comments escaped for XML.
func TestGenerate(t *testing.T) {
	out := run(t)
	if len(out) != 4 {
		t.Fatalf("generated %d files, want 4: %v", len(out), out)
	}
	// protogen formats Go output, aligning the constants: compare with
	// every run of blanks as one space.
	blanks := regexp.MustCompile(`[ \t]+`)
	goSrc, rs := blanks.ReplaceAllString(out[goOut], " "), out[rustOut]
	for _, want := range []string{
		"// " + header + "\n",
		"package abi\n",
		"// Err is the error results.\n// Second line.\ntype Err int32\n",
		" ErrUnspecified Err = 0\n",
		" // Advisory: absent.\n ErrAbsent Err = -1\n",
		" ErrDenied Err = -7\n",
		" LevelError Level = 3\n",
		" AlgSHA256 Alg = 1\n",
		" RequestInfoFieldSourceAddress RequestInfoField = 5\n",
		" ConsumerInfoFieldClaims ConsumerInfoField = 4\n",
		" DirectionUpstreamToClient Direction = 1\n",
	} {
		if !strings.Contains(goSrc, want) {
			t.Errorf("Go output lacks %q:\n%s", want, goSrc)
		}
	}
	for _, want := range []string{
		"// " + header + "\n",
		"/// Err is the error results.\n/// Second line.\n#[derive(Clone, Copy, Debug, PartialEq, Eq, Hash)]\n#[repr(i32)]\npub enum Err {\n",
		"    /// Advisory: absent.\n    Absent = -1,\n",
		"    Sha256 = 1,\n",
		"            -7 => Some(Self::Denied),\n",
		"pub enum Direction {\n",
	} {
		if !strings.Contains(rs, want) {
			t.Errorf("Rust output lacks %q:\n%s", want, rs)
		}
	}
	ts := out[typeScriptOut]
	for _, want := range []string{
		"// " + header + "\n",
		"/**\n * Err is the error results.\n * Second line.\n */\nexport const Err = {\n  Unspecified: 0,\n",
		"  /** Advisory: absent. */\n  Absent: -1,\n",
		"  Denied: -7,\n} as const;\n\n/** One value of {@link Err}. */\nexport type Err = (typeof Err)[keyof typeof Err];\n",
		"  Sha256: 1,\n",
		"export const Direction = {\n",
	} {
		if !strings.Contains(ts, want) {
			t.Errorf("TypeScript output lacks %q:\n%s", want, ts)
		}
	}
	cs := out[csharpOut]
	for _, want := range []string{
		"// " + header + "\n",
		"namespace Ruralz.Pdk;\n",
		"/// <summary>\n/// Err is the error results.\n/// Second line.\n/// </summary>\npublic enum Err\n{\n    Unspecified = 0,\n\n",
		"    /// <summary>Advisory: absent.</summary>\n    Absent = -1,\n",
		"    /// <summary>\n    /// Sticky: a &lt; b &amp; c.\n    /// Not &lt;c&gt;here&lt;/c&gt;.\n    /// </summary>\n    Phase = -2,\n",
		"    Denied = -7,\n}\n",
		"    Sha256 = 1,\n",
		"public enum Direction\n{\n",
	} {
		if !strings.Contains(cs, want) {
			t.Errorf("C# output lacks %q:\n%s", want, cs)
		}
	}
}

// TestOtherFilesYieldNothing: a file other than abi.proto generates
// nothing, so buf's run over the control protos adds no output.
func TestOtherFilesYieldNothing(t *testing.T) {
	fd := protodesc.ToFileDescriptorProto(pluginv1.File_ruralz_plugin_v1_artifact_proto)
	req := &pluginpb.CodeGeneratorRequest{
		FileToGenerate: []string{fd.GetName()},
		ProtoFile:      []*descriptorpb.FileDescriptorProto{protodesc.ToFileDescriptorProto(structpb.File_google_protobuf_struct_proto), fd},
	}
	p, err := protogen.Options{}.New(req)
	if err != nil {
		t.Fatal(err)
	}
	if err := generate(p); err != nil {
		t.Fatal(err)
	}
	if n := len(p.Response().GetFile()); n != 0 {
		t.Errorf("generated %d files for %s", n, fd.GetName())
	}
}

// TestNames covers the name rules.
func TestNames(t *testing.T) {
	for in, want := range map[string]string{"Err": "ERR", "RequestInfoField": "REQUEST_INFO_FIELD", "Alg": "ALG"} {
		if got := upperSnake(in); got != want {
			t.Errorf("upperSnake(%q) = %q, want %q", in, got, want)
		}
	}
	if got := camel("SHA_256", goInitialisms()); got != "SHA256" {
		t.Errorf("camel Go = %q", got)
	}
	if got := camel("SOURCE_ADDRESS", nil); got != "SourceAddress" {
		t.Errorf("camel = %q", got)
	}
}
