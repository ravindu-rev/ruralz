// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package descriptor_test

import (
	"errors"
	"fmt"
	"slices"
	"strings"
	"sync"
	"testing"

	"google.golang.org/protobuf/encoding/protowire"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/reflect/protodesc"
	"google.golang.org/protobuf/reflect/protoreflect"
	"google.golang.org/protobuf/reflect/protoregistry"
	"google.golang.org/protobuf/types/descriptorpb"

	"github.com/ravindu-rev/ruralz/internal/errcode"
	"github.com/ravindu-rev/ruralz/internal/grpc/descriptor"
	"github.com/ravindu-rev/ruralz/internal/grpc/descriptor/descriptortest"
)

// schema returns sources that use every part of the language the reader knows:
// proto2 with groups, required fields and extensions, proto3 with optional
// fields, maps and oneofs, and an edition with features at every level.
func schema() []descriptortest.Source {
	return []descriptortest.Source{
		{Name: "two.proto", Text: `
			syntax = "proto2";
			package test.two;
			message Old {
				required string id = 1;
				optional int32 count = 2 [default = 7];
				repeated int32 loose = 3;
				repeated int32 tight = 4 [packed = true];
				optional group Detail = 5 {
					required int32 level = 1;
					optional Old parent = 2;
				}
				repeated group Item = 6 { optional string sku = 1; }
				map<string, Old> children = 7;
				oneof choice {
					string text = 8;
					Color color = 9;
				}
				extensions 100 to 199;
				extensions 1000 to max;
				reserved 50 to 60;
				extend Old { optional string nested_note = 101; }
			}
			enum Color { RED = 1; GREEN = 2; }
			extend Old {
				optional int64 weight = 100;
				repeated Color shades = 1000;
				optional group Extra = 102 { optional bool on = 1; }
			}`},
		{Name: "three.proto", Text: `
			syntax = "proto3";
			package test.three;
			import "two.proto";
			import "google/protobuf/any.proto";
			import "google/protobuf/timestamp.proto";
			import "google/protobuf/duration.proto";
			import "google/protobuf/field_mask.proto";
			import "google/protobuf/struct.proto";
			import "google/protobuf/wrappers.proto";
			import "google/protobuf/empty.proto";
			import "google/api/annotations.proto";
			import "google/api/httpbody.proto";
			message Everything {
				double f_double = 1; float f_float = 2; int64 f_int64 = 3; uint64 f_uint64 = 4;
				int32 f_int32 = 5; fixed64 f_fixed64 = 6; fixed32 f_fixed32 = 7; bool f_bool = 8;
				string f_string = 9; bytes f_bytes = 12; uint32 f_uint32 = 13; Level f_enum = 14;
				sfixed32 f_sfixed32 = 15; sfixed64 f_sfixed64 = 16; sint32 f_sint32 = 17; sint64 f_sint64 = 18;
				optional int32 maybe = 20;
				repeated int32 numbers = 21; repeated string words = 22; repeated Everything kids = 23;
				map<int32, string> names = 24; map<string, Level> levels = 25;
				oneof pick { string left = 26; Everything right = 27; }
				optional string note = 28;
				string renamed = 29 [json_name = "otherName"];
				google.protobuf.Any any = 30;
				google.protobuf.Timestamp at = 31;
				google.protobuf.Duration took = 32;
				google.protobuf.FieldMask mask = 33;
				google.protobuf.Struct object = 34;
				google.protobuf.Value value = 35;
				google.protobuf.ListValue list = 36;
				google.protobuf.StringValue boxed = 37;
				google.protobuf.NullValue nothing = 38;
				google.protobuf.Empty empty = 39;
				google.api.HttpBody body = 40;
			}
			enum Level { option allow_alias = true; LOW = 0; HIGH = 5; TOP = 5; BELOW = -3; }
			service Things {
				rpc Get (Everything) returns (test.two.Old) {
					option idempotency_level = NO_SIDE_EFFECTS;
					option (google.api.http) = { get: "/v1/{f_string=things/*}" };
				}
				rpc Put (Everything) returns (Everything) {
					option idempotency_level = IDEMPOTENT;
					option (google.api.http) = {
						put: "/v1/{f_string}" body: "*" response_body: "kids"
						additional_bindings { custom { kind: "MOVE" path: "/v1/{f_string}:move" } body: "right" }
						additional_bindings { delete: "/v1/{f_string}" }
					};
				}
				rpc Watch (Everything) returns (stream Everything);
				rpc Upload (stream Everything) returns (Everything);
				rpc Chat (stream Everything) returns (stream Everything) {}
			}
			service Nothing {}`},
		{Name: "edition.proto", Text: `
			edition = "2023";
			package test.edition;
			option features.message_encoding = DELIMITED;
			option features.repeated_field_encoding = EXPANDED;
			message New {
				string id = 1 [features.field_presence = LEGACY_REQUIRED];
				int32 bare = 2 [features.field_presence = IMPLICIT];
				int32 kept = 3;
				repeated int32 loose = 4;
				repeated int32 tight = 5 [features.repeated_field_encoding = PACKED];
				New between = 6;
				New prefixed = 7 [features.message_encoding = LENGTH_PREFIXED];
				map<string, New> byname = 8;
				Shut shut = 9;
				message Inner { repeated int32 loose = 1; }
				extensions 100 to 200;
			}
			enum Shut { option features.enum_type = CLOSED; ONE = 1; }
			extend New { New more = 150; }`},
	}
}

// parse reads data under limits that no test but that of the limits meets.
func parse(tb testing.TB, data []byte) *descriptor.Set {
	tb.Helper()
	set, err := descriptor.Parse(tb.Context(), data, descriptor.Limits{})
	if err != nil {
		tb.Fatal(err)
	}
	return set
}

// checkSame compares what set says with what the protobuf library reads from
// the same files, and returns how many messages and enums it compared.
func checkSame(t *testing.T, set *descriptor.Set, files *protoregistry.Files) (messages, enums int) {
	t.Helper()
	extensions := map[protoreflect.FullName][]protoreflect.FieldDescriptor{}
	var walk func(ms protoreflect.MessageDescriptors, visit func(protoreflect.MessageDescriptor))
	walk = func(ms protoreflect.MessageDescriptors, visit func(protoreflect.MessageDescriptor)) {
		for i := range ms.Len() {
			visit(ms.Get(i))
			walk(ms.Get(i).Messages(), visit)
		}
	}
	gather := func(xs protoreflect.ExtensionDescriptors) {
		for i := range xs.Len() {
			name := xs.Get(i).ContainingMessage().FullName()
			extensions[name] = append(extensions[name], xs.Get(i))
		}
	}
	files.RangeFiles(func(f protoreflect.FileDescriptor) bool {
		gather(f.Extensions())
		walk(f.Messages(), func(m protoreflect.MessageDescriptor) { gather(m.Extensions()) })
		return true
	})
	files.RangeFiles(func(f protoreflect.FileDescriptor) bool {
		checkEnums := func(es protoreflect.EnumDescriptors) {
			for i := range es.Len() {
				enums++
				checkEnum(t, set.Enum(string(es.Get(i).FullName())), es.Get(i))
			}
		}
		checkEnums(f.Enums())
		walk(f.Messages(), func(m protoreflect.MessageDescriptor) {
			messages++
			checkEnums(m.Enums())
			checkMessage(t, set.Message(string(m.FullName())), m, extensions[m.FullName()])
			if name := string(m.FullName()); set.MessageNamed([]byte(name)) != set.Message(name) || set.MessageNamed([]byte(name+"x")) != nil {
				t.Errorf("MessageNamed(%s) is another one than Message has", name)
			}
		})
		for i := range f.Services().Len() {
			checkService(t, set, f.Services().Get(i))
		}
		return true
	})
	return messages, enums
}

func checkEnum(t *testing.T, got *descriptor.Enum, want protoreflect.EnumDescriptor) {
	t.Helper()
	if got == nil {
		t.Errorf("Enum(%q) = nil", want.FullName())
		return
	}
	var names []string
	for i := range want.Values().Len() {
		v := want.Values().Get(i)
		if n, ok := got.ValueNumber([]byte(v.Name())); !ok || n != int32(v.Number()) {
			t.Errorf("%s: ValueNumber(%q) = %d, %t, want %d", want.FullName(), v.Name(), n, ok, v.Number())
		}
		first := want.Values().ByNumber(v.Number()).Name()
		if name, ok := got.ValueName(int32(v.Number())); !ok || name != string(first) {
			t.Errorf("%s: ValueName(%d) = %q, %t, want %q", want.FullName(), v.Number(), name, ok, first)
		}
		if v.Name() == first {
			names = append(names, string(first))
		}
	}
	if have := got.ValueNames(); !slices.Equal(have, names) {
		t.Errorf("%s: ValueNames() = %q, want %q", want.FullName(), have, names)
	}
	if name, ok := got.ValueName(123456); ok {
		t.Errorf("%s: ValueName(123456) = %q, want none", want.FullName(), name)
	}
	if n, ok := got.ValueNumber([]byte("NO_SUCH_VALUE")); ok {
		t.Errorf("%s: ValueNumber(NO_SUCH_VALUE) = %d, want none", want.FullName(), n)
	}
}

func checkMessage(t *testing.T, got *descriptor.Message, want protoreflect.MessageDescriptor, extensions []protoreflect.FieldDescriptor) {
	t.Helper()
	if got == nil {
		t.Errorf("Message(%q) = nil", want.FullName())
		return
	}
	if g, w := got.Len(), want.Fields().Len()+len(extensions); g != w {
		t.Errorf("%s has %d fields, want %d", want.FullName(), g, w)
		return
	}
	if g, w := got.Required(), want.RequiredNumbers().Len(); g != w {
		t.Errorf("%s has %d required fields, want %d", want.FullName(), g, w)
	}
	if g, w := got.Oneofs(), want.Oneofs().Len(); g != w {
		t.Errorf("%s has %d oneofs, want %d", want.FullName(), g, w)
	}
	// The library gives two fields one JSON name, or a field an empty one,
	// where a file does. What becomes of those here is the subject of
	// TestNamesThatHideOthersInJSON.
	named := map[string]int{}
	for i := range want.Fields().Len() {
		named[want.Fields().Get(i).JSONName()]++
	}
	same := func(g *descriptor.Field, w protoreflect.FieldDescriptor) bool {
		return g.JSONName() == w.JSONName() || w.JSONName() == "" || named[w.JSONName()] > 1
	}
	for i := range want.Fields().Len() {
		w := want.Fields().Get(i)
		g := got.Field(i)
		if g != got.ByNumber(int32(w.Number())) || g != got.ByName(string(w.Name())) || g != got.ByJSON([]byte(g.JSONName())) {
			t.Errorf("%s: the lookups of field %s do not find it", want.FullName(), w.Name())
		}
		if g.Name() != string(w.Name()) || !same(g, w) || g.Extension() {
			t.Errorf("%s: field %d is %q, JSON %q, extension %t, want %q, %q", want.FullName(), i, g.Name(), g.JSONName(), g.Extension(), w.Name(), w.JSONName())
		}
		checkField(t, g, w)
	}
	for _, w := range extensions {
		name := "[" + string(w.FullName()) + "]"
		g := got.ByJSON([]byte(name))
		if g == nil || g != got.ByNumber(int32(w.Number())) || g.Name() != name || !g.Extension() || got.ByName(name) != nil {
			t.Errorf("%s: extension %s is %v", want.FullName(), name, g)
			continue
		}
		checkField(t, g, w)
	}
	if f := got.ByNumber(536870910); f != nil {
		t.Errorf("%s: ByNumber(536870910) = %s, want none", want.FullName(), f.Name())
	}
	for _, n := range []int32{0, -1} {
		if f := got.ByNumber(n); f != nil {
			t.Errorf("%s: ByNumber(%d) = %s, want none", want.FullName(), n, f.Name())
		}
	}
}

func checkField(t *testing.T, got *descriptor.Field, want protoreflect.FieldDescriptor) {
	t.Helper()
	type shape struct {
		Number                                            int32
		Kind                                              protoreflect.Kind
		Repeated, Map, Presence, Required, Packed, Member bool
		Message, Enum, Oneof                              string
	}
	g := shape{
		Number: got.Number(), Kind: got.Kind(), Repeated: got.Repeated(), Map: got.Map(),
		Presence: got.Presence(), Required: got.Required(), Packed: got.Packed(), Member: got.Oneof() >= 0,
	}
	if m := got.Message(); m != nil {
		g.Message = m.Name()
	}
	if e := got.Enum(); e != nil {
		g.Enum = e.Name()
	}
	w := shape{
		Number: int32(want.Number()), Kind: want.Kind(), Repeated: want.Cardinality() == protoreflect.Repeated, Map: want.IsMap(),
		Presence: want.HasPresence(), Required: want.Cardinality() == protoreflect.Required, Packed: want.IsPacked(),
		Member: want.ContainingOneof() != nil,
	}
	if m := want.Message(); m != nil {
		w.Message = string(m.FullName())
	}
	if e := want.Enum(); e != nil {
		w.Enum = string(e.FullName())
	}
	if g != w {
		t.Errorf("field %s is %+v, want %+v", want.FullName(), g, w)
	}
	if o := want.ContainingOneof(); o != nil && got.Oneof() != o.Index() {
		t.Errorf("field %s is in oneof %d, want %d", want.FullName(), got.Oneof(), o.Index())
	}
	if want.IsMap() && (got.MapKey().Kind() != want.MapKey().Kind() || got.MapValue().Kind() != want.MapValue().Kind()) {
		t.Errorf("map %s has the kinds %v and %v, want %v and %v", want.FullName(),
			got.MapKey().Kind(), got.MapValue().Kind(), want.MapKey().Kind(), want.MapValue().Kind())
	}
}

func checkService(t *testing.T, set *descriptor.Set, want protoreflect.ServiceDescriptor) {
	t.Helper()
	got := set.Service(string(want.FullName()))
	if got == nil || got.Name() != string(want.FullName()) || got.Len() != want.Methods().Len() {
		t.Errorf("Service(%q) = %v", want.FullName(), got)
		return
	}
	i := 0
	for m := range got.Methods() {
		w := want.Methods().Get(i)
		i++
		if m.Name() != string(w.Name()) || m.FullName() != string(w.FullName()) || m.Service() != got ||
			m.Input() != set.Message(string(w.Input().FullName())) || m.Output() != set.Message(string(w.Output().FullName())) {
			t.Errorf("method %s is %s(%s) %s", w.FullName(), m.FullName(), m.Input().Name(), m.Output().Name())
		}
		client := m.Kind() == descriptor.ClientStream || m.Kind() == descriptor.Bidirectional
		server := m.Kind() == descriptor.ServerStream || m.Kind() == descriptor.Bidirectional
		if client != w.IsStreamingClient() || server != w.IsStreamingServer() || m.Unary() != (!client && !server) {
			t.Errorf("method %s is %v", w.FullName(), m.Kind())
		}
		path := "/" + string(want.FullName()) + "/" + string(w.Name())
		if m.Path() != path || set.MethodAt(path) != m || set.Method(got.Name(), m.Name()) != m || got.Method(m.Name()) != m {
			t.Errorf("method %s is not found at %q", w.FullName(), path)
		}
	}
}

func TestParseAgreesWithTheLibrary(t *testing.T) {
	files := descriptortest.Files(t, schema()...)
	linked, err := protodesc.NewFiles(files)
	if err != nil {
		t.Fatal(err)
	}
	t.Run("full names", func(t *testing.T) {
		if messages, enums := checkSame(t, parse(t, descriptortest.Encode(t, files)), linked); messages < 30 || enums < 4 {
			t.Errorf("compared %d messages and %d enums, want every one of the schema", messages, enums)
		}
	})
	t.Run("relative names and open kinds", func(t *testing.T) {
		// A parser that does not link leaves the names as the file writes them.
		loose := proto.CloneOf(files)
		for _, f := range loose.GetFile() {
			scope := "." + f.GetPackage() + "."
			relative := func(s *string) *string {
				if s == nil {
					return nil
				}
				if rest, ok := strings.CutPrefix(*s, scope); ok {
					return &rest
				}
				rest := (*s)[1:]
				return &rest
			}
			fields := func(fs []*descriptorpb.FieldDescriptorProto) {
				for _, v := range fs {
					v.TypeName, v.Extendee = relative(v.TypeName), relative(v.Extendee) //nolint:protogetter // an absent name stays absent.
					if k := v.GetType(); k == descriptorpb.FieldDescriptorProto_TYPE_MESSAGE || k == descriptorpb.FieldDescriptorProto_TYPE_ENUM {
						v.Type = nil
					}
				}
			}
			fields(f.GetExtension())
			var each func(ms []*descriptorpb.DescriptorProto)
			each = func(ms []*descriptorpb.DescriptorProto) {
				for _, m := range ms {
					fields(m.GetField())
					fields(m.GetExtension())
					each(m.GetNestedType())
				}
			}
			each(f.GetMessageType())
			for _, s := range f.GetService() {
				for _, m := range s.GetMethod() {
					m.InputType, m.OutputType = relative(m.InputType), relative(m.OutputType) //nolint:protogetter // an absent name stays absent.
				}
			}
		}
		checkSame(t, parse(t, descriptortest.Encode(t, loose)), linked)
	})
}

func TestMethodsCarryTheirOptions(t *testing.T) {
	set := parse(t, descriptortest.Compile(t, schema()...))
	var names []string
	for m := range set.Methods() {
		names = append(names, m.Name()+" "+m.Kind().String()+" "+m.Idempotency().String())
	}
	want := []string{
		"Get unary NO_SIDE_EFFECTS", "Put unary IDEMPOTENT", "Watch server streaming IDEMPOTENCY_UNKNOWN",
		"Upload client streaming IDEMPOTENCY_UNKNOWN", "Chat bidirectional streaming IDEMPOTENCY_UNKNOWN",
	}
	if !slices.Equal(names, want) {
		t.Errorf("Methods() = %q, want %q", names, want)
	}
	var services []string
	for s := range set.Services() {
		services = append(services, fmt.Sprint(s.Name(), " ", s.Len()))
	}
	if want := []string{"test.three.Things 5", "test.three.Nothing 0"}; !slices.Equal(services, want) {
		t.Errorf("Services() = %q, want %q", services, want)
	}
	if r := set.Method("test.three.Things", "Watch").HTTPRule(); r != nil {
		t.Errorf("the rule of Watch is %+v, want none", r)
	}
	got := fmt.Sprintf("%+v", *set.Method("test.three.Things", "Put").HTTPRule())
	rule := descriptor.HTTPRule{
		Method: "PUT", Path: "/v1/{f_string}", Body: "*", ResponseBody: "kids",
		Additional: []descriptor.HTTPRule{
			{Method: "MOVE", Path: "/v1/{f_string}:move", Body: "right"},
			{Method: "DELETE", Path: "/v1/{f_string}"},
		},
	}
	if want := fmt.Sprintf("%+v", rule); got != want {
		t.Errorf("the rule of Put is %s, want %s", got, want)
	}
	for _, path := range []string{"", "/", "x", "/test.three.Things", "/test.three.Things/", "/test.three.Things/None", "/none/Get", "test.three.Things/Get"} {
		if m := set.MethodAt(path); m != nil {
			t.Errorf("MethodAt(%q) = %s, want none", path, m.Name())
		}
	}
}

// TestMethodRepeatable: a call may come twice when the method says so, and is unary.
func TestMethodRepeatable(t *testing.T) {
	set := parse(t, descriptortest.Compile(t, descriptortest.Source{Name: "s.proto", Text: `
		syntax = "proto3";
		package s;
		message M {}
		service S {
			rpc Plain (M) returns (M);
			rpc Unknown (M) returns (M) { option idempotency_level = IDEMPOTENCY_UNKNOWN; }
			rpc Read (M) returns (M) { option idempotency_level = NO_SIDE_EFFECTS; }
			rpc Put (M) returns (M) { option idempotency_level = IDEMPOTENT; }
			rpc Watch (M) returns (stream M) { option idempotency_level = NO_SIDE_EFFECTS; }
			rpc Upload (stream M) returns (M) { option idempotency_level = IDEMPOTENT; }
			rpc Chat (stream M) returns (stream M) { option idempotency_level = IDEMPOTENT; }
		}
	`}))
	want := map[string]bool{"Read": true, "Put": true}
	for m := range set.Methods() {
		if got := m.Repeatable(); got != want[m.Name()] {
			t.Errorf("Repeatable of %s, a %s method with %s, = %t, want %t", m.Name(), m.Kind(), m.Idempotency(), got, want[m.Name()])
		}
	}
}

// methodFile returns a set with one method whose options are the bytes b.
func methodFile(tb testing.TB, b []byte) []byte {
	tb.Helper()
	files := descriptortest.Files(tb, descriptortest.Text(`syntax = "proto3"; package p; message M {} service S { rpc Do (M) returns (M); }`))
	opts := &descriptorpb.MethodOptions{}
	opts.ProtoReflect().SetUnknown(b)
	files.GetFile()[0].GetService()[0].GetMethod()[0].Options = opts
	return descriptortest.Encode(tb, files)
}

// rule returns the bytes of the extension google.api.http.
func rule(b []byte) []byte {
	return protowire.AppendBytes(protowire.AppendTag(nil, 72295728, protowire.BytesType), b)
}

// text returns a string field.
func text(n protowire.Number, s string) []byte {
	return protowire.AppendString(protowire.AppendTag(nil, n, protowire.BytesType), s)
}

func TestHTTPRuleIsMergedAsProtobufMergesIt(t *testing.T) {
	custom := func(b []byte) []byte {
		return protowire.AppendBytes(protowire.AppendTag(nil, 8, protowire.BytesType), b)
	}
	extra := func(b []byte) []byte {
		return protowire.AppendBytes(protowire.AppendTag(nil, 11, protowire.BytesType), b)
	}
	for name, tc := range map[string]struct {
		options []byte
		want    descriptor.HTTPRule
	}{
		"the last pattern wins": {
			options: rule(slices.Concat(text(2, "/a"), text(4, "/b"))),
			want:    descriptor.HTTPRule{Method: "POST", Path: "/b"},
		},
		"an extension in three parts": {
			options: slices.Concat(rule(text(2, "/a")), rule(text(7, "x")), rule(text(12, "y"))),
			want:    descriptor.HTTPRule{Method: "GET", Path: "/a", Body: "x", ResponseBody: "y"},
		},
		"a custom pattern in two parts": {
			options: rule(slices.Concat(custom(text(1, "HEAD")), custom(text(2, "/c")))),
			want:    descriptor.HTTPRule{Method: "HEAD", Path: "/c"},
		},
		"a custom pattern after another starts afresh": {
			options: rule(slices.Concat(text(2, "/a"), custom(text(1, "HEAD")))),
			want:    descriptor.HTTPRule{Method: "HEAD"},
		},
		"no pattern":    {options: rule(text(7, "*")), want: descriptor.HTTPRule{Body: "*"}},
		"an empty rule": {options: rule(nil), want: descriptor.HTTPRule{}},
		"bindings inside bindings are told and not read": {
			options: rule(slices.Concat(text(2, "/a"), extra(slices.Concat(text(2, "/b"), extra(text(2, "/c")))), extra(text(2, "/d")))),
			want: descriptor.HTTPRule{Method: "GET", Path: "/a", Additional: []descriptor.HTTPRule{
				{Method: "GET", Path: "/b", Nested: true}, {Method: "GET", Path: "/d"},
			}},
		},
		"unknown fields and other wire types are skipped": {
			options: rule(slices.Concat(text(2, "/a"), text(99, "x"), protowire.AppendVarint(protowire.AppendTag(nil, 3, protowire.VarintType), 5))),
			want:    descriptor.HTTPRule{Method: "GET", Path: "/a"},
		},
	} {
		t.Run(name, func(t *testing.T) {
			got := parse(t, methodFile(t, tc.options)).Method("p.S", "Do").HTTPRule()
			if got == nil || fmt.Sprintf("%+v", *got) != fmt.Sprintf("%+v", tc.want) {
				t.Errorf("HTTPRule() = %+v, want %+v", got, tc.want)
			}
		})
	}
}

// refused returns the *Error of a set that Parse must refuse.
func refused(t *testing.T, data []byte, l descriptor.Limits) *descriptor.Error {
	t.Helper()
	set, err := descriptor.Parse(t.Context(), data, l)
	if err == nil {
		t.Fatalf("Parse accepted the set: %v", set)
	}
	if code, _ := errcode.CodeOf(err); code != descriptor.CodeUnusable {
		t.Errorf("Parse gives the code %q, want %q", code, descriptor.CodeUnusable)
	}
	var e *descriptor.Error
	if !errors.As(err, &e) {
		t.Fatalf("Parse gives %T, want a *descriptor.Error", err)
	}
	return e
}

func TestParseRefuses(t *testing.T) {
	src := func(text string) []byte { return descriptortest.Compile(t, descriptortest.Text(text)) }
	edit := func(text string, change func(*descriptorpb.FileDescriptorSet)) []byte {
		files := descriptortest.Files(t, descriptortest.Text(text))
		change(files)
		return descriptortest.Encode(t, files)
	}
	const small = `syntax = "proto3"; package p; message M { string a = 1; int32 b = 2; } enum E { Z = 0; } service S { rpc Do (M) returns (M); }`
	last := func(s *descriptorpb.FileDescriptorSet) *descriptorpb.FileDescriptorProto {
		return s.GetFile()[len(s.GetFile())-1]
	}
	field := func(s *descriptorpb.FileDescriptorSet, i int) *descriptorpb.FieldDescriptorProto {
		return last(s).GetMessageType()[0].GetField()[i]
	}
	whole := src(small)
	for _, tc := range []struct {
		name   string
		data   []byte
		reason descriptor.Reason
		msg    string
		hint   string
	}{
		{"no content", nil, descriptor.ReasonNotASet, "the content is empty, not a binary FileDescriptorSet", "protoc"},
		{"the source of a .proto file", []byte(small), descriptor.ReasonNotASet, "the content is no binary FileDescriptorSet", "protoc"},
		{"JSON", []byte(`{"file": []}`), descriptor.ReasonNotASet, "the content is no binary FileDescriptorSet", "protoc"},
		{"a gzip file", []byte{0x1F, 0x8B, 8, 0}, descriptor.ReasonNotASet, "the content is compressed with gzip, not a binary FileDescriptorSet", "protoc"},
		{"no file", text(9, "x"), descriptor.ReasonNotASet, "the content is no binary FileDescriptorSet", "protoc"},
		{"a FileDescriptorProto alone", mustMarshal(t, last(descriptortest.Files(t, descriptortest.Text(small)))), descriptor.ReasonNotASet, "the content is no binary FileDescriptorSet", "protoc"},
		{"a file without a name", edit(small, func(s *descriptorpb.FileDescriptorSet) { last(s).Name = nil }), descriptor.ReasonLink, "file 1 of the FileDescriptorSet has no name", ""},
		{"a set cut off in its second file", slices.Concat(whole, text(1, "x")[:2]), descriptor.ReasonMalformed, `the FileDescriptorSet breaks off after file "test.proto"`, ""},
		{"a second file that is no file", slices.Concat(whole, text(1, "\x0a\x05x")), descriptor.ReasonMalformed, "file 2 of the FileDescriptorSet breaks off", ""},
		{"a message that breaks off", edit(small, func(s *descriptorpb.FileDescriptorSet) {
			last(s).ProtoReflect().SetUnknown(text(4, "\x0a\x7f"))
		}), descriptor.ReasonMalformed, `file "test.proto" of the FileDescriptorSet breaks off`, ""},
		{"a message that is malformed", edit(small, func(s *descriptorpb.FileDescriptorSet) {
			last(s).ProtoReflect().SetUnknown(text(4, "\x07"))
		}), descriptor.ReasonMalformed, `file "test.proto" of the FileDescriptorSet is malformed`, ""},
		{"an annotation that is no HttpRule", methodFile(t, rule([]byte{0x0F})), descriptor.ReasonMalformed, `method "p.S.Do" has a google.api.http annotation that is no HttpRule`, ""},

		{
			"a missing import", edit(`syntax = "proto3"; package p; import "google/protobuf/any.proto"; message M { google.protobuf.Any a = 1; }`,
				func(s *descriptorpb.FileDescriptorSet) { s.File = s.GetFile()[1:] }), descriptor.ReasonImport,
			`file "test.proto" imports "google/protobuf/any.proto", which the FileDescriptorSet does not hold`, "--include_imports",
		},
		{
			"a file that imports itself", edit(small, func(s *descriptorpb.FileDescriptorSet) { last(s).Dependency = []string{"test.proto"} }),
			descriptor.ReasonImport, `file "test.proto" imports itself`, "",
		},
		{"files that import each other", descriptortest.Encode(t, &descriptorpb.FileDescriptorSet{File: []*descriptorpb.FileDescriptorProto{
			{Name: proto.String("a.proto"), Dependency: []string{"b.proto"}},
			{Name: proto.String("b.proto"), Dependency: []string{"c.proto"}},
			{Name: proto.String("c.proto"), Dependency: []string{"a.proto"}},
		}}), descriptor.ReasonImport, `file "a.proto" imports itself through "c.proto"`, ""},
		{"a file twice", slices.Concat(whole, whole), descriptor.ReasonDuplicate, `file "test.proto" is in the FileDescriptorSet twice`, "one set"},

		{"a type twice in one file", edit(small, func(s *descriptorpb.FileDescriptorSet) {
			last(s).MessageType = append(last(s).MessageType, &descriptorpb.DescriptorProto{Name: proto.String("M")})
		}), descriptor.ReasonDuplicate, `file "test.proto" declares "p.M" as a message twice`, ""},
		{"a type twice in two files", edit(small, func(s *descriptorpb.FileDescriptorSet) {
			s.File = append(s.File, &descriptorpb.FileDescriptorProto{
				Name: proto.String("two.proto"), Package: proto.String("p"),
				EnumType: []*descriptorpb.EnumDescriptorProto{{Name: proto.String("M"), Value: []*descriptorpb.EnumValueDescriptorProto{{Name: proto.String("V"), Number: proto.Int32(0)}}}},
			})
		}), descriptor.ReasonDuplicate, `"p.M" is declared twice, as a message in file "test.proto" and as an enum in file "two.proto"`, ""},
		{"a type and a service of one name", edit(small, func(s *descriptorpb.FileDescriptorSet) {
			last(s).GetService()[0].Name = proto.String("E")
		}), descriptor.ReasonDuplicate, `"p.E" is declared twice, as an enum in file "test.proto" and as a service in file "test.proto"`, ""},
		{"a type of a package and one of a message of one name", edit(`syntax = "proto3"; package p; message M { message N {} }`, func(s *descriptorpb.FileDescriptorSet) {
			s.File = append(s.File, &descriptorpb.FileDescriptorProto{
				Name: proto.String("two.proto"), Package: proto.String("p.M"),
				MessageType: []*descriptorpb.DescriptorProto{{Name: proto.String("N")}},
			})
		}), descriptor.ReasonDuplicate, `"p.M.N" is declared twice, as a message in file "test.proto" and as a message in file "two.proto"`, ""},
		{"a field twice", edit(small, func(s *descriptorpb.FileDescriptorSet) {
			field(s, 1).Name = proto.String("a")
		}), descriptor.ReasonDuplicate, `message "p.M" declares the field "a" twice`, ""},
		{"a field number twice", edit(small, func(s *descriptorpb.FileDescriptorSet) {
			field(s, 1).Number = proto.Int32(1)
		}), descriptor.ReasonDuplicate, `the fields "a" and "b" of message "p.M" share the number 1`, ""},
		{"an enum value twice", edit(small, func(s *descriptorpb.FileDescriptorSet) {
			e := last(s).GetEnumType()[0]
			e.Value = append(e.Value, &descriptorpb.EnumValueDescriptorProto{Name: proto.String("Z"), Number: proto.Int32(1)})
		}), descriptor.ReasonDuplicate, `enum "p.E" declares the value "Z" twice`, ""},
		{"a method twice", edit(small, func(s *descriptorpb.FileDescriptorSet) {
			v := last(s).GetService()[0]
			v.Method = append(v.Method, proto.CloneOf(v.GetMethod()[0]))
		}), descriptor.ReasonDuplicate, `service "p.S" declares the method "Do" twice`, ""},
		{
			"a JSON name twice", src(`syntax = "proto3"; package p; message M { string a_b = 1; string aB = 2; }`),
			descriptor.ReasonLink, `the fields "a_b" and "aB" of message "p.M" share the JSON name "aB"`, "",
		},

		{"a field of no known type", edit(small, func(s *descriptorpb.FileDescriptorSet) {
			field(s, 1).Type, field(s, 1).TypeName = descriptorpb.FieldDescriptorProto_TYPE_MESSAGE.Enum(), proto.String(".p.Missing")
		}), descriptor.ReasonLink, `field "p.M.b" in file "test.proto" has the type "p.Missing", which the FileDescriptorSet does not declare`, "--include_imports"},
		{"a method of no known type", edit(small, func(s *descriptorpb.FileDescriptorSet) {
			last(s).GetService()[0].GetMethod()[0].InputType = proto.String(".p.Missing")
		}), descriptor.ReasonLink, `the input of method "p.S.Do" in file "test.proto" has the type "p.Missing"`, "--include_imports"},
		{"a method that returns an enum", edit(small, func(s *descriptorpb.FileDescriptorSet) {
			last(s).GetService()[0].GetMethod()[0].OutputType = proto.String(".p.E")
		}), descriptor.ReasonLink, `the output of method "p.S.Do" is the enum "p.E", not a message`, ""},
		{"a type that is a field", edit(small, func(s *descriptorpb.FileDescriptorSet) {
			field(s, 1).Type, field(s, 1).TypeName = nil, proto.String(".p.M.a")
		}), descriptor.ReasonLink, `field "p.M.b" in file "test.proto" has the type "p.M.a", which`, ""},
		{"an enum field of a message type", edit(small, func(s *descriptorpb.FileDescriptorSet) {
			field(s, 1).Type, field(s, 1).TypeName = descriptorpb.FieldDescriptorProto_TYPE_ENUM.Enum(), proto.String(".p.M")
		}), descriptor.ReasonLink, `field "p.M.b" is an enum field of the message type "p.M"`, ""},
		{"a message field of an enum type", edit(small, func(s *descriptorpb.FileDescriptorSet) {
			field(s, 1).Type, field(s, 1).TypeName = descriptorpb.FieldDescriptorProto_TYPE_MESSAGE.Enum(), proto.String(".p.E")
		}), descriptor.ReasonLink, `field "p.M.b" is a message field of the enum type "p.E"`, ""},
		{
			"a scalar with a type name", edit(small, func(s *descriptorpb.FileDescriptorSet) { field(s, 1).TypeName = proto.String(".p.E") }),
			descriptor.ReasonLink, `field "p.M.b" is a scalar that names the type "p.E"`, "",
		},
		{
			"a type without a name", edit(small, func(s *descriptorpb.FileDescriptorSet) { field(s, 1).Type = nil }),
			descriptor.ReasonLink, `field "p.M.b" in file "test.proto" has the type "", which`, "",
		},
		{
			"an unknown type", edit(small, func(s *descriptorpb.FileDescriptorSet) {
				field(s, 1).Type = descriptorpb.FieldDescriptorProto_Type(19).Enum()
			}),
			descriptor.ReasonLink, `field "p.M.b" has the unknown type 19`, "",
		},
		{
			"an unknown label", edit(small, func(s *descriptorpb.FileDescriptorSet) {
				field(s, 1).Label = descriptorpb.FieldDescriptorProto_Label(4).Enum()
			}),
			descriptor.ReasonLink, `field "p.M.b" has the unknown label 4`, "",
		},
		{
			"a field number of 0", edit(small, func(s *descriptorpb.FileDescriptorSet) { field(s, 1).Number = proto.Int32(0) }),
			descriptor.ReasonLink, `field "p.M.b" has the number 0, which no field can have`, "",
		},
		{
			"a field number too large", edit(small, func(s *descriptorpb.FileDescriptorSet) { field(s, 1).Number = proto.Int32(1 << 29) }),
			descriptor.ReasonLink, `field "p.M.b" has the number 536870912, which`, "",
		},
		{
			"a field without a name", edit(small, func(s *descriptorpb.FileDescriptorSet) { field(s, 1).Name = nil }),
			descriptor.ReasonLink, `file "test.proto" declares a field without a name in "p.M"`, "",
		},
		{
			"a name that is no identifier", edit(small, func(s *descriptorpb.FileDescriptorSet) { last(s).GetEnumType()[0].Name = proto.String("a-b") }),
			descriptor.ReasonLink, `file "test.proto" declares an enum under the name "a-b", which is no identifier`, "",
		},
		{
			"a package that is no name", edit(small, func(s *descriptorpb.FileDescriptorSet) { last(s).Package = proto.String("p..q") }),
			descriptor.ReasonLink, `file "test.proto" has the package "p..q", which is no package name`, "",
		},
		{
			"a json_name that is no text", edit(small, func(s *descriptorpb.FileDescriptorSet) { field(s, 1).JsonName = proto.String("\xff") }),
			descriptor.ReasonLink, `field "p.M.b" has a json_name that is no text`, "",
		},
		{
			"a oneof that is not there", edit(small, func(s *descriptorpb.FileDescriptorSet) { field(s, 1).OneofIndex = proto.Int32(0) }),
			descriptor.ReasonLink, `field "p.M.b" belongs to a oneof that its message does not declare`, "",
		},
		{
			"a negative oneof", edit(small, func(s *descriptorpb.FileDescriptorSet) { field(s, 1).OneofIndex = proto.Int32(-7) }),
			descriptor.ReasonLink, `field "p.M.b" belongs to a oneof that its message does not declare`, "",
		},
		{"a repeated field in a oneof", edit(`syntax = "proto3"; package p; message M { oneof o { string a = 1; } }`, func(s *descriptorpb.FileDescriptorSet) {
			field(s, 0).Label = descriptorpb.FieldDescriptorProto_LABEL_REPEATED.Enum()
		}), descriptor.ReasonLink, `field "p.M.a" of a oneof is repeated or required`, ""},
		{"a required field in proto3", edit(small, func(s *descriptorpb.FileDescriptorSet) {
			field(s, 1).Label = descriptorpb.FieldDescriptorProto_LABEL_REQUIRED.Enum()
		}), descriptor.ReasonLink, `field "p.M.b" is required, which proto3 does not have`, ""},
		{"a group in proto3", edit(small, func(s *descriptorpb.FileDescriptorSet) {
			field(s, 1).Type, field(s, 1).TypeName = descriptorpb.FieldDescriptorProto_TYPE_GROUP.Enum(), proto.String(".p.M")
		}), descriptor.ReasonLink, `field "p.M.b" is a group, which proto3 does not have`, ""},
		{
			"a field with an extendee", edit(small, func(s *descriptorpb.FileDescriptorSet) { field(s, 1).Extendee = proto.String(".p.M") }),
			descriptor.ReasonLink, `field "p.M.b" of a message names a type it extends`, "",
		},
		{
			"an enum without a value", edit(small, func(s *descriptorpb.FileDescriptorSet) { last(s).GetEnumType()[0].Value = nil }),
			descriptor.ReasonLink, `enum "p.E" has no value`, "",
		},
		{
			"an open enum that does not start at 0", edit(small, func(s *descriptorpb.FileDescriptorSet) {
				last(s).GetEnumType()[0].GetValue()[0].Number = proto.Int32(1)
			}),
			descriptor.ReasonLink, `enum "p.E" is open, and its first value is not 0`, "",
		},
		{
			"an enum value without a number", edit(small, func(s *descriptorpb.FileDescriptorSet) { last(s).GetEnumType()[0].GetValue()[0].Number = nil }),
			descriptor.ReasonLink, `enum value "p.Z" has no number`, "",
		},
		{
			"a MessageSet", src(`syntax = "proto2"; package p; message M { option message_set_wire_format = true; extensions 4 to max; }`),
			descriptor.ReasonLink, `message "p.M" is a MessageSet, which has no JSON form`, "",
		},
		{
			"an unknown syntax", edit(small, func(s *descriptorpb.FileDescriptorSet) { last(s).Syntax = proto.String("proto4") }),
			descriptor.ReasonLink, `file "test.proto" has the unknown syntax "proto4"`, "",
		},
		{"an edition of the future", edit(small, func(s *descriptorpb.FileDescriptorSet) {
			last(s).Syntax, last(s).Edition = proto.String("editions"), descriptorpb.Edition_EDITION_2026.Enum()
		}), descriptor.ReasonLink, `file "test.proto" uses the edition 1002 of protobuf, and only 2023 (1000) and 2024 (1001) are known`, ""},
		// The protobuf library ends the process, or panics, on these two.
		{"an edition of 0", edit(small, func(s *descriptorpb.FileDescriptorSet) {
			last(s).Name, last(s).Syntax = proto.String("cmd/protoc-gen-go/testdata/x.proto"), proto.String("editions")
		}), descriptor.ReasonLink, `uses the edition 0 of protobuf`, ""},
		{"an edition of the library's tests", edit(small, func(s *descriptorpb.FileDescriptorSet) {
			last(s).Name, last(s).Syntax, last(s).Edition = proto.String("cmd/protoc-gen-go/testdata/x.proto"), proto.String("editions"), descriptorpb.Edition_EDITION_99999_TEST_ONLY.Enum()
		}), descriptor.ReasonLink, `uses the edition 99999 of protobuf`, ""},

		{"a map entry of another shape", edit(`syntax = "proto3"; package p; message M { map<string, int32> a = 1; }`, func(s *descriptorpb.FileDescriptorSet) {
			v := last(s).GetMessageType()[0].GetNestedType()[0]
			v.Field = v.GetField()[:1]
		}), descriptor.ReasonLink, `map entry "p.M.AEntry" does not have the two fields key and value`, ""},
		{"a map with a key of bytes", edit(`syntax = "proto3"; package p; message M { map<string, int32> a = 1; }`, func(s *descriptorpb.FileDescriptorSet) {
			last(s).GetMessageType()[0].GetNestedType()[0].GetField()[0].Type = descriptorpb.FieldDescriptorProto_TYPE_BYTES.Enum()
		}), descriptor.ReasonLink, `map entry "p.M.AEntry" has a key of a type that no map key has`, ""},
		{"a map that is not repeated", edit(`syntax = "proto3"; package p; message M { map<string, int32> a = 1; }`, func(s *descriptorpb.FileDescriptorSet) {
			field(s, 0).Label = descriptorpb.FieldDescriptorProto_LABEL_OPTIONAL.Enum()
		}), descriptor.ReasonLink, `field "p.M.a" has the map entry type "p.M.AEntry", which is another field's`, ""},
		{"a map of another message", edit(`syntax = "proto3"; package p; message N { map<string, int32> a = 1; } message M { repeated N b = 1; }`, func(s *descriptorpb.FileDescriptorSet) {
			last(s).GetMessageType()[1].GetField()[0].TypeName = proto.String(".p.N.AEntry")
		}), descriptor.ReasonLink, `field "p.M.b" has the map entry type "p.N.AEntry", which is another field's`, ""},
		{"a Struct whose entry has no field", edit(`syntax = "proto3"; package google.protobuf; message Struct { map<string, int32> fields = 1; }`, func(s *descriptorpb.FileDescriptorSet) {
			last(s).GetMessageType()[0].GetNestedType()[0].Field = nil
		}), descriptor.ReasonLink, `map entry "google.protobuf.Struct.FieldsEntry" does not have the two fields key and value`, ""},

		{
			"an extension outside the ranges", src(`syntax = "proto2"; package p; message M { extensions 10 to 20; } extend M { optional string x = 21; }`),
			descriptor.ReasonLink, `extension "p.x" has the number 21, which message "p.M" does not leave to extensions`, "",
		},
		{
			"two extensions of one number", src(`syntax = "proto2"; package p; message M { extensions 10 to 20; } extend M { optional string x = 10; optional string y = 10; }`),
			descriptor.ReasonDuplicate, `the extensions "p.x" and "p.y" of message "p.M" share the number 10`, "",
		},
		{
			"an extension of a field's number", src(`syntax = "proto2"; package p; message M { optional string a = 10; extensions 10 to 20; } extend M { optional string x = 10; }`),
			descriptor.ReasonDuplicate, `the fields "a" and "[p.x]" of message "p.M" share the number 10`, "",
		},
		{"an extension of an enum", edit(`syntax = "proto2"; package p; enum E { Z = 0; } message M { extensions 10 to 20; } extend M { optional string x = 10; }`, func(s *descriptorpb.FileDescriptorSet) {
			last(s).GetExtension()[0].Extendee = proto.String(".p.E")
		}), descriptor.ReasonLink, `extension "p.x" extends the enum "p.E"`, ""},
		{"an extension of nothing", edit(`syntax = "proto2"; package p; message M { extensions 10 to 20; } extend M { optional string x = 10; }`, func(s *descriptorpb.FileDescriptorSet) {
			last(s).GetExtension()[0].Extendee = proto.String(".p.Gone")
		}), descriptor.ReasonLink, `extension "p.x" in file "test.proto" extends "p.Gone", which the FileDescriptorSet does not declare`, "--include_imports"},
		{"a required extension", edit(`syntax = "proto2"; package p; message M { extensions 10 to 20; } extend M { optional string x = 10; }`, func(s *descriptorpb.FileDescriptorSet) {
			last(s).GetExtension()[0].Label = descriptorpb.FieldDescriptorProto_LABEL_REQUIRED.Enum()
		}), descriptor.ReasonLink, `extension "p.x" is required`, ""},
		{"an extension in a oneof", edit(`syntax = "proto2"; package p; message M { extensions 10 to 20; } extend M { optional string x = 10; }`, func(s *descriptorpb.FileDescriptorSet) {
			last(s).GetExtension()[0].OneofIndex = proto.Int32(0)
		}), descriptor.ReasonLink, `extension "p.x" belongs to a oneof`, ""},
		{"an extension of an unknown type", edit(`syntax = "proto2"; package p; message M { extensions 10 to 20; } extend M { optional M x = 10; }`, func(s *descriptorpb.FileDescriptorSet) {
			last(s).GetExtension()[0].TypeName = proto.String(".p.Gone")
		}), descriptor.ReasonLink, `extension "p.x" in file "test.proto" has the type "p.Gone", which`, "--include_imports"},
		{"an empty extension range", edit(`syntax = "proto2"; package p; message M { extensions 10 to 20; }`, func(s *descriptorpb.FileDescriptorSet) {
			last(s).GetMessageType()[0].GetExtensionRange()[0].End = proto.Int32(10)
		}), descriptor.ReasonLink, `message "p.M" declares an extension range that holds no field number`, ""},

		{
			"a Timestamp of other fields", src(`syntax = "proto3"; package google.protobuf; message Timestamp { string text = 1; }`),
			descriptor.ReasonLink, `message "google.protobuf.Timestamp" declares its field 1 otherwise than the protobuf library does`, "",
		},
		{
			"an Any without a value", src(`syntax = "proto3"; package google.protobuf; message Any { string type_url = 1; }`),
			descriptor.ReasonLink, `message "google.protobuf.Any" declares its field 2 otherwise`, "",
		},
		{
			"a Struct that is no map", src(`syntax = "proto3"; package google.protobuf; message Struct { repeated Struct fields = 1; }`),
			descriptor.ReasonLink, `message "google.protobuf.Struct" declares its field 1 otherwise`, "",
		},
		{
			"a repeated wrapper", src(`syntax = "proto3"; package google.protobuf; message StringValue { repeated string value = 1; }`),
			descriptor.ReasonLink, `message "google.protobuf.StringValue" declares its field 1 otherwise`, "",
		},
		{
			"a Value without its oneof", src(`syntax = "proto3"; package google.protobuf; enum NullValue { NULL_VALUE = 0; }
			message Struct { map<string, Value> fields = 1; } message ListValue { repeated Value values = 1; }
			message Value { NullValue null_value = 1; double number_value = 2; string string_value = 3; bool bool_value = 4; Struct struct_value = 5; ListValue list_value = 6; }`),
			descriptor.ReasonLink, `message "google.protobuf.Value" declares a field outside its oneof`, "",
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			e := refused(t, tc.data, descriptor.Limits{})
			if e.Reason != tc.reason || !strings.Contains(e.Msg, tc.msg) {
				t.Errorf("Parse says %v: %s, want %v: %s", e.Reason, e.Msg, tc.reason, tc.msg)
			}
			if !strings.Contains(e.Hint, tc.hint) || (tc.hint == "" && e.Hint != "") && tc.reason != descriptor.ReasonLink {
				t.Errorf("Parse hints %q, want %q", e.Hint, tc.hint)
			}
			if strings.HasSuffix(e.Msg, ".") || strings.Contains(e.Msg, "\n") {
				t.Errorf("Parse says %q, which is not one sentence without a period", e.Msg)
			}
		})
	}
}

func mustMarshal(tb testing.TB, m proto.Message) []byte {
	tb.Helper()
	b, err := proto.Marshal(m)
	if err != nil {
		tb.Fatal(err)
	}
	return b
}

func TestParseKeepsToItsLimits(t *testing.T) {
	const small = `syntax = "proto3"; package p; import "google/protobuf/any.proto"; import "google/api/annotations.proto";
		message M { string a = 1; oneof o { int32 b = 2; } message N { message O {} } }
		enum E { Z = 0; Y = 1; }
		service S { rpc Do (M) returns (M) { option (google.api.http) = { get: "/a" additional_bindings { get: "/b" } }; } }`
	data := descriptortest.Compile(t, descriptortest.Text(small))
	for _, tc := range []struct {
		name string
		set  func(*descriptor.Limits, int)
		msg  string
	}{
		{"bytes", func(l *descriptor.Limits, n int) { l.Bytes = n }, "bytes, more than"},
		{"files", func(l *descriptor.Limits, n int) { l.Files = n }, "more than %d files"},
		{"imports", func(l *descriptor.Limits, n int) { l.Imports = n }, "more than %d imports"},
		{"messages", func(l *descriptor.Limits, n int) { l.Messages = n }, "more than %d message types"},
		{"fields", func(l *descriptor.Limits, n int) { l.Fields = n }, "more than %d fields, oneofs and extensions"},
		{"enum values", func(l *descriptor.Limits, n int) { l.EnumValues = n }, "more than %d enums and enum values"},
		{"methods", func(l *descriptor.Limits, n int) { l.Methods = n }, "more than %d services and methods"},
		{"rules", func(l *descriptor.Limits, n int) { l.Rules = n }, "more than %d HTTP bindings"},
		{"nesting", func(l *descriptor.Limits, n int) { l.Nesting = n }, "messages more than %d levels deep"},
		{"memory", func(l *descriptor.Limits, n int) { l.Memory = n }, "takes more than %d bytes of memory to read"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			// The smallest limit that takes the set is found by halving.
			lo, hi := 0, 1<<20
			for lo+1 < hi {
				var l descriptor.Limits
				tc.set(&l, (lo+hi)/2)
				if _, err := descriptor.Parse(t.Context(), data, l); err != nil {
					lo = (lo + hi) / 2
				} else {
					hi = (lo + hi) / 2
				}
			}
			if lo == 0 {
				t.Fatalf("the set needs a limit of %d, which tells nothing", hi)
			}
			var l descriptor.Limits
			tc.set(&l, lo)
			e := refused(t, data, l)
			want := tc.msg
			if strings.Contains(want, "%d") {
				want = fmt.Sprintf(want, lo)
			}
			if e.Reason != descriptor.ReasonLimit || !strings.Contains(e.Msg, want) {
				t.Errorf("Parse says %v: %s, want limit: %s", e.Reason, e.Msg, want)
			}
		})
	}
	t.Run("a full name", func(t *testing.T) {
		// The scope, a dot and the name are 1,024 bytes, and then one more.
		for kind, tc := range map[string]struct{ text, scope string }{
			"message":    {"message %s {}", "p"},
			"enum":       {"enum %s { Z = 0; }", "p"},
			"service":    {"service %s {}", "p"},
			"field":      {"message M { string %s = 1; }", "p.M"},
			"oneof":      {"message M { oneof %s { string x = 1; } }", "p.M"},
			"enum value": {"enum E { %s = 0; }", "p"},
			"method":     {"message M {} service S { rpc %s (M) returns (M); }", "p.S"},
		} {
			fits := strings.Repeat("a", 1024-len(tc.scope)-1)
			compile := func(name string) []byte {
				return descriptortest.Compile(t, descriptortest.Text(`syntax = "proto3"; package p; `+fmt.Sprintf(tc.text, name)))
			}
			parse(t, compile(fits))
			e := refused(t, compile(fits+"a"), descriptor.Limits{})
			if e.Reason != descriptor.ReasonLimit || !strings.Contains(e.Msg, kind+` in "`+tc.scope+`" under`) || !strings.Contains(e.Msg, "more than 1024 bytes in full") || len(e.Msg) > 256 {
				t.Errorf("%s: Parse says %v: %s", kind, e.Reason, e.Msg)
			}
		}
	})
	t.Run("a package", func(t *testing.T) {
		parse(t, descriptortest.Compile(t, descriptortest.Text(`syntax = "proto3"; package `+strings.Repeat("a.", 511)+`ab;`)))
		e := refused(t, descriptortest.Compile(t, descriptortest.Text(`syntax = "proto3"; package `+strings.Repeat("a.", 512)+`a;`)), descriptor.Limits{})
		if e.Reason != descriptor.ReasonLimit || !strings.Contains(e.Msg, "of more than 1024 bytes") || len(e.Msg) > 256 {
			t.Errorf("Parse says %v: %s", e.Reason, e.Msg)
		}
	})
	t.Run("the bindings of a rule", func(t *testing.T) {
		// A rule and its additional_bindings count, empty ones included.
		bindings := func(n int) []byte { return methodFile(t, rule([]byte(strings.Repeat("\x5a\x00", n)))) }
		l := descriptor.Limits{Rules: 1000}
		set, err := descriptor.Parse(t.Context(), bindings(999), l)
		if err != nil || len(set.Method("p.S", "Do").HTTPRule().Additional) != 999 {
			t.Errorf("Parse = %v, %v, want a rule of 999 additional bindings", set, err)
		}
		if e := refused(t, bindings(1000), l); e.Reason != descriptor.ReasonLimit || !strings.Contains(e.Msg, "more than 1000 HTTP bindings") {
			t.Errorf("Parse says %v: %s", e.Reason, e.Msg)
		}
	})
	t.Run("the name of a type", func(t *testing.T) {
		// A name of 1,024 bytes and its dot may be one that is not there. One
		// byte more is no name.
		const text = `syntax = "proto2"; package p; message M { optional M m = 1; extensions 10 to 20; } extend M { optional M x = 10; } service S { rpc Do (M) returns (M); }`
		for where, change := range map[string]func(*descriptorpb.FileDescriptorProto, *string){
			"field":         func(f *descriptorpb.FileDescriptorProto, s *string) { f.GetMessageType()[0].GetField()[0].TypeName = s },
			"extension":     func(f *descriptorpb.FileDescriptorProto, s *string) { f.GetExtension()[0].TypeName = s },
			"extension of":  func(f *descriptorpb.FileDescriptorProto, s *string) { f.GetExtension()[0].Extendee = s },
			"method input":  func(f *descriptorpb.FileDescriptorProto, s *string) { f.GetService()[0].GetMethod()[0].InputType = s },
			"method output": func(f *descriptorpb.FileDescriptorProto, s *string) { f.GetService()[0].GetMethod()[0].OutputType = s },
		} {
			for n, want := range map[int]descriptor.Reason{1024: descriptor.ReasonLink, 1025: descriptor.ReasonLimit} {
				files := descriptortest.Files(t, descriptortest.Text(text))
				change(files.GetFile()[0], proto.String("."+strings.Repeat("a", n)))
				e := refused(t, descriptortest.Encode(t, files), descriptor.Limits{})
				if e.Reason != want || (want == descriptor.ReasonLimit && !strings.Contains(e.Msg, `in file "test.proto" names a type of more than 1024 bytes`)) {
					t.Errorf("%s of %d bytes: Parse says %v: %s", where, n, e.Reason, e.Msg)
				}
			}
		}
	})
}

func TestRelativeNamesMeanWhatTheirFileCanSee(t *testing.T) {
	// The nearest type of the name is in a file that is not imported, and the
	// next in one that is, directly or through a public import.
	message := func(name string, fields ...*descriptorpb.FieldDescriptorProto) []*descriptorpb.DescriptorProto {
		return []*descriptorpb.DescriptorProto{{Name: proto.String(name), Field: fields}}
	}
	for name, tc := range map[string]struct {
		public bool
		want   string
		msg    string
	}{
		"a public import":  {public: true, want: "p.T"},
		"a private import": {msg: `field "p.q.M.f" in file "m" has the type "T", which neither the file nor what it imports declares`},
	} {
		t.Run(name, func(t *testing.T) {
			between := &descriptorpb.FileDescriptorProto{Name: proto.String("between"), Dependency: []string{"near", "far"}}
			if tc.public {
				between.PublicDependency = []int32{1}
			}
			data := descriptortest.Encode(t, &descriptorpb.FileDescriptorSet{File: []*descriptorpb.FileDescriptorProto{
				{Name: proto.String("near"), Package: proto.String("p.q"), MessageType: message("T")},
				{Name: proto.String("far"), Package: proto.String("p"), MessageType: message("T")},
				between,
				{Name: proto.String("m"), Package: proto.String("p.q"), Dependency: []string{"between"}, MessageType: message("M",
					&descriptorpb.FieldDescriptorProto{Name: proto.String("f"), Number: proto.Int32(1), TypeName: proto.String("T")})},
			}})
			if tc.msg != "" {
				if e := refused(t, data, descriptor.Limits{}); e.Reason != descriptor.ReasonLink || e.Msg != tc.msg {
					t.Errorf("Parse says %v: %s, want %s", e.Reason, e.Msg, tc.msg)
				}
				return
			}
			if got := parse(t, data).Message("p.q.M").Field(0).Message().Name(); got != tc.want {
				t.Errorf("the field has the type %q, want %q", got, tc.want)
			}
		})
	}
}

func TestNamesThatHideOthersInJSON(t *testing.T) {
	// proto2 warns about JSON names that clash instead of refusing them.
	set := descriptortest.Parse(t, descriptortest.Text(`syntax = "proto2"; package p;
		message M {
			optional string foo_bar = 1;
			optional string foo__bar = 2;
			optional string plain = 3 [json_name = "other"];
			optional string other = 4 [json_name = "third"];
			optional string empty = 5 [json_name = ""];
		}`))
	m := set.Message("p.M")
	for i, want := range []string{"fooBar", "foo__bar", "other", "third", "empty"} {
		if got := m.Field(i).JSONName(); got != want {
			t.Errorf("field %s has the JSON name %q, want %q", m.Field(i).Name(), got, want)
		}
	}
	for name, want := range map[string]int{
		"fooBar": 0, "foo_bar": 0, "foo__bar": 1, "other": 2, "plain": 2, "third": 3, "empty": 4,
	} {
		if got := m.ByJSON([]byte(name)); got != m.Field(want) {
			t.Errorf("ByJSON(%q) = %v, want field %d", name, got, want)
		}
	}
	for name, want := range map[string]int{"foo_bar": 0, "foo__bar": 1, "plain": 2, "other": 3, "empty": 4} {
		if got := m.ByName(name); got != m.Field(want) {
			t.Errorf("ByName(%q) = %v, want field %d", name, got, want)
		}
	}
	for _, name := range []string{"", "fooBar", "x"} {
		if got := m.ByName(name); got != nil {
			t.Errorf("ByName(%q) = %s, want none", name, got.Name())
		}
	}
}

func TestAnEntryTypeWithoutAMapIsAMessage(t *testing.T) {
	// No compiler writes this, and no JSON form depends on it.
	files := descriptortest.Files(t, descriptortest.Text(`syntax = "proto3"; package p; message M { map<string, int32> a = 1; }`))
	m := files.GetFile()[0].GetMessageType()[0]
	m.Field = nil
	m.GetNestedType()[0].Field = m.GetNestedType()[0].GetField()[:1]
	set := parse(t, descriptortest.Encode(t, files))
	if e := set.Message("p.M.AEntry"); e == nil || e.Len() != 1 {
		t.Errorf("Message(p.M.AEntry) = %v, want a message of one field", e)
	}
}

func TestEnumsOfADescriptorHave32Bits(t *testing.T) {
	// Protobuf drops the higher bits of an enum on the wire.
	const above = 1 << 32
	files := descriptortest.Files(t, descriptortest.Text(`syntax = "proto3"; package p; message M { int32 a = 1; }`))
	f := files.GetFile()[0].GetMessageType()[0].GetField()[0]
	f.Label, f.Type = nil, nil
	b := protowire.AppendVarint(protowire.AppendTag(nil, 4, protowire.VarintType), above|uint64(descriptorpb.FieldDescriptorProto_LABEL_REPEATED))
	b = protowire.AppendVarint(protowire.AppendTag(b, 5, protowire.VarintType), above|uint64(descriptorpb.FieldDescriptorProto_TYPE_STRING))
	f.ProtoReflect().SetUnknown(b)
	got := parse(t, descriptortest.Encode(t, files)).Message("p.M").Field(0)
	if got.Kind() != protoreflect.StringKind || !got.Repeated() {
		t.Errorf("field a is a %s, repeated %t, want a repeated string", got.Kind(), got.Repeated())
	}
}

func TestFieldsMayHaveTheNumbersOfProtobufItself(t *testing.T) {
	set := descriptortest.Parse(t, descriptortest.Text(`syntax = "proto3"; package p; message M { int32 a = 19000; int32 b = 19999; int32 c = 536870911; }`))
	for _, n := range []int32{19000, 19999, 536870911} {
		if f := set.Message("p.M").ByNumber(n); f == nil || f.Number() != n {
			t.Errorf("ByNumber(%d) = %v, want the field", n, f)
		}
	}
}

func TestWellKnownTypesAreClassified(t *testing.T) {
	set := parse(t, descriptortest.Compile(t, schema()...))
	for name, want := range map[string]descriptor.WellKnown{
		"google.protobuf.Any": descriptor.Any, "google.protobuf.Timestamp": descriptor.Timestamp,
		"google.protobuf.Duration": descriptor.Duration, "google.protobuf.FieldMask": descriptor.FieldMask,
		"google.protobuf.Struct": descriptor.Struct, "google.protobuf.Value": descriptor.Value,
		"google.protobuf.ListValue": descriptor.ListValue, "google.protobuf.Empty": descriptor.NotWellKnown,
		"google.protobuf.DoubleValue": descriptor.Wrapper, "google.protobuf.FloatValue": descriptor.Wrapper,
		"google.protobuf.Int64Value": descriptor.Wrapper, "google.protobuf.UInt64Value": descriptor.Wrapper,
		"google.protobuf.Int32Value": descriptor.Wrapper, "google.protobuf.UInt32Value": descriptor.Wrapper,
		"google.protobuf.BoolValue": descriptor.Wrapper, "google.protobuf.StringValue": descriptor.Wrapper,
		"google.protobuf.BytesValue": descriptor.Wrapper, "google.api.HttpBody": descriptor.HTTPBody,
		"test.three.Everything": descriptor.NotWellKnown,
	} {
		if got := set.Message(name).WellKnown(); got != want {
			t.Errorf("%s is %v, want %v", name, got, want)
		}
	}
	if !set.Enum("google.protobuf.NullValue").Null() || set.Enum("test.three.Level").Null() {
		t.Error("NullValue is not the one enum that is JSON null")
	}
}

func TestSetKeepsNothingOfItsInput(t *testing.T) {
	data := descriptortest.Compile(t, schema()...)
	set := parse(t, data)
	clear(data)
	linked, err := protodesc.NewFiles(descriptortest.Files(t, schema()...))
	if err != nil {
		t.Fatal(err)
	}
	checkSame(t, set, linked)
}

func TestSetIsSafeForConcurrentUse(t *testing.T) {
	set := parse(t, descriptortest.Compile(t, schema()...))
	var wg sync.WaitGroup
	for range 8 {
		wg.Go(func() {
			for m := range set.Methods() {
				for f := range m.Input().Fields() {
					if m.Input().ByJSON([]byte(f.JSONName())) != f || m.Input().ByNumber(f.Number()) != f {
						t.Errorf("field %s is not found", f.Name())
					}
				}
			}
		})
	}
	wg.Wait()
}

func TestLookupsAllocateNothing(t *testing.T) {
	set := parse(t, descriptortest.Compile(t, schema()...))
	m := set.Message("test.three.Everything")
	e := set.Enum("test.three.Level")
	name, value := []byte("otherName"), []byte("HIGH")
	if n := testing.AllocsPerRun(100, func() {
		if m.ByJSON(name) == nil || m.ByNumber(40) == nil || set.MethodAt("/test.three.Things/Get") == nil {
			t.Error("a lookup fails")
		}
		if _, ok := e.ValueNumber(value); !ok {
			t.Error("the lookup of a value fails")
		}
	}); n != 0 {
		t.Errorf("the lookups allocate %v times", n)
	}
}
