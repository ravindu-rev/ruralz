// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package transcode

import (
	"slices"

	"google.golang.org/protobuf/encoding/protowire"
	"google.golang.org/protobuf/reflect/protoreflect"
)

// statusTypes returns the encoded FileDescriptorSet of google.rpc.Status and of
// the messages that it holds as its details by the conventions of gRPC, so that
// they have their JSON form whatever set an Upstream pins
// (https://github.com/googleapis/googleapis/blob/master/google/rpc/status.proto,
// https://github.com/googleapis/googleapis/blob/master/google/rpc/error_details.proto).
func statusTypes() []byte {
	const (
		text    = uint64(protoreflect.StringKind)
		bytes   = uint64(protoreflect.BytesKind)
		int32s  = uint64(protoreflect.Int32Kind)
		int64s  = uint64(protoreflect.Int64Kind)
		anyType = ".google.protobuf.Any"
		seconds = ".google.protobuf.Duration"
	)
	return slices.Concat(
		file("google/protobuf/any.proto", "google.protobuf", nil,
			messageType("Any", scalar("type_url", 1, text), scalar("value", 2, bytes))),
		file("google/protobuf/duration.proto", "google.protobuf", nil,
			messageType("Duration", scalar("seconds", 1, int64s), scalar("nanos", 2, int32s))),
		file("google/protobuf/empty.proto", "google.protobuf", nil, messageType("Empty")),
		file("google/rpc/status.proto", "google.rpc", []string{"google/protobuf/any.proto"},
			messageType("Status", scalar("code", 1, int32s), scalar("message", 2, text), list("details", 3, anyType))),
		file("google/rpc/error_details.proto", "google.rpc", []string{"google/protobuf/duration.proto"},
			messageType("ErrorInfo", scalar("reason", 1, text), scalar("domain", 2, text),
				textMap("metadata", 3, ".google.rpc.ErrorInfo.", "MetadataEntry")),
			messageType("RetryInfo", single("retry_delay", 1, seconds)),
			messageType("DebugInfo", repeatedText("stack_entries", 1), scalar("detail", 2, text)),
			messageType("QuotaFailure", list("violations", 1, ".google.rpc.QuotaFailure.Violation"),
				nested(messageType("Violation", scalar("subject", 1, text), scalar("description", 2, text),
					scalar("api_service", 3, text), scalar("quota_metric", 4, text), scalar("quota_id", 5, text),
					textMap("quota_dimensions", 6, ".google.rpc.QuotaFailure.Violation.", "QuotaDimensionsEntry"),
					scalar("quota_value", 7, int64s), optional("future_quota_value", 8, int64s)))),
			messageType("PreconditionFailure", list("violations", 1, ".google.rpc.PreconditionFailure.Violation"),
				nested(messageType("Violation", scalar("type", 1, text), scalar("subject", 2, text), scalar("description", 3, text)))),
			messageType("BadRequest", list("field_violations", 1, ".google.rpc.BadRequest.FieldViolation"),
				nested(messageType("FieldViolation", scalar("field", 1, text), scalar("description", 2, text),
					scalar("reason", 3, text), single("localized_message", 4, ".google.rpc.LocalizedMessage")))),
			messageType("RequestInfo", scalar("request_id", 1, text), scalar("serving_data", 2, text)),
			messageType("ResourceInfo", scalar("resource_type", 1, text), scalar("resource_name", 2, text),
				scalar("owner", 3, text), scalar("description", 4, text)),
			messageType("Help", list("links", 1, ".google.rpc.Help.Link"),
				nested(messageType("Link", scalar("description", 1, text), scalar("url", 2, text)))),
			messageType("LocalizedMessage", scalar("locale", 1, text), scalar("message", 2, text))))
}

// The functions below return the fields of descriptor.proto, encoded
// (https://github.com/protocolbuffers/protobuf/blob/main/src/google/protobuf/descriptor.proto).

// inside returns field n that holds content.
func inside(n protowire.Number, content ...[]byte) []byte {
	return protowire.AppendBytes(protowire.AppendTag(nil, n, protowire.BytesType), slices.Concat(content...))
}

// number returns field n that holds v.
func number(n protowire.Number, v uint64) []byte {
	return protowire.AppendVarint(protowire.AppendTag(nil, n, protowire.VarintType), v)
}

// file returns a file of a FileDescriptorSet.
func file(name, pkg string, imports []string, messages ...[]byte) []byte {
	content := slices.Concat(inside(1, []byte(name)), inside(2, []byte(pkg)), inside(12, []byte("proto3")))
	for _, i := range imports {
		content = append(content, inside(3, []byte(i))...)
	}
	for _, m := range messages {
		content = append(content, inside(4, m)...)
	}
	return inside(1, content)
}

// messageType returns a message type.
func messageType(name string, parts ...[]byte) []byte {
	return append(inside(1, []byte(name)), slices.Concat(parts...)...)
}

// nested returns the part of a message type that declares another one.
func nested(m []byte) []byte { return inside(3, m) }

// The labels of a field.
const (
	singular = 1
	repeated = 3
)

// field returns the part of a message type that declares a field, whose kind is
// the number of a protoreflect.Kind.
func field(name string, n, label, kind uint64, more ...[]byte) []byte {
	return inside(2, inside(1, []byte(name)), number(3, n), number(4, label), number(5, kind), slices.Concat(more...))
}

// scalar declares a field without presence.
func scalar(name string, n, kind uint64) []byte {
	return field(name, n, singular, kind)
}

// optional declares a scalar with presence, in the oneof that stands for it.
// The type has no other one.
func optional(name string, n, kind uint64) []byte {
	return append(field(name, n, singular, kind, number(9, 0), number(17, 1)), inside(8, inside(1, []byte("_"+name)))...)
}

// repeatedText declares a list of strings.
func repeatedText(name string, n uint64) []byte {
	return field(name, n, repeated, uint64(protoreflect.StringKind))
}

// single declares a message.
func single(name string, n uint64, typ string) []byte {
	return field(name, n, singular, uint64(protoreflect.MessageKind), inside(6, []byte(typ)))
}

// list declares a list of messages.
func list(name string, n uint64, typ string) []byte {
	return field(name, n, repeated, uint64(protoreflect.MessageKind), inside(6, []byte(typ)))
}

// textMap declares a map of strings, whose entries are the type entry inside
// the type that scope names.
func textMap(name string, n uint64, scope, entry string) []byte {
	const text = uint64(protoreflect.StringKind)
	mapEntry := inside(7, number(7, 1))
	return append(list(name, n, scope+entry), nested(messageType(entry, scalar("key", 1, text), scalar("value", 2, text), mapEntry))...)
}
