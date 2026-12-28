// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package testrun

import (
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"math/big"
	"regexp"
	"strconv"
	"strings"

	"google.golang.org/protobuf/encoding/protojson"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/reflect/protodesc"
	"google.golang.org/protobuf/reflect/protoreflect"
	"google.golang.org/protobuf/reflect/protoregistry"
	"google.golang.org/protobuf/types/descriptorpb"
	"google.golang.org/protobuf/types/dynamicpb"
)

// descriptorSet is a protobuf FileDescriptorSet: the methods of its services
// and the types of their messages.
type descriptorSet struct {
	files *protoregistry.Files
	types *dynamicpb.Types
}

// parseDescriptors reads b, a binary FileDescriptorSet. The text of its error
// completes a sentence that starts with the set.
func parseDescriptors(b []byte) (*descriptorSet, error) {
	var set descriptorpb.FileDescriptorSet
	if err := proto.Unmarshal(b, &set); err != nil {
		return nil, errors.New("is no binary FileDescriptorSet: " + protoText(err))
	}
	if len(set.GetFile()) == 0 {
		return nil, errors.New("is a FileDescriptorSet without a file")
	}
	held := make(map[string]bool, len(set.GetFile()))
	for _, f := range set.GetFile() {
		held[f.GetName()] = true
	}
	for _, f := range set.GetFile() {
		for _, name := range f.GetDependency() {
			if !held[name] {
				return nil, fmt.Errorf("lacks %s, which %s imports: write it with its imports, as protoc --include_imports does", name, f.GetName())
			}
		}
	}
	files, err := protodesc.NewFiles(&set)
	if err != nil {
		return nil, errors.New("is an invalid FileDescriptorSet: " + protoText(err))
	}
	return &descriptorSet{files: files, types: dynamicpb.NewTypes(files)}, nil
}

// method returns the method of path, /<package>.<Service>/<Method>, and false
// for one that no service of the set has.
func (s *descriptorSet) method(path string) (*method, bool) {
	name := strings.ReplaceAll(strings.TrimPrefix(path, "/"), "/", ".")
	d, err := s.files.FindDescriptorByName(protoreflect.FullName(name))
	if err != nil {
		return nil, false
	}
	desc, ok := d.(protoreflect.MethodDescriptor)
	if !ok {
		return nil, false
	}
	return &method{desc: desc, types: s.types}, true
}

// pinnedSet is the descriptor set that an Upstream of the Bundle pins, or why
// the case runner cannot read it.
type pinnedSet struct {
	upstream string
	set      *descriptorSet
	err      error
}

// lookup returns the method of the case: from the descriptor set that it
// names, else from the first one of pinned that has it.
func (p *prepared) lookup(pinned []pinnedSet) (*method, error) {
	if f := p.req.descriptors; f != nil {
		b, err := f.read()
		if err != nil {
			return nil, err
		}
		set, err := parseDescriptors(b)
		if err != nil {
			return nil, fmt.Errorf("%s %w", f.text, err)
		}
		m, ok := set.method(p.req.path)
		if !ok {
			return nil, fmt.Errorf("%s has no method %s", f.text, p.req.path)
		}
		return m, nil
	}
	var unread strings.Builder
	for _, s := range pinned {
		if s.err != nil {
			_, _ = fmt.Fprintf(&unread, "; that of Upstream %s: %v", s.upstream, s.err)
			continue
		}
		if m, ok := s.set.method(p.req.path); ok {
			return m, nil
		}
	}
	return nil, fmt.Errorf("no set that an Upstream of the Bundle pins has the method %s%s", p.req.path, unread.String())
}

// method is a gRPC method, with the types of the set that describes it.
type method struct {
	desc  protoreflect.MethodDescriptor
	types *dynamicpb.Types
}

// encode returns the wire form of v, a message that the method takes, in the
// JSON form of Protocol Buffers. The text of its error, as that of expect and
// of receive, completes a sentence that starts with the message.
func (m *method) encode(v any) ([]byte, error) {
	msg, err := m.fromJSON(m.desc.Input(), v, false)
	if err != nil {
		return nil, err
	}
	return proto.MarshalOptions{Deterministic: true}.Marshal(msg.Interface())
}

// expect returns v, which names some fields of a message that the method
// returns, in the same JSON form.
func (m *method) expect(v any) (protoreflect.Message, error) {
	return m.fromJSON(m.desc.Output(), v, true)
}

// receive returns the message that the method returned as b.
func (m *method) receive(b []byte) (protoreflect.Message, error) {
	msg := dynamicpb.NewMessage(m.desc.Output())
	if err := (proto.UnmarshalOptions{AllowPartial: true, Resolver: m.types}).Unmarshal(b, msg); err != nil {
		return nil, fmt.Errorf("is no %s: %s", m.desc.Output().FullName(), protoText(err))
	}
	return msg, nil
}

// fromJSON returns v as a message of md; partial lets it lack fields that md
// requires.
func (m *method) fromJSON(md protoreflect.MessageDescriptor, v any, partial bool) (protoreflect.Message, error) {
	b, err := encodeJSON(v)
	if err != nil {
		return nil, fmt.Errorf("is no JSON: %w", err)
	}
	msg := dynamicpb.NewMessage(md)
	if err := (protojson.UnmarshalOptions{AllowPartial: partial, Resolver: m.types}).Unmarshal(b, msg); err != nil {
		return nil, fmt.Errorf("is no %s: %s", md.FullName(), protoText(err))
	}
	return msg, nil
}

// protoText returns err without the prefix of the protobuf module, which
// varies its spaces on purpose, and without the position in a JSON text that
// no file holds.
func protoText(err error) string {
	text := strings.TrimPrefix(strings.ReplaceAll(err.Error(), "\u00a0", " "), "proto: ")
	return regexp.MustCompile(`^(syntax error )?\(line \d+:\d+\): `).ReplaceAllString(text, "")
}

// form returns msg in the JSON form of Protocol Buffers, cut down to what
// want, another message in that form, names in it; a want that is no object
// names nothing, and msg comes whole. The forms of an expected message and of
// one that came back, both cut down by the expected one, are alike whatever
// spelling the case file has: a field has its JSON name, every integer is a
// number, an enum value has its name, a field that msg leaves out has its
// default value, and one that is unset is null.
func (m *method) form(want any, msg protoreflect.Message) any {
	switch name := msg.Descriptor().FullName(); {
	case name == typeAny:
		return m.inAny(want, msg)
	case isWrapper(name):
		fd := msg.Descriptor().Fields().ByName("value")
		return m.value(want, fd, msg.Get(fd))
	case hasOwnForm(name):
		return m.ownForm(msg)
	default:
		return m.members(want, msg)
	}
}

// members returns the fields of msg that want names, in their JSON form, or
// those that msg holds when want names none.
func (m *method) members(want any, msg protoreflect.Message) map[string]any {
	names, ok := want.(map[string]any)
	out := make(map[string]any, len(names))
	if !ok {
		msg.Range(func(fd protoreflect.FieldDescriptor, v protoreflect.Value) bool {
			out[fd.JSONName()] = m.member(nil, fd, v)
			return true
		})
		return out
	}
	for name, w := range names {
		fd := m.field(msg.Descriptor(), name)
		switch {
		case fd == nil:
			// The message in an Any is of another type than expected.
		case !msg.Has(fd) && (w == nil || fd.HasPresence()):
			out[fd.JSONName()] = nil
		default:
			out[fd.JSONName()] = m.member(w, fd, msg.Get(fd))
		}
	}
	return out
}

// field returns the field of md that the JSON form calls name: by its JSON
// name, its name in the .proto file or, for an extension, [<full name>]; nil
// for none.
func (m *method) field(md protoreflect.MessageDescriptor, name string) protoreflect.FieldDescriptor {
	if ext, ok := strings.CutPrefix(name, "["); ok {
		xt, err := m.types.FindExtensionByName(protoreflect.FullName(strings.TrimSuffix(ext, "]")))
		if err != nil || xt.TypeDescriptor().ContainingMessage().FullName() != md.FullName() {
			return nil
		}
		return xt.TypeDescriptor()
	}
	if fd := md.Fields().ByJSONName(name); fd != nil {
		return fd
	}
	return md.Fields().ByTextName(name)
}

// member returns the JSON form of v, all that the field fd holds, cut down to
// want.
func (m *method) member(want any, fd protoreflect.FieldDescriptor, v protoreflect.Value) any {
	switch {
	case fd.IsList():
		elems, ok := want.([]any)
		out := make([]any, v.List().Len())
		if ok && len(elems) != len(out) {
			// Their number alone is compared.
			return out
		}
		for i := range out {
			var w any
			if ok {
				w = elems[i]
			}
			out[i] = m.value(w, fd, v.List().Get(i))
		}
		return out
	case fd.IsMap():
		entries, ok := want.(map[string]any)
		if ok {
			entries = entriesOf(entries, fd.MapKey())
		}
		out := make(map[string]any, len(entries))
		v.Map().Range(func(k protoreflect.MapKey, v protoreflect.Value) bool {
			if w, named := entries[k.String()]; named || !ok {
				out[k.String()] = m.value(w, fd.MapValue(), v)
			}
			return true
		})
		return out
	default:
		return m.value(want, fd, v)
	}
}

// entriesOf returns entries, those of a map field in its JSON form, each under
// the text of its key, which an integer key has one of.
func entriesOf(entries map[string]any, key protoreflect.FieldDescriptor) map[string]any {
	if key.Kind() == protoreflect.StringKind {
		return entries
	}
	out := make(map[string]any, len(entries))
	for name, v := range entries {
		if n, ok := new(big.Int).SetString(name, 10); ok {
			name = n.String()
		}
		out[name] = v
	}
	return out
}

// value returns the JSON form of v, one value of the field fd, cut down to
// want when it is a message.
func (m *method) value(want any, fd protoreflect.FieldDescriptor, v protoreflect.Value) any {
	switch fd.Kind() {
	case protoreflect.MessageKind, protoreflect.GroupKind:
		return m.form(want, v.Message())
	case protoreflect.BoolKind:
		return v.Bool()
	case protoreflect.StringKind:
		return v.String()
	case protoreflect.BytesKind:
		return octets(v.Bytes())
	case protoreflect.EnumKind:
		if fd.Enum().FullName() == "google.protobuf.NullValue" {
			return nil
		}
		if known := fd.Enum().Values().ByNumber(v.Enum()); known != nil {
			return string(known.Name())
		}
		return json.Number(strconv.Itoa(int(v.Enum())))
	case protoreflect.FloatKind:
		return float(v.Float(), float32(v.Float()))
	case protoreflect.DoubleKind:
		return float(v.Float(), v.Float())
	default:
		// The integers.
		return json.Number(v.String())
	}
}

// float returns the JSON form of v: number, which is v in its own size, or the
// name of a value that no JSON number has.
func float(v float64, number any) any {
	switch {
	case math.IsNaN(v):
		return "NaN"
	case math.IsInf(v, 1):
		return "Infinity"
	case math.IsInf(v, -1):
		return "-Infinity"
	}
	b, _ := json.Marshal(number)
	return json.Number(b)
}

// typeAny is the message type that holds a message of any type.
const typeAny = "google.protobuf.Any"

// isWrapper reports a well-known message type whose JSON form is that of its
// one field, value.
func isWrapper(name protoreflect.FullName) bool {
	switch name {
	case "google.protobuf.BoolValue", "google.protobuf.StringValue", "google.protobuf.BytesValue",
		"google.protobuf.Int32Value", "google.protobuf.Int64Value", "google.protobuf.UInt32Value", "google.protobuf.UInt64Value",
		"google.protobuf.FloatValue", "google.protobuf.DoubleValue":
		return true
	default:
		return false
	}
}

// hasOwnForm reports a well-known message type whose JSON form is no object
// of its fields: in an Any it is the member value.
func hasOwnForm(name protoreflect.FullName) bool {
	switch name {
	case typeAny, "google.protobuf.Empty", "google.protobuf.Timestamp", "google.protobuf.Duration", "google.protobuf.FieldMask",
		"google.protobuf.Struct", "google.protobuf.ListValue", "google.protobuf.Value":
		return true
	default:
		return isWrapper(name)
	}
}

// ownForm returns the JSON form of msg, of a well-known type. One that has
// none, such as a Timestamp past the year 9999, shows as the reason.
func (m *method) ownForm(msg protoreflect.Message) any {
	b, err := protojson.MarshalOptions{AllowPartial: true, Resolver: m.types}.Marshal(msg.Interface())
	if err != nil {
		return protoText(err)
	}
	v, _ := oneJSON(b)
	return v
}

// inAny returns the JSON form of msg, a google.protobuf.Any, cut down to want:
// its @type and the fields of the message in it, or, for a well-known type
// with a form of its own, that form as value. A want that is no object gets
// the @type alone, however deep one Any holds another.
func (m *method) inAny(want any, msg protoreflect.Message) any {
	fields := msg.Descriptor().Fields()
	url := msg.Get(fields.ByName("type_url")).String()
	names, ok := want.(map[string]any)
	if !ok {
		return map[string]any{"@type": url}
	}
	out := map[string]any{}
	if mt, err := m.types.FindMessageByURL(url); err == nil {
		inner := mt.New()
		err = proto.UnmarshalOptions{AllowPartial: true, Resolver: m.types}.Unmarshal(msg.Get(fields.ByName("value")).Bytes(), inner.Interface())
		value, stated := names["value"]
		switch {
		case err != nil:
		case !hasOwnForm(mt.Descriptor().FullName()):
			out = m.members(want, inner)
		case stated:
			out["value"] = m.form(value, inner)
		}
	}
	if _, stated := names["@type"]; stated {
		out["@type"] = url
	}
	return out
}
