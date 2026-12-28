// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package descriptor

import (
	"strconv"

	"google.golang.org/protobuf/reflect/protoreflect"
)

// WellKnown is a message type that has a JSON form of its own
// (https://protobuf.dev/programming-guides/json/), or that transcoding
// treats apart.
type WellKnown uint8

// The well-known types. google.protobuf.Empty is an ordinary message without
// fields.
const (
	// NotWellKnown is every other message type.
	NotWellKnown WellKnown = iota
	// Any is google.protobuf.Any.
	Any
	// Timestamp is google.protobuf.Timestamp.
	Timestamp
	// Duration is google.protobuf.Duration.
	Duration
	// FieldMask is google.protobuf.FieldMask.
	FieldMask
	// Struct is google.protobuf.Struct.
	Struct
	// Value is google.protobuf.Value.
	Value
	// ListValue is google.protobuf.ListValue.
	ListValue
	// Wrapper is one of the wrappers of a scalar, such as
	// google.protobuf.StringValue.
	Wrapper
	// HTTPBody is google.api.HttpBody. Its JSON form is that of any message;
	// transcoding takes and gives its content as it is.
	HTTPBody
)

// String returns the name of the type.
func (w WellKnown) String() string {
	switch w {
	case NotWellKnown:
		return "message"
	case Any:
		return "google.protobuf.Any"
	case Timestamp:
		return "google.protobuf.Timestamp"
	case Duration:
		return "google.protobuf.Duration"
	case FieldMask:
		return "google.protobuf.FieldMask"
	case Struct:
		return "google.protobuf.Struct"
	case Value:
		return "google.protobuf.Value"
	case ListValue:
		return "google.protobuf.ListValue"
	case Wrapper:
		return "wrapper"
	case HTTPBody:
		return "google.api.HttpBody"
	default:
		return "type " + strconv.Itoa(int(w))
	}
}

// nullValue is the full name of the enum whose value is JSON null.
const nullValue = "google.protobuf.NullValue"

// member is a field a well-known type must declare.
type member struct {
	number   int32
	kind     protoreflect.Kind
	repeated bool
	// typ is the full name of a message or enum type, or "".
	typ string
}

// wellKnown returns the well-known type of a full name and the fields its
// JSON form reads.
func wellKnown(name string) (WellKnown, []member) {
	switch name {
	case "google.protobuf.Any":
		return Any, []member{{number: 1, kind: protoreflect.StringKind}, {number: 2, kind: protoreflect.BytesKind}}
	case "google.protobuf.Timestamp":
		return Timestamp, []member{{number: 1, kind: protoreflect.Int64Kind}, {number: 2, kind: protoreflect.Int32Kind}}
	case "google.protobuf.Duration":
		return Duration, []member{{number: 1, kind: protoreflect.Int64Kind}, {number: 2, kind: protoreflect.Int32Kind}}
	case "google.protobuf.FieldMask":
		return FieldMask, []member{{number: 1, kind: protoreflect.StringKind, repeated: true}}
	case "google.protobuf.Struct":
		return Struct, []member{{number: 1, kind: protoreflect.MessageKind, repeated: true}}
	case "google.protobuf.Value":
		return Value, []member{
			{number: 1, kind: protoreflect.EnumKind, typ: nullValue},
			{number: 2, kind: protoreflect.DoubleKind},
			{number: 3, kind: protoreflect.StringKind},
			{number: 4, kind: protoreflect.BoolKind},
			{number: 5, kind: protoreflect.MessageKind, typ: "google.protobuf.Struct"},
			{number: 6, kind: protoreflect.MessageKind, typ: "google.protobuf.ListValue"},
		}
	case "google.protobuf.ListValue":
		return ListValue, []member{{number: 1, kind: protoreflect.MessageKind, repeated: true, typ: "google.protobuf.Value"}}
	case "google.protobuf.DoubleValue":
		return Wrapper, []member{{number: 1, kind: protoreflect.DoubleKind}}
	case "google.protobuf.FloatValue":
		return Wrapper, []member{{number: 1, kind: protoreflect.FloatKind}}
	case "google.protobuf.Int64Value":
		return Wrapper, []member{{number: 1, kind: protoreflect.Int64Kind}}
	case "google.protobuf.UInt64Value":
		return Wrapper, []member{{number: 1, kind: protoreflect.Uint64Kind}}
	case "google.protobuf.Int32Value":
		return Wrapper, []member{{number: 1, kind: protoreflect.Int32Kind}}
	case "google.protobuf.UInt32Value":
		return Wrapper, []member{{number: 1, kind: protoreflect.Uint32Kind}}
	case "google.protobuf.BoolValue":
		return Wrapper, []member{{number: 1, kind: protoreflect.BoolKind}}
	case "google.protobuf.StringValue":
		return Wrapper, []member{{number: 1, kind: protoreflect.StringKind}}
	case "google.protobuf.BytesValue":
		return Wrapper, []member{{number: 1, kind: protoreflect.BytesKind}}
	case "google.api.HttpBody":
		return HTTPBody, []member{{number: 1, kind: protoreflect.StringKind}, {number: 2, kind: protoreflect.BytesKind}}
	default:
		return NotWellKnown, nil
	}
}

// classify marks m when its name is that of a well-known type, whose fields
// must then be those of the protobuf library: the JSON form reads them by
// number.
func classify(m *Message) error {
	w, members := wellKnown(m.name)
	if w == NotWellKnown {
		return nil
	}
	for _, want := range members {
		f := m.ByNumber(want.number)
		ok := f != nil && f.kind == want.kind && f.Repeated() == want.repeated && !f.Extension()
		if ok && want.typ != "" {
			ok = (f.message != nil && f.message.name == want.typ) || (f.enum != nil && f.enum.name == want.typ)
		}
		if ok && w == Struct {
			ok = f.Map() && f.MapKey().kind == protoreflect.StringKind && f.MapValue().message != nil &&
				f.MapValue().message.name == "google.protobuf.Value"
		}
		if !ok {
			return fail(ReasonLink, "message %s declares its field %d otherwise than the protobuf library does", Quote(m.name), want.number)
		}
	}
	if w == Value {
		for i := range m.fields {
			if m.fields[i].oneof != 0 {
				return fail(ReasonLink, "message %s declares a field outside its oneof, otherwise than the protobuf library does", Quote(m.name))
			}
		}
	}
	m.wellKnown = w
	return nil
}
