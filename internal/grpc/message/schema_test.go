// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package message_test

import (
	"math/rand/v2"
	"testing"

	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/reflect/protodesc"
	"google.golang.org/protobuf/reflect/protoreflect"
	"google.golang.org/protobuf/types/dynamicpb"

	"github.com/ravindu-rev/ruralz/internal/grpc/descriptor"
	"github.com/ravindu-rev/ruralz/internal/grpc/descriptor/descriptortest"
	"github.com/ravindu-rev/ruralz/internal/grpc/message"
)

// noLimit is a limit that no test reaches.
const noLimit = 64 << 20

// sources are the message types of the tests: every kind of a field in every
// position, every well-known type, and the features that only proto2 and
// editions have.
func sources() []descriptortest.Source {
	return []descriptortest.Source{
		{Name: "three.proto", Text: `
			syntax = "proto3";
			package t;
			import "google/api/httpbody.proto";
			import "google/protobuf/any.proto";
			import "google/protobuf/duration.proto";
			import "google/protobuf/empty.proto";
			import "google/protobuf/field_mask.proto";
			import "google/protobuf/struct.proto";
			import "google/protobuf/timestamp.proto";
			import "google/protobuf/wrappers.proto";
			enum Color {
				option allow_alias = true;
				COLOR_UNSPECIFIED = 0;
				RED = 1;
				BLUE = 2;
				NAVY = 2;
				MINUS = -1;
			}
			message Scalars {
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
				string renamed = 17 [json_name = "other-name"];
			}
			message Optionals {
				optional double f_double = 1;
				optional float f_float = 2;
				optional int32 f_int32 = 3;
				optional int64 f_int64 = 4;
				optional uint32 f_uint32 = 5;
				optional uint64 f_uint64 = 6;
				optional sint32 f_sint32 = 7;
				optional sint64 f_sint64 = 8;
				optional fixed32 f_fixed32 = 9;
				optional fixed64 f_fixed64 = 10;
				optional sfixed32 f_sfixed32 = 11;
				optional sfixed64 f_sfixed64 = 12;
				optional bool f_bool = 13;
				optional string f_string = 14;
				optional bytes f_bytes = 15;
				optional Color f_color = 16;
				optional google.protobuf.NullValue f_null = 17;
				optional google.protobuf.Value f_value = 18;
			}
			message Lists {
				repeated double f_double = 1;
				repeated float f_float = 2;
				repeated int32 f_int32 = 3;
				repeated int64 f_int64 = 4;
				repeated uint32 f_uint32 = 5;
				repeated uint64 f_uint64 = 6;
				repeated sint32 f_sint32 = 7;
				repeated sint64 f_sint64 = 8;
				repeated fixed32 f_fixed32 = 9;
				repeated fixed64 f_fixed64 = 10;
				repeated sfixed32 f_sfixed32 = 11;
				repeated sfixed64 f_sfixed64 = 12;
				repeated bool f_bool = 13;
				repeated string f_string = 14;
				repeated bytes f_bytes = 15;
				repeated Color f_color = 16;
				repeated int32 loose = 17 [packed = false];
				repeated Tree f_tree = 18;
				repeated google.protobuf.Timestamp f_time = 19;
				repeated google.protobuf.Value f_value = 20;
				repeated google.protobuf.NullValue f_null = 21;
				repeated google.protobuf.Any f_any = 22;
				repeated google.protobuf.StringValue f_wrapped = 23;
				repeated google.protobuf.ListValue f_lists = 24;
			}
			message Maps {
				map<string, string> f_string = 1;
				map<int32, int32> f_int32 = 2;
				map<int64, int64> f_int64 = 3;
				map<uint32, uint32> f_uint32 = 4;
				map<uint64, uint64> f_uint64 = 5;
				map<sint32, sint32> f_sint32 = 6;
				map<sint64, sint64> f_sint64 = 7;
				map<fixed32, fixed32> f_fixed32 = 8;
				map<fixed64, fixed64> f_fixed64 = 9;
				map<sfixed32, sfixed32> f_sfixed32 = 10;
				map<sfixed64, sfixed64> f_sfixed64 = 11;
				map<bool, bool> f_bool = 12;
				map<string, bytes> f_bytes = 13;
				map<string, Color> f_color = 14;
				map<string, Tree> f_tree = 15;
				map<string, google.protobuf.Timestamp> f_time = 16;
				map<string, google.protobuf.Value> f_value = 17;
				map<string, double> f_double = 18;
				map<string, float> f_float = 19;
				map<string, google.protobuf.NullValue> f_null = 20;
				map<string, google.protobuf.Any> f_any = 21;
			}
			message Tree {
				string name = 1;
				int64 size = 2;
				Tree left = 3;
				Tree right = 4;
				repeated Tree nodes = 5;
				map<string, Tree> named = 6;
			}
			message Known {
				google.protobuf.Any any = 1;
				google.protobuf.Timestamp time = 2;
				google.protobuf.Duration span = 3;
				google.protobuf.FieldMask mask = 4;
				google.protobuf.Struct object = 5;
				google.protobuf.Value value = 6;
				google.protobuf.ListValue list = 7;
				google.protobuf.NullValue null = 8;
				google.protobuf.Empty empty = 9;
				google.protobuf.DoubleValue w_double = 10;
				google.protobuf.FloatValue w_float = 11;
				google.protobuf.Int64Value w_int64 = 12;
				google.protobuf.UInt64Value w_uint64 = 13;
				google.protobuf.Int32Value w_int32 = 14;
				google.protobuf.UInt32Value w_uint32 = 15;
				google.protobuf.BoolValue w_bool = 16;
				google.protobuf.StringValue w_string = 17;
				google.protobuf.BytesValue w_bytes = 18;
				google.api.HttpBody body = 19;
			}
			message Choice {
				oneof kind {
					string text = 1;
					int32 number = 2;
					Tree tree = 3;
					google.protobuf.NullValue nothing = 4;
					google.protobuf.Value anything = 5;
					Color color = 6;
					bytes data = 7;
				}
				string other = 8;
				oneof more {
					string first = 9;
					string second = 10;
				}
			}
			message Answer {
				oneof kind {
					google.api.HttpBody raw = 1;
					string text = 2;
				}
			}`},
		{Name: "odd.proto", Text: `
			syntax = "proto2";
			package t;
			message Odd {
				optional string dotted = 1 [json_name = "a.b"];
				optional string bracket = 2 [json_name = "[c"];
				optional string hidden = 3 [json_name = "d.e"];
				optional string other = 4 [json_name = "hidden"];
				optional Odd inner = 6;
			}`},
		{Name: "two.proto", Text: `
			syntax = "proto2";
			package t.two;
			import "google/protobuf/any.proto";
			enum Closed {
				ZERO = 0;
				FIVE = 5;
			}
			message Old {
				required string id = 1;
				optional int32 size = 2;
				optional group Box = 3 {
					optional string label = 1;
					optional Old inner = 2;
				}
				repeated group Item = 4 {
					optional int32 n = 1;
				}
				repeated int32 loose = 5;
				repeated int32 tight = 6 [packed = true];
				optional Closed closed = 7;
				map<string, Closed> by_name = 8;
				repeated Closed closeds = 9;
				extensions 100 to 199;
			}
			message Needs {
				optional Old old = 1;
				repeated Old olds = 2;
				map<string, Old> by_name = 3;
			}
			message Holder {
				optional google.protobuf.Any any = 1;
				optional Old old = 2;
				repeated google.protobuf.Any anys = 3;
			}
			extend Old {
				optional string note = 100;
				repeated int64 marks = 101;
				optional Old sub = 102;
			}`},
		{Name: "edition.proto", Text: `
			edition = "2023";
			package t.edition;
			enum Open { OPEN_ZERO = 0; OPEN_ONE = 1; }
			enum Shut { option features.enum_type = CLOSED; SHUT_ZERO = 0; SHUT_THREE = 3; }
			message Mixed {
				string explicit = 1;
				string implicit = 2 [features.field_presence = IMPLICIT];
				string needed = 3 [features.field_presence = LEGACY_REQUIRED];
				Mixed delimited = 4 [features.message_encoding = DELIMITED];
				repeated Mixed delimiteds = 5 [features.message_encoding = DELIMITED];
				repeated int32 loose = 6 [features.repeated_field_encoding = EXPANDED];
				repeated int32 tight = 7;
				Open open = 8;
				Shut shut = 9;
				map<int32, Shut> shuts = 10;
			}`},
	}
}

// schema is the set of the tests with its codec, and the same types as the
// protobuf library knows them, which is the oracle of the tests.
type schema struct {
	set   *descriptor.Set
	codec *message.Codec
	files types
}

// newSchema builds the schema.
func newSchema(tb testing.TB) *schema {
	tb.Helper()
	return schemaOf(tb, sources()...)
}

// randomSchema returns a schema of message types at random, which seed names.
func randomSchema(tb testing.TB, seed uint64) *schema {
	tb.Helper()
	return schemaOf(tb, descriptortest.Random(rand.New(rand.NewPCG(seed, 1)))) //nolint:gosec // G404: a fixed seed, no secret.
}

// schemaOf builds a schema of sources.
func schemaOf(tb testing.TB, sources ...descriptortest.Source) *schema {
	tb.Helper()
	files := descriptortest.Files(tb, sources...)
	set, err := descriptor.Parse(tb.Context(), descriptortest.Encode(tb, files), descriptor.Limits{})
	if err != nil {
		tb.Fatal(err)
	}
	reg, err := protodesc.NewFiles(files)
	if err != nil {
		tb.Fatal(err)
	}
	return &schema{set: set, codec: message.NewCodec(set), files: types{dynamicpb.NewTypes(reg)}}
}

// types finds the extensions of the schema too, which dynamicpb finds only by
// name.
type types struct{ *dynamicpb.Types }

// message returns a type of the set.
func (s *schema) message(tb testing.TB, name string) *descriptor.Message {
	tb.Helper()
	m := s.set.Message(name)
	if m == nil {
		tb.Fatalf("the set has no message %s", name)
	}
	return m
}

// oracle returns an empty message of the protobuf library.
func (s *schema) oracle(tb testing.TB, name string) *dynamicpb.Message {
	tb.Helper()
	mt, err := s.files.FindMessageByName(protoreflect.FullName(name))
	if err != nil {
		tb.Fatal(err)
	}
	m, ok := mt.New().Interface().(*dynamicpb.Message)
	if !ok {
		tb.Fatalf("message %s is a %T", name, mt.New().Interface())
	}
	return m
}

// unmarshal reads data as the oracle does.
func (s *schema) unmarshal(tb testing.TB, name string, data []byte) *dynamicpb.Message {
	tb.Helper()
	m := s.oracle(tb, name)
	if err := (proto.UnmarshalOptions{Resolver: s.files, AllowPartial: true}).Unmarshal(data, m); err != nil {
		tb.Fatalf("the message %x is not valid: %v", data, err)
	}
	return m
}

// json returns the JSON form of data.
func (s *schema) json(tb testing.TB, name string, data []byte) string {
	tb.Helper()
	text, err := s.codec.AppendJSON(nil, s.message(tb, name), data, noLimit)
	if err != nil {
		tb.Fatalf("AppendJSON(%s, %x) = %v", name, data, err)
	}
	return string(text)
}

// wire returns the message whose JSON form is text.
func (s *schema) wire(tb testing.TB, name, text string) []byte {
	tb.Helper()
	data, err := s.codec.AppendWire(nil, s.message(tb, name), []byte(text), noLimit, message.Refuse)
	if err != nil {
		tb.Fatalf("AppendWire(%s, %s) = %v", name, text, err)
	}
	return data
}
