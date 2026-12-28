// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package testrun

import (
	"slices"
	"strings"
	"testing"

	"google.golang.org/protobuf/encoding/protojson"
	"google.golang.org/protobuf/encoding/protowire"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/reflect/protodesc"
	"google.golang.org/protobuf/reflect/protoreflect"
	"google.golang.org/protobuf/reflect/protoregistry"
	"google.golang.org/protobuf/types/descriptorpb"
	"google.golang.org/protobuf/types/dynamicpb"
	"google.golang.org/protobuf/types/known/anypb"
	"google.golang.org/protobuf/types/known/durationpb"
	"google.golang.org/protobuf/types/known/emptypb"
	"google.golang.org/protobuf/types/known/fieldmaskpb"
	"google.golang.org/protobuf/types/known/structpb"
	"google.golang.org/protobuf/types/known/timestamppb"
	"google.golang.org/protobuf/types/known/wrapperspb"

	"github.com/ravindu-rev/ruralz/internal/grpc/descriptor"
)

// messageOf returns the message name of fields, numbered from 1 on. A field is
// "<type> <name>" as a .proto file has it, after required, repeated, optional
// or "oneof <oneof>" where it is one of those.
func messageOf(name string, fields ...string) *descriptorpb.DescriptorProto {
	m := &descriptorpb.DescriptorProto{Name: &name}
	var optional []*descriptorpb.FieldDescriptorProto
	for i, text := range fields {
		words := strings.Fields(text)
		field, kind := words[len(words)-1], words[len(words)-2]
		f := &descriptorpb.FieldDescriptorProto{Name: &field, Number: new(int32(i + 1)), Label: descriptorpb.FieldDescriptorProto_LABEL_OPTIONAL.Enum()}
		switch words[0] {
		case "required":
			f.Label = descriptorpb.FieldDescriptorProto_LABEL_REQUIRED.Enum()
		case "repeated":
			f.Label = descriptorpb.FieldDescriptorProto_LABEL_REPEATED.Enum()
		case "optional":
			f.Proto3Optional = new(true)
			optional = append(optional, f)
		case "oneof":
			at := slices.IndexFunc(m.GetOneofDecl(), func(o *descriptorpb.OneofDescriptorProto) bool { return o.GetName() == words[1] })
			if at < 0 {
				at = len(m.GetOneofDecl())
				m.OneofDecl = append(m.OneofDecl, &descriptorpb.OneofDescriptorProto{Name: &words[1]})
			}
			f.OneofIndex = new(int32(at)) //nolint:gosec // G115: an index of a few oneofs.
		}
		if entry, ok := strings.CutPrefix(kind, "map<"); ok {
			key, value, _ := strings.Cut(strings.TrimSuffix(entry, ">"), ",")
			kind = strings.ToUpper(field[:1]) + field[1:] + "Entry"
			of := messageOf(kind, key+" key", value+" value")
			of.Options = &descriptorpb.MessageOptions{MapEntry: new(true)}
			m.NestedType = append(m.NestedType, of)
			f.Label = descriptorpb.FieldDescriptorProto_LABEL_REPEATED.Enum()
		}
		if scalar, ok := descriptorpb.FieldDescriptorProto_Type_value["TYPE_"+strings.ToUpper(kind)]; ok {
			f.Type = descriptorpb.FieldDescriptorProto_Type(scalar).Enum()
		} else {
			f.TypeName = &kind
		}
		m.Field = append(m.Field, f)
	}
	for _, f := range optional {
		f.OneofIndex = new(int32(len(m.GetOneofDecl()))) //nolint:gosec // G115: a few oneofs.
		m.OneofDecl = append(m.OneofDecl, &descriptorpb.OneofDescriptorProto{Name: new("_" + f.GetName())})
	}
	return m
}

// methodOf returns the method name from in to out, of which stream names the
// streamed ones.
func methodOf(name, in, out, stream string) *descriptorpb.MethodDescriptorProto {
	return &descriptorpb.MethodDescriptorProto{
		Name: &name, InputType: &in, OutputType: &out,
		ClientStreaming: new(strings.Contains(stream, "in")), ServerStreaming: new(strings.Contains(stream, "out")),
	}
}

// shopSet returns the descriptor set of the services that the tests call,
// shop.cart.v1.CartService and the proto2 shop.legacy.v1.LegacyService, with
// its imports first, as protoc writes it.
func shopSet() *descriptorpb.FileDescriptorSet {
	cart := &descriptorpb.FileDescriptorProto{
		Name: new("shop/cart/v1/cart.proto"), Package: new("shop.cart.v1"), Syntax: new("proto3"),
		EnumType: []*descriptorpb.EnumDescriptorProto{{Name: new("State"), Value: []*descriptorpb.EnumValueDescriptorProto{
			{Name: new("STATE_UNSPECIFIED"), Number: new(int32(0))}, {Name: new("OPEN"), Number: new(int32(1))}, {Name: new("PAID"), Number: new(int32(2))},
		}}},
		MessageType: []*descriptorpb.DescriptorProto{
			messageOf("GetCartRequest", "string cart_id"),
			messageOf("Item", "string sku", "int32 quantity"),
			messageOf("Cart", "string id", "repeated Item items", "int64 total_cents", "State state", "bytes seal"),
			messageOf("Everything",
				"bool flag", "string text", "bytes blob", "State state",
				"int32 i32", "int64 i64", "uint32 u32", "uint64 u64", "sint32 s32", "sint64 s64",
				"fixed32 x32", "fixed64 x64", "sfixed32 sx32", "sfixed64 sx64", "float f32", "double f64",
				"Item item", "repeated int32 numbers", "repeated Item items", "repeated bytes parts",
				"map<string,string> labels", "map<int64,Item> places", "map<bool,bytes> blobs",
				"optional int32 maybe", "oneof choice string left", "oneof choice Item right",
				"google.protobuf.Timestamp at", "google.protobuf.Duration lasts", "google.protobuf.FieldMask mask",
				"google.protobuf.Struct details", "google.protobuf.Value anything", "google.protobuf.ListValue list", "google.protobuf.NullValue nothing",
				"google.protobuf.BoolValue flag_value", "google.protobuf.StringValue text_value", "google.protobuf.BytesValue blob_value",
				"google.protobuf.Int32Value i32_value", "google.protobuf.Int64Value i64_value", "google.protobuf.UInt32Value u32_value",
				"google.protobuf.UInt64Value u64_value", "google.protobuf.FloatValue f32_value", "google.protobuf.DoubleValue f64_value",
				"google.protobuf.Any detail", "google.protobuf.Empty empty", "Everything inner"),
		},
		Service: []*descriptorpb.ServiceDescriptorProto{{Name: new("CartService"), Method: []*descriptorpb.MethodDescriptorProto{
			methodOf("GetCart", "GetCartRequest", "Cart", ""),
			methodOf("ListItems", "GetCartRequest", "Item", "out"),
			methodOf("AddItems", "Item", "Cart", "in"),
			methodOf("Watch", "GetCartRequest", "Cart", "in out"),
			methodOf("Echo", "Everything", "Everything", ""),
			methodOf("Name", "google.protobuf.StringValue", "google.protobuf.StringValue", ""),
		}}},
	}
	legacy := &descriptorpb.FileDescriptorProto{
		Name: new("shop/legacy/v1/legacy.proto"), Package: new("shop.legacy.v1"), Syntax: new("proto2"),
		MessageType: []*descriptorpb.DescriptorProto{messageOf("Order", "required string id", "int32 count")},
		Extension: []*descriptorpb.FieldDescriptorProto{{
			Name: new("note"), Number: new(int32(100)), Extendee: new("Order"),
			Label: descriptorpb.FieldDescriptorProto_LABEL_OPTIONAL.Enum(), Type: descriptorpb.FieldDescriptorProto_TYPE_STRING.Enum(),
		}},
		Service: []*descriptorpb.ServiceDescriptorProto{{Name: new("LegacyService"), Method: []*descriptorpb.MethodDescriptorProto{methodOf("Import", "Order", "Order", "")}}},
	}
	legacy.MessageType[0].ExtensionRange = []*descriptorpb.DescriptorProto_ExtensionRange{{Start: new(int32(100)), End: new(int32(200))}}
	set := &descriptorpb.FileDescriptorSet{}
	for _, f := range []protoreflect.FileDescriptor{
		anypb.File_google_protobuf_any_proto, durationpb.File_google_protobuf_duration_proto, emptypb.File_google_protobuf_empty_proto,
		fieldmaskpb.File_google_protobuf_field_mask_proto, structpb.File_google_protobuf_struct_proto,
		timestamppb.File_google_protobuf_timestamp_proto, wrapperspb.File_google_protobuf_wrappers_proto,
	} {
		cart.Dependency = append(cart.Dependency, f.Path())
		set.File = append(set.File, protodesc.ToFileDescriptorProto(f))
	}
	set.File = append(set.File, cart, legacy)
	return set
}

// marshal returns the binary form of m.
func marshal(t *testing.T, m proto.Message) string {
	t.Helper()
	b, err := proto.Marshal(m)
	if err != nil {
		t.Fatal(err)
	}
	return string(b)
}

// peer is a descriptor set as the protobuf library reads it. The servers of the
// tests speak by it, so that what a case sends and how it reads what comes back
// are held against another implementation.
type peer struct {
	files *protoregistry.Files
	types *dynamicpb.Types
}

// peerOf returns the peer of set.
func peerOf(t *testing.T, set *descriptorpb.FileDescriptorSet) *peer {
	t.Helper()
	files, err := protodesc.NewFiles(set)
	if err != nil {
		t.Fatal(err)
	}
	return &peer{files: files, types: dynamicpb.NewTypes(files)}
}

// method returns the method of path, or nil for none.
func (p *peer) method(path string) protoreflect.MethodDescriptor {
	d, err := p.files.FindDescriptorByName(protoreflect.FullName(strings.ReplaceAll(strings.TrimPrefix(path, "/"), "/", ".")))
	if err != nil {
		return nil
	}
	m, _ := d.(protoreflect.MethodDescriptor)
	return m
}

// read returns the message of type md whose JSON form is text.
func (p *peer) read(md protoreflect.MessageDescriptor, text string) (*dynamicpb.Message, error) {
	msg := dynamicpb.NewMessage(md)
	return msg, protojson.UnmarshalOptions{Resolver: p.types}.Unmarshal([]byte(text), msg)
}

// text returns the JSON form of msg on one line, its members in order.
func (p *peer) text(msg proto.Message) (string, error) {
	b, err := protojson.MarshalOptions{Resolver: p.types}.Marshal(msg)
	if err != nil {
		return "", err
	}
	v, _ := oneJSON(b)
	return secrets(nil).text(v), nil
}

// shopMethod returns the method path of the services that the tests call.
func shopMethod(t *testing.T, path string) *method {
	t.Helper()
	set, err := parseDescriptors(t.Context(), []byte(marshal(t, shopSet())))
	if err != nil {
		t.Fatal(err)
	}
	m, ok := set.method(path)
	if !ok {
		t.Fatalf("the set has no method %s", path)
	}
	return m
}

// decoded returns the JSON text as the case file holds it.
func decoded(t *testing.T, text string) any {
	t.Helper()
	v, ok := oneJSON([]byte(text))
	if !ok {
		t.Fatalf("%s is not one JSON value", text)
	}
	return v
}

// compared returns how got, a message that the method path returns, differs
// from want, both in the JSON form of Protocol Buffers: the protobuf library
// puts got on the wire.
func compared(t *testing.T, path, got, want string) []string {
	t.Helper()
	return received(t, path, marshalJSON(t, path, got), want)
}

// received returns how the message that the method path returned as b differs
// from want, a message in the JSON form of Protocol Buffers.
func received(t *testing.T, path, b, want string) []string {
	t.Helper()
	m := shopMethod(t, path)
	exp, err := m.expect(decoded(t, want))
	if err != nil {
		t.Fatalf("expected message %s: %v", want, err)
	}
	got, err := m.receive([]byte(b), decoded(t, want))
	if err != nil {
		t.Fatalf("message %x: %v", b, err)
	}
	return secrets(nil).subset("m", exp, got)
}

// TestMessageForms checks the comparison of a message that came back with the
// expected one: every spelling of a value that Protocol Buffers accepts in
// JSON means the same, a field that the message leaves out has its default
// value, and only the fields that the case names count.
func TestMessageForms(t *testing.T) {
	const cart = `"@type": "type.googleapis.com/shop.cart.v1.`
	for _, tc := range []struct {
		name, got, want string
		fails           []string
	}{
		{"nothing named", `{"text": "a", "items": [{}]}`, `{}`, nil},
		{
			"a scalar of every type", `{"flag": true, "text": "a", "i32": -1, "i64": "-2", "u32": 3, "u64": "4", "s32": -5, "s64": "-6", "x32": 7, "x64": "8", "sx32": -9, "sx64": "-10", "f32": 0.1, "f64": 0.1, "blob": "+/8=", "state": "PAID"}`,
			`{"flag": true, "text": "a", "i32": "-1", "i64": -2, "u32": 3.0, "u64": 4, "s32": -5, "s64": -6, "x32": 7, "x64": 8, "sx32": -9, "sx64": -10, "f32": 1e-1, "f64": "0.1", "blob": "-_8", "state": 2}`, nil,
		},
		{
			"scalars that differ", `{"flag": true, "text": "a", "i32": 1, "u64": "4", "f64": 1234567, "blob": "YQ==", "state": "PAID"}`,
			`{"flag": false, "text": "b", "i32": 2, "u64": 5, "f64": 0.5, "blob": "Yg==", "state": "OPEN"}`,
			[]string{`m.blob is "YQ==", want "Yg=="`, "m.f64 is 1234567, want 0.5", "m.flag is true, want false", "m.i32 is 1, want 2", `m.state is "PAID", want "OPEN"`, `m.text is "a", want "b"`, "m.u64 is 4, want 5"},
		},
		{"an integer past 2^53", `{"i64": "9007199254740993"}`, `{"i64": 9007199254740992}`, []string{"m.i64 is 9007199254740993, want 9007199254740992"}},
		{"numbers without a JSON number", `{"f32": "NaN", "f64": "-Infinity", "f32Value": "Infinity"}`, `{"f32": "NaN", "f64": "Infinity", "f32Value": "Infinity"}`, []string{`m.f64 is "-Infinity", want "Infinity"`}},
		{"an enum value without a name", `{"state": 9}`, `{"state": 9}`, nil},
		{"another enum value without a name", `{"state": 9}`, `{"state": "OPEN"}`, []string{`m.state is 9, want "OPEN"`}},
		{"the names of the .proto file", `{"flagValue": true, "i64Value": "1"}`, `{"flag_value": true, "i64_value": 2}`, []string{"m.i64Value is 1, want 2"}},

		{"defaults of an empty message", `{}`, `{"flag": false, "text": "", "i32": 0, "u64": 0, "f64": 0.0, "blob": "", "state": "STATE_UNSPECIFIED", "items": [], "labels": {}}`, nil},
		{
			"values where defaults are expected", `{"text": "a", "i32": 1, "numbers": [1, 2]}`, `{"text": "", "i32": 0, "numbers": []}`,
			[]string{"m.i32 is 1, want 0", "m.numbers has 2 elements, want 0", `m.text is "a", want ""`},
		},
		{"null is what is not set", `{"i32": 0}`, `{"item": null, "i32": null, "numbers": null, "labels": null, "maybe": null, "left": null, "at": null, "textValue": null, "detail": null, "anything": null, "nothing": null}`, nil},
		{
			"null of what is set", `{"item": {"sku": "a", "quantity": 2}, "i32": 5, "numbers": [1, 2], "labels": {"a": "b"}, "maybe": 0, "left": "", "at": "2026-12-01T00:00:00Z", "textValue": "", "detail": {` + cart + `Item", "sku": "a"}, "empty": {}}`,
			`{"item": null, "i32": null, "numbers": null, "labels": null, "maybe": null, "left": null, "at": null, "textValue": null, "detail": null, "empty": null}`,
			[]string{
				`m.at is "2026-12-01T00:00:00Z", want null`, `m.detail is {"@type":"type.googleapis.com/shop.cart.v1.Item","sku":"a"}, want null`, "m.empty is {}, want null", "m.i32 is 5, want null",
				`m.item is {"quantity":2,"sku":"a"}, want null`, `m.labels is {"a":"b"}, want null`, `m.left is "", want null`, "m.maybe is 0, want null", "m.numbers is [1,2], want null", `m.textValue is "", want null`,
			},
		},
		{"an optional field that is not set", `{}`, `{"maybe": 0}`, []string{"m.maybe is null, want 0"}},
		{"an optional field that is set", `{"maybe": 0}`, `{"maybe": 0}`, nil},
		{"a message that is not set", `{}`, `{"item": {}}`, []string{"m.item is null, want an object"}},
		{"another field of a oneof", `{"right": {"sku": "a"}}`, `{"left": "a"}`, []string{`m.left is null, want "a"`}},

		{"a message in a message", `{"inner": {"inner": {"text": "a", "i32": 1}}}`, `{"inner": {"inner": {"text": "b"}}}`, []string{`m.inner.inner.text is "a", want "b"`}},
		{"a list in another order", `{"numbers": [1, 2]}`, `{"numbers": [2, 1]}`, []string{"m.numbers[0] is 1, want 2", "m.numbers[1] is 2, want 1"}},
		{"a list of messages", `{"items": [{"sku": "a", "quantity": 1}, {"sku": "b"}]}`, `{"items": [{"quantity": 1}, {"sku": "c"}]}`, []string{`m.items[1].sku is "b", want "c"`}},
		{"a list of bytes", `{"parts": ["YQ==", "Yg=="]}`, `{"parts": ["YQ", "Yw=="]}`, []string{`m.parts[1] is "Yg==", want "Yw=="`}},
		{"a longer list", `{"items": [{}, {}, {}]}`, `{"items": [{}]}`, []string{"m.items has 3 elements, want 1"}},
		{
			"some entries of a map", `{"labels": {"a": "1", "b": "2"}, "places": {"7": {"sku": "x", "quantity": 3}}, "blobs": {"true": "YQ=="}}`,
			`{"labels": {"a": "1", "c": "3"}, "places": {"7": {"sku": "y"}}, "blobs": {"true": "Yg==", "false": ""}}`,
			[]string{"m.blobs.false missing", `m.blobs.true is "YQ==", want "Yg=="`, "m.labels.c missing", `m.places.7.sku is "x", want "y"`},
		},

		{"times and durations", `{"at": "2026-12-01T01:00:00+01:00", "lasts": "1.500s", "mask": "text,item.sku"}`, `{"at": "2026-12-01T00:00:00.000Z", "lasts": "1.5s", "mask": "text,item.sku"}`, nil},
		{
			"another time and duration", `{"at": "2026-12-01T00:00:00Z", "lasts": "1s", "mask": "text"}`, `{"at": "2026-12-01T00:00:01Z", "lasts": "2s", "mask": "i32"}`,
			[]string{`m.at is "2026-12-01T00:00:00Z", want "2026-12-01T00:00:01Z"`, `m.lasts is "1s", want "2s"`, `m.mask is "text", want "i32"`},
		},
		{
			"free JSON", `{"details": {"a": {"b": [1, true], "c": null}, "d": 1}, "anything": {"e": 2.50}, "list": ["x", 1]}`,
			`{"details": {"a": {"b": [1.0, true], "c": null}}, "anything": {"e": 2.5}, "list": ["x", 1]}`, nil,
		},
		{
			"other free JSON", `{"details": {"a": 1}, "anything": "x", "list": [1]}`, `{"details": {"a": 2, "b": 3}, "anything": {"e": 1}, "list": [1, 2]}`,
			[]string{"m.anything is a string, want an object", "m.details.a is 1, want 2", "m.details.b missing", "m.list has 1 elements, want 2"},
		},
		{
			"wrappers", `{"flagValue": true, "textValue": "a", "blobValue": "YQ==", "i32Value": 1, "i64Value": "2", "u32Value": 3, "u64Value": "4", "f32Value": 0.5, "f64Value": 1.5}`,
			`{"flagValue": true, "textValue": "a", "blobValue": "YQ", "i32Value": 1, "i64Value": 2, "u32Value": 3, "u64Value": 4, "f32Value": 0.5, "f64Value": 1.5}`, nil,
		},
		{
			"wrappers that differ", `{"flagValue": true, "blobValue": "YQ==", "i64Value": "2", "f64Value": 1.5}`, `{"flagValue": false, "blobValue": "Yg==", "i64Value": 3, "f64Value": 2, "textValue": ""}`,
			[]string{`m.blobValue is "YQ==", want "Yg=="`, "m.f64Value is 1.5, want 2", "m.flagValue is true, want false", "m.i64Value is 2, want 3", `m.textValue is null, want ""`},
		},

		{"a message in an Any", `{"detail": {` + cart + `Item", "sku": "a", "quantity": 1}}`, `{"detail": {` + cart + `Item", "sku": "b"}}`, []string{`m.detail.sku is "a", want "b"`}},
		{
			"another type in an Any", `{"detail": {` + cart + `GetCartRequest", "cartId": "a"}}`, `{"detail": {` + cart + `Item", "sku": "a"}}`,
			[]string{`m.detail.@type is "type.googleapis.com/shop.cart.v1.GetCartRequest", want "type.googleapis.com/shop.cart.v1.Item"`, "m.detail.sku missing"},
		},
		{"a well-known type in an Any", `{"detail": {"@type": "type.googleapis.com/google.protobuf.Int64Value", "value": "7"}}`, `{"detail": {"@type": "type.googleapis.com/google.protobuf.Int64Value", "value": 8}}`, []string{"m.detail.value is 7, want 8"}},
		{
			"an Any in an Any", `{"detail": {"@type": "type.googleapis.com/google.protobuf.Any", "value": {` + cart + `Item", "sku": "a"}}}`,
			`{"detail": {"@type": "type.googleapis.com/google.protobuf.Any", "value": {` + cart + `Item", "sku": "b"}}}`,
			[]string{`m.detail.value.sku is "a", want "b"`},
		},
		{"an Any without anything", `{"detail": {}}`, `{"detail": {` + cart + `Item"}}`, []string{`m.detail.@type is "", want "type.googleapis.com/shop.cart.v1.Item"`}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			check(t, compared(t, echo, tc.got, tc.want), tc.fails...)
		})
	}
}

// echo is the method whose message has a field of every kind.
const echo = "/shop.cart.v1.CartService/Echo"

// TestUndeclaredAny checks a google.protobuf.Any of a type that the set does
// not declare: its bytes are the member value.
func TestUndeclaredAny(t *testing.T) {
	const typ = `"@type": "type.googleapis.com/shop.stock.v1.Lot"`
	b := marshal(t, &anypb.Any{TypeUrl: "type.googleapis.com/shop.stock.v1.Lot", Value: []byte("abc")})
	detail := shopMethod(t, echo).Output().ByName("detail").Number()
	b = string(protowire.AppendString(protowire.AppendTag(nil, protowire.Number(detail), protowire.BytesType), b))
	check(t, received(t, echo, b, `{"detail": {`+typ+`, "value": "YWJj"}}`))
	check(t, received(t, echo, b, `{"detail": {`+typ+`}}`))
	check(t, received(t, echo, b, `{"detail": {`+typ+`, "value": "YWI="}}`), `m.detail.value is "YWJj", want "YWI="`)
	check(t, received(t, echo, b, `{"detail": null}`), `m.detail is {"@type":"type.googleapis.com/shop.stock.v1.Lot","value":"YWJj"}, want null`)
}

// TestMessageFormsOfProto2 checks what proto2 alone has: a required field,
// which an expected message may leave out and a sent one may not, a field with
// presence and an extension.
func TestMessageFormsOfProto2(t *testing.T) {
	const (
		path  = "/shop.legacy.v1.LegacyService/Import"
		order = `{"id": "7", "[shop.legacy.v1.note]": "fragile"}`
	)
	check(t, compared(t, path, order, `{"[shop.legacy.v1.note]": "fragile"}`))
	check(t, compared(t, path, order, `{"id": "8", "count": 0, "[shop.legacy.v1.note]": "heavy"}`),
		`m.[shop.legacy.v1.note] is "fragile", want "heavy"`, "m.count is null, want 0", `m.id is "7", want "8"`)
	if _, err := shopMethod(t, path).encode(decoded(t, `{"count": 1}`)); err == nil || err.Error() != `is no shop.legacy.v1.Order: field "id" is required, and is not set` {
		t.Errorf("encode without the required field = %v", err)
	}
	// Bytes of a field without its message, and a string that is no text.
	check(t, received(t, path, "\x0a\x01\xff", `{"count": null}`))
	check(t, received(t, path, "\x0a\x01\xff", `{"id": "7"}`), `m.id is "a string that is no valid UTF-8", want "7"`)
}

// TestMessageWithoutAJSONForm checks that a value which JSON cannot show is a
// difference with its reason where a case names it, and nothing where the case
// names other fields, at any level of the message.
func TestMessageWithoutAJSONForm(t *testing.T) {
	const late = `"a google.protobuf.Timestamp outside the years 1 to 9999, or with nanoseconds that are no part of a second"`
	set := peerOf(t, shopSet())
	msg, err := set.read(set.method(echo).Output(), `{"text": "a", "inner": {"text": "b"}, "items": [{"sku": "c"}], "detail": {"@type": "type.googleapis.com/shop.cart.v1.Item", "sku": "d"}}`)
	if err != nil {
		t.Fatal(err)
	}
	field := func(m protoreflect.Message, name protoreflect.Name) protoreflect.FieldDescriptor {
		return m.Descriptor().Fields().ByName(name)
	}
	outer := msg.ProtoReflect()
	for _, m := range []protoreflect.Message{outer, outer.Mutable(field(outer, "inner")).Message()} {
		at := m.Mutable(field(m, "at")).Message()
		at.Set(field(at, "seconds"), protoreflect.ValueOfInt64(1<<40))
	}
	detail := outer.Mutable(field(outer, "detail")).Message()
	detail.Set(field(detail, "value"), protoreflect.ValueOfBytes([]byte("\x0a")))
	b := marshal(t, msg)

	check(t, received(t, echo, b, `{"text": "a", "inner": {"text": "b"}, "items": [{"sku": "c"}]}`))
	check(t, received(t, echo, b, `{"at": "2026-12-01T00:00:00Z", "inner": {"at": "2026-12-01T00:00:00Z"}, "detail": {"@type": "type.googleapis.com/shop.cart.v1.Item"}}`),
		`m.at is `+late+`, want "2026-12-01T00:00:00Z"`,
		`m.detail is "a google.protobuf.Any whose value is no message of its type", want an object`,
		`m.inner.at is `+late+`, want "2026-12-01T00:00:00Z"`)
	check(t, received(t, echo, b, `{"inner": null}`), `m.inner is {"at":`+late+`,"text":"b"}, want null`)
}

// TestDescriptorProblems checks the failure of a case whose descriptor set
// does not describe its call, and of messages that are not of their types:
// each is found before anything is sent.
func TestDescriptorProblems(t *testing.T) {
	dir := t.TempDir()
	set := shopSet()
	write(t, dir, "shop.binpb", marshal(t, set))
	write(t, dir, "alone.binpb", marshal(t, &descriptorpb.FileDescriptorSet{File: set.GetFile()[len(set.GetFile())-2:]}))
	write(t, dir, "empty.binpb", "")
	write(t, dir, "text.proto", "syntax = \"proto3\";\n")
	write(t, dir, "broken.binpb", marshal(t, &descriptorpb.FileDescriptorSet{File: []*descriptorpb.FileDescriptorProto{{
		Name: new("a.proto"), Syntax: new("proto3"), EnumType: []*descriptorpb.EnumDescriptorProto{{Name: new("State")}},
	}}}))
	const (
		get   = "/shop.cart.v1.CartService/GetCart"
		build = "protoc --include_imports --descriptor_set_out=<file> writes one"
	)
	for _, tc := range []struct{ name, path, set, messages, expect, want string }{
		{"no file", get, "none.binpb", "[{}]", "{status: 200}", "descriptors: "},
		{"no FileDescriptorSet", get, "./text.proto", "[{}]", "{status: 200}", "descriptors: ./text.proto: the content is no binary FileDescriptorSet: " + build},
		{"an empty file", get, "empty.binpb", "[{}]", "{status: 200}", "descriptors: empty.binpb: the content is empty, not a binary FileDescriptorSet: " + build},
		{"no imports", get, "alone.binpb", "[{}]", "{status: 200}", `descriptors: alone.binpb: file "shop/cart/v1/cart.proto" imports "google/protobuf/any.proto", which the FileDescriptorSet does not hold: ` +
			"build the set with protoc --include_imports --descriptor_set_out=<file>, or with buf build --as-file-descriptor-set"},
		{"an invalid set", get, "broken.binpb", "[{}]", "{status: 200}", `descriptors: broken.binpb: enum "State" has no value`},
		{"another method", "/shop.cart.v1.CartService/DropCart", "shop.binpb", "[{}]", "{status: 200}", "descriptors: shop.binpb has no method /shop.cart.v1.CartService/DropCart"},
		{"another service", "/shop.cart.v2.CartService/GetCart", "shop.binpb", "[{}]", "{status: 200}", "descriptors: shop.binpb has no method /shop.cart.v2.CartService/GetCart"},
		{"a message for a service", "/shop.cart.v1.Cart/id", "shop.binpb", "[{}]", "{status: 200}", "descriptors: shop.binpb has no method /shop.cart.v1.Cart/id"},
		{"an unknown field", get, "shop.binpb", `[{}, {cart_idx: "42"}]`, "{status: 200}", `request messages[1] is no shop.cart.v1.GetCartRequest: unknown field "cart_idx"`},
		{"a value of another type", get, "shop.binpb", "[{cartId: 42}]", "{status: 200}", `request messages[0] is no shop.cart.v1.GetCartRequest: field "cart_id" is no string: 42`},
		{"an object for a value", get, "shop.binpb", "[{cartId: {a: 1}}]", "{status: 200}", `request messages[0] is no shop.cart.v1.GetCartRequest: field "cart_id" is no string`},
		{"a field under two names", get, "shop.binpb", `[{cartId: "42", cart_id: "43"}]`, "{status: 200}", `request messages[0] is no shop.cart.v1.GetCartRequest: field "cart_id" occurs twice, by two of its names: "cart_id"`},
		{"a message that is no object", get, "shop.binpb", "[a]", "{status: 200}", `request messages[0] is no shop.cart.v1.GetCartRequest: the message is no object: "a"`},
		{"an unknown expected field", get, "shop.binpb", "[{}]", "{messages: [{idx: a}]}", `expect messages[0] is no shop.cart.v1.Cart: unknown field "idx"`},
		{"an unknown field inside", get, "shop.binpb", "[{}]", "{messages: [{items: [{}, {size: 1}]}]}", `expect messages[0] is no shop.cart.v1.Cart: unknown field "size" in "items[1]"`},
		{"an expected enum value of no name", get, "shop.binpb", "[{}]", "{messages: [{state: SHUT}]}", `expect messages[0] is no shop.cart.v1.Cart: field "state" is no name of a value of enum "shop.cart.v1.State": "SHUT"`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got := failures(t, targetAt(t, "http://127.0.0.1:1", still()), dir, caseFileOf(
				"{name: c, protocol: grpc, request: {path: "+tc.path+", descriptors: {file: "+tc.set+"}, messages: "+tc.messages+"}, expect: "+tc.expect+"}"))
			// Where the reason is the system's, its start says which file it is
			// about.
			open := strings.HasSuffix(tc.want, ": ")
			if len(got) != 1 || (!open && got[0] != tc.want) || (open && (!strings.HasPrefix(got[0], tc.want) || got[0] == tc.want)) {
				t.Errorf("failures %q, want the one %q", got, tc.want)
			}
		})
	}
}

// TestSetOverALimit checks that a case reads a descriptor set within the limits
// of a Node: one that a Node refuses is none that a case takes.
func TestSetOverALimit(t *testing.T) {
	file := &descriptorpb.FileDescriptorProto{Name: new("a.proto"), Syntax: new("proto3")}
	in := &file.MessageType
	for range descriptor.DefaultLimits().Nesting + 2 {
		m := &descriptorpb.DescriptorProto{Name: new("M")}
		*in = append(*in, m)
		in = &m.NestedType
	}
	_, err := parseDescriptors(t.Context(), []byte(marshal(t, &descriptorpb.FileDescriptorSet{File: []*descriptorpb.FileDescriptorProto{file}})))
	if err == nil || !strings.HasSuffix(err.Error(), " declares messages more than 32 levels deep") {
		t.Errorf("the set was read with the error %v, want that it nests too deep", err)
	}
}
